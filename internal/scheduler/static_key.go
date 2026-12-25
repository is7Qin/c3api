// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"sort"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// planKeyFlags 是 planKey 里决策布尔**显式打包**的位集合。
//
// 多枚布尔只占一个字节；planKey 与缓存投影共用同一类型。snapshotStatic
// 内仅有 8B 余量，再增加字段要同时守住叶子与计划键尺寸门。
//
// 若靠「三枚 bool 相邻」，那条要求是**编译器对齐规则的副产品**而不是类型设计：
//   - 把 bool 换成语义等价的 uint8 两状态枚举——内存一字不差——就会红；
//   - 而任意一次字段重排（例如 failureEpoch int64 缩成 int32 塞进 4B 洞）尺寸门禁
//     全绿，它只钉结果数字，锁不住「为什么是这个数字」。
//
// 把占用做成**类型**之后，这条要求才是可写的、可被一条门禁证明的
// （unsafe.Sizeof(planKeyFlags(0)) == 1），且与字段的**语义顺序**彻底解耦：读点
// `k.flags = k.flags.with(...)` 各自留在**产生该事实的那一段代码里**（enabled /
// routable 在账号段，stripImageTools 在模板分支），谁也不为凑字搬家。零值 = 全清；
// `==` 仍可比较（uint8）。
//
// 为什么三位挤在**一个**字段而不是拆成「账号侧 flags + 模板侧 flags」两个 uint8：
// 结构体布局决定，不是偏好。`proxyDigest [16]byte` 结束于 off=120，它尾部因 8B 对齐
// 只留下**一个** 1B 槽，恰好够一枚 planKeyFlags（现占 off=120，下一个字段在 128）；
// 第二枚字节塞不进去，只能把 credentialType 挤到 off=136 或吃掉结构体尾部的 padding。
// 实测（HEAD 与基线 75380e98 各试一次）：拆成两枚 uint8 后 planKey 分别从 384 / 392
// 涨到 **392 / 400**，各多付一个整字。位集合留在一个字段里，两边的**语义归属**由
// 声明表与读路径登记表表达（static_key_test.go 的 declaredPlanKeyFields、
// static_read_closure_test.go 的 `$S.tpl.StripImageTools` 行），不靠字段位置表达。
type planKeyFlags uint8

// planKey 的位定义。值即 planKey 里的比较单位：一位一变 ⇒ 键不等 ⇒ 换新叶。
const (
	// planKeyEnabled 账号 enabled（§5.5 的 enabled 行）。
	planKeyEnabled planKeyFlags = 1 << iota
	// planKeyRoutable 唯一可用性决策位（spec §3.4/§4.1/§4.7）：enabled ∧（未绑定 ∨
	// 绑定可用），由 newSnapshotStatic 一次定型。
	planKeyRoutable
	// planKeyStripImageTools 模板侧的图片工具剥离开关（§5.5b 的 StripImageTools 行）。
	planKeyStripImageTools
	// The effective URL alone cannot distinguish inheritance from an
	// account override equal to the template URL. That change must fence old plans.
	planKeyManagedFiles
	// 账号被禁用时 routable 恒为 false，但资源批仍须观察出口可用性变化。
	planKeyNoPrimary
)

// has 报告 f 是否置位（零分配、可内联）。
func (f planKeyFlags) has(bit planKeyFlags) bool { return f&bit != 0 }

// with 返回置上 bit 后的位集合（值语义：不改接收者，可内联）。
func (f planKeyFlags) with(bit planKeyFlags) planKeyFlags { return f | bit }

// planKey 是编译计划/决策的有效性判据（值语义）：已编译候选在预留与复用
// 检查中比较的是它，不是叶子指针。字段集 = 计划的全部静态输入——门禁与
// Selection 装配从当前叶读到的每个静态事实都落在这里；反之，落在 payloadKey
// 的载荷变化只换新叶子内容，不作废在途计划。
//
// 比较规则第 2 项（`CandidateFingerprint` 本身按值比较）在这里**未接线**：
// 它按值覆盖 accountID/templateID/credential_type/生效 baseURL/stripImageTools/
// 上游鉴权键/凭据摘要/installation_id/codexAccountID，这些事实**均已逐项**落在
// 下列字段里（provider 身份事实与凭据原文折叠为 factsDigest：FactsDigest），

