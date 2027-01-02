// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 装配阶段 4/6：鉴权面 / 失效去抖器 / 供应商持久面 / 支付注册表 / service /
// 快照注册表 / NOTIFY 监听 / 计费装配。
//
// 这里持有 billing 关闭时的全部 nil 语义态（billBalances / billFlusher /
// billHooks / warningW / supplierViewLoader）：`nil = 未启用`，消费方
// （px、run 的 BillingAlerts 回调、snapReg）只在**调用时**读字段，不在注册时
// 抄一份副本——否则装配顺序一变就静默失效。
package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/invalidate"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/notification"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/paymentregistry"
	accountprobe "github.com/is7qin/c3api/internal/probe"
	"github.com/is7qin/c3api/internal/proxy"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/internal/service/turnstile"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/internal/snapshot"
	"github.com/is7qin/c3api/internal/supplier"
	"github.com/is7qin/c3api/internal/verification"
	"github.com/is7qin/c3api/pkg/aiclient"
	"github.com/is7qin/c3api/pkg/egress"
	"github.com/is7qin/c3api/pkg/logx"
)

// billingFace 是阶段 4 的产物。
// 编译期断言：三个消费方接口由生产实现满足。放在这里而不是实现包里——
// 依赖方向是「实现方不必知道消费方」（service 定义接口，scheduler /
// MailWorker / Cooldown 各自实现），所以断言只能在装配点。
var (
	_ service.MailEnqueuer    = (*service.MailWorker)(nil)
	_ service.CooldownClearer = (*notification.Cooldown)(nil)
	// 孤儿授信回收端口（spec temp-grant-reclaim 切片 C）：生产实现就是仓储门面
	// （billing 不 import repository ⇒ 断言只能在装配点，同上面两条）。
	_ billing.TempBalanceReclaimer = (*repository.Repository)(nil)
	// 订阅 sweep 的候选集/指标端口（spec subscription-sweep §4.1）：生产实现同样是
	// 仓储门面。断言放在装配点，`internal/service` 只定义契约（方向：实现 → 契约）。
	_ service.SubscriptionSweepStore = (*repository.Repository)(nil)
)

type billingFace struct {
	auth    *proxy.Auth
	clients *aiclient.Factory

	// 计费三件套：billing.enabled=false 时全部保持 nil（与旧分支一致）。
	billBalances *billing.Balances
	billFlusher  *billing.Flusher
	billHooks    *proxy.BillingHooks
	// orgFundLoader 组织资金域装载 worker（spec 2026-12-12-org-shared-balance §10
	// K6）：独立 goroutine + 独立 atomic.Pointer，10s 周期 + KindMultipliers kick。
	// billing 关闭时为 nil（资金域不存在）。
	orgFundLoader *billing.OrgFundLoader
	// tempReclaim 孤儿授信回收 worker（spec temp-grant-reclaim 切片 C）：周期把
	// 「已过期且正额」的 temp_balances 行置 0（0022 部分索引的规模保险；不删行/
	// 不碰负额/永久/未过期）。billing 关闭时为 nil（无授信面就没有孤儿行）。
	tempReclaim *billing.TempReclaimWorker
	// invBalances 接口声明而非具体类型：billing 关闭时保持 nil 接口（非 typed
	// nil）。若用 *billing.Balances 声明，关闭时接口 = (*Balances)(nil)，类型部分
	// 非 nil → invalidate.reloadAll 的 `!= nil` 检查判 TRUE → Reload 调用 nil
	// receiver panic（2026-08-10 管理端建用户实证：Debouncer.loop panic）。
	invBalances invalidate.BalancesReloader

	inv *invalidate.Debouncer

	suppRepo           *repository.SupplierRepo
	supplierViewLoader *supplier.ViewLoader
	paymentReg         *domain.ProviderRegistry

	svc      *service.Service
	bps      *sdkbridge.BPS
	snapReg  *snapshot.Registry
	risk     *risk.Engine
	disp     *dispatcher
	listener *notify.Listener
	authSync *authSync

	warningW *notification.Worker
}

