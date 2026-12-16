// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package service 实现管理端业务逻辑：CRUD 校验 + 变更后失效调度/客户端缓存。
package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
	serviceerr "github.com/is7qin/c3api/internal/service/errors"
	"github.com/is7qin/c3api/internal/settingssnap"
	"github.com/is7qin/c3api/pkg/logx"
)

// 错误哨兵定义下沉 internal/service/errors（叶子包，单一真相）；此处别名
// re-export 保持既有引用（errors.Is(err, service.ErrXxx)）同一哨兵实例语义。
var (
	ErrNotFound              = serviceerr.ErrNotFound
	ErrInvalidInput          = serviceerr.ErrInvalidInput
	ErrConflict              = serviceerr.ErrConflict
	ErrEmailExists           = serviceerr.ErrEmailExists
	ErrPreconditionFailed    = serviceerr.ErrPreconditionFailed
	ErrForbidden             = serviceerr.ErrForbidden
	ErrTooManyRequests       = serviceerr.ErrTooManyRequests
	ErrMailNotConfigured     = serviceerr.ErrMailNotConfigured
	ErrMailQueueFull         = serviceerr.ErrMailQueueFull
	ErrMailChannelTestFailed = serviceerr.ErrMailChannelTestFailed
	ErrUnavailable           = serviceerr.ErrUnavailable
	ErrUpstream              = serviceerr.ErrUpstream
	// 人机验证（spec captcha-provider §2.4）：**别名**，不给新文案。
	// 写成独立 errors.New ⇒ errors.Is 全断 ⇒ 客户端拿 500 而不是 400/503。
	ErrCaptchaRejected    = serviceerr.ErrCaptchaRejected
	ErrCaptchaUnavailable = serviceerr.ErrCaptchaUnavailable
	// 订阅制六哨兵（任务 spec `subscription-service` §4.1）：全部 Unwrap 到上面
	// 已有的已映射哨兵（400/404/409/503），HTTP 状态由 D2b 落。
	ErrDowngradeNotAllowed  = serviceerr.ErrDowngradeNotAllowed
	ErrInsufficientBalance  = serviceerr.ErrInsufficientBalance
	ErrSubscriptionExists   = serviceerr.ErrSubscriptionExists
	ErrSubscriptionInactive = serviceerr.ErrSubscriptionInactive
	ErrPlanUnavailable      = serviceerr.ErrPlanUnavailable
	ErrFeatureDisabled      = serviceerr.ErrFeatureDisabled
)

// EmailVerificationRequired 缺验证码时 400 响应的固定哨兵片段（前端发现机制）。
const EmailVerificationRequired = "email verification required"

type Store interface {
	TemplateStore
	ProxyStore
	AccountStore
	GroupStore
	KeyStore
	ManagementKeyStore
	GroupAssignmentStore
	UserStore
	BalanceLogStore
	SettingStore
	RuleStore
	LogStore
	StatStore
	RedemptionStore
	PricingStore
	TemplateExtStore
	TemplateExtReadStore
	AccountExtStore
	EmailTemplateStore
	SupplierStore
	SupplierAdminStore
	// PaymentStore 支付订单持久化（spec 支付网关 §4-1）：建单/读单/列表/失败记录/
	// 关单/处置标记。完成订单的唯一入账路径另走 WithTx + repository.TxStore。
	PaymentStore
	// ProbeRuleStore 探测规则与账号×规则状态格（spec-probe-rules）：raw SQL 面，
	// 与账号/模板无关的独立表集合。不进 TxStore 的面没有意义——规则的写面是
	// 单行 UPSERT/UPDATE，不需要跨表事务。
	ProbeRuleStore
	// OrgPolicyStore 组织政策轴三表（spec 2026-12-12-org-shared-balance P1）：raw SQL
	// 面（0016 手写迁移，无 ent 实体）。成员/授予的替换写走 WithTx +
	// repository.TxStore（替换与角色改写必须整体回滚），不进本面。
	OrgPolicyStore
	// OrgFundsStore 组织资金轴读面（spec 2026-12-12-org-shared-balance P3）：钱包与
	// 台账。资金**写**在 WithTx + repository.TxStore 面（锁序 + 多语句同事务）。
	OrgFundsStore
	// P4 owner 面读面（组织摘要/roster/转账流水/成员本人面）+ 授权快照装载源。
	OrgOwnerStore
	// P4 邀请读面（邀请列表/本人邀请/按 token 读）。邀请**写**在 TxStore 面。
	OrgInviteStore
	// P5 报表读面（对账恒等式事实 + 30d 用量日聚合）。纯只读：**没有** TxStore 面。
	OrgReportStore
	// SubscriptionStore 订阅制四表（任务 spec `subscription-service` §4.2/§11）：
	// raw SQL 面（0023 手写迁移，无 ent 实体）。订阅/周期/授信的**事务写**走
	// WithTx + repository.TxStore 的 `SubscriptionTxStore` 面（锁序 + 多语句同事务）；
	// 订单的订阅四列（kind/subscription_id/cycle_index/segment）也只能 raw SQL 读
	// ——ent 的 `toDomainOrder` 不认识它们（`SubscriptionOrderMeta`）。
	SubscriptionStore
	// SubscriptionReportStore 订阅运营报表读面（任务 spec `subscription-reports`
	// §4.2）：七段只读事实，**不含**任何写方法。与 SubscriptionStore 分开是因为
	// 报表与订阅写面没有共享语义（让 handler 的替身只需实现这一个方法）。
	SubscriptionReportStore
	// EmailCodeStore 不在复合面：验证码已迁 Redis（spec 2026-08-25-emailcode-
	// redis-migration §2.2/§2.3），经 New 的 Deps.EmailCodeStore 独立注入，
	// repository 实现已随 PG 验证码表卸载。
	// WithTx 在单事务内执行 fn：真实仓库为 tx 版 Repository（全部走
	// tx 连接）；fake 为事务语义模拟（fn 内变更先入暂存、成功提交/失败丢弃——
	// 回滚断言的前提）。
	WithTx(ctx context.Context, fn func(repository.TxStore) error) error
}

// UserStore 用户持久化。
type UserStore interface {
	CreateUser(ctx context.Context, u *domain.User) (*domain.User, error)
	GetUser(ctx context.Context, id int64) (*domain.User, error)
	GetUserByEmail(ctx context.Context, email string) (*domain.User, error)
	// CountUsers 用户总数（注册 bootstrap 用：表空 = 首个注册 = platform_admin）。
	CountUsers(ctx context.Context) (int64, error)
	ListUsers(ctx context.Context, q inputmodel.ListQuery) ([]*domain.User, int64, error)
	UpdateUser(ctx context.Context, p *inputmodel.UserPatch) (*domain.User, error)
	UpdateUserPassword(ctx context.Context, id int64, passwordHash string) error
	// 原子资源更新（兑换码 applier 用；普通 client 与 tx client 均可用）。
	UpdateUserBalance(ctx context.Context, userID, delta int64) error
	UpdateUserMaxConcurrency(ctx context.Context, userID int64, value int) error
	UpdateUserBalanceWarningThreshold(ctx context.Context, userID int64, threshold int64) (*domain.User, int64, error)
	// CreateTempBalance 创建临时额度行（注册赠品、兑换码兑换等；user_id 外键必
	// 存在）。expiresAt/note 为 nil 时不落该列（nil = 永久；兑换码路径必非零）。
	CreateTempBalance(ctx context.Context, userID int64, amount int64, expiresAt *time.Time, note *string) error
	// ListUserTempBalances 用户侧有效临时额度（/api/user/temp-balances：amount > 0
	// 且未过期，expires_at 升序——PG ASC 默认 NULLS LAST，永久最后，与
	// SettleFefoBatch 扣费顺序同源）。
	ListUserTempBalances(ctx context.Context, userID int64) ([]*domain.TempBalance, error)
	// ListTempBalances 管理侧全量临时额度（/api/admin/temp-balances：含过期/用尽/
	// 负扣减行——全量视角；userID 0 = 全部；sort 白名单 + 分页）。
	ListTempBalances(ctx context.Context, q inputmodel.ListQuery, userID int64) ([]*domain.TempBalance, int64, error)
	// ListUserEmails 批量取邮箱（/api/admin/users-top TopN 回填；id IN 一次查询）。
	ListUserEmails(ctx context.Context, ids []int64) (map[int64]string, error)
}

// BalanceLogStore 余额变动记录（管理面只读列表：/api/admin/users/{id}/balance-logs）。
type BalanceLogStore interface {
	ListUserBalanceLogs(ctx context.Context, userID int64, q inputmodel.ListQuery) ([]*domain.BalanceLog, int64, error)
}

// SettingStore 类型化配置持久化。
type SettingStore interface {
	GetSetting(ctx context.Context, key string) (*domain.Setting, error)
	GetAllSettings(ctx context.Context) ([]*domain.Setting, error)
	SetSetting(ctx context.Context, key string, typ domain.SettingType, value string) (*domain.Setting, error)
}

// KeyStore 客户端 key 持久化（/api/user/keys 面 + 组删除前置清理）。
type KeyStore interface {
	CreateKey(ctx context.Context, k *domain.Key) (*domain.Key, error)
	GetKey(ctx context.Context, id int64) (*domain.Key, error)
	ListKeysByUser(ctx context.Context, userID int64, q inputmodel.ListQuery) ([]*domain.Key, int64, error)
	// ListKeys 管理端全量 key 列表（/api/admin/keys：软删过滤 + UserID/GroupID
	// 零值不过滤 + 3 键 sort 白名单；脱敏在 handler 转换面——明文字段不下发）。
	ListKeys(ctx context.Context, q inputmodel.ListQuery) ([]*domain.Key, int64, error)
	// UpdateKey patch 语义更新：仅 Set 非 nil 字段，nil = 不改——并发
	// 两个 PUT 改不同字段各自生效（对齐 UserPatch 范式）。
	UpdateKey(ctx context.Context, p *repository.KeyPatch) (*domain.Key, error)
	RotateKey(ctx context.Context, id int64, newRaw string) (*domain.Key, error)
	DeleteKey(ctx context.Context, id int64) error
	// DeleteKeysByGroup 组删除前置清理（key.group_id 外键约束；返回被删明文）。
	DeleteKeysByGroup(ctx context.Context, groupID int64) ([]string, error)
}

// ManagementKeyStore 管理 API key（mk-，spec 2026-10-09）持久化。owner-only：
// 更新/删除带 owner 作用域（越域/缺失 → ErrNotFound）。
type ManagementKeyStore interface {
	CreateManagementKey(ctx context.Context, k *domain.ManagementKey) (*domain.ManagementKey, error)
	// ListManagementKeysByUser 列 owner 自身的管理 key（软删过滤；含明文）。
	ListManagementKeysByUser(ctx context.Context, userID int64) ([]*domain.ManagementKey, error)
	UpdateManagementKey(ctx context.Context, p *repository.ManagementKeyPatch) (*domain.ManagementKey, error)
	DeleteManagementKey(ctx context.Context, userID, id int64) (string, error)
}

