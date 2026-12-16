// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/repository"
)

// fakeStore 以值语义模拟真实仓库（ent 每次返回新对象、无指针别名）：
// Create/Get/Update 均返回副本，存库条目一经写入不再被外部指针修改。
// 若直接存/返回调用方指针，UpdateUser/RotateKey 等原地修改会透过别名污染
// 测试持有的旧引用（评审发现：测试必然失败或退化为恒真断言）。
// fakeTempBalance 注册赠品等临时额度行（domain 无对应类型，仅测试断言用）。
type fakeTempBalance struct {
	UserID    int64
	Amount    int64
	ExpiresAt *time.Time
	Note      *string
}

type fakeStore struct {
	// 探测规则子面（字段定义在 fakestore_probe_rule_test.go，与其余子面同用
	// 一个 fakeStore——service.Store 是复合接口，fake 只能有一个）。
	fakeStoreProbeRules
	// 组织政策轴子面（P1；字段与方法见 fakestore_org_test.go）。
	fakeStoreOrgs
	// 订阅制子面（spec `subscription-service` D2a；方法与夹具见文件末尾）。
	fakeSubState

	mu     sync.Mutex
	tpls   map[int64]*domain.Template
	accs   map[int64]*domain.Account
	groups map[int64]*domain.Group
	// proxies 出口代理条目 fake（spec-proxy-pool M1b 写面）：软删只置 deletedAt，
	// 读面按同一谓词过滤——替身保留该标记才能钉「软删 = 不存在」。
	proxies     map[int64]*fakeProxyRow
	accGroups   map[int64][]int64 // accountID → groupIDs（账号侧绑定，Set/GetAccountGroups）
	keys        map[int64]*domain.Key
	mgmtKeys    map[int64]*domain.ManagementKey // 管理 API key（mk-，spec 2026-10-09）
	users       map[int64]*domain.User
	settings    map[string]*domain.Setting
	rules       map[int64]domain.Rule
	logs        []*domain.UsageLog
	stats       []*domain.StatBucket
	entityStats []*domain.EntityStatBucket
	assign      map[int64][]int64 // groupID → 授予 user_id 列表（group_assignments 模拟）
	assignMult  map[[2]int64]*int // (groupID, userID) → 专属价格倍率（nil = 未设置；按组）
	codes       map[int64]*domain.RedemptionCode
	uses        map[int64]*domain.RedemptionUse
	temps       []*fakeTempRow
	// orders 支付订单（spec 支付网关 §4-1；key = id）：值语义拷贝，与其它 fake 同
	// 纪律——外部拿到的指针不得污染"库内"行。
	orders map[int64]*domain.Order
	// orderErrs 依次注入 LockOrderByOutTradeNo 的失败（FIFO 队列，**指针共享**给
	// fakeTx：跨多次事务重试仍按序消费）。P25 需要「2 次 40P01 + 1 次成功」与
	// 「3 次全 40P01」两种编排——PG 无法确定性注入死锁，故注入面只在 fake。
	orderErrs *errQueue
	// markPaidErr 注入 MarkOrderPaid 失败（完成订单回滚断言用）。
	markPaidErr error
	// pricings 模型价格（key = model，一行 = 最终生效价，镜像仓库 unique(model)
	// 约束；manual > litellm 优先级语义与真实仓库一致）。
	// imagePrices 图片生成价格（数据面；同 pricings 的 manual > litellm
	// 优先级语义）。
	imagePrices map[string]*domain.PriceEntry
	// functionPrices 按单元计费功能类价格（价格表三件套；同 pricings 优先级语义）。
	functionPrices map[string]*domain.PriceEntry
	priceEntries   map[string]*domain.PriceEntry
	priceVariants  map[string][]*domain.PriceVariant
	// groupPriceOverrides 分组级价格覆盖（spec group-price-override §7.1）：key =
	// groupID → model。装载第三路/读面/写面 fake；WithTx 内深拷贝、提交替换、
	// 回滚丢弃（与其它子面同纪律）。
	groupPriceOverrides map[int64]map[string]*domain.GroupPriceOverride
	// groupPriceReloadCtxErrs 记录每次 ListAllGroupPriceOverrides（快照第三路装载）
	// 收到的 ctx.Err()——定价写面 reload ctx detach 用例的观测面（detached ctx 恒 nil）。
	groupPriceReloadCtxErrs []error
	// groupPriceLockOrder 记录写事务内 LockGroupPriceWrites 收到的 groupID 序列
	// （Lock 在 fakeTx 内记录，WithTx 提交/回滚后回写到 store 供用例断言）。
	groupPriceLockOrder []int64
	// groupPriceCallOrder 记录写事务内组价调用的**先后序**（lock/get/count/replace/
	// delete；fakeTx 记录、WithTx 回写）——断言 spec §4.5「事务内按序执行」。
	groupPriceCallOrder []string
	// orgFundTxErrs 组织资金事务的整事务错误注入（**共享指针**：重试跨多次 WithTx
	// 仍按 FIFO 消费）——P3 pgretry 用例（40P01/55P03 → 有界重试 → 409）。
	orgFundTxErrs *errQueue
	// orgFundTxOps 组织资金事务内的语句先后序（lock/wallet/member/reset；fakeTx 记录、
	// WithTx 回写）——断言「成员类事务首语句是 LockOrganization」「钱包类事务不锁组织行」。
	orgFundTxOps []string
	// priceEntryErr 注入 GetPriceEntry 普通错误（500 透传用例：写面 ④ 读基底失败
	// 不得退化成 400/无基底）。
	priceEntryErr error
	// 组删除级联注入缝（spec §7.4 失败中间态用例）：key 删除失败、覆盖清理失败、
	// 软删组失败。任一步失败即返回、重试收敛——注入面只服务 fake。
	deleteKeysByGroupErr                error
	deleteGroupPriceOverridesByGroupErr error
	deleteGroupErr                      error
	// tplExts/accExts 模板/账号类型化扩展（key = 父 id，镜像仓库 1:1 唯一索引）。
	tplExts map[int64]*domain.TemplateExt
	accExts map[int64]*domain.AccountExt
	// emailTemplates/emailCodes 邮件模板与验证码 fake（task email）。
	emailTemplates map[string]*domain.EmailTemplate
	emailCodes     map[string]*domain.EmailCode
	// accExtErr 注入 GetAccountExt 非 ErrNotFound 故障（per-account；
	// store 故障隔离测试——不误标上游问题）。
	accExtErr map[int64]error
	// supplier* 供应商业务面 fake（spec 2026-10-09 §6.1/§6.2）：概览缺省零值、
	// 结算单按序追加、ApplySettlement 可注入错误。
	supplierOverviews   map[int64]*domain.SupplierOverview
	supplierSettlements []*domain.SupplierSettlement
	supplierApplyErr    error
	// lastSupplierApplyActor 记录 ApplySettlement 收到的具名操作者（I5 透传断言）。
	lastSupplierApplyActor domain.FundsActor
	// supplierBalances 管理面余额替身（§6.3 PATCH/列表）。
	supplierBalances map[int64]*domain.SupplierBalance
	// pricingListErr 注入 ListPricing 失败（快照 fail-safe 测试）。
	pricingListErr error
	// lastTrendExec/lastEntityTrendExec/lastSummaryExec/lastDaysExec 记录统计读族
	// 最近一次收到的可执行计划（**Cube/Raw 方法对**的上游选择 + 生效窗口 + 时区
	// 透传断言面；真实 cube/raw 语义由 repository PG 测试钉）。
	lastTrendExec       domain.Exec
	lastEntityTrendExec domain.Exec
	lastSummaryExec     domain.Exec
	lastDaysExec        domain.Exec
	// imageListErr 注入 ListImagePrice 失败（image 快照 fail-safe 测试）。
	imageListErr error
	// functionListErr 注入 ListFunctionPrice 失败（function 快照 fail-safe 测试）。
	functionListErr  error
	pricingUpsertErr error
	nextID           int64
	// lastPatch 记录最近一次 UpdateAccountsBatch 收到的 patch（
	// 断言 handler 的 group_ids nil/[] 映射是否真正传到了 repo 层）。
	lastPatch repository.AccountPatch
	// updateKeyCalls 记录 UpdateKey 被调用次数（无变更短路"零写库"断言的
	// 事实来源——短路路径不得触达 repo UpdateKey）。
	updateKeyCalls int
	// tempBalances 临时额度行（注册赠品断言用）。
	tempBalances []fakeTempBalance
	// tempBalanceErr 注入 CreateTempBalance 失败（注册不阻断）。
	tempBalanceErr error
	// codesConflictAlways 模拟 code 唯一冲突恒失败（GenerateCodes 重试 N=5
	// 终止路径的测试注入）。
	codesConflictAlways bool
	// countUsersErr 注入 CountUsers 失败（注册 bootstrap 错误传播测试）。
	countUsersErr error
	// balanceLogs 余额变动记录行（注册默认/管理面建用户/管理面改余额/兑换写入断言用）。
	balanceLogs []*domain.BalanceLog
	// createBalanceLogErr 注入事务内 CreateBalanceLog 失败（原子回滚断言，spec §4/A6）。
	createBalanceLogErr error
	// balanceLogErrs 依次注入事务内 CreateBalanceLog 的**可重试**失败（FIFO，指针
	// 共享给 fakeTx）：M1 需要「第 1 次事务冲突、第 2 次成功」的编排，固定错误注入
	// 做不到（永久失败无法区分「重试了」与「根本没重试」）。
	balanceLogErrs *errQueue
	// createUserUnique 事务内 CreateUser 强制 email 唯一（并发重复邮箱竞态测试）。
	createUserUnique bool
	// updateUserTxErr 注入事务内 UpdateUser 失败（重试超限/回滚测试）。
	updateUserTxErr error
	// revokeGroupErr 注入 RevokeGroup 失败（替换中途失败 → 整体回滚测试）。
	revokeGroupErr error
	// txUpsertExtErr 注入事务内 UpsertAccountExt 失败（导入单行事务
	// 回滚测试——ext 写入失败 → 无 account 行无 ext 行）。
	txUpsertExtErr error
	// emailTemplateDeleteErr 注入 DeleteEmailTemplate 非 NotFound 故障。
	emailTemplateDeleteErr error
	// routing 事实读 fake：固定返回行 + 记录最近一次调用参数。
	routingQualityRows  []repository.RoutingQualityStat
	routingFlowRows     []repository.RoutingFlowStat
	routingObservedRows []domain.RouteClassIDVal
	routingFactErr      error
	routingFactCall     struct {
		routeClass domain.RouteClassIDVal
		from, to   time.Time
	}
	// routingObservedCalls 记录 QueryObservedRouteClasses 被调用次数（计划为空时
	// 的短路测试断言其为 0）。
	routingObservedCalls int
	// routingMultiCalls / routingMultiIDs 记录 QueryFlowFactStatsMulti 的调用
	// 次数与 route 集（重试聚合的默认视图必须是「一次查询覆盖全部 route」）。
	routingMultiCalls int
	routingMultiIDs   []domain.RouteClassIDVal
	// usageCredReads 额度面一次组装实际发生的 store 读次数（GetOwnedAccountCredential /
	// GetOwnedAccountExt / GetAccount 各自 +1）：钉"凭据内容与父行 K 必须一次读出"
	// ——分两次读会让它变成 2，而那正是"旧内容 + 新 K"的窗口。
	usageCredReads int
}

