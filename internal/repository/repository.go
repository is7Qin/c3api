// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package repository 用 ent 实现持久化，对外只暴露 domain 类型。
package repository

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
)

// Repository 聚合各实体仓库（绑定单一 client + driver；WithTx 复用同一构造函数
// newRepository 构造 tx 版实例）。
type Repository struct {
	Proxies        *ProxyRepo // 出口代理条目（proxy；spec-proxy-pool M1a 数据层）
	Templates      *TemplateRepo
	Accounts       *AccountRepo
	Groups         *GroupRepo
	Users          *UserRepo
	Keys           *KeyRepo
	ManagementKeys *ManagementKeyRepo // 管理 API key（mk-，spec 2026-10-09）
	Assignments    *GroupAssignmentRepo
	// Orgs 组织政策轴三表（spec 2026-12-12-org-shared-balance P1）：raw SQL 面，
	// 无 ent 实体（0016 手写迁移，理由见 org_repo.go 文件头）。承载组织的
	// CRUD/成员替换/组织级分组授予 + billing 政策域的两个装载器。
	Orgs     *OrgRepo
	Settings *SettingRepo
	Usages   *UsageRepo  // usage_logs 明细（消费面改名：log → usage 语义）
	ErrLogs  *ErrLogRepo // err_logs 错误审计明细（分表设计）
	// AttemptLogs attempt_logs 尝试明细（只写不读：S3 的查询走 SQL，故无 ent
	// 实体——raw SQL 批量插入，见 attemptlog_repo.go）。
	AttemptLogs *AttemptLogRepo
	Stats       *StatRepo
	Rules       RuleStore
	Redemptions *RedemptionRepo
	Orders      *OrderRepo // 支付订单（spec 支付网关 §4-1）
	// PaymentAccounts / PaymentChannels 支付账户与渠道（spec 支付网关 v2
	// §3-1/§3-2）：**只走独立提交**，绝不进 TxStore（入账事务里不允许账户 CRUD）。
	// 注意方法名与上游账号集（Accounts）撞名：账户都是 CreateAccount/ListAccounts，
	// 故 service 侧接线必须用子仓库或带 Payment 前缀的门面方法。
	PaymentAccounts *PaymentAccountRepo
	PaymentChannels *PaymentChannelRepo
	PriceEntries    *PriceEntryRepo
	PriceVariants   *PriceVariantRepo
	// GroupPriceOverrides 分组级价格覆盖（spec group-price-override）：raw SQL
	// 两表（0008），读/装载走 PricingStore、写替换/删除只走 TxStore——锁与替换
	// 必须同事务（_repo.go 文件头）。
	GroupPriceOverrides *GroupPriceOverrideRepo
	Billing             *BillingRepo // 扣费落库
	// ProbeRules / ProbeRuleStates 探测规则与账号×规则状态格（spec-probe-rules：
	// raw SQL，无 ent 实体——理由见 probe_rule_repo.go 文件头）。两个都在这里
	// 构造一次；WithTx 复用 newRepository，因此事务面拿到的是同一形态。
	ProbeRules      *ProbeRuleRepo
	ProbeRuleStates *ProbeRuleStateRepo
	// AccountConditions 账号级条件投影（spec probe-conditions §5.3：唯一聚合语句的
	// 载体，raw SQL 面）。与上面两个子仓库同批构造。
	AccountConditions *AccountConditionsRepo
	Partitions        *PartitionRepo   // 分区表 bootstrap/retention（usage_logs + err_logs + attempt_logs + usage_stats + usage_entity_stats）
	TemplateExts      *TemplateExtRepo // 模板类型化扩展（template_ext 1:1； 数据层，消费接线）
	// AccountExts 账号类型化鉴权扩展（account_ext 1:1； 数据层，消费接线）。
	//
	// 它**直接满足** `sdkbridge.RotationStore`（唯一方法 `WriteOAuthRotationCAS`，
	// K + 旧 AT 双围栏）：装配点把 `repos.AccountExts` 原样投给
	// `cmd/server/wiring_codex.go` 的 `RotationDeps.Store`，**没有**适配层。门面
	// （本类型）与 `service.AccountExtStore` 都**不**持有轮转写方法——轮转写面在
	// 全仓只有这一个名字，不存在更宽的第二道门。
	AccountExts    *AccountExtRepo
	EmailTemplates *EmailTemplateRepo // 邮件模板（email_template；邮件服务）
	BalanceLogs    *BalanceLogRepo    // 余额变动记录（balance_logs；管理面留痕 + 分页查看）
	Client         *ent.Client
	// driver 为原始 dialect.Driver：原子资源方法/条件递增等 raw SQL 走它
	//（ent v0.14 生成代码无 ExecContext/QueryContext，raw SQL 无客户端入口）；
	// WithTx 内为事务驱动（txDriver），保证 raw SQL 与 ent 构建器同连接。
	driver dialect.Driver
	// pool 为 pgx 连接池（生产 NewWithPG 注入；nil = 测试/无池装配）。供应商
	// 记账链/解冻链的显式多语句事务走它（形态同 Billing 结算语句；WithTx 内为
	// nil → 事务面回落）。
	pool *pgxpool.Pool
	// supplier 供应商业务面持久面（SupplierRepo(cfg) 装配后置位；service 门面经
	// 它派发 overview/earnings/chunks/settlements/apply——实现 service.SupplierStore）。
	supplier *SupplierRepo
}

// New 用既有 driver 构建仓库（PG 生产：entsql.OpenDB(dialect.Postgres, db)；测试：
// pgxmock 适配器）。不注入 pgx 连接池——Stats.Upsert 的 COPY 批量写路径需要
// NewWithPG；未注入池时 Upsert 返回显式错误（不静默降级回 raw SQL）。
// migrate 超时由生产路径经 NewWithPG 控制（测试/工具等短生命周期路径内部用
// Background——migrate 失败即返回错误，无悬挂风险）。
func New(drv dialect.Driver, migrate bool) (*Repository, error) {
	return NewWithPG(context.Background(), drv, migrate, nil)
}

// NewWithPG 同 New，附加 pgx 连接池（Stats 聚合 SQL 直查直写 + advisory lock
// 专用连接：生产 main.go 传 OpenPG 池；池与 ent driver 同 DSN 共享连接上限
// max_conns）。
// ctx 供 migrate（ent Schema.Create）使用——生产 main 传 startupCtx
// （30s 预算，超时 fatal 文案 "db bootstrap timed out after 30s" 可归因）。
//
// migrate=true 是**测试/工具专用**的 ent 自动迁移：它按 ent schema 建出的是
// `0001_baseline` 的冻结形状，**不会**应用 0002+ 的增量迁移（例如
// account_ext 的两条部分唯一索引）。需要与生产一致 schema 的 PG 用例请用
// pgtest（它在模板库上跑内嵌迁移）；任何生产路径都必须走 NewWithoutMigrate，
// schema 变更只归 `-migrate up`。
func NewWithPG(ctx context.Context, drv dialect.Driver, migrate bool, pool *pgxpool.Pool) (*Repository, error) {
	client := ent.NewClient(ent.Driver(drv))
	if migrate {
		// usage_logs/err_logs 经 migrateHookExcludesPartitioned 从迁移列表过滤
		// ——分区表 DDL 由 Partitions.EnsureUsageLogPartitioned/
		// EnsureErrLogPartitioned 独占管理（atlas 对分区表 diff 规划期必失败，
		// 真实 PG 实测结论见 partition.go）。
		if err := client.Schema.Create(ctx, migrateHookExcludesPartitioned()); err != nil {
			return nil, err
		}
	}
	return newRepository(client, drv, pool), nil
}

// NewWithoutMigrate 构建仓库且**不建任何 schema**（生产启动路径的唯一入口）。
//
// 为什么要有这个具名变体：`NewWithPG(ctx, drv, false, pool)` 把「不迁移」表达成
// 一个裸 bool 字面量——调用点读起来与「传错了一个开关」无法区分，而它承载的是
// 「schema 只归版本化迁移管」这条结构性约束。命名即契约：看到 NewWithoutMigrate
// 就知道本进程绝不写 schema；需要建表的人只能去 `-migrate up`。
//
// 测试/工具里仍可用 NewWithPG(..., true, ...) 走 ent 自动迁移（既有用例依赖），
// 但它只建 0001 基线——依赖 0002+ 形状的用例必须用 pgtest。
func NewWithoutMigrate(ctx context.Context, drv dialect.Driver, pool *pgxpool.Pool) (*Repository, error) {
	return NewWithPG(ctx, drv, false, pool)
}

// newRepository 用给定 client/driver 构建全量仓库：New/NewWithPG/WithTx 复用
// 同一构造函数；WithTx 注入 tx client + 事务驱动，fn 内所有方法调用都走 tx ——
// pool 进 Stats（离线聚合 SQL 直查直写自 Acquire 独立连接，不进
// 事务；advisory lock 专用连接持锁整周期——池连接复用即丢锁）与 Billing（
// ledger-cursor：结算语句 pgx 直连事务 + 游标 advisory lock 专用连接；
// WithTx 传 nil → 事务内回落 ent 载体，见 billing_settle.go）。
func newRepository(client *ent.Client, drv dialect.Driver, pool *pgxpool.Pool) *Repository {
	accounts := &AccountRepo{client: client, driver: drv}
	return &Repository{
		Proxies:             &ProxyRepo{client: client, driver: drv},
		Templates:           &TemplateRepo{client: client, driver: drv},
		Accounts:            accounts,
		Groups:              &GroupRepo{client: client, driver: drv},
		Users:               &UserRepo{client: client, driver: drv},
		Keys:                &KeyRepo{client: client, driver: drv},
		ManagementKeys:      &ManagementKeyRepo{client: client},
		Assignments:         &GroupAssignmentRepo{client: client},
		Orgs:                &OrgRepo{driver: drv, client: client},
		Settings:            &SettingRepo{client: client},
		Usages:              &UsageRepo{client: client, pool: pool},
		ErrLogs:             &ErrLogRepo{client: client},
		AttemptLogs:         &AttemptLogRepo{driver: drv},
		Stats:               &StatRepo{client: client, pool: pool},
		Rules:               &RuleRepo{client: client},
		Redemptions:         &RedemptionRepo{client: client, driver: drv},
		Orders:              &OrderRepo{client: client, driver: drv},
		PaymentAccounts:     &PaymentAccountRepo{client: client},
		PaymentChannels:     &PaymentChannelRepo{client: client},
		PriceEntries:        &PriceEntryRepo{client: client, driver: drv},
		PriceVariants:       &PriceVariantRepo{client: client},
		GroupPriceOverrides: &GroupPriceOverrideRepo{driver: drv},
		Billing:             &BillingRepo{client: client, driver: drv, pool: pool},
		ProbeRules:          &ProbeRuleRepo{driver: drv},
		ProbeRuleStates:     &ProbeRuleStateRepo{driver: drv, pool: pool},
		AccountConditions:   &AccountConditionsRepo{driver: drv, pool: pool},
		Partitions:          &PartitionRepo{driver: drv},
		TemplateExts:        &TemplateExtRepo{client: client, driver: drv},
		AccountExts:         &AccountExtRepo{client: client, driver: drv},
		EmailTemplates:      &EmailTemplateRepo{client: client},
		BalanceLogs:         &BalanceLogRepo{client: client},
		Client:              client,
		driver:              drv,
		pool:                pool,
	}
}

// SupplierRepo 用本门面的 client/driver/pool 与供应商配置构造记账链/解冻链
// 持久面（实现 supplierport.CreditStore 等消费面接口）。cfg 携带记账链读取所需的
// 生效默认（share_bp_default / freeze 默认与开关 / 粒度）。
func (r *Repository) SupplierRepo(cfg SupplierRepoConfig) *SupplierRepo {
	r.supplier = &SupplierRepo{client: r.Client, pool: r.pool, cfg: cfg}
	return r.supplier
}

// --- SupplierStore 门面（service.SupplierStore）---

