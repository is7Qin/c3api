// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/repository/repotest"
	"github.com/is7qin/c3api/internal/service"
)

// fakeStore 以值语义模拟真实仓库（ent 每次返回新对象、无指针别名）：
// Create/Get/Update 均返回副本，存库条目一经写入不再被外部指针修改。
// 若直接存/返回调用方指针，原地修改会透过别名污染测试持有的旧引用
// （评审发现：测试必然失败或退化为恒真断言）。
// 实现 service.Store 接口，供 handler 测试使用。
type fakeStore struct {
	mu sync.Mutex
	// 组织政策轴子面（P1；字段与方法见 fakestore_org_test.go）。
	fakeStoreOrgs
	// 订阅制子面（spec `subscription-service` D2a；方法与夹具见文件末尾）。
	fakeSubState
	// 探测规则子面（spec probe-conditions；方法见 fakestore_probe_rule_test.go）。
	probeRules       []domain.ProbeRule
	probeRulesByID   map[int64]domain.ProbeRule
	probeRuleCorrupt map[int64]bool // 库内 targets 脏值（读面返回 targets={} + corrupt）
	// probeRuleLabelsCorrupt 是库内 labels 脏值：读面返回 labels={} + labels_corrupt。
	// 与 targets 的脏值位**互相独立**（spec §4.2：两件事的成因与处置都不同）。
	probeRuleLabelsCorrupt map[int64]bool
	probeRuleCreated       *domain.ProbeRule
	probeRuleCreateErr     error
	probeRuleDeleted       int64
	probeRuleStates        []domain.ProbeRuleState
	// probeRuleStateQueries 记录每次 ListProbeRuleStates 收到的 query（handler 层
	// 「query 参数有没有被丢掉」的唯一断言面；见 fakestore_probe_rule_test.go）。
	probeRuleStateQueries []repository.ProbeRuleStateQuery
	probeRuleDue          []repository.DueRow
	probeRuleSavedStates  []domain.ProbeRuleState
	probeRuleAdvanced     [][]repository.AdvanceDue
	// probeTargetMatches 是 CountProbeTargetMatches 的注入返回（缺省全部命中 1）；
	// probeTargetMatchQueries 记录每次调用收到的选择器（「整页一次往返」的断言面）。
	probeTargetMatches      map[repository.ProbeTargetRef]int64
	probeTargetMatchQueries []domain.ProbeTargets
	// probeAccountConditions 是 ListAccountConditions 的返回（GET /accounts/{id}/conditions）。
	probeAccountConditions    []domain.AccountCondition
	probeAccountConditionsErr error
	probeAccountConditionsIDs []int64
	// probeLabels 是 labels 现算判据（AccountConditionLabels）的返回：
	// 求值本身是仓储 SQL/domain 的事实，handler 面只验它被原样搬进响应的 `labels`。
	probeLabels            map[string]string
	probeLabelsErr         error
	probeConditionLabelIDs []int64
	tpls                   map[int64]*domain.Template
	accs                   map[int64]*domain.Account
	groups                 map[int64]*domain.Group
	accGroups              map[int64][]int64 // accountID → groupIDs（账号侧绑定，Set/GetAccountGroups）
	// proxies 出口代理条目（spec-proxy-pool M1b）：软删只置 deletedAt，读面过滤。
	proxies map[int64]*fakeProxyRow
	// proxyCreateErr/proxyUpdateErr 注入代理写面的仓储错误：owner 内唯一索引冲突的
	// **语义**归仓储（TestPGProxyNameUnique），handler 只验证「仓储说冲突 ⇒ 409」。
	proxyCreateErr error
	proxyUpdateErr error
	keys           map[int64]*domain.Key
	mgmtKeys       map[int64]*domain.ManagementKey // 管理 API key（mk-，spec 2026-10-09）
	users          map[int64]*domain.User
	settings       map[string]*domain.Setting
	rules          map[int64]domain.Rule
	logs           []*domain.UsageLog
	stats          []*domain.StatBucket
	entityStats    []*domain.EntityStatBucket
	// orgGroupHourly 组织×分组×小时桶（P5 usage_org_group_hourly 的替身；方法与形态
	// 见 fakestore_org_owner_test.go，桶事实复用 entityStats 的 'org'/'key' 轴）。
	orgGroupHourly []*domain.OrgGroupHourlyBucket
	// lastTrendZone/lastEntityTrendZone/lastSummaryZone/lastDaysZone 统计读族
	// 最近一次收到的请求时区（request-tz 透传断言面；fake 分组模拟恒 UTC，
	// cube/raw 路由与时区桶界真实性由 repository PG 测试钉）。
	lastTrendZone       *time.Location
	lastEntityTrendZone *time.Location
	lastSummaryZone     *time.Location
	lastDaysZone        *time.Location
	assign              map[int64][]int64 // groupID → 授予 user_id 列表（group_assignments 模拟）
	assignMult          map[[2]int64]*int // (groupID, userID) → 专属价格倍率（nil = 未设置； 按组）
	codes               map[int64]*domain.RedemptionCode
	uses                map[int64]*domain.RedemptionUse
	temps               []*fakeTempRow // 临时额度行（domain 无 TempBalance 类型，标量参数即全字段）
	// orders 支付订单（spec 支付网关 §4-1；key = id）：值语义拷贝。
	orders       map[int64]*domain.Order
	orderActions repotest.OrderActions
	// paymentAccounts / paymentChannels 支付账户与渠道（spec 支付网关 v2 §3-1/§3-2）。
	// 账户按 key 索引（回调路径即 key），渠道按 account_id + pay_type 唯一。
	paymentAccounts map[string]*domain.PaymentAccount
	paymentChannels map[int64]map[string]*domain.PaymentChannel
	// orderErrs 依次注入 LockOrderByOutTradeNo 的失败（FIFO，指针共享给 fakeTx）；
	// markPaidErr 注入 MarkOrderPaid 失败（与 service 包 fake 同形）。
	orderErrs   *errQueue
	markPaidErr error
	// pricings 模型价格（key = model，一行 = 最终生效价；manual > litellm 优先级
	// 语义与真实仓库一致）。
	pricings map[string]*domain.PriceEntry
	// imagePrices 图片生成价格（双线；同 pricings 优先级语义）。
	imagePrices map[string]*domain.PriceEntry
	// functionPrices 按单元计费功能类价格（价格表三件套；同 pricings 优先级语义）。
	functionPrices map[string]*domain.PriceEntry
	priceEntries   map[string]*domain.PriceEntry
	priceVariants  map[string][]*domain.PriceVariant
	// groupPriceOverrides 分组级价格覆盖（spec group-price-override §7.1）：key =
	// groupID → model；装载第三路/读面 fake（handler 侧只需 PricingStore 读方法）。
	groupPriceOverrides map[int64]map[string]*domain.GroupPriceOverride
	// groupPriceStoreErr 注入覆盖读面普通存储错误（500 透传契约用例：未命中哨兵
	// 的错误必须 500 "internal error"，不泄露内部细节）。
	groupPriceStoreErr error
	// priceEntryErr 注入 GetPriceEntry 普通错误（PUT 的 ④ 基底读取失败 → 500）。
	priceEntryErr error
	// tplExts/accExts 模板/账号类型化扩展（key = 父 id，镜像仓库 1:1 唯一索引）。
	tplExts        map[int64]*domain.TemplateExt
	accExts        map[int64]*domain.AccountExt
	emailTemplates map[string]*domain.EmailTemplate
	emailCodes     map[string]*domain.EmailCode
	nextID         int64
	// lastPatch 记录最近一次 UpdateAccountsBatch 收到的 patch（
	// 断言 handler 的 group_ids nil/[] 映射是否真正传到了 repo 层）。
	lastPatch repository.AccountPatch
	// listQueries 记录每次 ListAccounts 收到的查询（spec 2026-11-17：group_id
	// 三态入参断言用）。**追加**而非只留最后一次——同一用例会连打「缺席 / 0 / 7」
	// 三次，只看最后一次就分不清哪一次丢了态。
	listQueries []repository.ListQuery
	// aggIDs/aggFrom/aggTo 记录最近一次 ScanUsageAgg 收参（缺省时间注入断言用）。
	aggIDs  []int64
	aggFrom time.Time
	aggTo   time.Time
	// accExtErr 注入 GetAccountExt 非 ErrNotFound 故障（per-account；store
	// 故障隔离断言用——对齐 service 侧 fakeStore 同名字段）。
	accExtErr map[int64]error
	// balanceLogs 余额变动记录行（/api/admin/users/{id}/balance-logs 分页断言用）。
	balanceLogs []*domain.BalanceLog
	// supplierAdmin 管理面结算审批替身（spec 2026-10-09 §6.3/§6.5）；nil = 未启用。
	supplierAdmin *fakeSupplierAdminStore
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		tpls: make(map[int64]*domain.Template), accs: make(map[int64]*domain.Account),
		groups: make(map[int64]*domain.Group), accGroups: make(map[int64][]int64),
		proxies: make(map[int64]*fakeProxyRow),
		keys:    make(map[int64]*domain.Key), mgmtKeys: make(map[int64]*domain.ManagementKey), users: make(map[int64]*domain.User),
		settings: make(map[string]*domain.Setting), rules: make(map[int64]domain.Rule),
		assign: make(map[int64][]int64), assignMult: make(map[[2]int64]*int),
		codes:  make(map[int64]*domain.RedemptionCode),
		uses:   make(map[int64]*domain.RedemptionUse),
		orders: make(map[int64]*domain.Order), pricings: make(map[string]*domain.PriceEntry),
		paymentAccounts:     make(map[string]*domain.PaymentAccount),
		paymentChannels:     make(map[int64]map[string]*domain.PaymentChannel),
		imagePrices:         make(map[string]*domain.PriceEntry),
		functionPrices:      make(map[string]*domain.PriceEntry),
		priceEntries:        make(map[string]*domain.PriceEntry),
		priceVariants:       make(map[string][]*domain.PriceVariant),
		groupPriceOverrides: make(map[int64]map[string]*domain.GroupPriceOverride),
		tplExts:             make(map[int64]*domain.TemplateExt), accExts: make(map[int64]*domain.AccountExt),
		emailTemplates: make(map[string]*domain.EmailTemplate),
		emailCodes:     make(map[string]*domain.EmailCode),
		accExtErr:      make(map[int64]error),
		nextID:         1,
		fakeSubState:   newFakeSubState(),
	}
}

// DeleteKeysByGroup 满足 KeyStore（组删除前置清理；返回被删明文列表）。
// 镜像真实 repo 原子 SQL 语义：只软删未删 key（deleted_at IS NULL）并返回其
// 明文；已软删 key 不动（其明文此前已从 Auth 移除）。
func (f *fakeStore) DeleteKeysByGroup(ctx context.Context, groupID int64) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var raws []string
	for _, k := range f.keys {
		if k.GroupID == groupID && k.DeletedAt == nil {
			now := time.Now()
			k.DeletedAt = &now
			raws = append(raws, k.KeyRaw)
		}
	}
	return raws, nil
}

var _ service.Store = (*fakeStore)(nil)

// missingErr 模拟真实 repo 单资源缺 id 错误（与批量 fake 同格式：
// repository.ErrNotFound 包装，service mapRepoErr 据此映射 404 含 id）。
func missingErr(id int64) error {
	return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
}

func (f *fakeStore) CreateTemplate(ctx context.Context, t *domain.Template) (*domain.Template, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t.CredentialType.IsCodex() && t.BaseURL != "" {
		return nil, repository.ErrInvalidInput
	}
	if err := f.templateNameConflictLocked(0, t.Name); err != nil {
		return nil, err
	}
	t.ID = f.nextID
	f.nextID++
	c := *t
	f.tpls[t.ID] = &c
	return t, nil
}

func (f *fakeStore) GetTemplate(ctx context.Context, id int64) (*domain.Template, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tpls[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *t
	return &c, nil
}

// GetTemplatesByIDs 批量取模板（镜像真实 repo：id IN；缺失 id 不报错——
// 数量 < 请求数由调用方对比）。
func (f *fakeStore) GetTemplatesByIDs(ctx context.Context, ids []int64) ([]*domain.Template, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Template, 0, len(ids))
	for _, id := range ids {
		if t, ok := f.tpls[id]; ok {
			c := *t
			out = append(out, &c)
		}
	}
	return out, nil
}

func (f *fakeStore) ListTemplates(ctx context.Context, q repository.ListQuery) ([]*domain.Template, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Template, 0, len(f.tpls))
	for _, t := range f.tpls {
		c := *t
		out = append(out, &c)
	}
	return paginate(out, q), int64(len(out)), nil
}

func (f *fakeStore) UpdateTemplate(ctx context.Context, t *domain.Template) (*domain.Template, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tpls[t.ID]; !ok {
		return nil, missingErr(t.ID)
	}
	if t.CredentialType.IsCodex() {
		if t.BaseURL != "" {
			return nil, repository.ErrInvalidInput
		}
		for _, account := range f.accs {
			if account.TemplateID == t.ID && account.BaseURL != nil && *account.BaseURL != "" {
				return nil, repository.ErrInvalidInput
			}
		}
	}
	if err := f.templateNameConflictLocked(t.ID, t.Name); err != nil {
		return nil, err
	}
	c := *t
	f.tpls[t.ID] = &c
	return &c, nil
}

func (f *fakeStore) DeleteTemplate(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tpls[id]; !ok {
		return missingErr(id)
	}
	delete(f.tpls, id)
	return nil
}

// intPtr 整数指针（存在性字段的写入意图：nil 与 0 必须可区分）。
//
//go:fix inline
func intPtr(v int) *int { return new(v) }

func (f *fakeStore) CreateAccount(ctx context.Context, a *domain.Account) (*domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tpl, ok := f.tpls[a.TemplateID]
	if !ok {
		return nil, missingErr(a.TemplateID)
	}
	if tpl.CredentialType.IsCodex() && a.BaseURL != nil && *a.BaseURL != "" {
		return nil, repository.ErrInvalidInput
	}
	a.ID = f.nextID
	f.nextID++
	c := *a
	f.accs[a.ID] = &c
	return a, nil
}

func (f *fakeStore) GetAccount(ctx context.Context, id int64) (*domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accountView(ctx, id)
}

func fakeLiveAccount(ctx context.Context, a *domain.Account) bool {
	return a != nil && a.DeletedAt == nil && domain.AccountScopeFrom(ctx).MatchesOwner(a.SupplierUserID)
}

func (f *fakeStore) accountView(ctx context.Context, id int64) (*domain.Account, error) {
	a, ok := f.accs[id]
	if !ok || !domain.AccountScopeFrom(ctx).MatchesOwner(a.SupplierUserID) {
		return nil, missingErr(id)
	}
	// 读面**副本**：真实仓库的 expandProxies 只装配读面对象、不落库。`Proxy` 不再由
	// 本层推导（C2/S8）——它是仓储按调用方 scope 裁好的输入，替身原样带出即可。
	c := *a
	if c.DeletedAt != nil {
		c.UpstreamKey, c.Ext = "", nil
		_ = c.SetProxyIDs(nil)
	}
	return &c, nil
}

// GetAccountWithTemplate 探测组装面镜像：账号 + 模板 + 已按 ctx scope 展开的
// Proxy。越域/缺失 ⇒ repository.ErrNotFound（供应商面 404，不泄漏存在性）。
func (f *fakeStore) GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, err := f.accountView(ctx, id)
	if err != nil {
		return nil, err
	}
	if tpl, ok := f.tpls[c.TemplateID]; ok {
		tc := *tpl
		c.Template = &tc
	}
	return c, nil
}

func (f *fakeStore) ListAccounts(ctx context.Context, q repository.ListQuery) ([]*domain.Account, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listQueries = append(f.listQueries, q)
	out := make([]*domain.Account, 0, len(f.accs))
	for _, a := range f.accs {
		// enabled 三态过滤（镜像真实 repo 谓词：nil = 不过滤）。
		if q.Enabled != nil && a.Enabled != *q.Enabled {
			continue
		}
		c := *a // 读面副本（同 GetAccount）
		out = append(out, &c)
	}
	return paginate(out, q), int64(len(out)), nil
}

func (f *fakeStore) FailAccountCAS(ctx context.Context, id int64, expectedRevision, expectedFailureEpoch int64, source string, failedAt time.Time, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.accs[id]
	if !ok {
		return missingErr(id)
	}
	// 与生产同语义：guard 身份代际 K，被推进的是配置代际 C（相对自增）。
	// 以 C 为 guard、把 expected 绝对写回 C 会让夹具在 C != K 时掩盖真实缺陷。
	if !fakeLiveAccount(ctx, cur) || cur.IdentityRevision != expectedRevision {
		return fmt.Errorf("%w: id=%d expected identity revision %d stale", repository.ErrStaleIdentityRevision, id, expectedRevision)
	}
	// 与生产同语义：已失效 → 幂等 no-op（不推 C、不二次改写失败字段）。
	if cur.FailedAt != nil {
		return nil
	}
	cur.FailedAt = &failedAt
	cur.FailureSource = &source
	if reason != "" {
		cur.LastError = &reason
	}
	cur.LifecycleRevision++
	return nil
}

func (f *fakeStore) RecoverAccountCAS(ctx context.Context, id int64, expectedRevision int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.accs[id]
	if !fakeLiveAccount(ctx, cur) {
		return missingErr(id)
	}
	if cur.LifecycleRevision != expectedRevision {
		return fmt.Errorf("%w: id=%d expected revision %d stale", repository.ErrConflict, id, expectedRevision)
	}
	cur.FailedAt = nil
	cur.LastError = nil
	cur.FailureSource = nil
	cur.LifecycleRevision = expectedRevision + 1
	return nil
}

func fakeTermination(b repotest.Binding, tpl int64) repository.AccountTermination {
	return repository.AccountTermination{BindingVersion: repository.BindingVersion(b.BindingVersion), TemplateID: tpl,
		CredentialType: b.CredentialType, Enabled: b.Enabled, Failed: b.Failed, FailureSource: b.FailureSource}
}

func (f *fakeStore) ListAccountResources(context.Context, []int64) (map[int64]repository.AccountResource, error) {
	// Only PG fixtures support the cross-table, scoped page read.
	return nil, repository.ErrNotFound
}

func (f *fakeStore) ReadAccountTerminations(ctx context.Context, ids []int64) ([]repository.AccountTermination, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.ReadTerminations(ctx, f.accs, f.accExts, ids, fakeTermination)
}

func (t *fakeTx) TerminateAccounts(ctx context.Context, rows []repository.AccountTermination, _ map[domain.DeletionQuotaKey]bool) error {
	return repotest.TerminateAccounts(ctx, repotest.BindingTx{Accounts: t.accs, Exts: t.accExts, Membership: t.accGroups}, rows,
		func(a repository.AccountTermination) int64 { return a.AccountID }, fakeTermination)
}

func (f *fakeStore) CreateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.groupNameConflictLocked(0, g.Name); err != nil {
		return nil, err
	}
	g.ID = f.nextID
	f.nextID++
	c := *g
	f.groups[g.ID] = &c
	return g, nil
}

