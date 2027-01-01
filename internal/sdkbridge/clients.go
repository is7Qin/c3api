// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// 账号 → codex 传输资源表（条目，以及**条目私有**的 client 桶）的持有者。
//
// 这张表被两个组件共享：配置权威（scheduler 的账号运行时）向它下发资源指令
// （`ApplyBatch`），适配层向它取（并懒构造）client。它因此是**先构造的独立组件**
// （AGENTS.md「禁止事后回填：把能力抽成独立组件按序构造」）：main 先建表，再把
// 同一个实例分别交给 scheduler.Config 与 NewCodex——构造环结构性消失。
//
// **职责边界（配置权威与请求缓存分开）**：
//   - 配置只有一个权威（scheduler 的账号运行时），这里只接受它算好的**一份资源
//     指令**（`domain.ResourceBatch`：保留哪些账号的哪些出口键、哪个账号的资源
//     作废、批次代号）。表不认识账号全集、不认识"直连必须保留"，也不做任何差分
//     ——差分与策略都在权威侧，这里只执行。
//     权威要枚举"该删哪些账号"时先问 `Accounts()`（控制面读，非热路径）。
//   - 请求路径**不写配置**：取 client 只按 (条目, 出口, 传输) 键取/建，从不登记
//     活跃集、也从不剪枝。以调用方意图布尔量定义全局配置的设计已删除。
//   - 凭据版本失效只作用于**来源条目**（evictIfCurrent / 来源版本比较）；整账号
//     失效是另一条路径（invalidateOlder：仍然按来源版本比较，绝不"按 id 删当前"）。
//
// 锁纪律：摘表在锁内、terminate/Close 在锁外。SDK 的 clear() 会逐条 terminate，
// 可能在 socket 写闸上等待；锁内做会把整张表卡住。
//
// **归属分两层**：线路保留集属于账号，先于 Auth 存在，也不随凭据更换而丢失。
// client 桶仍属于构造它的 Auth；失去任一层资格的请求只能沿冻结的 Auth 和出口排空。