// fakeTempRow 临时额度行模拟（domain 无 TempBalance 类型，CreateTempBalance
// 指针参数即全字段；expiresAt/note nil = 永久/无备注）。
type fakeTempRow struct {
	UserID    int64
	Amount    int64
	ExpiresAt *time.Time
	Note      *string
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		tpls: make(map[int64]*domain.Template), accs: make(map[int64]*domain.Account),
		groups: make(map[int64]*domain.Group), accGroups: make(map[int64][]int64),
		proxies: make(map[int64]*fakeProxyRow),
		keys:    make(map[int64]*domain.Key), mgmtKeys: make(map[int64]*domain.ManagementKey), users: make(map[int64]*domain.User),
		settings: make(map[string]*domain.Setting), rules: make(map[int64]domain.Rule),
		assign: make(map[int64][]int64), assignMult: make(map[[2]int64]*int),
		codes:               make(map[int64]*domain.RedemptionCode),
		uses:                make(map[int64]*domain.RedemptionUse),
		orders:              make(map[int64]*domain.Order),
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

// testEmailCodes 无行为 EmailCodeStore（New 必选依赖的测试占位：被测路径
// 不触验证码面；验证码行为由 mailer 测试经 fake 真实现覆盖）。
var testEmailCodes EmailCodeStore = testEmailCodeStore{}

type testEmailCodeStore struct{}

func (testEmailCodeStore) GetEmailCode(ctx context.Context, email, purpose string) (*domain.EmailCode, error) {
	return nil, ErrNotFound
}

func (testEmailCodeStore) UpsertEmailCode(ctx context.Context, email, purpose, sha256 string, expiresAt time.Time) (*domain.EmailCode, error) {
	return &domain.EmailCode{Email: email}, nil
}

func (testEmailCodeStore) IncrementEmailCodeAttempts(ctx context.Context, email, purpose string) (int, error) {
	return 0, nil
}

func (testEmailCodeStore) DeleteEmailCode(ctx context.Context, email, purpose string) error {
	return nil
}

// DeleteKeysByGroup 满足 KeyStore（组删除前置清理；返回被删明文列表）。
// 镜像真实 repo 原子 SQL 语义：只软删未删 key（deleted_at IS NULL）并返回其
// 明文；已软删 key 不动（其明文此前已从 Auth 移除）。
func (f *fakeStore) DeleteKeysByGroup(ctx context.Context, groupID int64) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deleteKeysByGroupErr != nil {
		return nil, f.deleteKeysByGroupErr
	}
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

// missingErr 模拟真实 repo 单资源缺 id 错误（与批量 fake 同格式：
// repository.ErrNotFound 包装，service mapRepoErr 据此映射 404 含 id）。
func missingErr(id int64) error {
	return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
}

func (f *fakeStore) CreateTemplate(ctx context.Context, t *domain.Template) (*domain.Template, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
	return out, int64(len(f.tpls)), nil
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

func (f *fakeStore) CreateAccount(ctx context.Context, a *domain.Account) (*domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a.ID = f.nextID
	f.nextID++
	f.accs[a.ID] = accountClone(a)
	return a, nil
}

func (f *fakeStore) GetAccount(ctx context.Context, id int64) (*domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usageCredReads++
	a, ok := f.accs[id]
	if !ok {
		return nil, missingErr(id)
	}
	return accountClone(a), nil
}

// GetAccountWithTemplate 探测组装面镜像：账号 + 模板 + 已按 ctx scope 展开的
// Proxy（真实仓储 WithTemplate + accountWithProxy 的同语义替身）。越域/缺失 ⇒
// repository.ErrNotFound。
func (f *fakeStore) GetAccountWithTemplate(ctx context.Context, id int64) (*domain.Account, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, ok := f.accs[id]
	if !ok {
		return nil, missingErr(id)
	}
	if scope := domain.AccountScopeFrom(ctx); scope.Set && !scope.MatchesOwner(a.SupplierUserID) {
		return nil, missingErr(id)
	}
	c := accountClone(a)
	if tpl, ok := f.tpls[a.TemplateID]; ok {
		tc := *tpl
		c.Template = &tc
	}
	return c, nil
}

// ListAccounts 账号列表读取**部分镜像**真实仓储（AccountRepo.ListAccounts）。已镜像
// 的 6 条判据：软删过滤、Name 模糊匹配、TemplateID、Enabled 三态、白名单排序、
// Limit/Offset 窗口（<=0 → 20，与真实仓储一致），外加 Proxy 展开（WithTemplate /
// expandProxies 的对应面）。
//
// **未镜像**（别把它当完整的仓储替身用）：① owner scope（真实仓储的
// accountOwnerPred(ctx)：供应商只能看到自己的账号，平台行另论）——替身不看 ctx，
// 跨租户读路径请用 PG 测试；② AccountGroupID 分组三态（nil/&0 未分组/&n 命中该组）。
// 需要这两条谓词的用例会假绿，不是「替身更宽松所以没关系」。
//
// 为什么替身必须收紧：宽松替身（不排序、不分页、不展开 Proxy）会让「列表过滤写错」
// 「按 id 升序首中」这类判据在新用例上恒真——被测代码错了替身也不会红。排序白名单
// 外的字段返回 ErrInvalidSort。
func (f *fakeStore) ListAccounts(ctx context.Context, q repository.ListQuery) ([]*domain.Account, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sortField := q.Sort
	if sortField == "" {
		sortField = "id"
	}
	less := accountListLess(sortField)
	if less == nil {
		return nil, 0, repository.ErrInvalidSort
	}
	var asc bool
	switch strings.ToLower(q.Order) {
	case "", "desc":
	case "asc":
		asc = true
	default:
		return nil, 0, errors.New("invalid order")
	}
	matched := make([]*domain.Account, 0, len(f.accs))
	for _, a := range f.accs {
		// 软删：列表默认过滤已删（count 同谓词——真实仓储 pred 复用）。
		if a.DeletedAt != nil {
			continue
		}
		if q.Name != "" && !strings.Contains(strings.ToLower(a.Name), strings.ToLower(q.Name)) {
			continue
		}
		if q.TemplateID > 0 && a.TemplateID != q.TemplateID {
			continue
		}
		// enabled 三态过滤（镜像真实 repo 谓词：nil = 不过滤）。
		if q.Enabled != nil && a.Enabled != *q.Enabled {
			continue
		}
		matched = append(matched, a)
	}
	slices.SortStableFunc(matched, func(a, b *domain.Account) int {
		if asc {
			return less(a, b)
		}
		return less(b, a)
	})
	total := int64(len(matched))
	if q.Limit <= 0 {
		q.Limit = 20
	}
	if q.Offset < 0 {
		q.Offset = 0
	}
	if q.Offset >= len(matched) {
		return []*domain.Account{}, total, nil
	}
	end := min(q.Offset+q.Limit, len(matched))
	out := make([]*domain.Account, 0, end-q.Offset)
	for _, a := range matched[q.Offset:end] {
		out = append(out, f.accountListRowLocked(ctx, a))
	}
	return out, total, nil
}

// accountListLess 是账号排序白名单（镜像 repository 的 accountSortFields）：
// 表外字段返回 nil（调用方 → ErrInvalidSort）。
func accountListLess(field string) func(a, b *domain.Account) int {
	switch field {
	case "id":
		return func(a, b *domain.Account) int { return cmp.Compare(a.ID, b.ID) }
	case "name":
		return func(a, b *domain.Account) int { return strings.Compare(a.Name, b.Name) }
	case "template_id":
		return func(a, b *domain.Account) int { return cmp.Compare(a.TemplateID, b.TemplateID) }
	case "max_concurrency":
		return func(a, b *domain.Account) int { return cmp.Compare(a.MaxConcurrency, b.MaxConcurrency) }
	case "last_used_at":
		return func(a, b *domain.Account) int { return accountTimeLess(a.LastUsedAt, b.LastUsedAt) }
	case "created_at":
		return func(a, b *domain.Account) int { return a.CreatedAt.Compare(b.CreatedAt) }
	case "updated_at":
		return func(a, b *domain.Account) int { return a.UpdatedAt.Compare(b.UpdatedAt) }
	}
	return nil
}

// accountTimeLess 比较可空时间列（NULL 视为零值，与 ORDER BY 的 NULLS 次序在
// 本替身里不需要精确复刻——被测判据只用 id 升序）。
func accountTimeLess(a, b *time.Time) int {
	var av, bv time.Time
	if a != nil {
		av = *a
	}
	if b != nil {
		bv = *b
	}
	return av.Compare(bv)
}

// accountListRowLocked 是列表行的投影：值语义克隆 + WithTemplate + expandProxies。
// Proxy 按 ctx scope 展开（行缺失/已软删/不可见 ⇒ 保持 nil，上层据此判「绑定不可用」）。
func (f *fakeStore) accountListRowLocked(ctx context.Context, a *domain.Account) *domain.Account {
	c := accountClone(a)
	if tpl, ok := f.tpls[a.TemplateID]; ok {
		tc := *tpl
		c.Template = &tc
	}
	if c.ProxyID != nil {
		if row, ok := f.proxies[*c.ProxyID]; ok && row.deletedAt == nil &&
			fakeProxyVisible(domain.AccountScopeFrom(ctx), row.p) {
			p := row.p
			c.Proxy = &p
		}
	}
	return c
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
	if cur.IdentityRevision != expectedRevision {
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
	cur, ok := f.accs[id]
	if !ok {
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

// UndeleteAccountCAS 软删复活镜像（fenced）：CAS C 并置 expected+1，清 DeletedAt。
// 只清删除标记——失效三列不动（与生产同语义：复活不是失效恢复）。
func (f *fakeStore) UndeleteAccountCAS(ctx context.Context, id int64, expectedRevision int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.accs[id]
	if !ok {
		return missingErr(id)
	}
	if cur.LifecycleRevision != expectedRevision {
		return fmt.Errorf("%w: id=%d expected revision %d stale", repository.ErrStaleRevision, id, expectedRevision)
	}
	cur.DeletedAt = nil
	cur.LifecycleRevision = expectedRevision + 1
	return nil
}

func (f *fakeStore) DeleteAccount(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.accs[id]; !ok {
		return missingErr(id)
	}
	delete(f.accs, id)
	return nil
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
	return out, int64(len(out)), nil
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
	if f.deleteGroupErr != nil {
		return f.deleteGroupErr
	}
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
	f.accGroups[accountID] = slices.Clone(groupIDs)
	return nil
}

func (f *fakeStore) GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.accGroups[accountID]), nil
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

// --- 批量操作（缺失 id → repository.ErrNotFound 包装，模拟真实事务内存在性检查） ---

func (f *fakeStore) DeleteTemplatesBatch(ctx context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		if _, ok := f.tpls[id]; !ok {
			return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
	}
	for _, id := range ids {
		delete(f.tpls, id)
	}
	return nil
}

func (f *fakeStore) UpdateTemplatesBatch(ctx context.Context, ids []int64, p repository.TemplatePatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		t, ok := f.tpls[id]
		if !ok {
			return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
		if p.BaseURL != nil && *p.BaseURL != "" && t.CredentialType.IsCodex() {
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
			t.ModelMapping = *p.ModelMapping
		}
	}
	return nil
}

func (f *fakeStore) DeleteAccountsBatch(ctx context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		if _, ok := f.accs[id]; !ok {
			return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
	}
	for _, id := range ids {
		delete(f.accs, id)
	}
	return nil
}

func (f *fakeStore) UpdateAccountsBatch(ctx context.Context, ids []int64, p repository.AccountPatch) ([]repository.AccountWriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 组存在性（与真实 repo 的 checkGroupExist 同级语义：非空 group_ids 全查）
	if p.GroupIDs != nil {
		for _, gid := range *p.GroupIDs {
			if _, ok := f.groups[gid]; !ok {
				return nil, fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, gid)
			}
		}
	}
	for _, id := range ids {
		account, ok := f.accs[id]
		if !ok {
			return nil, fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
		templateID := account.TemplateID
		if p.TemplateID != nil {
			templateID = *p.TemplateID
		}
		tpl, ok := f.tpls[templateID]
		if !ok {
			return nil, fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, templateID)
		}
		baseURL := account.BaseURL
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
		a, ok := f.accs[id]
		if !ok {
			return nil, fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
		// 变更集与真实 repo 同源：调用同一比较实现，字段类别由 domain 声明表
		// 决定——替身不得自行重写一份字段清单。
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
		// 出口代理三态（spec-proxy-pool §3.2）：nil = 不变；&0 = 解绑（落 NULL）；
		// &id>0 = 绑定（存在性由 service 写面校验，替身只搬值——与真实仓库同分工）。
		if p.ProxyID != nil {
			if *p.ProxyID == 0 {
				a.ProxyID = nil
			} else {
				v := *p.ProxyID
				a.ProxyID = &v
			}
		}
		// 配置写入**无条件**推进 C（镜像真实 repo）；身份类字段真的变了才推进 K
		//（判据来自 ChangedFields，与真实 repo 同一实现）。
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

func (f *fakeStore) DeleteGroupsBatch(ctx context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		if _, ok := f.groups[id]; !ok {
			return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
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
	for _, id := range ids {
		g, ok := f.groups[id]
		if !ok {
			return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
		if p.Name != nil {
			g.Name = *p.Name
		}
	}
	return nil
}

// QueryUsages 模拟 repo 过滤：user_id > 0 时强制过滤（/api/user/usage_logs 防越权
// 测试依赖此语义）；返回副本防别名污染。去 Total（契约已移除）。
func (f *fakeStore) QueryUsages(ctx context.Context, q repository.UsageQuery) ([]*domain.UsageLog, error) {
	return f.queryLogs(q.UserID), nil
}

// QueryErrLogs 模拟 repo 过滤（/err_logs：user_id > 0 强制过滤——/api/user/err_logs
// 防越权测试依赖此语义）。
func (f *fakeStore) QueryErrLogs(ctx context.Context, q repository.ErrLogQuery) ([]*domain.UsageLog, error) {
	return f.queryLogs(q.UserID), nil
}

// ScanUsageAgg 模拟 repo 聚合（/api/admin/accounts/usage 查询面——与真实 SQL
// 同语义：account_ids 过滤 + created_at 半开区间 [from, to)；SUM/COUNT 毫分
// 原样聚合；无记录账号无键）。
func (f *fakeStore) ScanUsageAgg(ctx context.Context, accountIDs []int64, from, to time.Time) (map[int64]*domain.UsageAgg, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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

func (f *fakeStore) queryLogs(userID int64) []*domain.UsageLog {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.UsageLog
	for _, l := range f.logs {
		if userID > 0 && l.UserID != userID {
			continue
		}
		c := *l
		out = append(out, &c)
	}
	return out
}

// StatsTrendCube / StatsTrendRaw 趋势读族（Cube/Raw 同形 SQL 的 fake 模拟：分组
// 结果相同——两者都只按传入的生效窗口/粒度聚合，差异只在记录的上游选择）。
func (f *fakeStore) StatsTrendCube(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTrendExec = domain.Exec{Storage: domain.StatsStorageCube, From: from, To: to, Zone: zone}
	return f.trendLocked(from, to, unit, groupID, model), nil
}

func (f *fakeStore) StatsTrendRaw(ctx context.Context, from, to time.Time, unit string, groupID int64, model string, zone *time.Location) ([]*domain.StatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastTrendExec = domain.Exec{Storage: domain.StatsStorageRaw, From: from, To: to, Zone: zone}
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
			v = &domain.StatBucket{BucketTime: bt}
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
			v = &domain.EntityStatBucket{EntityType: entityType, EntityID: b.EntityID}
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

// StatsEntityTrendCube / StatsEntityTrendRaw 实体趋势读族（同形 SQL 的 fake 模拟）。
func (f *fakeStore) StatsEntityTrendCube(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEntityTrendExec = domain.Exec{Storage: domain.StatsStorageCube, From: from, To: to, Zone: zone}
	return f.entityTrendLocked(from, to, unit, entityType, entityID, model), nil
}

func (f *fakeStore) StatsEntityTrendRaw(ctx context.Context, from, to time.Time, unit string, entityType string, entityID int64, model string, zone *time.Location) ([]*domain.EntityStatBucket, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastEntityTrendExec = domain.Exec{Storage: domain.StatsStorageRaw, From: from, To: to, Zone: zone}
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
	f.lastSummaryExec = domain.Exec{Storage: domain.StatsStorageCube, From: from, To: to, Zone: zone}
	return f.summaryLocked(from, to, groupID), nil
}

func (f *fakeStore) SummarizeStatsRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) (*repository.StatSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSummaryExec = domain.Exec{Storage: domain.StatsStorageRaw, From: from, To: to, Zone: zone}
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

// ScanStatsDaysCube / ScanStatsDaysRaw 日桶读族（日分组模拟恒 UTC——真实时区分组
// 由 repository PG 测试钉死）。
func (f *fakeStore) ScanStatsDaysCube(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDaysExec = domain.Exec{Storage: domain.StatsStorageCube, From: from, To: to, Zone: zone}
	return f.daysLocked(from, to, groupID), nil
}

func (f *fakeStore) ScanStatsDaysRaw(ctx context.Context, from, to time.Time, groupID int64, zone *time.Location) ([]*repository.StatDayAgg, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastDaysExec = domain.Exec{Storage: domain.StatsStorageRaw, From: from, To: to, Zone: zone}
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
	for _, id := range ids {
		if _, ok := f.rules[id]; !ok {
			return fmt.Errorf("%w: id=%d missing", repository.ErrNotFound, id)
		}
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
	if f.countUsersErr != nil {
		return 0, f.countUsersErr
	}
	return int64(len(f.users)), nil
}

func (f *fakeStore) ListUsers(ctx context.Context, q repository.ListQuery) ([]*domain.User, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.User
	for _, u := range f.users {
		if q.Email != "" && !strings.Contains(u.Email, q.Email) {
			continue
		}
		c := *u
		out = append(out, &c)
	}
	return out, int64(len(out)), nil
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
		// 供应商生命周期（§2.7-1，镜像真实 repo）：禁用 ⇒ 连带禁用其名下账号。
		if *p.Status != domain.UserStatusActive {
			for _, a := range f.accs {
				if a.SupplierUserID == p.ID {
					a.Enabled = false
				}
			}
		}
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

// CreateTempBalance 临时额度行（注册赠品）；tempBalanceErr 非 nil 时注入失败
// （测试）。
func (f *fakeStore) CreateTempBalance(ctx context.Context, userID int64, amount int64, expiresAt *time.Time, note *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tempBalanceErr != nil {
		return f.tempBalanceErr
	}
	if _, ok := f.users[userID]; !ok {
		return missingErr(userID)
	}
	f.tempBalances = append(f.tempBalances, fakeTempBalance{UserID: userID, Amount: amount, ExpiresAt: expiresAt, Note: note})
	return nil
}

// ListUserTempBalances 用户侧有效临时额度（编译兜底：按有效过滤语义模拟——
// amount > 0 且未过期；ID/CreatedAt 恒 0，fake 行无该字段）。
func (f *fakeStore) ListUserTempBalances(ctx context.Context, userID int64) ([]*domain.TempBalance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.TempBalance
	for _, tb := range f.tempBalances {
		if tb.UserID != userID || tb.Amount <= 0 {
			continue
		}
		if tb.ExpiresAt != nil && !tb.ExpiresAt.After(time.Now()) {
			continue
		}
		out = append(out, &domain.TempBalance{UserID: tb.UserID, Amount: tb.Amount, ExpiresAt: tb.ExpiresAt, Note: tb.Note})
	}
	return out, nil
}

// ListTempBalances 管理侧全量临时额度（编译兜底：全量视角 + userID 筛选；
// fake 不做排序/分页语义）。
func (f *fakeStore) ListTempBalances(ctx context.Context, q repository.ListQuery, userID int64) ([]*domain.TempBalance, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*domain.TempBalance
	for _, tb := range f.tempBalances {
		if userID > 0 && tb.UserID != userID {
			continue
		}
		out = append(out, &domain.TempBalance{UserID: tb.UserID, Amount: tb.Amount, ExpiresAt: tb.ExpiresAt, Note: tb.Note})
	}
	return out, int64(len(out)), nil
}

// ListUserBalanceLogs 某用户的余额变动记录（编译兜底：按 user_id 过滤；fake 不做
// 排序/分页语义——行内容/顺序断言直接读 f.balanceLogs）。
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
	return out, int64(len(out)), nil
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
	s := &domain.Setting{Key: key, Type: typ, Value: value}
	f.settings[key] = s
	return &domain.Setting{Key: key, Type: typ, Value: value}, nil
}

// --- KeyStore / GroupAssignmentStore test implementations ---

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
	return out, int64(len(out)), nil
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
	f.updateKeyCalls++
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
	delete(f.assignMult, [2]int64{groupID, userID}) // 撤销即清除专属倍率（真实 FK 级联同行）
	return nil
}

// SetAssignmentMultiplier 设置/清除该用户在该组的专属价格倍率：
// 按组——用户在不同组可有不同倍率；nil = 清除为未设置 → 回退组倍率。
func (f *fakeStore) SetAssignmentMultiplier(ctx context.Context, groupID, userID int64, m *int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Contains(f.assign[groupID], userID) {
		return missingErr(userID) // 授予行必须已存在（service 先 Grant 再 Set）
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

// --- 原子资源更新（UserStore 扩展；tx 版见 fakeTx） ---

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
		u.MaxConcurrency = value // 0 = 不限 → 直接设为 value（决策 2）
	} else {
		u.MaxConcurrency += value
	}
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

// --- 兑换码（RedemptionStore 计费前基础设施） ---

// WithTx 事务语义模拟：fn 内变更先入暂存（fakeTx 持有主视图的
// 深拷贝），fn 返回 nil → 提交（整体替换主视图），返回错误 → 丢弃（主视图
// 不变）——回滚断言（use 冲突/用尽 → 余额/并发不变）的前提。持锁贯穿整个
// 事务，模拟串行执行。
func (f *fakeStore) WithTx(ctx context.Context, fn func(repository.TxStore) error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 组织资金事务整事务错误注入（P3 pgretry 用例）：错误在 fn 之前返回 = 事务在
	// 第一条语句/提交处被 PG 判 40P01/55P03 的形态；重试由 withOrgWriteRetry 驱动，
	// 注入队列跨多次 WithTx 按 FIFO 消费。
	if err := f.orgFundTxErrs.next(); err != nil {
		return err
	}
	tx := &fakeTx{
		codes:  cloneCodeMap(f.codes),
		uses:   cloneUseMap(f.uses),
		users:  cloneUserMap(f.users),
		temps:  slices.Clone(f.temps),
		orders: cloneOrderMap(f.orders),
		nextID: f.nextID,
		// 支付注入缝（orderErrs 共享指针：重试跨多次 WithTx 仍按 FIFO 消费）。
		orderErrs:   f.orderErrs,
		markPaidErr: f.markPaidErr,
		// mgmtKeys 管理 key 暂存（同 WithTx 提交/回滚）。
		mgmtKeys: cloneMgmtKeyMap(f.mgmtKeys),
		// 余额变动记录（注册/建用户/改余额/兑换写行；注入透传）
		balanceLogs:      slices.Clone(f.balanceLogs),
		balanceLogErr:    f.createBalanceLogErr,
		balanceLogErrs:   f.balanceLogErrs,
		createUserUnique: f.createUserUnique,
		updateUserErr:    f.updateUserTxErr,
		// 授予面（assignment 替换循环入事务；error 注入透传）
		assign:     cloneAssignMap(f.assign),
		assignMult: maps.Clone(f.assignMult),
		revokeErr:  f.revokeGroupErr,
		// 账号/扩展/归组面（codex 导入 imported 行单行事务；注入透传）
		accs:          cloneAccMap(f.accs),
		accExts:       cloneAccExtMap(f.accExts),
		accGroups:     cloneAccGroupsMap(f.accGroups),
		groups:        cloneGroupMap(f.groups),
		priceEntries:  clonePriceEntryMap(f.priceEntries),
		priceVariants: clonePriceVariantMap(f.priceVariants),
		// 分组价格覆盖视图（写替换/删除暂存；提交整体替换、回滚丢弃）。
		groupPriceOverrides: cloneGroupPriceOverrideMap(f.groupPriceOverrides),
		upsertErr:           f.txUpsertExtErr,
		// 组织政策轴（成员/授予替换暂存；提交写回、回滚丢弃）。
		orgMembers: cloneOrgMemberMap(f.orgMembers),
		orgAssigns: cloneOrgAssignMap(f.orgAssigns),
		// 组织资金轴（P3）：钱包/台账/成员资金事实同事务暂存。
		orgWallets:     cloneOrgWalletMap(f.orgWallets),
		orgLedger:      cloneOrgLedgerMap(f.orgLedger),
		orgFundMembers: cloneOrgFundMemberMap(f.orgFundMembers),
		// 订阅制子面（套餐/订阅/周期/事件/授信；提交写回、回滚丢弃）。
		fakeSubState: f.fakeSubState.clone(),
	}
	fnErr := fn(tx)
	// Lock/调用序观测回写（提交/回滚都记录——断言「事务内按序执行」不依赖提交）。
	f.groupPriceLockOrder = append(f.groupPriceLockOrder, tx.groupPriceLockOrder...)
	f.groupPriceCallOrder = append(f.groupPriceCallOrder, tx.groupPriceCallOrder...)
	f.orgFundTxOps = append(f.orgFundTxOps, tx.orgFundTxOps...)
	if fnErr != nil {
		return fnErr // 回滚：暂存丢弃
	}
	f.codes, f.uses, f.users, f.temps, f.orders, f.nextID = tx.codes, tx.uses, tx.users, tx.temps, tx.orders, tx.nextID
	f.balanceLogs = tx.balanceLogs
	f.assign, f.assignMult = tx.assign, tx.assignMult
	f.accs, f.accExts, f.accGroups = tx.accs, tx.accExts, tx.accGroups
	f.priceEntries, f.priceVariants = tx.priceEntries, tx.priceVariants
	f.groupPriceOverrides = tx.groupPriceOverrides
	f.mgmtKeys = tx.mgmtKeys
	f.orgMembers, f.orgAssigns = tx.orgMembers, tx.orgAssigns
	f.orgWallets, f.orgLedger, f.orgFundMembers = tx.orgWallets, tx.orgLedger, tx.orgFundMembers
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

// fakeTx 事务暂存视图（WithTx 内）：方法语义镜像真实 repo（错误格式同源），
// 变更只落暂存，提交/回滚由 WithTx 决定。
type fakeTx struct {
	// 订阅制子面暂存（spec `subscription-service` D2a；提交写回、回滚丢弃）。
	fakeSubState
	codes  map[int64]*domain.RedemptionCode
	uses   map[int64]*domain.RedemptionUse
	users  map[int64]*domain.User
	temps  []*fakeTempRow
	nextID int64
	// 组织政策轴替换写（暂存；提交写回 fakeStoreOrgs、回滚丢弃）。
	orgMembers map[int64][]*domain.OrgMember
	orgAssigns map[int64][]*domain.OrgGroupAssignment
	// 组织资金轴暂存（P3；提交写回 fakeStore、回滚丢弃）。
	orgWallets     map[int64]*domain.OrgWallet
	orgLedger      map[int64][]*domain.OrgBalanceLog
	orgFundMembers map[int64]map[int64]*domain.OrgFundMember
	// orgLockOrder 记录事务内 LockOrganization 的调用序（断言「锁组织是第一句」）。
	orgLockOrder []int64
	// mgmtKeys 管理 API key 暂存（创建随外层事务提交/回滚，spec 2026-10-09）。
	mgmtKeys map[int64]*domain.ManagementKey
	// 余额变动记录（暂存；balanceLogErr 注入 CreateBalanceLog 失败 → 回滚断言）
	balanceLogs   []*domain.BalanceLog
	balanceLogErr error
	// balanceLogErrs 可重试冲突的 FIFO 注入（M1；与 fakeStore 共享同一指针，跨
	// 多次 WithTx 仍按序消费）。
	balanceLogErrs *errQueue
	// createUserUnique 事务内 CreateUser 强制 email 唯一（并发重复邮箱竞态）。
	createUserUnique bool
	// updateUserErr 注入事务内 UpdateUser 失败（重试超限/回滚测试）。
	updateUserErr error
	// 授予面：assign/assignMult 同 fakeStore 语义；revokeErr 注入
	// 替换中途失败（回滚断言用）。
	assign     map[int64][]int64
	assignMult map[[2]int64]*int
	revokeErr  error
	// 账号/扩展/归组面（codex 导入 imported 行单行事务）：accs/accExts/
	// accGroups/groups 同 fakeStore 语义；upsertErr 注入 ext 写入失败（回滚
	// 断言用——无孤儿）。
	accs      map[int64]*domain.Account
	accExts   map[int64]*domain.AccountExt
	accGroups map[int64][]int64
	groups    map[int64]*domain.Group
	upsertErr error
	// 价格条目/变体（级联删除事务面；语义镜像真实 repo + fakeStore
	// DeletePriceEntryManual 已有级联行为）。
	priceEntries  map[string]*domain.PriceEntry
	priceVariants map[string][]*domain.PriceVariant
	// 分组价格覆盖暂存（spec group-price-override §7.1：替换/删除/计数都在写事务面；
	// Lock 只记录顺序不阻塞——真实互斥由 repository PG 测试钉）。
	groupPriceOverrides map[int64]map[string]*domain.GroupPriceOverride
	// groupPriceLockOrder 记录 LockGroupPriceWrites 收到的 groupID 序列（P3 写面
	// 用例断言「事务内先加锁再读写」用）。
	groupPriceLockOrder []int64
	// groupPriceCallOrder 记录事务内组价调用先后序（lock/get/count/replace/delete；
	// WithTx 回写到 store 供用例断言「按序执行」）。
	groupPriceCallOrder []string
	// orgFundTxOps 组织资金事务内的语句先后序（lock/credit_wallet/update_member/
	// reset_budget；WithTx 回写到 store 供 pgretry/锁序形态用例断言）。
	orgFundTxOps []string
	// 支付订单暂存（行锁读单 + 条件迁移置 paid；提交/回滚同 WithTx）。
	orders map[int64]*domain.Order
	// orderErrs 与 fakeStore **共享指针**（重试编排跨多次事务）；markPaidErr 单点注入。
	orderErrs   *errQueue
	markPaidErr error
}

var _ repository.TxStore = (*fakeTx)(nil)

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

// CreateUser 事务内建用户（注册/管理面建用户；镜像 fakeStore.CreateUser 语义）。
func (t *fakeTx) CreateUser(ctx context.Context, u *domain.User) (*domain.User, error) {
	if t.createUserUnique {
		for _, existing := range t.users {
			if existing.Email == u.Email {
				return nil, fmt.Errorf("%w: email=%q", repository.ErrConflict, u.Email)
			}
		}
	}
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

// UpdateUser 事务内条件更新（镜像 fakeStore.UpdateUser 语义：旧值不满足 → ErrConflict）。
func (t *fakeTx) UpdateUser(ctx context.Context, p *repository.UserPatch) (*domain.User, error) {
	if t.updateUserErr != nil {
		return nil, t.updateUserErr
	}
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

// CreateBalanceLog 事务内写入余额变动记录（暂存；balanceLogErr 注入失败 → 回滚）。
func (t *fakeTx) CreateBalanceLog(ctx context.Context, l *domain.BalanceLog) error {
	if err := t.balanceLogErrs.next(); err != nil { // M1：可重试失败按序注入
		return err
	}
	if t.balanceLogErr != nil {
		return t.balanceLogErr
	}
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
		return false, nil // 0 行受影响（真实：WHERE id 不命中）
	}
	if c.UsedCount >= c.MaxUses {
		return false, nil // 已用尽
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
	if t.revokeErr != nil {
		return t.revokeErr
	}
	t.assign[groupID] = slices.DeleteFunc(t.assign[groupID], func(u int64) bool { return u == userID })
	delete(t.assignMult, [2]int64{groupID, userID}) // 撤销即清除专属倍率（真实 FK 级联同行）
	return nil
}

// SetAssignmentMultiplier 设置/清除该用户在该组的专属价格倍率：
// 按组——用户在不同组可有不同倍率；nil = 清除为未设置 → 回退组倍率。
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
	if _, ok := t.accs[accountID]; !ok {
		return missingErr(accountID)
	}
	t.accGroups[accountID] = slices.Clone(groupIDs)
	return nil
}

// UpsertAccountExt 幂等写入（镜像 fakeStore 语义；upsertErr 注入回滚测试）。
func (t *fakeTx) UpsertAccountExt(ctx context.Context, e *domain.AccountExt) (*domain.AccountExt, error) {
	if t.upsertErr != nil {
		return nil, t.upsertErr
	}
	c := *e
	t.accExts[e.AccountID] = &c
	return &c, nil
}

func (t *fakeTx) FindAccountExtByCodexKey(ctx context.Context, codexEmail, codexAccountID string, credType credential.Type) (*domain.AccountExt, error) {
	return findFakeCodexExt(t.accExts, codexEmail, codexAccountID, credType)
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

// --- 模板/账号类型化扩展（TemplateExtStore / AccountExtStore） ---

// UpsertTemplateExt 守卫写镜像（真实 repo 同语义：事务内读旧值 → decide → 全列
// 替换含 NULL 清空）。「读旧值 → 判定 → 写」**在同一把 mutex 内**完成，所以 fake
// 上也能跑并发用例：任何别的 goroutine 都读不到中间态。
//
// decide 的返回值原样上抛（**不包装**）；decide 拒绝 ⇒ 不落任何改动（真 repo 的
// "事务回滚"在 fake 上等价于"什么都不写"）。decide == nil ⇒ panic（与真仓库同语义：
// nil 不是"不判定"，是"把 409 门关掉"）。
// 父行锁与 FK 是 DB 语义，fake 不复制。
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
	c := *e
	f.accExts[e.AccountID] = &c
	return &c, nil
}

// TryInsertAccountExt 先写者胜空插入（镜像真实 repo ON CONFLICT DO NOTHING
// 语义：已存在 → 跳过不覆盖返回 false；缺失 → 插入返回 true）。
func (f *fakeStore) TryInsertAccountExt(ctx context.Context, e *domain.AccountExt) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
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
		return nil, err // 注入非 ErrNotFound 故障（store 故障隔离测试）
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	c := *e
	return &c, nil
}

// GetOwnedAccountExt 作用域内 ext 单读镜像：管理面（无作用域）⇒ 同 GetAccountExt；
// 供应商面（scope.Set）⇒ 归属不符一律 ErrNotFound（与真实 repo 的 owner 谓词同语义
// ——谓词读 ctx，fake 同源读 ctx）。
func (f *fakeStore) GetOwnedAccountExt(ctx context.Context, accountID int64) (*domain.AccountExt, error) {
	f.mu.Lock()
	f.usageCredReads++
	scope := domain.AccountScopeFrom(ctx)
	defer f.mu.Unlock()
	if scope.Set {
		a, ok := f.accs[accountID]
		if !ok || a.DeletedAt != nil || !scope.MatchesOwner(a.SupplierUserID) {
			return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
		}
	}
	if err, ok := f.accExtErr[accountID]; ok {
		return nil, err // 注入非 ErrNotFound 故障（store 故障隔离测试）
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	c := *e
	return &c, nil
}

// GetOwnedAccountCredential 额度面凭据投影镜像：真实 repo 用**一条** JOIN SQL 同时取
// 凭据列与父行 K；fake 在同一临界区内读两份 map，等价于同一个快照。
func (f *fakeStore) GetOwnedAccountCredential(ctx context.Context, accountID int64) (*domain.AccountCredential, error) {
	f.mu.Lock()
	f.usageCredReads++
	scope := domain.AccountScopeFrom(ctx)
	defer f.mu.Unlock()
	if scope.Set {
		a, ok := f.accs[accountID]
		if !ok || a.DeletedAt != nil || !scope.MatchesOwner(a.SupplierUserID) {
			return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
		}
	}
	if err, ok := f.accExtErr[accountID]; ok {
		return nil, err
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID)
	}
	a, ok := f.accs[accountID]
	if !ok {
		return nil, fmt.Errorf("%w: account_id=%d missing", repository.ErrNotFound, accountID) // JOIN 无行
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
		if !ok || a.DeletedAt != nil || !scope.MatchesOwner(a.SupplierUserID) {
			return id, true, nil
		}
	}
	return 0, false, nil
}

// FindAccountExtByCodexKey 组合幂等键查重（批量导入；镜像真实 repo
// 双条件 AND——缺行 → ErrNotFound）。
func (f *fakeStore) FindAccountExtByCodexKey(ctx context.Context, codexEmail, codexAccountID string, credType credential.Type) (*domain.AccountExt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return findFakeCodexExt(f.accExts, codexEmail, codexAccountID, credType)
}

// findFakeCodexExt 镜像真实 repo 的身份组收窄：同组内优先同类型行，否则组内
// 最早行（调用方据此判跨类型冲突）；组外行（例如同一 ChatGPT 账号的 BPS 行）
// 不参与 Codex 查重。
func findFakeCodexExt(exts map[int64]*domain.AccountExt, codexEmail, codexAccountID string, credType credential.Type) (*domain.AccountExt, error) {
	group := credType.IdentityGroup()
	inGroup := func(t credential.Type) bool {
		for _, g := range group {
			if g == t {
				return true
			}
		}
		return false
	}
	var bestSame, bestAny *domain.AccountExt
	for _, e := range exts {
		if e.CodexEmail == nil || *e.CodexEmail != codexEmail ||
			e.CodexAccountID == nil || *e.CodexAccountID != codexAccountID ||
			!inGroup(e.CredentialType) {
			continue
		}
		if bestAny == nil || e.AccountID < bestAny.AccountID {
			bestAny = e
		}
		if e.CredentialType == credType && (bestSame == nil || e.AccountID < bestSame.AccountID) {
			bestSame = e
		}
	}
	pick := bestSame
	if pick == nil {
		pick = bestAny
	}
	if pick == nil {
		return nil, fmt.Errorf("%w: codex_email=%q codex_account_id=%q missing", repository.ErrNotFound, codexEmail, codexAccountID)
	}
	c := *pick
	return &c, nil
}

// WriteOAuthRotation oauth 凭据三列部分更新（镜像真实 repo 部分更新语义——
// 其余列零触碰）；**提交围栏** account.identity_revision = expected（镜像生产的
// 同一条 SQL 谓词）⇒ K 已推进时返回 ErrStaleIdentityRevision；行缺失 → ErrNotFound。
func (f *fakeStore) WriteOAuthRotation(ctx context.Context, accountID int64, expectedIdentityRevision int64, at, rt string, expiresAt *time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.accExts[accountID]
	if !ok {
		return fmt.Errorf("%w: account_id=%d ext row missing", repository.ErrNotFound, accountID)
	}
	if acc, ok := f.accs[accountID]; ok && acc.IdentityRevision != expectedIdentityRevision {
		return fmt.Errorf("%w: account_id=%d rotation from stale identity revision %d",
			repository.ErrStaleIdentityRevision, accountID, expectedIdentityRevision)
	}
	e.CodexOAuthToken = &at
	e.CodexOAuthRefreshToken = &rt
	e.CodexOAuthExpiresAt = expiresAt
	return nil
}

// AdminWriteOAuthRotationCAS 管理员 OAuth 轮转镜像（fenced + ext 行缺失 → ErrNotFound）。
func (f *fakeStore) AdminWriteOAuthRotationCAS(ctx context.Context, accountID int64, expectedRevision int64, at, rt string, expiresAt *time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	acc, ok := f.accs[accountID]
	if !ok {
		return missingErr(accountID)
	}
	if acc.LifecycleRevision != expectedRevision {
		return fmt.Errorf("%w: account_id=%d expected revision %d stale", repository.ErrConflict, accountID, expectedRevision)
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return fmt.Errorf("%w: account_id=%d ext row missing", repository.ErrNotFound, accountID)
	}
	e.CodexOAuthToken = &at
	e.CodexOAuthRefreshToken = &rt
	e.CodexOAuthExpiresAt = expiresAt
	acc.LifecycleRevision = expectedRevision + 1
	return nil
}

func (f *fakeStore) AdminWritePATKeyCAS(ctx context.Context, accountID int64, expectedRevision int64, patKey string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	acc, ok := f.accs[accountID]
	if !ok {
		return missingErr(accountID)
	}
	if acc.LifecycleRevision != expectedRevision {
		return fmt.Errorf("%w: account_id=%d expected revision %d stale", repository.ErrConflict, accountID, expectedRevision)
	}
	e, ok := f.accExts[accountID]
	if !ok {
		return fmt.Errorf("%w: account_id=%d ext row missing", repository.ErrNotFound, accountID)
	}
	e.CodexPATKey = &patKey
	acc.LifecycleRevision = expectedRevision + 1
	return nil
}

func (f *fakeStore) AdminUpsertAccountExtCAS(ctx context.Context, e *domain.AccountExt, expectedRevision int64) (*domain.AccountExt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	acc, ok := f.accs[e.AccountID]
	if !ok {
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

// --- 兑换码非事务面（管理端 CRUD 用；错误格式镜像真实 repo） ---

func (f *fakeStore) CreateCodes(ctx context.Context, codes []*domain.RedemptionCode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.codesConflictAlways {
		return fmt.Errorf("%w: code 唯一冲突（批量插入全败）", repository.ErrConflict)
	}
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

// DeactivateCodes 批量失效（单事务模拟）：已 disabled no-op；缺失 id 由
// service 层先查（fake 同真实 repo：不报错）。返回新失效数。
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

// --- 邮件模板 / 验证码 fake（email service） ---

func emailCodeKey(email, purpose string) string { return email + "|" + purpose }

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
	if f.emailTemplateDeleteErr != nil {
		return f.emailTemplateDeleteErr
	}
	if _, ok := f.emailTemplates[purpose]; !ok {
		return fmt.Errorf("%w: purpose=%s", repository.ErrNotFound, purpose)
	}
	delete(f.emailTemplates, purpose)
	return nil
}

func (f *fakeStore) GetEmailCode(ctx context.Context, email, purpose string) (*domain.EmailCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.emailCodes[emailCodeKey(email, purpose)]; ok {
		cc := *c
		return &cc, nil
	}
	return nil, nil
}

func (f *fakeStore) UpsertEmailCode(ctx context.Context, email, purpose, sha256 string, expiresAt time.Time) (*domain.EmailCode, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 机会式清理：删除所有已过期验证码（与真实 repo 的 driver Exec 语义对齐）。
	now := time.Now()
	for k, v := range f.emailCodes {
		if v.ExpiresAt.Before(now) {
			delete(f.emailCodes, k)
		}
	}
	key := emailCodeKey(email, purpose)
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
	key := emailCodeKey(email, purpose)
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
	key := emailCodeKey(email, purpose)
	if _, ok := f.emailCodes[key]; !ok {
		return fmt.Errorf("%w: email=%s purpose=%s", repository.ErrNotFound, email, purpose)
	}
	delete(f.emailCodes, key)
	return nil
}

// --- SupplierStore fake（spec 2026-10-09 §6.1/§6.2）---

func (f *fakeStore) SupplierOverview(_ context.Context, uid int64) (*domain.SupplierOverview, error) {
	if f.supplierOverviews != nil {
		if o, ok := f.supplierOverviews[uid]; ok {
			return o, nil
		}
	}
	return &domain.SupplierOverview{}, nil
}

func (f *fakeStore) SupplierChunks(_ context.Context, _ int64, _, _ int) ([]domain.SupplierChunk, int64, error) {
	return nil, 0, nil
}

func (f *fakeStore) SupplierEarnings(_ context.Context, _ int64, _, _ int) ([]domain.SupplierEarning, int64, error) {
	return nil, 0, nil
}

func (f *fakeStore) ListSupplierSettlements(_ context.Context, uid int64, _, _ int) ([]*domain.SupplierSettlement, int64, error) {
	out := make([]*domain.SupplierSettlement, 0)
	for _, s := range f.supplierSettlements {
		if s.SupplierUserID == uid {
			out = append(out, s)
		}
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) ApplySettlement(_ context.Context, req domain.ApplySettlementRequest, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	f.lastSupplierApplyActor = actor
	if f.supplierApplyErr != nil {
		return nil, f.supplierApplyErr
	}
	s := &domain.SupplierSettlement{
		ID: int64(len(f.supplierSettlements) + 1), SupplierUserID: req.SupplierUID,
		Kind: req.Kind, AmountMillis: req.AmountMillis, Status: domain.SettlementPending,
		Revision: 1, RequestKey: req.RequestKey, RequestedOperator: req.OperatorUID, Note: req.Note,
	}
	f.supplierSettlements = append(f.supplierSettlements, s)
	return s, nil
}

// --- SupplierAdminStore 替身（spec 2026-10-09 §6.3/§6.5）---

func (f *fakeStore) ListSupplierSettlementsAdmin(_ context.Context, filter domain.SupplierSettlementFilter, _, _ int) ([]*domain.SupplierSettlement, int64, error) {
	out := make([]*domain.SupplierSettlement, 0, len(f.supplierSettlements))
	for _, s := range f.supplierSettlements {
		if filter.Status != nil && s.Status != *filter.Status {
			continue
		}
		if filter.Kind != nil && s.Kind != *filter.Kind {
			continue
		}
		out = append(out, s)
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) ListSupplierBalances(_ context.Context, _, _ int) ([]domain.SupplierBalance, int64, error) {
	out := make([]domain.SupplierBalance, 0, len(f.supplierBalances))
	for _, b := range f.supplierBalances {
		out = append(out, *b)
	}
	return out, int64(len(out)), nil
}

func (f *fakeStore) PatchSupplierBalance(_ context.Context, uid int64, p domain.SupplierBalancePatch) (*domain.SupplierBalance, error) {
	b, ok := f.supplierBalances[uid]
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

// fakeSettlementMutation 定位结算单并复核 revision；不存在 ⇒ ErrNotFound，
// 陈旧 ⇒ ErrStaleRevision。fn 原地改状态。
func (f *fakeStore) fakeSettlementMutation(id, expectedRevision int64, fn func(s *domain.SupplierSettlement) error) (*domain.SupplierSettlement, error) {
	for _, s := range f.supplierSettlements {
		if s.ID != id {
			continue
		}
		if s.Revision != expectedRevision {
			return nil, repository.ErrStaleRevision
		}
		if err := fn(s); err != nil {
			return nil, err
		}
		s.Revision++
		return s, nil
	}
	return nil, repository.ErrNotFound
}

func (f *fakeStore) ApproveSettlement(_ context.Context, id, expectedRevision int64, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	return f.fakeSettlementMutation(id, expectedRevision, func(s *domain.SupplierSettlement) error {
		if s.Status != domain.SettlementPending {
			return repository.ErrStaleRevision
		}
		s.Status = domain.SettlementApproved
		return nil
	})
}

func (f *fakeStore) RejectSettlement(_ context.Context, id, expectedRevision int64, reason *string, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	return f.fakeSettlementMutation(id, expectedRevision, func(s *domain.SupplierSettlement) error {
		if s.Status != domain.SettlementPending && s.Status != domain.SettlementApproved {
			return repository.ErrStaleRevision
		}
		s.Status = domain.SettlementRejected
		s.RejectReason = reason
		if b, ok := f.supplierBalances[s.SupplierUserID]; ok {
			b.Available += s.AmountMillis
		}
		return nil
	})
}

func (f *fakeStore) ClaimSettlement(_ context.Context, id, expectedRevision, amountMillis int64, payee domain.SupplierPayeeSnapshot, risk domain.SupplierRiskEvidence, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	if amountMillis <= 0 || payee.PayeeName == "" || payee.Account == "" || payee.Unit == "" || risk.Reference == "" || risk.Summary == "" {
		return nil, repository.ErrInvalidInput
	}
	return f.fakeSettlementMutation(id, expectedRevision, func(s *domain.SupplierSettlement) error {
		if s.Status != domain.SettlementApproved {
			return repository.ErrStaleRevision
		}
		if amountMillis != s.AmountMillis {
			return repository.ErrInvalidInput
		}
		s.Status = domain.SettlementPaying
		return nil
	})
}

func (f *fakeStore) ConfirmFailedSettlement(_ context.Context, id, expectedRevision int64, in domain.SupplierPayoutFailureConfirmation, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	return f.fakeSettlementMutation(id, expectedRevision, func(s *domain.SupplierSettlement) error {
		if s.Status != domain.SettlementPaying {
			return repository.ErrStaleRevision
		}
		s.Status = domain.SettlementApproved
		s.PayoutFailureReason = &in.Reason
		return nil
	})
}

func (f *fakeStore) PaidSettlement(_ context.Context, id, expectedRevision int64, externalRef string, _ domain.FundsActor) (*domain.SupplierSettlement, error) {
	return f.fakeSettlementMutation(id, expectedRevision, func(s *domain.SupplierSettlement) error {
		if s.Status != domain.SettlementPaying {
			return repository.ErrStaleRevision
		}
		s.Status = domain.SettlementPaid
		s.ExternalRef = &externalRef
		if b, ok := f.supplierBalances[s.SupplierUserID]; ok {
			b.LifetimePaid += s.AmountMillis
		}
		return nil
	})
}

func (f *fakeStore) AdminApplySettlement(ctx context.Context, req domain.ApplySettlementRequest, actor domain.FundsActor) (*domain.SupplierSettlement, error) {
	if _, ok := f.supplierBalances[req.SupplierUID]; !ok {
		return nil, repository.ErrNotFound
	}
	return f.ApplySettlement(ctx, req, actor)
}

// --- 出口代理条目 fake（spec-proxy-pool M1b 写面） ---

// fakeProxyRow 代理条目替身：domain.Proxy + 软删标记。真实仓库软删只置
// deleted_at，读面（Get/List）按同一谓词过滤——替身保留该标记才能钉住
// 「软删 = 不存在」的语义（否则 service 的 404 断言会假绿）。
type fakeProxyRow struct {
	p         domain.Proxy
	deletedAt *time.Time
}

// accountClone 深拷贝账号行：ProxyID 是指针列，浅拷贝会让被写路径与测试共享同一
// 指针——一处 Set 就同时改了「库里的值」，断言随之恒真。
func accountClone(a *domain.Account) *domain.Account {
	c := *a
	if a.ProxyID != nil {
		v := *a.ProxyID
		c.ProxyID = &v
	}
	return &c
}

// proxyIDValue 指针列 → 按值比较用的旧值（nil = NULL = 0，与仓库 COALESCE 同口径）。
func proxyIDValue(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}

// fakeProxyVisible 镜像仓库的 proxyOwnerPred（spec §3.6）：供应商面只看得到自己的
// 条目（`owner_uid = scope.OwnerUID`），管理面看全部。平台代理（OwnerUID == nil）
// 在任何 Set 作用域下都不可见——SQL 的 `owner_uid = X` 对 NULL 恒 unknown，替身
// 必须同口径，否则「平台池不是公共池」这条门禁在替身上会恒真。
func fakeProxyVisible(scope domain.AccountScope, p domain.Proxy) bool {
	if !scope.Set {
		return true
	}
	return p.OwnerUID != nil && *p.OwnerUID == scope.OwnerUID
}

// fakeProxySameOwner 报告两条归属是否同一域（nil 与 nil 视为同一域 = 平台池）。
//
// 这个名字唯一的**域**是每归属（spec §2.5 的两条部分唯一索引）：平台池内互不同名、
// 同一供应商内互不同名，**跨归属可同名**。替身必须同口径——按全局唯一模拟会让"供应商
// B 用平台池/别人已占的名字"这一合法路径在替身上变成 409，用例于是测到一个不存在的约束。
func fakeProxySameOwner(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (f *fakeStore) CreateProxy(ctx context.Context, in repository.ProxyCreate) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 归属由作用域钉死（镜像真实的 CreateProxy）：供应商面恒本人，管理面落 NULL。
	var owner *int64
	if scope := domain.AccountScopeFrom(ctx); scope.Set {
		o := scope.OwnerUID
		owner = &o
	}
	for _, row := range f.proxies {
		// 唯一索引不含 deleted_at ⇒ 软删不释放名字（与 template 同语义）。
		if row.p.Name == in.Name && fakeProxySameOwner(row.p.OwnerUID, owner) {
			return 0, fmt.Errorf("%w: name=%q", repository.ErrConflict, in.Name)
		}
	}
	p := domain.Proxy{
		Name: in.Name, Scheme: in.Scheme, Host: in.Host, Port: in.Port,
		Enabled: in.Enabled, Remark: in.Remark,
		Username: in.Username, Password: in.Password,
		OwnerUID: owner,
	}
	p.ID = f.nextID
	f.nextID++
	f.proxies[p.ID] = &fakeProxyRow{p: p}
	return p.ID, nil
}

func (f *fakeStore) ListProxies(ctx context.Context) ([]domain.Proxy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	scope := domain.AccountScopeFrom(ctx)
	ids := make([]int64, 0, len(f.proxies))
	for id := range f.proxies {
		ids = append(ids, id)
	}
	slices.Sort(ids) // 真实仓库 ORDER BY id（列表稳定序）
	out := make([]domain.Proxy, 0, len(ids))
	for _, id := range ids {
		if row := f.proxies[id]; row.deletedAt == nil && fakeProxyVisible(scope, row.p) {
			out = append(out, row.p)
		}
	}
	return out, nil
}

func (f *fakeStore) GetProxy(ctx context.Context, id int64) (domain.Proxy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.proxies[id]
	if !ok || row.deletedAt != nil || !fakeProxyVisible(domain.AccountScopeFrom(ctx), row.p) {
		return domain.Proxy{}, missingErr(id)
	}
	return row.p, nil
}

// LookupProxyForBinding **不受作用域限制**（镜像真实仓库）：绑定谓词判的是
// 「能不能绑」而不是「能不能看」，见 ProxyRepo.LookupProxyForBinding 注释。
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
	// 先存在性/可见性（= 真实 UPDATE 的 WHERE 子句）：命中 0 行 ⇒ ErrNotFound，且此时
	// 索引根本不会被检查。顺序反了会让"更新一条越域/已删的条目"错报成 409。
	row, ok := f.proxies[in.ID]
	if !ok || row.deletedAt != nil || !fakeProxyVisible(domain.AccountScopeFrom(ctx), row.p) {
		return missingErr(in.ID)
	}
	// 再唯一冲突（= 真实的部分唯一索引裁决），域是**每归属**。
	for _, other := range f.proxies {
		if other.p.ID != in.ID && other.p.Name == in.Name && fakeProxySameOwner(other.p.OwnerUID, row.p.OwnerUID) {
			return fmt.Errorf("%w: name=%q", repository.ErrConflict, in.Name)
		}
	}
	// 从当前行出发，只覆盖 DTO 里的可写列：归属、探测三列、时间戳不在 DTO 里，
	// 因此**不可能**被这次更新改写（与真实仓库的 SET 列表同形，但不再靠纪律维持）。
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
	if !ok || row.deletedAt != nil || !fakeProxyVisible(domain.AccountScopeFrom(ctx), row.p) {
		return missingErr(id)
	}
	now := time.Now()
	row.deletedAt = &now
	// 同事务解绑连坐（镜像真实仓库）：**范围随归属**——平台代理解绑所有引用，私池
	// 代理只解绑其主的账号（`supplier_user_id = owner`）。
	for _, a := range f.accs {
		if a.ProxyID == nil || *a.ProxyID != id {
			continue
		}
		if row.p.OwnerUID != nil && a.SupplierUserID != *row.p.OwnerUID {
			continue
		}
		a.ProxyID = nil
	}
	return nil
}

func (f *fakeStore) WriteProxyProbe(ctx context.Context, id int64, at time.Time, ok bool, errText, ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, exists := f.proxies[id]
	if !exists || row.deletedAt != nil || !fakeProxyVisible(domain.AccountScopeFrom(ctx), row.p) {
		return missingErr(id)
	}
	row.p.LastProbeAt = &at
	row.p.LastProbeOK = ok
	row.p.LastProbeError = errText
	row.p.LastProbeIP = ip
	return nil
}

// --- 支付订单（spec 支付网关 §4-1/§4-4；PaymentStore 读面 + TxStore 两个订单方法） ---

// errQueue 依次吐出注入错误的 FIFO。fakeStore 只持有指针，fakeTx 共享它，故
// "2 次 40P01 + 1 次成功"这类跨多次事务重试的编排也能按序注入（P25）。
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
		c := *v
		out[k] = &c
	}
	return out
}

// LockOrderByOutTradeNo 事务内按单号加行锁读单：注入错误优先（P25），否则命中
// 暂存；缺行 → repository.ErrNotFound 包装（与真实 repo 同形）。
func (t *fakeTx) LockOrderByOutTradeNo(ctx context.Context, outTradeNo string) (*domain.Order, error) {
	if err := t.orderErrs.next(); err != nil {
		return nil, err
	}
	for _, o := range t.orders {
		if o.OutTradeNo == outTradeNo {
			c := *o
			return &c, nil
		}
	}
	return nil, fmt.Errorf("%w: out_trade_no=%q", repository.ErrNotFound, outTradeNo)
}

// MarkOrderPaid 条件迁移（镜像真实 repo：WHERE status='pending'；命中 0 行 →
// repository.ErrConflict）。P4b 的 repo 级用例在 fake 与 PG 双跑。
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
// A 批只做「能编译的最小替身」：账户/渠道语义（选路、ConfigSchema 掩码、
// config_error、capabilities 校验、软停幂等）由需要它们的用例各自在
// `*Store` 包装里按需实现（见 payment_schema_mask_test.go 与
// payment_unit_test.go 的 paymentMethodsChannelStore）。此处一律
// 返回「不存在 / 空列表」——任何误触达的用例会**响亮失败**，而不是被一个宽容的
// 假实现悄悄放过。
//
// 命名带 Payment 前缀是硬要求：本替身已实现上游账号集的 CreateAccount /
// GetAccount / ListAccounts（名字相同、参数不同），Go 不允许同类型重载。
func (f *fakeStore) CreatePaymentAccount(_ context.Context, _ *domain.PaymentAccount) (*domain.PaymentAccount, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) GetPaymentAccountByKey(_ context.Context, _ string) (*domain.PaymentAccount, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) ListPaymentAccounts(_ context.Context) ([]*domain.PaymentAccount, error) {
	return nil, nil
}

func (f *fakeStore) UpdatePaymentAccount(_ context.Context, _ string, _ repository.AccountUpdate) (*domain.PaymentAccount, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) SoftDeletePaymentAccount(_ context.Context, _ string) error {
	return repository.ErrNotFound
}

func (f *fakeStore) UpsertPaymentChannel(_ context.Context, _ int64, _ *domain.PaymentChannel) (*domain.PaymentChannel, error) {
	return nil, repository.ErrNotFound
}

func (f *fakeStore) DeletePaymentChannel(_ context.Context, _ int64, _ string) error {
	return repository.ErrNotFound
}

func (f *fakeStore) ListPaymentChannels(_ context.Context, _ int64) ([]*domain.PaymentChannel, error) {
	return nil, nil
}

// ListAllPaymentChannels 全量渠道（§19-2 / P56 的取数口）。基座返回空表：需要
// 渠道形状的用例各自在包装 store 里覆写（见 paymentMethodsChannelStore）。
func (f *fakeStore) ListAllPaymentChannels(_ context.Context) ([]*domain.PaymentChannel, error) {
	return nil, nil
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
	c := *o
	f.orders[c.ID] = &c
	out := c
	return &out, nil
}

func (f *fakeStore) GetOrderByID(ctx context.Context, id int64) (*domain.Order, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[id]
	if !ok {
		return nil, missingErr(id)
	}
	c := *o
	return &c, nil
}

// ListOrders 语义镜像真实 repo：筛选 + id 倒序 + limit 默认 20/上限 100。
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
		c := *o
		rows = append(rows, &c)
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

// MarkOrderNotifyFailure 镜像真实 repo：`WHERE status <> 'paid'`（closed 分支
// 也要能写进，F36），fail_count 尽力 +1。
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

// CloseOrder 单语句原子关单（WHERE id=? AND status='pending'）。
func (f *fakeStore) CloseOrder(ctx context.Context, id int64, failReason *string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[id]
	if !ok || o.Status != domain.OrderStatusPending {
		return false, nil
	}
	o.Status = domain.OrderStatusClosed
	if failReason != nil {
		r := *failReason
		o.FailReason = &r
	}
	return true, nil
}

// ResolveOrder 写 resolved_at（已标记 → false）。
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

// UpdateOrderRawNotify 只写 raw_notify（sync 非 paid 分支）。
func (f *fakeStore) UpdateOrderRawNotify(ctx context.Context, id int64, rawNotify *string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.orders[id]
	if !ok {
		return missingErr(id)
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
// `fakeSubState` 是订阅三表（plans/subscriptions/subscription_cycles）+
// `subscription_events` + 授信行（temp_balances 的订阅侧视图）的**内存实现**：
// service 单测用它验证派生逻辑与门禁顺序（feature 关 / 无套餐 / 有活跃 / 降级 /
// 余额不足 …）。
//
// 订阅**订单**不在这里：`orders` 是既有表，`fakeStore.orders` / `fakeTx.orders`
// 已经是它的载体（`CreateSubscriptionOrder` 直接写那一份，`LockOrderByOutTradeNo`
// 也就读得到——履约测试需要这一点）。
//
// **事务语义**：`fakeTx` 持有一份克隆，`WithTx` 成功时整体写回、失败时丢弃（与其它
// 子面同款）。真实 SQL 行为（ON CONFLICT、FOR UPDATE、`settled_at IS NULL` 谓词、
// 部分唯一索引、条件扣款）由 `internal/repository` 的 PG 用例覆盖——fake 只保证
// **service 的分支与顺序**可测。
type fakeSubState struct {
	plans  map[int64]*domain.SubscriptionPlan
	subs   map[int64]*domain.Subscription
	cycles map[int64]*domain.SubscriptionCycle
	events []*domain.SubscriptionEvent
	grants map[int64]*domain.TempBalance
	seq    int64
}

func newFakeSubState() fakeSubState {
	return fakeSubState{
		plans:  make(map[int64]*domain.SubscriptionPlan),
		subs:   make(map[int64]*domain.Subscription),
		cycles: make(map[int64]*domain.SubscriptionCycle),
		grants: make(map[int64]*domain.TempBalance),
		seq:    1000,
	}
}

func (s fakeSubState) clone() fakeSubState {
	out := fakeSubState{
		plans:  make(map[int64]*domain.SubscriptionPlan, len(s.plans)),
		subs:   make(map[int64]*domain.Subscription, len(s.subs)),
		cycles: make(map[int64]*domain.SubscriptionCycle, len(s.cycles)),
		grants: make(map[int64]*domain.TempBalance, len(s.grants)),
		events: slices.Clone(s.events),
		seq:    s.seq,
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

// seedPlan 往 fake 里种一个套餐（单测夹具）。
func (f *fakeStore) seedPlan(p domain.SubscriptionPlan) *domain.SubscriptionPlan {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p.ID == 0 {
		p.ID = f.seq
		f.seq++
	}
	c := p
	f.plans[p.ID] = &c
	out := c
	return &out
}

// seedSubscription 往 fake 里种一个订阅行（单测夹具；`grants` 里可再种授信行）。
func (f *fakeStore) seedSubscription(s domain.Subscription) *domain.Subscription {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s.ID == 0 {
		s.ID = f.seq
		f.seq++
	}
	c := s
	f.subs[s.ID] = &c
	out := c
	return &out
}

// seedCycle 往 fake 里种一个周期行（单测夹具）。
func (f *fakeStore) seedCycle(c domain.SubscriptionCycle) *domain.SubscriptionCycle {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c.ID == 0 {
		c.ID = f.seq
		f.seq++
	}
	row := c
	f.cycles[c.ID] = &row
	out := c
	return &out
}

// seedGrant 往 fake 里种一笔授信行（单测夹具）。
func (f *fakeStore) seedGrant(g domain.TempBalance) *domain.TempBalance {
	f.mu.Lock()
	defer f.mu.Unlock()
	if g.ID == 0 {
		g.ID = f.seq
		f.seq++
	}
	c := g
	f.grants[g.ID] = &c
	out := c
	return &out
}

// --- Store 面（非事务读 + 套餐目录写） ---

func (f *fakeStore) ListPlans(ctx context.Context, q inputmodel.PlanListQuery) ([]*domain.SubscriptionPlan, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.SubscriptionPlan, 0, len(f.plans))
	for _, p := range f.plans {
		if !q.IncludeDeleted && p.DeletedAt != nil {
			continue
		}
		if q.Enabled != nil && p.Enabled != *q.Enabled {
			continue
		}
		if q.Name != "" && !strings.Contains(strings.ToLower(p.Name), strings.ToLower(q.Name)) {
			continue
		}
		c := *p
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.SubscriptionPlan) int {
		if a.Sort != b.Sort {
			return cmp.Compare(a.Sort, b.Sort)
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out, int64(len(out)), nil
}

func (f *fakeStore) GetPlan(ctx context.Context, id int64) (*domain.SubscriptionPlan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.plans[id]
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
	c := *p
	c.CreatedAt = cur.CreatedAt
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
	out := make([]*domain.Subscription, 0, len(f.subs))
	for _, s := range f.subs {
		if q.UserID != 0 && s.UserID != q.UserID {
			continue
		}
		if q.Status != nil && s.Status != *q.Status {
			continue
		}
		c := *s
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.Subscription) int { return cmp.Compare(b.ID, a.ID) })
	return out, int64(len(out)), nil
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
	return f.activeSubLocked(userID)
}

func (f *fakeStore) activeSubLocked(userID int64) (*domain.Subscription, error) {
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
		return nil, nil // nolint:nilnil // 「没有活跃订阅」是正常状态
	}
	c := *best
	return &c, nil
}

func (f *fakeStore) ListUserSubscriptions(ctx context.Context, userID int64) ([]*domain.Subscription, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*domain.Subscription, 0, 4)
	for _, s := range f.subs {
		if s.UserID != userID {
			continue
		}
		c := *s
		out = append(out, &c)
	}
	slices.SortFunc(out, func(a, b *domain.Subscription) int { return cmp.Compare(b.ID, a.ID) })
	return out, nil
}

func (f *fakeStore) ListCycles(ctx context.Context, subID int64) ([]*domain.SubscriptionCycle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cyclesForLocked(subID), nil
}

func (f *fakeStore) cyclesForLocked(subID int64) []*domain.SubscriptionCycle {
	out := make([]*domain.SubscriptionCycle, 0, 4)
	for _, c := range f.cycles {
		if c.SubscriptionID != subID {
			continue
		}
		cp := *c
		out = append(out, &cp)
	}
	slices.SortFunc(out, func(a, b *domain.SubscriptionCycle) int {
		if a.CycleIndex != b.CycleIndex {
			return cmp.Compare(a.CycleIndex, b.CycleIndex)
		}
		return cmp.Compare(a.Segment, b.Segment)
	})
	return out
}

func (f *fakeStore) GetCycle(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cycleByKeyLocked(subID, cycleIndex, segment), nil
}

func (f *fakeStore) cycleByKeyLocked(subID int64, cycleIndex, segment int) *domain.SubscriptionCycle {
	for _, c := range f.cycles {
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
	f.insertEventLocked(e)
	return nil
}

func (f *fakeStore) insertEventLocked(e *domain.SubscriptionEvent) {
	e.ID = f.seq
	f.seq++
	e.CreatedAt = time.Now().UTC()
	c := *e
	f.events = append(f.events, &c)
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
	return pendingSubOrderLocked(f.orders, subID), nil
}

// pendingSubOrderLocked 是 `GetPendingOrderBySubscription` 的内存谓词（与真实 SQL
// 同条件：kind='subscription' AND status='pending'，新单在前）。
func pendingSubOrderLocked(orders map[int64]*domain.Order, subID int64) *domain.Order {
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
	return subOrderMetaLocked(f.orders, orderID)
}

func subOrderMetaLocked(orders map[int64]*domain.Order, orderID int64) (*domain.SubscriptionOrderMeta, error) {
	o, ok := orders[orderID]
	if !ok {
		return nil, missingErr(orderID)
	}
	return &domain.SubscriptionOrderMeta{
		OrderID: o.ID, Kind: o.Kind, SubscriptionID: o.SubscriptionID,
		CycleIndex: o.CycleIndex, Segment: o.Segment,
	}, nil
}

// --- TxStore 面（事务内） ---

func (t *fakeTx) CreateSubscription(ctx context.Context, s *domain.Subscription) (*domain.Subscription, error) {
	// 镜像 `subscriptions_one_active_user` 部分唯一索引（谓词含 pending）。
	if cur, _ := t.activeSubForUserLocked(s.UserID); cur != nil {
		return nil, fmt.Errorf("%w: user %d already has an active subscription", repository.ErrConflict, s.UserID)
	}
	s.ID = t.seq
	t.seq++
	c := *s
	t.subs[s.ID] = &c
	out := c
	return &out, nil
}

func (t *fakeTx) activeSubForUserLocked(userID int64) (*domain.Subscription, error) {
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
		return nil, nil // nolint:nilnil // 「没有活跃订阅」是正常状态
	}
	c := *best
	return &c, nil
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
	return t.activeSubForUserLocked(userID)
}

func (t *fakeTx) CancelAbandonedPurchasePendings(ctx context.Context, userID int64) ([]int64, error) {
	// 镜像仓储的单语句谓词（spec §1.1）：source='purchase' + status='pending' +
	// NOT EXISTS(该行自己的有效未决订阅单，`orders.expires_at > now()`，带 o.user_id)。
	// fake 没有 SQL 的 `now()`，用真实时钟（本文件只钉 service 的分支与顺序）。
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
	// 镜像同一条语句的第三条 CTE（`stale`，0024 复核轮 F1）：该用户名下挂在**终态**
	// 订阅上（canceled/expired）与 `subscription_id IS NULL` 的孤儿未决单也要关掉——
	// 否则它们占着 user 级唯一名额，checkout 在 fake 面会永久 409（真库在 ④d 撞 23505）。
	// `active`/`grace`/`pending` 订阅名下的未决单**不动**（那是用户正在付的钱）。
	for _, o := range t.orders {
		if o.UserID != userID || o.Kind != domain.OrderKindSubscription ||
			o.Status != domain.OrderStatusPending {
			continue
		}
		if o.SubscriptionID == nil {
			o.Status = domain.OrderStatusClosed
			continue
		}
		sub, ok := t.subs[*o.SubscriptionID]
		if !ok {
			continue
		}
		if sub.Status == domain.SubscriptionStatusCanceled ||
			sub.Status == domain.SubscriptionStatusExpired {
			o.Status = domain.OrderStatusClosed
		}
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

func (t *fakeTx) ListCycles(ctx context.Context, subID int64) ([]*domain.SubscriptionCycle, error) {
	out := make([]*domain.SubscriptionCycle, 0, 4)
	for _, c := range t.cycles {
		if c.SubscriptionID != subID {
			continue
		}
		cp := *c
		out = append(out, &cp)
	}
	slices.SortFunc(out, func(a, b *domain.SubscriptionCycle) int {
		if a.CycleIndex != b.CycleIndex {
			return cmp.Compare(a.CycleIndex, b.CycleIndex)
		}
		return cmp.Compare(a.Segment, b.Segment)
	})
	return out, nil
}

func (t *fakeTx) GetCycleForUpdate(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error) {
	for _, c := range t.cycles {
		if c.SubscriptionID == subID && c.CycleIndex == cycleIndex && c.Segment == segment {
			cp := *c
			return &cp, nil
		}
	}
	return nil, nil // nolint:nilnil // 「该槽没有周期行」是正常状态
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
		return nil, nil // nolint:nilnil // 「没有未收口周期」是正常状态
	}
	cp := *best
	return &cp, nil
}

func (t *fakeTx) InsertCycle(ctx context.Context, c *domain.SubscriptionCycle) (int64, bool, error) {
	for _, existing := range t.cycles {
		if existing.SubscriptionID == c.SubscriptionID &&
			existing.CycleIndex == c.CycleIndex && existing.Segment == c.Segment {
			return 0, false, nil // ON CONFLICT DO NOTHING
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
	g := &domain.TempBalance{ID: id, UserID: userID, Amount: amount, ExpiresAt: expiresAt,
		Note: note, CreatedAt: time.Now().UTC()}
	t.grants[id] = g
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
	return subOrderMetaLocked(t.orders, orderID)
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
	return pendingSubOrderLocked(t.orders, subID), nil
}

// subOrdersForSlotLocked 同槽同段某状态的全部订阅单（`ORDER BY id`：最早在前）。
// 镜像仓储的 `subscriptionPaidOrdersForSlotSQL`：**不按用户过滤**，由调用方挑选。
func subOrdersForSlotLocked(orders map[int64]*domain.Order, subID int64, cycle, segment int, status domain.OrderStatus) []*domain.Order {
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

// subPendingOrderForSlotLocked 同槽同段**属于该用户**的最早一张未决单
// （镜像仓储的 `subscriptionPendingOrderForSlotSQL` 的 `AND user_id = $4`）。
func subPendingOrderForSlotLocked(orders map[int64]*domain.Order, subID, userID int64, cycle, segment int) *domain.Order {
	for _, o := range subOrdersForSlotLocked(orders, subID, cycle, segment, domain.OrderStatusPending) {
		if o.UserID == userID {
			return o
		}
	}
	return nil
}

func (t *fakeTx) GetPendingOrderForSlot(ctx context.Context, subID, userID int64, cycle, segment int) (*domain.Order, error) {
	return subPendingOrderForSlotLocked(t.orders, subID, userID, cycle, segment), nil
}

func (t *fakeTx) ListPaidOrdersForSlot(ctx context.Context, subID int64, cycle, segment int) ([]*domain.Order, error) {
	return subOrdersForSlotLocked(t.orders, subID, cycle, segment, domain.OrderStatusPaid), nil
}

// ClosePendingSubscriptionOrders 镜像仓储的 `subscriptionClosePendingOrdersSQL`：
// 该订阅**未决**订阅单 → `closed`（条件迁移，重放安全）。与仓储一样**不按用户过滤**：
// 终止是订阅级事实，任何人的未决单都不该再被支付。
//
// **负值 = 该维度不过滤（全槽）**（0024 契约步）：终止路径传 `-1, -1`，因此 fake 必须
// 与 SQL 的 `($2 < 0 OR cycle_index = $2)` 同义，否则 service 层的用例看不到全槽关单，
// 会在「别的槽还挂着 pending」时给出一条与真库相反的绿灯。`0` 仍是真实槽号。
//
// 注意：必须直接遍历 `t.orders` 原地改（`subOrdersForSlotLocked` 返回的是副本，
// 改副本不会落回 map）。
func (t *fakeTx) ClosePendingSubscriptionOrders(ctx context.Context, subID int64, cycle, segment int) error {
	for _, o := range t.orders {
		if o.SubscriptionID == nil || *o.SubscriptionID != subID {
			continue
		}
		if o.Kind != domain.OrderKindSubscription || o.Status != domain.OrderStatusPending {
			continue
		}
		if cycle >= 0 && (o.CycleIndex == nil || *o.CycleIndex != cycle) {
			continue
		}
		if segment >= 0 && (o.Segment == nil || *o.Segment != segment) {
			continue
		}
		o.Status = domain.OrderStatusClosed
	}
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