func (f *fakeStore) GetGroup(ctx context.Context, id int64) (*domain.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.groups[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *g
	return &c, nil
}

func (f *fakeStore) ListGroups(ctx context.Context, q repository.ListQuery) ([]*domain.Group, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Group, 0, len(f.groups))
	for _, g := range f.groups {
		if g.DeletedAt != nil {
			continue // 软删过滤（真实 repo 同谓词）
		}
		c := *g
		out = append(out, &c)
	}
	return paginate(out, q), int64(len(out)), nil
}

func (f *fakeStore) UpdateGroup(ctx context.Context, g *domain.Group) (*domain.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.groupNameConflictLocked(g.ID, g.Name); err != nil {
		return nil, err
	}
	c := *g
	f.groups[g.ID] = &c
	return &c, nil
}

// DeleteGroup 软删语义（镜像真实 repo：行保留 + deleted_at 置值；GET 单个仍
// 可查已删项，列表过滤由 ListGroups 做）。
func (f *fakeStore) DeleteGroup(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.groups[id]
	if !ok {
		return missingErr(id)
	}
	now := time.Now()
	g.DeletedAt = &now
	return nil
}

func (f *fakeStore) SetAccountGroups(ctx context.Context, accountID int64, groupIDs []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !fakeLiveAccount(ctx, f.accs[accountID]) {
		return missingErr(accountID)
	}
	f.accGroups[accountID] = slices.Clone(groupIDs)
	return nil
}

func (f *fakeStore) GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !fakeLiveAccount(ctx, f.accs[accountID]) {
		return []int64{}, nil
	}
	return append([]int64{}, f.accGroups[accountID]...), nil
}

// LoadGroupAccounts 单组账号（删组校验用；镜像真实 repo：已删账号过滤）。
func (f *fakeStore) LoadGroupAccounts(ctx context.Context, groupID int64) ([]*domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Account
	for id, gids := range f.accGroups {
		if !slices.Contains(gids, groupID) {
			continue
		}
		a, ok := f.accs[id]
		if !ok || a.DeletedAt != nil {
			continue
		}
		c := *a
		out = append(out, &c)
	}
	return out, nil
}

// --- 模板/账号类型化扩展（TemplateExtStore / AccountExtStore） ---

// UpsertTemplateExt 守卫写镜像（真实 repo 同语义：事务内读旧值 → decide → 全列
// 替换含 NULL 清空）。「读旧值 → 判定 → 写」**在同一把 mutex 内**完成；decide
// 的返回值原样上抛（**不包装**），拒绝 ⇒ 不落任何改动，nil ⇒ panic（同真仓库）。
func (f *fakeStore) UpsertTemplateExt(ctx context.Context, e *domain.TemplateExt, decide repository.TemplateExtDecide) (*domain.TemplateExt, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var old *domain.TemplateExt
	if prev, ok := f.tplExts[e.TemplateID]; ok {
		cp := *prev
		old = &cp
	}
	if decide == nil {
		// 与真仓库同语义（spec v4.26）：nil decide 是"把判定关掉"，属编程错误，
		// 不得静默放行。
		panic("repository: template ext guard write requires a non-nil decide callback")
	}
	down, err := decide(old)
	if err != nil {
		// 判定拒绝 ⇒ 不落任何改动（真仓库的事务回滚在 fake 上等价于"什么都不写"）。
		return nil, false, err
	}
	c := *e
	f.tplExts[e.TemplateID] = &c
	return &c, down, nil
}

func (f *fakeStore) GetTemplateExt(ctx context.Context, templateID int64) (*domain.TemplateExt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.tplExts[templateID]
	if !ok {
		return nil, fmt.Errorf("%w: template_id=%d missing", repository.ErrNotFound, templateID)
	}
	c := *e
	return &c, nil
}

func (f *fakeStore) UpsertAccountExt(ctx context.Context, e *domain.AccountExt) (*domain.AccountExt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !fakeLiveAccount(ctx, f.accs[e.AccountID]) {
		return nil, missingErr(e.AccountID)
	}
	c := *e
	f.accExts[e.AccountID] = &c
	return &c, nil
}

// TryInsertAccountExt 先写者胜空插入（镜像真实 repo ON CONFLICT DO NOTHING
// 语义：已存在 → 跳过不覆盖返回 false；缺失 → 插入返回 true）。
func (f *fakeStore) TryInsertAccountExt(ctx context.Context, e *domain.AccountExt) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !fakeLiveAccount(ctx, f.accs[e.AccountID]) {
		return false, missingErr(e.AccountID)
	}
	if _, ok := f.accExts[e.AccountID]; ok {
		return false, nil
	}
	c := *e
	f.accExts[e.AccountID] = &c
	return true, nil
}

func (f *fakeStore) GetAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.accExtErr[accountID]; ok {
		return nil, err
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	c := *e
	return &c, nil
}

// GetOwnedAccountExt 作用域内 ext 单读镜像：两面均要求父行存活；
// 供应商面（scope.Set）⇒ 归属不符一律 ErrNotFound（与真实 repo 的 owner 谓词同语义）。
func (f *fakeStore) GetOwnedAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.accExtErr[accountID]; ok {
		return nil, err
	}
	a := f.accs[accountID]
	if !fakeLiveAccount(ctx, a) {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	c := *e
	return &c, nil
}

// GetOwnedAccountCredential 额度面凭据投影镜像：真实 repo 用**一条** JOIN SQL 同时
// 取凭据列与父行 K；fake 在同一临界区内读两份 map，等价于同一个快照。
func (f *fakeStore) GetOwnedAccountCredential(ctx context.Context, accountID int64) (*domain.AccountCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.accExtErr[accountID]; ok {
		return nil, err
	}
	a := f.accs[accountID]
	if !fakeLiveAccount(ctx, a) {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	c := *e
	cred := domain.CredentialFromExt(&c)
	cred.IdentityRevision = a.IdentityRevision
	return &cred, nil
}

// FindMissingOwnedAccountID ids 中第一个越出当前作用域的 id 镜像（作用域未设 ⇒ 恒 false）。
func (f *fakeStore) FindMissingOwnedAccountID(ctx context.Context, ids []int64) (int64, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	scope := domain.AccountScopeFrom(ctx)
	if !scope.Set {
		return 0, false, nil
	}
	for _, id := range ids {
		a, ok := f.accs[id]
		if !ok || !scope.MatchesOwner(a.SupplierUserID) {
			return id, true, nil
		}
	}
	return 0, false, nil
}

func (f *fakeStore) FindAccountExtByCodexKey(ctx context.Context, email, subject string, typ credential.Type) (*repository.AccountBinding, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := repotest.FindBinding(ctx, f.accs, f.accExts, email, subject, typ)
	if err != nil {
		return nil, err
	}
	return fakeBinding(b), nil
}

func fakeBinding(b repotest.Binding) *repository.AccountBinding {
	return &repository.AccountBinding{BindingVersion: repository.BindingVersion(b.BindingVersion), CredentialType: b.CredentialType,
		Name: b.Name, DeletedAt: b.DeletedAt, Enabled: b.Enabled, Failed: b.Failed, FailureSource: b.FailureSource}
}

// A missing creation group fails after the tentative transfer. Both the old
// binding and its membership must survive rollback in the handler's fixture.
func TestReentryBindingHandlerRollback(t *testing.T) {
	h, store, _, gid := codexImportTestAPI(t)
	add := func(group int64, value string) ImportResult {
		t.Helper()
		body := fmt.Sprintf(`{"template_id":2,"group_id":%d,"items":[{"codex_email":"old@example.com","codex_account_id":"old","codex_pat_key":%q}]}`, group, value)
		rec := doImport(t, h, http.MethodPost, "/api/admin/accounts/batch-import-codex-pat", body)
		require.Equal(t, 200, rec.Code)
		var out ImportResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	lookup := func() *repository.AccountBinding {
		t.Helper()
		b, err := store.FindAccountExtByCodexKey(t.Context(), "old@example.com", "old", credential.TypeCodexPAT)
		require.NoError(t, err)
		return b
	}
	require.Equal(t, 1, add(gid, "before").Imported)
	id := lookup().AccountID
	store.accs[id].DeletedAt = new(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	old := lookup()
	failed := add(gid+1, "after")
	require.Len(t, failed.Failed, 1)
	require.Zero(t, failed.Imported+failed.Updated)
	require.Equal(t, old, lookup())
	require.Equal(t, 1, len(store.accs))
	require.Equal(t, 1, len(store.accExts))
	require.True(t, *store.accExts[id].CodexPATKey == "before")
	require.Equal(t, []int64{gid}, store.accGroups[id])
	require.Equal(t, 1, add(gid, "after").Imported)
	fresh := lookup()
	require.NotEqual(t, id, fresh.AccountID)
	require.Equal(t, old.BindingID, fresh.BindingID)
	_, stillBound := store.accExts[id]
	require.False(t, stillBound)
	require.Empty(t, store.accGroups[id])
	require.Equal(t, []int64{gid}, store.accGroups[fresh.AccountID])
}

func (f *fakeStore) WithAccountTx(ctx context.Context, fn func(repository.TxStore) error) error {
	return f.WithTx(ctx, fn)
}

func (f *fakeStore) AdminUpsertAccountExtCAS(ctx context.Context, e *domain.AccountExt, expectedRevision int64) (*domain.AccountExt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	acc := f.accs[e.AccountID]
	if !fakeLiveAccount(ctx, acc) {
		return nil, missingErr(e.AccountID)
	}
	if acc.LifecycleRevision != expectedRevision {
		return nil, fmt.Errorf("%w: account_id=%d expected revision %d stale", repository.ErrConflict, e.AccountID, expectedRevision)
	}
	c := *e
	f.accExts[e.AccountID] = &c
	acc.LifecycleRevision = expectedRevision + 1
	cc := c
	return &cc, nil
}

// QueryUsages 模拟 repo 过滤（防假绿：完整过滤面与真实 repo
// QueryUsages 逐项一致——归属四元组/model/error_type/时间范围 + cursor 游标
// （id < cursor）+ ID 降序 + limit+1 探测；user_id > 0 强制过滤——
// /api/user/usage_logs 防越权测试依赖此语义）。去 Total（契约已移除）。
func (f *fakeStore) QueryUsages(ctx context.Context, q repository.UsageQuery) ([]*domain.UsageLog, error) {
	return f.queryLogs(logFilter{
		groupID: q.GroupID, accountID: q.AccountID, userID: q.UserID, keyID: q.KeyID,
		model: q.Model, format: q.Format, errorType: q.ErrorType,
		from: q.From, to: q.To, cursor: q.Cursor, limit: q.Limit,
	}), nil
}

// QueryErrLogs 模拟 repo 过滤（/err_logs：usage_logs 过滤面 + status_code 专属
// 列；user_id > 0 强制过滤——/api/user/err_logs 防越权测试依赖此语义）。
func (f *fakeStore) QueryErrLogs(ctx context.Context, q repository.ErrLogQuery) ([]*domain.UsageLog, error) {
	return f.queryLogs(logFilter{
		groupID: q.GroupID, accountID: q.AccountID, userID: q.UserID, keyID: q.KeyID,
		model: q.Model, format: q.Format, errorType: q.ErrorType, statusCode: q.StatusCode,
		from: q.From, to: q.To, cursor: q.Cursor, limit: q.Limit,
	}), nil
}

// ScanUsageAgg 模拟 repo 聚合（/api/admin/accounts/usage 查询面——与真实 SQL 同
// 语义：account_ids 过滤 + created_at 半开区间 [from, to)；SUM/COUNT 毫分原样
// 聚合；无记录账号无键）。aggFrom/aggTo/aggIDs 记录最近一次收参（缺省时间
// 注入断言用）。
func (f *fakeStore) ScanUsageAgg(ctx context.Context, accountIDs []int64, from, to time.Time) (map[int64]*domain.UsageAgg, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.aggIDs = append([]int64(nil), accountIDs...)
	f.aggFrom, f.aggTo = from, to
	inSet := make(map[int64]struct{}, len(accountIDs))
	for _, id := range accountIDs {
		inSet[id] = struct{}{}
	}
	out := make(map[int64]*domain.UsageAgg)
	for _, l := range f.logs {
		if _, ok := inSet[l.AccountID]; !ok {
			continue
		}
		if l.CreatedAt.Before(from) || !l.CreatedAt.Before(to) {
			continue
		}
		a := out[l.AccountID]
		if a == nil {
			a = &domain.UsageAgg{AccountID: l.AccountID}
			out[l.AccountID] = a
		}
		a.Requests++
		a.Cost += l.Cost
		a.RawCost += l.RawCost
		a.TotalTokens += l.TotalTokens
	}
	return out, nil
}

// logFilter 日志查询过滤面（fake 内部表示——镜像真实 repo UsageQuery/
// ErrLogQuery 语义逐项：0/空 = 不过滤；StatusCode 仅 err_logs 有）。
type logFilter struct {
	groupID, accountID, userID, keyID int64
	model, format, errorType          string
	statusCode                        int
	from, to                          *time.Time
	cursor                            int64
	limit                             int
}

// queryLogs 过滤 + cursor 游标（id < cursor）+ ID 降序 + limit+1 探测
// （与真实 repo QueryUsages/QueryErrLogs keyset 语义一致；Limit ≤ 0 缺省 20）。
// 返回副本防别名污染。
func (f *fakeStore) queryLogs(q logFilter) []*domain.UsageLog {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matched []*domain.UsageLog
	for _, l := range f.logs {
		if q.cursor > 0 && l.ID >= q.cursor {
			continue
		}
		if q.groupID > 0 && l.GroupID != q.groupID {
			continue
		}
		if q.accountID > 0 && l.AccountID != q.accountID {
			continue
		}
		if q.userID > 0 && l.UserID != q.userID {
			continue
		}
		if q.keyID > 0 && l.KeyID != q.keyID {
			continue
		}
		if q.model != "" && l.Model != q.model {
			continue
		}
		if q.format != "" && string(l.Format) != q.format {
			continue
		}
		if q.errorType != "" && string(l.ErrorType) != q.errorType {
			continue
		}
		if q.statusCode > 0 && l.StatusCode != q.statusCode {
			continue
		}
		if q.from != nil && l.CreatedAt.Before(*q.from) {
			continue
		}
		if q.to != nil && l.CreatedAt.After(*q.to) {
			continue
		}
		c := *l
		matched = append(matched, &c)
	}
	if q.limit <= 0 {
		q.limit = 20
	}
	// ID 降序（与真实 repo Order(ent.Desc(FieldID)) 一致）
	slices.SortFunc(matched, func(a, b *domain.UsageLog) int { return cmp.Compare(b.ID, a.ID) })
	if len(matched) > q.limit+1 {
		matched = matched[:q.limit+1]
	}
	return matched
}

// --- 批量操作（模拟 repo 语义：事务内存在性检查，缺失 id 返回
// repository.ErrNotFound 包装错误含 id；更新仅应用 patch 非 nil 字段） ---

// missingID 返回 ids 中第一个不存在条目的 id（与真实 repo 的
// checkXxxExist 差集语义一致）。
func (f *fakeStore) missingID(ids []int64, exists func(id int64) bool) (int64, bool) {
	for _, id := range ids {
		if !exists(id) {
			return id, true
		}
	}
	return 0, false
}

func (f *fakeStore) DeleteTemplatesBatch(ctx context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.missingID(ids, func(id int64) bool { _, ok := f.tpls[id]; return ok }); ok {
		return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
	}
	for _, id := range ids {
		delete(f.tpls, id)
	}
	return nil
}

func (f *fakeStore) UpdateTemplatesBatch(ctx context.Context, ids []int64, p repository.TemplatePatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.missingID(ids, func(id int64) bool { _, ok := f.tpls[id]; return ok }); ok {
		return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
	}
	for _, id := range ids {
		if p.BaseURL != nil && *p.BaseURL != "" && f.tpls[id].CredentialType.IsCodex() {
			return repository.ErrInvalidInput
		}
	}
	for _, id := range ids {
		t := f.tpls[id]
		if p.Name != nil {
			t.Name = *p.Name
		}
		if p.BaseURL != nil {
			t.BaseURL = *p.BaseURL
		}
		if p.SupportedFormats != nil {
			t.SupportedFormats = *p.SupportedFormats
		}
		if p.Models != nil {
			t.Models = *p.Models
		}
		if p.FormatModels != nil {
			t.FormatModels = *p.FormatModels
		}
		if p.ModelMapping != nil {
			m := make(map[string]domain.ModelMappingEntry, len(*p.ModelMapping))
			maps.Copy(m, *p.ModelMapping)
			t.ModelMapping = m
		}
	}
	return nil
}

func (f *fakeStore) UpdateAccountsBatch(ctx context.Context, ids []int64, p repository.AccountPatch) ([]repository.AccountWriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.missingID(ids, func(id int64) bool {
		return fakeLiveAccount(ctx, f.accs[id])
	}); ok {
		return nil, fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
	}
	// 组存在性（与真实 repo 的 checkGroupExist 同级语义：非空 group_ids 全查）
	if p.GroupIDs != nil {
		for _, gid := range *p.GroupIDs {
			if _, ok := f.groups[gid]; !ok {
				return nil, fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, gid)
			}
		}
	}
	for _, id := range ids {
		a := f.accs[id]
		templateID := a.TemplateID
		if p.TemplateID != nil {
			templateID = *p.TemplateID
		}
		tpl, ok := f.tpls[templateID]
		if !ok {
			return nil, missingErr(templateID)
		}
		baseURL := a.BaseURL
		if p.BaseURL != nil {
			baseURL = p.BaseURL
		}
		if tpl.CredentialType.IsCodex() && baseURL != nil && *baseURL != "" {
			return nil, repository.ErrInvalidInput
		}
	}
	f.lastPatch = p
	revs := make([]repository.AccountWriteResult, 0, len(ids))
	for _, id := range ids {
		a := f.accs[id]
		// 变更集与真实 repo 同源：调用同一比较实现，字段类别由 domain 声明表决定。
		changed := repository.ChangedFields(p, accountFieldValues(a))
		if p.Name != nil {
			a.Name = *p.Name
		}
		if p.TemplateID != nil {
			a.TemplateID = *p.TemplateID
		}
		if p.UpstreamKey != nil {
			a.UpstreamKey = *p.UpstreamKey
		}
		if p.BaseURL != nil {
			// 批量三态（对齐真实 repo）："" = 清空（NULL = 继承模板）；非空 = 落值
			if *p.BaseURL == "" {
				a.BaseURL = nil
			} else {
				b := *p.BaseURL
				a.BaseURL = &b
			}
		}
		if p.MaxConcurrency != nil {
			a.MaxConcurrency = *p.MaxConcurrency
		}
		if p.GroupIDs != nil {
			f.accGroups[id] = slices.Clone(*p.GroupIDs)
		}
		if p.Enabled != nil {
			a.Enabled = *p.Enabled
		}
		if p.UpstreamCostMultiplierBp != nil {
			v := *p.UpstreamCostMultiplierBp
			a.UpstreamCostMultiplierBp = &v
		}
		if p.CacheDomain != nil {
			if *p.CacheDomain == "" {
				a.CacheDomain = nil
			} else {
				v := *p.CacheDomain
				a.CacheDomain = &v
			}
		}
		if p.SupplierUserID != nil {
			a.SupplierUserID = *p.SupplierUserID
		}
		// 出口代理三态（镜像真实 repo 的 batch.go：&0 = 解绑落 NULL；&id>0 = 绑定）。
		if p.ProxyID != nil {
			if *p.ProxyID == 0 {
				a.ProxyID = nil
			} else {
				v := *p.ProxyID
				a.ProxyID = &v
			}
		}
		// 配置写入**无条件**推进 C（镜像真实 repo）；身份类字段真的变了才推进 K。
		a.LifecycleRevision++
		if changed.IdentityChanged() {
			a.IdentityRevision++
		}
		revs = append(revs, repository.AccountWriteResult{
			AccountID:         id,
			LifecycleRevision: a.LifecycleRevision,
			ChangedFields:     changed,
		})
	}
	return revs, nil
}

// accountFieldValues 把存量账号行投影成按值比较所需的旧值快照（与真实 repo 从
// 锁定行构造的同形）。
func accountFieldValues(a *domain.Account) repository.AccountFieldValues {
	return repository.AccountFieldValues{
		ID:                       a.ID,
		Name:                     a.Name,
		TemplateID:               a.TemplateID,
		BaseURL:                  a.BaseURL,
		UpstreamKey:              a.UpstreamKey,
		MaxConcurrency:           a.MaxConcurrency,
		Enabled:                  a.Enabled,
		CacheDomain:              a.CacheDomain,
		UpstreamCostMultiplierBp: domain.MultBp(a.UpstreamCostMultiplierBp),
		SupplierUserID:           a.SupplierUserID,
		ProxyID:                  proxyIDValue(a.ProxyID),
	}
}

// proxyIDValue 镜像真实 repo 的 `COALESCE(proxy_id,0)` 读法（nil = NULL = 直连 ⇒ 0）。
func proxyIDValue(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}

func (f *fakeStore) DeleteGroupsBatch(ctx context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.missingID(ids, func(id int64) bool { _, ok := f.groups[id]; return ok }); ok {
		return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
	}
	for _, id := range ids {
		now := time.Now()
		f.groups[id].DeletedAt = &now
	}
	return nil
}

func (f *fakeStore) UpdateGroupsBatch(ctx context.Context, ids []int64, p repository.GroupPatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.missingID(ids, func(id int64) bool { _, ok := f.groups[id]; return ok }); ok {
		return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
	}
	for _, id := range ids {
		g := f.groups[id]
		if p.Name != nil {
			g.Name = *p.Name
		}
	}
	return nil
}

// StatsTrendCube / StatsTrendRaw 趋势读族（Cube/Raw 同形 SQL 的 fake 模拟：
// 聚合结果相同，差异只在 service 选中的上游方法；两者都记录 zone 透传断言面）。
func (f *fakeStore) StatsTrendCube(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTrendZone = zone // 透传断言面（分组模拟恒 UTC）
	return f.trendLocked(from, to, unit, groupID, model), nil
}

func (f *fakeStore) StatsTrendRaw(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTrendZone = zone // 透传断言面（分组模拟恒 UTC）
	return f.trendLocked(from, to, unit, groupID, model), nil
}

// trendLocked 趋势聚合体（调用方持 f.mu）。
func (f *fakeStore) trendLocked(from, to time.Time, unit string, groupID int64, model string) []*domain.StatBucket {
	m := map[time.Time]*domain.StatBucket{}
	for _, b := range f.stats {
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if groupID > 0 && b.GroupID != groupID {
			continue
		}
		if model != "" && b.Model != model {
			continue
		}
		var bt time.Time
		if unit == "hour" {
			bt = b.BucketTime.Truncate(time.Hour)
		} else {
			bt = b.BucketTime.UTC().Truncate(24 * time.Hour)
		}
		v, ok := m[bt]
		if !ok {
			v = &domain.StatBucket{BucketTime: bt, Model: b.Model, GroupID: b.GroupID}
			if unit == "day" {
				v.Model = model
				if model == "" {
					v.Model = ""
				}
			}
			m[bt] = v
		}
		v.RequestCount += b.RequestCount
		v.ErrorCount += b.ErrorCount
		v.CallCount += b.CallCount
		v.InputTokens += b.InputTokens
		v.OutputTokens += b.OutputTokens
		v.TotalTokens += b.TotalTokens
		v.CacheReadTokens += b.CacheReadTokens
		v.CacheCreationTokens += b.CacheCreationTokens
		v.Cost += b.Cost
		v.RawCost += b.RawCost
		v.TTFTTotalMS += b.TTFTTotalMS
		v.TTFTCount += b.TTFTCount
		if b.TTFTMaxMS > v.TTFTMaxMS {
			v.TTFTMaxMS = b.TTFTMaxMS
		}
	}
	out := make([]*domain.StatBucket, 0, len(m))
	for _, v := range m {
		c := *v
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.StatBucket) int { return a.BucketTime.Compare(b.BucketTime) })
	return out
}

func (f *fakeStore) StatsTop(ctx context.Context, from, to time.Time, entityType string, by string, limit int) ([]*domain.EntityStatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	agg := map[int64]*domain.EntityStatBucket{}
	for _, b := range f.entityStats {
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if b.EntityType != entityType {
			continue
		}
		v, ok := agg[b.EntityID]
		if !ok {
			v = &domain.EntityStatBucket{EntityType: entityType, EntityID: b.EntityID, Model: ""}
			agg[b.EntityID] = v
		}
		v.RequestCount += b.RequestCount
		v.ErrorCount += b.ErrorCount
		v.CallCount += b.CallCount
		v.InputTokens += b.InputTokens
		v.OutputTokens += b.OutputTokens
		v.TotalTokens += b.TotalTokens
		v.CacheReadTokens += b.CacheReadTokens
		v.CacheCreationTokens += b.CacheCreationTokens
		v.Cost += b.Cost
		v.RawCost += b.RawCost
		v.TTFTTotalMS += b.TTFTTotalMS
		v.TTFTCount += b.TTFTCount
		if b.TTFTMaxMS > v.TTFTMaxMS {
			v.TTFTMaxMS = b.TTFTMaxMS
		}
	}
	out := make([]*domain.EntityStatBucket, 0, len(agg))
	for _, v := range agg {
		c := *v
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.EntityStatBucket) int {
		var va, vb int64
		switch by {
		case "cost":
			va, vb = a.Cost, b.Cost
		case "requests":
			va, vb = a.RequestCount, b.RequestCount
		case "tokens":
			va, vb = a.TotalTokens, b.TotalTokens
		default:
			va, vb = a.Cost, b.Cost
		}
		if va != vb {
			return cmp.Compare(vb, va)
		}
		return cmp.Compare(a.EntityID, b.EntityID)
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// StatsEntityTrendCube / StatsEntityTrendRaw 实体趋势读族。
func (f *fakeStore) StatsEntityTrendCube(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEntityTrendZone = zone // 透传断言面（分组模拟恒 UTC）
	return f.entityTrendLocked(from, to, unit, entityType, entityID, model), nil
}

func (f *fakeStore) StatsEntityTrendRaw(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEntityTrendZone = zone // 透传断言面（分组模拟恒 UTC）
	return f.entityTrendLocked(from, to, unit, entityType, entityID, model), nil
}

// entityTrendLocked 实体趋势聚合体（调用方持 f.mu）。
func (f *fakeStore) entityTrendLocked(from, to time.Time, unit string, entityType string, entityID int64, model string) []*domain.EntityStatBucket {
	m := map[time.Time]*domain.EntityStatBucket{}
	for _, b := range f.entityStats {
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if b.EntityType != entityType || b.EntityID != entityID {
			continue
		}
		if model != "" && b.Model != model {
			continue
		}
		var bt time.Time
		if unit == "hour" {
			bt = b.BucketTime.Truncate(time.Hour)
		} else {
			bt = b.BucketTime.UTC().Truncate(24 * time.Hour)
		}
		v, ok := m[bt]
		if !ok {
			v = &domain.EntityStatBucket{BucketTime: bt, EntityType: entityType, EntityID: entityID, Model: b.Model}
			m[bt] = v
		}
		v.RequestCount += b.RequestCount
		v.ErrorCount += b.ErrorCount
		v.CallCount += b.CallCount
		v.InputTokens += b.InputTokens
		v.OutputTokens += b.OutputTokens
		v.TotalTokens += b.TotalTokens
		v.CacheReadTokens += b.CacheReadTokens
		v.CacheCreationTokens += b.CacheCreationTokens
		v.Cost += b.Cost
		v.RawCost += b.RawCost
		v.TTFTTotalMS += b.TTFTTotalMS
		v.TTFTCount += b.TTFTCount
		if b.TTFTMaxMS > v.TTFTMaxMS {
			v.TTFTMaxMS = b.TTFTMaxMS
		}
	}
	out := make([]*domain.EntityStatBucket, 0, len(m))
	for _, v := range m {
		c := *v
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.EntityStatBucket) int { return a.BucketTime.Compare(b.BucketTime) })
	return out
}

func (f *fakeStore) StatsTTFTSketch(ctx context.Context, from, to time.Time, model string) (*domain.TTFTSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var total, count, maxMS int64
	for _, b := range f.stats {
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if model != "" && b.Model != model {
			continue
		}
		total += b.TTFTTotalMS
		count += b.TTFTCount
		if b.TTFTMaxMS > maxMS {
			maxMS = b.TTFTMaxMS
		}
	}
	avg := int64(0)
	if count > 0 {
		avg = (total + count/2) / count
	}
	return &domain.TTFTSummary{Count: count, AvgMS: avg, MaxMS: maxMS, Source: "sketch"}, nil
}

func (f *fakeStore) StatsTTFTExact(ctx context.Context, from, to time.Time, entityType string, entityID int64, model string) (*domain.TTFTSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var total, count, maxMS int64
	for _, b := range f.entityStats {
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if b.EntityType != entityType || b.EntityID != entityID {
			continue
		}
		if model != "" && b.Model != model {
			continue
		}
		total += b.TTFTTotalMS
		count += b.TTFTCount
		if b.TTFTMaxMS > maxMS {
			maxMS = b.TTFTMaxMS
		}
	}
	avg := int64(0)
	if count > 0 {
		avg = (total + count/2) / count
	}
	return &domain.TTFTSummary{Count: count, AvgMS: avg, MaxMS: maxMS, Source: "exact"}, nil
}

// --- /api/admin/overview 聚合面（与真实 StatRepo 同语义：区间 + 组过滤；毫分原样） ---

// SummarizeStatsCube / SummarizeStatsRaw summary 读族（绝对区间 sum——时区不参与
// 数值，两个变体同形）。
func (f *fakeStore) SummarizeStatsCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*repository.StatSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSummaryZone = zone // 透传断言面（区间 sum 与时区无关）
	return f.summaryLocked(from, to, groupID), nil
}

func (f *fakeStore) SummarizeStatsRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*repository.StatSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSummaryZone = zone // 透传断言面（区间 sum 与时区无关）
	return f.summaryLocked(from, to, groupID), nil
}