// GroupAssignmentStore private 组授予持久化（/api/admin/groups/{id}/assignments +
// /api/user/groups 可选组列表）。
type GroupAssignmentStore interface {
	GrantGroup(ctx context.Context, groupID, userID int64) error
	RevokeGroup(ctx context.Context, groupID, userID int64) error
	// SetAssignmentMultiplier 设置/清除该用户在该组的专属价格倍率：
	// 按组；m = nil → 清除为未设置 → 回退组倍率；0 = 免费。
	SetAssignmentMultiplier(ctx context.Context, groupID, userID int64, m *int) error
	ListAssignmentsByUser(ctx context.Context, userID int64) ([]*domain.GroupAssignment, error)
	ListAssignmentsByGroup(ctx context.Context, groupID int64) ([]*domain.GroupAssignment, error)
	ListGroupsForUser(ctx context.Context, userID int64) ([]*domain.Group, error)
}

type TemplateStore interface {
	CreateTemplate(ctx context.Context, t *domain.Template) (*domain.Template, error)
	GetTemplate(ctx context.Context, id int64) (*domain.Template, error)
	// GetTemplatesByIDs 批量取模板（id IN 一次查询——UpdateTemplatesBatch 类型-
	// 格式约束校验用，避免逐 id N+1）；缺失 id 不报错（数量 < 请求数）。
	GetTemplatesByIDs(ctx context.Context, ids []int64) ([]*domain.Template, error)
	ListTemplates(ctx context.Context, q inputmodel.ListQuery) ([]*domain.Template, int64, error)
	UpdateTemplate(ctx context.Context, t *domain.Template) (*domain.Template, error)
	DeleteTemplate(ctx context.Context, id int64) error
	DeleteTemplatesBatch(ctx context.Context, ids []int64) error
	UpdateTemplatesBatch(ctx context.Context, ids []int64, p inputmodel.TemplatePatch) error
}

// ProxyStore 出口代理条目持久化（spec-proxy-pool M1b 写面）。
//
// 写面入参是 repository 的 DTO（ProxyCreate / ProxyUpdate）：可写列由类型给出，
// 探测三列与归属根本不在里面——"哪些字段会被写"因此是编译期事实，不是注释约定。
// 凭据在 ProxyUpdate 里是**三态**（nil = 不变；&"" = 清空；&v = 落值）：三态必须在
// 一条 UPDATE 里原子表达，故仓库不提供「先读旧密码再整体写回」的路径（那会开
// read-modify-write 窗口，把并发的另一次改密码静默回滚）。
type ProxyStore interface {
	CreateProxy(ctx context.Context, in repository.ProxyCreate) (int64, error)
	ListProxies(ctx context.Context) ([]domain.Proxy, error)
	// GetProxy 已软删视同不存在（repository.ErrNotFound → service.ErrNotFound）。
	GetProxy(ctx context.Context, id int64) (domain.Proxy, error)
	UpdateProxy(ctx context.Context, in repository.ProxyUpdate) error
	// DeleteProxy 软删 + **同事务**解绑（account.proxy_id → NULL，回落直连）。
	DeleteProxy(ctx context.Context, id int64) error
	// WriteProxyProbe 探测四列（at/ok/error/ip）的唯一写者：全量更新不碰它们。
	//
	// **整行覆盖**写（spec §3.3）：一次调用写下本次探测的全部结论，失败路径必须把
	// ip 传 ""——留旧值等于让上一次的出网身份冒充本次结果。
	WriteProxyProbe(ctx context.Context, id int64, at time.Time, ok bool, errText, ip string) error
	// LookupProxyForBinding 绑定谓词所需的归属事实（spec §3.6）。**跨 scope 读取**：
	// 判的是「能不能绑」而不是「能不能看」——供应商面要能判出「这条不是我的」，
	// 管理员要能绑私池代理，两者都要求不被调用方作用域挡住。
	LookupProxyForBinding(ctx context.Context, id int64) (repository.ProxyBindingInfo, error)
}

type AccountStore interface {
	CreateAccount(ctx context.Context, a *domain.Account) (*domain.Account, error)
	GetAccount(ctx context.Context, id int64) (*domain.Account, error)
	// GetAccountWithTemplate 读账号 + 模板 + 已按 ctx scope 展开的 Proxy（探测
	// 组装面；仓储实现已存在，接口此前未暴露）。越域/缺失 ⇒ repository.ErrNotFound。
	GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error)
	ListAccounts(ctx context.Context, q inputmodel.ListQuery) ([]*domain.Account, int64, error)
	FailAccountCAS(ctx context.Context, id int64, expectedRevision, expectedFailureEpoch int64, source string, failedAt time.Time, reason string) error
	RecoverAccountCAS(ctx context.Context, id int64, expectedRevision int64) error
	// UndeleteAccountCAS 软删复活（CAS 当前 C，清 deleted_at）：codex 凭据导入
	// 命中已软删账号时的唯一复活入口。与 RecoverAccountCAS 是两条轴——它不碰
	// failed_at/E（失效恢复仍只有 /accounts/{id}/recover 一条）。陈旧/越域 →
	// repository.ErrStaleRevision（ErrConflict 的派生）。
	UndeleteAccountCAS(ctx context.Context, id int64, expectedRevision int64) error
	DeleteAccount(ctx context.Context, id int64) error
	DeleteAccountsBatch(ctx context.Context, ids []int64) error
	UpdateAccountsBatch(ctx context.Context, ids []int64, p inputmodel.AccountPatch) ([]repository.AccountWriteResult, error)
	// SetAccountGroups 替换账号的全部分组（替换语义；空数组 = 清空）。
	SetAccountGroups(ctx context.Context, accountID int64, groupIDs []int64) error
	// GetAccountGroups 账号的分组 id 列表（编辑回显；账号缺 id 由调用方先
	// GetAccount 拦截）。
	GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error)
	// FindMissingOwnedAccountID ids 中第一个越出当前作用域的 id（usage 聚合面的整批
	// 前置校验——§2.5「批量面任一越域即整事务失败」；作用域未注入 ⇒ 恒 false）。
	FindMissingOwnedAccountID(ctx context.Context, ids []int64) (int64, bool, error)
}

type GroupStore interface {
	CreateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error)
	GetGroup(ctx context.Context, id int64) (*domain.Group, error)
	// GetGroupsByIDs 批量取组（用户面「组可见性 union」用；一次 ID IN 替代
	// 逐 id GetGroup 的 N+1）。
	GetGroupsByIDs(ctx context.Context, ids []int64) ([]*domain.Group, error)
	ListGroups(ctx context.Context, q inputmodel.ListQuery) ([]*domain.Group, int64, error)
	UpdateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error)
	DeleteGroup(ctx context.Context, id int64) error
	DeleteGroupsBatch(ctx context.Context, ids []int64) error
	UpdateGroupsBatch(ctx context.Context, ids []int64, p inputmodel.GroupPatch) error
	// LoadGroupAccounts 单组账号（删组前组内账号校验：含账号组 → 409 拒绝；
	// 与调度器 Loader 同一数据源）。
	LoadGroupAccounts(ctx context.Context, groupID int64) ([]*domain.Account, error)
}

// TemplateExtStore 模板类型化扩展的**写**面（template_ext 1:1）。
//
// 只有**一个**方法，且它就是守卫写（spec §4.3 原子性约束 + §9.1 命名约定）：
// 事务内读旧行 → decide(old) → 私有 upsert → 提交。三个返回值分别是落库行 /
// down（= downgradeApplied：本次写是否真的完成了 ws→非 ws 的降级，供 service
// 决定是否写审计 WARN）/ 错误。
//
// 事务内读到的 old 只能经 decide 的**闭包捕获**传出（decide 的唯一允许副作用）；
// **不要**为此在提交后再读一次库——既违反"old 唯一来源 = 事务内那一读"，拿到的
// 还可能是并发后的值。
//
// 原无锁 `UpsertTemplateExt(ctx, e) (*TemplateExt, error)` 形态一律禁止：它就是
// §4.3 要堵的"第二类写者"，有它在 FOR UPDATE 形同虚设。
type TemplateExtStore interface {
	UpsertTemplateExt(ctx context.Context, e *domain.TemplateExt, decide repository.TemplateExtDecide) (*domain.TemplateExt, bool, error)
}

// TemplateExtReadStore 模板类型化扩展的**读**面。
//
// 为什么拆成两个接口（而不是把 Get 并进写面，spec §9 已登记）：§9.1 的命名约定把
// "唯一写入口"落成**写面接口恰好一个方法**——守卫写。读方法并进去之后，"一个写入口
// = 一个方法"这个可读的形状就没了，后来人也没法靠"接口只有一行"一眼确认写面没扩张。
// 读面本身不是写面，不该影响那条约定的可读性。
type TemplateExtReadStore interface {
	GetTemplateExt(ctx context.Context, templateID int64) (*domain.TemplateExt, error)
}

// AccountExtStore 账号类型化鉴权扩展持久化（account_ext 1:1；数据层 CRUD，
// 消费接线留给后续扩展）。TryInsertAccountExt：首写原子性（ON CONFLICT DO NOTHING
// 先写者胜）——并发双导入同一账号不覆盖不报错。
//
// 写入面只暴露**围栏动词**：管理面全量写走 AdminUpsertAccountExtCAS（CAS +
// 推进 C，按值推进 K），凭据轮转走 AdminWrite*CAS；无围栏的 UpsertAccountExt
// 只作为事务内动词存在（TxStore，批量导入在单事务里建行），不投给 service。
type AccountExtStore interface {
	AdminUpsertAccountExtCAS(ctx context.Context, e *domain.AccountExt, expectedRevision int64) (*domain.AccountExt, error)
	TryInsertAccountExt(ctx context.Context, e *domain.AccountExt) (bool, error)
	GetAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error)
	// GetOwnedAccountExt 作用域内的 ext 单读（管理面 ext 读取面）：owner 谓词
	// AND 进同一 SQL，越域/缺失/无 ext 行 ⇒ ErrNotFound（调用方按无上游能力处理）。
	GetOwnedAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error)
	// GetOwnedAccountCredential 额度面的凭据投影：凭据列与父账号行的
	// identity_revision **同一条** owner-scoped SQL 读出（分两次读会读出
	// "旧凭据内容 + 新 K"，让旧 Auth 的事件通过新身份的围栏）。
	GetOwnedAccountCredential(ctx context.Context, accountID int64) (*domain.AccountCredential, error)
	// FindAccountExtByCodexKey 组合幂等键查重（批量导入——(codex_email,
	// codex_account_id) + 凭据身份组；GetAccountExt 仅按 account_id，查重面不
	// 存在）；缺行 → ErrNotFound。
	FindAccountExtByCodexKey(ctx context.Context, codexEmail, codexAccountID string, credType credential.Type) (*domain.AccountExt, error)
	// WriteOAuthRotation oauth 凭据三列部分更新（SDK 轮转回写）：带来源身份代际
	// 围栏（不增任何代际；K 已被管理面推进 ⇒ ErrStaleIdentityRevision）。
	WriteOAuthRotation(ctx context.Context, accountID int64, expectedIdentityRevision int64, at, rt string, expiresAt *time.Time) error
	AdminWriteOAuthRotationCAS(ctx context.Context, accountID int64, expectedRevision int64, at, rt string, expiresAt *time.Time) error
	AdminWritePATKeyCAS(ctx context.Context, accountID int64, expectedRevision int64, patKey string) error
}