// 故覆盖面无缺口。
//
// **provider 事实不再逐项命名**（U40）：`codexAccountID` / `codexInstallation` /
// `codexEmail` / `bpsProfileDigest` / `credentialPairDigest` 五枚按 provider 命名的
// 字段折叠成一枚 `factsDigest`（字段数 26 → 22）。加 provider 只改 ProviderFacts 的
// 槽位与编码段，本结构体的字段数恒定——provider 知识不再长进调度核心键的形状里。
// `codexEmail` 顺手删掉：它不是决策输入（domain.CandidateFingerprint 的 hashFields
// 实参清单里从来没有它），此前唯一的作用是「改 email 白重建一枚叶子」。
//
// 两枚 struct 都只含值语义字段（标量 / `[32]byte` 摘要 / `planKeyFlags`），`==`
// 仍是唯一算子（沿用 static_key_test.go 的反射守卫）。各决策布尔只占
// `planKeyFlags` 里的一位——理由见该类型的注释。
type planKey struct {
	// --- §5.5 账号侧（静态快照消费 = 是） ---
	accountID  int64
	name       string
	templateID int64
	baseURL    string // 生效 baseURL：账号覆盖优先，否则模板值（覆盖率最广，同时覆盖 §5.5 的 base_url 行与 §5.5b 的 Template.BaseURL 行）
	// 声明表里的 upstream_key 行不单独占字段：它**只**因会把凭据身份换掉而进键，
	// 该语义由 factsDigest 承载（上游鉴权键是它的段 4，见 static_facts.go）。
	// 改前它是独立的 string 字段，U39 把它与 pat 原文一起折叠为凭据 pair 摘要，
	// U40 再把那枚摘要并入 factsDigest。
	maxConcurrency           int
	cacheDomain              string // 规范化：nil 与 "" 对消费者等价（cacheDomainForAccount）
	upstreamCostMultiplierBp int
	identityRevision         int64 // K（spec §5.5 注：K 会进编译事实/候选/wire）
	// failureEpoch 判决代际 E（spec 2026-11-28 §4.7）。**与 K 同构地进键**：
	// leaseToken 在预留认领时从当前叶读它（attempt_plan_reservation.go 的
	// `failureEpoch: curAv.acc.FailureEpoch`），而本节开头的字段集定义就是
	// 「Selection 装配从当前叶读到的每个静态事实都落在这里」——E 是静态输入，
	// 就必须进键，没有第二种读法。
	//
	// 为什么不能只靠 FailAccountCAS 的 E guard：E 推进**不碰**任何原本在键里的字段
	// （fail/recover 只写 failed_at / failure_source / lifecycle_revision 与 E；而
	// C 从不在键内）。若 E 不入键，则"只改 E"的两次重载 key 判等 ⇒ 复用旧叶 ⇒
	// 快照带着**旧 E** 进调度 ⇒ 事件的 ExpectedFailureEpoch 停在旧值 ⇒ 该账号此后
	// 所有真实判死都会被自己那张过期快照判成 stale（"该失效却没失效"），直到某个
	// 进键字段偶然变化为止。guard 挡得住陈旧判决**落库**，挡不住快照**生产**陈旧
	// 判决——后者只能由键来挡。
	//
	// 代价**不是**"与 K 同一笔账"（早先这么写是粉饰，已更正）。两者频率差一个量级：
	//   - K 只在**管理面身份写入**时推进（人工操作、低频，spec §2.1）；
	//   - E 在**每一次 fail 与每一次 recover**上推进，而一次上游 401 就能触发 fail。
	// 所以 E 的换叶频率由上游错误率决定，不是由人决定的。
	//
	// 但**每次换叶没有重编译代价**（早先写成"760B 分配 + 一次计划重编译"是错的，
	// 已实测更正）：`buildSnapshots` 对每个账号**无条件**调 `newSnapshotStatic`
	// （scheduler.go 的构建循环），`sameStatic` 命中只是省掉一次 `static.Store(av)`
	// ——那是一次指针写，不是省掉建叶。实测 2000 个同模板账号：
	//   E 全不变 5.06ms / 2,336,850 B；E 全 +1 4.52ms / 2,384,808 B
	// ⇒ 每账号增量 24 B、时间在噪声内。计划重编译由 `compileOnce` 的窗口/摘要信号
	// 触发，**与 E 无关**。
	//
	// 另外，批量 fail 在生产里也不会引发批量重载：失效没有对应的 invalidation
	// 失效类别（不存在 `KindAccounts`），写库后由下一次任意 reload 按 `failed_at`
	// 自然收敛。故本字段不进键带来的风险（陈旧判决被生产出来）远大于它实际付出的代价。
	failureEpoch int64
	// supplierUserID 供应商归属（spec 2026-10-09 §2.5/§4.6）：**非身份类**
	// （归属变更不推进 K），但它是**供给准入门**的静态判据——带归属账号在财务
	// 快照未就绪时不得入选调度。落在键内使归属变更换新叶子 ⇒ 预留谓词读到的是
	// 当前归属（否则叶子复用会带来陈旧归属读，正是静态读闭包门要防的缺陷）。
	supplierUserID int64
	// proxyDigest 覆盖完整出口配置和独立的资源凭据代际（见 digestEgress）。
	// K 只证「变过」，不能替代配置事实；中间项的启停、规格变化甚至不推进 K。
	proxyDigest [16]byte
	// flags 账号侧的两枚决策布尔 + 模板侧的 stripImageTools，**显式打包**成位集合
	// （1 字节；理由见 planKeyFlags 的注释）。
	//
	// 为什么 routable 必须进键：代理 `enabled` 翻转**不碰任何账号字段**（proxy 行
	// 自己变了，account 的 K/C 都不动）。若只有 proxyDigest 而没有这一位，「同一个
	// spec、可用性从 true 变 false」的两次重载会键判等 ⇒ 复用旧叶子 ⇒ 旧叶子仍带着
	// 「可派发」的结论继续入选。它是 K 与 proxyDigest 之外的**第三个变化源**，必须
	// 独立入键。派生规则：enabled ∧（未绑定 ∨ 绑定可用），由 newSnapshotStatic 一次定型。
	//
	// 为什么 stripImageTools 的位**也**落在这一个字段里、而它的语义归属仍是模板侧：
	// 打包是**表示**层的决定（省一个 8B 字），归属是**语义**层的决定（它来自
	// `tpl.StripImageTools`，与 credentialType / *Digest 那一组同源）。两件事互不
	// 约束——这正是 planKeyFlags 存在的意义：不必为了凑字而把字段搬离它该在的分组。
	// static_key_test.go 的声明表按**语义**分组，本字段出现在账号侧是因为账号侧
	// 有两枚布尔；模板侧那一位的读点与归属见 newSnapshotStatic 的模板分支。
	flags planKeyFlags

	// --- 凭据面消费子集（决策输入部分） ---
	//
	// 这一面改前是五枚按 provider 命名的字段（codexAccountID / codexInstallation /
	// codexEmail / bpsProfileDigest / credentialPairDigest），本单元全部折叠进
	// 结构体末尾的 factsDigest。它们读到的静态事实**一条都没少**——读路径仍全在
	// newSnapshotStatic，只是落点从五枚字段换成同一枚摘要（静态读闭包门禁的
	// 「键字段集 ≡ 消费字段集」因此仍是 22 项的相等断言，不是放宽）。

	// --- §5.5b(1) 模板侧源字段（I 不覆盖的那些） ---
	credentialType   credential.Type
	modelsDigest     [32]byte
	formatModelsKey  [32]byte
	supportedFormats [32]byte
	modelMappingKey  [32]byte
	// upstreamPathsKey custom 的出站上游修饰摘要（credential_type=custom 专用；
	// 字段名保留，语义扩为 TemplateUpstream = 逐格式路径 + request_patch，spec
	// custom-request-patch §6：合并进既有 32B 槽位，不新增第 6 枚摘要）。
	// 路径直接决定上游 URL、patch 直接决定出站报文——任一变化都必须换新计划，
	// 否则旧计划继续打到旧端点/带着旧 patch。
	upstreamPathsKey [32]byte
	// codexResponsesTransport 模板的 Responses 出站传输（Codex 直连与转换、BPS 直连）。
	// 归一取 Key()：""/"http" 同键，"ws" 独立键，非法值折默认面。
	//
	// 为什么必须进键：`sameStatic := staticKeyOf(oldAv) == staticKeyOf(av)` 命中时
	// 整片静态叶子被复用，`reserveOnView` 从 `cur.static.Load()` 读 `curAv.tpl`
	// ⇒ 键里没有该维度时，模板把开关改成 ws 之后仍然读旧 `tpl`，**开关永远不生效**。
	codexResponsesTransport string

	// --- §5.5 group_ids 行（Slice 类事实以规范序摘要入键） ---
	groupIDsDigest [32]byte

	// factsDigest 是「provider 身份事实 + 凭据原文」的 32 字节摘要（U40）：
	// 取代 codexAccountID / codexInstallation / bpsProfileDigest /
	// credentialPairDigest，并删掉死字段 codexEmail。加 provider 只改
	// ProviderFacts 的槽位与编码段，本结构体字段数恒定。
	//
	// 摘要**不承载「哪个事实变了」**：凭据轮转与身份变更在摘要上不可区分。
	// 这是有意的——两者都只要求「换新叶子」；OAuth 令牌轮转走 payloadKey，
	// 身份变更走 K。
	//
	// 为什么它仍在**末尾**：`==` 对结构体按字段逐个比，32 字节定长数组是这里最贵
	// 的单字段比较；放末位后，凡在其它维度上就能判"不等"的分支（如组归属变更）
	// 永远不会付这笔钱。它与 $S.acc.UpstreamKey / $S.acc.Ext.CodexAccountID /
	// $S.acc.Ext.CodexPATKey / $S.installationID / $S.bpsProfileDigest 的映射关系
	// 不变（static_read_closure_test.go 的五条路径都指到这一枚字段），只是表示与
	// 位置变了。
	factsDigest [32]byte
}

