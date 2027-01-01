// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/admission"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// errRateScale 是错误率 EWMA 的定点缩放（0..1e6）。
const errRateScale = 1_000_000

// accState 运行时账号状态。status = 运行时调度状态（active/disabled——
// disabled 来自 FailAccount 或 failed_at 装载；临时健康细分在 RuntimeHealth）；
// errCount 为运行时观测投影（管理端展示面，不参与选号判定）。
//
// 「最后一次使用时刻」**不**在这个结构里：它每请求写一次，而 accState 的每次转换
// 都要复制出值再取地址做 CAS（`&next` 逃逸 ⇒ 每次 1 次堆分配）。观测字段改存
// sharedRuntime 的独立原子字（lastUsedNano），写点因此零分配。
type accState struct {
	status   domain.AccountStatus
	errCount int
}

// lastUsedNever 是 lastUsedNano 里「从未使用」的取值，就是原子字的**零值**。
//
// 为什么用零值而不是某个哨兵（比如 -1）或另一枚 set 位：
//   - 零值不靠构造函数赋初值：sharedRuntime 的零值本身就是合法形态（每账号一枚，
//     构造即用），「未使用」必须是默认状态本身，而不是未来某个构造点忘了写才
//     会错的隐性契约；
//   - set 位与值必须落在**同一个**原子字里，否则读者会看到「set=true 而值还是
//     旧值」（撕裂）；这里读的只是展示面，不值得为它引入双字协议。
//
// 0 不能直接当「未使用」——它就是 Unix epoch，一个真实时刻。所以存储面把整条
// 时刻线整体偏移一位（见 markUsed/lastUsed），0 就空了。
const lastUsedNever int64 = 0

// snapshotStatic 是账号静态字段视图（acc/tpl/gid/groupIDs）：**发布后不可变**。
// 重建对静态字段的更新一律 copy-modify-Store 整体替换
// （原子指针发布），热路径经 atomic.Load() 一次取视图（与普通字段读同量级
// 开销），零锁读与低频写并发安全。评审 Critical 修复：复用分支此前对已发布
// 实例裸写 acc/tpl/gid/groupIDs，与热路径无锁读构成数据竞态（-race 复现）。
type snapshotStatic struct {
	acc      domain.Account
	tpl      *domain.Template
	groupIDs []int64 // 账号所属全部分组（多组账号共享实例的跨组引用集；组级重载时其它组引用替换依据）
	// routable 账号当前**能不能被派发**（唯一决策位，spec §4.7）：构造期由
	// enabled ∧（未绑定 ∨ 绑定可用）一次定型。它是**快照事实**而不是领域对象
	// 字段——可用性依赖装载期展开的 `Proxy`，普通读路径不计算它（C2/S7）。消费面
	// 只有候选过滤（每次请求都读），故同值落入 planKey.routable（键变了才换叶子）。
	routable  bool
	egressOK  bool             // 出口可用性独立于账号启停；资源批次不可从 routable 反推。
	transport domain.Transport // 由 planKey 已覆盖的凭据类型与上游模板派生，复用对齐空隙。
	// egress 恒非 nil：未绑定为直连，已绑定为首个可用规格，全部不可用时仅占位。
	// 只有多项保留有序集合，client 指针本身不入键。
	egress    *egressapi.Client
	egressSet *egressSet
	// cacheDomain 账号**生效**缓存域（同 cacheDomainForAccount：未配置 = 私有域
	// `private:<账号ID>`）；installationID 账号 ext 的 installation（同
	// installationIDOf，缺列 = ""）。两者都在构造期一次定型，预留时只做字段拷贝进
	// Selection（会话路径不认领槽位，installation 只能从这里来；私有域拼接若放在
	// 预留里会每次分配）。源字段已在键里（cacheDomain / accountID / factsDigest
	// 的 installation 段），换值 ⇒ 换叶子 ⇒ 新值。
	cacheDomain    string
	installationID string
	// bpsProfileDigest is the canonical opaque profile digest used by the
	// BPS Selection. BPS does not use cache domains or Codex installations.
	bpsProfileDigest string
	// 只缓存必须派生的键字段。planKeyOf 从同一片叶补齐已在 acc 中的值字段，
	// 不保存两份账号标量，也不重新计算摘要。
	key cachedPlanKey
	// payload 是载荷摘要的**构造期缓存位点**（P3a，与 key 同款）：$S.acc.Ext 上的
	// OAuth 令牌三元组在 newSnapshotStatic 里一次折叠成 payloadKey.payloadDigest，
	// 此后 payloadKeyOf(av) 只读回它。三条明文读点因此只存在于构造期——消费期
	// （含叶子复用判据）不再看令牌原文，源对象被就地改写也不会让已发布的叶漂移；
	// 反过来，**就地轮转 + 重建**能判出不等（改前两侧读同一枚 Ext ⇒ 判等 ⇒ 漏检）。
	payload payloadKey
}