func (r *Repository) SupplierOverview(ctx context.Context, uid int64) (*domain.SupplierOverview, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.SupplierOverview(ctx, uid)
}

func (r *Repository) SupplierChunks(ctx context.Context, uid int64, limit, offset int) ([]domain.SupplierChunk, int64, error) {
	if r.supplier == nil {
		return nil, 0, errSupplierNoPool
	}
	return r.supplier.SupplierChunks(ctx, uid, limit, offset)
}

func (r *Repository) SupplierEarnings(ctx context.Context, uid int64, limit, offset int) ([]domain.SupplierEarning, int64, error) {
	if r.supplier == nil {
		return nil, 0, errSupplierNoPool
	}
	return r.supplier.SupplierEarnings(ctx, uid, limit, offset)
}

func (r *Repository) ListSupplierSettlements(ctx context.Context, uid int64, limit, offset int) ([]*domain.SupplierSettlement, int64, error) {
	if r.supplier == nil {
		return nil, 0, errSupplierNoPool
	}
	return r.supplier.ListSupplierSettlements(ctx, uid, limit, offset)
}

func (r *Repository) ApplySettlement(ctx context.Context, req domain.ApplySettlementRequest, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.ApplySettlement(ctx, req, actor)
}

// --- 管理面结算审批门面（service.SupplierAdminStore）---

func (r *Repository) ListSupplierSettlementsAdmin(ctx context.Context, filter domain.SupplierSettlementFilter, limit, offset int) ([]*domain.SupplierSettlement, int64, error) {
	if r.supplier == nil {
		return nil, 0, errSupplierNoPool
	}
	return r.supplier.ListSupplierSettlementsAdmin(ctx, filter, limit, offset)
}

func (r *Repository) ListSupplierBalances(ctx context.Context, limit, offset int) ([]domain.SupplierBalance, int64, error) {
	if r.supplier == nil {
		return nil, 0, errSupplierNoPool
	}
	return r.supplier.ListSupplierBalances(ctx, limit, offset)
}

func (r *Repository) PatchSupplierBalance(ctx context.Context, uid int64, p domain.SupplierBalancePatch) (*domain.SupplierBalance, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.PatchSupplierBalance(ctx, uid, p)
}

func (r *Repository) ApproveSettlement(ctx context.Context, id, expectedRevision int64, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.ApproveSettlement(ctx, id, expectedRevision, actor)
}

func (r *Repository) RejectSettlement(ctx context.Context, id, expectedRevision int64, reason *string, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.RejectSettlement(ctx, id, expectedRevision, reason, actor)
}

func (r *Repository) ClaimSettlement(ctx context.Context, id, expectedRevision, amountMillis int64, payee domain.SupplierPayeeSnapshot, risk domain.SupplierRiskEvidence, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.ClaimSettlement(ctx, id, expectedRevision, amountMillis, payee, risk, actor)
}

func (r *Repository) ConfirmFailedSettlement(ctx context.Context, id, expectedRevision int64, in domain.SupplierPayoutFailureConfirmation, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.ConfirmFailedSettlement(ctx, id, expectedRevision, in, actor)
}

func (r *Repository) PaidSettlement(ctx context.Context, id, expectedRevision int64, externalRef string, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.PaidSettlement(ctx, id, expectedRevision, externalRef, actor)
}

func (r *Repository) AdminApplySettlement(ctx context.Context, req domain.ApplySettlementRequest, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if r.supplier == nil {
		return nil, errSupplierNoPool
	}
	return r.supplier.AdminApplySettlement(ctx, req, actor)
}

// --- 事务（核心） ---

// txDriver 把 dialect.Tx 包装成 dialect.Driver（镜像 ent 内部 txDriver 语义）：
// ent 构建器与 raw SQL（原子资源方法/IncrementUsed）经同一驱动 → 同一事务连接。
// Commit/Rollback 为 nop，由 WithTx 直接对 dialect.Tx 提交/回滚。
type txDriver struct {
	drv dialect.Driver
	tx  dialect.Tx
}

func (d *txDriver) Dialect() string                        { return d.drv.Dialect() }
func (d *txDriver) Close() error                           { return nil }
func (d *txDriver) Tx(context.Context) (dialect.Tx, error) { return d, nil }
func (d *txDriver) Commit() error                          { return nil }
func (d *txDriver) Rollback() error                        { return nil }
func (d *txDriver) Exec(ctx context.Context, query string, args, v any) error {
	return d.tx.Exec(ctx, query, args, v)
}
func (d *txDriver) Query(ctx context.Context, query string, args, v any) error {
	return d.tx.Query(ctx, query, args, v)
}

// TxStore WithTx 事务回调面：兑换编排/测试在单事务内仅经此面访问
// 资源更新与兑换数据。*Repository 实现（WithTx 注入 tx 版实例，全部走同一事务
// 连接）；service 层 fake 实现同面做事务语义模拟（回滚断言的前提——
// 回调参数因此用接口而非 *Repository，同时约束 applier 无法绕过 tx 面）。
// 面内任一步失败 → 整体回滚。
type TxStore interface {
	CreateCodes(ctx context.Context, codes []*domain.RedemptionCode) error
	GetUse(ctx context.Context, codeID, userID int64) (*domain.RedemptionUse, error)
	GetByCode(ctx context.Context, code string) (*domain.RedemptionCode, error)
	UpdateUserBalance(ctx context.Context, userID, delta int64) error
	// CreateBalanceLog 余额变动记录（注册默认余额/管理面建用户/管理面改余额/
	// 兑换码）；与对应 users.balance 变更同事务提交（原子不变量，spec §4）。
	CreateBalanceLog(ctx context.Context, l *domain.BalanceLog) error
	// CreateUser/UpdateUser/GetUser 供注册、管理面建用户/改余额与兑换读回余额
	// 的事务内使用（签名与 *Repository 既有方法一致，仅列入事务面白名单）。
	CreateUser(ctx context.Context, u *domain.User) (*domain.User, error)
	UpdateUser(ctx context.Context, p *UserPatch) (*domain.User, error)
	GetUser(ctx context.Context, id int64) (*domain.User, error)
	// UsersByNormalizedEmail 折叠邮箱（lower(btrim(email))）匹配的全部账号 id：
	// 邀请 accept 的**事务内**登录邮箱校验（spec §9.3「同一事务」）唯一读面。
	UsersByNormalizedEmail(ctx context.Context, emailNormalized string) ([]int64, error)
	UpdateUserMaxConcurrency(ctx context.Context, userID int64, value int) error
	CreateTempBalance(ctx context.Context, userID int64, amount int64, expiresAt *time.Time, note *string) error
	CreateUse(ctx context.Context, use *domain.RedemptionUse) error
	IncrementUsed(ctx context.Context, codeID int64) (bool, error)
	// 组授予（SetGroupAssignments/SetUserGroups 的替换循环包 WithTx——
	// 授予/专属倍率/撤销/组内读全部入同一事务，中途失败整体回滚）。
	GrantGroup(ctx context.Context, groupID, userID int64) error
	SetAssignmentMultiplier(ctx context.Context, groupID, userID int64, m *int) error
	RevokeGroup(ctx context.Context, groupID, userID int64) error
	ListAssignmentsByGroup(ctx context.Context, groupID int64) ([]*domain.GroupAssignment, error)
	// ListAssignmentsByUser SetUserGroups 替换循环内读（撤销判定与写同一事务）。
	ListAssignmentsByUser(ctx context.Context, userID int64) ([]*domain.GroupAssignment, error)
	// 普通建号与分组；绑定导入只接受首次查重的前置条件，不在事务中追随胜者。
	CreateAccount(ctx context.Context, a *domain.Account) (*domain.Account, error)
	SetAccountGroups(ctx context.Context, accountID int64, groupIDs []int64) error
	CreateBoundAccount(ctx context.Context, initial *domain.Account, material *domain.AccountExt, groupID *int64, previous *AccountBinding) (*domain.Account, error)
	AdminReimportAccountExtCAS(ctx context.Context, material *domain.AccountExt, expected BindingVersion) error
	TerminateAccounts(ctx context.Context, rows []AccountTermination, unblocked map[domain.DeletionQuotaKey]bool) error
	// 价格条目删除级联（同事务先删变体后删条目；条目删除携带 manual 源
	// 守卫，litellm 行 → ErrConflict，守卫触发整体回滚变体零损伤；冒烟发现 2026-08-24）。
	DeletePriceEntryManual(ctx context.Context, model string) error
	DeletePriceVariantsByModel(ctx context.Context, model string) error
	// 分组级价格覆盖写面（spec group-price-override §7.1 r4 定稿：6 个方法缺一
	// 不可）。LockGroupPriceWrites = 单参 pg_advisory_xact_lock(namespace^groupID)；
	// Get 是锁后读现有规则数；Count 是锁后计数（EXISTS 口径与 INNER JOIN 一致）；
	// Replace 是 tx 版整体替换（不自开事务）；Delete 走 rules:[] 短路删除路径；
	// DeleteByModel 供 DeletePriceEntry 同事务级联（返回删除行数供日志）。读与
	// 组删除清理不走本面（PricingStore）。
	LockGroupPriceWrites(ctx context.Context, groupID int64) error
	GetGroupPriceOverride(ctx context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error)
	CountGroupPriceOverrides(ctx context.Context, groupID int64) (models, rules int64, err error)
	ReplaceGroupPriceOverride(ctx context.Context, groupID int64, model string, mode *domain.PriceMode, rules []*domain.PriceVariant) (*domain.GroupPriceOverride, error)
	DeleteGroupPriceOverride(ctx context.Context, groupID int64, model string) error
	DeleteGroupPriceOverridesByModel(ctx context.Context, model string) (int64, error)
	// 管理 API key（mk-）创建/列表/更新/删除的事务内使用（签名与 *Repository
	// 一致，仅列入事务面白名单；创建随外层事务回滚而回滚——spec 2026-10-09）。
	CreateManagementKey(ctx context.Context, k *domain.ManagementKey) (*domain.ManagementKey, error)
	ListManagementKeysByUser(ctx context.Context, userID int64) ([]*domain.ManagementKey, error)
	UpdateManagementKey(ctx context.Context, p *ManagementKeyPatch) (*domain.ManagementKey, error)
	DeleteManagementKey(ctx context.Context, userID, id int64) (string, error)
	// 网关收款：行锁读单（FOR UPDATE）与条件迁移置 paid（0 行 → ErrConflict）。
	// MarkOrderPaid 的 `WHERE status='pending'` 是纵深防御，主判据是行锁 + 状态
	// switch（F37）。
	LockOrderByOutTradeNo(ctx context.Context, outTradeNo string) (*domain.Order, error)
	MarkOrderPaid(ctx context.Context, id, codeID int64, tradeNo string, rawNotify *string) error
	// 人工命令先锁原单或插入临时单，再锁用户、认领凭证，随履约一起提交。
	LockAdminOrder(ctx context.Context, id int64) (*domain.Order, error)
	LockOrderUsers(ctx context.Context, actor domain.FundsActor, beneficiaryID int64) error
	GetOrderReceipt(ctx context.Context, ref string) (*domain.AdminOrder, error)
	InsertManualOrder(ctx context.Context, order *domain.Order) (*domain.Order, error)
	GetOrderAdjustment(ctx context.Context, id int64) (*domain.BalanceLog, error)
	ClaimOrderAction(ctx context.Context, action domain.OrderAdminAction) (bool, error)
	MarkManualPaid(ctx context.Context, id int64, from domain.OrderStatus, action string, codeID *int64) error
	CloseOrder(ctx context.Context, id int64, failReason *string) (*domain.Order, error)
	// 建收银台失败时，只有成功关闭未绑定订单的事务才可继续取消订阅。
	CloseUnboundOrder(ctx context.Context, id int64) (bool, error)
	// 组织政策轴的替换写（spec 2026-12-12-org-shared-balance P1）：成员与组织级
	// 分组授予都是「列表 = 目标集合」的替换语义，删不在列表的行 + upsert 列表行
	// 必须与调用方事务同连接（先例 SetGroupAssignments 的 applyGroupAssignments）。
	ReplaceOrgMembers(ctx context.Context, orgID int64, ownerUserID int64, userIDs []int64) ([]*domain.OrgMember, error)
	ReplaceOrgGroupAssignments(ctx context.Context, orgID int64, assigns []*domain.OrgGroupAssignment) ([]*domain.OrgGroupAssignment, error)
	// 组织资金轴写面（spec 2026-12-12-org-shared-balance P3）：多语句同事务
	// （改 → 插流水），事务归属调用方。锁序按 K7′ 冻结：
	// org_wallets → organizations(FOR KEY SHARE) → org_members → users。
	// Amount 一律毫分正数；requestKey 非 nil 时幂等（重复请求返回 (钱包, false)）。
	// LockOrganization 是**成员类事务**（budget reset / 成员额度 / P4 软删·邀请）的
	// 第一条语句；**动钱包的原语不要先调它**（钱包必须先行，见 org_funds_repo.go 头注）。
	LockOrganization(ctx context.Context, orgID int64) error
	CreditOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error)
	DebitOrgWallet(ctx context.Context, orgID, amount int64, kind string, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error)
	WriteOffOrgWallet(ctx context.Context, orgID, amount int64, requestKey *string, actorID *int64, memo *string) (*domain.OrgWallet, bool, error)
	UpdateOrgMemberFunds(ctx context.Context, p *domain.OrgMemberFundPatch) (*domain.OrgFundMember, error)
	ResetOrgMemberBudget(ctx context.Context, orgID, userID, actorID int64) (int64, error)
	// 组织 owner 面（spec 2026-12-12-org-shared-balance §9.2/§19，P4）。
	// **转账锁序**（K7′ 权威序）：TransferOrgFunds 的前两条语句就是
	// org_wallets(FOR UPDATE) → organizations(FOR KEY SHARE)，之后才 org_members → users；
	// 调用方只许用 service.orgFundTransferTx 包住（**不**预锁 organizations）。
	// 其余写原语（LockOrgOwner/RemoveOrgMember/邀请生命周期/InsertOrgAudit）与
	// 成员类事务同形：调用方事务首语句 LockOrganization（service.orgFundPolicyTx）。
	LockOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error)
	LockOrganizationKeyShare(ctx context.Context, orgID int64) error
	LockOrgOwner(ctx context.Context, orgID, userID int64) error
	LockOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error)
	TransferOrgFunds(ctx context.Context, req *domain.OrgTransferRequest) (*domain.OrgTransferResult, error)
	RemoveOrgMember(ctx context.Context, orgID, targetUserID, actorID int64) (*domain.OrgMember, error)
	// LeaveOrgMember 成员**自退**（/api/user/me/org/leave）：首语句 LockOrganization =
	// 成员类事务的组织锚（K7′）→ LockOrgMember → owner ⇒ ErrConflict（409）→ 软删
	// status='removed' → 审计 member_leave（actor = target = 本人）。**不复用**
	// RemoveOrgMember：那个的 action 固定 member_remove 且要求 LockOrgOwner（K9），
	// 自退没有 owner 可比。调用方事务仍必须是 orgFundPolicyTx（org_fund_lock_order_test）。
	LeaveOrgMember(ctx context.Context, orgID, userID int64) (*domain.OrgMember, error)
	InsertOrgAudit(ctx context.Context, e *domain.OrgAuditEntry) error
	CreateOrgInvite(ctx context.Context, orgID int64, emailNormalized, tokenHash string, invitedBy int64, expiresAt time.Time) (*domain.OrgInvite, error)
	ResendOrgInvite(ctx context.Context, orgID, inviteID int64, tokenHash string, expiresAt time.Time) (*domain.OrgInvite, error)
	// GetPendingOrgInvite / OrgMemberEmailActive 是邀请创建事务内的**同连接**读面：
	// 事务已持 organizations 行锁时若经 service.store 的池面再申请第二个连接，
	// MaxConns 打满时会与等这把行锁的会话互等（PG 死锁检测看不见的 Go 侧死锁，
	// 至多耗到 ctx/lock_timeout）。二者与写原语同事务 ⇒ 判定是事务权威读。
	GetPendingOrgInvite(ctx context.Context, orgID int64, emailNormalized string) (*domain.OrgInvite, error)
	OrgMemberEmailActive(ctx context.Context, orgID int64, emailNormalized string) (bool, error)
	RevokeOrgInvite(ctx context.Context, orgID, inviteID int64) (*domain.OrgInvite, error)
	LockOrgInviteByToken(ctx context.Context, orgID int64, tokenHash string) (*domain.OrgInvite, error)
	MarkOrgInviteStatus(ctx context.Context, orgID, inviteID int64, status domain.OrgInviteStatus) (*domain.OrgInvite, error)
	AcceptOrgInviteMembership(ctx context.Context, orgID, inviteID, userID int64) (*domain.OrgMember, error)
	// PatchOrganizationAudited owner 改名 + 审计（单语句 CTE；调用方事务已持
	// organizations 锚与 owner 复核）。管理面的 PatchOrganization 保持不变。
	PatchOrganizationAudited(ctx context.Context, orgID int64, name string, actorID int64, action domain.OrgAuditAction) (*domain.Organization, error)
	// 订阅制四表 + orders 四列的事务写面（任务 spec `subscription-service` §4.2/§11）。
	// 全部是 raw SQL（0023 是手写迁移，无 ent 实体），且**没有**子仓库结构体：
	// 这些方法直接挂在 *Repository 上，WithTx 里 `r.driver` 即 txDriver
	// （理由见 subscription_repo.go 文件头）。
	SubscriptionTxStore
}

