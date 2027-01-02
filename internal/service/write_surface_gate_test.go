// SPDX-License-Identifier: AGPL-3.0-or-later
package service_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// allowedServiceMethods 是 Service 全部导出方法的显式允许集。
// 本门按语法枚举 receiver 为 Service 的导出方法，要求枚举结果与此表完全
// 一致：新增、删除或改名任何导出方法都会使断言失败，修改者必须有意改表。
// 新增的账号配置或身份写入方法若不登记在此表，门必失败，这正是收口要锁住
// 的形状。
//
// 分组（现状与理由）：
//   - 收口（管理面账号配置与身份写入的唯一入口）：CreateAccount 创建；
//     PatchAccount 单账号三态补丁（无条件推进配置代际，身份字段按值推进身份
//     代际）；UpdateAccountsBatch 批量；UpsertAccountExt 凭据扩展围栏写；
//     导入两动词（ImportCodexOAuthAccounts、ImportCodexPATAccounts）经凭据
//     列部分更新与单行事务落库。
//   - 豁免动词（运行时语义，不推进配置或身份代际之外的收口义务）：
//     RecoverAccount 是失效恢复的围栏恢复动词（清失效三字段）。
//   - DeleteAccount 与 DeleteAccountsBatch 共用 TerminateAccounts：终止运行边，
//     逐号推进 C，解绑才推进 K，批末全量失效路由和供应商视图。
//   - 代理条目写面（spec-proxy-pool M1b）：CreateProxy / UpdateProxy / DeleteProxy /
//     ProbeProxy / ListProxies / GetProxy。它们写的是 proxy 条目本身，不触账号配置
//     或身份代际——代理 CRUD 的失效走**全量 reload**（KindTemplates →
//     Sched.InvalidateAll，与模板变更同一条 seam），不推进 C/K；账号侧的绑定变更
//     仍只能经收口三动词（CreateAccount/PatchAccount/UpdateAccountsBatch）落到
//     account.proxy_id。**新建行的初始绑定**是例外：ImportCodexOAuth|PATAccounts
//     与设备码、SIWC 登录在 INSERT 时就把它写进去（包括转交已删行的绑定）；
//     命中存活账号只换凭据，不改代理，预检仍共用 resolveBindableProxies。
//   - 代理批量导入（spec-proxy-import）：ImportProxies 逐行走**同一个** createProxyOnce
//     （归一 + 私网判据 + 落库），唯一区别是失效收在循环之后（N 行一次重载）。它没有
//     自己的写语义，因此也不推进任何代际。
//   - 支付编排（spec 支付网关）：CreateOrder/CompleteOrder/SyncOrder/CloseOrder/
//     ListOrders/GetOrder/PaymentMethods 只写订单与兑换码，且入账一律经兑换 applier
//     （applyInTx）——不推进账号配置或身份代际，故不进 allowedServiceAccountWrites。
//     接口层（B2）另有三个薄入口：OrderPayURL（详情重签，纯本地计算不落库）、
//     RecordNotifyFailure（§4-4 的事务外失败审计，只改订单 fail_* 列）、
//     ResolveOrder（写 resolved_at 的人工处置标记）——同样只碰订单行。
//   - 其余各项是读、其它实体的写入或纯编排 helper（键、组、用户、模板、规则、
//     定价、模型目录读（RouteModels/GroupMultiplierOverrides/PriceDisplaysByGroup）、
//     兑换、邮件、统计、用量、路由观测），不触账号配置或身份代际。
var allowedServiceMethods = []string{
	"AccountUsageCredential",
	"AccountUsageFrozen",
	"AccountsGatewayUsage",
	"AdminApproveSettlement",
	"AdminClaimSettlement",
	"AdminConfirmFailedSettlement",
	"AdminListSupplierBalances",
	"AdminListSupplierSettlements",
	"AdminPaidSettlement",
	"AdminPatchSupplierBalance",
	"AdminRejectSettlement",
	"AdminRequestSettlement",
	"ApplySupplierSettlement",
	"BalanceWarningEnabled",
	// CaptchaChallenge 是未登录页的公开挑战视图（spec captcha-provider §2.4）：
	// 读 settings 快照 → 组装 available/provider/sitekey/pages，不落库、不触达上游、
	// 不推进任何代际——登记为读面（与 CustomPages 同口径）。
	"CaptchaChallenge",
	"ChangePassword",
	"CloseOrder",
	// 设备码登录（发起/完成）：完成时**复用**导入核心（单行 upsert），不新增落库
	// 路径/不新增代际推进点——与导入动词同属账号写面，故在此表登记。
	"CompleteDeviceLogin",
	"CompleteOrder",
	// SIWC 登录（发起/完成）：完成时同样是**复用**导入核心（单行 upsert），
	// 不新增落库路径、不新增代际推进点。发起是纯读+生成授权态（零 DB 写），
	// 但它与完成成对出现，故与设备码登录同款一起登记在方法允许集里；
	// 两者名称都不含 Account/OAuth/PAT，因此**不进** allowedServiceAccountWrites。
	"CompleteSIWCLogin",
	"CreateAccount",
	"CreateGroup",
	"CreateKey",
	"CreateManagementKey",
	"CreateManualOrder", // 手工充值或绑定已有调账；仅新履约在提交后失效 Users/Keys。
	"CreateOrder",
	"CreateOrganization",
	// CreateMyOrganization 是**用户自建组织**（org-admin-completeness S1）：单条 CTE
	// 写 organizations/org_wallets/org_members/org_audit_log。与管理面
	// CreateOrganization 是两条语义（前者建 owner 成员行、后者不建），因此各占一个
	// 方法名；不含 Account/OAuth/PAT，故不进 allowedServiceAccountWrites。
	"CreateMyOrganization",
	"CreatePaymentAccount",
	"CreateProbeRule",
	"CreateProxy",
	"CreateRule",
	"CreateTemplate",
	"CreateUser",
	// CustomPages 是只读配置视图（spec 2026-11-16 §6-5）：读 settings 快照 →
	// Parse/Normalize/Validate 后返回，不落库、不推进任何代际——登记为读面。
	// 配置写入仍走既有的 UpdateSetting 单点（custom_pages 分支只做归一化）。
	"CustomPages",
	"DeactivateCode",
	"DeactivateCodesBatch",
	"DeleteAccount",
	"DeleteAccountsBatch",
	"DeleteGroup",
	"DeleteGroupPriceOverride",
	"DeleteGroupsBatch",
	"DeleteKey",
	"DeleteManagementKey",
	"DeletePaymentChannel",
	"DeletePriceEntry",
	"DeleteProbeRule",
	"DeleteProxy",
	"DeleteRule",
	"DeleteRulesBatch",
	"DeleteTemplate",
	"DeleteTemplatesBatch",
	// FetchTemplateUpstreamModels / FetchUpstreamModelsPreview 是上游模型目录的
	// **只读**拉取面（两个入口共用一条受守卫的 GET）：不落库、不推进配置/身份
	// 代际、不写账号状态——登记为读面（名称不以 Get/List 开头，故必须显式入表；
	// 也不进 allowedServiceAccountWrites：名称不含 Account/OAuth/PAT）。
	"FetchTemplateUpstreamModels",
	"FetchUpstreamModelsPreview",
	"ForcePayOrder", // 原单补收；复用充值或订阅发放，提交后失效 Users/Keys。
	"GenerateCodes",
	"GetAccount",
	// GetAccountConditions 是账号级条件投影的只读面（spec probe-conditions
	// §4.2/§5.3）：不落库、不推进配置/身份代际——刷新（refreshProbeConditions）
	// 是**未导出**的，因此「聚合只能在 service 内部触发」这一点也由本表间接钉住
	// （导出名 RefreshAccountConditions 会落进 allowedRepositoryAccountWrites，
	// 削弱「只有收口动词能写账号面」的门禁）。
	"GetAccountConditions",
	"GetAccountExt",
	"GetAccountGroups",
	// GetAccountHealth 是调度器健康视图的只读投影（spec 2026-11-14 §3.2）：
	// 不落库、不推进配置/身份代际——登记为读面。
	"GetAccountHealth",
	"GetAccountInflight", // 仅给已授权的当页视图投影计数，不改账号或共享观测。
	"GetAdminOrder",      // raw 管理详情与人工收款静态资格，只读。
	"GetBalanceWarningThreshold",
	"GetCode",
	"GetCodeUses",
	"GetGroup",
	"GetGroupAssignments",
	"GetGroupPriceOverride",
	"GetKey",
	"GetOrder",
	"GetOrganization",
	"GetPaymentAccount",
	"GetPaymentAccountConfig",
	"GetPriceEntry",
	"GetProbeRule",
	"GetProxy",
	"GetSettings",
	"GetTemplate",
	"GetTemplateExt",
	"GetUser",
	"GetUserGroups",
	"GetUserMe",
	"GroupMultiplierOverrides",
	"ImportCodexOAuthAccounts",
	"ImportCodexPATAccounts",
	"ImportProxies",
	"ListAccountViews",
	"ListAccounts",
	"ListAdminKeys",
	"ListCodes",
	"ListGroupPriceOverrides",
	"ListGroups",
	"ListGroupsForUser",
	"ListKeys",
	"ListMailTemplates",
	"ListManagementKeys",
	"ListMyRedemptions",
	"ListOrders",
	"ListOrganizations",
	"ListPaymentAccounts",
	// ListPaymentProviders 是协议元数据的只读投影（§18-2：不查 DB、不回配置值），
	// 与 ListPaymentAccounts 同属读面。
	"ListPaymentProviders",
	"ListPriceEntries",
	"ListPriceVariants",
	"ListProbeRuleGrid",
	"ListProbeRuleStates",
	"ListProbeRules",
	"ListProxies",
	"ListRules",
	"ListTempBalances",
	"ListTemplates",
	"ListUserBalanceLogs",
	"ListUserTempBalances",
	"ListUsers",
	"LoginUser",
	"MailConfig",
	"OrderPayURL",
	"Overview",
	"PatchAccount",
	"PatchOrganization",
	// PaymentEnabled 是部署特性开关的只读投影（console 据此隐藏支付页），
	// 由 feat(api): expose deployment feature flags to the console 有意引入。
	"PaymentEnabled",
	"PaymentMethods",
	"PaymentProvider",
	"PortalBaseURL",
	// PrecheckPricesForGroup 与 ResolvePricesForGroup 同属售价读面：只读定价快照，
	// 仅返回可计价性，不落库、不推进任何代际。
	"PrecheckPricesForGroup",
	// PriceDisplaysByGroup 是用户面目录的组感知展示投影（spec group-price-override
	// §5.4/§10.1）：只读定价快照 + 复用 domain 解析核，不落库、不推进任何代际——
	// 登记为读面（P4 取代 PriceDisplayForModels）。
	"PriceDisplaysByGroup",
	"PriceModels",
	"PriceSourceURL",
	"PriceSyncCron",
	"ProbeAccount",
	// ProbeAccountRaw 是**同一前处理的并列出口**（probeAccountWith 的 exec 分叉）：
	// 只返回原文，不落库/不计费/不推进代际——与 ProbeAccount 同属只读诊断面。
	// ProbeAccountForRule 是规则巡检的探测入口（spec-probe-rules §2.1b）：
	// 与 ProbeAccount 同一份前处理，多两道进程内准入（字节预算 + 账号单飞），
	// 忙时返回 errProbeSkipBudget/Flight 而**不是** probe busy 结论。只读诊断面，不落库、
	// 不计费、不推进代际。
	"ProbeAccountForRule",
	"ProbeAccountRaw",
	"ProbePaymentAccount",
	"ProbeProxy",
	"QueryAttemptChain",
	"QueryEntityTrend",
	"QueryErrLogs",
	"QueryRoutingFlow",
	"QueryRoutingFrontier",
	"QueryRoutingPlan",
	"QueryRoutingRetry",
	"QueryStatsTTFT",
	"QueryStatsTop",
	"QueryStatsTrend",
	"QueryUsages",
	"RecordNotifyFailure",
	"RecoverAccount",
	"Redeem",
	"RegisterUser",
	"RegisterUserWithCode",
	"ReloadPricingAndNotifyCompiler",
	"ReloadPricingCtx",
	"ReloadSettings",
	"RenderTemplate",
	"ReplaceGroupPriceOverride",
	"ReplaceOrgGroupAssignments",
	"ReplaceOrgMembers",
	"ReplacePriceVariants",
	"ResetPassword",
	"ResolveChannel",
	"ResolveOrder",
	"ResolvePrices",
	// ResolvePricesForGroup 是售价面组感知解析入口（spec group-price-override
	// §5.3/§7.3）：只读定价快照（0 DB/0 锁/0 分配），不落库、不推进任何代际——
	// 与 ResolvePrices 同属读面。成本面调用方仍只用 ResolvePrices。
	"ResolvePricesForGroup",
	"ResolvedPricesByModel",
	"RotateKey",
	"RouteModels",
	"RoutingPlanExplanation",
	"RunProbeRuleOnce",
	"SendForgotPasswordCode",
	"SendMailChannelTest",
	"SendRegisterCode",
	"ServiceTierPolicy",
	"SetGroupAssignments",
	"SetUserGroups",
	"SoftDeletePaymentAccount",
	"StartDeviceLogin",
	"StartSIWCLogin",
	"StatsCapabilities",
	"SupplierChunks",
	"SupplierEarnings",
	"SupplierOverview",
	"SupplierSettlements",
	"SyncOrder",
	"UpdateAccountsBatch",
	"UpdateBalanceWarningThreshold",
	"UpdateGroup",
	"UpdateGroupsBatch",
	"UpdateKey",
	"UpdateMailTemplate",
	"UpdateManagementKey",
	"UpdatePaymentAccount",
	"UpdateProbeRule",
	"UpdateProxy",
	"UpdateRule",
	"UpdateSetting",
	"UpdateTemplate",
	"UpdateTemplatesBatch",
	"UpdateUser",
	"UpsertAccountExt",
	"UpsertPaymentChannel",
	"UpsertPriceEntry",
	"UpsertTemplateExt",
	"UserEmails",
	"UserStats",
	"UserStatsTTFT",
	// 组织资金面（spec 2026-12-12-org-shared-balance P3）：钱包 credit/debit/
	// write_off 原语、钱包/台账读、成员开关/额度、额度重置。它们写的是组织钱包与
	// 成员资金列（不是账号配置），不推进账号配置/身份代际。
	"CreditOrgWallet",
	"DebitOrgWallet",
	"GetOrgWallet",
	"ListOrgLedger",
	"ResetOrgMemberBudget",
	"UpdateOrgMemberFunds",
	"WriteOffOrgWallet",
	// 组织 owner 面（spec 2026-12-12-org-shared-balance §9.2 P4）：邀请生命周期、
	// 转账、成员软删/资金面/额度重置、组织改名与 owner 读面。写的是组织钱包/
	// org_members/org_invites/org_audit_log（不是账号配置，不推进账号配置/身份代际）。
	"AcceptInvitation",
	"CreateOrgInvite",
	"DeclineInvitation",
	"GetMyOrgMembership",
	// S2 成员自退（org-member-selfservice）：写的是 org_members.status + org_audit_log
	// （action=member_leave），不推进账号配置/身份代际——与 RemoveOrgMemberByOwner 同族。
	"LeaveMyOrganization",
	"GetOrgOwnerSummary",
	"ListMyInvitations",
	"ListOrgInvites",
	"ListOrgRoster",
	"ListOrgTransfers",
	// org-admin-completeness S3：owner 审计读面（只读 org_audit_log，不写任何表）。
	"ListOrgAudit",
	"PatchOwnerOrganization",
	"RemoveOrgMemberByOwner",
	"ResetOrgMemberBudgetByOwner",
	"ResendOrgInvite",
	"RevokeOrgInvite",
	"TransferOrgFunds",
	"UpdateOrgMemberFundsByOwner",
	// 组织报表读面（spec 2026-12-12-org-shared-balance §9.2 / §12-P5，P5）：对账
	// （R4 恒等式）与用量（聚合桶读面，K15）。**纯只读**——不写任何 org 表、不推进
	// 账号配置/身份代际；方法面登记在此是为了让未来任何新增写面方法仍必须有意改表。
	"GetMyOrgReconciliation",
	"GetMyOrgUsageReport",
	// owner 版 by-group（P5 G1：spec §9.2 owner 行；与 admin 同一 service 内核）：
	// 只读聚合桶、组织 id 来自 OrgScope，不写任何 org 表。
	"GetMyOrgUsageByGroupReport",
	"GetOrgReconciliation",
	"GetOrgUsageByGroupReport",
	"GetOrgUsageReport",
	// 用户自己的 key 用量（P5，/api/user/stats/keys）：key 集合由后端用当前用户
	// 名下的 key 收死；只读聚合桶（entity_type='key'）。
	"UserKeyUsage",
	// 订阅制（任务 spec `subscription-service` D2a）：计划 CRUD + 订阅管理面六个写面
	// + 用户面读/下单/自动续费开关。它们写的是 subscription_plans / subscriptions /
	// subscription_cycles / subscription_events 与 orders / temp_balances / users.balance
	// （升级的实收），**不**推进账号配置或身份代际。
	//
	// 命名与 spec §1 的端点一一对应：
	//   - 计划：Create/Update/Delete/Get/ListSubscriptionPlan(s)；
	//   - 管理面订阅：CreateSubscription（后台开通）、GrantSubscriptionCycle（补发）、
	//     PatchSubscriptionTerms（改条款）、PatchSubscriptionCycle（改本期）、
	//     RevokeSubscription（吊销/立即终止，D2b 的 /cancel 与 /revoke 同一实现）、
	//     ChangeSubscription（仅升级）；
	//   - 用户面：ListUserSubscriptions / GetUserActiveSubscription /
	//     CheckoutSubscription / SetSubscriptionAutoRenew / SubscriptionEnabled。
	//
	// `ListAvailableSubscriptionPlans` 与 `ListSubscriptionPlans` 分成两个方法而不是
	// 一个 `admin bool` 参数：可售过滤必须由 service 收口（让 handler 传
	// `IncludeDeleted=true` 就是越权读）。
	"ChangeSubscription",
	"CheckoutSubscription",
	"CreateSubscription",
	"CreateSubscriptionPlan",
	"DeleteSubscriptionPlan",
	"GetSubscription",
	"GetSubscriptionPage",
	"GetSubscriptionPlan",
	// GetSubscriptionReport 是订阅**运营报表**的唯一读入口（spec subscription-reports
	// §4.2）：纯只读（七段 SELECT，无写库路径），登记在此表是为了让方法面变更仍然
	// 「有意为之」——本切片新增的唯一导出方法。
	"GetSubscriptionReport",
	"GetUserActiveSubscription",
	"GrantSubscriptionCycle",
	"ListAvailableSubscriptionPlans",
	"ListSubscriptionPlans",
	"ListSubscriptions",
	"ListUserSubscriptions",
	"ListUserSubscriptionsPage",
	"PatchSubscriptionCycle",
	"PatchSubscriptionTerms",
	"RevokeSubscription",
	"SetSubscriptionAutoRenew",
	"SubscriptionEnabled",
	"UpdateSubscriptionPlan",
}