// specOfDomain 把领域代理对象降为出口规格值（egressapi.Spec）——**唯一转换点已
// 下沉到 domain**（spec account-model-test §4.2：调度静态键与探测执行共用
// (*domain.Proxy).EgressSpec，不得在别处重新拼 scheme/host/port）。nil（未绑定）
// = 零值 Spec（摘要 = 空规格摘要，直连是一个确定状态，不是缺失）。
func specOfDomain(p *domain.Proxy) egressapi.Spec {
	return p.EgressSpec()
}

// cachedPlanKey 只保存派生字段；其余七个值字段已在同一片叶的 acc 中，
// planKeyOf 直接读取。省下的 64B 正好容纳账号尾项、凭据代际及集合指针。
type cachedPlanKey struct {
	baseURL, cacheDomain     string
	upstreamCostMultiplierBp int
	proxyDigest              [16]byte
	flags                    planKeyFlags
	credentialType           credential.Type
	tplDigests
	codexResponsesTransport     string
	groupIDsDigest, factsDigest [32]byte
}

// 出口资源身份：凭据代际 + 定宽有序的 (原始 ID, 规格键, 可用位)。
// 单项可用性已在 flags；无绑定且无独立代际沿用原直连摘要。
func digestEgress(id *int64, p *domain.Proxy, set *egressSet, epoch int64) [16]byte {
	if id == nil && set == nil && epoch == 0 {
		return specOfDomain(p).Key()
	}
	var buf [8 + domain.MaxAccountProxies*25]byte
	binary.BigEndian.PutUint64(buf[:], uint64(epoch))
	n := 8
	if set == nil {
		if id != nil {
			binary.BigEndian.PutUint64(buf[n:], uint64(*id))
		}
		key := specOfDomain(p).Key()
		copy(buf[n+8:], key[:])
		n += 24
	} else {
		for _, m := range set.members {
			binary.BigEndian.PutUint64(buf[n:], uint64(m.id))
			copy(buf[n+8:], m.key[:])
			if m.available {
				buf[n+24] = 1
			}
			n += 25
		}
	}
	digest := sha256.Sum256(buf[:n])
	return [16]byte(digest[:16])
}