// summaryLocked 区间聚合体（调用方持 f.mu）。
func (f *fakeStore) summaryLocked(from, to time.Time, groupID int64) *repository.StatSummary {
	s := &repository.StatSummary{}
	for _, b := range f.stats {
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if groupID > 0 && b.GroupID != groupID {
			continue
		}
		s.Requests += b.RequestCount
		s.Errors += b.ErrorCount
		s.InputTokens += b.InputTokens
		s.OutputTokens += b.OutputTokens
		s.TotalTokens += b.TotalTokens
		s.CacheReadTokens += b.CacheReadTokens
		s.Cost += b.Cost
	}
	return s
}

// ScanStatsDaysCube / ScanStatsDaysRaw 日桶读族（日分组模拟恒 UTC——真实日界由
// repository PG 测试钉死）。
func (f *fakeStore) ScanStatsDaysCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDaysZone = zone // 透传断言面（日分组模拟恒 UTC——真实日界由 repository PG 测试钉死）
	return f.daysLocked(from, to, groupID), nil
}

func (f *fakeStore) ScanStatsDaysRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDaysZone = zone // 透传断言面（日分组模拟恒 UTC——真实日界由 repository PG 测试钉死）
	return f.daysLocked(from, to, groupID), nil
}

// daysLocked 日桶聚合体（调用方持 f.mu）。
func (f *fakeStore) daysLocked(from, to time.Time, groupID int64) []*repository.StatDayAgg {
	day := map[string]*repository.StatDayAgg{}
	var order []string
	for _, b := range f.stats {
		if b.BucketTime.Before(from) || !b.BucketTime.Before(to) {
			continue
		}
		if groupID > 0 && b.GroupID != groupID {
			continue
		}
		k := b.BucketTime.UTC().Truncate(24 * time.Hour).Format("2006-01-02")
		a, ok := day[k]
		if !ok {
			a = &repository.StatDayAgg{Date: b.BucketTime.UTC().Truncate(24 * time.Hour)}
			day[k] = a
			order = append(order, k)
		}
		a.Requests += b.RequestCount
		a.Errors += b.ErrorCount
		a.Tokens += b.TotalTokens
		a.Cost += b.Cost
	}
	out := make([]*repository.StatDayAgg, 0, len(day))
	for _, k := range order {
		out = append(out, day[k])
	}
	return out
}

func (f *fakeStore) CountOverviewResources(ctx context.Context) (*repository.OverviewResourceCounts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &repository.OverviewResourceCounts{
		Templates: len(f.tpls),
		Groups:    len(f.groups),
		Users:     len(f.users),
	}, nil
}

func (f *fakeStore) ListUserEmails(ctx context.Context, ids []int64) (map[int64]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[int64]string, len(ids))
	for _, id := range ids {
		if u, ok := f.users[id]; ok {
			out[id] = u.Email
		}
	}
	return out, nil
}

// --- 规则（RuleStore）：priority/name 唯一冲突模拟真实 repo 的 ErrConflict ---

func (f *fakeStore) ListRules(ctx context.Context, enabled *bool) ([]domain.Rule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]domain.Rule, 0, len(f.rules))
	for _, r := range f.rules {
		if enabled != nil && r.Enabled != *enabled {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b domain.Rule) int { return a.Priority - b.Priority })
	return out, nil
}

func (f *fakeStore) CreateRule(ctx context.Context, r domain.Rule) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.ruleConflictLocked(0, r); err != nil {
		return 0, err
	}
	r.ID = f.nextID
	f.nextID++
	f.rules[r.ID] = r
	return r.ID, nil
}

func (f *fakeStore) UpdateRule(ctx context.Context, r domain.Rule) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rules[r.ID]; !ok {
		return missingErr(r.ID)
	}
	if err := f.ruleConflictLocked(r.ID, r); err != nil {
		return err
	}
	f.rules[r.ID] = r
	return nil
}

func (f *fakeStore) DeleteRule(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rules[id]; !ok {
		return missingErr(id)
	}
	delete(f.rules, id)
	return nil
}

func (f *fakeStore) DeleteRulesBatch(ctx context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if id, ok := f.missingID(ids, func(id int64) bool { _, ok := f.rules[id]; return ok }); ok {
		return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
	}
	for _, id := range ids {
		delete(f.rules, id)
	}
	return nil
}

func (f *fakeStore) CountRules(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.rules)), nil
}

// ruleConflictLocked 检查 priority/name 唯一冲突（持锁调用；excludeID 为更新目标自身）。
func (f *fakeStore) ruleConflictLocked(excludeID int64, r domain.Rule) error {
	for _, e := range f.rules {
		if e.ID != excludeID && (e.Priority == r.Priority || e.Name == r.Name) {
			return fmt.Errorf("%w: priority=%d or name=%q", repository.ErrConflict, r.Priority, r.Name)
		}
	}
	return nil
}

// templateNameConflictLocked 检查模板 name 唯一冲突（持锁调用；excludeID 为
// 更新目标自身；与真实 repo 的 ErrConflict 同格式）。
func (f *fakeStore) templateNameConflictLocked(excludeID int64, name string) error {
	for _, e := range f.tpls {
		if e.ID != excludeID && e.Name == name {
			return fmt.Errorf("%w: name=%q", repository.ErrConflict, name)
		}
	}
	return nil
}

// groupNameConflictLocked 检查分组 name 唯一冲突（持锁调用；excludeID 为更新
// 目标自身；与真实 repo 的 ErrConflict 同格式）。
func (f *fakeStore) groupNameConflictLocked(excludeID int64, name string) error {
	for _, e := range f.groups {
		if e.ID != excludeID && e.Name == name {
			return fmt.Errorf("%w: name=%q", repository.ErrConflict, name)
		}
	}
	return nil
}

// --- UserStore / SettingStore 假实现 ---

func (f *fakeStore) CreateUser(ctx context.Context, u *domain.User) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u.ID = f.nextID
	f.nextID++
	c := *u
	f.users[u.ID] = &c
	return &c, nil
}

func (f *fakeStore) GetUser(ctx context.Context, id int64) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *u
	return &c, nil
}

func (f *fakeStore) GetUserByEmail(ctx context.Context, email string) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.users {
		if u.Email == email {
			c := *u
			return &c, nil
		}
	}
	return nil, nil
}

// CountUsers 用户总数（注册 bootstrap：表空 = 首个注册 = platform_admin）。
func (f *fakeStore) CountUsers(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.users)), nil
}

func (f *fakeStore) ListUsers(ctx context.Context, q repository.ListQuery) ([]*domain.User, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.User
	for _, u := range f.users {
		if q.Email != "" && !strings.Contains(strings.ToLower(u.Email), strings.ToLower(q.Email)) {
			continue
		}
		if q.SupplierSurface {
			if !domain.CanAccessSupplierSurface(u.Role) {
				continue
			}
		} else if q.Role != "" && string(u.Role) != q.Role {
			continue
		}
		c := *u
		out = append(out, &c)
	}
	return paginate(out, q), int64(len(out)), nil
}

func (f *fakeStore) UpdateUser(ctx context.Context, p *repository.UserPatch) (*domain.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.users[p.ID]
	if !ok {
		return nil, missingErr(p.ID)
	}
	// 条件更新语义（对齐真实 repo）：balance/max_concurrency 显式设置时旧值
	// 不满足（期间有扣费/并发变更）→ ErrConflict。
	if p.MaxConcurrency != nil {
		if p.OldMaxConcurrency == nil || cur.MaxConcurrency != *p.OldMaxConcurrency {
			return nil, fmt.Errorf("%w: id=%d max_concurrency changed", repository.ErrConflict, p.ID)
		}
		cur.MaxConcurrency = *p.MaxConcurrency
	}
	if p.Balance != nil {
		if p.OldBalance == nil || cur.Balance != *p.OldBalance {
			return nil, fmt.Errorf("%w: id=%d balance changed", repository.ErrConflict, p.ID)
		}
		cur.Balance = *p.Balance
	}
	if p.Role != nil {
		cur.Role = *p.Role
	}
	if p.Status != nil {
		cur.Status = *p.Status
	}
	c := *cur
	return &c, nil
}