// SubscriptionTxStore 是订阅制在**事务面**的方法集（spec §4.2 固定的方法集合；
// 嵌入 `TxStore`，因此 service 事务闭包里的 `tx` 参数就能调用它们）。
//
// 事务归属调用方：本接口的每个方法都假设自己跑在 `WithTx` 的闭包里（`FOR UPDATE`
// 的行锁随事务提交/回滚释放；非事务面调用等于没锁）。
//
// 锁序（spec §4.2 / 设计 §7.3，**冻结**）：
// `subscription_cycles → temp_balances → users → subscriptions`。
// 具体到本接口：
//
//	GetOpenCycleForUpdate / GetCycleForUpdate   ← 第一把锁（周期行）
//	LockTempBalanceAmount / CreateTempBalanceReturningID / ZeroTempBalance
//	                                            ← 第二把锁（授信行）
//	DebitUserBalanceIfEnough                    ← 第三把锁（users）
//	UpdateSubscription* / SetAutoRenew / SetCanceledAt
//	                                            ← 最后（subscriptions）
//
// **禁止**在锁过 users 之后**反向加锁既有行**（再对既有 temp/cycles 行取 `FOR UPDATE`/
// `UPDATE`），也**禁止**先锁 temp 再锁 cycle（ABBA ⇒ 与 FEFO 结算语句的
// `temp_balances → users` 交叉成 40P01）。**新行的 `INSERT` 不构成反向锁**：它写的是
// 本事务刚创建的行，别的车道读不到（提交前无可见性），因此不会与 FEFO 形成环——
// 升级路径正是在扣完 users 之后 `INSERT` 新授信行（见 `subscription.go` 的 ⑨/⑪ 段）。
//
// 履约分支是唯一的例外形状：它在**订单行锁之后立刻锁订阅行**（spec §1 的 ②/④ 都
// 要求先 `FOR UPDATE` 该订阅行再判分支），随后才进 cycles → temp → users。这与
// 升级/收口路径不构成环——那两条路径都不持有 subscriptions 行锁去等 cycles 行锁。
type SubscriptionTxStore interface {
	// GetPlan 续费价与提醒用的套餐名共用一次事务内读取（含软删行）。
	GetPlan(ctx context.Context, id int64) (*domain.SubscriptionPlan, error)

	// --- 订阅行 ---
	CreateSubscription(ctx context.Context, s *domain.Subscription) (*domain.Subscription, error)
	// GetSubscriptionForUpdate 按 id 锁订阅行；缺失 → ErrNotFound。
	GetSubscriptionForUpdate(ctx context.Context, id int64) (*domain.Subscription, error)
	// GetActiveSubscriptionForUserForUpdate 锁该用户当前活跃订阅
	// （`pending/active/grace`）；没有 → (nil, nil)。
	GetActiveSubscriptionForUserForUpdate(ctx context.Context, userID int64) (*domain.Subscription, error)
	// CancelAbandonedPurchasePendings 弃单清理（spec §1.1 的**单条**`NOT EXISTS` SQL）：
	// 把该用户「没有有效未决订阅单」的 `source='purchase'` pending 行置 canceled
	// （`status`/`canceled_at` 成对），返回被取消的行 id 供调用方补写审计事件。
	//
	// 同一条语句还做第二件事（0024 复核轮 F1）：把该用户名下**挂在终态订阅上**
	// （`subscriptions.status IN ('canceled','expired')`）以及 `subscription_id IS NULL`
	// 的孤儿未决订阅单置 `closed`。它们不可能再被发放，却占着
	// `orders_one_pending_subscription_per_user` 的唯一名额 ⇒ 不清掉就会让 checkout 永久
	// 409。`active`/`grace`/`pending` 订阅名下的未决单**不动**（那是用户正在付的钱）。
	// 实现与边界见 `subscription_repo.go`。
	CancelAbandonedPurchasePendings(ctx context.Context, userID int64) ([]int64, error)
	// UpdateSubscriptionTerms 只改当前条款七列（影响后续每期；不动当前周期/授信）。
	UpdateSubscriptionTerms(ctx context.Context, s *domain.Subscription) error
	// UpdateSubscriptionActivation 写 `period_start/period_end/status='active'`（issue 的最后一句）。
	UpdateSubscriptionActivation(ctx context.Context, id int64, periodStart, periodEnd time.Time, status domain.SubscriptionStatus) error
	UpdateSubscriptionStatus(ctx context.Context, id int64, status domain.SubscriptionStatus) error
	SetAutoRenew(ctx context.Context, id int64, enabled bool) error
	// SetCanceledAt 写终态时间**并**把 status 落成 canceled（两列必须同时写，见实现注释）。
	SetCanceledAt(ctx context.Context, id int64, at time.Time) error

	// --- 周期行 ---
	// NextCycleIndex 锁订阅后取下一个槽号（含已收口段，无周期行时为 0）。
	NextCycleIndex(ctx context.Context, subID int64) (int, error)
	// ListCycles 按槽号、段号升序读历史，供补发重放匹配实际期末和段。
	ListCycles(ctx context.Context, subID int64) ([]*domain.SubscriptionCycle, error)
	// GetCycleForUpdate 按 (订阅, 槽号, 段号) 锁周期行；没有 → (nil, nil)。
	GetCycleForUpdate(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error)
	// GetOpenCycleForUpdate 锁「最近一个未收口周期」；没有 → (nil, nil)。
	GetOpenCycleForUpdate(ctx context.Context, subID int64) (*domain.SubscriptionCycle, error)
	// InsertCycle 是发放幂等闸门：`ON CONFLICT DO NOTHING` ⇒ `(0, false, nil)` =
	// 该槽已发放（**不是错误**）。
	InsertCycle(ctx context.Context, c *domain.SubscriptionCycle) (int64, bool, error)
	SetCycleGrant(ctx context.Context, cycleID, tempID int64) error
	// SetCycleSettled 收口（`settled_at IS NULL` 谓词）；重放返回既存值且 Applied=false。
	SetCycleSettled(ctx context.Context, cycleID int64, reason domain.SubscriptionCloseReason, unused int64) (domain.SubscriptionCycleSettlement, error)
	UpdateCycleGranted(ctx context.Context, cycleID, granted int64) error
	UpdateCycleUpgrade(ctx context.Context, cycleID int64, changeKind string, bp int, granted, discount, charged int64, tempID *int64, orderID *int64) error

	// --- 授信行 / 余额 ---
	CreateTempBalanceReturningID(ctx context.Context, userID, amount int64, expiresAt *time.Time, note *string) (int64, error)
	LockTempBalanceAmount(ctx context.Context, tempID int64) (int64, error)
	SetTempBalanceAmount(ctx context.Context, tempID, amount int64) error
	ZeroTempBalance(ctx context.Context, tempID int64) error
	// DebitUserBalanceIfEnough 条件扣永久余额；余额不足 → (0, false, nil)，不是错误。
	DebitUserBalanceIfEnough(ctx context.Context, userID, amount int64) (int64, bool, error)
	// CreateBalanceLog 余额流水（升级的 `subscription_charge`）与扣款同事务提交。
	CreateBalanceLog(ctx context.Context, l *domain.BalanceLog) error

	// --- 订阅订单（orders 四列） ---
	CreateSubscriptionOrder(ctx context.Context, o *domain.Order) (*domain.Order, error)
	SubscriptionOrderMeta(ctx context.Context, orderID int64) (*domain.SubscriptionOrderMeta, error)
	MarkOrderPaidNoCode(ctx context.Context, id int64, tradeNo string, rawNotify *string) error
	BackfillOrderSubscription(ctx context.Context, orderID, subID int64) error
	GetPendingOrderBySubscription(ctx context.Context, subID int64) (*domain.Order, error)
	// GetPendingOrderForSlot / ListPaidOrdersForSlot 同一 (订阅, 槽号, 段) 的未决 / 已付
	// 订单，语义刻意不同（评审 B 的 M2 / Low 2）：
	//   - `GetPendingOrderForSlot` **按用户过滤**（只复用将要被扣款的那个用户自己的单）；
	//   - `ListPaidOrdersForSlot` **不按用户过滤**、返回全部已付单（`ORDER BY id`），
	//     由 sweep 挑「本用户最早一张」发放、其余写审计（同用户多余 ⇒ `double_pay`、
	//     跨用户 ⇒ `late_payment_manual(user_mismatch)`）。只取最早一张会让跨用户脏单
	//     永久挡住本用户的已付单。
	// 两者都必须是**事务面**方法（与锁订阅行同连接）。
	GetPendingOrderForSlot(ctx context.Context, subID, userID int64, cycle, segment int) (*domain.Order, error)
	// TryLockForeignPendingForSlot 建单冲突回滚后，持订阅锁复核并锁住他人的同槽未决单；忙则跳过。
	TryLockForeignPendingForSlot(ctx context.Context, subID, userID int64, cycle, segment int) (bool, error)
	ListPaidOrdersForSlot(ctx context.Context, subID int64, cycle, segment int) ([]*domain.Order, error)
	// ClosePendingSubscriptionOrders 终止收口时关闭该订阅的未决订阅单
	// （`status='pending' → 'closed'`，条件迁移、重放安全）。
	//
	// **`cycle`/`segment` 传负值 = 该维度不过滤（全槽）**（0024 契约步）：终止路径
	// （吊销 / 到期 / 折算不足）一律用 `-1, -1`——落终态之后**任何**槽的未决单都不可能
	// 再被发放（履约分支对 expired/canceled 只写 `late_payment_manual`），按槽关单会在
	// 用户列表里留下别的槽（续费槽的余额不足单、升级段的历史单）的永久「待支付」。
	// 签名不变（避免接口/fake 扩散），`0` 仍是真实槽号。
	// 语义与理由见 `subscription_order_repo.go`。
	ClosePendingSubscriptionOrders(ctx context.Context, subID int64, cycle, segment int) error

	// --- 审计事件（同事务写：状态迁移与审计必须同生同灭） ---
	InsertEvent(ctx context.Context, e *domain.SubscriptionEvent) error
}