// payloadKey 是只影响"叶子内容是否新鲜"的载荷：OAuth 访问令牌三元组只用于
// 上游鉴权（stableCredentialDigest 对 codex-oauth 返回常量，token/refresh/
// expiry 完全不进指纹），不是任何路由决策的输入。载荷变化必须换新叶子
// （SDK 拿到新 token，staticKey 变）但不得作废在途计划（planKey 不变）。
//
// 三枚明文字段（codexOAuthToken / codexOAuthRefresh / codexOAuthExpires）已折叠成
// 一枚 32 字节摘要（P3a）：键类型里不再出现凭据原文。摘要由 newSnapshotStatic 在
// **构造期一次定型**（payloadDigestOf），$S.payload 持有，payloadKeyOf 只读回——
// 比较路径因此不碰令牌原文，也不会因为源对象被就地改写而漂移。
//
// 摘要**不承载「哪个令牌变了」**：轮转只换叶子，不作废在途计划（那是 K 的职责）。
// [32]byte 是这里唯一允许的载体：[32]byte 可比较（`==` 仍是键的唯一算子），且与
// 其它事实族（factsDigest / groupIDsDigest）同一种表示。
type payloadKey struct {
	payloadDigest [32]byte
}

// staticKey 是快照静态事实的**可比较值类型**（spec §5.5b「结构保证」）：
// sameStatic := staticKeyOf(old) == staticKeyOf(new)，算子是 `==`。
//
// 叶子复用判据 = 决策输入 ∪ 载荷：凭据值（含 OAuth token）必须入键——否则
// 凭据轮转后键判等 ⇒ 复用旧叶 ⇒ 上游拿旧令牌 401（实测：
// TestInvalidateAccountReloadsExt 失败）。而「token 刷新不该改计划有效性」
// 由 planKey 承担：两件事不共用一个比较。
//
// §5.5b 比较规则第 6 项（快照容器完备性）：snapshotStatic 的每个字段都落入键或由
// 已比较项派生——acc → 账号侧行；tpl → 模板侧行；groupIDs → group_ids 行；
// gid → min(groupIDs) 纯派生（见 buildSnapshots）。
//
// **本类型必须不含任何指针/切片/映射字段**：含指针的 struct 仍然「可比较」，
// 但 `==` 对指针只比**地址**；键是每次重载重建的（buildSnapshots 每次 new
// snapshotStatic），只要键里有一个指向「该次重载新建对象」的指针（state.go 的
// tpl/Ext，routing_compiler_candidates.go 内嵌的 account/static），键就
// **恒不等** ⇒ 规则重新变惰性——即本 spec 要消灭的那个缺陷。Slice/Map 类事实一律
// 以**规范序 32 字节摘要**（[32]byte，kind = reflect.Array，保持 struct 可比较）入键。
// 守卫见 static_key_test.go。
type staticKey struct {
	planKey
	payloadKey
}

// tplDigests 是模板侧的 5 项摘要——**只**依赖模板内容，与账号/组归属无关
// （缓存单位是"一枚模板对象"，混进任何账号侧事实都会让同模板的第二个账号
// 读到第一个账号的结果）。
//
// upstreamPathsKey 一位承载 **TemplateUpstream 整体**（Paths + Patch，
// custom-request-patch §6）：仍 5 项 [32]byte，不新增摘要字段/字节。
type tplDigests struct {
	modelsDigest     [32]byte
	formatModelsKey  [32]byte
	supportedFormats [32]byte
	modelMappingKey  [32]byte
	upstreamPathsKey [32]byte
}