// EmailTemplateStore 邮件模板持久化。
type EmailTemplateStore interface {
	GetEmailTemplate(ctx context.Context, purpose string) (*domain.EmailTemplate, error)
	ListEmailTemplates(ctx context.Context) ([]*domain.EmailTemplate, error)
	UpsertEmailTemplate(ctx context.Context, purpose, subject, bodyText string) (*domain.EmailTemplate, error)
	DeleteEmailTemplate(ctx context.Context, purpose string) error
}

// SupplierStore 供应商业务面持久化（spec 2026-10-09 §6.1/§6.2）：overview/
// earnings/chunks/settlements + 申请结算（条件扣 + 期间链 + request_key 幂等）。
type SupplierStore interface {
	SupplierOverview(ctx context.Context, uid int64) (*domain.SupplierOverview, error)
	SupplierChunks(ctx context.Context, uid int64, limit, offset int) ([]domain.SupplierChunk, int64, error)
	SupplierEarnings(ctx context.Context, uid int64, limit, offset int) ([]domain.SupplierEarning, int64, error)
	ListSupplierSettlements(ctx context.Context, uid int64, limit, offset int) ([]*domain.SupplierSettlement, int64, error)
	ApplySettlement(ctx context.Context, req domain.ApplySettlementRequest, actor domain.FundsActor) (*domain.SupplierSettlement, error)
}

// SupplierAdminStore 管理面结算审批持久化（spec 2026-10-09 §6.3/§6.5）。
// 资金命令以 domain.FundsActor 传具名操作者；写事务内的 I5 复核在 repository 完成。
type SupplierAdminStore interface {
	ListSupplierSettlementsAdmin(ctx context.Context, filter domain.SupplierSettlementFilter, limit, offset int) ([]*domain.SupplierSettlement, int64, error)
	ListSupplierBalances(ctx context.Context, limit, offset int) ([]domain.SupplierBalance, int64, error)
	PatchSupplierBalance(ctx context.Context, uid int64, p domain.SupplierBalancePatch) (*domain.SupplierBalance, error)
	ApproveSettlement(ctx context.Context, id, expectedRevision int64, actor domain.FundsActor) (*domain.SupplierSettlement, error)
	RejectSettlement(ctx context.Context, id, expectedRevision int64, reason *string, actor domain.FundsActor) (*domain.SupplierSettlement, error)
	ClaimSettlement(ctx context.Context, id, expectedRevision, amountMillis int64, payee domain.SupplierPayeeSnapshot, risk domain.SupplierRiskEvidence, actor domain.FundsActor) (*domain.SupplierSettlement, error)
	ConfirmFailedSettlement(ctx context.Context, id, expectedRevision int64, in domain.SupplierPayoutFailureConfirmation, actor domain.FundsActor) (*domain.SupplierSettlement, error)
	PaidSettlement(ctx context.Context, id, expectedRevision int64, externalRef string, actor domain.FundsActor) (*domain.SupplierSettlement, error)
	AdminApplySettlement(ctx context.Context, req domain.ApplySettlementRequest, actor domain.FundsActor) (*domain.SupplierSettlement, error)
}

// EmailCodeStore 验证码持久化。
type EmailCodeStore interface {
	GetEmailCode(ctx context.Context, email, purpose string) (*domain.EmailCode, error)
	UpsertEmailCode(ctx context.Context, email, purpose, sha256 string, expiresAt time.Time) (*domain.EmailCode, error)
	IncrementEmailCodeAttempts(ctx context.Context, email, purpose string) (int, error)
	DeleteEmailCode(ctx context.Context, email, purpose string) error
}

// CaptchaTokenStore 人机验证 token 的一次性消费面（spec captcha-provider §2.6）：
// 生产实现 = *verification.Store（Redis 单条 SET NX EX）。true = 首次；false 不是错误。
// 独立于 EmailCodeStore：一个是"发码/校验"，一个是"消费一次"，生命周期不同。
type CaptchaTokenStore interface {
	ConsumeCaptchaToken(ctx context.Context, tokenSHA256 string, ttl time.Duration) (bool, error)
}

// RedemptionStore 兑换码 + 兑换审计持久化（计费前基础设施）。
// 兑换事务编排（Redeem）经 Store.WithTx 以 repository.TxStore 面访问。
type RedemptionStore interface {
	CreateCodes(ctx context.Context, codes []*domain.RedemptionCode) error
	GetByCode(ctx context.Context, code string) (*domain.RedemptionCode, error)
	GetCode(ctx context.Context, id int64) (*domain.RedemptionCode, error)
	ListCodes(ctx context.Context, q inputmodel.ListQuery, typ *domain.RedemptionType, status *domain.RedemptionStatus) ([]*domain.RedemptionCode, int64, error)
	ListCodeUses(ctx context.Context, codeID int64, q inputmodel.ListQuery) ([]*domain.RedemptionUse, int64, error)
	// ListUsesByUser 某用户的兑换记录（/api/user/redemptions；use + 码联查视图）。
	ListUsesByUser(ctx context.Context, userID int64, q inputmodel.ListQuery) ([]*domain.RedemptionRecord, int64, error)
	DeactivateCodes(ctx context.Context, ids []int64) (int64, error)
	GetUse(ctx context.Context, codeID, userID int64) (*domain.RedemptionUse, error)
	CreateUse(ctx context.Context, use *domain.RedemptionUse) error
	IncrementUsed(ctx context.Context, codeID int64) (bool, error)
}

// PricingStore 统一价格持久化。
type PricingStore interface {
	UpsertPriceEntriesFromLiteLLM(ctx context.Context, rows []*domain.PriceEntry) (int, error)
	UpsertPriceVariantsFromLiteLLM(ctx context.Context, variants []*domain.PriceVariant) (int, error)
	UpsertPriceEntryManual(ctx context.Context, m *inputmodel.PriceEntryManual) (*domain.PriceEntry, error)
	DeletePriceEntryManual(ctx context.Context, model string) error
	ListPriceEntries(ctx context.Context, q inputmodel.ListQuery, source *domain.PricingSource, mode *domain.PriceMode, provider *string, model string) ([]*domain.PriceEntry, int64, error)
	GetPriceEntry(ctx context.Context, model string) (*domain.PriceEntry, error)
	ListPriceVariants(ctx context.Context, model string) ([]*domain.PriceVariant, error)
	ListAllPriceVariants(ctx context.Context) ([]*domain.PriceVariant, error)
	ReplacePriceVariants(ctx context.Context, model string, variants []*domain.PriceVariant) ([]*domain.PriceVariant, error)
	ManualEntryModels(ctx context.Context) ([]string, error)
	// 分组级价格覆盖读面（spec group-price-override §7.1）：装载第三路（ListAll）、
	// 管理面列表（ListGroup）、读面单查（Get，ErrNotFound = 无）、组删除清理
	// （DeleteByGroup）。写替换/删除只走 TxStore（锁与写必须同事务）。
	ListAllGroupPriceOverrides(ctx context.Context) ([]*domain.GroupPriceOverride, error)
	ListGroupPriceOverrides(ctx context.Context, groupID int64) ([]*domain.GroupPriceOverride, error)
	GetGroupPriceOverride(ctx context.Context, groupID int64, model string) (*domain.GroupPriceOverride, error)
	DeleteGroupPriceOverridesByGroup(ctx context.Context, groupID int64) error
}

type LogStore interface {
	QueryUsages(ctx context.Context, q inputmodel.UsageQuery) ([]*domain.UsageLog, error)
	QueryErrLogs(ctx context.Context, q inputmodel.ErrLogQuery) ([]*domain.UsageLog, error)
	// ScanUsageAgg 批量账号 usage_logs 区间聚合（/api/admin/accounts/usage 查询面：
	// 单查询 ANY + GROUP BY；无记录账号无键——补零由 service 按 ids 全量组装）。
	ScanUsageAgg(ctx context.Context, accountIDs []int64, from, to time.Time) (map[int64]*domain.UsageAgg, error)
}

type StatStore interface {
	// /api/admin/overview 聚合面（spec 2026-08-14）：SQL 侧聚合——
	// 服务端 GROUP BY 返回日桶，不拉全行客户端聚合。zone = 请求浏览器时区
	// （handler 边界校验；nil/UTC = UTC）。**Cube/Raw 是两套同形 SQL 的纯执行
	// 方法**：本接口与实现零存储判定、零时区路由知识——「cube 还是原始行」
	// 唯一由 domain.Admit 判定，调用方（service）据 Exec.Storage 选择（spec
	// stats-window-plan §4.1「调用选择而非数据标志」）。
	SummarizeStatsCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*repository.StatSummary, error)
	SummarizeStatsRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*repository.StatSummary, error)
	ScanStatsDaysCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error)
	ScanStatsDaysRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error)
	CountOverviewResources(ctx context.Context) (*repository.OverviewResourceCounts, error)
	StatsTrendCube(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error)
	StatsTrendRaw(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error)
	StatsTop(ctx context.Context, from, to time.Time, entityType string, by string, limit int) ([]*domain.EntityStatBucket, error)
	StatsEntityTrendCube(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error)
	StatsEntityTrendRaw(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error)
	StatsTTFTSketch(ctx context.Context, from, to time.Time, model string) (*domain.TTFTSummary, error)
	StatsTTFTExact(ctx context.Context, from, to time.Time, entityType string, entityID int64, model string) (*domain.TTFTSummary, error)
	// —— P5 组织/用户报表的**聚合桶**读面（K15：只读 usage_entity_stats 与
	// usage_org_group_hourly，绝不触达 usage_logs）——
	//
	// OrgUsageByDayAndModel 组织用量（entity_type='org' 桶）按 UTC 日折算 + 按模型
	// 汇总；model 非空 = 只统计该模型。
	OrgUsageByDayAndModel(ctx context.Context, orgID int64, from, to time.Time, model string) ([]domain.OrgUsageDay, []domain.OrgUsageModel, error)
	// OrgUsageByGroup 组织×分组用量（usage_org_group_hourly）有界读面：groupID == 0
	// ⇒ 窗口内**按组聚合**（≤100 行，daily 为空）；groupID > 0 ⇒ 该组的逐日序列
	// （≤ 窗口覆盖的 UTC 日数）+ 一行窗口汇总。**永不返回天×组全交叉**（F2）。
	// 第三个返回值是 **LIMIT 之前**的精确窗口总量（含分组总数）——默认模式总额不得
	// 由截断后的各行相加（G3：静默少算）。
	OrgUsageByGroup(ctx context.Context, orgID int64, from, to time.Time, groupID int64) ([]domain.OrgUsageGroupDay, []domain.OrgUsageGroup, domain.OrgUsageGroupWindow, error)
	// UserKeyUsageByDayAndKey 用户自己的 key 用量（entity_type='key' 桶）；keyIDs
	// 必须先经服务层用当前用户名下的 key 元数据填充（授权收死点在 service）。
	UserKeyUsageByDayAndKey(ctx context.Context, keyIDs []int64, from, to time.Time, model string) ([]domain.UserKeyUsageDay, []domain.UserKeyUsage, error)
}