// allowedServiceAccountWrites 是 Service 上账号域写方法的显式允许集。
// 收口：CreateAccount、PatchAccount、UpdateAccountsBatch、UpsertAccountExt、
// 导入两动词。豁免：RecoverAccount（运行时失效恢复动词）。软删除两方法只写
// 删除标记。除此之外不得有其它推进配置或身份代际的写方法：配置中间层的三个
// 单字段 CAS 写点（启停、倍率、缓存域）若还存在，必落在此表之外，门必失败。
var allowedServiceAccountWrites = []string{
	"CompleteDeviceLogin",
	"CreateAccount",
	"CreatePaymentAccount",
	"DeleteAccount",
	"DeleteAccountsBatch",
	"ImportCodexOAuthAccounts",
	"ImportCodexPATAccounts",
	"PatchAccount",
	"RecoverAccount",
	"SoftDeletePaymentAccount",
	"UpdateAccountsBatch",
	"UpdatePaymentAccount",
	"UpsertAccountExt",
}

// servicePackageDir 返回被测包 internal/service 的源码目录。
func servicePackageDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok, "runtime.Caller must locate this test file")
	return filepath.Dir(file)
}

// parseServiceGoFiles 解析目录下全部非测试 Go 源文件（测试替身不计入写面）。
func parseServiceGoFiles(t *testing.T, dir string) []*ast.File {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(dir, "*.go"))
	require.NoError(t, err)
	require.NotEmpty(t, entries, "package directory must contain Go sources: %s", dir)
	fset := token.NewFileSet()
	var out []*ast.File
	for _, path := range entries {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, "parse %s", path)
		out = append(out, f)
	}
	require.NotEmpty(t, out, "package must contain non-test Go sources")
	return out
}