import (
	"sync"
	"sync/atomic"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

// ClientTable 是账号级 codex 传输资源表。两张表在同一把锁下维护。
type ClientTable struct {
	mu      sync.Mutex
	entries map[int64]*codexEntry             // 实际持有的 Auth，只有这部分计入 Accounts。
	keep    map[int64][]domain.RetainedEgress // 只引用权威签发的本账号不可变 Keep，不持有整批。
	// appliedGen 已应用的配置批次代号（ApplyBatch 的单调守卫）。批次编号由调度器
	// 在 publisher.mu 内取号、应用在锁外——两次重叠 reload 可能后取号者先跑到
	// 这里，所以只接受**更新**的号：旧批次不得把资源可见性回退到旧配置。
	// 0 = 还没有应用过任何批次。
	appliedGen atomic.Uint64
}

// credSigSameMaterial 报告两枚签名的**非摘要**字段（Auth 构造输入里"确定知道"的三项
// ——RT / PAT / 上游账号）是否逐字相同。摘要不在这里比较：它是"当前这一版凭据材料"
// 的维度，**零值是"未知维度"**而不是"另一个值"（见 credSigReusable / credSigDistinct）。
func credSigSameMaterial(a, b credKey) bool {
	return a.oauthRefresh == b.oauthRefresh && a.patKey == b.patKey && a.codexAccountID == b.codexAccountID
}

// credSigReusable 只判签名兼容性；是否复用还取决于类型、K 与快照顺序（reuseCredential）。
//
// 摘要（`credentialDigest`）的三种形态（spec credential-rotation-propagation §D4）：
//   - 条目非零 + 入参零 ⇒ **复用**：入参来自没有租借的调用面（额度/健康/管理台），
//     它没有"这份材料属于哪一版"的事实 ⇒ 不得因此把数据面刚建好的条目踢掉，也不得
//     让条目丢掉自己的权威摘要（复用分支原地保留 `old.sig`）；
//   - 两者都非零且不等 ⇒ **重建**（同一身份下凭据材料换代：AT 换了，哪怕 RT 逐字没变）；
//   - 条目零 + 入参非零 ⇒ **允许一次升级重建**：条目是零摘要面先建出来的，现在数据面
//     带来了版本事实，升级一次之后它自己也带摘要，此后两个方向都走复用。
//
// 非摘要字段永远逐字比较：RT/PAT/上游账号任何一项不同都是 Auth 构造输入真变了。
func credSigReusable(old, next credKey) bool {
	if !credSigSameMaterial(old, next) {
		return false
	}
	return old.credentialDigest == next.credentialDigest || next.credentialDigest == ([32]byte{})
}

// credSigDistinct 报告两枚签名是否**确定不同**（⇒ 同一 K 下只有一份权威凭据内容，
// 迟到的那份必须按陈旧处理）。
//
// 摘要在任一侧为零时**不判不同**：零摘要只说"这一面没有版本事实"，说不了"内容不同"。
// 这条正是 §D4 的第二个半边——零摘要调用面不得把数据面的真失败 shield 掉（否则一条
// 构造失败的证据会被当成"旧凭据快照"丢弃，账号永远等不到失效信号）。
func credSigDistinct(a, b credKey) bool {
	if !credSigSameMaterial(a, b) {
		return true
	}
	if a.credentialDigest == ([32]byte{}) || b.credentialDigest == ([32]byte{}) {
		return false
	}
	return a.credentialDigest != b.credentialDigest
}

// supersededBy 是**来源版本门**的判据（不入表锁：它是纯函数，调用方传快照）。
//
// 两个维度都必须看：
//   - K 更大 ⇒ 表里的条目已属于更新的身份（旧快照的事件只能落到自己那一版）；
//   - 同 K 但签名**确定不同**（`credSigDistinct`）⇒ 同一代身份下只有一份权威凭据内容，
//     两个不同签名的快照不可能同时是当前版本；既然表里已有一个**构造成功**的条目，
//     迟到的那份不能反过来把它删掉（资源保留胜过误删）。
//
// 摘要零值 = 未知维度 ⇒ 不判不同（见 `credSigDistinct`）：把"没有版本事实"当成"另一版
// 内容"会让零摘要条目吞掉数据面的真失败（§D4 / V16）。
func supersededBy(e *codexEntry, sourceRevision int64, sig credKey) bool {
	if e == nil {
		return false
	}
	if cur := e.srcRev.Load(); cur != sourceRevision {
		return cur > sourceRevision
	}
	return credSigDistinct(e.sig, sig)
}

// NewClientTable 构造空表（装配点：main 在调度器之前，测试在 fixture 里）。
func NewClientTable() *ClientTable {
	return &ClientTable{entries: make(map[int64]*codexEntry)}
}

// Get 取账号当前条目（不存在 = nil）。usage 快照面用它读缓存，不建条目。
func (t *ClientTable) Get(accountID int64) *codexEntry {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.entries[accountID]
}

// Entry 在同一表锁内判定复用、构造、换桶。build 只在未命中时读取旧条目的
// 轮转证据，不做 I/O。构造失败由调用方在锁外上报，旧桶也只在锁外关闭。
func (t *ClientTable) Entry(c *domain.AccountCredential, build func(e, prior *codexEntry) (codexsdk.Auth, error)) (*codexEntry, error) {
	gen := c.CredentialGeneration
	if gen != 0 && (c.IdentityRevision <= 0 || c.CredentialDigest == ([32]byte{})) {
		gen = 0 // 没有同代摘要就不能比较先后
	}
	t.mu.Lock()
	old := t.entries[c.AccountID]
	if old != nil && old.reuseCredential(c, gen) {
		t.mu.Unlock()
		return old, nil
	}
	e := &codexEntry{
		accountID: c.AccountID, sig: credSig(c), credType: c.CredentialType,
		initialAT: c.OAuthToken, credentialGeneration: gen,
		clients: make(map[clientKey]clientBucket),
	}
	e.srcRev.Store(c.IdentityRevision)
	e.failureEpoch.Store(c.FailureEpoch)
	auth, err := build(e, old)
	var dropped []*codexsdk.HTTPClient
	if err == nil {
		e.auth = auth
		// 迟到的旧身份只拿自己的分离句柄，不能借用或摘掉当前身份的桶。
		if old == nil || c.IdentityRevision >= old.srcRev.Load() {
			dropped = takeBucketsLocked(old)
			t.entries[c.AccountID] = e
		}
	}
	t.mu.Unlock()
	closeWSIdleConns(dropped)
	return e, err
}

// reuseCredential 持表锁。条目代表凭据自身，Prepared 的请求 K/E 始终另行冻结。
func (e *codexEntry) reuseCredential(c *domain.AccountCredential, gen uint64) bool {
	if e.credType != c.CredentialType {
		return false
	}
	k := e.srcRev.Load()
	if !credSigReusable(e.sig, credSig(c)) {
		// 同一身份已有有序快照：较旧或无序的冲突材料不能顶掉它，也不抬 E。
		return k == c.IdentityRevision && e.credentialGeneration != 0 && gen <= e.credentialGeneration && e.sameOAuth(c)
	}
	if c.IdentityRevision < k {
		return true // 仅复用，不让旧身份推进当前身份的任何水位
	}
	if c.IdentityRevision > k {
		// 零摘要不证明材料未变；授权旧 Auth 在新 K 回写前必须核对当前材料。
		if e.sameOAuth(c) {
			at, rt := e.rotationTokens()
			if c.OAuthToken != at || c.OAuthRefreshToken != rt || !e.sameExpiry(c) {
				return false
			}
		}
		e.srcRev.Store(c.IdentityRevision)
		e.credentialGeneration = gen // 代际不可跨 K 比较
	} else if gen > e.credentialGeneration {
		e.credentialGeneration = gen
	}
	if c.FailureEpoch > e.failureEpoch.Load() {
		e.failureEpoch.Store(c.FailureEpoch)
	}
	return true
}

// 同规格摘除再建，摘要相同但底座不同。批次乱序时也要识别已摘除的旧底座。
type clientBucket struct {
	client *codexsdk.HTTPClient
	egress *egress.Client
	since  uint64 // 连续保留区间起点；0 = 未受管时创建且尚未接管。
}

// Client 取 (条目 × 出口 × responses 传输) 的 HTTPClient。命中与新建同门：
// 只允许当前 Auth 在连续保留的线路上复用；失格时用原句柄一次性构造，不剪枝、不换 Auth。
func (t *ClientTable) Client(p Prepared, key clientKey, eg *egress.Client, build func(bool) *codexsdk.HTTPClient) *codexsdk.HTTPClient {
	e := p.entry
	if t == nil || e == nil {
		return build(false)
	}
	t.mu.Lock()
	bucket := e.clients[key]
	reusable := p.resourceGen == 0 // 首批应用前，只有不带资源批次的独立调用可复用。
	if applied := t.appliedGen.Load(); applied != 0 {
		// ApplyBatch 在同一把锁下摘掉失效桶，命中时无需再扫 Keep。
		if bucket.client == nil {
			d := domain.AccountResourceDirective{Keep: t.keep[e.accountID]}
			bucket.since, _ = d.RetainedSince(key.proxy)
		}
		reusable = bucket.since != 0 && bucket.since <= p.resourceGen && p.resourceGen <= applied
	}
	if !reusable || t.entries[e.accountID] != e || eg.Detached() || bucket.egress.Detached() {
		t.mu.Unlock()
		return build(false)
	}
	if bucket.client == nil {
		bucket.client, bucket.egress = build(true), eg
		e.clients[key] = bucket
	}
	t.mu.Unlock()
	return bucket.client
}

// Accounts 表当前持有的账号 id 快照（配置权威算"该删谁"用；控制面读，请求路径
// 不得调用）。
//
// 为什么需要它：账号移除的判据是**账号全集差分**，而全集只属于配置权威。表若
// 自己拿"没被列进保留集"当删除判据，就等于又把策略搬回来了；让权威先问表里有
// 谁、再点名删除，表这边就只剩执行。
func (t *ClientTable) Accounts() []int64 {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return nil
	}
	out := make([]int64, 0, len(t.entries))
	for id := range t.entries {
		out = append(out, id)
	}
	return out
}