// WithTx 在单事务内执行 fn：ent `Tx().Client()` 模式构造 tx 版 Repository
// （复用 newRepository，注入 tx client + 事务驱动），fn 内所有方法调用（含原子资源
// 方法）都走 tx；fn 返回错误 → 整体回滚，nil → Commit。兑换编排用：
// applier 必须只经 tx 面调资源更新，任一步失败（含 use 冲突/计数用尽）全部回滚。
func (r *Repository) WithTx(ctx context.Context, fn func(TxStore) error) error {
	_, err := r.withTx(ctx, fn)
	return err
}

func (r *Repository) withTx(ctx context.Context, fn func(TxStore) error) (commitPhase bool, err error) {
	tx, err := r.driver.Tx(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() // nolint:errcheck // Commit 成功后 Rollback 返回 ErrTxDone，忽略
	drv := &txDriver{tx: tx, drv: r.driver}
	tr := newRepository(ent.NewClient(ent.Driver(drv)), drv, nil) // 事务内不挂 pgx 池：Upsert COPY 自 Acquire 独立连接，不进 tx 面
	if err := fn(tr); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// execUpdate 执行 UPDATE 构建器，返回受影响行数（raw SQL 统一入口；
// dialect.Driver.Exec 的 v 形参为 *sql.Result，见 pgxmock 测试适配器同款）。
// 注意：裸 sql.Update 构建器无方言信息（默认反引号引号），执行前按驱动方言设置
// （PG → 双引号），否则 Postgres 报语法错误。
func execUpdate(ctx context.Context, drv dialect.Driver, u *entsql.UpdateBuilder) (int64, error) {
	u.SetDialect(drv.Dialect())
	query, args := u.Query()
	var res sql.Result
	if err := drv.Exec(ctx, query, args, &res); err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- Store 门面：Repository 聚合全部实体仓库，实现 service.Store（装配入口用）。 ---

// 出口代理条目（proxy；spec-proxy-pool M1b 写面）。写面入参是 ProxyCreate /
// ProxyUpdate（可写列 + 凭据三态），见 ProxyRepo 的 DTO 注释。
func (r *Repository) CreateProxy(ctx context.Context, in ProxyCreate) (int64, error) {
	return r.Proxies.CreateProxy(ctx, in)
}

func (r *Repository) ListProxies(ctx context.Context, q *ListQuery) ([]domain.Proxy, int64, error) {
	return r.Proxies.ListProxies(ctx, q)
}

func (r *Repository) GetProxy(ctx context.Context, id int64) (domain.Proxy, error) {
	return r.Proxies.GetProxy(ctx, id)
}

func (r *Repository) UpdateProxy(ctx context.Context, in ProxyUpdate) error {
	return r.Proxies.UpdateProxy(ctx, in)
}

func (r *Repository) DeleteProxy(ctx context.Context, id int64) error {
	return r.Proxies.DeleteProxy(ctx, id)
}

func (r *Repository) WriteProxyProbe(ctx context.Context, id int64, at time.Time, ok bool, errText, ip string) error {
	return r.Proxies.WriteProxyProbe(ctx, id, at, ok, errText, ip)
}

// LookupProxyForBinding 绑定谓词的跨 scope 窄读（§3.6）：判「能不能绑」而非「能不能
// 看」，故不受调用方作用域限制——见 ProxyRepo.LookupProxyForBinding 注释。
func (r *Repository) LookupProxyForBinding(ctx context.Context, id int64) (ProxyBindingInfo, error) {
	return r.Proxies.LookupProxyForBinding(ctx, id)
}

func (r *Repository) CreateTemplate(ctx context.Context, t *domain.Template) (*domain.Template, error) {
	return r.Templates.CreateTemplate(ctx, t)
}

func (r *Repository) GetTemplate(ctx context.Context, id int64) (*domain.Template, error) {
	return r.Templates.GetTemplate(ctx, id)
}

func (r *Repository) GetTemplatesByIDs(ctx context.Context, ids []int64) ([]*domain.Template, error) {
	return r.Templates.GetTemplatesByIDs(ctx, ids)
}

func (r *Repository) ListTemplates(ctx context.Context, q ListQuery) ([]*domain.Template, int64, error) {
	return r.Templates.ListTemplates(ctx, q)
}

func (r *Repository) UpdateTemplate(ctx context.Context, t *domain.Template) (*domain.Template, error) {
	return r.Templates.UpdateTemplate(ctx, t)
}

func (r *Repository) DeleteTemplate(ctx context.Context, id int64) error {
	return r.Templates.DeleteTemplate(ctx, id)
}

func (r *Repository) DeleteTemplatesBatch(ctx context.Context, ids []int64) error {
	return r.Templates.DeleteTemplatesBatch(ctx, ids)
}

func (r *Repository) UpdateTemplatesBatch(ctx context.Context, ids []int64, p TemplatePatch) error {
	return r.Templates.UpdateTemplatesBatch(ctx, ids, p)
}

func (r *Repository) CreateAccount(ctx context.Context, a *domain.Account) (*domain.Account, error) {
	return r.Accounts.CreateAccount(ctx, a)
}

func (r *Repository) GetAccount(ctx context.Context, id int64) (*domain.Account, error) {
	return r.Accounts.GetAccount(ctx, id)
}

func (r *Repository) GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error) {
	return r.Accounts.GetAccountWithTemplate(ctx, id)
}

func (r *Repository) ListAccounts(ctx context.Context, q ListQuery) ([]*domain.Account, int64, error) {
	return r.Accounts.ListAccounts(ctx, q)
}

// FindMissingOwnedAccountID 报告 ids 中第一个越出当前作用域的 id（usage 聚合面的整批
// 前置校验；作用域未注入 = 管理面全量 ⇒ 恒 false）。
func (r *Repository) FindMissingOwnedAccountID(ctx context.Context, ids []int64) (int64, bool, error) {
	return r.Accounts.FindMissingOwnedAccountID(ctx, ids)
}

func (r *Repository) FailAccountCAS(ctx context.Context, id int64, expectedRevision, expectedFailureEpoch int64, source string, failedAt time.Time, reason string) error {
	return r.Accounts.FailAccountCAS(ctx, id, expectedRevision, expectedFailureEpoch, source, failedAt, reason)
}

func (r *Repository) RecoverAccountCAS(ctx context.Context, id int64, expectedRevision int64) error {
	return r.Accounts.RecoverAccountCAS(ctx, id, expectedRevision)
}

func (r *Repository) DeleteAccount(ctx context.Context, id int64) error {
	return r.Accounts.DeleteAccount(ctx, id)
}

func (r *Repository) DeleteAccountsBatch(ctx context.Context, ids []int64) error {
	return r.Accounts.DeleteAccountsBatch(ctx, ids)
}

func (r *Repository) UpdateAccountsBatch(ctx context.Context, ids []int64, p AccountPatch) ([]AccountWriteResult, error) {
	return r.Accounts.UpdateAccountsBatch(ctx, ids, p)
}

func (r *Repository) SetAccountGroups(ctx context.Context, accountID int64, groupIDs []int64) error {
	return r.Accounts.SetAccountGroups(ctx, accountID, groupIDs)
}

func (r *Repository) GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error) {
	return r.Accounts.GetAccountGroups(ctx, accountID)
}

func (r *Repository) CreateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error) {
	return r.Groups.CreateGroup(ctx, g)
}

func (r *Repository) GetGroup(ctx context.Context, id int64) (*domain.Group, error) {
	return r.Groups.GetGroup(ctx, id)
}

func (r *Repository) ListGroups(ctx context.Context, q ListQuery) ([]*domain.Group, int64, error) {
	return r.Groups.ListGroups(ctx, q)
}

func (r *Repository) UpdateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error) {
	return r.Groups.UpdateGroup(ctx, g)
}

func (r *Repository) DeleteGroup(ctx context.Context, id int64) error {
	return r.Groups.DeleteGroup(ctx, id)
}

func (r *Repository) DeleteGroupsBatch(ctx context.Context, ids []int64) error {
	return r.Groups.DeleteGroupsBatch(ctx, ids)
}

func (r *Repository) UpdateGroupsBatch(ctx context.Context, ids []int64, p GroupPatch) error {
	return r.Groups.UpdateGroupsBatch(ctx, ids, p)
}