func (f *fakeStore) UpdateUserPassword(ctx context.Context, id int64, passwordHash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[id]
	if !ok {
		return missingErr(id)
	}
	u.PasswordHash = passwordHash
	// 镜像真实仓库单语句原子语义：改密即递增撤销版本（spec 2026-08-25-jwt-
	// password-revocation）——流程级测试依赖此行为驱动旧票 401。
	u.TokenVersion++
	return nil
}

func (f *fakeStore) UpdateUserBalanceWarningThreshold(ctx context.Context, userID int64, threshold int64) (*domain.User, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[userID]
	if !ok {
		return nil, 0, missingErr(userID)
	}
	previousThreshold := u.BalanceWarningThreshold
	u.BalanceWarningThreshold = threshold
	c := *u
	return &c, previousThreshold, nil
}

// CreateTempBalance 临时额度行（注册赠品；handler 测试无断言需求，静默成功）。
func (f *fakeStore) CreateTempBalance(ctx context.Context, userID int64, amount int64, expiresAt *time.Time, note *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.users[userID]; !ok {
		return missingErr(userID)
	}
	return nil
}

// ListUserTempBalances 用户侧有效临时额度（编译兜底：fake 不持久化 temps，
// 恒空——临时额度行为断言走真实 PG 测试）。
func (f *fakeStore) ListUserTempBalances(ctx context.Context, userID int64, limit, offset int) (domain.TempBalancePage, error) {
	return domain.TempBalancePage{}, nil
}

// ListTempBalances 管理侧全量临时额度（编译兜底：同 ListUserTempBalances）。
func (f *fakeStore) ListTempBalances(ctx context.Context, q repository.ListQuery, userID int64) (domain.TempBalancePage, error) {
	return domain.TempBalancePage{}, nil
}

// ListUserBalanceLogs 某用户的余额变动记录（/api/admin/users/{id}/balance-logs；
// 按 id 降序 + 分页——镜像 repo 缺省排序与 limit/offset 归一）。
func (f *fakeStore) ListUserBalanceLogs(ctx context.Context, userID int64, q repository.ListQuery) ([]*domain.BalanceLog, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.BalanceLog
	for _, l := range f.balanceLogs {
		if l.UserID != userID {
			continue
		}
		c := *l
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.BalanceLog) int { return cmp.Compare(b.ID, a.ID) })
	return paginate(out, q), int64(len(out)), nil
}

func (f *fakeStore) GetSetting(ctx context.Context, key string) (*domain.Setting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.settings[key]; ok {
		c := *s
		return &c, nil
	}
	return domain.DefaultSetting(key), nil
}

func (f *fakeStore) GetAllSettings(ctx context.Context) ([]*domain.Setting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Setting
	for _, d := range domain.DefaultSettings {
		if s, ok := f.settings[d.Key]; ok {
			c := *s
			out = append(out, &c)
		} else {
			dd := d
			out = append(out, &dd)
		}
	}
	return out, nil
}

func (f *fakeStore) SetSetting(ctx context.Context, key string, typ domain.SettingType, value string) (*domain.Setting, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.settings[key] = &domain.Setting{Key: key, Type: typ, Value: value}
	return &domain.Setting{Key: key, Type: typ, Value: value}, nil
}

// --- KeyStore / GroupAssignmentStore 假实现 ---

func (f *fakeStore) CreateKey(ctx context.Context, k *domain.Key) (*domain.Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k.ID = f.nextID
	f.nextID++
	c := *k
	f.keys[k.ID] = &c
	out := c // 返回独立副本：存库条目一经写入不再被外部指针修改
	return &out, nil
}

func (f *fakeStore) GetKey(ctx context.Context, id int64) (*domain.Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *k
	return &c, nil
}

func (f *fakeStore) ListKeysByUser(ctx context.Context, userID int64, q repository.ListQuery) ([]*domain.Key, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Key
	for _, k := range f.keys {
		if k.DeletedAt != nil || k.UserID != userID {
			continue
		}
		if q.Name != "" && !strings.Contains(k.Name, q.Name) {
			continue
		}
		c := *k
		out = append(out, &c)
	}
	return paginate(out, q), int64(len(out)), nil
}

// paginate 测试 fake 的分页裁剪（镜像真实 repo 语义：Limit ≤0 → 20、
// Offset <0 → 0；total 由调用方用裁剪前全量返回）。
func paginate[T any](rows []T, q repository.ListQuery) []T {
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	total := len(rows)
	if q.Offset >= total {
		return nil
	}
	end := min(q.Offset+q.Limit, total)
	return rows[q.Offset:end]
}

// ListKeys 管理端全量 key 列表（/api/admin/keys：name 模糊 + user_id/group_id
// 等值 AND 组合 + limit/offset 裁剪；软删过滤——fake 的 DeleteKey 即置
// deleted_at，行保留。total 恒为满足筛选全量，不分页裁剪）。
func (f *fakeStore) ListKeys(ctx context.Context, q repository.ListQuery) ([]*domain.Key, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Key
	for _, k := range f.keys {
		if k.DeletedAt != nil {
			continue
		}
		if q.Name != "" && !strings.Contains(k.Name, q.Name) {
			continue
		}
		if q.UserID > 0 && k.UserID != q.UserID {
			continue
		}
		if q.GroupID > 0 && k.GroupID != q.GroupID {
			continue
		}
		c := *k
		out = append(out, &c)
	}
	total := len(out)
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	if q.Offset >= total {
		out = nil
	} else if end := q.Offset + q.Limit; end < total {
		out = out[q.Offset:end]
	} else {
		out = out[q.Offset:]
	}
	return out, int64(total), nil
}

// UpdateKey patch 语义（镜像真实 repo）：仅应用非 nil 字段，nil = 不动。
func (f *fakeStore) UpdateKey(ctx context.Context, p *repository.KeyPatch) (*domain.Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.keys[p.ID]
	if !ok {
		return nil, missingErr(p.ID)
	}
	if p.Name != nil {
		cur.Name = *p.Name
	}
	if p.Status != nil {
		cur.Status = *p.Status
	}
	if p.MaxConcurrency != nil {
		cur.MaxConcurrency = *p.MaxConcurrency
	}
	if p.Quota != nil {
		cur.Quota = *p.Quota
		if *p.Quota == 0 {
			cur.QuotaUsed = 0 // 镜像真实 repo：额度显式设为 0（不限）→ 同步清零累计消耗
		}
	}
	if p.GroupID != nil {
		cur.GroupID = *p.GroupID // 镜像真实 repo：SetGroupID
	}
	c := *cur
	return &c, nil
}