// Invalidator 管理面变更的去抖定向失效回调（接线矩阵）：
// service 各 CRUD 在变更落库成功后调用对应方法；实现 = invalidate.Debouncer
// （去抖窗口合并 + 单 goroutine 串行执行 + 按矩阵定向重载，main 装配）。
// pricing 变更不走此接口（内部 reloadPricing，已轻量）；key **写路径**自身也不
// 走（auth 增量 Upsert/Delete）——但改变组资格判据输入的写路径需要整份 auth
// 快照重载（`Keys()`）：组资格由 `LoadKeys` 装载期算好，增量 Upsert 只更新被
// 改的那把 key，撤销授予/组转 private/组织停用/组软删/批量改组影响的是**别的
// key**（同组其他用户）。Mark 路径零锁零 DB，不阻塞任何调用方。
type Invalidator interface {
	// Users 用户 CRUD（含创建）与用户余额变更（含 Redeem）：auth + 余额快照
	// 全量 Reload（去抖窗口内合并；新用户必须即刻进余额快照
	// 防 ≤10s 402 窗口，回归测试 tools/e2e）。
	Users()
	// Templates 模板（base_url/models/映射）变更：sched 全量 + clients 失效
	// （base_url 变更需按新地址重建 SDK 客户端）。
	Templates()
	// Accounts 账号变更（创建/更新/删除/批量）：sched 组级定向重载受影响组
	// （gids）；keyChanged（身份类字段变更）→ clients 失效。
	Accounts(gids []int64, keyChanged bool)
	// Multipliers 组倍率 / 用户-组专属倍率（price_multiplier）变更（含组创建/
	// 删除与 group_assignment CRUD——新倍率须即刻进快照）：余额倍率快照定向
	// 刷新（EffectiveMultiplier 陈旧 ≤10s 不可接受）。
	Multipliers()
	// Keys 组资格判据输入的变化（spec group-entitlement）：auth 快照**全量**
	// Reload（`LoadKeys` 重算 `KeyMeta.GroupEntitled`）。六个写路径各调一次
	// 本地 `inv.Keys()` 并同时 `publish(Change{Keys:true})` 广播远端（NOTIFY
	// 自播被跳过，只 publish 本地不生效）：SetGroupAssignments / SetUserGroups /
	// PatchOrganization(status) / ReplaceOrgGroupAssignments / UpdateGroup /
	// UpdateGroupsBatch(visibility)。时效上界 = 去抖窗口 + 一次 Auth.Reload
	// （兜底 auth-sync 60s），不承诺固定毫秒数。
	Keys()
	// Settings settings 变更（UpdateSetting）：scope 声明方（auth）快照重载
	// （gate 预算按新 N 重算；≤200ms 去抖窗口与其余 Kind 一致）；settings
	// 快照由 UpdateSetting 自身同步刷新后才 mark（顺序不变量：快照刷新
	// 先于 auth.Reload）。
	Settings()
}

// NopInvalidator 无效化 no-op（测试与无关路径）。
type NopInvalidator struct{}

func (NopInvalidator) Users()                 {}
func (NopInvalidator) Templates()             {}
func (NopInvalidator) Accounts([]int64, bool) {}
func (NopInvalidator) Multipliers()           {}
func (NopInvalidator) Keys()                  {}
func (NopInvalidator) Settings()              {}

// RuleReloader 由 rule.RuleEngine 实现：规则 CRUD 后全量重载（invalidate 钩子）。
// 独立于通用 invalidate——规则重载会重置窗口计数，不能随任意资源变更触发。
type RuleReloader interface {
	Reload(ctx context.Context) error
}

// Publisher 多实例 NOTIFY 发布面：实现 = *notify.Publisher（Publish
// 在 DB 写成功后调用，与 inv.* 调用点并排）；接口化供测试注入 fake（与
// Invalidator 同模式）。nil = 单实例/未装配（过渡），publish no-op。
type Publisher interface {
	Publish(ctx context.Context, ch notify.Change) error
}

// RuntimeProvider 由 scheduler 实现，供账号运行时视图（Runtimes = overview
// 聚合面：账号健康分布/并发水位/err_top 与列表运行时视图同源）。
type RuntimeProvider interface {
	Runtime(accountID int64) (scheduler.RuntimeInfo, bool)
	Runtimes() []scheduler.AccountRuntime
}

// RouteModelsProvider 组可路由模型能力（实现 = *scheduler.Scheduler）。与
// RuntimeProvider 同一注入实例，经既有 Scheduler 面**能力探测**获取
// （s.sched.(RouteModelsProvider)）——不新增装配参数，同 routing.go 的
// RoutingPlanProvider 先例；不支持/未装配 → Service.RouteModels 降级 (nil,false)。
type RouteModelsProvider interface {
	// GroupModels 组的可路由模型（去重排序）；快照未加载/组不存在 → (nil,false)。
	GroupModels(groupID int64) ([]string, bool)
}

// KeyRegistrar 由 proxy.Auth 实现，供客户端 key 变更时增量刷新鉴权快照。
type KeyRegistrar interface {
	Upsert(hash string, meta domain.KeyMeta)
	Delete(hash string)
}

// ManagementKeyRegistrar 由 proxy.Auth 实现，供管理 key（mk-）变更时增量刷新
// 鉴权快照：创建/禁用/删除在本实例即时生效；跨实例经 NOTIFY → Auth.Reload 收敛。
type ManagementKeyRegistrar interface {
	UpsertManagementKey(raw string, meta domain.ManagementKeyMeta)
	DeleteManagementKey(raw string)
}

// AuthRegistrar 合并客户端 key 与管理 key 的鉴权快照增量面（spec 2026-10-09 §4.3）：
// proxy.Auth 同时实现两者——同一 auth 只传一次。
type AuthRegistrar interface {
	KeyRegistrar
	ManagementKeyRegistrar
}

// SupplierViewReloader 供应商财务视图装载面（*supplier.ViewLoader 实现）：账号
// **归属/启用**写成功后触发本地有界 Reload，使旧归属尽早从视图消失、新归属尽早
// 入选（spec 2026-10-09 §4.6.3 发布屏障）。nil = 功能关闭/未装配（no-op）。
type SupplierViewReloader interface {
	Reload(ctx context.Context) bool
}

// OrgFundReloader 资金域快照重载触发面（*billing.Balances 实现，调用即
// `RequestOrgFundReload`：非阻塞、单槽合并、真正的写者是 OrgFundLoader worker）。
//
// 用途（AX5）：管理面钱包 credit/debit/write_off 成功后请求一次资金域异步重载，
// 把「充值后 ≤10s 仍 402」收敛到一次装载（毫秒级），而不是等 10s 周期。
// service 不 import billing（方向固定：实现 → 契约），由组合根注入。
// nil = billing 关闭/未装配（no-op）。**注意 typed-nil**：调用方须传真 nil 接口，
// 不得把 nil *billing.Balances 装箱（否则写面 kick 会打到 nil receiver）。
type OrgFundReloader interface {
	RequestOrgFundReload()
}