// --- 模板/账号类型化扩展（数据层；消费接线） ---

// UpsertTemplateExt 守卫写门面（spec §4.3：唯一写入口）：事务 + 父行锁 + 判定
// 回调的语义全在 TemplateExtRepo.UpsertTemplateExt，门面只透传——**不得**在此
// 或任何别的门面方法里另开一条不判定的写路径。
func (r *Repository) UpsertTemplateExt(ctx context.Context, e *domain.TemplateExt, decide TemplateExtDecide) (*domain.TemplateExt, bool, error) {
	return r.TemplateExts.UpsertTemplateExt(ctx, e, decide)
}

func (r *Repository) GetTemplateExt(ctx context.Context, templateID int64) (*domain.TemplateExt, error) {
	return r.TemplateExts.GetTemplateExt(ctx, templateID)
}

func (r *Repository) UpsertAccountExt(ctx context.Context, e *domain.AccountExt) (*domain.AccountExt, error) {
	return r.AccountExts.UpsertAccountExt(ctx, e)
}

func (r *Repository) TryInsertAccountExt(ctx context.Context, e *domain.AccountExt) (bool, error) {
	return r.AccountExts.TryInsertAccountExt(ctx, e)
}

func (r *Repository) GetAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error) {
	return r.AccountExts.GetAccountExt(ctx, accountID)
}

// GetOwnedAccountExt 作用域内的 ext 单读（供应商面越域 ⇒ ErrNotFound，不读 ext）。
func (r *Repository) GetOwnedAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error) {
	return r.AccountExts.GetOwnedAccountExt(ctx, accountID)
}

// GetOwnedAccountCredential 额度面的凭据投影：凭据列与父行 identity_revision 在
// 一条 owner-scoped SQL 里读出（作用域谓词 AND 在同一语句的 WHERE 里）。
func (r *Repository) GetOwnedAccountCredential(ctx context.Context, accountID int64) (*domain.AccountCredential, error) {
	return r.AccountExts.GetOwnedAccountCredential(ctx, accountID)
}

// FindAccountExtByCodexKey 组合幂等键查重（批量导入——(codex_email,
// codex_account_id) 双条件；缺行 → ErrNotFound）。
func (r *Repository) FindAccountExtByCodexKey(ctx context.Context, codexEmail, codexAccountID string, credType credential.Type) (*AccountBinding, error) {
	return r.AccountExts.FindAccountExtByCodexKey(ctx, codexEmail, codexAccountID, credType)
}

func (r *Repository) AdminUpsertAccountExtCAS(ctx context.Context, e *domain.AccountExt, expectedRevision int64) (*domain.AccountExt, error) {
	return r.AccountExts.AdminUpsertAccountExtCAS(ctx, e, expectedRevision)
}

// --- 用户 ---

func (r *Repository) CreateUser(ctx context.Context, u *domain.User) (*domain.User, error) {
	return r.Users.CreateUser(ctx, u)
}

func (r *Repository) GetUser(ctx context.Context, id int64) (*domain.User, error) {
	return r.Users.GetUser(ctx, id)
}

func (r *Repository) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	return r.Users.GetUserByEmail(ctx, email)
}

// UsersByNormalizedEmail 折叠邮箱（lower(btrim(email))）匹配的全部账号 id：
// 邀请 accept 的**事务内**登录邮箱校验（F3）+ 大小写变体歧义保护（F2）。
func (r *Repository) UsersByNormalizedEmail(ctx context.Context, emailNormalized string) ([]int64, error) {
	return r.Users.UsersByNormalizedEmail(ctx, emailNormalized)
}

// CountUsers 用户总数（注册 bootstrap：表空 = 首个注册 = platform_admin）。
func (r *Repository) CountUsers(ctx context.Context) (int64, error) {
	return r.Users.CountUsers(ctx)
}

func (r *Repository) ListUsers(ctx context.Context, q ListQuery) ([]*domain.User, int64, error) {
	return r.Users.ListUsers(ctx, q)
}

func (r *Repository) UpdateUser(ctx context.Context, p *UserPatch) (*domain.User, error) {
	return r.Users.UpdateUser(ctx, p)
}

func (r *Repository) UpdateUserPassword(ctx context.Context, id int64, passwordHash string) error {
	return r.Users.UpdateUserPassword(ctx, id, passwordHash)
}

func (r *Repository) UpdateUserBalanceWarningThreshold(ctx context.Context, userID int64, threshold int64) (*domain.User, int64, error) {
	return r.Users.UpdateUserBalanceWarningThreshold(ctx, userID, threshold)
}

// CreateTempBalance 临时额度行（注册赠品；UserRepo 扩展方法，不新增独立
// repo 字段——避免与并行任务的门面改动冲突）。
func (r *Repository) CreateTempBalance(ctx context.Context, userID int64, amount int64, expiresAt *time.Time, note *string) error {
	return r.Users.CreateTempBalance(ctx, userID, amount, expiresAt, note)
}

// ListUserTempBalances 用户侧有效临时额度（UserRepo 扩展方法）。
func (r *Repository) ListUserTempBalances(ctx context.Context, userID int64, limit, offset int) (domain.TempBalancePage, error) {
	return r.Users.ListUserTempBalances(ctx, userID, limit, offset)
}

// ListTempBalances 管理侧临时额度全量列表（UserRepo 扩展方法）。
func (r *Repository) ListTempBalances(ctx context.Context, q ListQuery, userID int64) (domain.TempBalancePage, error) {
	return r.Users.ListTempBalances(ctx, q, userID)
}

// ListUserEmails 批量取邮箱（/api/admin/users-top TopN 回填；id IN 一次查询）。
func (r *Repository) ListUserEmails(ctx context.Context, ids []int64) (map[int64]string, error) {
	return r.Users.ListUserEmails(ctx, ids)
}

// CreateBalanceLog 余额变动记录写入（TxStore 面；与对应 users.balance 变更同事务）。
func (r *Repository) CreateBalanceLog(ctx context.Context, l *domain.BalanceLog) error {
	return r.BalanceLogs.CreateBalanceLog(ctx, l)
}

// ListUserBalanceLogs 某用户的余额变动记录（/api/admin/users/{id}/balance-logs；
// WHERE user_id + 分页 + sort 白名单）。
func (r *Repository) ListUserBalanceLogs(ctx context.Context, userID int64, q ListQuery) ([]*domain.BalanceLog, int64, error) {
	return r.BalanceLogs.ListUserBalanceLogs(ctx, userID, q)
}

// --- 客户端 key ---

func (r *Repository) CreateKey(ctx context.Context, k *domain.Key) (*domain.Key, error) {
	return r.Keys.CreateKey(ctx, k)
}

func (r *Repository) GetKey(ctx context.Context, id int64) (*domain.Key, error) {
	return r.Keys.GetKey(ctx, id)
}

func (r *Repository) GetKeyByRaw(ctx context.Context, raw string) (*domain.Key, error) {
	return r.Keys.GetKeyByRaw(ctx, raw)
}

func (r *Repository) ListKeysByUser(ctx context.Context, userID int64, q ListQuery) ([]*domain.Key, int64, error) {
	return r.Keys.ListKeysByUser(ctx, userID, q)
}

// ListKeys 管理端全量 key 列表（/api/admin/keys；UserID/GroupID 零值不过滤——
// 软删过滤 + 3 键 sort 白名单见 KeyRepo.ListKeys）。
func (r *Repository) ListKeys(ctx context.Context, q ListQuery) ([]*domain.Key, int64, error) {
	return r.Keys.ListKeys(ctx, q)
}

func (r *Repository) UpdateKey(ctx context.Context, p *KeyPatch) (*domain.Key, error) {
	return r.Keys.UpdateKey(ctx, p)
}

func (r *Repository) RotateKey(ctx context.Context, id int64, newRaw string) (*domain.Key, error) {
	return r.Keys.RotateKey(ctx, id, newRaw)
}

func (r *Repository) DeleteKey(ctx context.Context, id int64) error {
	return r.Keys.DeleteKey(ctx, id)
}

func (r *Repository) DeleteKeysByGroup(ctx context.Context, groupID int64) ([]string, error) {
	return r.Keys.DeleteKeysByGroup(ctx, groupID)
}

// --- 管理 API key（mk-，spec 2026-10-09） ---

func (r *Repository) CreateManagementKey(ctx context.Context, k *domain.ManagementKey) (*domain.ManagementKey, error) {
	return r.ManagementKeys.CreateManagementKey(ctx, k)
}

func (r *Repository) ListManagementKeysByUser(ctx context.Context, userID int64) ([]*domain.ManagementKey, error) {
	return r.ManagementKeys.ListManagementKeysByUser(ctx, userID)
}

func (r *Repository) UpdateManagementKey(ctx context.Context, p *ManagementKeyPatch) (*domain.ManagementKey, error) {
	return r.ManagementKeys.UpdateManagementKey(ctx, p)
}

func (r *Repository) DeleteManagementKey(ctx context.Context, userID, id int64) (string, error) {
	return r.ManagementKeys.DeleteManagementKey(ctx, userID, id)
}

// --- 组授予 ---

func (r *Repository) GrantGroup(ctx context.Context, groupID, userID int64) error {
	return r.Assignments.Grant(ctx, groupID, userID)
}

// SetAssignmentMultiplier 设置/清除该用户在该组的专属价格倍率（
// 按组；m = nil → 清除为未设置 → 回退组倍率）。
func (r *Repository) SetAssignmentMultiplier(ctx context.Context, groupID, userID int64, m *int) error {
	return r.Assignments.SetMultiplier(ctx, groupID, userID, m)
}

func (r *Repository) RevokeGroup(ctx context.Context, groupID, userID int64) error {
	return r.Assignments.Revoke(ctx, groupID, userID)
}

func (r *Repository) ListAssignmentsByUser(ctx context.Context, userID int64) ([]*domain.GroupAssignment, error) {
	return r.Assignments.ListByUser(ctx, userID)
}

func (r *Repository) ListAssignmentsByGroup(ctx context.Context, groupID int64) ([]*domain.GroupAssignment, error) {
	return r.Assignments.ListByGroup(ctx, groupID)
}

// ListGroupsForUser 用户可见组（public + 直接授予的 private）。语义 A（组织授予的
// 私有组也可见）的 union 在 **service** 层做：它需要同一份 org 授予行集来喂展示
// 倍率候选（X6+X9 的单条判据），放在门面里会变成第二次查询或第二套判据。
func (r *Repository) ListGroupsForUser(ctx context.Context, userID int64) ([]*domain.Group, error) {
	return r.Assignments.ListGroupsForUser(ctx, userID)
}

// GetGroupsByIDs 批量取组（语义 A union 用；一次 ID IN，替代逐 id GetGroup）。
func (r *Repository) GetGroupsByIDs(ctx context.Context, ids []int64) ([]*domain.Group, error) {
	return r.Groups.GetGroupsByIDs(ctx, ids)
}

// LoadGroupAccounts 单组账号（删组前组内账号校验用——含账号组显式拒绝 409；
// 与调度器 Loader 同一数据源，已删账号过滤同语义）。
func (r *Repository) LoadGroupAccounts(ctx context.Context, groupID int64) ([]*domain.Account, error) {
	return r.Groups.LoadGroupAccounts(ctx, groupID)
}

// --- settings ---

func (r *Repository) GetSetting(ctx context.Context, key string) (*domain.Setting, error) {
	return r.Settings.Get(ctx, key)
}

func (r *Repository) GetAllSettings(ctx context.Context) ([]*domain.Setting, error) {
	return r.Settings.GetAll(ctx)
}

func (r *Repository) SetSetting(ctx context.Context, key string, typ domain.SettingType, value string) (*domain.Setting, error) {
	return r.Settings.Set(ctx, key, typ, value)
}

// --- 邮件模板（邮件服务；验证码已迁 Redis，spec 2026-08-25-emailcode-redis-migration §2.3） ---