func (f *fakeStore) RotateKey(ctx context.Context, id int64, newRaw string) (*domain.Key, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.keys[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *cur
	c.KeyRaw = newRaw
	f.keys[id] = &c // 替换存库条目：旧引用不受影响
	out := c
	return &out, nil
}

// DeleteKey 软删语义（镜像真实 repo：行保留 + deleted_at 置值；GET 单个仍可
// 查已删项——ownedKey 的软删过滤因此真实可测）。
func (f *fakeStore) DeleteKey(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.keys[id]
	if !ok {
		return missingErr(id)
	}
	now := time.Now()
	k.DeletedAt = &now
	return nil
}

// --- 管理 API key（mk-，spec 2026-10-09）---

func (f *fakeStore) CreateManagementKey(ctx context.Context, k *domain.ManagementKey) (*domain.ManagementKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k.ID = f.nextID
	f.nextID++
	c := *k
	f.mgmtKeys[k.ID] = &c
	out := c
	return &out, nil
}

func (f *fakeStore) ListManagementKeysByUser(ctx context.Context, userID int64) ([]*domain.ManagementKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.ManagementKey
	for _, k := range f.mgmtKeys {
		if k.DeletedAt != nil || k.UserID != userID {
			continue
		}
		c := *k
		out = append(out, &c)
	}
	return out, nil
}

func (f *fakeStore) UpdateManagementKey(ctx context.Context, p *repository.ManagementKeyPatch) (*domain.ManagementKey, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.mgmtKeys[p.ID]
	if !ok || k.UserID != p.UserID || k.DeletedAt != nil {
		return nil, missingErr(p.ID)
	}
	if p.Name != nil {
		k.Name = *p.Name
	}
	if p.Status != nil {
		k.Status = *p.Status
	}
	c := *k
	return &c, nil
}

func (f *fakeStore) DeleteManagementKey(ctx context.Context, userID, id int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k, ok := f.mgmtKeys[id]
	if !ok || k.UserID != userID || k.DeletedAt != nil {
		return "", missingErr(id)
	}
	now := time.Now()
	k.DeletedAt = &now
	return k.KeyRaw, nil
}

func (f *fakeStore) GrantGroup(ctx context.Context, groupID, userID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Contains(f.assign[groupID], userID) {
		f.assign[groupID] = append(f.assign[groupID], userID)
	}
	return nil
}

func (f *fakeStore) RevokeGroup(ctx context.Context, groupID, userID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assign[groupID] = slices.DeleteFunc(f.assign[groupID], func(u int64) bool { return u == userID })
	delete(f.assignMult, [2]int64{groupID, userID})
	return nil
}

// SetAssignmentMultiplier 设置/清除该用户在该组的专属价格倍率（
// 按组；nil = 清除为未设置 → 回退组倍率）。
func (f *fakeStore) SetAssignmentMultiplier(ctx context.Context, groupID, userID int64, m *int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Contains(f.assign[groupID], userID) {
		return missingErr(userID)
	}
	f.assignMult[[2]int64{groupID, userID}] = m
	return nil
}

func (f *fakeStore) ListAssignmentsByUser(ctx context.Context, userID int64) ([]*domain.GroupAssignment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.GroupAssignment
	for gid, users := range f.assign {
		for _, u := range users {
			if u == userID {
				out = append(out, &domain.GroupAssignment{
					GroupID: gid, UserID: userID,
					PriceMultiplier: f.assignMult[[2]int64{gid, userID}],
				})
			}
		}
	}
	return out, nil
}

func (f *fakeStore) ListAssignmentsByGroup(ctx context.Context, groupID int64) ([]*domain.GroupAssignment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.GroupAssignment
	for _, u := range f.assign[groupID] {
		out = append(out, &domain.GroupAssignment{
			GroupID: groupID, UserID: u,
			PriceMultiplier: f.assignMult[[2]int64{groupID, u}],
		})
	}
	return out, nil
}

func (f *fakeStore) ListGroupsForUser(ctx context.Context, userID int64) ([]*domain.Group, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.Group
	for _, g := range f.groups {
		if g.DeletedAt != nil {
			continue // 软删组不进可选列表（真实 repo 同谓词）
		}
		if g.Visibility == domain.GroupVisibilityPublic {
			c := *g
			out = append(out, &c)
			continue
		}
		if slices.Contains(f.assign[g.ID], userID) {
			c := *g
			out = append(out, &c)
		}
	}
	return out, nil
}

// --- 兑换码（RedemptionStore，service.Store 扩展；语义与 service 包 fake 对齐） ---

// WithTx 事务语义模拟：fn 内变更先入暂存（fakeTx 持有深拷贝），
// fn 返回 nil → 提交（整体替换主视图），返回错误 → 丢弃。持锁贯穿整个事务。
func (f *fakeStore) WithTx(ctx context.Context, fn func(repository.TxStore) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	tx := &fakeTx{
		codes:        cloneCodeMap(f.codes),
		uses:         cloneUseMap(f.uses),
		users:        cloneUserMap(f.users),
		temps:        slices.Clone(f.temps),
		orders:       cloneOrderMap(f.orders),
		orderActions: slices.Clone(f.orderActions),
		nextID:       f.nextID,
		orderErrs:    f.orderErrs,
		markPaidErr:  f.markPaidErr,
		mgmtKeys:     cloneMgmtKeyMap(f.mgmtKeys),
		balanceLogs:  slices.Clone(f.balanceLogs),
		// 组织政策轴替换写（暂存后随事务提交/回滚；commit 时写回 fakeStore）。
		orgMembers:    cloneOrgMemberMap(f.orgMembers),
		orgAssigns:    cloneOrgAssignMap(f.orgAssigns),
		orgReplaceErr: f.orgReplaceErr,
		// 组织资金轴（P3）：钱包/台账/成员资金事实同事务暂存。
		orgWallets:     cloneOrgWalletMap(f.orgWallets),
		orgLedger:      cloneOrgLedgerMap(f.orgLedger),
		orgFundMembers: cloneOrgFundMemberMap(f.orgFundMembers),
		// 授予面（assignment 替换循环入事务）
		assign:     cloneAssignMap(f.assign),
		assignMult: maps.Clone(f.assignMult),
		// 账号/扩展/归组面（codex 导入 imported 行单行事务）
		accs:                cloneAccMap(f.accs),
		accExts:             cloneAccExtMap(f.accExts),
		accGroups:           cloneAccGroupsMap(f.accGroups),
		groups:              cloneGroupMap(f.groups),
		priceEntries:        clonePriceEntryMap(f.priceEntries),
		priceVariants:       clonePriceVariantMap(f.priceVariants),
		groupPriceOverrides: cloneGroupPriceOverrideMap(f.groupPriceOverrides),
		// 订阅制子面（套餐/订阅/周期/事件/授信；提交写回、回滚丢弃）。
		fakeSubState: f.fakeSubState.clone(),
	}
	if err := fn(tx); err != nil {
		return err // 回滚：暂存丢弃
	}
	f.codes, f.uses, f.users, f.temps, f.orders, f.nextID = tx.codes, tx.uses, tx.users, tx.temps, tx.orders, tx.nextID
	f.orgMembers, f.orgAssigns = tx.orgMembers, tx.orgAssigns
	f.orgWallets, f.orgLedger, f.orgFundMembers = tx.orgWallets, tx.orgLedger, tx.orgFundMembers
	f.balanceLogs = tx.balanceLogs
	f.orderActions = tx.orderActions
	f.assign, f.assignMult = tx.assign, tx.assignMult
	f.accs, f.accExts, f.accGroups = tx.accs, tx.accExts, tx.accGroups
	f.priceEntries, f.priceVariants = tx.priceEntries, tx.priceVariants
	f.groupPriceOverrides = tx.groupPriceOverrides
	f.mgmtKeys = tx.mgmtKeys
	f.fakeSubState = tx.fakeSubState
	return nil
}

func cloneMgmtKeyMap(m map[int64]*domain.ManagementKey) map[int64]*domain.ManagementKey {
	out := make(map[int64]*domain.ManagementKey, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func (f *fakeTx) CreateManagementKey(ctx context.Context, k *domain.ManagementKey) (*domain.ManagementKey, error) {
	k.ID = f.nextID
	f.nextID++
	c := *k
	f.mgmtKeys[k.ID] = &c
	out := c
	return &out, nil
}

func (f *fakeTx) ListManagementKeysByUser(ctx context.Context, userID int64) ([]*domain.ManagementKey, error) {
	var out []*domain.ManagementKey
	for _, k := range f.mgmtKeys {
		if k.DeletedAt != nil || k.UserID != userID {
			continue
		}
		c := *k
		out = append(out, &c)
	}
	return out, nil
}

func (f *fakeTx) UpdateManagementKey(ctx context.Context, p *repository.ManagementKeyPatch) (*domain.ManagementKey, error) {
	k, ok := f.mgmtKeys[p.ID]
	if !ok || k.UserID != p.UserID || k.DeletedAt != nil {
		return nil, missingErr(p.ID)
	}
	if p.Name != nil {
		k.Name = *p.Name
	}
	if p.Status != nil {
		k.Status = *p.Status
	}
	c := *k
	return &c, nil
}

func (f *fakeTx) DeleteManagementKey(ctx context.Context, userID, id int64) (string, error) {
	k, ok := f.mgmtKeys[id]
	if !ok || k.UserID != userID || k.DeletedAt != nil {
		return "", missingErr(id)
	}
	now := time.Now()
	k.DeletedAt = &now
	return k.KeyRaw, nil
}

func cloneAssignMap(m map[int64][]int64) map[int64][]int64 {
	out := make(map[int64][]int64, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

func clonePriceEntryMap(m map[string]*domain.PriceEntry) map[string]*domain.PriceEntry {
	out := make(map[string]*domain.PriceEntry, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func clonePriceVariantMap(m map[string][]*domain.PriceVariant) map[string][]*domain.PriceVariant {
	out := make(map[string][]*domain.PriceVariant, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

// fakeTempRow 临时额度行模拟（CreateTempBalance 指针参数即全字段）。
type fakeTempRow struct {
	UserID    int64
	Amount    int64
	ExpiresAt *time.Time
	Note      *string
}

type fakeTx struct {
	// 订阅制子面暂存（spec `subscription-service` D2a；提交写回、回滚丢弃）。
	fakeSubState
	codes  map[int64]*domain.RedemptionCode
	uses   map[int64]*domain.RedemptionUse
	users  map[int64]*domain.User
	temps  []*fakeTempRow
	nextID int64
	// 组织政策轴替换写（暂存；方法见 faktx_org_test.go）。
	orgMembers map[int64][]*domain.OrgMember
	orgAssigns map[int64][]*domain.OrgGroupAssignment
	// orgReplaceErr 注入组织替换写错误（handler 用例只验状态码映射；真实仓储的
	// 23505/23503→ErrConflict 由 repository 的 PG 门禁钉住）。
	orgReplaceErr error
	// 组织资金轴暂存（P3；提交写回 fakeStore、回滚丢弃）。
	orgWallets     map[int64]*domain.OrgWallet
	orgLedger      map[int64][]*domain.OrgBalanceLog
	orgFundMembers map[int64]map[int64]*domain.OrgFundMember
	// mgmtKeys 管理 API key 暂存（创建随外层事务提交/回滚，spec 2026-10-09）。
	mgmtKeys map[int64]*domain.ManagementKey
	// balanceLogs 余额变动记录暂存（提交/回滚同 WithTx）。
	balanceLogs []*domain.BalanceLog
	// 授予面：assign/assignMult 同 fakeStore 语义。
	assign     map[int64][]int64
	assignMult map[[2]int64]*int
	// 账号/扩展/归组面（codex 导入 imported 行单行事务）：同 fakeStore
	// 语义。
	accs      map[int64]*domain.Account
	accExts   map[int64]*domain.AccountExt
	accGroups map[int64][]int64
	groups    map[int64]*domain.Group
	// 价格条目/变体（级联删除事务面；语义镜像真实 repo + fakeStore
	// DeletePriceEntryManual 已有级联行为）。
	priceEntries  map[string]*domain.PriceEntry
	priceVariants map[string][]*domain.PriceVariant
	// 分组价格覆盖暂存（spec group-price-override §7.1；Lock 只记录顺序不阻塞）。
	groupPriceOverrides map[int64]map[string]*domain.GroupPriceOverride
	groupPriceLockOrder []int64
	// 支付订单暂存（行锁读单 + 条件迁移置 paid；提交/回滚同 WithTx）。
	orders       map[int64]*domain.Order
	orderActions repotest.OrderActions
	// orderErrs 与 fakeStore 共享指针；markPaidErr 单点注入。
	orderErrs   *errQueue
	markPaidErr error
}

var _ repository.TxStore = (*fakeTx)(nil)

func cloneCodeMap(m map[int64]*domain.RedemptionCode) map[int64]*domain.RedemptionCode {
	out := make(map[int64]*domain.RedemptionCode, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func cloneUseMap(m map[int64]*domain.RedemptionUse) map[int64]*domain.RedemptionUse {
	out := make(map[int64]*domain.RedemptionUse, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func cloneUserMap(m map[int64]*domain.User) map[int64]*domain.User {
	out := make(map[int64]*domain.User, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func cloneAccMap(m map[int64]*domain.Account) map[int64]*domain.Account {
	out := make(map[int64]*domain.Account, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func cloneAccExtMap(m map[int64]*domain.AccountExt) map[int64]*domain.AccountExt {
	out := make(map[int64]*domain.AccountExt, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

func cloneAccGroupsMap(m map[int64][]int64) map[int64][]int64 {
	out := make(map[int64][]int64, len(m))
	for k, v := range m {
		out[k] = slices.Clone(v)
	}
	return out
}

func cloneGroupMap(m map[int64]*domain.Group) map[int64]*domain.Group {
	out := make(map[int64]*domain.Group, len(m))
	for k, v := range m {
		c := *v
		out[k] = &c
	}
	return out
}

// --- 账号/扩展/归组（codex 导入 imported 行单行事务面；语义镜像
// fakeStore 对应方法——变更只落暂存） ---

func (t *fakeTx) CreateAccount(ctx context.Context, a *domain.Account) (*domain.Account, error) {
	a.ID = t.nextID
	t.nextID++
	c := *a
	t.accs[a.ID] = &c
	return a, nil
}

// SetAccountGroups 替换账号的全部分组（镜像真实 repo：组存在性先校验——缺失
// → ErrNotFound 含 id；账号缺 id → ErrNotFound）。
func (t *fakeTx) SetAccountGroups(ctx context.Context, accountID int64, groupIDs []int64) error {
	for _, gid := range groupIDs {
		if _, ok := t.groups[gid]; !ok {
			return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, gid)
		}
	}
	if !fakeLiveAccount(ctx, t.accs[accountID]) {
		return missingErr(accountID)
	}
	t.accGroups[accountID] = slices.Clone(groupIDs)
	return nil
}

func (t *fakeTx) AdminReimportAccountExtCAS(ctx context.Context, e *domain.AccountExt, v repository.BindingVersion) error {
	return repotest.ReimportAccountExtCAS(ctx, t.accs, t.accExts, e, repotest.BindingVersion(v))
}

func (t *fakeTx) CreateBoundAccount(ctx context.Context, a *domain.Account, material *domain.AccountExt, gid *int64, previous *repository.AccountBinding) (*domain.Account, error) {
	return repotest.CreateBoundAccount(ctx, repotest.BindingTx{
		Accounts: t.accs, Exts: t.accExts, Membership: t.accGroups, Groups: t.groups,
		CreateAccount: t.CreateAccount, SetAccountGroups: t.SetAccountGroups,
		InvalidInput: repository.ErrInvalidInput,
	}, a, material, gid, previous, fakeBinding)
}

func (t *fakeTx) DeletePriceVariantsByModel(_ context.Context, model string) error {
	delete(t.priceVariants, model)
	return nil
}

func (t *fakeTx) DeletePriceEntryManual(_ context.Context, model string) error {
	if _, ok := t.priceEntries[model]; !ok {
		return fmt.Errorf("%w: model=%q", repository.ErrNotFound, model)
	}
	if t.priceEntries[model].Source != domain.PricingSourceManual {
		return fmt.Errorf("%w: model=%q source=litellm", repository.ErrConflict, model)
	}
	delete(t.priceEntries, model)
	delete(t.priceVariants, model)
	return nil
}

func (t *fakeTx) CreateCodes(ctx context.Context, codes []*domain.RedemptionCode) error {
	for _, c := range codes {
		for _, e := range t.codes {
			if e.Code == c.Code {
				return fmt.Errorf("%w: code 唯一冲突（批量插入全败）", repository.ErrConflict)
			}
		}
		c.ID = t.nextID // 回填 id（响应 {codes: [...]} 需完整可用）
		t.nextID++
		cc := *c
		t.codes[cc.ID] = &cc
	}
	return nil
}

func (t *fakeTx) GetByCode(ctx context.Context, code string) (*domain.RedemptionCode, error) {
	for _, c := range t.codes {
		if c.Code == code {
			cc := *c
			return &cc, nil
		}
	}
	return nil, fmt.Errorf("%w: code=%q", repository.ErrNotFound, code)
}

func (t *fakeTx) GetUse(ctx context.Context, codeID, userID int64) (*domain.RedemptionUse, error) {
	for _, u := range t.uses {
		if u.CodeID == codeID && u.UserID == userID {
			cc := *u
			return &cc, nil
		}
	}
	return nil, fmt.Errorf("%w: code_id=%d user_id=%d", repository.ErrNotFound, codeID, userID)
}

func (t *fakeTx) UpdateUserBalance(ctx context.Context, userID, delta int64) error {
	u, ok := t.users[userID]
	if !ok {
		return missingErr(userID)
	}
	u.Balance += delta
	return nil
}

func (t *fakeTx) UpdateUserMaxConcurrency(ctx context.Context, userID int64, value int) error {
	u, ok := t.users[userID]
	if !ok {
		return missingErr(userID)
	}
	if u.MaxConcurrency == 0 {
		u.MaxConcurrency = value
	} else {
		u.MaxConcurrency += value
	}
	return nil
}

// CreateUser 事务内建用户（镜像 fakeStore.CreateUser）。
func (t *fakeTx) CreateUser(ctx context.Context, u *domain.User) (*domain.User, error) {
	u.ID = t.nextID
	t.nextID++
	c := *u
	t.users[u.ID] = &c
	return &c, nil
}

// GetUser 事务内读用户（兑换读回余额；缺失 → ErrNotFound 包装）。
func (t *fakeTx) GetUser(ctx context.Context, id int64) (*domain.User, error) {
	u, ok := t.users[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *u
	return &c, nil
}

// UpdateUser 事务内条件更新（镜像 fakeStore.UpdateUser：旧值不满足 → ErrConflict）。
func (t *fakeTx) UpdateUser(ctx context.Context, p *repository.UserPatch) (*domain.User, error) {
	cur, ok := t.users[p.ID]
	if !ok {
		return nil, missingErr(p.ID)
	}
	if p.MaxConcurrency != nil {
		if p.OldMaxConcurrency == nil || cur.MaxConcurrency != *p.OldMaxConcurrency {
			return nil, fmt.Errorf("%w: id=%d max_concurrency changed", repository.ErrConflict, p.ID)
		}
		cur.MaxConcurrency = *p.MaxConcurrency
	}
	if p.Balance != nil {
		if p.OldBalance == nil || cur.Balance != *p.OldBalance {
			return nil, fmt.Errorf("%w: id=%d balance changed", repository.ErrConflict, p.ID)
		}
		cur.Balance = *p.Balance
	}
	if p.Role != nil {
		cur.Role = *p.Role
	}
	if p.Status != nil {
		cur.Status = *p.Status
	}
	c := *cur
	return &c, nil
}

// CreateBalanceLog 事务内写入余额变动记录（暂存）。
func (t *fakeTx) CreateBalanceLog(ctx context.Context, l *domain.BalanceLog) error {
	c := *l
	c.ID = t.nextID
	t.nextID++
	t.balanceLogs = append(t.balanceLogs, &c)
	return nil
}

func (t *fakeTx) CreateTempBalance(ctx context.Context, userID int64, amount int64, expiresAt *time.Time, note *string) error {
	t.temps = append(t.temps, &fakeTempRow{UserID: userID, Amount: amount, ExpiresAt: expiresAt, Note: note})
	return nil
}

func (t *fakeTx) CreateUse(ctx context.Context, use *domain.RedemptionUse) error {
	for _, u := range t.uses {
		if u.CodeID == use.CodeID && u.UserID == use.UserID {
			return fmt.Errorf("%w: code_id=%d user_id=%d", repository.ErrConflict, use.CodeID, use.UserID)
		}
	}
	c := *use
	c.ID = t.nextID
	t.nextID++
	t.uses[c.ID] = &c
	return nil
}

func (t *fakeTx) IncrementUsed(ctx context.Context, codeID int64) (bool, error) {
	c, ok := t.codes[codeID]
	if !ok {
		return false, nil
	}
	if c.UsedCount >= c.MaxUses {
		return false, nil
	}
	c.UsedCount++
	return true, nil
}

// --- 组授予（tx 面扩展，语义镜像 fakeStore 对应方法） ---

func (t *fakeTx) GrantGroup(ctx context.Context, groupID, userID int64) error {
	if !slices.Contains(t.assign[groupID], userID) {
		t.assign[groupID] = append(t.assign[groupID], userID)
	}
	return nil
}

func (t *fakeTx) RevokeGroup(ctx context.Context, groupID, userID int64) error {
	t.assign[groupID] = slices.DeleteFunc(t.assign[groupID], func(u int64) bool { return u == userID })
	delete(t.assignMult, [2]int64{groupID, userID})
	return nil
}

// SetAssignmentMultiplier 设置/清除该用户在该组的专属价格倍率（
// 按组；nil = 清除为未设置 → 回退组倍率）。
func (t *fakeTx) SetAssignmentMultiplier(ctx context.Context, groupID, userID int64, m *int) error {
	if !slices.Contains(t.assign[groupID], userID) {
		return missingErr(userID) // 授予行必须已存在（service 先 Grant 再 Set）
	}
	t.assignMult[[2]int64{groupID, userID}] = m
	return nil
}

func (t *fakeTx) ListAssignmentsByGroup(ctx context.Context, groupID int64) ([]*domain.GroupAssignment, error) {
	var out []*domain.GroupAssignment
	for _, u := range t.assign[groupID] {
		out = append(out, &domain.GroupAssignment{
			GroupID: groupID, UserID: u,
			PriceMultiplier: t.assignMult[[2]int64{groupID, u}],
		})
	}
	return out, nil
}

func (t *fakeTx) ListAssignmentsByUser(ctx context.Context, userID int64) ([]*domain.GroupAssignment, error) {
	var out []*domain.GroupAssignment
	for gid, users := range t.assign {
		for _, u := range users {
			if u == userID {
				out = append(out, &domain.GroupAssignment{
					GroupID: gid, UserID: userID,
					PriceMultiplier: t.assignMult[[2]int64{gid, userID}],
				})
			}
		}
	}
	return out, nil
}

func (f *fakeStore) CreateCodes(ctx context.Context, codes []*domain.RedemptionCode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range codes {
		for _, e := range f.codes {
			if e.Code == c.Code {
				return fmt.Errorf("%w: code 唯一冲突（批量插入全败）", repository.ErrConflict)
			}
		}
		c.ID = f.nextID // 回填 id（响应 {codes: [...]} 需完整可用）
		f.nextID++
		cc := *c
		f.codes[cc.ID] = &cc
	}
	return nil
}

func (f *fakeStore) GetByCode(ctx context.Context, code string) (*domain.RedemptionCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.codes {
		if c.Code == code {
			cc := *c
			return &cc, nil
		}
	}
	return nil, fmt.Errorf("%w: code=%q", repository.ErrNotFound, code)
}

func (f *fakeStore) GetCode(ctx context.Context, id int64) (*domain.RedemptionCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.codes[id]
	if !ok {
		return nil, missingErr(id)
	}
	cc := *c
	return &cc, nil
}

func (f *fakeStore) ListCodes(ctx context.Context, q repository.ListQuery, typ *domain.RedemptionType, status *domain.RedemptionStatus) ([]*domain.RedemptionCode, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.RedemptionCode
	for _, c := range f.codes {
		if typ != nil && c.Type != *typ {
			continue
		}
		if status != nil && c.Status != *status {
			continue
		}
		cc := *c
		out = append(out, &cc)
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) ListCodeUses(ctx context.Context, codeID int64, q repository.ListQuery) ([]*domain.RedemptionUse, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.RedemptionUse
	for _, u := range f.uses {
		if u.CodeID != codeID {
			continue
		}
		c := *u
		out = append(out, &c)
	}
	// 镜像真实 repo 缺省排序（sort=id, order=desc）——offset 翻页需确定性顺序。
	slices.SortFunc(out, func(a, b *domain.RedemptionUse) int { return cmp.Compare(b.ID, a.ID) })
	total := len(out)
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	if q.Offset >= total {
		out = nil
	} else if end := q.Offset + q.Limit; end < total {
		out = out[q.Offset:end]
	} else {
		out = out[q.Offset:]
	}
	return out, int64(total), nil
}

// ListUsesByUser 某用户的兑换记录（/api/user/redemptions）：use + 码联查（码的
// type/remark 随记录返回，对齐真实 repo 的 WithCode 边）。
func (f *fakeStore) ListUsesByUser(ctx context.Context, userID int64, q repository.ListQuery) ([]*domain.RedemptionRecord, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.RedemptionRecord
	for _, u := range f.uses {
		if u.UserID != userID {
			continue
		}
		rec := &domain.RedemptionRecord{
			ID: u.ID, CodeID: u.CodeID, Value: u.Value,
			ResourceExpiresAt: u.ResourceExpiresAt, CreatedAt: u.CreatedAt,
		}
		if code, ok := f.codes[u.CodeID]; ok {
			rec.Code = code.Code
			rec.CodeType = code.Type
			rec.Remark = code.Remark
		}
		out = append(out, rec)
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) GetUse(ctx context.Context, codeID, userID int64) (*domain.RedemptionUse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.uses {
		if u.CodeID == codeID && u.UserID == userID {
			c := *u
			return &c, nil
		}
	}
	return nil, fmt.Errorf("%w: code_id=%d user_id=%d", repository.ErrNotFound, codeID, userID)
}

func (f *fakeStore) CreateUse(ctx context.Context, use *domain.RedemptionUse) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, u := range f.uses {
		if u.CodeID == use.CodeID && u.UserID == use.UserID {
			return fmt.Errorf("%w: code_id=%d user_id=%d", repository.ErrConflict, use.CodeID, use.UserID)
		}
	}
	c := *use
	c.ID = f.nextID
	f.nextID++
	f.uses[c.ID] = &c
	return nil
}

func (f *fakeStore) IncrementUsed(ctx context.Context, codeID int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.codes[codeID]
	if !ok {
		return false, nil
	}
	if c.UsedCount >= c.MaxUses {
		return false, nil
	}
	c.UsedCount++
	return true, nil
}

func (f *fakeStore) DeactivateCodes(ctx context.Context, ids []int64) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(ids) == 0 {
		return 0, nil
	}
	var n int64
	for _, id := range ids {
		c, ok := f.codes[id]
		if !ok {
			continue
		}
		if c.Status == domain.RedemptionStatusDisabled {
			continue
		}
		c.Status = domain.RedemptionStatusDisabled
		n++
	}
	return n, nil
}

// --- 原子资源更新（UserStore 扩展） ---

func (f *fakeStore) UpdateUserBalance(ctx context.Context, userID, delta int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[userID]
	if !ok {
		return missingErr(userID)
	}
	u.Balance += delta
	return nil
}

func (f *fakeStore) UpdateUserMaxConcurrency(ctx context.Context, userID int64, value int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.users[userID]
	if !ok {
		return missingErr(userID)
	}
	if u.MaxConcurrency == 0 {
		u.MaxConcurrency = value
	} else {
		u.MaxConcurrency += value
	}
	return nil
}

// --- 模型价格（service.PricingStore 计费价格来源） ---

// UpsertFromLiteLLM 模拟批量 upsert + manual 行级互斥（已存在 manual 行不覆盖、
// 不计入更新数；source 恒 litellm）。

// UpsertManual 模拟手动设价（可接管 litellm 行；返回副本）。可选字段
// （cache 价 + 矩阵 22 列）：nil = 不设价（NULL 语义）；非 nil = 设价。

// DeleteManual 模拟删除：仅 source=manual 可删（litellm 行 → ErrConflict）；
// 不存在 → ErrNotFound。

// ListPricing 模拟列表：source/provider/model 筛选 + model 排序 + 分页。

// GetPricing 模拟按 model 取行（缺失 → repository.ErrNotFound）。

// --- 图片生成价格（service.PricingStore 双线；与文本价同款模拟语义） ---

// UpsertImageFromLiteLLM 模拟批量 upsert + manual 行级互斥（已存在 manual 行
// 不覆盖、不计入更新数；source 恒 litellm）。

// UpsertImageManual 模拟手动设图价格（可接管 litellm 行；返回副本）。

// DeleteImageManual 模拟删除：仅 source=manual 可删（litellm 行 → ErrConflict）；
// 不存在 → ErrNotFound。

// ListImagePrice 模拟列表：source/provider/model 筛选 + model 排序 + 分页。

// GetImagePrice 模拟按 model 取行（缺失 → repository.ErrNotFound）。

// --- 按单元计费功能类价格（价格表三件套；与文本价/image 价同款模拟语义） ---

// UpsertFunctionFromLiteLLM 模拟批量 upsert + manual 行级互斥（已存在 manual
// 行不覆盖、不计入更新数；source 恒 litellm）。

// UpsertFunctionManual 模拟手动设按单元价（可接管 litellm 行；返回副本）。

// DeleteFunctionManual 模拟删除：仅 source=manual 可删（litellm 行 → ErrConflict）；
// 不存在 → ErrNotFound。

// ListFunctionPrice 模拟列表：source/provider/model 筛选 + model 排序 + 分页。

// GetFunctionPrice 模拟按 model 取行（缺失 → repository.ErrNotFound）。

func (f *fakeStore) UpsertPriceEntriesFromLiteLLM(_ context.Context, rows []*domain.PriceEntry) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range rows {
		if cur, ok := f.priceEntries[r.Model]; ok && cur.Source == domain.PricingSourceManual {
			continue
		}
		f.priceEntries[r.Model] = r
		n++
	}
	return n, nil
}
func (f *fakeStore) UpsertPriceVariantsFromLiteLLM(_ context.Context, variants []*domain.PriceVariant) (int, error) {
	byModel := map[string][]*domain.PriceVariant{}
	for _, v := range variants {
		byModel[v.Model] = append(byModel[v.Model], v)
	}
	total := 0
	for m, lst := range byModel {
		f.priceVariants[m] = lst
		total += len(lst)
	}
	return total, nil
}
func (f *fakeStore) UpsertPriceEntryManual(_ context.Context, m *repository.PriceEntryManual) (*domain.PriceEntry, error) {
	pe := &domain.PriceEntry{Model: m.Model, Mode: m.Mode, InputPerM: m.InputPerM, OutputPerM: m.OutputPerM, CacheReadPerM: m.CacheReadPerM, CacheWritePerM: m.CacheWritePerM, CacheWrite1hPerM: m.CacheWrite1hPerM, PricePerCall: m.PricePerCall, ImgInTokPerM: m.ImgInTokPerM, ImgOutTokPerM: m.ImgOutTokPerM, PricePerImage: m.PricePerImage, Source: domain.PricingSourceManual}
	f.priceEntries[m.Model] = pe
	return pe, nil
}
func (f *fakeStore) DeletePriceEntryManual(_ context.Context, model string) error {
	if _, ok := f.priceEntries[model]; !ok {
		return fmt.Errorf("%w: model=%q", repository.ErrNotFound, model)
	}
	if f.priceEntries[model].Source != domain.PricingSourceManual {
		return fmt.Errorf("%w: model=%q source=litellm", repository.ErrConflict, model)
	}
	delete(f.priceEntries, model)
	delete(f.priceVariants, model)
	return nil
}
func (f *fakeStore) ListPriceEntries(_ context.Context, q repository.ListQuery, source *domain.PricingSource, mode *domain.PriceMode, provider *string, model string) ([]*domain.PriceEntry, int64, error) {
	var all []*domain.PriceEntry
	for _, e := range f.priceEntries {
		if source != nil && e.Source != *source {
			continue
		}
		if mode != nil && e.Mode != *mode {
			continue
		}
		if provider != nil && (e.Provider == nil || *e.Provider != *provider) {
			continue
		}
		if model != "" && !strings.Contains(strings.ToLower(e.Model), strings.ToLower(model)) {
			continue
		}
		all = append(all, e)
	}
	return all, int64(len(all)), nil
}
func (f *fakeStore) GetPriceEntry(_ context.Context, model string) (*domain.PriceEntry, error) {
	if f.priceEntryErr != nil {
		return nil, f.priceEntryErr // 注入普通存储错误（PUT 的 ④ GetPriceEntry 失败 → 500）
	}
	if e, ok := f.priceEntries[model]; ok {
		return e, nil
	}
	return nil, fmt.Errorf("%w: model=%q", repository.ErrNotFound, model)
}
func (f *fakeStore) ListPriceVariants(_ context.Context, model string) ([]*domain.PriceVariant, error) {
	return f.priceVariants[model], nil
}
func (f *fakeStore) ListAllPriceVariants(_ context.Context) ([]*domain.PriceVariant, error) {
	var all []*domain.PriceVariant
	for _, lst := range f.priceVariants {
		all = append(all, lst...)
	}
	return all, nil
}
func (f *fakeStore) ReplacePriceVariants(_ context.Context, model string, variants []*domain.PriceVariant) ([]*domain.PriceVariant, error) {
	for _, v := range variants {
		if v.MultBP == nil && v.SetInputPerM == nil && v.SetOutputPerM == nil {
			return nil, fmt.Errorf("variant seq %d requires at least one effect", v.Seq)
		}
	}
	f.priceVariants[model] = variants
	return variants, nil
}

func (f *fakeStore) ManualEntryModels(_ context.Context) ([]string, error) {
	var out []string
	for _, e := range f.priceEntries {
		if e.Source == domain.PricingSourceManual {
			out = append(out, e.Model)
		}
	}
	return out, nil
}

func emailCodeKeyHandler(email, purpose string) string { return email + "|" + purpose }

func (f *fakeStore) GetEmailTemplate(ctx context.Context, purpose string) (*domain.EmailTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.emailTemplates[purpose]; ok {
		c := *t
		return &c, nil
	}
	return nil, nil
}
func (f *fakeStore) ListEmailTemplates(ctx context.Context) ([]*domain.EmailTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.EmailTemplate
	for _, t := range f.emailTemplates {
		c := *t
		out = append(out, &c)
	}
	return out, nil
}
func (f *fakeStore) UpsertEmailTemplate(ctx context.Context, purpose, subject, bodyText string) (*domain.EmailTemplate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t := &domain.EmailTemplate{Purpose: domain.EmailTemplatePurpose(purpose), Subject: subject, BodyText: bodyText, UpdatedAt: time.Now()}
	f.emailTemplates[purpose] = t
	c := *t
	return &c, nil
}
func (f *fakeStore) DeleteEmailTemplate(ctx context.Context, purpose string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.emailTemplates[purpose]; !ok {
		return fmt.Errorf("%w: purpose=%s", repository.ErrNotFound, purpose)
	}
	delete(f.emailTemplates, purpose)
	return nil
}
func (f *fakeStore) GetEmailCode(ctx context.Context, email, purpose string) (*domain.EmailCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.emailCodes[emailCodeKeyHandler(email, purpose)]; ok {
		cc := *c
		return &cc, nil
	}
	return nil, nil
}
func (f *fakeStore) UpsertEmailCode(ctx context.Context, email, purpose, sha256 string, expiresAt time.Time) (*domain.EmailCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := emailCodeKeyHandler(email, purpose)
	now := time.Now()
	if existing, ok := f.emailCodes[key]; ok {
		existing.CodeSHA256 = sha256
		existing.ExpiresAt = expiresAt
		existing.Attempts = 0
		existing.UpdatedAt = now
		cc := *existing
		return &cc, nil
	}
	c := &domain.EmailCode{ID: f.nextID, Email: email, Purpose: domain.EmailCodePurpose(purpose), CodeSHA256: sha256, ExpiresAt: expiresAt, Attempts: 0, CreatedAt: now, UpdatedAt: now}
	f.nextID++
	f.emailCodes[key] = c
	cc := *c
	return &cc, nil
}
func (f *fakeStore) IncrementEmailCodeAttempts(ctx context.Context, email, purpose string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := emailCodeKeyHandler(email, purpose)
	c, ok := f.emailCodes[key]
	if !ok {
		return 0, fmt.Errorf("%w: email=%s purpose=%s", repository.ErrNotFound, email, purpose)
	}
	c.Attempts++
	c.UpdatedAt = time.Now()
	return c.Attempts, nil
}
func (f *fakeStore) DeleteEmailCode(ctx context.Context, email, purpose string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := emailCodeKeyHandler(email, purpose)
	if _, ok := f.emailCodes[key]; !ok {
		return fmt.Errorf("%w: email=%s purpose=%s", repository.ErrNotFound, email, purpose)
	}
	delete(f.emailCodes, key)
	return nil
}

// --- SupplierStore fake（spec 2026-10-09 §6.1/§6.2）---

func (f *fakeStore) SupplierOverview(_ context.Context, _ int64) (*domain.SupplierOverview, error) {
	return &domain.SupplierOverview{ShareBp: 1000, FreezeHours: 24}, nil
}

func (f *fakeStore) SupplierChunks(_ context.Context, _ int64, _, _ int) ([]domain.SupplierChunk, int64, error) {
	return nil, 0, nil
}

func (f *fakeStore) SupplierEarnings(_ context.Context, _ int64, _, _ int) ([]domain.SupplierEarning, int64, error) {
	return nil, 0, nil
}

func (f *fakeStore) ListSupplierSettlements(_ context.Context, _ int64, _, _ int) ([]*domain.SupplierSettlement, int64, error) {
	return nil, 0, nil
}

func (f *fakeStore) ApplySettlement(_ context.Context, req domain.ApplySettlementRequest, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	return &domain.SupplierSettlement{
		ID: 1, SupplierUserID: req.SupplierUID, Kind: req.Kind, AmountMillis: req.AmountMillis,
		Status: domain.SettlementPending, Revision: 1, RequestKey: req.RequestKey, RequestedOperator: req.OperatorUID,
	}, nil
}

// --- SupplierAdminStore 替身（spec 2026-10-09 §6.3/§6.5）：仅满足接口，行为由
// fakeSupplierAdminStore 注入（nil = 返回空/未找到）。---

func (f *fakeStore) ListSupplierSettlementsAdmin(_ context.Context, _ domain.SupplierSettlementFilter, _, _ int) ([]*domain.SupplierSettlement, int64, error) {
	if f.supplierAdmin == nil {
		return nil, 0, nil
	}
	return f.supplierAdmin.ListSupplierSettlementsAdmin()
}

func (f *fakeStore) ListSupplierBalances(_ context.Context, _, _ int) ([]domain.SupplierBalance, int64, error) {
	if f.supplierAdmin == nil {
		return nil, 0, nil
	}
	return f.supplierAdmin.ListSupplierBalances()
}

func (f *fakeStore) PatchSupplierBalance(_ context.Context, uid int64, p domain.SupplierBalancePatch) (*domain.SupplierBalance, error) {
	if f.supplierAdmin == nil {
		return nil, repository.ErrNotFound
	}
	return f.supplierAdmin.PatchSupplierBalance(uid, p)
}

func (f *fakeStore) ApproveSettlement(_ context.Context, id, rev int64, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if f.supplierAdmin == nil {
		return nil, repository.ErrNotFound
	}
	return f.supplierAdmin.Mutate(id, rev, domain.SettlementApproved, actor)
}

func (f *fakeStore) RejectSettlement(_ context.Context, id, rev int64, _ *string, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	if f.supplierAdmin == nil {
		return nil, repository.ErrNotFound
	}
	return f.supplierAdmin.Mutate(id, rev, domain.SettlementRejected, domain.FundsActor{})
}

func (f *fakeStore) ClaimSettlement(_ context.Context, id, rev, _ int64, _ domain.SupplierPayeeSnapshot, _ domain.SupplierRiskEvidence, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	if f.supplierAdmin == nil {
		return nil, repository.ErrNotFound
	}
	return f.supplierAdmin.Mutate(id, rev, domain.SettlementPaying, domain.FundsActor{})
}

func (f *fakeStore) ConfirmFailedSettlement(_ context.Context, id, rev int64, _ domain.SupplierPayoutFailureConfirmation, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	if f.supplierAdmin == nil {
		return nil, repository.ErrNotFound
	}
	return f.supplierAdmin.Mutate(id, rev, domain.SettlementApproved, domain.FundsActor{})
}

func (f *fakeStore) PaidSettlement(_ context.Context, id, rev int64, _ string, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	if f.supplierAdmin == nil {
		return nil, repository.ErrNotFound
	}
	return f.supplierAdmin.Mutate(id, rev, domain.SettlementPaid, domain.FundsActor{})
}

func (f *fakeStore) AdminApplySettlement(_ context.Context, req domain.ApplySettlementRequest, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	if f.supplierAdmin == nil {
		return nil, repository.ErrNotFound
	}
	return f.supplierAdmin.AdminApply(req)
}

// fakeSupplierAdminStore 管理面结算替身状态（nil = 未启用）。
type fakeSupplierAdminStore struct {
	settlements []*domain.SupplierSettlement
	balances    map[int64]*domain.SupplierBalance
}

func (s *fakeSupplierAdminStore) ListSupplierSettlementsAdmin() ([]*domain.SupplierSettlement, int64, error) {
	return s.settlements, int64(len(s.settlements)), nil
}

func (s *fakeSupplierAdminStore) ListSupplierBalances() ([]domain.SupplierBalance, int64, error) {
	out := make([]domain.SupplierBalance, 0, len(s.balances))
	for _, b := range s.balances {
		out = append(out, *b)
	}
	return out, int64(len(out)), nil
}

func (s *fakeSupplierAdminStore) PatchSupplierBalance(uid int64, p domain.SupplierBalancePatch) (*domain.SupplierBalance, error) {
	b, ok := s.balances[uid]
	if !ok {
		return nil, repository.ErrNotFound
	}
	if p.ShareBp != nil {
		v := *p.ShareBp
		b.ShareBp = &v
	} else if p.ClearShareBp {
		b.ShareBp = nil
	}
	if p.FreezeHours != nil {
		v := *p.FreezeHours
		b.FreezeHours = &v
	} else if p.ClearFreezeHours {
		b.FreezeHours = nil
	}
	cp := *b
	return &cp, nil
}

func (s *fakeSupplierAdminStore) Mutate(id, rev int64, status domain.SupplierSettlementStatus, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	for _, x := range s.settlements {
		if x.ID != id {
			continue
		}
		if x.Revision != rev {
			return nil, repository.ErrStaleRevision
		}
		x.Status = status
		x.Revision++
		return x, nil
	}
	return nil, repository.ErrNotFound
}

func (s *fakeSupplierAdminStore) AdminApply(req domain.ApplySettlementRequest) (*domain.SupplierSettlement, error) {
	if _, ok := s.balances[req.SupplierUID]; !ok {
		return nil, repository.ErrNotFound
	}
	x := &domain.SupplierSettlement{ID: int64(len(s.settlements) + 1), SupplierUserID: req.SupplierUID,
		Kind: req.Kind, AmountMillis: req.AmountMillis, Status: domain.SettlementPending, Revision: 1,
		RequestKey: req.RequestKey, RequestedOperator: req.OperatorUID, Note: req.Note}
	s.settlements = append(s.settlements, x)
	return x, nil
}

// --- 出口代理条目（spec-proxy-pool M1b） ---
//
// handler 测试目前不触代理端点（/proxies 属 M1c），但 service.Store 已并入
// ProxyStore ⇒ 替身必须补齐：缺一即编译失败，这正是「新增 Store 面必须有意接线」
// 的门禁形状。语义与 service 侧 fakeStore 同：软删只置 deletedAt，读面按同一谓词
// 过滤（钉「软删 = 不存在」）；全量更新不写探测三列（WriteProxyProbe 独占）。

// fakeProxyRow 代理条目替身：domain.Proxy + 软删标记。
type fakeProxyRow struct {
	p         domain.Proxy
	deletedAt *time.Time
}

// proxyOwnerVisible 镜像真实仓库的 proxyOwnerPred（spec-proxy-pool §3.6）：管理面
// （无 scope）看全部；供应商面只看 `owner_uid == scope.OwnerUID`——平台代理（NULL）
// 在任何 Set 作用域下都不可见（平台池不是公共池）。
func proxyOwnerVisible(ctx context.Context, p domain.Proxy) bool {
	scope := domain.AccountScopeFrom(ctx)
	if !scope.Set {
		return true
	}
	return p.OwnerUID != nil && *p.OwnerUID == scope.OwnerUID
}

func (f *fakeStore) CreateProxy(ctx context.Context, in repository.ProxyCreate) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 名字唯一的**语义**不在本层（C2/S8）：唯一域 = 每归属，由仓储的部分唯一索引
	// 裁决（门禁 TestPGProxyNameUnique）。替身只保留「冲突 ⇒ 错误」这条缝，供用例
	// 注入 repository.ErrConflict 验证 handler 的 409 映射。
	if f.proxyCreateErr != nil {
		return 0, f.proxyCreateErr
	}
	p := domain.Proxy{
		Name: in.Name, Scheme: in.Scheme, Host: in.Host, Port: in.Port,
		Enabled: in.Enabled, Remark: in.Remark,
		Username: in.Username, Password: in.Password,
	}
	// 归属由作用域钉死（镜像真实仓库与 service 侧替身，spec §3.6）：这条**保留**——
	// 它测的是「作用域中间件 + 直调 → 仓储谓词」的接缝，不是数据库。
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		owner := scope.OwnerUID
		p.OwnerUID = &owner
	}
	p.ID = f.nextID
	f.nextID++
	f.proxies[p.ID] = &fakeProxyRow{p: p}
	return p.ID, nil
}

func (f *fakeStore) ListProxies(ctx context.Context, q *repository.ListQuery) ([]domain.Proxy, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]int64, 0, len(f.proxies))
	for id := range f.proxies {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]domain.Proxy, 0, len(ids))
	for _, id := range ids {
		if row := f.proxies[id]; row.deletedAt == nil && proxyOwnerVisible(ctx, row.p) {
			out = append(out, row.p)
		}
	}
	if q != nil {
		slices.Reverse(out)
		return paginate(out, *q), int64(len(out)), nil
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) GetProxy(ctx context.Context, id int64) (domain.Proxy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.proxies[id]
	// 越域与不存在**不可区分**（一律 missing），镜像真实仓库的 WHERE 谓词。
	if !ok || row.deletedAt != nil || !proxyOwnerVisible(ctx, row.p) {
		return domain.Proxy{}, missingErr(id)
	}
	return row.p, nil
}

// LookupProxyForBinding 跨 scope 读取（镜像真实仓库：判「能不能绑」而非「能不能看」）。
func (f *fakeStore) LookupProxyForBinding(ctx context.Context, id int64) (repository.ProxyBindingInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.proxies[id]
	if !ok || row.deletedAt != nil {
		return repository.ProxyBindingInfo{}, missingErr(id)
	}
	// 成功返回 = 行存活；字段只给归属（可用性不参与绑定判据，见 ProxyRepo 注释）。
	return repository.ProxyBindingInfo{OwnerUID: row.p.OwnerUID}, nil
}

func (f *fakeStore) UpdateProxy(ctx context.Context, in repository.ProxyUpdate) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.proxies[in.ID]
	if !ok || row.deletedAt != nil || !proxyOwnerVisible(ctx, row.p) {
		return missingErr(in.ID)
	}
	// 改名撞同归属已有 name ⇒ 409 同样由仓储裁决（C2/S8），这里只暴露注入点。
	if f.proxyUpdateErr != nil {
		return f.proxyUpdateErr
	}
	// 从当前行出发，只覆盖 DTO 里的可写列：归属、探测三列、时间戳不在 DTO 里，
	// 因此**不可能**被这次更新改写（不再需要「先赋值再还原」那一套）。
	next := row.p
	next.Name = in.Name
	next.Scheme = in.Scheme
	next.Host = in.Host
	next.Port = in.Port
	next.Enabled = in.Enabled
	next.Remark = in.Remark
	// 凭据三态（镜像真实仓库：nil = 该列不进 SET ⇒ 保持旧值），两列同规矩。
	if in.Credential.Username != nil {
		next.Username = *in.Credential.Username
	}
	if in.Credential.Password != nil {
		next.Password = *in.Credential.Password
	}
	row.p = next
	return nil
}

func (f *fakeStore) DeleteProxy(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.proxies[id]
	if !ok || row.deletedAt != nil || !proxyOwnerVisible(ctx, row.p) {
		return missingErr(id)
	}
	now := time.Now()
	row.deletedAt = &now
	// 解绑连坐**不在本层**（C2/S8）：范围随归属（私池只解绑其主自己的账号，平台代理
	// 解绑所有引用）是仓储同事务的职责，门禁 TestPGDeletePrivateProxyUnbindScope。
	return nil
}

func (f *fakeStore) WriteProxyProbe(ctx context.Context, id int64, at time.Time, ok bool, errText, ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, exists := f.proxies[id]
	if !exists || row.deletedAt != nil || !proxyOwnerVisible(ctx, row.p) {
		return missingErr(id)
	}
	row.p.LastProbeAt = &at
	row.p.LastProbeOK = ok
	row.p.LastProbeError = errText
	// 出口 IP 与 ok 互不覆盖（spec §3.3）：第二段失败时调用方传 ""，必须**清掉**上一次的值，
	// 否则旧 IP 会冒充本次结论。四列同一次整行覆盖写。
	row.p.LastProbeIP = ip
	return nil
}

// --- 支付订单（spec 支付网关 §4-1/§4-4；语义与 service 包 fake 对齐） ---

// errQueue 依次吐出注入错误的 FIFO（fakeStore 持指针、fakeTx 共享，故跨多次
// 事务重试的注入编排成立）。
type errQueue struct{ errs []error }

func newErrQueue(errs ...error) *errQueue { return &errQueue{errs: errs} }

func (q *errQueue) next() error {
	if q == nil || len(q.errs) == 0 {
		return nil
	}
	err := q.errs[0]
	q.errs = q.errs[1:]
	return err
}

func cloneOrderMap(m map[int64]*domain.Order) map[int64]*domain.Order {
	out := make(map[int64]*domain.Order, len(m))
	for k, v := range m {
		out[k] = repotest.RawOrder(v)
	}
	return out
}

func (t *fakeTx) LockOrderByOutTradeNo(ctx context.Context, outTradeNo string) (*domain.Order, error) {
	if err := t.orderErrs.next(); err != nil {
		return nil, err
	}
	for _, o := range t.orders {
		if o.OutTradeNo == outTradeNo {
			return repotest.EntOrder(o), nil
		}
	}
	return nil, fmt.Errorf("%w: out_trade_no=%q", repository.ErrNotFound, outTradeNo)
}

func (t *fakeTx) MarkOrderPaid(ctx context.Context, id, codeID int64, tradeNo string, rawNotify *string) error {
	if t.markPaidErr != nil {
		return t.markPaidErr
	}
	o, ok := t.orders[id]
	if !ok || o.Status != domain.OrderStatusPending {
		return fmt.Errorf("%w: order id=%d is not pending", repository.ErrConflict, id)
	}
	now := time.Now()
	o.Status = domain.OrderStatusPaid
	o.RedemptionCodeID = &codeID
	o.TradeNo = &tradeNo
	if rawNotify != nil {
		raw := *rawNotify
		o.RawNotify = &raw
	} else {
		o.RawNotify = nil
	}
	o.PaidAt = &now
	return nil
}

// --- 支付账户 / 渠道（spec 支付网关 v2 §3-1/§3-2/§10-3）---
//
// 内存替身必须复刻**四条** repo 不变量，否则 B 批用例会假绿：
// key 唯一、`(provider, merchant_ref)` 唯一、config 变更 `config_revision++`
// （配置缓存的失效键）、`MerchantRef` 只读（变 → repository.ErrMerchantRefImmutable）。
//
// 命名带 Payment 前缀是硬要求：本替身已实现上游账号集的 CreateAccount /
// GetAccount / ListAccounts（名字相同、参数不同），Go 不允许同类型重载。
func (f *fakeStore) CreatePaymentAccount(_ context.Context, a *domain.PaymentAccount) (*domain.PaymentAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, dup := f.paymentAccounts[a.Key]; dup {
		return nil, fmt.Errorf("%w: payment account key=%q", repository.ErrConflict, a.Key)
	}
	for _, existing := range f.paymentAccounts {
		if existing.Provider == a.Provider && existing.MerchantRef == a.MerchantRef {
			return nil, fmt.Errorf("%w: provider=%q merchant_ref=%q", repository.ErrConflict, a.Provider, a.MerchantRef)
		}
	}
	row := *a
	row.ID = f.nextID
	f.nextID++
	if row.ConfigRevision <= 0 {
		row.ConfigRevision = 1
	}
	now := time.Now()
	row.CreatedAt, row.UpdatedAt = now, now
	f.paymentAccounts[row.Key] = &row
	out := row
	return &out, nil
}

func (f *fakeStore) GetPaymentAccountByKey(_ context.Context, key string) (*domain.PaymentAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.paymentAccounts[key]
	if !ok {
		return nil, fmt.Errorf("%w: payment account key=%q", repository.ErrNotFound, key)
	}
	out := *row
	return &out, nil
}

func (f *fakeStore) ListPaymentAccounts(_ context.Context) ([]*domain.PaymentAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.PaymentAccount, 0, len(f.paymentAccounts))
	for _, row := range f.paymentAccounts {
		c := *row
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.PaymentAccount) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (f *fakeStore) UpdatePaymentAccount(_ context.Context, key string, upd repository.AccountUpdate) (*domain.PaymentAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.paymentAccounts[key]
	if !ok {
		return nil, fmt.Errorf("%w: payment account key=%q", repository.ErrNotFound, key)
	}
	if upd.Config != nil {
		if upd.MerchantRef == "" {
			return nil, fmt.Errorf("%w: config update requires merchant_ref", repository.ErrInvalidInput)
		}
		if upd.MerchantRef != row.MerchantRef {
			return nil, fmt.Errorf("%w: key=%q current=%q new=%q", repository.ErrMerchantRefImmutable,
				key, row.MerchantRef, upd.MerchantRef)
		}
		row.Config = upd.Config
		row.ConfigRevision++
	}
	if upd.DisplayName != nil {
		row.DisplayName = *upd.DisplayName
	}
	if upd.Priority != nil {
		row.Priority = *upd.Priority
	}
	if upd.Enabled != nil {
		row.Enabled = *upd.Enabled
	}
	row.UpdatedAt = time.Now()
	out := *row
	return &out, nil
}

func (f *fakeStore) SoftDeletePaymentAccount(_ context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.paymentAccounts[key]
	if !ok {
		return fmt.Errorf("%w: payment account key=%q", repository.ErrNotFound, key)
	}
	row.Enabled = false // 软停：行永不删除（N30），重复 DELETE 幂等
	return nil
}

func (f *fakeStore) UpsertPaymentChannel(_ context.Context, accountID int64, ch *domain.PaymentChannel) (*domain.PaymentChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paymentChannels[accountID] == nil {
		f.paymentChannels[accountID] = make(map[string]*domain.PaymentChannel)
	}
	c := *ch
	c.AccountID = accountID
	if existing, ok := f.paymentChannels[accountID][ch.PayType]; ok {
		c.ID = existing.ID
		c.CreatedAt = existing.CreatedAt
	} else {
		c.ID = f.nextID
		f.nextID++
		c.CreatedAt = time.Now()
	}
	c.UpdatedAt = time.Now()
	f.paymentChannels[accountID][ch.PayType] = &c
	out := c
	return &out, nil
}

func (f *fakeStore) DeletePaymentChannel(_ context.Context, accountID int64, payType string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.paymentChannels[accountID], payType) // 幂等
	return nil
}

func (f *fakeStore) ListPaymentChannels(_ context.Context, accountID int64) ([]*domain.PaymentChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.PaymentChannel, 0, len(f.paymentChannels[accountID]))
	for _, row := range f.paymentChannels[accountID] {
		c := *row
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.PaymentChannel) int { return cmp.Compare(a.PayType, b.PayType) })
	return out, nil
}

// ListAllPaymentChannels 全量渠道（§19-2 / P56 的取数口）：account_id 升序铺开，
// 每账户内保持 pay_type 升序（与 repository 的 ORDER BY 同序）。
func (f *fakeStore) ListAllPaymentChannels(context.Context) ([]*domain.PaymentChannel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]int64, 0, len(f.paymentChannels))
	for id := range f.paymentChannels {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var out []*domain.PaymentChannel
	for _, id := range ids {
		rows := make([]*domain.PaymentChannel, 0, len(f.paymentChannels[id]))
		for _, row := range f.paymentChannels[id] {
			c := *row
			rows = append(rows, &c)
		}
		slices.SortFunc(rows, func(a, b *domain.PaymentChannel) int { return cmp.Compare(a.PayType, b.PayType) })
		out = append(out, rows...)
	}
	return out, nil
}

func (f *fakeStore) CreateOrder(ctx context.Context, o *domain.Order) (*domain.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.orders {
		if existing.OutTradeNo == o.OutTradeNo {
			return nil, fmt.Errorf("%w: out_trade_no=%q", repository.ErrConflict, o.OutTradeNo)
		}
	}
	o.ID = f.nextID
	f.nextID++
	stored := repotest.RawOrder(o)
	if stored.Kind == "" {
		stored.Kind = domain.OrderKindTopup // 0023 列默认值；建单返回值仍是 ent 形状。
	}
	f.orders[o.ID] = stored
	return repotest.RawOrder(o), nil
}

func (f *fakeStore) GetOrderByID(ctx context.Context, id int64) (*domain.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[id]
	if !ok {
		return nil, missingErr(id)
	}
	return repotest.EntOrder(o), nil
}

func (f *fakeStore) ListOrders(ctx context.Context, q repository.OrderQuery) ([]*domain.Order, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if q.Status != nil && !q.Status.Valid() {
		return nil, 0, fmt.Errorf("%w: status=%q", repository.ErrInvalidInput, *q.Status)
	}
	rows := make([]*domain.Order, 0, len(f.orders))
	for _, o := range f.orders {
		if q.UserID != 0 && o.UserID != q.UserID {
			continue
		}
		if q.Status != nil && o.Status != *q.Status {
			continue
		}
		if q.OutTradeNo != "" && o.OutTradeNo != q.OutTradeNo {
			continue
		}
		if q.CreatedFrom != nil && o.CreatedAt.Before(*q.CreatedFrom) {
			continue
		}
		if q.CreatedTo != nil && o.CreatedAt.After(*q.CreatedTo) {
			continue
		}
		rows = append(rows, repotest.EntOrder(o))
	}
	slices.SortFunc(rows, func(a, b *domain.Order) int { return cmp.Compare(b.ID, a.ID) })
	total := int64(len(rows))
	limit, offset := q.Limit, q.Offset
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= len(rows) {
		return nil, total, nil
	}
	end := min(offset+limit, len(rows))
	return rows[offset:end], total, nil
}

func (f *fakeStore) MarkOrderNotifyFailure(ctx context.Context, outTradeNo, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	for _, o := range f.orders {
		if o.OutTradeNo != outTradeNo || o.Status == domain.OrderStatusPaid {
			continue
		}
		r := reason
		o.FailReason = &r
		o.FailCount++
		o.LastNotifyAt = &now
	}
	return nil
}

func (f *fakeStore) BindOrderCheckout(ctx context.Context, id int64, c domain.Checkout) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.BindOrderCheckout(f.orders[id], c), nil
}

func (t *fakeTx) CloseUnboundOrder(ctx context.Context, id int64) (bool, error) {
	return repotest.CloseUnboundOrder(t.orders[id]), nil
}

func (f *fakeStore) CloseOrder(_ context.Context, id int64, failReason *string) (*domain.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.CloseOrder(f.orders[id], failReason), nil
}

func (t *fakeTx) CloseOrder(_ context.Context, id int64, failReason *string) (*domain.Order, error) {
	return repotest.CloseOrder(t.orders[id], failReason), nil
}

func (f *fakeStore) GetAdminOrder(_ context.Context, id int64) (*domain.AdminOrder, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.orderActions.Detail(f.orders[id])
}

func (t *fakeTx) LockAdminOrder(_ context.Context, id int64) (*domain.Order, error) {
	if err := t.orderErrs.next(); err != nil {
		return nil, err
	}
	if t.orders[id] == nil {
		return nil, missingErr(id)
	}
	return repotest.RawOrder(t.orders[id]), nil
}

func (t *fakeTx) LockOrderUsers(_ context.Context, actor domain.FundsActor, id int64) error {
	return repotest.CheckOrderUsers(t.users, actor, id, repository.ErrFundsForbidden)
}

func (t *fakeTx) GetOrderReceipt(_ context.Context, ref string) (*domain.AdminOrder, error) {
	return t.orderActions.Receipt(t.orders, ref)
}

func (t *fakeTx) InsertManualOrder(_ context.Context, in *domain.Order) (*domain.Order, error) {
	return repotest.InsertManualOrder(t.orders, &t.nextID, in)
}

func (t *fakeTx) GetOrderAdjustment(_ context.Context, id int64) (*domain.BalanceLog, error) {
	return repotest.OrderAdjustment(t.balanceLogs, id)
}

func (t *fakeTx) ClaimOrderAction(_ context.Context, action domain.OrderAdminAction) (bool, error) {
	if t.orders[action.OrderID] == nil {
		return false, repository.ErrNotFound
	}
	return t.orderActions.Claim(action, t.balanceLogs)
}

func (t *fakeTx) MarkManualPaid(_ context.Context, id int64, from domain.OrderStatus, action string, codeID *int64) error {
	if t.markPaidErr != nil {
		return t.markPaidErr
	}
	return t.orderActions.MarkPaid(t.orders[id], from, action, codeID)
}

func (f *fakeStore) ResolveOrder(ctx context.Context, id int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[id]
	if !ok {
		return false, missingErr(id)
	}
	if o.ResolvedAt != nil {
		return false, nil
	}
	now := time.Now()
	o.ResolvedAt = &now
	return true, nil
}

func (f *fakeStore) UpdateOrderRawNotify(ctx context.Context, id int64, rawNotify *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[id]
	if !ok || o.Status != domain.OrderStatusPending {
		return nil
	}
	if rawNotify != nil {
		raw := *rawNotify
		o.RawNotify = &raw
	} else {
		o.RawNotify = nil
	}
	return nil
}

// --- 订阅制（任务 spec `subscription-service` D2a） ---------------------------------
//
// `fakeSubState` 是订阅四表的内存实现（handler 测试用）。切片 D2a **没有** HTTP 契约，
// 所以这些方法目前没有 handler 调用者；它们存在的理由是 `service.Store` 扩展后
// fake 必须继续满足接口（`var _ service.Store = (*fakeStore)(nil)`）。
//
// 为什么不是空实现：空实现（恒返回 nil）会让 D2b 的第一个 handler 用例在
// 「订阅被创建了吗」这种断言上得到静默假绿。这里给出与真实仓储**同谓词**的内存
// 语义（部分唯一 / ON CONFLICT / 条件迁移），D2b 直接写断言即可；SQL 层行为
// （`FOR UPDATE`、`settled_at IS NULL` 谓词、23505）仍由 `internal/repository`
// 的 PG 用例覆盖。
type fakeSubState struct {
	plans  map[int64]*domain.SubscriptionPlan
	subs   map[int64]*domain.Subscription
	cycles map[int64]*domain.SubscriptionCycle
	events []*domain.SubscriptionEvent
	grants map[int64]*domain.TempBalance
	// subListQueries 记录每次 ListSubscriptions 收到的查询——handler 层「分页与时间窗
	// 参数有没有被丢掉」的唯一断言面（同 probeRuleStateQueries 先例；时间窗谓词本身
	// 归仓储，已由 D2a 的 PG 用例钉住，这里只验搬运）。
	subListQueries []inputmodel.SubscriptionListQuery
	// planListQueries 记录每次 ListPlans 收到的查询（同上先例）：`search`/`enabled`/
	// `include_deleted`/分页四轴是否原样下传，只能在 handler 层断言。
	planListQueries []inputmodel.PlanListQuery
	seq             int64
}

func newFakeSubState() fakeSubState {
	return fakeSubState{
		plans: make(map[int64]*domain.SubscriptionPlan), subs: make(map[int64]*domain.Subscription),
		cycles: make(map[int64]*domain.SubscriptionCycle),
		grants: make(map[int64]*domain.TempBalance), seq: 1000,
	}
}

func (s fakeSubState) clone() fakeSubState {
	out := fakeSubState{
		plans: make(map[int64]*domain.SubscriptionPlan, len(s.plans)),
		subs:  make(map[int64]*domain.Subscription, len(s.subs)), cycles: make(map[int64]*domain.SubscriptionCycle, len(s.cycles)),
		grants: make(map[int64]*domain.TempBalance, len(s.grants)),
		events: slices.Clone(s.events), seq: s.seq,
	}
	for k, v := range s.plans {
		c := *v
		out.plans[k] = &c
	}
	for k, v := range s.subs {
		c := *v
		out.subs[k] = &c
	}
	for k, v := range s.cycles {
		c := *v
		out.cycles[k] = &c
	}
	for k, v := range s.grants {
		c := *v
		out.grants[k] = &c
	}
	return out
}

func (f *fakeStore) activeSubLocked(userID int64) *domain.Subscription {
	var best *domain.Subscription
	for _, s := range f.subs {
		if s.UserID != userID {
			continue
		}
		if s.Status != domain.SubscriptionStatusPending &&
			s.Status != domain.SubscriptionStatusActive &&
			s.Status != domain.SubscriptionStatusGrace {
			continue
		}
		if best == nil || s.ID > best.ID {
			best = s
		}
	}
	if best == nil {
		return nil
	}
	c := *best
	return &c
}

func (f *fakeStore) ListPlans(ctx context.Context, q inputmodel.PlanListQuery) ([]*domain.SubscriptionPlan, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.planListQueries = append(f.planListQueries, q)
	out := make([]*domain.SubscriptionPlan, 0, len(f.plans))
	for _, p := range f.plans {
		if !q.IncludeDeleted && p.DeletedAt != nil {
			continue
		}
		if q.Enabled != nil && p.Enabled != *q.Enabled {
			continue
		}
		c := *p
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.SubscriptionPlan) int { return cmp.Compare(a.ID, b.ID) })
	return out, int64(len(out)), nil
}

func (f *fakeStore) GetPlan(ctx context.Context, id int64) (*domain.SubscriptionPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fakeSubState.GetPlan(ctx, id)
}

func (s *fakeSubState) GetPlan(ctx context.Context, id int64) (*domain.SubscriptionPlan, error) {
	p, ok := s.plans[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *p
	return &c, nil
}

func (f *fakeStore) CreatePlan(ctx context.Context, p *domain.SubscriptionPlan) (*domain.SubscriptionPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, existing := range f.plans {
		if existing.Name == p.Name {
			return nil, fmt.Errorf("%w: plan name %q", repository.ErrConflict, p.Name)
		}
	}
	p.ID = f.seq
	f.seq++
	c := *p
	f.plans[p.ID] = &c
	out := c
	return &out, nil
}

func (f *fakeStore) UpdatePlan(ctx context.Context, p *domain.SubscriptionPlan) (*domain.SubscriptionPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.plans[p.ID]
	if !ok {
		return nil, missingErr(p.ID)
	}
	// 名称唯一（真实仓库是 `subscription_plans_name_key` 唯一索引 ⇒ 23505 ⇒
	// ErrConflict）：fake 必须同样拒绝，否则「PUT 改名撞了别人的名字」在 handler
	// 层看起来是 200（管理面以为改成功了，实际库里会炸）。
	for _, other := range f.plans {
		if other.ID != p.ID && other.Name == p.Name {
			return nil, fmt.Errorf("%w: plan name %q", repository.ErrConflict, p.Name)
		}
	}
	c := *p
	c.DeletedAt = cur.DeletedAt
	f.plans[p.ID] = &c
	out := c
	return &out, nil
}

func (f *fakeStore) SoftDeletePlan(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.plans[id]
	if !ok {
		return missingErr(id)
	}
	now := time.Now().UTC()
	p.DeletedAt = &now
	p.Enabled = false
	return nil
}

func (f *fakeStore) ListSubscriptions(ctx context.Context, q inputmodel.SubscriptionListQuery) ([]*domain.Subscription, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subListQueries = append(f.subListQueries, q)
	return repotest.ListSubscriptions(f.subs, q)
}

func (f *fakeStore) WithSubscriptionSnapshot(_ context.Context, read func(repository.SubscriptionDetailReader) error) error {
	return read(f)
}

func (f *fakeStore) GetSubscription(ctx context.Context, id int64) (*domain.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.subs[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *s
	return &c, nil
}

func (f *fakeStore) GetActiveSubscriptionByUser(ctx context.Context, userID int64) (*domain.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activeSubLocked(userID), nil
}

func (f *fakeStore) ListCyclesBySubscriptionIDs(ctx context.Context, subIDs []int64) (map[int64][]*domain.SubscriptionCycle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.ListCyclesBySubscriptionIDs(f.cycles, subIDs), nil
}

func (f *fakeStore) ListCyclePages(ctx context.Context, ids []int64, limit, offset int) (map[int64]domain.SubscriptionCyclePage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.ListCyclePages(f.cycles, ids, limit, offset), nil
}

func (f *fakeStore) GetOpenCycle(ctx context.Context, id int64) (*domain.SubscriptionCycle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.GetOpenCycle(f.cycles, id), nil
}

func (f *fakeStore) ListEventsPage(ctx context.Context, id int64, limit, offset int) ([]*domain.SubscriptionEvent, int64, error) {
	rows, err := f.ListEvents(ctx, id, 0)
	start := min(len(rows), offset)
	return rows[start:min(len(rows), start+limit)], int64(len(rows)), err
}

func (f *fakeStore) GetUserTempBalancesByIDs(ctx context.Context, userID int64, ids []int64) (map[int64]*domain.TempBalance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.GetUserTempBalancesByIDs(f.grants, userID, ids), nil
}

func (f *fakeStore) ListCycles(ctx context.Context, subID int64) ([]*domain.SubscriptionCycle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return repotest.Cycles(f.cycles, subID), nil
}

func (f *fakeStore) GetCycle(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cycleByKey(f.cycles, subID, cycleIndex, segment), nil
}

func cycleByKey(cycles map[int64]*domain.SubscriptionCycle, subID int64, cycleIndex, segment int) *domain.SubscriptionCycle {
	for _, c := range cycles {
		if c.SubscriptionID == subID && c.CycleIndex == cycleIndex && c.Segment == segment {
			cp := *c
			return &cp
		}
	}
	return nil
}

func (f *fakeStore) ListEvents(ctx context.Context, subID int64, limit int) ([]*domain.SubscriptionEvent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.SubscriptionEvent, 0, 8)
	for i := len(f.events) - 1; i >= 0; i-- {
		if f.events[i].SubscriptionID != subID {
			continue
		}
		e := *f.events[i]
		out = append(out, &e)
	}
	return out, nil
}

func (f *fakeStore) InsertEvent(ctx context.Context, e *domain.SubscriptionEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e.ID = f.seq
	f.seq++
	e.CreatedAt = time.Now().UTC()
	c := *e
	f.events = append(f.events, &c)
	return nil
}

func (f *fakeStore) GetTempBalance(ctx context.Context, id int64) (*domain.TempBalance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	g, ok := f.grants[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *g
	return &c, nil
}

func (f *fakeStore) GetPendingOrderBySubscription(ctx context.Context, subID int64) (*domain.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return pendingSubOrder(f.orders, subID), nil
}

func pendingSubOrder(orders map[int64]*domain.Order, subID int64) *domain.Order {
	var best *domain.Order
	for _, o := range orders {
		if o.SubscriptionID == nil || *o.SubscriptionID != subID {
			continue
		}
		if o.Kind != domain.OrderKindSubscription || o.Status != domain.OrderStatusPending {
			continue
		}
		if best == nil || o.ID > best.ID {
			best = o
		}
	}
	if best == nil {
		return nil
	}
	c := *best
	return &c
}

func (f *fakeStore) SubscriptionOrderMeta(ctx context.Context, orderID int64) (*domain.SubscriptionOrderMeta, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return subOrderMeta(f.orders, orderID)
}

func subOrderMeta(orders map[int64]*domain.Order, orderID int64) (*domain.SubscriptionOrderMeta, error) {
	o, ok := orders[orderID]
	if !ok {
		return nil, missingErr(orderID)
	}
	return &domain.SubscriptionOrderMeta{
		OrderID: o.ID, Kind: o.Kind, SubscriptionID: o.SubscriptionID,
		CycleIndex: o.CycleIndex, Segment: o.Segment,
	}, nil
}

// --- fakeTx 事务面 ---

func (t *fakeTx) activeSubForUser(userID int64) *domain.Subscription {
	var best *domain.Subscription
	for _, s := range t.subs {
		if s.UserID != userID {
			continue
		}
		if s.Status != domain.SubscriptionStatusPending &&
			s.Status != domain.SubscriptionStatusActive &&
			s.Status != domain.SubscriptionStatusGrace {
			continue
		}
		if best == nil || s.ID > best.ID {
			best = s
		}
	}
	if best == nil {
		return nil
	}
	c := *best
	return &c
}

func (t *fakeTx) CreateSubscription(ctx context.Context, s *domain.Subscription) (*domain.Subscription, error) {
	if cur := t.activeSubForUser(s.UserID); cur != nil {
		return nil, fmt.Errorf("%w: user %d already has an active subscription", repository.ErrConflict, s.UserID)
	}
	s.ID = t.seq
	t.seq++
	c := *s
	t.subs[s.ID] = &c
	out := c
	return &out, nil
}

func (t *fakeTx) GetSubscriptionForUpdate(ctx context.Context, id int64) (*domain.Subscription, error) {
	s, ok := t.subs[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *s
	return &c, nil
}

func (t *fakeTx) GetActiveSubscriptionForUserForUpdate(ctx context.Context, userID int64) (*domain.Subscription, error) {
	return t.activeSubForUser(userID), nil
}

func (t *fakeTx) CancelAbandonedPurchasePendings(ctx context.Context, userID int64) ([]int64, error) {
	// 镜像仓储的单语句谓词（spec §1.1）：source='purchase' + status='pending' +
	// NOT EXISTS(该行自己的有效未决订阅单，`orders.expires_at > now()`，带 o.user_id)。
	now := time.Now().UTC()
	out := make([]int64, 0, 1)
	for id, s := range t.subs {
		if s.UserID != userID || s.Source != domain.SubscriptionSourcePurchase ||
			s.Status != domain.SubscriptionStatusPending {
			continue
		}
		live := false
		for _, o := range t.orders {
			if o.SubscriptionID == nil || *o.SubscriptionID != id ||
				o.Kind != domain.OrderKindSubscription ||
				o.Status != domain.OrderStatusPending ||
				o.UserID != s.UserID {
				continue
			}
			if o.ExpiresAt.After(now) {
				live = true
				break
			}
		}
		if live {
			continue
		}
		when := now
		s.CanceledAt = &when
		s.Status = domain.SubscriptionStatusCanceled
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}

func (t *fakeTx) UpdateSubscriptionTerms(ctx context.Context, s *domain.Subscription) error {
	cur, ok := t.subs[s.ID]
	if !ok {
		return missingErr(s.ID)
	}
	cur.PlanID = s.PlanID
	cur.PeriodKind, cur.PeriodCount = s.PeriodKind, s.PeriodCount
	cur.Price, cur.Allowance = s.Price, s.Allowance
	cur.GroupID = s.GroupID
	cur.ConcurrencyFloor, cur.GraceDays = s.ConcurrencyFloor, s.GraceDays
	return nil
}

func (t *fakeTx) UpdateSubscriptionActivation(ctx context.Context, id int64, periodStart, periodEnd time.Time, status domain.SubscriptionStatus) error {
	cur, ok := t.subs[id]
	if !ok {
		return missingErr(id)
	}
	cur.PeriodStart, cur.PeriodEnd, cur.Status = periodStart, periodEnd, status
	return nil
}

func (t *fakeTx) UpdateSubscriptionStatus(ctx context.Context, id int64, status domain.SubscriptionStatus) error {
	cur, ok := t.subs[id]
	if !ok {
		return missingErr(id)
	}
	cur.Status = status
	return nil
}

func (t *fakeTx) SetAutoRenew(ctx context.Context, id int64, enabled bool) error {
	cur, ok := t.subs[id]
	if !ok {
		return missingErr(id)
	}
	cur.AutoRenew = enabled
	return nil
}

func (t *fakeTx) SetCanceledAt(ctx context.Context, id int64, at time.Time) error {
	cur, ok := t.subs[id]
	if !ok {
		return missingErr(id)
	}
	when := at
	cur.CanceledAt = &when
	cur.Status = domain.SubscriptionStatusCanceled
	return nil
}

func (t *fakeTx) NextCycleIndex(ctx context.Context, subID int64) (int, error) {
	return repotest.NextCycleIndex(t.cycles, subID), nil
}

func (t *fakeTx) ListCycles(ctx context.Context, subID int64) ([]*domain.SubscriptionCycle, error) {
	return repotest.Cycles(t.cycles, subID), nil
}

func (t *fakeTx) GetCycleForUpdate(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error) {
	return cycleByKey(t.cycles, subID, cycleIndex, segment), nil
}

func (t *fakeTx) GetOpenCycleForUpdate(ctx context.Context, subID int64) (*domain.SubscriptionCycle, error) {
	var best *domain.SubscriptionCycle
	for _, c := range t.cycles {
		if c.SubscriptionID != subID || c.SettledAt != nil {
			continue
		}
		if best == nil || c.CycleIndex > best.CycleIndex ||
			(c.CycleIndex == best.CycleIndex && c.Segment > best.Segment) {
			best = c
		}
	}
	if best == nil {
		return nil, nil
	}
	cp := *best
	return &cp, nil
}

func (t *fakeTx) InsertCycle(ctx context.Context, c *domain.SubscriptionCycle) (int64, bool, error) {
	for _, existing := range t.cycles {
		if existing.SubscriptionID == c.SubscriptionID &&
			existing.CycleIndex == c.CycleIndex && existing.Segment == c.Segment {
			return 0, false, nil
		}
	}
	c.ID = t.seq
	t.seq++
	row := *c
	t.cycles[c.ID] = &row
	return c.ID, true, nil
}

func (t *fakeTx) SetCycleGrant(ctx context.Context, cycleID, tempID int64) error {
	c, ok := t.cycles[cycleID]
	if !ok {
		return missingErr(cycleID)
	}
	id := tempID
	c.GrantTempBalanceID = &id
	return nil
}

func (t *fakeTx) SetCycleSettled(ctx context.Context, cycleID int64, reason domain.SubscriptionCloseReason, unused int64) (domain.SubscriptionCycleSettlement, error) {
	c, ok := t.cycles[cycleID]
	if !ok {
		return domain.SubscriptionCycleSettlement{}, missingErr(cycleID)
	}
	if c.SettledAt != nil {
		out := domain.SubscriptionCycleSettlement{Granted: c.GrantedAmount, Unused: c.UnusedAmount}
		if c.CloseReason != nil {
			out.Reason = *c.CloseReason
		}
		return out, nil
	}
	now := time.Now().UTC()
	if unused < 0 {
		unused = 0
	}
	c.SettledAt = &now
	r := reason
	c.CloseReason = &r
	c.UnusedAmount = unused
	return domain.SubscriptionCycleSettlement{
		Applied: true, Granted: c.GrantedAmount, Unused: unused, Reason: reason,
	}, nil
}

func (t *fakeTx) UpdateCycleGranted(ctx context.Context, cycleID, granted int64) error {
	c, ok := t.cycles[cycleID]
	if !ok {
		return missingErr(cycleID)
	}
	c.GrantedAmount = granted
	return nil
}

func (t *fakeTx) UpdateCycleUpgrade(ctx context.Context, cycleID int64, changeKind string, bp int, granted, discount, charged int64, tempID *int64, orderID *int64) error {
	c, ok := t.cycles[cycleID]
	if !ok {
		return missingErr(cycleID)
	}
	kind := domain.SubscriptionChangeKind(changeKind)
	c.ChangeKind = &kind
	c.ProrationBP = bp
	c.GrantedAmount = granted
	c.CreditDiscount = discount
	c.ChargedAmount = charged
	c.GrantTempBalanceID = tempID
	c.OrderID = orderID
	return nil
}

func (t *fakeTx) CreateTempBalanceReturningID(ctx context.Context, userID, amount int64, expiresAt *time.Time, note *string) (int64, error) {
	id := t.seq
	t.seq++
	t.grants[id] = &domain.TempBalance{ID: id, UserID: userID, Amount: amount,
		ExpiresAt: expiresAt, Note: note, CreatedAt: time.Now().UTC()}
	t.temps = append(t.temps, &fakeTempRow{UserID: userID, Amount: amount, ExpiresAt: expiresAt, Note: note})
	return id, nil
}

func (t *fakeTx) LockTempBalanceAmount(ctx context.Context, tempID int64) (int64, error) {
	g, ok := t.grants[tempID]
	if !ok {
		return 0, missingErr(tempID)
	}
	return g.Amount, nil
}

func (t *fakeTx) SetTempBalanceAmount(ctx context.Context, tempID, amount int64) error {
	g, ok := t.grants[tempID]
	if !ok {
		return missingErr(tempID)
	}
	g.Amount = amount
	return nil
}

func (t *fakeTx) ZeroTempBalance(ctx context.Context, tempID int64) error {
	g, ok := t.grants[tempID]
	if !ok {
		return missingErr(tempID)
	}
	if g.Amount > 0 {
		g.Amount = 0
	}
	return nil
}

func (t *fakeTx) DebitUserBalanceIfEnough(ctx context.Context, userID, amount int64) (int64, bool, error) {
	u, ok := t.users[userID]
	if !ok {
		return 0, false, missingErr(userID)
	}
	if u.Balance < amount {
		return 0, false, nil
	}
	u.Balance -= amount
	return u.Balance, true, nil
}

func (t *fakeTx) CreateSubscriptionOrder(ctx context.Context, o *domain.Order) (*domain.Order, error) {
	if o.Kind != domain.OrderKindSubscription || o.SubscriptionID == nil {
		return nil, fmt.Errorf("%w: subscription order", repository.ErrInvalidInput)
	}
	for _, existing := range t.orders {
		if existing.OutTradeNo == o.OutTradeNo {
			return nil, fmt.Errorf("%w: out_trade_no=%q", repository.ErrConflict, o.OutTradeNo)
		}
	}
	o.ID = t.seq
	t.seq++
	c := *o
	t.orders[c.ID] = &c
	out := c
	return &out, nil
}

func (t *fakeTx) SubscriptionOrderMeta(ctx context.Context, orderID int64) (*domain.SubscriptionOrderMeta, error) {
	return subOrderMeta(t.orders, orderID)
}

func (t *fakeTx) MarkOrderPaidNoCode(ctx context.Context, id int64, tradeNo string, rawNotify *string) error {
	o, ok := t.orders[id]
	if !ok || o.Status != domain.OrderStatusPending {
		return fmt.Errorf("%w: order id=%d is not pending", repository.ErrConflict, id)
	}
	now := time.Now().UTC()
	o.Status = domain.OrderStatusPaid
	o.RedemptionCodeID = nil
	o.TradeNo = &tradeNo
	o.PaidAt = &now
	if rawNotify != nil {
		raw := *rawNotify
		o.RawNotify = &raw
	}
	return nil
}

func (t *fakeTx) BackfillOrderSubscription(ctx context.Context, orderID, subID int64) error {
	o, ok := t.orders[orderID]
	if !ok {
		return missingErr(orderID)
	}
	if o.SubscriptionID == nil {
		id := subID
		o.SubscriptionID = &id
	}
	return nil
}

func (t *fakeTx) GetPendingOrderBySubscription(ctx context.Context, subID int64) (*domain.Order, error) {
	return pendingSubOrder(t.orders, subID), nil
}

// subOrdersForSlot 同槽同段某状态的全部订阅单（`ORDER BY id`：最早在前）。镜像仓储的
// `subscriptionPaidOrdersForSlotSQL`：**不按用户过滤**，由调用方挑选（sweep 的
// 「本用户最早一张 + 其余审计」判据，spec subscription-sweep §4.1 / 评审 B 的 Low 2）。
func subOrdersForSlot(orders map[int64]*domain.Order, subID int64, cycle, segment int, status domain.OrderStatus) []*domain.Order {
	out := make([]*domain.Order, 0, 2)
	for _, o := range orders {
		if o.SubscriptionID == nil || *o.SubscriptionID != subID {
			continue
		}
		if o.Kind != domain.OrderKindSubscription || o.Status != status {
			continue
		}
		if o.CycleIndex == nil || *o.CycleIndex != cycle {
			continue
		}
		if o.Segment == nil || *o.Segment != segment {
			continue
		}
		c := *o
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.Order) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// subPendingOrderForSlot 同槽同段**属于该用户**的最早一张未决单（镜像仓储的
// `subscriptionPendingOrderForSlotSQL` 的 `AND user_id = $4`）。
func subPendingOrderForSlot(orders map[int64]*domain.Order, subID, userID int64, cycle, segment int) *domain.Order {
	for _, o := range subOrdersForSlot(orders, subID, cycle, segment, domain.OrderStatusPending) {
		if o.UserID == userID {
			return o
		}
	}
	return nil
}

func (t *fakeTx) GetPendingOrderForSlot(ctx context.Context, subID, userID int64, cycle, segment int) (*domain.Order, error) {
	return subPendingOrderForSlot(t.orders, subID, userID, cycle, segment), nil
}

func (t *fakeTx) TryLockForeignPendingForSlot(ctx context.Context, subID, userID int64, cycle, segment int) (bool, error) {
	orders := subOrdersForSlot(t.orders, subID, cycle, segment, domain.OrderStatusPending)
	return repotest.HasForeignOrder(orders, userID), nil
}

func (t *fakeTx) ListPaidOrdersForSlot(ctx context.Context, subID int64, cycle, segment int) ([]*domain.Order, error) {
	return subOrdersForSlot(t.orders, subID, cycle, segment, domain.OrderStatusPaid), nil
}

func (t *fakeTx) ClosePendingSubscriptionOrders(ctx context.Context, subID int64, cycle, segment int) error {
	repotest.ClosePendingSubscriptionOrders(t.orders, subID, cycle, segment)
	return nil
}

func (t *fakeTx) InsertEvent(ctx context.Context, e *domain.SubscriptionEvent) error {
	e.ID = t.seq
	t.seq++
	e.CreatedAt = time.Now().UTC()
	c := *e
	t.events = append(t.events, &c)
	return nil
}