// newBillingFace 装配阶段 4（依赖 infra / health / notify）。
// billingDeps 是阶段 4 实际读到的前三阶段字段（窄化，spec §7.2）。
//
// 这个阶段横跨 infra / health / notify 三个来源，因此窄化收益最大的不是字段数
// 本身，而是「本阶段到底用到哪些前阶段产物」变成一行投影：加字段必须显式决策。
type billingDeps struct {
	cfg           *config.Config
	log           *logx.Logger
	rdb           *redis.Client
	repos         *repository.Repository
	src           string
	pub           *notify.Publisher
	hc            *http.Client
	egress        *egress.Pool
	bpsClients    *sdkbridge.BPSClientTable
	settingsSnap  *settingssnap.Snapshot
	svcLoc        *time.Location
	sched         *scheduler.Scheduler
	ruleEngine    *rule.RuleEngine
	runtimeHealth *scheduler.RuntimeHealth
	latchStore    *latch.LatchStore
	cooldown      *notification.Cooldown
	mailW         *service.MailWorker
	// supplierSnap 是前向槽的写入侧：写入必须落到 infraFace 的那个字段上，
	// retention 的运行期回调才看得到（见 supplierSnapshotSlot）。
	supplierSnap supplierSnapshotSlot
}

// newBillingFace 装配阶段 4（只依赖 billingDeps）。
func newBillingFace(d billingDeps) *billingFace {
	cfg, log := d.cfg, d.log
	repos, rdb, src, pub := d.repos, d.rdb, d.src, d.pub
	hc, egressPool := d.hc, d.egress
	settingsSnap, svcLoc := d.settingsSnap, d.svcLoc
	sched, ruleEngine := d.sched, d.ruleEngine
	runtimeHealth, latchStore := d.runtimeHealth, d.latchStore
	bwCooldown, mailW := d.cooldown, d.mailW
	f := &billingFace{}

	// P4：同时注入组织 membership 装载源（membership 快照随既有 Auth.Reload 刷新；
	// K9 的授权读面零 DB）。非组织部署也照常装载（空表 = 空快照，零额外语义）。
	auth := proxy.NewAuthWithMembership(repos.Keys, repos.Users, repos.ManagementKeys, repos.Orgs, log, cfg.Billing.Enabled)
	f.auth = auth
	clients := aiclient.NewFactory(hc, aiclient.Config{
		UpstreamTimeout:       cfg.Proxy.UpstreamTimeout,
		UpstreamStreamTimeout: cfg.Proxy.UpstreamStreamTimeout,
	})
	f.clients = clients
	// 单账号单模型探测执行器（account-model-test §5.1）：与 HTTP 面共用同一个
	// aiclient Factory 与出口池。准入（4 执行 + 16 等待）与 30s 总期限在 service
	// 内；本构造只传执行依赖 + 一个可选观测 seam。探测不落库、不计费、不进
	// 调度/规则/失败统计。
	//
	// request_patch 残余失败（spec §7.4/§8）：probe 包不写日志，可观测性由组合根
	// 注入——proxy.PatchWarnFunc(log) 就是 HTTP/WS 面同一份实现（同一张
	// template_id+format 限频表、同一段固定文案），三面不会各自刷屏。probe 因此
	// 仍不 import logx、零新增架构边。
	accountProber := accountprobe.New(clients, egressPool, accountprobe.Options{
		PatchWarn: proxy.PatchWarnFunc(log),
	})
	// 管理端变更统一经 invalidate 去抖器生效（接线矩阵）：
	// - 用户 CRUD（含创建）/余额变更 → auth + 余额快照全量 Reload（去抖窗口
	//   内合并；新用户必须即刻进余额快照——防 ≤10s 402 窗口）
	// - 模板（base_url/models/映射）→ sched 全量 + clients 失效（base_url
	//   变更需按新地址重建 SDK 客户端；评审发现：此前 Factory.InvalidateAll
	//   无人调用，模板 base_url 更新后流量仍打旧上游直至重启）
	// - 账号 → sched 组级定向 InvalidateGroup（full ⊇ 组级 ⊇ 无）；upstream_key
	//   变更 → clients 失效
	// - 组倍率 / 用户-组专属倍率（group_assignment，按组）→ 余额倍率
	//   快照定向刷新（EffectiveMultiplier 陈旧 ≤10s 不可接受）
	// - key CRUD（扩展）→ auth 快照全量 Reload（本地仍走 auth 增量
	//   Upsert/Delete——单实例快路径；Keys() 分支覆盖远端实例的陈旧快照）
	// - settings 变更（UpdateSetting）→ 发布端 inv.Settings()（本地 auth
	//   快照全量 Reload，gate 预算按新 N 重算；≤200ms 去抖窗口与其余 Kind
	//   一致）；远端 NOTIFY → dispatcher 同步 ReloadSettings + scope 声明方
	// - 规则 CRUD → 规则表全量重载（ruleEngine.ReloadRules，重载清窗口计数——
	//   全实例同步执行语义）
	// - 定价快照变更 → 对端同步 ReloadPricingCtx（dispatcher 直连，settings
	//   同款；缺价 402 窗口跨实例收敛）
	// 去抖窗口 200ms：管理面变更生效延迟 ≤ 窗口 + 一次重载时长；后沿语义
	// （完成后又脏立即再执行，不按固定间隔 throttle——不与长 reload
	// 重叠）。读端永不阻塞：Mark 路径零锁零 DB，重载单 goroutine 串行（消除
	// 压测实证的 33,705 goroutine reloadMu 串行雪崩）。
	//
	// 计费装配提前到 svc 之前：去抖器装配需要余额快照引用；billHooks 仍需
	// svc，在 svc 之后组装。
	if cfg.Billing.Enabled {
		// loader = Repository 门面（BalanceLoader：余额 → Users，组倍率 +
		// assignment 专属倍率 → Groups，修正按组）。
		billBalances := billing.NewBalances(repos, log)
		f.billBalances = billBalances
		f.invBalances = billBalances
		// 余额首载不在此（fail-safe 语义由注册表 ReloadAll 承担：错误独立 Warn 保留
		// 空快照 → 预检全 402 拒绝，安全侧）——单一启动入口，消灭双重加载。
		//
		// **组织政策域**是例外：它只在 ReloadMultipliers 里装载（spec §10 禁止把
		// org 查询挂在既有 Reload 上），所以启动装配期必须显式调一次，保证首个请求
		// 前政策可用（否则要等第一次 KindMultipliers 失效才有组织倍率/正确 payer）。
		//
		// 失败 **fail-fast**（AX4，P3 之后它不再是「次要事实」）：政策域决定「谁
		// 付钱」——空政策视图 = ResolvePayer 判「无组织 ⇒ 个人」，有个人余额的组织
		// 成员会被静默按个人扣费（S-N2）。运行期装载失败保留旧视图 + WARN 尚可
		// （旧视图是已知正确快照），首载没有旧视图可保留，只能拒绝启动。
		initCtx, initCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := initOrgPolicy(initCtx, billBalances); err != nil {
			initCancel()
			fatalf("%v", err)
		}
		// 资金域首载（P3）：**启动装配期同步一次**，保证首个请求前 ResolvePayer 的
		// 资金视图非 nil（视图 nil + 成员 ⇒ fail-closed 402，见 billing/payer.go）。
		// 失败 fail-safe：资金域为空 ⇒ 组织成员请求 402（宁拒不误扣个人），10s
		// 装载循环兜底收敛；绝不 fatal（不能拿新特性砸既有启动路径）。
		if err := billBalances.ReloadOrgFunds(initCtx); err != nil {
			log.Warn("org fund initial load failed; org payers fail closed until next load",
				logx.Error(err))
		}
		// 资金域装载 worker：周期 = 余额刷新周期（10s），独立 goroutine、唯一写者。
		f.orgFundLoader = billing.NewOrgFundLoader(billBalances, cfg.Billing.BalanceRefreshInterval, log)
		// 孤儿授信回收 worker：把「已过期且正额」的 temp_balances 行置 0（只置 0、
		// 不删行）。周期 10min / 单批 5000 是**实现选择**（TempReclaimConfig{} 零值
		// 回退），不是配置键——本切片不加 settings/TOML 键。
		f.tempReclaim = billing.NewTempReclaimWorker(billing.TempReclaimConfig{}, repos, log)
		initCancel()
	}
	// 供应商持久面 + 财务视图装载器（spec 2026-10-09 §4.3/§4.6/§6.4）：持久面
	// **无条件**构造（enabled=false 时管理面余额/结算单列表仍须可用——余额与结算单
	// 永久保留，§2.7）；财务视图装载器仅在 enabled=true 构造，并经 Service.Deps
	// .SupplierViewReload 注入账号归属/启用写面——写成功后触发本地 Reload，先让
	// 旧归属停止入选再换归属（§4.6.3 发布屏障）。首刷 + ticker 在 px/sched 装配后接线。
	suppRepo := repos.SupplierRepo(repository.SupplierRepoConfig{
		GranularitySeconds:   int64(cfg.Supplier.ThawGranularity / time.Second),
		FreezeEnabled:        cfg.Supplier.FreezeEnabled,
		FreezeHoursDefault:   cfg.Supplier.FreezeHours,
		ShareBpDefault:       cfg.Supplier.ShareBpDefault,
		BillingEnabled:       cfg.Billing.Enabled,
		PayoutMaxBacklogRows: cfg.Supplier.PayoutMaxBacklogRows,
		PayoutMaxBacklogAge:  cfg.Supplier.PayoutMaxBacklogAge,
		PayoutMaxObserveAge:  cfg.Supplier.PayoutMaxObserveAge,
		RiskReviewMaxAge:     cfg.Supplier.RiskReviewMaxAge,
	})
	f.suppRepo = suppRepo
	if !cfg.Supplier.Enabled {
		// enabled=false 时停用 liability 校验（I6/A23，§5.5）：残留冻结/在途单/
		// available 任一非零 ⇒ 拒绝启动并打印分项规模。bootstrap 后、接流量前执行。
		initCtx, initCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := validateSupplierDisabled(initCtx, suppRepo); err != nil {
			initCancel()
			fatalf("supplier disabled startup validation: %v", err)
		}
		initCancel()
	} else {
		// A16⑦ 启动校验：override 集合按全局 g 重算上界，越界拒绝启动并列出 uid。
		initCtx, initCancel := context.WithTimeout(context.Background(), 15*time.Second)
		if err := validateSupplierOverrides(initCtx, suppRepo, cfg.Supplier.ThawGranularity); err != nil {
			initCancel()
			fatalf("supplier startup validation: %v", err)
		}
		initCancel()
		// 前向槽写入点（唯一允许的那一个）：retention 的容量处置回调在运行期读
		// infraFace.supplierSnap；本写入发生在装配期、早于 wm.StartAll。
		supplierSnap := supplier.NewSupplierSnapshot(supplierViewStaleThreshold)
		d.supplierSnap.set(supplierSnap)
		supplierViewLoader := supplier.NewViewLoader(supplier.ViewConfig{Interval: cfg.Billing.BalanceRefreshInterval}, suppRepo, supplierSnap, log)
		f.supplierViewLoader = supplierViewLoader
		// 三态观测注入（typed observation；§4.4/A13④）——否则「功能开了但从未装载
		// 成功」在 ops 面不可见。
		supplierViewLoader.SetObsProvider(func(now time.Time) supplier.SupplierSnapshotObs {
			return supplierSnap.Obs(now)
		})
	}
	// 本地写面与远端去抖器共用一个装载器、一个串行入口。关闭态必须是真 nil 接口。
	viewReload := supplierViewReloader(f.supplierViewLoader)
	inv := invalidate.New(invalidate.Config{
		Window:       invalidate.DefaultWindow, // 200ms（生效延迟语义见 invalidate 包注释）
		Sched:        sched,
		Clients:      clients,
		Auth:         auth,
		Balances:     f.invBalances, // billing.enabled=false → nil 接口（flush 跳过余额路径）
		Rules:        ruleEngine,    // 规则 CRUD → 全实例规则表重载（ruleEngine 先于 invalidate 构造）
		SupplierView: viewReload,
		Log:          log,
	})
	f.inv = inv
	// ruleReload 独立于 invalidate：规则 CRUD 后全量重载（重载会重置窗口计数，
	// 不能随模板/账号/分组等任意资源变更触发）。
	// svc 一次性装配（定价时区/原始行 horizon/验证码存储/预警清理/
	// recover→PROBING 全部构造参数；路由编译触发 CompileNotify 同步
	// 构造注入（sched 先于 svc 存在，func 值无 import 环）——空时区配置 = nil
	// → 进程本地，语义不变；验证码 Redis 必选 ⇒ 无 nil 分支，误接线 New 内 panic）。
	// 支付协议注册表（spec 支付网关 v2 §4，N53–N55）：清单**只增不减**——下线协议
	// 也必须保留实现与公私钥才能对历史订单 sync、给迟到回调验签（账户 enabled=false
	// 只影响可售性），故这里无条件构造。协议实现**无状态**：凭据在
	// payment_accounts.config（每账户一份），改密钥/汇率走管理面账户编辑
	// （config_revision++ → 配置缓存失效）即时生效——因此**不传 settings 快照**。
	// HTTP 客户端 10s 超时：查单是管理面同步动作，不能让上游挂死请求 goroutine。
	// 注册表装配错误（nil 元素/空名/重名）必须在启动期炸掉，不能把 nil 交给 service。
	paymentHTTP := &http.Client{Timeout: 10 * time.Second}
	paymentReg, err := paymentregistry.Registry(paymentHTTP)
	if err != nil {
		fatalf("payment registry: %v", err)
	}
	f.paymentReg = paymentReg
	// BPS 适配器在 billing 阶段构造一次（failure handler 的依赖都已就绪），
	// 既注入探测面，也经 codexDeps 复用给数据面——同一个实例/同一份 TokenAuth。
	bpsFailure := sdkbridge.NewFailureHandler(sdkbridge.FailureDeps{
		Store: repos.Accounts, Failer: sched, Log: log, Latch: latchStore, Publisher: schedGroupPub{pub},
	})
	bpsAdapter := sdkbridge.NewBPSWithTable(rdb, d.bpsClients, bpsFailure)
	f.bps = bpsAdapter
	bpsProbe := &bpsProber{bps: bpsAdapter}
	// 人机验证（CAPTCHA，spec captcha-provider §2.9）：**一次入站换一次出站，1:1**
	// ——没有熔断/预算/准入槽，唯一护栏是 5s 超时。出站走认证关键路径，因此
	// Proxy 显式 nil（与上游传输同一纪律：HTTP_PROXY 不得劫持校验流量），
	// 不跟随重定向（siteverify 不该重定向），客户端超时与服务内 5s 双重上限。
	captchaTransport := http.DefaultTransport.(*http.Transport).Clone()
	captchaTransport.Proxy = nil
	captchaHTTP := &http.Client{
		Transport: captchaTransport,
		Timeout:   5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	// 邮箱验证码、captcha token 和人工订单口令限流共用同一个 Redis 存储实例。
	verificationStore := verification.New(rdb)
	// Deps 先落到具名变量（不是内联字面量）：Validate 要能在 New 之前拿到可读错误，
	// Features 要能打一行「这次开了什么」。这两行的顺序是契约——先校验再构造。
	deps := service.Deps{Store: repos, Scheduler: sched, Invalidate: inv, Publisher: pub, RuleReload: ruleEngine, Auth: auth, Log: log,
		EmailCodeStore:     verificationStore,
		CaptchaTokens:      verificationStore,
		OrderConfirmations: verificationStore,
		// 同时只有一个 active provider；清单在 service.New 里建成选路表。
		CaptchaProviders: []domain.CaptchaProvider{turnstile.New(captchaHTTP)},
		// codex 设备码登录：无服务端会话（发起返回凭据、完成时一次性轮询落库），
		// 因此只需协议面装配，无 Redis 依赖。
		CodexLogin: sdkbridge.NewCodexLogin(),
		BPSLogin:   sdkbridge.NewBPSLogin(hc),
		// SIWC 登录（Sign in with ChatGPT）：同样是**无服务端会话**的登录面——
		// authorize URL / 回调校验 / 换码 / 再授权全在 codex-sdk，本行只装配
		// 协议适配器（无 Redis、无配置键、无后台轮询）。
		SIWCLogin: sdkbridge.NewCodexSIWCLogin(),
		// 探测执行器只有**一个**实例：服务面三个字段（Prober / RawProber /
		// ModelLister）指向同一个 *probe.Prober。若各自构造一次执行器就会造出
		// 两个实例，各自的 aiclient URL 缓存与出口 client 都不共享（两套连接池 +
		// 两套缓存失效链路），原文通道与判定通道会看到不同上游视角；模型目录读取
		// 同样要复用这一份出口池（否则管理面拉目录另开一套连接）。
		Prober:             accountProber,
		RawProber:          accountProber,
		ModelLister:        accountProber,
		BPSProbe:           bpsProbe,
		SupplierViewReload: viewReload,
		// AX5：钱包写后触发一次资金域重载（service 不 import billing，接口注入）。
		// billing 关闭时 f.billBalances=nil ⇒ orgFundReloader 返回真 nil 接口。
		OrgFundReload: orgFundReloader(f.billBalances),
		TimeLocation:  svcLoc,
		// 订阅锚点网格的墙钟时区（设计 §7.2 F7；任务 spec `subscription-service` §2）：
		// 同一份 `server.time_zone` 派生两个消费方——订阅锚点的「每月 1 日 07:00」按该
		// 时区解释，落库前一律 `.UTC()`；它**不**参与统计时区（统计时区仍是请求级参数）。
		// **空 = UTC**（与 TimeLocation 的 nil = 进程本地不同）：归一化只有一处——
		// `service.New` 的 `subscriptionLocation(deps.SubscriptionLocation)`，本行
		// 原样传 nil/时区，**不**在组合根再包一层（两处归一会让"空=UTC"这句注释
		// 与真实行为有两条可能的分叉点）。
		SubscriptionLocation: svcLoc,
		// Retention 三表原件（不预先折 min：读 N 张表取最保守 floor 是
		// domain.StatsKinds 的 Tables 推论，spec §4.5）。
		Retention: domain.Retention{
			Log:    cfg.Usage.LogRetentionDays,
			ErrLog: cfg.Usage.ErrLogRetentionDays,
			Stats:  cfg.Usage.StatsRetentionDays,
		},
		ClearBalanceWarningCooldown:     bwCooldown,
		RecoverLatch:                    latchStore,
		RecoverHealthClear:              runtimeHealth,
		DeletionQuota:                   runtimeHealth,
		DefaultMaxConcurrency:           cfg.Scheduler.DefaultMaxConcurrency,
		RoutingObservationRetentionDays: cfg.Routing.ObservationRetentionDays,
		SupplierThawGranularity:         cfg.Supplier.ThawGranularity,
		CompileNotify:                   sched,
		MailEnqueue:                     mailW,
		PaymentRegistry:                 paymentReg,
		SettingsSnapshot:                settingsSnap,
	}
	if err := deps.Validate(); err != nil {
		fatalf("service deps: %v", err)
	}
	log.Info("service assembly", logx.String("features", strings.Join(deps.Features(), ",")))
	svc := service.New(deps)
	f.svc = svc
	// 快照注册表装配（统一生命周期）：五路快照（auth/scheduler/rules/pricing/
	// balances——billing 关闭不注册）登记 scope 与 Reload。注册只登记元数据
	// （零 DB），首刷统一在构造链完成后执行（见下 ReloadAll——单一启动入口，
	// 各模块构造内不自行 reload）。scope 分发 = settings 变更 → ScopeSettings
	// 声明方（auth gate N 预算）；其余变更类型仍走去抖器，注册表不重复
	// 接管（周期 ticker 亦各模块自管，边界见 internal/snapshot 包注释）。
	snapReg := snapshot.New()
	for _, s := range []snapshot.Snapshot{
		authSnapshot{auth},
		schedSnapshot{sched},
		ruleSnapshot{ruleEngine},
		pricingSnapshot{svc},
	} {
		if err := snapReg.Register(s); err != nil {
			fatalf("snapshot register: %v", err)
		}
	}
	f.snapReg = snapReg
	if f.billBalances != nil { // 与 invBalances 同纪律：billing 关闭不注册
		if err := snapReg.Register(balanceSnapshot{f.billBalances}); err != nil {
			fatalf("snapshot register: %v", err)
		}
	}
	// 供应商财务视图快照登记（enabled=true 才构造）：使视图三态
	// （loaded/revision/last_success/stale_age，§4.4/A13④）进入快照注册表——
	// /ops snapshots 段呈现 LastReload/LastError（NotReady = 失败轮错误，保留
	// 旧视图）；workers 段呈现 loader 计数 + Obs（见 supplierViewLoader）。
	if f.supplierViewLoader != nil {
		if err := snapReg.Register(supplierViewSnapshot{loader: f.supplierViewLoader}); err != nil {
			fatalf("snapshot register: %v", err)
		}
	}
	// NOTIFY 监听装配。变更分发器放装配侧——notify 不 import
	// invalidate（依赖环约束）。
	f.risk = risk.New(repos, rdb, log)
	disp := &dispatcher{
		inv:       inv,
		riskWake:  f.risk.Wake,
		svc:       svc,
		snapshots: snapReg,
		log:       log,
	}
	f.disp = disp
	// NOTIFY 监听 worker（Name="notify"）：独立 pgx 连接 LISTEN c3api_invalidate；
	// 断线指数退避重连 + 重连即全量刷新（R8）；Src 跳过自播（省重复 reload）。
	listener := notify.NewListener(notify.ListenerConfig{
		DSN:        cfg.DB.DSN,
		Src:        src,
		Dispatcher: disp,
		Log:        log,
	})
	f.listener = listener
	// 60s 周期鉴权快照兜底（NOTIFY 丢失/断连期间 key 与用户变更最长 60s
	// 收敛；现状 auth 无周期 reload，是兜底缺口——auth-sync worker 补位。
	// 在其 Reload 内接入 N 与预算重分配，本 worker 侧无需再改）。
	authSync := newAuthSync(auth, 0, log)
	f.authSync = authSync
	if cfg.Billing.Enabled {
		// ledger-cursor（spec 2026-08-23）：游标消费者——不再注入 rec（内存
		// pending 队列已删，billable 行由 usage flusher 单写落库 billed=false，
		// 本 worker 只消费账本游标）；LogRetentionDays 接线 lag 护栏（最老
		// unbilled 行超保留期 80% 高声 Warn）。
		// 构造序反转：warning worker 先建、flusher 后建——sink 经
		// NewFlusher 构造参数一次注入，禁止事后回填。warningW 为具体非 nil
		// *notification.Worker（notification.New 恒非 nil，nil cooldown 即
		// panic），无 typed-nil 风险；旧 "real nil interface" 守卫保护的是
		// 相反方向（flusher→setter 接口装箱），随 setter 删除而失效、此处
		// 不再需要。billing 关闭 → warningW/billFlusher 均为 nil（与旧分支一致）。
		f.warningW = wireBalanceWarning(bwCooldown, svc, mailW, log)
		f.billFlusher = billing.NewFlusher(billing.FlushConfig{
			FlushInterval:          cfg.Billing.FlushInterval,
			BalanceRefreshInterval: cfg.Billing.BalanceRefreshInterval,
			LogRetentionDays:       cfg.Usage.LogRetentionDays,
		}, repos, f.billBalances, log, f.warningW)
		f.billHooks = &proxy.BillingHooks{
			Resolver:   svc,
			Balances:   f.billBalances,
			Flusher:    f.billFlusher,
			TierPolicy: svc.ServiceTierPolicy,
		}
	}

	return f
}

// bpsProber is the service.BPSAccountProbe adapter over the shared BPS instance.
// It resolves the account egress spec and maps local SDK credential errors to a
// fixed 400; upstream failures are returned in the ProbeResult by the SDK.
type bpsProber struct {
	bps *sdkbridge.BPS
}

func (p *bpsProber) ProbeAccount(ctx context.Context, in service.BPSAccountProbeRequest) (domain.ProbeResult, error) {
	if p == nil || p.bps == nil {
		return domain.ProbeResult{}, errors.New("cmd/server: BPS probe adapter not configured")
	}
	if in.Credential == nil {
		return domain.ProbeResult{}, fmt.Errorf("%w: BPS probe credential missing", service.ErrInvalidInput)
	}
	client := p.bps.ProbeEgress(in.Credential.AccountID, in.Egress)
	res, err := p.bps.ProbeAccount(ctx, sdkbridge.BPSProbeRequest{
		Credential: *in.Credential, Egress: client, Transport: in.Transport,
		Format: in.Format, RequestedModel: in.RequestedModel, UpstreamModel: in.UpstreamModel, Input: in.Input,
	})
	if err != nil {
		// Prepare only constructs client/auth: an AccountFatal here means the
		// stored credential itself is unusable (malformed JWT, claim mismatch),
		// so it is a fixed 400 rather than a 500 with SDK text.
		if errors.Is(err, sdkbridge.ErrBPSIdentityMismatch) || errors.Is(err, sdkbridge.ErrBPSProfileRequired) ||
			errors.Is(err, credential.ErrUnsupported) || errors.Is(err, sdkbridge.ErrBPSEgressRequired) ||
			sdkbridge.ClassifyBPSFailure(err).Kind == sdkbridge.BPSFailureAccountFatal {
			return domain.ProbeResult{}, fmt.Errorf("%w: BPS probe credential invalid", service.ErrInvalidInput)
		}
		return domain.ProbeResult{}, err
	}
	return res, nil
}

// orgFundReloader 把 *billing.Balances 转成 service.OrgFundReloader（AX5：钱包
// credit/debit/write_off 成功后 kick 一次资金域异步重载，缩短「充值后 ≤10s 仍
// 402」窗口）。nil Balances（billing.enabled=false）返回**真 nil 接口**——nil
// *billing.Balances 装箱成非 nil 接口会让 Service 的 nil 守卫失效 ⇒ 写面 kick
// 打到 nil receiver panic（typed-nil 教训同 supplierViewReloader / invBalances）。
func orgFundReloader(b *billing.Balances) service.OrgFundReloader {
	if b == nil {
		return nil
	}
	return b
}

// initOrgPolicy 组织政策域**启动首载**（AX4）：返回 error 而不是直接 fatalf——
// 调用点（newBillingFace）的既有纪律是「装配期校验失败即 fatalf」
// （deps.Validate / snapshot register 同款）；抽成函数让「政策域首载失败 ⇒
// 返回 error」这条判据可以直接单测（TestInitOrgPolicyFailsOnPolicyLoad）。
//
// 为什么必须 fail-fast：政策视图决定谁付钱。首载失败若继续启动，ResolvePayer 会
// 把空政策视图读成「没有组织」⇒ 有个人余额的组织成员被静默按个人扣费（S-N2）。
// 运行期装载失败是另一回事：保留上一份成功快照 + WARN（ReloadMultipliers）。
func initOrgPolicy(ctx context.Context, bal *billing.Balances) error {
	if err := bal.ReloadMultipliersStrict(ctx); err != nil {
		return fmt.Errorf("org policy initial load failed (startup fail-fast: the policy view decides who pays; an empty view would silently charge org members personally): %w", err)
	}
	return nil
}