func (r *Repository) GetEmailTemplate(ctx context.Context, purpose string) (*domain.EmailTemplate, error) {
	return r.EmailTemplates.GetEmailTemplate(ctx, purpose)
}

func (r *Repository) ListEmailTemplates(ctx context.Context) ([]*domain.EmailTemplate, error) {
	return r.EmailTemplates.ListEmailTemplates(ctx)
}

func (r *Repository) UpsertEmailTemplate(ctx context.Context, purpose, subject, bodyText string) (*domain.EmailTemplate, error) {
	return r.EmailTemplates.UpsertEmailTemplate(ctx, purpose, subject, bodyText)
}

func (r *Repository) DeleteEmailTemplate(ctx context.Context, purpose string) error {
	return r.EmailTemplates.DeleteEmailTemplate(ctx, purpose)
}

func (r *Repository) ListRules(ctx context.Context, enabled *bool) ([]domain.Rule, error) {
	return r.Rules.ListRules(ctx, enabled)
}

func (r *Repository) CreateRule(ctx context.Context, rl domain.Rule) (int64, error) {
	return r.Rules.CreateRule(ctx, rl)
}

func (r *Repository) UpdateRule(ctx context.Context, rl domain.Rule) error {
	return r.Rules.UpdateRule(ctx, rl)
}

func (r *Repository) DeleteRule(ctx context.Context, id int64) error {
	return r.Rules.DeleteRule(ctx, id)
}

func (r *Repository) DeleteRulesBatch(ctx context.Context, ids []int64) error {
	return r.Rules.DeleteRulesBatch(ctx, ids)
}

func (r *Repository) CountRules(ctx context.Context) (int64, error) {
	return r.Rules.CountRules(ctx)
}

func (r *Repository) QueryUsages(ctx context.Context, q UsageQuery) ([]*domain.UsageLog, error) {
	return r.Usages.QueryUsages(ctx, q)
}

// ScanUsageAgg 批量账号 usage_logs 区间聚合（/api/admin/accounts/usage 查询面；
// LogStore 接口面注入——service 构造注入，测试 fake 直插）。
func (r *Repository) ScanUsageAgg(ctx context.Context, accountIDs []int64, from, to time.Time) (map[int64]*domain.UsageAgg, error) {
	return r.Usages.ScanUsageAgg(ctx, accountIDs, from, to)
}

// InsertErrLogBatch 批量插入错误明细（err_logs；errlog worker 写路径）。
func (r *Repository) InsertErrLogBatch(ctx context.Context, logs []*domain.UsageLog) error {
	return r.ErrLogs.InsertBatch(ctx, logs)
}

// QueryErrLogs err_logs 错误明细分页查询（/err_logs API）。
func (r *Repository) QueryErrLogs(ctx context.Context, q ErrLogQuery) ([]*domain.UsageLog, error) {
	return r.ErrLogs.QueryErrLogs(ctx, q)
}

// --- /api/admin/overview 聚合面（spec 2026-08-14；SQL 侧聚合 + 冷面计数） ---
//
// 统计读面四对方法（Cube/Raw）是**纯执行**：本层与 StatRepo 都不含任何存储判定
// 或时区路由知识——判定唯一入口是 domain.Admit，调用方（service）据 Exec.Storage
// 在这四对方法里选择（见 spec-stats-window-plan-2026-09-25 §4.1）。

func (r *Repository) SummarizeStatsCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*StatSummary, error) {
	return r.Stats.SummarizeStatsCube(ctx, from, to, groupID, zone)
}

func (r *Repository) SummarizeStatsRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*StatSummary, error) {
	return r.Stats.SummarizeStatsRaw(ctx, from, to, groupID, zone)
}

func (r *Repository) ScanStatsDaysCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*StatDayAgg, error) {
	return r.Stats.ScanStatsDaysCube(ctx, from, to, groupID, zone)
}

func (r *Repository) ScanStatsDaysRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*StatDayAgg, error) {
	return r.Stats.ScanStatsDaysRaw(ctx, from, to, groupID, zone)
}

func (r *Repository) CountOverviewResources(ctx context.Context) (*OverviewResourceCounts, error) {
	return r.Stats.CountOverviewResources(ctx)
}

func (r *Repository) StatsTrendCube(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error) {
	return r.Stats.StatsTrendCube(ctx, from, to, unit, groupID, model, zone)
}

func (r *Repository) StatsTrendRaw(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error) {
	return r.Stats.StatsTrendRaw(ctx, from, to, unit, groupID, model, zone)
}

func (r *Repository) StatsTop(ctx context.Context, from, to time.Time, entityType string, by string, limit int) ([]*domain.EntityStatBucket, error) {
	return r.Stats.StatsTop(ctx, from, to, entityType, by, limit)
}

func (r *Repository) StatsEntityTrendCube(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error) {
	return r.Stats.StatsEntityTrendCube(ctx, from, to, unit, entityType, entityID, model, zone)
}

func (r *Repository) StatsEntityTrendRaw(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error) {
	return r.Stats.StatsEntityTrendRaw(ctx, from, to, unit, entityType, entityID, model, zone)
}

func (r *Repository) StatsTTFTSketch(ctx context.Context, from, to time.Time, model string) (*domain.TTFTSummary, error) {
	return r.Stats.StatsTTFTSketch(ctx, from, to, model)
}

func (r *Repository) StatsTTFTExact(ctx context.Context, from, to time.Time, entityType string, entityID int64, model string) (*domain.TTFTSummary, error) {
	return r.Stats.StatsTTFTExact(ctx, from, to, entityType, entityID, model)
}

// --- P5 组织/用户报表的聚合桶读面委托（K15：只读 usage_entity_stats 与
// usage_org_group_hourly，绝不触达 usage_logs；SQL 与判据在 stat_org_query_repo.go） ---

func (r *Repository) OrgUsageByDayAndModel(ctx context.Context, orgID int64, from, to time.Time, model string) ([]domain.OrgUsageDay, []domain.OrgUsageModel, error) {
	return r.Stats.OrgUsageByDayAndModel(ctx, orgID, from, to, model)
}

func (r *Repository) OrgUsageByGroup(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, []domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error) {
	return r.Stats.OrgUsageByGroup(ctx, orgID, from, to, groupID)
}

func (r *Repository) UserKeyUsageByDayAndKey(ctx context.Context, keyIDs []int64, from, to time.Time, model string) ([]domain.UserKeyUsageDay, []domain.UserKeyUsage, error) {
	return r.Stats.UserKeyUsageByDayAndKey(ctx, keyIDs, from, to, model)
}

// --- 兑换码（计费前基础设施） ---

func (r *Repository) CreateCodes(ctx context.Context, codes []*domain.RedemptionCode) error {
	return r.Redemptions.CreateCodes(ctx, codes)
}

func (r *Repository) GetByCode(ctx context.Context, code string) (*domain.RedemptionCode, error) {
	return r.Redemptions.GetByCode(ctx, code)
}

func (r *Repository) GetCode(ctx context.Context, id int64) (*domain.RedemptionCode, error) {
	return r.Redemptions.GetCode(ctx, id)
}

func (r *Repository) ListCodes(ctx context.Context, q ListQuery, typ *domain.RedemptionType, status *domain.RedemptionStatus) ([]*domain.RedemptionCode, int64, error) {
	return r.Redemptions.ListCodes(ctx, q, typ, status)
}

func (r *Repository) ListCodeUses(ctx context.Context, codeID int64, q ListQuery) ([]*domain.RedemptionUse, int64, error) {
	return r.Redemptions.ListCodeUses(ctx, codeID, q)
}

func (r *Repository) ListUsesByUser(ctx context.Context, userID int64, q ListQuery) ([]*domain.RedemptionRecord, int64, error) {
	return r.Redemptions.ListUsesByUser(ctx, userID, q)
}

func (r *Repository) GetUse(ctx context.Context, codeID, userID int64) (*domain.RedemptionUse, error) {
	return r.Redemptions.GetUse(ctx, codeID, userID)
}

func (r *Repository) CreateUse(ctx context.Context, use *domain.RedemptionUse) error {
	return r.Redemptions.CreateUse(ctx, use)
}

func (r *Repository) IncrementUsed(ctx context.Context, codeID int64) (bool, error) {
	return r.Redemptions.IncrementUsed(ctx, codeID)
}

func (r *Repository) DeactivateCodes(ctx context.Context, ids []int64) (int64, error) {
	return r.Redemptions.DeactivateCodes(ctx, ids)
}

// --- 统一价格条目 ---

func (r *Repository) UpsertPriceEntriesFromLiteLLM(ctx context.Context, rows []*domain.PriceEntry) (int, error) {
	return r.PriceEntries.UpsertFromLiteLLM(ctx, rows)
}
func (r *Repository) UpsertPriceEntryManual(ctx context.Context, m *PriceEntryManual) (*domain.PriceEntry, error) {
	return r.PriceEntries.UpsertManual(ctx, m)
}
func (r *Repository) DeletePriceEntryManual(ctx context.Context, model string) error {
	return r.PriceEntries.DeleteManual(ctx, model)
}
func (r *Repository) DeletePriceVariantsByModel(ctx context.Context, model string) error {
	return r.PriceVariants.DeleteByModel(ctx, model)
}
func (r *Repository) ListPriceEntries(ctx context.Context, q ListQuery, source *domain.PricingSource, mode *domain.PriceMode, provider *string, model string) ([]*domain.PriceEntry, int64, error) {
	return r.PriceEntries.ListPriceEntries(ctx, q, source, mode, provider, model)
}
func (r *Repository) ManualEntryModels(ctx context.Context) ([]string, error) {
	return r.PriceEntries.ManualEntryModels(ctx)
}

func (r *Repository) GetPriceEntry(ctx context.Context, model string) (*domain.PriceEntry, error) {
	return r.PriceEntries.GetPriceEntry(ctx, model)
}
func (r *Repository) ListPriceVariants(ctx context.Context, model string) ([]*domain.PriceVariant, error) {
	return r.PriceVariants.ListByModel(ctx, model)
}
func (r *Repository) ListAllPriceVariants(ctx context.Context) ([]*domain.PriceVariant, error) {
	return r.PriceVariants.ListAll(ctx)
}
func (r *Repository) UpsertPriceVariantsFromLiteLLM(ctx context.Context, variants []*domain.PriceVariant) (int, error) {
	return r.PriceVariants.UpsertFromLiteLLM(ctx, variants)
}

func (r *Repository) ReplacePriceVariants(ctx context.Context, model string, variants []*domain.PriceVariant) ([]*domain.PriceVariant, error) {
	return r.PriceVariants.ReplaceBatch(ctx, model, variants)
}

// --- 分组级价格覆盖（spec group-price-override §7.1/§7.2） ---
//
// 读/组删除清理（PricingStore 4 个）+ 写面 6 个（TxStore）都落在 GroupPriceOverrides；
// GetGroupPriceOverride 同时服务两面（读面单查与写事务内「锁后读现有规则数」是
// 同一个查询，只是由谁的事务执行）。
func (r *Repository) ListAllGroupPriceOverrides(ctx context.Context) ([]*domain.GroupPriceOverride, error) {
	return r.GroupPriceOverrides.ListAll(ctx)
}

func (r *Repository) ListGroupPriceOverrides(ctx context.Context, groupID int64) ([]*domain.GroupPriceOverride, error) {
	return r.GroupPriceOverrides.ListByGroup(ctx, groupID)
}

func (r *Repository) GetGroupPriceOverride(ctx context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error) {
	return r.GroupPriceOverrides.Get(ctx, groupID, model)
}

func (r *Repository) DeleteGroupPriceOverridesByGroup(ctx context.Context, groupID int64) error {
	return r.GroupPriceOverrides.DeleteByGroup(ctx, groupID)
}

func (r *Repository) LockGroupPriceWrites(ctx context.Context, groupID int64) error {
	return r.GroupPriceOverrides.LockWrites(ctx, groupID)
}

