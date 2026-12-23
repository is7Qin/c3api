// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package invalidate 管理面变更的去抖定向失效：
//
// 脏标记（Mark 路径零锁零 DB——atomic CAS 合并 + 非阻塞唤醒，不阻塞任何
// 调用方；消除 压测实证的 33,705 goroutine reloadMu 串行雪崩）+
// 定时窗口到点批量执行一次合并重载；后沿语义（执行完成后若又脏
// 立即再执行，不按固定间隔 throttle——不与长 reload 重叠）。
//
// 接线矩阵（定稿，reloadAll 实现）：
//   - 用户 CRUD（含创建）/余额变更 → auth + 余额快照全量（新用户必须即刻在
//     快照——防 ≤10s 402 窗口，回归测试 tools/e2e）
//   - 模板（base_url/models/映射）→ sched 全量 + clients 失效（base_url
//     变更需按新地址重建 SDK 客户端）
//   - 账号变更的组、SDK 本地轮转的账号 → sched 一批定向重载（模板全量包含定向）
//   - 组倍率 / 用户-组专属倍率 → 余额倍率快照定向刷新（EffectiveMultiplier
//     陈旧 ≤10s 不可接受）
//   - key CRUD（多实例 key 缺口）→ auth 快照全量 Reload（v1 不做增量
//     定向——单实例 auth 增量 Upsert/Delete 语义不变，多实例需全量覆盖其余
//     实例的陈旧快照）
//   - 规则 CRUD → 规则表全量重载（重载清窗口计数，全实例同步执行语义）
//   - 本地 settings 变更（UpdateSetting）→ 去抖器 KindSettings → auth 快照
//     全量 Reload（gate 预算按新 N 重算；settings 快照本身由发布端同步刷新，
//     本 mark 只承担 scope 声明方重载）；远端 NOTIFY settings → dispatcher
//     同步 ReloadSettings + scope 声明方（保持现状）
//   - 定价快照变更 → dispatcher 直连 svc.ReloadPricingCtx（低频同步路径，
//     不入本去抖器）
//
// 读端永不阻塞：重载在单 goroutine 串行执行；各实体快照原子替换由实体自身
// 保证（scheduler snapshotStore / Balances atomic.Pointer / Auth RWMutex 换
// 整体），本包只在变更侧去抖合并。
package invalidate

