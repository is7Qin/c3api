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
// **桶的归属**：client 桶挂在 codexEntry 上，不在账号上；表只映射 accountID → 当前
// 条目。于是"条目被替换/删除"与"它的桶不可达"是同一件事：
//   - 请求 A 拿着旧条目句柄迟到的写入只落在**死条目自己的 map** 里，对任何后续请求都
//     不可见——不会出现「新凭据的请求被旧 auth 的 client 送出去」（PAT/账号 ID 轮换 =
//     旧 token 继续承载流量 / 跨上游账号串台）；
//   - 账号被移除后迟到的写入不可能重建出账号级可复用桶；账号重新加回时是全新条目。

import (
	"slices"
	"sync"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

// ClientTable 是账号级 codex 传输资源表：
//
//	accountID → codexEntry（Auth / 凭据签名 / usage 快照 / 该条目的 client 桶）
//
// 条目与桶**同生同灭**：条目重建（凭据替换）、账号移除、配置面回收都整条目摘除，
// 所以不存在「旧 auth 的 client 被新条目复用」这种半状态。
type ClientTable struct {
	mu      sync.Mutex
	entries map[int64]*codexEntry
	// appliedGen 已应用的配置批次代号（ApplyBatch 的单调守卫）。批次编号由调度器
	// 在 publisher.mu 内取号、应用在锁外——两次重叠 reload 可能后取号者先跑到
	// 这里，所以只接受**更新**的号：旧批次不得把资源可见性回退到旧配置。
	// 0 = 还没有应用过任何批次。
	appliedGen uint64
}

// credSigSameMaterial 报告两枚签名的**非摘要**字段（Auth 构造输入里"确定知道"的三项
// ——RT / PAT / 上游账号）是否逐字相同。摘要不在这里比较：它是"当前这一版凭据材料"
// 的维度，**零值是"未知维度"**而不是"另一个值"（见 credSigReusable / credSigDistinct）。
func credSigSameMaterial(a, b credKey) bool {
	return a.oauthRefresh == b.oauthRefresh && a.patKey == b.patKey && a.codexAccountID == b.codexAccountID
}

// credSigReusable 报告既有条目能否**复用**（不重建 Auth/连接池）。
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

// Entry 取账号条目；凭据签名**不兼容**时重建（判据 `credSigReusable`：摘要零值 =
// 未知维度，不与数据面互相重建——spec §D4）。构造在**锁内**，与表操作原子——同账号
// 并发请求单飞构造。build 为条目构造函数（适配层注入，保持表对 auth 语义零知识）。
//
// sourceRevision 是这版凭据的**来源身份代际 K**（`AccountCredential.IdentityRevision`，
// 与凭据列同一次快照读）。条目把它记下来供资源归属判断（`supersededBy` /
// `invalidateOlder`），但**事件不以它为来源**：请求产生的事件用它自己准备时冻结的
// K（`Prepared.srcRev`），Auth 内部回调用构造那份 Auth 的凭据版本。0 = 来源未知
// （无 Selection 调用面）。
//
// sourceFailureEpoch 是同一份快照里的判决代际 E（`AccountCredential.FailureEpoch`）：
// 与 K **同批**落到条目上，凭据自身的事件以它作判决围栏（否则 recover 之后到达的
// 判死帧围不住）。E 改变不触发重建（凭据内容没变），但复用时会**单调抬升**条目上的
// 值——recover 之后同签名快照必须让条目看见新判决环境（`promoteEntryVersion`，B2）。
//
// 重建即整条目弃用旧资源：旧条目的 client 桶全部摘除并在**锁外**关闭——它们载着旧
// auth，留着就是"新凭据的请求被旧 client 送出去"。旧桶随死条目一起变得不可达，
// 所以即使在飞请求随后往旧句柄里写，也进不了任何活路径。构造失败时旧条目保留
// （不覆盖），错误由调用方锁外上报。
func (t *ClientTable) Entry(accountID int64, sig credKey, sourceRevision, sourceFailureEpoch int64, build func(*codexEntry) (codexsdk.Auth, error)) (*codexEntry, error) {
	t.mu.Lock()
	// 复用条件只有**凭据签名兼容**（`credSigReusable`：同一份凭据内容 ⇒ 同一个
	// Auth/连接池）。摘要零值 = 未知维度（§D4）：额度/健康/管理台这些**没有租借**的
	// 调用面拿不到摘要，它们与数据面必须复用同一个条目——否则同一条目在两个面之间
	// 反复重建（连接池/单飞/Auth 轮转状态全部作废），更糟的是旧条目上的轮转回写会被
	// `isCurrent` 判成陈旧而永久丢弃（DB 停在旧 AT 上，正是生产 403 不收敛的形状）。
	// 来源 K 随之**单调抬升**而不是触发重建：
	//   - 同签名 + 更大的 K = 不动凭据内容的身份写入（base_url/template_id/installation）
	//     ⇒ 内容没变，资源归属按新 K 才正确（否则该条目会被同代的构造失败当成更旧）；
	//   - 无版本调用面（K=0）先建出条目时，首个带 K 的请求把它抬上来即可——不必为
	//     "补一个标量"重建 Auth/关连接池。
	if old := t.entries[accountID]; old != nil && credSigReusable(old.sig, sig) {
		promoteEntryVersion(old, sourceRevision, sourceFailureEpoch)
		t.mu.Unlock()
		return old, nil
	}
	e := &codexEntry{accountID: accountID, sig: sig, clients: make(map[clientKey]*codexsdk.HTTPClient)}
	e.srcRev.Store(sourceRevision)
	e.failureEpoch.Store(sourceFailureEpoch)
	auth, err := build(e)
	var dropped []*codexsdk.HTTPClient
	if err == nil {
		e.auth = auth
		dropped = takeBucketsLocked(t.entries[accountID])
		t.entries[accountID] = e
	}
	t.mu.Unlock()
	closeWSIdleConns(dropped)
	return e, err
}

// promoteEntryVersion 复用分支的**单调抬升**：K 与 E 同纪律，只写更大的值。
//
//   - K（来源身份代际）：复用分支的两个来源（同签名快照、零摘要调用面）都可能带来
//     更新的 K。抬升**只改资源归属与条目自身的轮转回写**：在飞请求的判死仍是那一版
//     请求自己的事实（`Prepared.srcRev`，不随抬升变化），所以抬升不会把旧判决升格成
//     新身份。轮转变的是条目自己的令牌，按抬升后的 K 落库才是对的（否则 K 前进一次
//     就让该条目的轮转永久被判陈旧）。
//   - E（判决代际，upstream-error-attribution B2，用户裁决）：recover 之后凭据内容没变
//     ⇒ 条目照旧复用，但判决环境已经换代；不抬 E 的话条目会一直带着 recover 之前的 E，
//     Auth 回调级判决（凭据自身的证据，读条目当前 E）全被 `FailAccountCAS` 的 E guard
//     拒掉——该失效的账号永远失效不了。
//
// 与 K 一样只看"更大"：小 E 快照不得把条目上的观测值回退。调用方持表锁。
func promoteEntryVersion(e *codexEntry, sourceRevision, sourceFailureEpoch int64) {
	if e == nil {
		return
	}
	if sourceRevision > e.srcRev.Load() {
		e.srcRev.Store(sourceRevision)
	}
	if sourceFailureEpoch > e.failureEpoch.Load() {
		e.failureEpoch.Store(sourceFailureEpoch)
	}
}

// Client 取 (条目 × 出口 × responses 传输) 的 HTTPClient，缺失则用 build 懒构造。
//
// e 是调用方当前持有的条目句柄。桶挂在条目上，所以：
//   - 条目已被替换/移除时，本次写入只落在**死条目自己的 map**（对其他人不可见）：
//     迟到的旧 auth 不会被任何后续请求命中；
//   - 账号移除后不存在"账号级"可复用桶，重新加回时是全新条目。
//
// 请求路径**只取/建，不回收**：历史出口摘要由配置批次（ApplyBatch）摘（键空间随
// 规格版本增长，TTL 只管连接不管这张表），单个请求无权按一次调用推断全局活跃集。
// 摘表在锁内、Close 在锁外；并发持有旧 client 指针的在飞请求不受影响（它们只失去
// 共享的空闲连接池，下一条连接自己重拨）。
func (t *ClientTable) Client(e *codexEntry, key clientKey, build func() *codexsdk.HTTPClient) *codexsdk.HTTPClient {
	if t == nil || e == nil {
		return build()
	}
	t.mu.Lock()
	if e.clients == nil {
		e.clients = make(map[clientKey]*codexsdk.HTTPClient)
	}
	if c := e.clients[key]; c != nil {
		t.mu.Unlock()
		return c
	}
	c := build()
	e.clients[key] = c
	t.mu.Unlock()
	return c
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
func (t *ClientTable) ApplyBatch(batch domain.ResourceBatch) {
	if t == nil || batch.Gen == 0 {
		return
	}
	var dropped []*codexsdk.HTTPClient
	t.mu.Lock()
	if batch.Gen <= t.appliedGen {
		t.mu.Unlock()
		return
	}
	// 先推进围栏再做动作：动作本身可能耗时（桶摘除），而围栏是"这一版已生效"的
	// 唯一判据——迟到的旧批次必须在看到新号的第一时间就被拒。
	t.appliedGen = batch.Gen
	for _, d := range batch.Directives {
		switch d.Action {
		case domain.ResourceDelete:
			e := t.entries[d.AccountID]
			if e == nil {
				continue
			}
			delete(t.entries, d.AccountID)
			dropped = append(dropped, takeBucketsLocked(e)...)
		case domain.ResourceRetain:
			if e := t.entries[d.AccountID]; e != nil {
				dropped = append(dropped, pruneBucketsLocked(e.clients, d.Keep)...)
			}
		}
	}
	t.mu.Unlock()
	closeWSIdleConns(dropped)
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

// pruneBucketsLocked 摘除不在保留集里的桶并返回它们（调用方持锁、锁外关闭）。
// 保留集由配置权威给出（含它认可的直连键）；**只看 proxy 维**：同出口换传输是
// 合法变体，旧桶不得因此误删。
func pruneBucketsLocked(m map[clientKey]*codexsdk.HTTPClient, keep []domain.EgressResourceKey) []*codexsdk.HTTPClient {
	if len(m) == 0 {
		return nil
	}
	var dropped []*codexsdk.HTTPClient
	for k, c := range m {
		if slices.Contains(keep, k.proxy) {
			continue
		}
		dropped = append(dropped, c)
		delete(m, k)
	}
	return dropped
}

// takeBucketsLocked 摘空一个条目的桶并返回（调用方持锁、锁外关闭）。map 本身保留
// （不置 nil）：死条目的迟到写入仍然安全地落在这张已经无人可达的表里。
func takeBucketsLocked(e *codexEntry) []*codexsdk.HTTPClient {
	if e == nil || len(e.clients) == 0 {
		return nil
	}
	out := make([]*codexsdk.HTTPClient, 0, len(e.clients))
	for k, c := range e.clients {
		out = append(out, c)
		delete(e.clients, k)
	}
	return out
}

// RetireThread 退役该账号**当前条目**全部 client 上某线程的空闲 WS 连接（线程退休 /
// 重载丢槽的唯一出口）。摘表在 SDK 内部完成、terminate 也在那儿——本方法只在**锁外**
// 把桶快照出来再逐条调用（scheduler.Config.RetireThread 的实现）。
//
// 前置条件由会话池保证：调用时该 threadKey 不可能有在飞 exchange（会话被租借独占，
// 退休发生在该请求 Close 归还之后），所以只需摘 idle。
//
// **边界**：只看**当前条目**的桶。条目被替换/移除时若有在飞请求仍持有死句柄，它随后
// 新开的连接不在任何 retire/close 的触达面里——只由 SDK 的 idle TTL 时间有界回收。
// 规模有界（≤ 死句柄数 × 1 桶），且死句柄的连接不会被任何后续请求复用（桶不可达）。
func (t *ClientTable) RetireThread(accountID int64, threadKey string) {
	if t == nil || threadKey == "" {
		return
	}
	t.mu.Lock()
	var clients []*codexsdk.HTTPClient
	if e := t.entries[accountID]; e != nil && len(e.clients) > 0 {
		clients = make([]*codexsdk.HTTPClient, 0, len(e.clients))
		for _, c := range e.clients {
			clients = append(clients, c)
		}
	}
	t.mu.Unlock()
	for _, c := range clients {
		c.RetireThread(threadKey)
	}
}