// templateDigestCache 是**一次 reload / 一个失效批次**作用域内的模板摘要表。
// 键 = *domain.Template 指针：第一步（35142e74）之后，同一次载入里同一个
// template_id 只有一枚 domain 对象，指针因此是免费且精确的键（templateID 在
// 手工夹具里会撞——同 ID 不同内容不得合并，见 build_routes_equiv_test.go）。
//
// 生命周期必须与作用域同寿，不能更长：摘要是模板内容的函数。跨作用域复用
// 同一张表，模板对象一旦被换内容（或同 ID 换了一枚新对象），命中就返回**陈旧
// 摘要** ⇒ planKey 与指针内容分叉 ⇒ 旧叶被复用而消费者读到新内容。作用域 =
// 一次构建，与批次的载入会话同寿命（scheduler 侧是 batchState；会话自持的模板表
// 在实现包内，scheduler 看不见它）。
//
// 计数器是验收仪器（spec §4.3）：misses = 不同模板数，hits = 构造次数 − 不同
// 模板数。没有它们，"收下缓存但从不读"（cheat_noop）会让全部不变量绿。
type templateDigestCache struct {
	entries map[*domain.Template]tplDigests
	hits    int
	misses  int
}

// newTemplateDigestCache 建一张空的摘要表。写成 var 而非 func **只为**让验收
// 用例抓住 invalidateGroupsLocked 内部建的那一张：批次作用域无法从外部观测，
// :188/:245 若漏传缓存，唯一可观测面就是命中数少一截。生产路径从不改写它。
var newTemplateDigestCache = func() *templateDigestCache {
	return &templateDigestCache{entries: make(map[*domain.Template]tplDigests)}
}