// ApplyBatch 执行**一份配置批次的资源指令**（`domain.ResourceBatch`）。这是资源
// 可见性的唯一写入口，而批次内容完全由配置权威决定：
//
//   - ResourceDelete：整账号条目与其全部出口桶摘除（"账号不在全集里"这条策略在
//     权威侧得出，表只执行点名删除）；
//   - ResourceRetain：只保留 `Keep` 里列出的出口资源键（transport 维度不动——同
//     出口换传输是合法变体；直连是否保留是权威折进 Keep 的策略，不是表的特例）；
//   - 没有指令的账号：**不动**（保守保留资源胜过误删）。权威每批用 Accounts() 取
//     全量快照做差分，故漏掉的账号在下一批被点名——竞态中为已移除账号新建的条目
//     最多多活一批（配置静默时也有回收机会：静默轮同样下发一批资源指令）。
//
// 零值批次（Gen == 0）= 该能力未装配 ⇒ no-op。
//
// **批次准入**：Gen 由权威在串行区内取号、应用在锁外，两次重叠 reload 的应用顺序
// 不保证。只接受比 appliedGen **更新**的批次——旧批次必须整体 no-op，否则会把资源
// 可见性回退到旧配置（连带删掉新配置刚建出来的条目）。准入对**每个**非零批次生效，
// 包括**没有指令**的批次：空指令 = "这一版配置没有要摘的东西"，它同样占号，否则
// 之后迟到的旧批次仍会以更旧配置的指令作用到更新的表状态上。摘表在锁内、Close 在锁外。
func (t *ClientTable) ApplyBatch(batch domain.ResourceBatch) domain.ResourceApplyStatus {
	if t == nil {
		return domain.ResourceClosed
	}
	var dropped []*codexsdk.HTTPClient
	t.mu.Lock()
	if batch.Gen <= t.appliedGen.Load() {
		t.mu.Unlock()
		return domain.ResourceSuperseded
	}
	// 先推进围栏再做动作：动作本身可能耗时（桶摘除），而围栏是"这一版已生效"的
	// 唯一判据——迟到的旧批次必须在看到新号的第一时间就被拒。
	t.appliedGen.Store(batch.Gen)
	for _, d := range batch.Directives {
		switch d.Action {
		case domain.ResourceDelete:
			delete(t.keep, d.AccountID)
			e := t.entries[d.AccountID]
			delete(t.entries, d.AccountID)
			dropped = append(dropped, takeBucketsLocked(e)...)
		case domain.ResourceRetain:
			if t.keep == nil {
				t.keep = make(map[int64][]domain.RetainedEgress, len(batch.Directives))
			}
			t.keep[d.AccountID] = d.Keep
			if e := t.entries[d.AccountID]; e != nil {
				dropped = append(dropped, pruneBucketsLocked(e.clients, d)...)
			}
		}
	}
	t.mu.Unlock()
	closeWSIdleConns(dropped)
	return domain.ResourceInstalled
}