import (
	"context"
	"fmt"
	"maps"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// Kind 是需要"全量重载"的脏位；纯组级定向不占位（走 State.Groups）。
type Kind uint16

const (
	// KindUsers 用户 CRUD（含创建）/余额变更：auth + 余额快照全量 Reload。
	KindUsers Kind = 1 << iota
	// KindTemplates 模板（base_url/models/映射）变更：sched 全量 + clients 失效。
	KindTemplates
	// KindClients aiclient 工厂失效（模板 base_url / 账号 upstream_key 变更）。
	KindClients
	// KindMultipliers 组倍率 / 用户-组专属倍率（price_multiplier）变更：余额
	// 倍率快照定向刷新。
	KindMultipliers
	// KindKeys key CRUD（创建/轮换/删除/改额度 多实例 key 缺口）：auth
	// 快照全量 Reload（v1 不做增量定向）。
	KindKeys
	// KindRules 规则表变更（规则 CRUD）：规则表全量重载（重载清窗口计数，
	// 全实例同步执行语义）。
	KindRules
	// KindSettings settings 变更（UpdateSetting）→ auth 快照全量 Reload
	// （gate 预算按新 N 重算）；settings 快照本身由发布端同步刷新
	// （service.UpdateSetting）/远端 dispatcher 各自负责——本 mark 只承担
	// scope 声明方（当前 = auth，snapshots.go:30）重载。
	KindSettings
	// KindManagementKeys 管理 key（mk-）CRUD/状态变更（多实例缺口）→ auth
	// 快照全量 Reload（跨实例收敛；本实例写面已增量 Upsert/Delete）。
	KindManagementKeys
	// KindSupplierView 账号归属视图；同批调度重载前先装载一次，不被模板全量覆盖。
	KindSupplierView
)

// State 一次到点执行的合并脏集合（同窗口多实体变更并集）。
// 包含关系：full（KindTemplates 的 sched 全量）⊇ 组级定向 ⊇ 无——模板变更
// 与账号组变更同窗口时跳过组级重载（reloadAll）。
type State struct {
	Kinds    Kind
	Groups   map[int64]struct{} // 组级定向（账号变更的受影响组）
	accounts *dirtyAccount      // 仅本实例轮转；发布后链与 Groups 均不可变
}

type dirtyAccount struct {
	id   int64
	next *dirtyAccount
}

// DefaultWindow 去抖窗口。生效延迟语义：管理面变更在 ≤200ms 窗口到点后执行
// 一次合并重载（总延迟 = 窗口 + 一次重载时长；定稿 ≤200ms 可
// 接受——新用户 402 窗口回归测试对"建用户 → <0.5s 请求 → 200"做硬断言）。
const DefaultWindow = 200 * time.Millisecond

// SchedReloader 调度器快照重载（scheduler.Scheduler 实现）。
type SchedReloader interface {
	InvalidateAll()
	InvalidateTargets(groupIDs, accountIDs []int64)
}

// ClientsReloader aiclient 工厂客户端失效（aiclient.Factory 实现）。
type ClientsReloader interface {
	InvalidateAll()
}

// AuthReloader 鉴权快照全量重载（proxy.Auth 实现）。
type AuthReloader interface {
	Reload(ctx context.Context) error
}

// BalancesReloader 余额/倍率快照（billing.Balances 实现；billing 关闭时 nil，
// reloadAll 跳过余额路径）。
type BalancesReloader interface {
	Reload(ctx context.Context) error
	ReloadMultipliers(ctx context.Context) error
}

// RulesReloader 规则表全量重载（rule.RuleEngine 实现——现有签名
// Reload(ctx) error，需加 ReloadRules 适配；重载清窗口计数，全实例同步
// 执行语义）。未注入 nil → reloadAll 跳过。
type RulesReloader interface {
	ReloadRules(ctx context.Context) error
}

// SupplierViewReloader 供应商视图装载器。Reload 自带有界预算，失败保留旧视图并告警。
type SupplierViewReloader interface {
	Reload(context.Context) bool
}

// Config 装配参数（main 接线）。
type Config struct {
	Window       time.Duration        // 去抖窗口（0 → DefaultWindow）
	Sched        SchedReloader        // 必填
	Clients      ClientsReloader      // 必填
	Auth         AuthReloader         // 必填
	Balances     BalancesReloader     // billing.enabled=false → nil
	Rules        RulesReloader        // 可选（nil → rules 分支跳过）
	SupplierView SupplierViewReloader // supplier.enabled=false → nil
	Log          *logx.Logger         // 可空（nil = 不记日志）
}

// Debouncer 去抖器（核心）：
//   - Mark 路径（Users/Templates/Accounts/Multipliers）：零锁零 DB——原子 CAS
//     合并脏状态 + 非阻塞 channel 唤醒；任何调用方（含 50k 并发 fill）不阻塞。
//   - 执行路径：单 goroutine 串行（Start 启动），窗口到点消费脏状态执行合并
//     重载；执行期间新变更 → 完成后立即再执行（后沿语义）。
//
// 同时满足 service.Invalidator 接口（main 装配传给 service.New）。
type Debouncer struct {
	cfg      Config
	newTimer func(time.Duration) <-chan time.Time // 测试注入 fake 时钟（默认 time.NewTimer）
	// goFn 托管 goroutine 启动器（裸 goroutine → worker.Manager.Go
	// 同契约——panic 捕获 + Warn，进程不崩，worker.go:6 承诺）。默认
	// worker.New(cfg.Log).Go；测试可注入记录/替代实现。
	goFn      func(ctx context.Context, name string, fn func(context.Context))
	state     atomic.Pointer[State]
	wake      chan struct{} // 空 → 非空置脏唤醒执行 goroutine（cap 1）
	startOnce atomic.Bool
}

// New 构造去抖器（reloadAll 目标经 cfg 注入）。
func New(cfg Config) *Debouncer {
	if cfg.Window <= 0 {
		cfg.Window = DefaultWindow
	}
	d := &Debouncer{cfg: cfg, wake: make(chan struct{}, 1)}
	d.newTimer = func(dur time.Duration) <-chan time.Time { return time.NewTimer(dur).C }
	d.goFn = worker.New(cfg.Log).Go // 托管 goroutine（recover 兜底）
	return d
}

// mark 只在加入新组时复制组集；SDK 回调每次 CAS 只在不可变链头追加一个账号。
// 首次置脏唤醒执行 goroutine。缓冲满 = 已有待消费唤醒；flush 后沿复查脏状态。
func (d *Debouncer) mark(k Kind, gids []int64, accountID int64) {
	for {
		old := d.state.Load()
		next := new(State)
		if old != nil {
			*next = *old
		}
		next.Kinds |= k
		if accountID > 0 {
			next.accounts = &dirtyAccount{id: accountID, next: next.accounts}
		}
		var groups map[int64]struct{}
		for _, g := range gids {
			if _, ok := next.Groups[g]; ok {
				continue
			}
			if groups == nil {
				groups = make(map[int64]struct{}, len(next.Groups)+len(gids))
				maps.Copy(groups, next.Groups)
				next.Groups = groups
			}
			groups[g] = struct{}{}
		}
		if d.state.CompareAndSwap(old, next) {
			if old == nil {
				select {
				case d.wake <- struct{}{}:
				default:
				}
			}
			return
		}
	}
}

// Users 用户 CRUD（含创建）/余额变更：auth + 余额快照全量（新用户
// 必须即刻进余额快照——去抖窗口内收敛，防 ≤10s 402 窗口；回归测试
// tools/e2e "建用户 → <0.5s 请求 → 200"）。
//
// auth 定向回退规则：本轮不做 Auth.UpsertUser 定向刷新，先全量
// Reload（加载在锁外——Auth.Reload 内部先 LoadKeys/LoadUsers 再整体换快照，
// 读端 RWMutex 不阻塞）。回退规则：仅当压测复测用户 fill <100/s 且 pprof
// 显示 auth.Reload 为热点时才新增 UpsertUser 定向路径。
func (d *Debouncer) Users() { d.mark(KindUsers, nil, 0) }

// Templates 模板（base_url/models/映射）变更：sched 全量 + clients 失效
// （base_url 变更需按新地址重建 SDK 客户端——评审发现：此前
// Factory.InvalidateAll 无人调用，模板 base_url 更新后流量仍打旧上游直至
// 重启）。
func (d *Debouncer) Templates() { d.mark(KindTemplates|KindClients, nil, 0) }

// Clients 仅客户端工厂失效（aiclient.Factory.InvalidateAll）：模板/账号
// 变更以外独立出现的 clients 失效（notify Dispatcher 独立映射；
// 服务端发布点恒与 Templates 或 Groups 并排，此处是防御性兜底）。
func (d *Debouncer) Clients() { d.mark(KindClients, nil, 0) }

// Multipliers 组倍率 / 用户-组专属倍率（price_multiplier）变更（含组创建/
// 删除与 group_assignment CRUD——新倍率须即刻进快照，防 ×1 计费窗口）：余额
// 倍率快照定向刷新（组 + assignment 两路小表单查，非全量 Reload——
// EffectiveMultiplier 陈旧 ≤10s 不可接受）。
func (d *Debouncer) Multipliers() { d.mark(KindMultipliers, nil, 0) }

// Keys key CRUD（创建/轮换/删除/改额度 多实例 key 缺口）与**组资格判据输入
// 的变化**（组授予/组可见性/组织停用等，spec group-entitlement）：auth 快照
// 全量 Reload（v1 不做增量定向——现状 auth 增量 Upsert/Delete 是单实例语义；
// 多实例其余实例的陈旧快照需全量覆盖；组资格由 `LoadKeys` 装载期算好，所以
// 判据输入的写路径也只能靠整份 Reload 收敛）。**本地写路径也直接调用本方法**
// （NOTIFY 自播被跳过，只 publish 远端不生效）；notify Dispatcher 远端变更
// 转发也走它。
func (d *Debouncer) Keys() { d.mark(KindKeys, nil, 0) }

// Rules 规则表变更（规则 CRUD）：规则表全量重载（重载清窗口计数——全实例
// 同步执行语义，NOTIFY 广播）。供 notify Dispatcher 远端变更转发。
func (d *Debouncer) Rules() { d.mark(KindRules, nil, 0) }

// Settings settings 变更（UpdateSetting）→ auth 快照全量 Reload（gate 预算
// 按新 N 重算；≤200ms 去抖窗口与其余 Kind 一致）；settings 快照本身由发布端
// 同步刷新（service.UpdateSetting）/远端 dispatcher 各自负责——本 mark 只承担
// scope 声明方（当前 = auth，snapshots.go:30）重载。
func (d *Debouncer) Settings() { d.mark(KindSettings, nil, 0) }

// ManagementKeys 管理 key（mk-）CRUD/状态变更：auth 快照全量 Reload（跨实例
// 收敛——本实例写面已增量 Upsert/Delete；其余实例需全量覆盖）。供 notify
// Dispatcher 远端变更转发。
func (d *Debouncer) ManagementKeys() { d.mark(KindManagementKeys, nil, 0) }

// Accounts 账号变更（创建/更新/删除/批量）：sched 组级定向重载受影响组
// （gids；与全量位同窗口时被包含跳过）；keyChanged（身份类字段变更：模板 /
// 生效 origin / upstream_key）→ clients 失效（连接缓存键内含这些事实）。
// gids 空且 keyChanged=false（纯配置类变更）→ 无任何快照受影响，直接 no-op（不入脏）。
func (d *Debouncer) Accounts(gids []int64, keyChanged bool) {
	d.Routing(gids, keyChanged, false, false)
}

// Routing 一条通知的归属与路由必须在同一次 CAS 入队，否则 flush 可能只摘到路由。
func (d *Debouncer) Routing(gids []int64, clients, templates, supplierView bool) {
	var k Kind
	if templates {
		k |= KindTemplates | KindClients
		gids = nil // 全量已含组级，归属仍独立。
	} else if clients {
		k |= KindClients
	}
	if supplierView {
		k |= KindSupplierView
	}
	if k != 0 || len(gids) != 0 {
		d.mark(k, gids, 0)
	}
}

// Rotation 标记本机凭据换代；组归属在 flush 时由调度器解析，不触发连接工厂失效。
func (d *Debouncer) Rotation(accountID int64) {
	if accountID > 0 {
		d.mark(0, nil, accountID)
	}
}

// Name 满足 worker.Worker 契约。
func (d *Debouncer) Name() string { return "invalidate" }

// Start 启动执行 goroutine（幂等：重复 Start 返回错误；worker 契约）。
func (d *Debouncer) Start(ctx context.Context) error {
	if !d.startOnce.CompareAndSwap(false, true) {
		return fmt.Errorf("invalidate: already started")
	}
	d.goFn(ctx, d.Name(), d.loop) // 裸 goroutine → 托管（Manager.Go 契约的 recover：loop panic 不崩进程）
	return nil
}

// Close 无操作：循环随 Start 的 ctx 取消退出（worker 契约：幂等、未 Start 也
// 安全）。停机不补最后 flush——DB 权威，残留变更随下次启动全量加载。
func (d *Debouncer) Close(ctx context.Context) error { return nil }

// loop 执行 goroutine（单 goroutine 串行，重载从不互相重叠）：
// 唤醒（首次置脏）→ 起窗口定时器 → 到点 flush；空唤醒（状态已被消费）跳过。
func (d *Debouncer) loop(ctx context.Context) {
	var timerC <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wake:
			if d.state.Load() == nil {
				continue // 空唤醒（状态已被 flush 消费）
			}
			if timerC == nil {
				// 窗口自首次变更起计时（生效延迟 = 窗口 + 一次重载时长）。
				timerC = d.newTimer(d.cfg.Window)
			}
		case <-timerC:
			timerC = nil
			d.flush()
		}
	}
}