// newSnapshotStatic 是 snapshotStatic 的**唯一构造函数**：一次派生全部键摘要
// 并随不可变叶持有。派生**内联**在本函数内（不得抽
// 独立函数——否则静态读闭包门禁的读者归属变为该函数名）；先组装局部 k 再**单次**
// av.key = k 赋值（不得逐字段写 av.key.x = …，否则门禁新增 $S.key.* 读路径）。
// tpl 可为 nil：模板侧摘要取零值（保留零键契约，不 panic）。
// digests 可为 nil：nil = 逐次计算（不缓存、不计数，既有语义逐字节不变）；非 nil =
// 该作用域内每枚模板只派生一次（5 项摘要占每叶 214 allocs 的 209）。
//
// 生效 baseURL 与编译器同源（routing_compiler_candidates.go 的 baseURL 派生）：模板
// 值为底，账号覆盖非空时优先。两者必须是同一套优先级，否则判据会在编译器认为
// 「变化了」的场景下判等（或反之），复用分支与编译事实就此分叉。
//
// eg 已在装载期解析，候选资格与业务出口可用性同源。
func newSnapshotStatic(acc domain.Account, tpl *domain.Template, groupIDs []int64, eg accountEgress, digests *templateDigestCache) *snapshotStatic {
	// BPS 的持久代际在账号行，随本叶独有的 Ext 交付，不能改写其它叶共享的源指针。
	if acc.Ext != nil && tpl != nil && credential.ChannelOf(tpl.CredentialType) == credential.ChannelBPS {
		ext := *acc.Ext
		ext.BPSAuthEpoch = acc.BPSAuthEpoch
		acc.Ext = &ext
	}
	av := &snapshotStatic{acc: acc, tpl: tpl, groupIDs: append([]int64(nil), groupIDs...),
		egress: eg.client, egressSet: eg.set, egressOK: eg.primaryOK}
	av.routable = av.acc.Enabled && av.egressOK
	// 会话路径的两项账号级事实同样构造期定型（预留只拷字段，零分配）。仅 Codex
	// 凭据填：非 Codex 面不走会话簿，零值即"无会话路径事实"。
	if av.tpl != nil && credential.ChannelOf(av.tpl.CredentialType) == credential.ChannelCodex {
		av.cacheDomain = cacheDomainForAccount(av.acc.ID, av.acc.CacheDomain)
		av.installationID = installationIDOf(av.acc.Ext)
	}
	// BPS profile 摘要：类型门与 ext 判空都在 domain.BPSProfileDigest 内（非 BPS
	// 账号残留的 profile 不算摘要）。tpl == nil 时不调用——没有模板就没有类型。
	if av.tpl != nil {
		av.bpsProfileDigest = domain.BPSProfileDigest(av.tpl.CredentialType, av.acc.Ext)
	}
	// 载荷摘要：三枚凭据原文的读点**只在这里**（P3a）。改前它们在 payloadKeyOf 里
	// 逐次读——那与"构造期缓存"直接矛盾（缓存写了没人读，且每次比较都要付一遍明文
	// 解引用）。搬进来之后，"调度包里只有构造函数读 OAuth 令牌"成为机械事实
	// （static_read_closure_test.go 的 payloadProjectionFuncs 是**双向相等**断言）。
	//
	// 空三元组也照样取摘要（ext == nil 与全空字段因此同键，沿用改前语义：nil 与
	// ptr("") 同键、nil expires 与 UnixNano 0 同键）。代价是一次 24B 前像的 sha256
	// ——构造期每叶一次，换来比较期零明文读。
	var (
		oauthToken   string
		oauthRefresh string
		oauthExpires int64
	)
	if ext := av.acc.Ext; ext != nil {
		oauthToken = derefString(ext.CodexOAuthToken)
		oauthRefresh = derefString(ext.CodexOAuthRefreshToken)
		if ext.CodexOAuthExpiresAt != nil {
			oauthExpires = ext.CodexOAuthExpiresAt.UnixNano()
		}
	}
	av.payload = payloadKey{payloadDigest: payloadDigestOf(oauthToken, oauthRefresh, oauthExpires)}
	var k cachedPlanKey
	// 生效 baseURL：优先级只在 domain.EffectiveBaseURL 里定义一次（路由的
	// AccountCandidateFingerprint 读的是同一个函数）。BPS 固定端点忽略账号覆盖；
	// tpl == nil 时账号覆盖仍然生效（零键形状的既有语义）。
	k.baseURL = domain.EffectiveBaseURL(av.tpl, &av.acc)
	// 凭据原文不再单独入键，但读点与改前逐行同源（闭包门禁把 `$S.acc.UpstreamKey`
	// 与 `$S.acc.Ext.CodexPATKey` 都登记到 factsDigest 上）：provider 身份事实与
	// 凭据原文在下面合成一枚摘要，不再各占一枚字段。
	if av.acc.Enabled {
		k.flags = k.flags.with(planKeyEnabled)
	}
	k.cacheDomain = normalizeCacheDomain(av.acc.CacheDomain)
	k.upstreamCostMultiplierBp = domain.MultBp(av.acc.UpstreamCostMultiplierBp)
	k.proxyDigest = digestEgress(av.acc.ProxyID, av.acc.Proxy, av.egressSet, av.acc.BPSAuthEpoch)
	if !av.egressOK {
		k.flags = k.flags.with(planKeyNoPrimary)
	}
	if av.routable {
		k.flags = k.flags.with(planKeyRoutable)
	}
	// provider 事实：**读点全部在这里**（编码器只吃已读好的值，见 static_facts.go）。
	// 三个来源各有归属，没有一个是从已删字段里"顺手拿"的：
	//   - channel：模板凭据类型的通道投影（tpl == nil ⇒ 零值 ChannelStaticKey，
	//     与表外类型落同一面，沿用改前 tpl == nil 的"非 BPS"语义）；
	//   - installation：$S.installationID 叶标量（构造期只在 codex 通道定型）；
	//   - bpsProfileDigest：$S.bpsProfileDigest 叶标量（域函数已按类型门判过）。
	// PAT 仍只在非 BPS 形状进键（BPS 分支从来不读它）——该分支差异与改前逐字节
	// 一致，只是落点从独立字段变成摘要的一段。
	facts := ProviderFacts{
		Channel:          credential.ChannelStaticKey,
		InstallationID:   av.installationID,
		BPSProfileDigest: av.bpsProfileDigest,
	}
	if av.tpl != nil {
		facts.Channel = credential.ChannelOf(av.tpl.CredentialType)
	}
	var credentialPAT string
	if ext := av.acc.Ext; ext != nil {
		facts.CodexAccountID = derefString(ext.CodexAccountID)
		if facts.Channel != credential.ChannelBPS {
			credentialPAT = derefString(ext.CodexPATKey)
		}
	}
	// 上游键无条件参与（与改前一致）。
	k.factsDigest = FactsDigest(facts, av.acc.UpstreamKey, credentialPAT)
	if tpl := av.tpl; tpl != nil {
		k.credentialType = tpl.CredentialType
		av.transport = domain.TransportFor(tpl.CredentialType, tpl.Upstream)
		if av.acc.BaseURL == nil && tpl.SupportsManagedFiles() {
			k.flags = k.flags.with(planKeyManagedFiles)
		}
		if tpl.StripImageTools {
			k.flags = k.flags.with(planKeyStripImageTools)
		}
		// 模板侧 5 项摘要：作用域内每枚模板只算一次。命中路径必须与逐次计算
		// **逐字节**相同；miss 分支就是 nil 语义本身（同一份代码，不另写一份）。
		d, hit := tplDigests{}, false
		if digests != nil {
			d, hit = digests.entries[tpl]
		}
		if !hit {
			d = tplDigests{
				modelsDigest:     digestStrings(tpl.Models),
				formatModelsKey:  digestFormatModels(tpl.FormatModels),
				supportedFormats: digestFormats(tpl.SupportedFormats),
				modelMappingKey:  digestModelMapping(tpl.ModelMapping),
				upstreamPathsKey: digestTemplateUpstream(tpl.Upstream),
			}
			if digests != nil {
				digests.entries[tpl] = d
			}
		}
		if digests != nil {
			if hit {
				digests.hits++
			} else {
				digests.misses++
			}
		}
		k.tplDigests = d
		k.codexResponsesTransport = tpl.CodexResponsesTransport.Key()
	}
	k.groupIDsDigest = digestInt64s(av.groupIDs)
	av.key = k
	return av
}