// isCurrent 报告 e 是否仍是该账号的**当前条目**（表锁内比较指针）。版本句柄的
// 事件回流用它判定"这条事件是否仍属于当前凭据版本"。
func (t *ClientTable) isCurrent(e *codexEntry) bool {
	if t == nil || e == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.entries[e.accountID] == e
}

// evictIfCurrent 仅当 e 仍是当前条目时摘除它（及其私有桶，锁外关闭）。返回是否
// 真的摘除。
//
// 这是**凭据版本资源失效**的唯一删除语义：fatal/evict 由某一版 Prepared 产生，
// 回流时不得按 accountID 删"此刻的表项"——那会杀掉重导入后新凭据的 Auth。比较
// 指针（而非签名）是因为条目身份就是版本身份：同签名复用同一条目。
//
// 刻意**不**动配置面可见性：凭据资源失效与配置生命周期不是同一件事，配置只由
// 资源指令（`ApplyBatch`）改写（请求/运行期路径不写配置）。
func (t *ClientTable) evictIfCurrent(e *codexEntry) bool {
	if t == nil || e == nil {
		return false
	}
	t.mu.Lock()
	if t.entries[e.accountID] != e {
		t.mu.Unlock()
		return false
	}
	delete(t.entries, e.accountID)
	dropped := takeBucketsLocked(e)
	t.mu.Unlock()
	closeWSIdleConns(dropped)
	return true
}