type Service struct {
	store Store
	// emailCodes 验证码存储（Redis 实现，spec 2026-08-25-emailcode-redis-migration
	// §2.2）：New 经 Deps.EmailCodeStore 一次性注入，Redis 必选 ⇒ 非 nil
	//（nil panic fail-fast）。
	emailCodes EmailCodeStore
	// captchaTokens 人机验证 token 一次性消费面（New 经 Deps.CaptchaTokens 一次性
	// 注入；生产与 emailCodes 指向同一个 *verification.Store）。nil = 装配缺失：
	// 启用 captcha 的面按 ErrCaptchaUnavailable fail-closed（不 panic）。
	captchaTokens CaptchaTokenStore
	// captchaProviders provider 选路表（New 由 Deps.CaptchaProviders 建成 name →
	// provider）。**没有** registry 包：同时只有一个 active provider，一个 map 就够。
	// 空 map = 任何配置都判不可用（fail-closed）。
	captchaProviders map[string]domain.CaptchaProvider
	sched            RuntimeProvider
	inv              Invalidator // 管理面变更去抖失效（接线矩阵；nil = 不失效）
	pub              Publisher   // 多实例 NOTIFY 发布器（nil = 单实例/未装配，publish no-op）
	ruleReload       RuleReloader
	keys             KeyRegistrar
	// mgmtKeys 管理 key 鉴权快照增量面（*proxy.Auth 实现；nil = 不刷新——测试
	// 降级路径）。管理 key 变更后本地 Upsert/Delete + publish(NOTIFY) 双写。
	mgmtKeys ManagementKeyRegistrar
	// supplierViewReload 财务视图装载面（账号归属/启用写成功后本地 Reload；
	// §4.6.3 发布屏障）。nil = 功能关闭/未装配（见 Deps.SupplierViewReload）。
	supplierViewReload SupplierViewReloader
	// orgFundReload 资金域快照重载触发面（管理面钱包写成功后 kick；AX5）。nil =
	// billing 关闭/未装配（no-op，见 Deps.OrgFundReload）。
	orgFundReload OrgFundReloader
	// paymentRegistry 支付协议注册表（spec 支付网关 v2 §4，N53–N55）：元素非 nil /
	// 名字唯一 / name 升序三条不变量由 domain.ProviderRegistry 在构造期定死。
	// **协议清单只增不减**：下线协议也必须保留实现与公钥，才能对历史订单 sync、
	// 给迟到回调验签。nil = 空注册表（读路径 Get/All 对 nil 接收者安全）。
	paymentRegistry *domain.ProviderRegistry
	// paymentCfgMu / paymentCfgs 账户配置缓存（N19）：键 = account_key，值带
	// config_revision；写面 Update 成功即删键（revision 只是第二道保险）。
	paymentCfgMu sync.RWMutex
	paymentCfgs  map[string]cachedPaymentCfg
	// testBeforeOrderLock/testAfterOrderLock P4 并发钩子（spec §11）：unexported
	// 函数字段由测试赋值（照 mailer_worker.go:77 先例），生产恒 nil。
	// **禁 time.Sleep**：钩子内用 channel 同步并发时序。
	testBeforeOrderLock func(ctx context.Context)
	testAfterOrderLock  func(ctx context.Context, o *domain.Order)
	// testBeforeCycleLock/testAfterCycleLock 订阅侧的 A3 并发缝（任务 spec
	// `subscription-service` §5）：分别触发在**周期行 FOR UPDATE 之前/之后**、
	// 授信行锁之前——即「closeCycle × FEFO 交错」的窗口。生产恒 nil；测试用
	// channel 屏障制造交错，**禁 time.Sleep**。
	testBeforeCycleLock func(ctx context.Context)
	testAfterCycleLock  func(ctx context.Context)
	// subLoc 订阅锚点网格的墙钟时区（`Deps.SubscriptionLocation`，New 一次注入；
	// nil ⇒ UTC）。设计 §7.2 F7：锚点的「每月 1 日 07:00」在该时区解释，
	// 落库前一律 `.UTC()`。**与 `tzLoc`（定价/规则时段）是两个字段**：同一份
	// `server.time_zone` 配置派生出两个消费方，但订阅锚点不得借用定价字段——
	// 两者的 nil 语义不同（定价 nil = 进程本地，订阅 nil = UTC）。
	subLoc *time.Location
	// settings 设置全量内存快照（默认值 + DB 覆盖）：Service 与 MailWorker
	// 同源共享单个 *settingssnap.Snapshot（根因重开——单指针，无双快照
	// 分叉；NOTIFY 只刷这一处）。公开读路径零 DB 直读；仅管理面
	// UpdateSetting 后重载（低频，无锁）。
	settings *settingssnap.Snapshot
	// priceSnapshot 统一价格快照：entries + variants
	priceSnapshot atomic.Pointer[priceSnapshot]
	// recoverLatch 恢复→latch 显式释放面（New 经 Deps.RecoverLatch
	// 注入；nil = 未装配，跳过释放）。
	recoverLatch RecoverLatchReleaser
	// recoverHealthClear 恢复→健康记录显式清除面（New 经
	// Deps.RecoverHealthClear 注入；nil = 未装配，跳过清除）。
	recoverHealthClear RecoverHealthClearer
	// compileNotify 路由编译触发面（New 经 Deps.CompileNotify
	// 一次性注入；nil = 未装配，定价写面静默——仅编译道装配后有效。
	// 调用方承诺非阻塞，见 pricing.go）。
	compileNotify               CompileTrigger
	mailEnqueue                 MailEnqueuer
	clearBalanceWarningCooldown CooldownClearer
	// defaultMaxConcurrency 创建期 max_concurrency 缺省落值（main 经
	// Deps.DefaultMaxConcurrency 一次性注入；0 = 未装配，create 视为
	// 未提供由校验拒绝）。
	defaultMaxConcurrency int
	// supplierGranularity 解冻粒度（main 传 cfg.Supplier.ThawGranularity）：管理面
	// PATCH share_bp/freeze_hours 的跨字段上界校验用（§6.4 A16⑤）。0 = 未装配
	//（测试/降级路径），仅做值域校验。
	supplierGranularity time.Duration
	tzLoc               *time.Location
	// Device-login providers share the stateless manual-completion protocol.
	codexLogin CodexLoginProvider
	bpsLogin   BPSLoginProvider
	// siwcLogin SIWC 登录协议面（无服务端会话：pending 由浏览器持有并回传）。
	// nil = 未装配 → Start/Complete 返回 ErrUnavailable（503，A19）。
	siwcLogin SIWCProvider
	// prober 单账号单模型探测执行面（internal/probe.Prober 实现；nil = 未装配，
	// ProbeAccount 返回装配错误 → handler 500）。
	prober AccountProber
	// rawProber 账号测试路径的原文来源（同一个 *probe.Prober 实现的并列接口；
	// nil = 未装配 → ProbeAccountRaw 返回装配错误）。与 prober 指向**同一个
	// 实例**：拆成两个实例会分叉 aiclient URL 缓存与出口 client。
	// 规则/巡检路径只用 prober（不携带 body）。
	rawProber RawAccountProber
	// bpsProbe BPS 探测面（cmd/server 适配器；nil = 未装配，BPS 探测 500）。
	bpsProbe BPSAccountProbe
	// modelLister 上游模型目录读取面（*probe.Prober 实现，与 prober/rawProber
	// 同一实例；nil = 未装配 → 两个入口返回装配错误 → handler 500）。
	modelLister UpstreamModelLister
	// probeGate 在**仓储读取之前**给探测总入口准入：4 执行槽 + 16 等待位，
	// 防止大量请求在 DB 池前排长队并各自保留请求串；队列满立即 probe busy。
	//
	// ⚠ 它服务**人工测试**路径。规则巡检走 probeBytes + probeFlight 那套准入
	// （见 ProbeAccountForRule）：后台任务不能排队等，抢不到就 skip。
	probeGate *probeLimiter
	// modelsLimiter 是上游模型目录（模板模型字段的候选来源）的控制面准入：
	// 2 执行槽 + 8 等待位，与 probeGate 共用 newLimiter 实现但**容量独立**——
	// 管理面拉目录不得挤占人工探测槽，反之亦然。同样在仓储读取之前获取。
	modelsLimiter *probeLimiter
	// probeBytes 是规则巡检的进程级**字节**预算（C2，512 MiB）。按字节而不是按
	// 槽位：文本探测 4 MiB、带图 16 MiB，用同一个「槽位」计量必然要么浪费要么
	// OOM。自然并发因此是形状的函数（文本 128 / 图片 32），不是常量。
	probeBytes *byteBudget
	// probeFlight 是规则巡检的**账号**单飞表（C1）。map 键是 accountID：上游按
	// 账号限流，同一账号并发没有意义。
	probeFlight *accountFlight
	// probeRuleStats 是探测规则巡检与条件投影的八计数（spec probe-conditions §7）。
	// **放在 Service 上**而不是 worker 上：条件重算有一半发生在**请求路径**（规则
	// 编辑/删除的事件驱动刷新），worker 通过 probeRuleCounters() 共享同一份指针，
	// /ops/workers 的 probeRules 段因此是单一真值源。
	probeRuleStats probeRuleStats
	// retention 统计面 coverage 步的保留期来源（usage_logs/err_logs/usage_stats
	// 三表天数；New 经 Deps.Retention 一次性注入）。判定唯一入口
	// domain.Admit 以**参数**接收它（纯函数：不读配置、不读全局）。Days(t) <= 0
	// ⇒ 该表守卫关闭（分区保留被禁用）。
	retention domain.Retention
	// warnThrottleMu / warnThrottle 降级 Warn 节流（spec §4.3）：同
	// (kind, zone 名, reason) 每分钟至多一条。状态随 Service（不用包级单例
	// ——测试构造大量 Service，包级态会跨用例泄漏）。见 warnAllowed。
	warnThrottleMu sync.Mutex
	warnThrottle   map[warnThrottleKey]int64
	// statsNow 当前时间源（nil = time.Now；Service 测试注入固定时钟——统计
	// 窗口守卫与路由观测窗口守卫共用同一时钟源）。
	statsNow func() time.Time
	// probeEgress 探测第二段（经代理取出口 IP）的执行面：New 一次性填入真实实现，
	// 测试直接覆写本字段注入桩（照 statsNow 先例；**不加 Deps 键、无事后 Set* 回填**，
	// AGENTS.md 纪律）。nil ⇒ 回落到真实实现——直接构造 Service 的既有测试不会因为
	// 忘了注入而 panic（见 Service.probeEgressIP）。
	probeEgress func(ctx context.Context, p domain.Proxy) (string, error)
	// routingRetentionDays 路由观测保留天数（New 经
	// Deps.RoutingObservationRetentionDays 一次性注入；0 = 未装配，
	// 守卫关闭）。见 validateRoutingRetention。
	routingRetentionDays int
	log                  *logx.Logger
}

// CompileTrigger 路由编译触发面（生产实现 *scheduler.Scheduler）。调用方
// 承诺非阻塞（见 pricing.go）——接口不表达该承诺，它是调用纪律。
//
// 历史形态是 Deps.CompileNotify func()，注释称「func 值注入，无 import 环」。
// 但本包本就 import scheduler，而 scheduler/notification 都不 import 本包，
// 环并不存在：func 值只丢掉了类型信息（看不出谁实现）与可 mock 性，并让
// 字段额外背一条 nil 语义。同批还原的还有 MailEnqueuer / CooldownClearer。
type CompileTrigger interface {
	RequestCompile()
}

// MailEnqueuer 邮件异步入队面（生产实现 *MailWorker）。nil = 未装配 ⇒
// SendRegisterCode 退化为 ErrMailNotConfigured。存在性本身是语义，不可 no-op。
type MailEnqueuer interface {
	Enqueue(MailSendTask) error
}

// CooldownClearer 余额预警偏好变更后的 Redis 已知键清理面（生产实现
// *notification.Cooldown）。nil = 禁用清理（仅做偏好持久化）。
type CooldownClearer interface {
	Clear(context.Context, int64, int64) error
}