// eventGID 是事件投递归组用的单组代表值：**由 groupIDs 现算**，不是存储字段。
//
// 为什么不存字段：此前 gid 是一个填在 struct 里的派生值，取「首个出现组」——
// 即 map 迭代序首元素。同一份 DB 数据在不同进程/不同重载下可得不同 gid，而组
// 归属是静态事实，不得有这种自由度。改成 min(groupIDs) 修掉了不确定性，但仍留下
// 「派生值需与来源保持同步」的隐患：每个构造点都得记得算一次，漏一处就产生
// gid ∉ groupIDs 的坏状态，且只有运行时才暴露。
//
// 方法化让不一致**在结构上不可表达**：没有可写字段，就不存在忘记同步这回事。
// min 与迭代序无关，且与组集合一一对应。
func (s *snapshotStatic) eventGID() int64 {
	return minGID(s.groupIDs)
}

// Only capacity can move from one account instance to another.
type accountCapacity struct {
	key          admission.ResourceKey
	concurrency  atomic.Int64
	availability admission.AccountSignal
}

type sharedRuntime struct {
	egressCursor   atomic.Uint64                   // 同账号跨组、跨静态叶共享；仅最终匿名交付取号。
	egressFailures atomic.Pointer[egressDeadlines] // 仅明确的多出口一跳故障才建表。
	errRate        atomic.Uint64                   // 定点
	state          atomic.Pointer[accState]
	// lastUsedNano 最近一次「被使用/被触碰」的**偏移**观测值（管理端展示面）：
	// 存的是 UnixNano+1，lastUsedNever（零值）= 从未使用。它独立于 state 的
	// CAS 链：既让写点零分配（写 accState 字段要走 copy-modify-CAS，`&next`
	// 逃逸 = 1 alloc/写），也把「两处写互不覆盖」变成结构事实——预留在写使用
	// 时刻，FailAccount 在写 disabled，两者碰不到同一个字，无需对账。
	lastUsedNano atomic.Int64
}

// markUsed 是 lastUsedNano 的**唯一**写点（预留守卫 + FailAccount 共用）：
// 传值进、单次 Store 出，零分配。+1 是存储偏移，把 0 留给 lastUsedNever。
func (r *sharedRuntime) markUsed(t time.Time) {
	r.lastUsedNano.Store(t.UnixNano() + 1)
}

// lastUsed 是展示面投影：原子读数 → time.Time。nil 表示「从未使用」。
//
// 不能把「未使用」渲染成 1970 或零时刻：那两者都是**真实可记录**的时刻，
// 用它们当代值会把「没发生过」说成「发生过，只是很久以前」。
func (r *sharedRuntime) lastUsed() *time.Time {
	n := r.lastUsedNano.Load()
	if n == lastUsedNever {
		return nil
	}
	t := time.Unix(0, n-1)
	return &t
}

type accountSnapshot struct {
	accountID int64
	// static 静态字段视图——不可变原子发布；重建 copy-modify-Store，
	// 热路径 Load 一次取用（评审 Critical 修复：静态字段读全部经视图，杜绝
	// 与重建写并发的数据竞态）。发布后永不原地突变；变更账号分配全新 leaf，
	// 旧 leaf 保持稳定（immutable leaf discipline）。
	static   atomic.Pointer[snapshotStatic]
	runtime  *sharedRuntime
	capacity *accountCapacity
	permit   *dispatchPermit // immutable reference; independent of the capacity owner
	member   *bpsMember      // managed BPS transport only; not a WS dispatch permit
}

func newAccountSnapshot(av *snapshotStatic, st *accState) *accountSnapshot {
	rt := &sharedRuntime{}
	rt.state.Store(st)
	key := accountResource(av.acc.ID, av.tpl, av.acc.Ext)
	as := &accountSnapshot{accountID: av.acc.ID, runtime: rt, capacity: &accountCapacity{key: key}, permit: new(dispatchPermit)}
	as.static.Store(av)
	return as
}

func (a *accountSnapshot) statePtr() *accState {
	if a == nil || a.runtime == nil {
		return &accState{status: domain.StatusActive}
	}
	st := a.runtime.state.Load()
	if st == nil {
		st = &accState{status: domain.StatusActive}
		a.runtime.state.Store(st)
	}
	return st
}

// routeKey 是调度路径的桶键；model == "" 表示默认回退桶
// （请求模型不在任何模板可服务集合内时，回落默认桶——仅含全模型账号的 tier2）。
type routeKey struct {
	format domain.RequestFormat
	model  string
}

// route 是 (format, model) 桶标记：桶键集由 buildRoutes 按白名单/tier 语义
// 生成，编译车道据此枚举并重算候选。
type route struct{}

type groupSnapshot struct {
	accounts []*accountSnapshot
	routes   map[routeKey]*route
}