// flush 消费脏状态执行一次合并重载；完成后若仍脏（执行期间新变更）→ 立即
// 再执行（后沿语义，完成后又脏立即再执行，禁止按固定间隔
// throttle——固定间隔会与长 reload 重叠放大）。窗口内新变更只并入当前窗口。
func (d *Debouncer) flush() {
	st := d.state.Swap(nil)
	if st == nil {
		return
	}
	d.reloadAll(st)
	for d.state.Load() != nil {
		st = d.state.Swap(nil)
		d.reloadAll(st)
	}
}

// reloadAll 按接线矩阵执行一次合并重载：
// 用户 → auth + 余额全量（加载在锁外——Auth.Reload 内部构建后整体换；
// 余额 Reload 构建后原子换指针）；key/本地 settings → 仅 auth 全量（不碰
// 余额快照）；模板 → sched 全量 + clients（包含定向批次）；组变更与本地轮转
// → 一次 InvalidateTargets；组倍率 → 余额倍率定向刷新。
func (d *Debouncer) reloadAll(st *State) {
	if st.Kinds&(KindUsers|KindKeys|KindSettings|KindManagementKeys) != 0 {
		// auth 快照全量：用户 CRUD/余额变更（KindUsers）与 key CRUD（KindKeys，
		// 多实例 key 缺口——key 变更不影响余额）与本地 settings 变更
		// （KindSettings：settings 快照已由发布端同步刷新，此处只重载 scope
		// 声明方 = auth，gate 预算按新 N 重算）与管理 key（KindManagementKeys）
		// 共用同一调用。
		// Auth.Reload 内部已对失败打 Warn（覆盖 NewAuth 启动/无 logger 调用方），
		// 此处 Debug 防双 Warn；错误本身仍由内部 Warn 报告。
		if err := d.cfg.Auth.Reload(context.Background()); err != nil && d.cfg.Log != nil {
			d.cfg.Log.Debug("auth reload failed", logx.Error(err))
		}
		if st.Kinds&KindUsers != 0 && d.cfg.Balances != nil {
			_ = d.cfg.Balances.Reload(context.Background()) // fail-safe：内部 Warn + 保留旧快照
		}
	}
	if st.Kinds&KindSupplierView != 0 && d.cfg.SupplierView != nil {
		d.cfg.SupplierView.Reload(context.Background()) // 失败不能拦住禁用或删除。
	}
	if st.Kinds&KindTemplates != 0 {
		d.cfg.Sched.InvalidateAll()
	} else if len(st.Groups) > 0 || st.accounts != nil {
		groups := make([]int64, 0, len(st.Groups))
		for gid := range st.Groups {
			groups = append(groups, gid)
		}
		var accounts []int64
		seen := make(map[int64]struct{})
		for a := st.accounts; a != nil; a = a.next {
			if _, ok := seen[a.id]; !ok {
				seen[a.id] = struct{}{}
				accounts = append(accounts, a.id)
			}
		}
		d.cfg.Sched.InvalidateTargets(groups, accounts)
	}
	if st.Kinds&(KindTemplates|KindClients) != 0 {
		d.cfg.Clients.InvalidateAll()
	}
	if st.Kinds&KindMultipliers != 0 && d.cfg.Balances != nil {
		_ = d.cfg.Balances.ReloadMultipliers(context.Background()) // fail-safe：内部 Warn + 保留旧快照
	}
	if st.Kinds&KindRules != 0 && d.cfg.Rules != nil {
		// 规则快照无周期兜底（对照 auth 60s / sched 30s / balances
		// 10s）——本分支 Background 双保险：事件驱动的全量重载不随任何请求 ctx
		// 取消（周期 ticker 属行为新增，spec 标注可选裁决，本批次不实现）。
		if err := d.cfg.Rules.ReloadRules(context.Background()); err != nil && d.cfg.Log != nil {
			d.cfg.Log.Warn("rules reload failed", logx.Error(err))
		}
	}
}