func (r *Repository) CountGroupPriceOverrides(ctx context.Context, groupID int64) (int64, int64, error) {
	return r.GroupPriceOverrides.Count(ctx, groupID)
}

func (r *Repository) ReplaceGroupPriceOverride(ctx context.Context, groupID int64, model string, mode *domain.PriceMode, rules []*domain.PriceVariant) (*domain.GroupPriceOverride, error) {
	return r.GroupPriceOverrides.Replace(ctx, groupID, model, mode, rules)
}

func (r *Repository) DeleteGroupPriceOverride(ctx context.Context, groupID int64, model string) error {
	return r.GroupPriceOverrides.Delete(ctx, groupID, model)
}

func (r *Repository) DeleteGroupPriceOverridesByModel(ctx context.Context, model string) (int64, error) {
	return r.GroupPriceOverrides.DeleteByModel(ctx, model)
}

// --- 原子资源更新（UserStore 扩展；普通 client 与 tx client 均可用） ---

func (r *Repository) UpdateUserBalance(ctx context.Context, userID, delta int64) error {
	return r.Users.UpdateUserBalance(ctx, userID, delta)
}

// SettleBalanceBatch Balance 车道结算一个窗口（余额-only 用户；单语句单事务
// 取批→条件扣→透支补刀→标记；桶谓词 COALESCE(user_id,0)%k=bucket——桶级并行
// ），见 BillingRepo（billing_settle.go）。
func (r *Repository) SettleBalanceBatch(ctx context.Context, limit, k, bucket int) (domain.SettlementSummary, error) {
	return r.Billing.SettleBalanceBatch(ctx, limit, k, bucket)
}

// SettleFefoBatch Temp 车道结算一个窗口（temp-active 用户；集合化 FEFO + 差额
// 透支补刀 + 标记一体；桶谓词同上），见 BillingRepo（billing_settle.go）。
func (r *Repository) SettleFefoBatch(ctx context.Context, limit, k, bucket int) (domain.SettlementSummary, error) {
	return r.Billing.SettleFefoBatch(ctx, limit, k, bucket)
}

// SettleOrgBatch org 车道结算一个窗口（payer_kind='org'；A′ 部分覆盖 + 应收 +
// settled_cost_total + 成员额度累加 + 标记一体；桶谓词 payer_id%k=bucket），见
// BillingRepo（billing_settle.go）。独立 summary 类型（K7）。
func (r *Repository) SettleOrgBatch(ctx context.Context, limit, k, bucket int) (domain.OrgSettlementSummary, error) {
	return r.Billing.SettleOrgBatch(ctx, limit, k, bucket)
}

// FetchUnbilledBatch 取未扣账本批（冻结；游标 = 部分索引 WHERE NOT billed）。
func (r *Repository) FetchUnbilledBatch(ctx context.Context, limit int) ([]domain.LedgerRow, error) {
	return r.Billing.FetchUnbilledBatch(ctx, limit)
}

// MarkBilledBulk 纯标记 billed（仅 cost=0 快速路径；幂等）。
func (r *Repository) MarkBilledBulk(ctx context.Context, ids []int64) error {
	return r.Billing.MarkBilledBulk(ctx, ids)
}

// UnbilledLag 游标积压度量（队头两步法：最老可结算行 created_at；ok=false =
// 游标空；lag 护栏数据源 签名收缩）。
func (r *Repository) UnbilledLag(ctx context.Context) (oldestCreated time.Time, ok bool, err error) {
	return r.Billing.UnbilledLag(ctx)
}

// AcquireBillingLock 抢占计费游标会话级 advisory lock（专用连接持锁整周期——
// 双扣防线；抢锁失败 ok=false 本周期跳过）。
func (r *Repository) AcquireBillingLock(ctx context.Context) (release func(), ok bool, err error) {
	return r.Billing.AcquireBillingLock(ctx)
}

// --- usagelog 按日分区（main 装配 bootstrap + retention worker） ---

// EnsureAllTablePartitionsVersion 是全量分区预建的行为版本（spec §2.7）。
//
// 改动 EnsureAllTablePartitions 的**建分区规则**——父表清单、建分区的顺序、预建
// 窗口——就必须 +1：pgtest 的模板 hash 把它算进去，否则测试会 clone 到一份按旧
// 规则建好分区的模板，「补分区逻辑改了」这件事只会表现为夜深人静时的
// `no partition of relation … found`。实现细节（注释、错误文案）不需要 +1。
//
// 2：父表清单 6 → 7（加 attempt_logs，属 0003）。
const EnsureAllTablePartitionsVersion = 2

// EnsureAllTablePartitions 是启动时补齐全部按日分区的入口（spec §2.7）。
// 启动与迁移 CLI 共用 PartitionRepo.EnsurePartitionsAtVersion：前者要求全部父表，
// 后者按迁移实际到达版本筛选。应有父表缺失时报错，不在此处另行建表。
func (r *Repository) EnsureAllTablePartitions(ctx context.Context, from, to time.Time) error {
	return r.Partitions.EnsureAllTablePartitions(ctx, from, to)
}

// EnsureUsageLogPartitioned 分区 bootstrap（幂等）：未分区 → DROP 重建分区表
// + 预建当日/明日分区 + 索引；已分区 → 仅补齐分区。
func (r *Repository) EnsureUsageLogPartitioned(ctx context.Context, now time.Time) error {
	return r.Partitions.EnsureUsageLogPartitioned(ctx, now)
}

// EnsureUsageLogPartitions 预建 [trunc(now), trunc(until)] 每日分区（retention
// worker 防日界竞态；start 边界由传入 now 推导，幂等）。
func (r *Repository) EnsureUsageLogPartitions(ctx context.Context, now, until time.Time) error {
	return r.Partitions.EnsureUsageLogPartitions(ctx, now, until)
}

// DropUsageLogPartitionsBefore DROP 分区下界 < cutoff 的分区（O(1)；返回删除
// 个数）。retention worker 按 LogRetentionDays 调。
func (r *Repository) DropUsageLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropUsageLogPartitionsBefore(ctx, cutoff)
}

// RetireUsageLogPartitions usage_logs 分区退休屏障（spec 2026-10-09 §3.11）：
// 未确认资金事件（未记账正收益行 / 未扣费事件）不随 retention 删除；被挡分区
// 返回 Blocked 供 retention worker 告警。retention worker 按 LogRetentionDays 调。
func (r *Repository) RetireUsageLogPartitions(ctx context.Context, cutoff time.Time) (domain.UsageLogRetireResult, error) {
	return r.Partitions.RetireUsageLogPartitions(ctx, cutoff)
}

// EnsureErrLogPartitioned err_logs 分区 bootstrap（幂等；main 装配在 ent
// migrate 之后调用，与 usage_logs 同路线）。
func (r *Repository) EnsureErrLogPartitioned(ctx context.Context, now time.Time) error {
	return r.Partitions.EnsureErrLogPartitioned(ctx, now)
}

// EnsureErrLogPartitions err_logs 预建 [trunc(now), trunc(until)] 每日分区
// （retention worker 防日界竞态；幂等）。
func (r *Repository) EnsureErrLogPartitions(ctx context.Context, now, until time.Time) error {
	return r.Partitions.EnsureErrLogPartitions(ctx, now, until)
}

// DropErrLogPartitionsBefore err_logs DROP 分区下界 < cutoff 的分区（O(1)；
// 独立保留期——retention worker 按 ErrLogRetentionDays 调）。
func (r *Repository) DropErrLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropErrLogPartitionsBefore(ctx, cutoff)
}

// EnsureAttemptLogPartitions attempt_logs 预建 [trunc(now), trunc(until)] 每日
// 分区（retention worker 防日界竞态——不重启的实例靠它拿到明日分区；幂等）。
func (r *Repository) EnsureAttemptLogPartitions(ctx context.Context, now, until time.Time) error {
	return r.Partitions.EnsureAttemptLogPartitions(ctx, now, until)
}

// DropAttemptLogPartitionsBefore attempt_logs DROP 分区下界 < cutoff 的分区
// （O(1)；独立保留期——retention worker 按 AttemptRetentionDays 调）。
func (r *Repository) DropAttemptLogPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropAttemptLogPartitionsBefore(ctx, cutoff)
}

// EnsureUsageStatsPartitioned usage_stats 分区 bootstrap（幂等；main 装配在
// ent migrate 之后调用——migrate 经钩子跳过分区表，四表同路线）。
func (r *Repository) EnsureUsageStatsPartitioned(ctx context.Context, now time.Time) error {
	return r.Partitions.EnsureUsageStatsPartitioned(ctx, now)
}

// EnsureUsageStatsPartitions usage_stats 预建 [trunc(now), trunc(until)] 每日
// 分区（retention worker 防日界竞态；分区键 bucket_time，幂等）。
func (r *Repository) EnsureUsageStatsPartitions(ctx context.Context, now, until time.Time) error {
	return r.Partitions.EnsureUsageStatsPartitions(ctx, now, until)
}

// DropUsageStatsPartitionsBefore usage_stats DROP 分区下界 < cutoff 的分区
// （O(1)；PG DELETE 不释放空间，180 天保留清理必须分区
// DROP——retention worker 按 StatsRetentionDays 调）。
func (r *Repository) DropUsageStatsPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropUsageStatsPartitionsBefore(ctx, cutoff)
}

// EnsureUsageEntityStatsPartitioned usage_entity_stats 分区 bootstrap（幂等；
// main 装配在 ent migrate 之后调用——migrate 经钩子跳过分区表，四表同路线；
// beta 全新库自举，无迁移，bootstrap 对已分区表 no-op 预期）。
func (r *Repository) EnsureUsageEntityStatsPartitioned(ctx context.Context, now time.Time) error {
	return r.Partitions.EnsureUsageEntityStatsPartitioned(ctx, now)
}

// EnsurePriceVariantsEffectCheck price_variants 效果字段 CHECK 约束 bootstrap
// （幂等 DO 块；main 装配在 ent migrate 之后调用——裁决 2026-08-24：Atlas 注解
// 路线在 wipe-and-remigrate 场景下引发间歇性迁移污染，改裸 DDL 独占建约束）。
func (r *Repository) EnsurePriceVariantsEffectCheck(ctx context.Context) error {
	return r.Partitions.EnsurePriceVariantsEffectCheck(ctx)
}

// EnsureCodexSearchSeed 幂等种子 codex-search 按次价。
func (r *Repository) EnsureCodexSearchSeed(ctx context.Context) error {
	return r.Partitions.EnsureCodexSearchSeed(ctx)
}

// EnsureToolCallPriceSeeds 幂等种子宿主工具按次价三行（web_search/file_search/
// web_fetch）+ 读回校验（spec 2026-11-29 hosted-tool-call-billing §4.7）。
// warnings 是给组合根的固定文案 + 键名（不 fatal）；error 只来自 DDL/读回失败。
func (r *Repository) EnsureToolCallPriceSeeds(ctx context.Context) ([]string, error) {
	return r.Partitions.EnsureToolCallPriceSeeds(ctx)
}

// EnsureUsageEntityStatsPartitions usage_entity_stats 预建 [trunc(now), trunc(until)] 每日
// 分区（retention worker 防日界竞态；分区键 bucket_time，幂等；与 usage_stats
// 共用 StatsRetentionDays 180d 同一循环 DROP+预建）。
func (r *Repository) EnsureUsageEntityStatsPartitions(ctx context.Context, now, until time.Time) error {
	return r.Partitions.EnsureUsageEntityStatsPartitions(ctx, now, until)
}

// DropUsageEntityStatsPartitionsBefore usage_entity_stats DROP 分区下界 < cutoff 的分区
// （O(1)；与 usage_stats 共用 StatsRetentionDays 180d，同一循环 DROP+预建）。
func (r *Repository) DropUsageEntityStatsPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropUsageEntityStatsPartitionsBefore(ctx, cutoff)
}