// planKeyOf 仅在装载、编译期将缓存摘要与同一片叶的账号值拼成完整计划键。
// 预留沿用编译事实，不逐请求重建。nil 仍表示首轮无旧叶。
func planKeyOf(av *snapshotStatic) planKey {
	if av == nil {
		return planKey{}
	}
	k := av.key
	return planKey{
		accountID: av.acc.ID, name: av.acc.Name, templateID: av.acc.TemplateID,
		maxConcurrency: av.acc.MaxConcurrency, identityRevision: av.acc.IdentityRevision,
		failureEpoch: av.acc.FailureEpoch, supplierUserID: av.acc.SupplierUserID,
		baseURL: k.baseURL, cacheDomain: k.cacheDomain, upstreamCostMultiplierBp: k.upstreamCostMultiplierBp,
		proxyDigest: k.proxyDigest, flags: k.flags, credentialType: k.credentialType,
		modelsDigest: k.modelsDigest, formatModelsKey: k.formatModelsKey, supportedFormats: k.supportedFormats,
		modelMappingKey: k.modelMappingKey, upstreamPathsKey: k.upstreamPathsKey,
		codexResponsesTransport: k.codexResponsesTransport, groupIDsDigest: k.groupIDsDigest, factsDigest: k.factsDigest,
	}
}

// payloadKeyOf 由快照静态视图读取**构造期缓存**的载荷摘要（$S.payload）：零调用、
// 零 $S.acc 路径。av 为 nil（首轮无旧快照）时返回零值键。
//
// 它不再派生任何东西——这是 P3a 的全部意义：载荷判据在叶构造时定型一次，比较期
// 只是读回一枚 [32]byte（改前是每次比较都解引用三枚明文字段）。
func payloadKeyOf(av *snapshotStatic) payloadKey {
	if av == nil {
		return payloadKey{}
	}
	return av.payload
}

// staticKeyOf 由快照静态视图派生比较键。av 为 nil（首轮无旧快照）时返回零值键；
// 零值键只在两侧都为空时相等（首轮无复用分支，oldByID 为空 map）。
//
// 两枚子键从**同一份**快照派生，字段归属只声明一次：planKeyOf 读决策输入（含
// 构造期定型的 factsDigest），payloadKeyOf 读载荷摘要（$S.payload）。两枚都是缓存
// 读回——本函数体内不存在任何摘要计算（sha256 / FactsDigest / payloadDigestOf），
// 这条由 payload_digest_gate_test.go 的 H1（AST 门禁）机械保证：谁在这里现场算
// 摘要，谁就把"构造期一次定型"变成了"比较期再次派生"，键与叶会从两条路径分叉。
//
// 普通直连保留既有独立规格校验。绑定和独立凭据代际使用完整缓存键，
// 仅凭首项重算会覆盖其余成员并错误复用旧叶。
func staticKeyOf(av *snapshotStatic) staticKey {
	k := staticKey{planKey: planKeyOf(av), payloadKey: payloadKeyOf(av)}
	if av != nil && av.acc.ProxyID == nil && av.egressSet == nil && av.acc.BPSAuthEpoch == 0 {
		k.planKey.proxyDigest = specOfDomain(av.acc.Proxy).Key()
	}
	return k
}

// normalizeCacheDomain 把 nil 与 "" 归并为同一个空串：cacheDomainForAccount
// （cache_affinity.go 的 cacheDomainForAccount）对二者都回私有域，消费者等价 ⇒ 键不得制造比
// 消费面更细的差异。
func normalizeCacheDomain(d *string) string {
	if d == nil {
		return ""
	}
	return *d
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// digestStrings 对字符串列表取规范序摘要（先排序，再长度前缀串联，最后 sha256）。
func digestStrings(items []string) [32]byte {
	cp := append([]string(nil), items...)
	sort.Strings(cp)
	return digestParts(len(cp), func(i int) []byte { return []byte(cp[i]) })
}

// digestInt64s 对 int64 列表取规范序摘要（排序 + 长度前缀串联 + sha256）。
func digestInt64s(items []int64) [32]byte {
	cp := append([]int64(nil), items...)
	slices.Sort(cp)
	var buf [8]byte
	return digestParts(len(cp), func(i int) []byte {
		binary.BigEndian.PutUint64(buf[:], uint64(cp[i]))
		return buf[:]
	})
}

// digestFormats 对格式列表取规范序摘要（排序按字符串序，与域内 SupportedFormats
// 的元素语义一致）。
func digestFormats(items []domain.RequestFormat) [32]byte {
	cp := append([]domain.RequestFormat(nil), items...)
	slices.Sort(cp)
	return digestParts(len(cp), func(i int) []byte { return []byte(cp[i]) })
}

// digestFormatModels 对 format → 模型列表映射取规范序摘要：键排序，值列表各自
// 排序，键与每个元素都带长度前缀，防「键值边界」歧义。
func digestFormatModels(m map[domain.RequestFormat][]string) [32]byte {
	if len(m) == 0 {
		return digestParts(0, nil)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, string(k))
	}
	sort.Strings(keys)
	// 每个键固定贡献「键 + 值个数」两个 part，每个值贡献一个 part；预先算好容量。
	n := 0
	for _, k := range keys {
		n += 2 + len(m[domain.RequestFormat(k)])
	}
	parts := make([][]byte, 0, n)
	for _, k := range keys {
		parts = append(parts, []byte(k))
		vals := append([]string(nil), m[domain.RequestFormat(k)]...)
		sort.Strings(vals)
		parts = append(parts, []byte(itoa(len(vals))))
		for _, v := range vals {
			parts = append(parts, []byte(v))
		}
	}
	return digestParts(len(parts), func(i int) []byte { return parts[i] })
}