// Deps 是 New 的**全部**构造依赖（S2/C4：原 8 位置参数折叠为单个具名结构——
// 前 7 个为 store/sched/invalidate/pub/ruleReload/keys/log，其余为原尾部
// Deps 的一次性依赖，合并入本结构）。具名字段自文档且调用点可只填所需
// （缺省 nil/零值 = 未装配语义，与已删除的历史 setter 未调用一致；**无事后
// Set* 回填**——历史 setter 已随构造折叠删除）。
type Deps struct {
	// Store 复合持久化面（repository.Repository 实现）。
	Store Store
	// Scheduler 账号运行时视图（overview/列表运行时视图；nil = 未装配）。
	// 亦承载模型目录的组可路由模型能力（RouteModelsProvider 能力探测）。
	Scheduler RuntimeProvider
	// Invalidate 管理面变更去抖失效（nil = 不失效）。
	Invalidate Invalidator
	// Publisher 多实例 NOTIFY 发布器（nil = 单实例/未装配，publish no-op）。
	Publisher Publisher
	// RuleReload 规则重载面（规则写后触发；nil = 不重载）。
	RuleReload RuleReloader
	// Auth 合并的鉴权快照增量面（客户端 key + 管理 key；*proxy.Auth 实现；
	// nil = 不刷新）。同一 auth 只传一次（spec 2026-10-09 §4.3）。
	Auth AuthRegistrar
	// SupplierViewReload 供应商财务视图装载面（*supplier.ViewLoader 实现；
	// 账号归属/启用写成功后本地 Reload——先让旧归属停止入选再换归属，§4.6.3）。
	// nil = 功能关闭/未装配（no-op）。**注意 typed-nil**：调用方须传真 nil 接口，
	// 不得把 nil *ViewLoader 装箱（否则写面 Reload 会打到 nil receiver）。
	SupplierViewReload SupplierViewReloader
	// OrgFundReload 资金域快照重载触发面（*billing.Balances 实现；AX5：管理面钱包
	// credit/debit/write_off 成功后 kick 一次装载）。nil = billing 关闭/未装配。
	// **注意 typed-nil**：调用方须传真 nil 接口（组合根用 orgFundReloader 转换）。
	OrgFundReload OrgFundReloader
	// Log 面日志（nil = 静默）。
	Log *logx.Logger

	// EmailCodeStore 验证码存储（Redis 实现，必选依赖）：nil 直接 panic
	// fail-fast（与原 SetEmailCodeStore 同纪律——生产误接线必须启动即炸，
	// 无降级路径）。
	EmailCodeStore EmailCodeStore
	// CaptchaTokens 人机验证 token 一次性消费面（生产传**同一个** verification.Store
	// 实例，与 EmailCodeStore 同源——一个 Redis 连接池，两个窄接口）。nil = 装配
	// 缺失：启用 captcha 的面按 ErrCaptchaUnavailable fail-closed。
	CaptchaTokens CaptchaTokenStore
	// CaptchaProviders 人机验证 provider 清单（main 传 turnstile.New(captchaHTTP)）：
	// New 建成 name → provider 的选路表，settings 的 captcha.provider 按名字选路。
	// 空 = 任何配置都判不可用（fail-closed）。
	CaptchaProviders []domain.CaptchaProvider
	// TimeLocation 定价时段解释用时区：nil = 进程本地（现状），
	// 非 nil = at.In(tzLoc) 后再进 domain.ResolveEntryPrices（零热路径额外 DB/锁）。
	TimeLocation *time.Location
	// SubscriptionLocation 订阅锚点网格的墙钟时区（设计 §7.2 F7；任务 spec
	// `subscription-service` §2）：组合根按 `cfg.Server.TimeZone` 派生，**空 ⇒
	// time.UTC**（与 TimeLocation 的 nil = 进程本地**不同**）。nil 同样按 UTC 处理
	// （New 一次注入进 `Service.subLoc`，**没有** Set* 回填）。
	SubscriptionLocation *time.Location
	// Retention 统计面 coverage 步的三表保留天数（main 传 usage.log/errlog/
	// stats_retention_days 三者原件）：domain.Admit 的 step 4 据此算各表 floor
	// （读 N 张表取最保守者）。**不再预先把 raw 双表折成 min 天数**——max-of-floors
	// 是 Tables 的自然推论（spec §4.5）。各字段 <= 0 ⇒ 该表守卫关闭。
	Retention domain.Retention
	// ClearBalanceWarningCooldown 余额预警偏好变更后的 Redis 已知键清理：
	// nil = 禁用清理（仅做偏好持久化）。
	ClearBalanceWarningCooldown CooldownClearer
	// RecoverLatch 恢复→latch 显式释放面：nil = 跳过释放。
	RecoverLatch RecoverLatchReleaser
	// RecoverHealthClear 恢复→健康记录显式清除面：nil = 跳过清除。
	RecoverHealthClear RecoverHealthClearer
	// CompileNotify 路由编译触发面（定价写面统一出口的 notify 回调）：
	// nil = 未装配（测试/降级路径），定价写面纯重载 + 仍发布 NOTIFY，
	// 同值写静默纪律见 reloadPricingAndNotifyCompiler。生产装配传
	// *scheduler.Scheduler（实现 CompileTrigger）。
	//
	// 注意 nil 在这里选中**不同执行路径**（见 pricing.go:41），不只是「关日志式」
	// 的可否：装配后每次定价写面要额外做两次全模型快照 + 逐模型比较。
	CompileNotify CompileTrigger
	// MailEnqueue 邮件异步入队面（auth_email.go 经此入队；nil = 未装配 →
	// SendRegisterCode 退化为 ErrMailNotConfigured）。生产经构造一次性注入
	// *MailWorker（实现 MailEnqueuer；根因重开——构造参数，零事后回填）。
	MailEnqueue MailEnqueuer
	// SettingsSnapshot settings 快照共享指针（根因重开）：生产由 main
	// 一次构造、Service 与 MailWorker 同源共享；nil = New 内自建（测试/
	// 字面量 Service 兼容——各测自有快照，无跨实例语义）。
	SettingsSnapshot *settingssnap.Snapshot
	// DefaultMaxConcurrency 账号创建期 max_concurrency 缺省落值：main 传
	// cfg.Scheduler.DefaultMaxConcurrency；0 = 未装配（create 显式给 0 即
	// 落 0，由校验拒绝而非静默钳制）。
	DefaultMaxConcurrency int
	// RoutingObservationRetentionDays 路由观测保留天数（main 传
	// cfg.Routing.ObservationRetentionDays）：/routing/flow 与 /routing/frontier
	// 窗口守卫的 cutoff 来源，与 retention worker 同源（同一份天数 + 同一换算）。
	// 0 = 未装配（测试/降级路径），守卫关闭。
	RoutingObservationRetentionDays int
	// CodexLogin is the ChatGPT/Codex device authorization provider.
	CodexLogin CodexLoginProvider
	// BPSLogin is the BPS device authorization provider; nil keeps BPS fail-closed.
	BPSLogin BPSLoginProvider
	// SIWCLogin is the SIWC (Sign in with ChatGPT) login provider; nil keeps the
	// two SIWC endpoints 503 (fail-closed, A19), same as the other login faces.
	SIWCLogin SIWCProvider
	// Prober 单账号单模型探测执行面（internal/probe.Prober 实现；main 构造
	// 注入）。nil = 未装配 → ProbeAccount 返回装配错误（handler 500）。
	Prober AccountProber
	// RawProber 账号测试路径的原文来源（main 注入**同一个** Prober 实例）。
	// nil = 未装配 → ProbeAccountRaw 返回装配错误（handler 500）。
	RawProber RawAccountProber
	// BPSProbe BPS 探测面（nil = BPS 探测 500）。
	BPSProbe BPSAccountProbe
	// ModelLister 上游模型目录读取面（*probe.Prober 实现；main 注入**同一个**
	// 实例——与 Prober/RawProber 共享出口池与 URL 缓存）。nil = 未装配 →
	// FetchTemplateUpstreamModels / FetchUpstreamModelsPreview 返回装配错误
	// （handler 500）；不是 503——装配缺失必须显形，不能伪装成「暂时不可用」。
	ModelLister UpstreamModelLister
	// SupplierThawGranularity 解冻粒度（main 传 cfg.Supplier.ThawGranularity）：
	// 管理面 PATCH share_bp/freeze_hours 跨字段上界校验（§6.4 A16⑤）。0 = 未装配。
	SupplierThawGranularity time.Duration
	// PaymentRegistry 支付协议注册表（spec 支付网关 v2 §4，N53–N55）：main 用
	// paymentregistry.Registry 构造（协议清单的唯一事实来源）。**nil = 空注册表**
	// （显式语义：无可用协议，methods 空列表、建单 503），与其它可选装配面同纪律。
	// 注册表把 nil 元素/空名/重名与 name 升序一次定死，service 只做 Get/All。
	PaymentRegistry *domain.ProviderRegistry
}

// Validate 在装配期检查 Deps 的完整性，替代 24 段「nil = 未装配」的自然语言注释。
//
// 两类判据：
//
//  1. 必选：Store 与 EmailCodeStore。New 对 EmailCodeStore 仍然 panic（fail-fast
//     纪律不变）；Validate 让装配层在调用 New 之前拿到一条可读错误，而不是栈崩。
//  2. typed-nil：接口字段里装了 nil 具体值（装箱陷阱）。这是 2026-08-10 事故的
//     正面回应——当时 nil *billing.Balances 被装进接口，`!= nil` 判真后打到 nil
//     receiver panic。判据只对**接口 kind** 的字段生效：四个指针字段
//     （Log/TimeLocation/SettingsSnapshot/PaymentRegistry）的 nil 都是合法装配
//     （见各自注释），纳入会误杀。
//
// 不检查「某个可选面是否装配」：那是装配层的事实，不是契约；漏接由
// cmd/server 的 AST 装配门（rule_wiring_test 等）负责，比运行期断言更早更准。
func (d Deps) Validate() error {
	var missing []string
	if d.Store == nil {
		missing = append(missing, "Store")
	}
	if d.EmailCodeStore == nil {
		missing = append(missing, "EmailCodeStore")
	}
	if len(missing) > 0 {
		return fmt.Errorf("service: 必选依赖为空: %s", strings.Join(missing, ", "))
	}

	var bad []string
	for _, f := range []struct {
		name string
		v    any
	}{
		{"Store", d.Store},
		{"Scheduler", d.Scheduler},
		{"Invalidate", d.Invalidate},
		{"Publisher", d.Publisher},
		{"RuleReload", d.RuleReload},
		{"Auth", d.Auth},
		{"SupplierViewReload", d.SupplierViewReload},
		{"EmailCodeStore", d.EmailCodeStore},
		{"RecoverLatch", d.RecoverLatch},
		{"RecoverHealthClear", d.RecoverHealthClear},
		{"CompileNotify", d.CompileNotify},
		{"MailEnqueue", d.MailEnqueue},
		{"CodexLogin", d.CodexLogin},
		{"SIWCLogin", d.SIWCLogin},
		{"Prober", d.Prober},
		{"RawProber", d.RawProber},
		{"BPSProbe", d.BPSProbe},
		{"ModelLister", d.ModelLister},
	} {
		if isTypedNil(f.v) {
			bad = append(bad, fmt.Sprintf("deps.%s: typed-nil %T", f.name, f.v))
		}
	}
	if len(bad) > 0 {
		return errors.New("service: " + strings.Join(bad, "; "))
	}
	return nil
}