// serviceReceiverBaseName 取方法 receiver 的基类型名（*T 与 T 都归一为 T）。
func serviceReceiverBaseName(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	switch typ := fn.Recv.List[0].Type.(type) {
	case *ast.StarExpr:
		if id, ok := typ.X.(*ast.Ident); ok {
			return id.Name
		}
	case *ast.Ident:
		return typ.Name
	}
	return ""
}

// exportedServiceMethods 枚举指定 receiver 全部导出方法名（排序后返回）。
// 用语法枚举而不用反射：反射只能看到编译后的方法集，表达不了"方法名是不是写
// 动词"这类语义，也无法断言"不存在"。
func exportedServiceMethods(files []*ast.File, receiver string) []string {
	var out []string
	for _, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || serviceReceiverBaseName(fn) != receiver {
				continue
			}
			if fn.Name.IsExported() {
				out = append(out, fn.Name.Name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// isServiceAccountDomain 报告 Service 方法名是否属于账号域：方法名含
// Account、OAuth 或 PAT。账号域之外的写入（键、组、用户、模板等各有自己的
// 归属）不含这三者，不在此门内。模板侧的 UpsertTemplateExt 也不含这三者，
// 自然排除。
func isServiceAccountDomain(name string) bool {
	return name == "CompleteDeviceLogin" || strings.Contains(name, "Account") ||
		strings.Contains(name, "OAuth") ||
		strings.Contains(name, "PAT")
}

// isServiceAccountRead 报告账号域方法名是否为读或纯数据组装（Get、List、
// Find、Load 前缀，Usage 组装，或 Probe——探测是只读诊断观测：不落库、不计费、
// 不改账号状态，故不属于写面）。
func isServiceAccountRead(name string) bool {
	return strings.HasPrefix(name, "Get") ||
		strings.HasPrefix(name, "List") ||
		strings.HasPrefix(name, "Find") ||
		strings.HasPrefix(name, "Load") ||
		strings.HasPrefix(name, "Probe") ||
		strings.Contains(name, "Usage")
}

// TestServiceMethodSurface 钉住 Service 的方法面：枚举结果必须与显式允许集
// 完全一致，新增写方法必须有意改表。
func TestServiceMethodSurface(t *testing.T) {
	files := parseServiceGoFiles(t, servicePackageDir(t))
	// 比较**排序后的副本**：表里允许夹注释（分组理由必须就近），而实际枚举按名排序。
	// 集合语义不变（新增/删除/改名任何导出方法都仍然红），只是不再要求表本身有序。
	allowed := append([]string(nil), allowedServiceMethods...)
	sort.Strings(allowed)
	require.Equal(t, allowed, exportedServiceMethods(files, "Service"),
		"Service method surface changed: register the new method deliberately or remove it")
}

// TestServiceAccountWriteSurface 钉住 Service 层的账号写面：账号域写方法子集
// 必须与显式表一致。除收口与豁免动词外不得有其它会推进配置或身份代际的写
// 方法：没有活调用者的配置中间层写点若还存在，必落在此表之外，门必失败。
func TestServiceAccountWriteSurface(t *testing.T) {
	files := parseServiceGoFiles(t, servicePackageDir(t))
	var writes []string
	for _, name := range exportedServiceMethods(files, "Service") {
		if isServiceAccountDomain(name) && !isServiceAccountRead(name) {
			writes = append(writes, name)
		}
	}
	sort.Strings(writes)
	require.Equal(t, allowedServiceAccountWrites, writes,
		"Service account writes changed: only the funnel and the exempt runtime verbs may advance account generations")
}