// DeleteRedemptionUsesBefore redemption_uses 有界批删（普通表无分区可
// DROP，每轮至多删 5000 行；TTL 定死 90 天——retention worker 每轮按
// redemptionUseRetentionDays 调）。
func (r *Repository) DeleteRedemptionUsesBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DeleteRedemptionUsesBefore(ctx, cutoff)
}

// EnsureUsageOrgGroupPartitioned usage_org_group_hourly 分区 bootstrap（P5 fix
// round1 F1 起按天分区；幂等，**test/bootstrap-only**——生产建表只走 0021 迁移，
// 启动/迁移后的分区预建走 EnsurePartitionsAtVersion）。与 usage_entity_stats 同一
// 路线，差异是该表无 id 列/无专用序列（见 partition.go 的列事实源）。
func (r *Repository) EnsureUsageOrgGroupPartitioned(ctx context.Context, now time.Time) error {
	return r.Partitions.EnsureUsageOrgGroupPartitioned(ctx, now)
}

// EnsureUsageOrgGroupPartitions usage_org_group_hourly 预建
// [trunc(now), trunc(until)] 每日分区（retention worker 防日界竞态；分区键
// bucket_time，幂等；与 usage_stats/usage_entity_stats 共用 StatsRetentionDays
// 同一循环 DROP+预建）。
func (r *Repository) EnsureUsageOrgGroupPartitions(ctx context.Context, now, until time.Time) error {
	return r.Partitions.EnsureUsageOrgGroupPartitions(ctx, now, until)
}

// DropUsageOrgGroupPartitionsBefore usage_org_group_hourly DROP 分区下界 < cutoff
// 的分区（P5 结构性修复：非分区表的有界 DELETE 吞吐会在约 50 个满活跃组织处
// 饱和 ⇒ 保留期改成分区 DROP O(1)；cutoff 与两套统计桶同源）。
func (r *Repository) DropUsageOrgGroupPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropUsageOrgGroupPartitionsBefore(ctx, cutoff)
}

func (r *Repository) EnsureRoutingFactPartitions(ctx context.Context, now, until time.Time) error {
	return r.Partitions.EnsureRoutingFactPartitions(ctx, now, until)
}
func (r *Repository) DropRoutingQualityFactBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropRoutingQualityFactBefore(ctx, cutoff)
}
func (r *Repository) DropRoutingFlowFactBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DropRoutingFlowFactBefore(ctx, cutoff)
}
func (r *Repository) DeleteRoutingFlowSnapshotStateBefore(ctx context.Context, cutoff time.Time) (int, error) {
	return r.Partitions.DeleteRoutingFlowSnapshotStateBefore(ctx, cutoff)
}
func (r *Repository) RoutingFactPartitionStats(ctx context.Context) (RoutingFactStats, error) {
	return r.Partitions.RoutingFactPartitionStats(ctx)
}

// LoadWallets 全量钱包快照（余额 + 未过期授信两分量；计费"可花"判据数据源）。
// 返回类型 repository.Wallet 与 billing.Wallet 是同一类型（见 user_repo.go 的别名）。
func (r *Repository) LoadWallets(ctx context.Context) (map[int64]Wallet, error) {
	return r.Users.LoadWallets(ctx)
}

// LoadGroupMultipliers 全量组倍率快照（价格倍率数据源）。
func (r *Repository) LoadGroupMultipliers(ctx context.Context) (map[int64]int, error) {
	return r.Groups.LoadGroupMultipliers(ctx)
}

// LoadAssignmentMultipliers 全量用户-组专属倍率快照（用户专属倍率
// 按组挂载——billing.Balances.Reload/ReloadMultipliers 数据源）。
func (r *Repository) LoadAssignmentMultipliers(ctx context.Context) (map[domain.AssignmentKey]int, error) {
	return r.Groups.LoadAssignmentMultipliers(ctx)
}

// LoadOrgPolicy 组织政策域快照（user_id → 成员身份切片；V1 每用户 ≤1）。与上面两条
// 倍率装载同属 billing 的 multipliers 快照（政策域只在 ReloadMultipliers 装载
// ——**不要**再加第二个 goroutine 写同一个 atomic.Pointer）。
func (r *Repository) LoadOrgPolicy(ctx context.Context) (map[int64][]domain.OrgMembership, error) {
	return r.Orgs.LoadOrgPolicy(ctx)
}

// LoadOrgGroupMultipliers 组织级分组专属倍率行（按 org_id, group_id 升序）。
func (r *Repository) LoadOrgGroupMultipliers(ctx context.Context) ([]domain.OrgGroupGrant, error) {
	return r.Orgs.LoadOrgGroupMultipliers(ctx)
}

// CreateOrganization 建组织（管理面 POST /api/admin/organizations）。
func (r *Repository) CreateOrganization(ctx context.Context, name string, createdBy int64) (*domain.Organization, error) {
	return r.Orgs.CreateOrganization(ctx, name, createdBy)
}

// ListOrganizations 组织列表（管理面 GET /api/admin/organizations）。
func (r *Repository) ListOrganizations(ctx context.Context) ([]*domain.Organization, error) {
	return r.Orgs.ListOrganizations(ctx)
}

// GetOrganization 单个组织（缺失 → repository.ErrNotFound）。
func (r *Repository) GetOrganization(ctx context.Context, id int64) (*domain.Organization, error) {
	return r.Orgs.GetOrganization(ctx, id)
}

// PatchOrganization 改名/改状态（status='disabled' 即 kill switch）。
func (r *Repository) PatchOrganization(ctx context.Context, id int64, name *string, status *domain.OrgStatus) (*domain.Organization, error) {
	return r.Orgs.PatchOrganization(ctx, id, name, status)
}

// ListOrgMembers 组织成员（含 removed 行）。
func (r *Repository) ListOrgMembers(ctx context.Context, orgID int64) ([]*domain.OrgMember, error) {
	return r.Orgs.ListOrgMembers(ctx, orgID)
}

// ListOrgGroupAssignments 组织级分组授予。
func (r *Repository) ListOrgGroupAssignments(ctx context.Context, orgID int64) ([]*domain.OrgGroupAssignment, error) {
	return r.Orgs.ListOrgGroupAssignments(ctx, orgID)
}

// ListOrgGrantsForUser 用户经 active 组织获得的分组授予（语义 A 的唯一判据：
// 可见性与展示倍率候选同源）。
func (r *Repository) ListOrgGrantsForUser(ctx context.Context, userID int64) ([]*domain.OrgGrantedGroup, error) {
	return r.Orgs.ListOrgGrantsForUser(ctx, userID)
}

// ReplaceOrgMembers 组织成员替换式写入（TxStore 面：必须由调用方事务承载——
// 替换与角色改写要整体回滚，先例 SetGroupAssignments）。
func (r *Repository) ReplaceOrgMembers(ctx context.Context, orgID int64, ownerUserID int64, userIDs []int64) ([]*domain.OrgMember, error) {
	return r.Orgs.ReplaceOrgMembers(ctx, orgID, ownerUserID, userIDs)
}

// ReplaceOrgGroupAssignments 组织级分组授予替换式写入（同上，TxStore 面）。
func (r *Repository) ReplaceOrgGroupAssignments(ctx context.Context, orgID int64, assigns []*domain.OrgGroupAssignment) ([]*domain.OrgGroupAssignment, error) {
	return r.Orgs.ReplaceOrgGroupAssignments(ctx, orgID, assigns)
}

func (r *Repository) UpdateUserMaxConcurrency(ctx context.Context, userID int64, value int) error {
	return r.Users.UpdateUserMaxConcurrency(ctx, userID, value)
}

// poolTimeoutParams 计费路径防卡死参数（spec 2026-08-13）：
//   - lock_timeout=5s：锁等待上限——管理员 pg_dump/长事务持锁期间一条 FEFO
//     UPDATE 曾无限卡锁等待（PG 默认 lock_timeout=0）→ 8 个 flush worker 全
//     阻塞 → flushMu 永持 → 全局计费停摆 + pending 内存无界；5s 后该语句报错
//     （SQLSTATE 55P03），失败 chunk 回灌下轮重试（不丢不重），flushMu 释放。
//
// 明确不含 statement_timeout（评审扩面实测降级，spec 授权"若冲突 → 降级
// 为计费路径 per-query 超时并注明"）：会话级 statement_timeout=10s 与 admin 面
// ScanStats 大窗口聚合冲突——720 万行/30 天窗口实测 >10s 被 57014 杀死（从"慢
// 返回"变"超时错误"，用户面失败语义更糟；DB 侧聚合实测仅 ~1-2s，超时主因是
// 7.2M 行客户端 ent 解码，管理面 DB 端 GROUP BY 优化留单独评估）。降级
// 形态：计费路径 per-query 10s 超时由 BillingRepo 结算语句的 ctx 截止
// 实现（settleTimeout），执行时长与锁等待双有界；其余路径维持现状语义（慢
// 返回，无回归）。全部实测数字见 docs/superpowers/reports/f1-impl-report.md。
//
// 形态：pgx DSN query 参数 → 连接启动包 → 会话级 GUC（lock_timeout 为 USERSET
// context，可启动期设置），作用于本池全部连接（含 ent 路径）。SELECT 路径不
// 取行锁不受 lock_timeout 影响（快照全量扫描/ScanStats//api/user/stats 各面实测
// ms 级，见实现报告）。
var poolTimeoutParams = []string{"lock_timeout=5s"}

// appendPoolTimeouts 用户 DSN 未显式含同名参数时统一追加（OpenPG 统一补丁
// 形态——不依赖各 config.toml 手工写；用户已显式配置该参数 → 尊重用户配置，
// 不覆盖）。分隔符按 DSN 形态裁定：URL 形态（postgres://...）无 query 参数 →
// "?"，已有（如 ?sslmode=disable）→ "&"；keyword/value 形态（host=... dbname=...）
// → 空格。追加第一参后形态变化（出现 ?），后续参数自动切 "&"。
func appendPoolTimeouts(dsn string) string {
	key := func(kv string) string { return kv[:strings.IndexByte(kv, '=')+1] }
	missing := 0
	for _, kv := range poolTimeoutParams {
		if !strings.Contains(dsn, key(kv)) {
			missing++
		}
	}
	if missing == 0 {
		return dsn
	}
	var b strings.Builder
	b.Grow(len(dsn) + 48)
	b.WriteString(dsn)
	for _, kv := range poolTimeoutParams {
		if strings.Contains(dsn, key(kv)) {
			continue // 用户已显式配置该参数 → 不覆盖
		}
		switch {
		case strings.Contains(b.String(), "?"):
			b.WriteString("&") // URL 形态且已有 query 参数（?sslmode=disable 等）
		case strings.Contains(dsn, "://"):
			b.WriteString("?") // URL 形态无 query 参数
		default:
			b.WriteString(" ") // keyword/value 形态（host=... dbname=...）
		}
		b.WriteString(kv)
	}
	return b.String()
}

// OpenPG 打开 pgx 连接池（生产入口；ent driver 由调用方用
// entsql.OpenDB(dialect.Postgres, stdlib.OpenDBFromPool(pool)) 构建）。
//
// 计费路径防卡死：OpenPG 统一给 DSN 补 lock_timeout=5s（用户 DSN
// 未含时，appendPoolTimeouts）+ MaxConnLifetime=30m 滚动轮换。statement_timeout
// 因全局副作用实测冲突不设会话级（见 poolTimeoutParams 注释）——计费路径执行
// 时长由 BillingRepo 结算语句的 per-query 10s ctx 超时兜底。
func OpenPG(ctx context.Context, dsn string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(appendPoolTimeouts(dsn))
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = maxConns
	// MaxConnLifetime 30m 滚动轮换：每条连接到期后
	// 按需重建（非全量轮换——PG 侧连接数峰值不变），防网络抖动后长连接脏状态；
	// HealthCheckPeriod 30s 健康检查保留为双保险（不设）。
	cfg.MaxConnLifetime = 30 * time.Minute
	return pgxpool.NewWithConfig(ctx, cfg)
}