// isTypedNil 判定「接口里装了一个 nil 具体值」。真 nil 接口返回 false（那不是
// typed-nil，由必选那一条判）；值型实现（如 NopInvalidator{}）返回 false。
func isTypedNil(v any) bool {
	if v == nil {
		return false
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// hasCaptchaProvider 与 New 的建表判据保持一致：nil / typed-nil 不算"已装配"。
// 否则启动那行会把 captcha_providers 打成开，而真实选路表是空的（Features 是 nil
// 语义的唯一可观测出口，它必须说真话）。
func (d Deps) hasCaptchaProvider() bool {
	for _, p := range d.CaptchaProviders {
		if p != nil && !isTypedNil(p) {
			return true
		}
	}
	return false
}

// Features 返回本次装配实际打开的可选面名单（稳定排序），供启动时打一行——
// 运维不必读代码就知道「这次到底开了什么」。这是 nil 语义的唯一可观测出口。
func (d Deps) Features() []string {
	out := make([]string, 0, 18)
	add := func(name string, on bool) {
		if on {
			out = append(out, name)
		}
	}
	add("account_prober", d.Prober != nil)
	add("account_raw_prober", d.RawProber != nil)
	add("bps_prober", d.BPSProbe != nil)
	add("captcha_providers", d.hasCaptchaProvider())
	add("captcha_tokens", d.CaptchaTokens != nil)
	add("codex_login", d.CodexLogin != nil)
	add("siwc_login", d.SIWCLogin != nil)
	add("compile_trigger", d.CompileNotify != nil)
	add("cooldown_clear", d.ClearBalanceWarningCooldown != nil)
	add("invalidate", d.Invalidate != nil)
	add("mail_enqueue", d.MailEnqueue != nil)
	add("payment_registry", d.PaymentRegistry != nil)
	add("publisher", d.Publisher != nil)
	add("recover_health_clear", d.RecoverHealthClear != nil)
	add("recover_latch", d.RecoverLatch != nil)
	add("rule_reload", d.RuleReload != nil)
	add("supplier_view_reload", d.SupplierViewReload != nil)
	add("time_zone", d.TimeLocation != nil)
	add("upstream_model_lister", d.ModelLister != nil)
	slices.Sort(out)
	return out
}

// New 构造 Service（全部依赖经单一 Deps 注入，S2 消重）。
func New(deps Deps) *Service {
	if deps.EmailCodeStore == nil {
		panic("service: New(nil EmailCodeStore): Redis 是必选依赖，验证码存储无降级路径")
	}
	s := &Service{store: deps.Store, sched: deps.Scheduler,
		inv: deps.Invalidate, pub: deps.Publisher,
		ruleReload: deps.RuleReload, keys: deps.Auth, mgmtKeys: deps.Auth, log: deps.Log,
		supplierViewReload: deps.SupplierViewReload,
		orgFundReload:      deps.OrgFundReload,
		emailCodes:         deps.EmailCodeStore, tzLoc: deps.TimeLocation,
		subLoc:        subscriptionLocation(deps.SubscriptionLocation),
		captchaTokens: deps.CaptchaTokens,
		recoverLatch:  deps.RecoverLatch, recoverHealthClear: deps.RecoverHealthClear,
		defaultMaxConcurrency:       deps.DefaultMaxConcurrency,
		compileNotify:               deps.CompileNotify,
		mailEnqueue:                 deps.MailEnqueue,
		clearBalanceWarningCooldown: deps.ClearBalanceWarningCooldown,
		routingRetentionDays:        deps.RoutingObservationRetentionDays,
		supplierGranularity:         deps.SupplierThawGranularity,
		codexLogin:                  deps.CodexLogin,
		bpsLogin:                    deps.BPSLogin,
		siwcLogin:                   deps.SIWCLogin,
		prober:                      deps.Prober,
		rawProber:                   deps.RawProber,
		bpsProbe:                    deps.BPSProbe,
		modelLister:                 deps.ModelLister,
		probeGate:                   newProbeLimiter(),
		modelsLimiter:               newLimiter(domain.UpstreamModelsMaxConcurrency, domain.UpstreamModelsMaxWaiters),
		probeBytes:                  newByteBudget(probeByteCap),
		probeFlight:                 newAccountFlight(),
		probeEgress:                 probeProxyEgressIP,
		paymentRegistry:             deps.PaymentRegistry,
		retention:                   deps.Retention}
	if deps.SettingsSnapshot != nil {
		s.settings = deps.SettingsSnapshot
	} else {
		s.settings = settingssnap.New(deps.Store, deps.Log)
	}
	s.paymentCfgs = make(map[string]cachedPaymentCfg, 4)
	// captcha provider 选路表：settings 的 provider 名字 → 实现。同时只有一个 active
	// provider，一个 map 够用；重复名字=后写胜出（配置错误在运行期表现为选错实现，
	// 但那不是本特性的语义）。**构造期唯一不变量**：nil / typed-nil 实现不进表——
	// 否则第一次选中它就在请求路径上 panic。
	s.captchaProviders = make(map[string]domain.CaptchaProvider, len(deps.CaptchaProviders))
	for _, p := range deps.CaptchaProviders {
		if p == nil || isTypedNil(p) {
			// 跳过 ⇒ 该名字未注册 ⇒ requireCaptcha 走 !ok ⇒ 503（fail-closed，故障面
			// 收窄到该 provider）。打 Warn 是因为它同时会让 Features() 的
			// captcha_providers 变成"未开"，启动那行与真实选路表必须一致。
			s.log.Warn("captcha provider is nil; skipped")
			continue
		}
		s.captchaProviders[p.Name()] = p
	}
	// settings 快照构造时首载（注册表不覆盖 settings——NOTIFY 处理路径
	// ReloadSettings 保持既有行为）；pricing 快照首载统一由快照注册表
	// ReloadAll 承担（单一启动入口，消灭"构造即载 + 注册表再刷"双重加载）。
	s.reloadSettings(context.Background())
	return s
}

// publish 发布一条 NOTIFY 变更：与现有 inv.* 调用点并排，DB 写成功
// 后调用。失败忽略——NOTIFY 是事件提示，丢一条由 60s 周期兜底收敛（Publisher
// 内部已 Warn），不回滚业务。pub 为 nil（过渡：main 未装配）→ no-op；
// main 装配后必非 nil。
// 空 Change：notify.Change.IsEmpty()（9 变更位全 false 且 Groups
// 空）→ 判空跳过不 Publish（no-op）。创建无分组 / 补丁无分组变更的空载荷在此
// 统一覆盖（与 inv.Accounts 的空分组集 no-op 同语义）。
// 发布脱离请求 ctx：请求 ctx 取消（客户端断开）不吞 NOTIFY——
// context.WithoutCancel 剥离取消/超时信号仅继承值；NOTIFY 是连接写无悬挂
// 风险，发布必须到最后一个字节。
func (s *Service) publish(ctx context.Context, ch notify.Change) {
	if s.pub == nil {
		return
	}
	if ch.IsEmpty() {
		return // 空 Change：无任何变更语义
	}
	_ = s.pub.Publish(context.WithoutCancel(ctx), ch)
}

// supplierViewReloadTimeout 归属/启用写后财务视图本地 Reload 的有界超时。
const supplierViewReloadTimeout = 3 * time.Second

// reloadSupplierView 账号**归属/启用**写成功后触发财务视图换代（spec 2026-10-09
// §4.6.3 发布屏障）：先让旧归属从视图消失、新归属尽早入选，否则调度快照已换代
// 而财务视图仍陈旧，发布窗口内可能把流量记到旧 uid。脱离请求 ctx（WithoutCancel）
// 避免客户端断开吞掉换代；有界超时避免写面被慢装载拖住。未装配（关闭态/测试）⇒
// best-effort no-op（ticker 兜底收敛）。
func (s *Service) reloadSupplierView(ctx context.Context) {
	if s.supplierViewReload == nil {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), supplierViewReloadTimeout)
	defer cancel()
	s.supplierViewReload.Reload(rctx)
}

// validateBaseURL 校验 base_url：可解析、有 scheme/host，且路径不以 /v1
// 结尾。协议前缀（/zen、/zen/go）合法；/v1 是协议细节（aiclient 按格式追加，
// anthropic SDK 自带 v1 前缀，以 /v1 结尾会拼出 /v1/v1/messages 404）。
func validateBaseURL(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ErrInvalidInput
	}
	if strings.HasSuffix(strings.TrimSuffix(base, "/"), "/v1") {
		return ErrInvalidInput
	}
	return nil
}

// dedupFormats supported_formats 非空+枚举合法+去重校验，返回去重集合（供
// FormatModels 跨字段子集校验复用）。validateTemplate / validateTemplatePatch
// 共用——两者语义一致（空列表非法；patch 侧 nil=未提供由调用方先行跳过）。
func dedupFormats(fs []domain.RequestFormat) (map[domain.RequestFormat]bool, error) {
	if len(fs) == 0 {
		return nil, ErrInvalidInput
	}
	seen := make(map[domain.RequestFormat]bool, len(fs))
	for _, f := range fs {
		if !f.Valid() || seen[f] {
			return nil, ErrInvalidInput
		}
		seen[f] = true
	}
	return seen, nil
}

func validateTemplate(t *domain.Template) error {
	// 默认值兜底在 service 层——repo 全字段 Set 会原样写空串，
	// handler 直传也可能缺省；空/缺省在此归一为 api_key，随后才校验合法性。
	if t.CredentialType == "" {
		t.CredentialType = credential.TypeAPIKey
	}
	if !t.CredentialType.Valid() {
		return ErrInvalidInput
	}
	if t.CredentialType.IsCodex() && t.BaseURL != "" {
		return ErrInvalidInput
	}
	if t.CredentialType.IsBPS() && !domain.BPSBaseURLAllowed(t.BaseURL) {
		return ErrInvalidInput
	}
	if t.Name == "" {
		return ErrInvalidInput
	}
	// base_url 全类型可选（模板层级所有类型都可空——codex
	// 走 SDK 默认端点；api_key 静态透传留空则路由时失败，管理面不拦截）；提供时
	// 校验格式（可解析、路径不以 /v1 结尾）。
	if t.BaseURL != "" {
		if err := validateBaseURL(t.BaseURL); err != nil {
			return err
		}
	}
	seen, err := dedupFormats(t.SupportedFormats)
	if err != nil {
		return err
	}
	// 格式白名单：唯一真值是 domain.allowedFormats（api_key/custom 全 6 格式；
	// responses-special/codex 4 格式；bps 仅 responses/ws）。与批量更新模板共用
	// validateFormatsForType。
	if err := validateFormatsForType(t.CredentialType, t.SupportedFormats); err != nil {
		return err
	}
	for f, models := range t.FormatModels {
		if !seen[f] || len(models) == 0 {
			return ErrInvalidInput
		}
		for _, m := range models {
			// 模型必须在可服务集合（排除 format_models 自身，防自引用循环）
			if !slices.Contains(t.Models, m) {
				if _, ok := t.ModelMapping[m]; !ok {
					return ErrInvalidInput
				}
			}
		}
	}
	if t.ModelMapping == nil {
		t.ModelMapping = domain.ModelMapping{}
	}
	if err := domain.ValidateModelMapping(t.ModelMapping); err != nil {
		return ErrInvalidInput
	}
	return nil
}