// invalidateOlder 按**来源版本**失效：只有当表里的条目属于**更旧**的身份代际时
// 才整账号摘除它（及其桶，锁外关闭）。返回是否真的摘除。
//
// 这是"这一版凭据构造不出 Auth"的唯一资源动作：来源版本之后的条目（K 更大，或同 K
// 但不同凭据内容）不得被旧快照删掉。没有条目（当前无资源）⇒ 无事可做。
func (t *ClientTable) invalidateOlder(accountID int64, sourceRevision int64) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	e := t.entries[accountID]
	if e == nil || e.srcRev.Load() >= sourceRevision {
		t.mu.Unlock()
		return false
	}
	delete(t.entries, accountID)
	dropped := takeBucketsLocked(e)
	t.mu.Unlock()
	closeWSIdleConns(dropped)
	return true
}

// pruneBucketsLocked 同一出口的各传输只看连续区间。恢复批可超越撤销批，
// 即使规格和底座都没变，起点不同也必须摘掉旧桶。
func pruneBucketsLocked(m map[clientKey]clientBucket, d domain.AccountResourceDirective) []*codexsdk.HTTPClient {
	if len(m) == 0 {
		return nil
	}
	var dropped []*codexsdk.HTTPClient
	for k, c := range m {
		if since, kept := d.RetainedSince(k.proxy); kept && !c.egress.Detached() {
			if c.since == 0 && since == 1 { // 未受管桶只能由从首批就连续保留的线路接管。
				c.since = since
				m[k] = c
			}
			if c.since == since {
				continue
			}
		}
		dropped = append(dropped, c.client)
		delete(m, k)
	}
	return dropped
}

// takeBucketsLocked 摘空已失效条目的桶（调用方持锁、锁外关闭）。旧句柄不再写入。
func takeBucketsLocked(e *codexEntry) []*codexsdk.HTTPClient {
	if e == nil || len(e.clients) == 0 {
		return nil
	}
	out := make([]*codexsdk.HTTPClient, 0, len(e.clients))
	for _, c := range e.clients {
		out = append(out, c.client)
	}
	e.clients = nil
	return out
}

// RetireThread 退役该账号**当前条目**全部 client 上某线程的空闲 WS 连接（线程退休 /
// 重载丢槽的唯一出口）。摘表在 SDK 内部完成、terminate 也在那儿——本方法只在**锁外**
// 把桶快照出来再逐条调用（scheduler.Config.RetireThread 的实现）。
//
// 前置条件由会话池保证：调用时该 threadKey 不可能有在飞 exchange（会话被租借独占，
// 退休发生在该请求 Close 归还之后），所以只需摘 idle。
//
// 只看当前条目：旧桶摘除时已安排关闭，旧句柄此后新开的连接不进空闲缓存。
func (t *ClientTable) RetireThread(accountID int64, threadKey string) {
	if t == nil || threadKey == "" {
		return
	}
	t.mu.Lock()
	var clients []*codexsdk.HTTPClient
	if e := t.entries[accountID]; e != nil && len(e.clients) > 0 {
		clients = make([]*codexsdk.HTTPClient, 0, len(e.clients))
		for _, c := range e.clients {
			clients = append(clients, c.client)
		}
	}
	t.mu.Unlock()
	for _, c := range clients {
		c.RetireThread(threadKey)
	}
}