// digestTemplateUpstream 对 custom 模板的**出站上游修饰**取规范序摘要
// （Paths + Patch 同槽，spec custom-request-patch §6 / 评审 oracle N2：合并进
// 既有 32B 槽位，不新增第 6 枚摘要字段）。
//
// 字节口径：
//   - Paths：键排序后每项贡献「键」「值」两个 part，配合 digestParts 的 8 字节
//     大端长度前缀消除拼接歧义（裸拼接会让 {"ab":"c"} 与 {"a":"bc"} 同摘要，
//     改路径后计划不失效）。与 P1 的 digestUpstreamPaths **逐字节一致**
//     （对 Paths-only 配置是同一个 part 序列 ⇒ 既有 golden 不动）。
//   - Patch：Patch.CanonicalBytes() 作为**一个** part 追加在 Paths 之后；
//     nil/空 patch ⇒ 不追加。part 个数与边界长度前缀共同保证 Paths 与 Patch
//     的任意组合互不撞车（追加项落在偶数个 path part 之后，计数不同即不同）。
//
// nil up、空 Paths、nil Patch 全部收敛到 digestParts(0, nil)——与 P2 前
// 「nil/空 UpstreamPaths map」摘要逐字节一致（未配置只有一种摘要形态）。
//
// **输入必须是读回/解析后的值**（spec §17.2 / P1 erratum）：CanonicalBytes 的
// 确定性只对内存中经 ParseRequestPatch 深归一之后的值成立；jsonb 读回会把 1e18
// 规范化为十进制（9007199254740993 逐字保留），Parse 幂等 ⇒ 同一份 DB 值每次读回
// 摘要相同。调用点传的是 repository.toDomainTemplate 的 custom 门**从 ent 读回后
// 重新 Parse** 的指针，绝不能用写入前 bytes——否则同一配置在写后与快照期算出不同
// 摘要（换叶抖动，spec §17.2）。
func digestTemplateUpstream(up *domain.TemplateUpstream) [32]byte {
	if up == nil {
		return digestParts(0, nil)
	}
	var keys []string
	if len(up.Paths) > 0 {
		keys = make([]string, 0, len(up.Paths))
		for k := range up.Paths {
			keys = append(keys, k)
		}
		sort.Strings(keys)
	}
	// nil Patch 走 nil-safe 的 CanonicalBytes（IsEmpty 处理 nil receiver）⇒ nil。
	patch := up.Patch.CanonicalBytes()
	n := len(keys) * 2
	if len(patch) > 0 {
		n++
	}
	if n == 0 {
		return digestParts(0, nil)
	}
	parts := make([][]byte, 0, n)
	for _, k := range keys {
		parts = append(parts, []byte(k), []byte(up.Paths[k]))
	}
	if len(patch) > 0 {
		parts = append(parts, patch)
	}
	return digestParts(len(parts), func(i int) []byte { return parts[i] })
}

// digestModelMapping 对模型映射取规范序摘要（键排序；条目的映射目标与模式都入摘要）。
func digestModelMapping(m domain.ModelMapping) [32]byte {
	if len(m) == 0 {
		return digestParts(0, nil)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([][]byte, 0, len(keys)*3)
	for _, k := range keys {
		e := m[k]
		parts = append(parts, []byte(k), []byte(e.MappedModel), []byte(itoa(int(e.Mode))))
	}
	return digestParts(len(parts), func(i int) []byte { return parts[i] })
}

// digestParts 把 parts（个数 n）按「长度前缀 + 内容」串联后 sha256。n 也计入摘要，
// 8 字节大端长度前缀消除拼接歧义（["ab","c"] 与 ["a","bc"] 摘要不同）。
func digestParts(n int, part func(i int) []byte) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(n))
	h.Write(lenBuf[:])
	for i := range n {
		p := part(i)
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(p)))
		h.Write(lenBuf[:])
		h.Write(p)
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// itoa 是 strconv.Itoa 的本地零依赖替代（摘要热路径，避免引入 strconv）。
func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b [20]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