func validateCacheDomain(s string) error {
	if len(s) == 0 || len(s) > 253 {
		return ErrInvalidInput
	}
	// Simple domain validation: labels 1-63, alnum/hyphen, not start/end with hyphen, dot separated, lowercased.
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '.' {
			continue
		}
		return ErrInvalidInput
	}
	if s[0] == '-' || s[0] == '.' || s[len(s)-1] == '-' || s[len(s)-1] == '.' {
		return ErrInvalidInput
	}
	if len(s) != len(strings.Trim(s, ".")) {
		return ErrInvalidInput
	}
	labels := strings.SplitSeq(s, ".")
	for lab := range labels {
		if len(lab) == 0 || len(lab) > 63 {
			return ErrInvalidInput
		}
		if lab[0] == '-' || lab[len(lab)-1] == '-' {
			return ErrInvalidInput
		}
	}
	return nil
}

// listSortFields 各资源允许的 sort 白名单（与 repo 层白名单一致，双保险）。
var listSortFields = map[string][]string{
	"templates": {"id", "name", "base_url", "created_at", "updated_at"},
	"accounts":  {"id", "name", "template_id", "max_concurrency", "last_used_at", "created_at", "updated_at"},
	"groups":    {"id", "name", "created_at", "updated_at"},
	"users":     {"id", "email", "role", "status", "max_concurrency", "created_at", "updated_at"},
	"keys":      {"id", "name", "status", "max_concurrency", "quota", "quota_used", "created_at", "updated_at"},
	// 与 repo 层 keyAdminSortFields 白名单一致（双保险；/api/admin/keys——管理端仅
	// id/name/created_at 三键，用户端 8 键白名单见上 "keys"）。
	"admin_keys": {"id", "name", "created_at"},
	// 与 repo 层 redemptionCodeSortFields 白名单一致（双保险）。
	"redemption_codes": {"id", "code", "type", "value", "max_uses", "used_count", "status", "created_by", "created_at", "updated_at"},
	// 与 repo 层 redemptionUseSortFields 白名单一致（双保险；/api/user/redemptions）。
	"redemption_uses": {"id", "code_id", "user_id", "value", "created_at"},
	// 与 repo 层 tempBalanceSortFields 白名单一致（双保险；/api/admin/temp-balances）。
	"temp_balances": {"expires_at", "amount", "created_at"},
	// /api/admin/prices：与 repo 层 priceEntrySortFields 白名单一致（双保险），
	// **除了** `relevance`——它是服务端排序**模式**而非列名，只登记在这一侧：它要求
	// `model` 搜索词（ListPriceEntries 校验），且 repo 走显式分支、不经 sortOrder。
	"price_entries": {"model", "updated_at", "relevance"},
	// 与 repo 层 balanceLogSortFields 白名单一致（双保险；/api/admin/users/{id}/balance-logs）。
	"balance_logs": {"id", "amount", "balance_after", "created_at"},
}

// validateListQuery sort/order 白名单校验（非法 → ErrInvalidInput；handler 依赖此 400）。
func validateListQuery(q inputmodel.ListQuery, sortFields []string) error {
	if q.Order != "" && q.Order != "asc" && q.Order != "desc" {
		return ErrInvalidInput
	}
	if q.Sort != "" && !slices.Contains(sortFields, q.Sort) {
		return ErrInvalidInput
	}
	return nil
}

// --- 批量操作校验与错误映射 ---

// validateIDs ids 1–100 且去重（handler 已做，service 兜底）。
func validateIDs(ids []int64) error {
	if len(ids) == 0 || len(ids) > 100 {
		return ErrInvalidInput
	}
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			return ErrInvalidInput
		}
		seen[id] = struct{}{}
	}
	return nil
}

// validateTemplatePatch 校验批量 patch 提供的字段（nil = 未提供，跳过）。
// 多格式语义与 validateTemplate 对齐：supported_formats 非空/枚举/去重；
// format_models 的 key 必须合法枚举且列表非空；两者同批提供时 key 必须
// ∈ supported_formats（跨字段子集校验，与单 PUT 的 validateTemplate 一致）。
func validateTemplatePatch(p inputmodel.TemplatePatch) error {
	if p.Name != nil && *p.Name == "" {
		return ErrInvalidInput
	}
	if p.BaseURL != nil && *p.BaseURL != "" {
		if err := validateBaseURL(*p.BaseURL); err != nil {
			return err
		}
	}
	var supported map[domain.RequestFormat]bool
	if p.SupportedFormats != nil {
		var err error
		supported, err = dedupFormats(*p.SupportedFormats)
		if err != nil {
			return err
		}
	}
	if p.FormatModels != nil {
		for f, models := range *p.FormatModels {
			if !f.Valid() || len(models) == 0 {
				return ErrInvalidInput
			}
			if supported != nil && !supported[f] {
				return ErrInvalidInput
			}
		}
	}
	if p.ModelMapping != nil {
		if err := domain.ValidateModelMapping(*p.ModelMapping); err != nil {
			return ErrInvalidInput
		}
	}
	return nil
}

// validateAccountPatch 校验 patch 提供的字段（nil = 未提供，跳过）。写面的唯一
// 校验权威：handler 只做类型转换，不重复判定（重复判定只可能与此处分歧）。
func validateAccountPatch(p inputmodel.AccountPatch) error {
	// 空补丁：无任何字段 = 无意义的空写（仍会推进 C）——拒绝而非静默接受。
	if p.Name == nil && p.TemplateID == nil && p.UpstreamKey == nil &&
		p.BaseURL == nil && p.MaxConcurrency == nil && p.GroupIDs == nil &&
		p.Enabled == nil && p.UpstreamCostMultiplierBp == nil && p.CacheDomain == nil &&
		p.SupplierUserID == nil && p.ProxyID == nil {
		return ErrInvalidInput
	}
	if p.Name != nil && *p.Name == "" {
		return ErrInvalidInput
	}
	if p.UpstreamKey != nil && *p.UpstreamKey == "" {
		return ErrInvalidInput
	}
	// 批量 base_url 三态：空串 = 清空（合法）；非空时复用 validateBaseURL。
	if p.BaseURL != nil && *p.BaseURL != "" {
		if err := validateBaseURL(*p.BaseURL); err != nil {
			return err
		}
	}
	if p.TemplateID != nil && *p.TemplateID <= 0 {
		return ErrInvalidInput
	}
	if p.MaxConcurrency != nil && *p.MaxConcurrency < 1 {
		return ErrInvalidInput
	}
	// GroupIDs：nil/空数组合法（nil = 不变，[] = 清空）；非空要求长度 ≤ 100、
	// 去重、元素 > 0（与 template_id 对齐：非法 id 值在 service 层拦截为 400，
	// 不落到 repo 层变 404 语义）。
	if p.GroupIDs != nil {
		if len(*p.GroupIDs) > 100 {
			return ErrInvalidInput
		}
		seen := make(map[int64]struct{}, len(*p.GroupIDs))
		for _, id := range *p.GroupIDs {
			if id <= 0 {
				return ErrInvalidInput
			}
			if _, ok := seen[id]; ok {
				return ErrInvalidInput
			}
			seen[id] = struct{}{}
		}
	}
	// 采购倍率下界 0（免费）、上界 ×10（100000 bp，与组倍率天花板一致）。
	if p.UpstreamCostMultiplierBp != nil && (*p.UpstreamCostMultiplierBp < 0 || *p.UpstreamCostMultiplierBp > 100000) {
		return ErrInvalidInput
	}
	if p.CacheDomain != nil && *p.CacheDomain != "" {
		if err := validateCacheDomain(*p.CacheDomain); err != nil {
			return ErrInvalidInput
		}
	}
	// 归属（§2.5）：nil = 不变；&0 = 清空（回平台自有）；&uid>0 = 分配给该用户
	// （目标值域校验在 repository 写入事务内锁 users 行后进行，见 ownership.go）。
	if p.SupplierUserID != nil && *p.SupplierUserID < 0 {
		return ErrInvalidInput
	}
	// 出口代理（spec-proxy-pool §3.5 第 6 条）：nil = 不变；&0 = 解绑（合法）；
	// &id>0 = 绑定——存在性（存活/未软删）校验在写面各处，不在本函数（本函数是
	// 纯值域校验，与 supplier_user_id 同分工：值域在此，存在性在 repository 或
	// 写面的前置读）。&id<0 两个层面都无意义 ⇒ 400。
	if p.ProxyID != nil && *p.ProxyID < 0 {
		return ErrInvalidInput
	}
	return nil
}

// mapRepoErr 存储错误映射：repository.ErrNotFound → ErrNotFound（保留缺失 id
// 详情，404 响应带 "id=5 missing"）；repository.ErrConflict → ErrConflict
// （保留冲突详情，409 响应带 "name=\"x\""）。其他错误原样返回。
func mapRepoErr(err error) error { return mapRepoErrCore(err, true) }

// mapRepoErrCore 存储错误映射公共核心（mapRepoErr / mapRuleRepoErr 唯一差异 =
// withInvalidInput：规则写面不做 repository.ErrInvalidInput 归类）。ErrNotFound /
// ErrConflict 保留详情（404/409 响应带上下文），其余原样返回。
func mapRepoErrCore(err error, withInvalidInput bool) error {
	if errors.Is(err, repository.ErrProviderNotWired) {
		return fmt.Errorf("%w: provider is not wired", ErrUnavailable)
	}
	if withInvalidInput && errors.Is(err, repository.ErrInvalidInput) {
		return ErrInvalidInput
	}
	switch {
	case errors.Is(err, repository.ErrNotFound):
		detail := strings.TrimPrefix(err.Error(), repository.ErrNotFound.Error()+": ")
		return fmt.Errorf("%w: %s", ErrNotFound, detail)
	case errors.Is(err, repository.ErrConflict):
		detail := strings.TrimPrefix(err.Error(), repository.ErrConflict.Error()+": ")
		return fmt.Errorf("%w: %s", ErrConflict, detail)
	}
	return err
}
