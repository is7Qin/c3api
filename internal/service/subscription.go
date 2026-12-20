// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// subscription.go 是订阅制的**业务面**（任务 spec `subscription-service` §1/§4.3；
// 设计 `subscription-plans` v13 §6/§7）。切片 D2a 只到 service，不含 HTTP 契约。
//
// # 这一层的三条纪律
//
//  1. **周期数学只在 `internal/domain/subscription.go`**：本文件只调
//     `AdvanceBoundary` / `ProrationBP` / `RemainingRatioBP` / `GrantedUnits` /
//     `CeilUnitsByRatio` / `ShouldSkipCycle` / `SubscriptionStatusOf` /
//     `DowngradeNotAllowed`，**一行都不复制**（尤其禁止再写一份 128 位乘除）。
//  2. **`status` 是派生载体，唯一写点是 `recomputeStatus`**（设计 §7.1 的两处写点，
//     对照 `rm.payerID` 单写点纪律）：本文件禁止手写 `'active'`——发放推进由
//     `issueTx` 的 `UpdateSubscriptionActivation` 承担，其余一律走重算。
//  3. **写事务一律经 `withSubscriptionWriteRetry`**（spec §4.2）：只有 40P01/55P03
//     重试、总尝试 3 次、业务错（409/404/400）不重试；履约分支**不叠加**——外层
//     `CompleteOrder` 已有同款有界重试。
//
// # `pending` 的两种含义（spec §1.1 的 C1 修复）
//
// 设计 §7.1 的派生式只覆盖「管理员排期未开始」（`started_at > now`）；D2a 新增的
// `source='purchase'` 的 `pending` = **待支付**（订单驱动，不由时间派生）。因此
// `recomputeStatus` 必须跳过这一类行——否则 `started_at <= now` 会立刻把未付款行
// 落成 `active`，支付履约撞上「已 active ⇒ alreadyPaid」，订单永挂而用户白拿
// 一个 active 占位（`subscriptions_one_active_user` 还会挡住他真正付款后的行）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/pgretry"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// SubscriptionStore 是订阅制的读面（含分页历史只读快照）和套餐目录写面，嵌入 Store。
// 事务写在 WithTx + `repository.TxStore` 的
// `SubscriptionTxStore` 面（锁序 + 多语句同事务）。
//
// 同时登记在事务面的有 `GetPlan`（续费取价）、`InsertEvent`（审计与状态迁移同事务）、
// `ListCycles`（补发重放在锁内匹配既存周期）、
// `GetPendingOrderBySubscription` / `SubscriptionOrderMeta`（订单 raw 列的
// 同连接读）。同一份实现（`*repository.Repository`），两处声明，**不是一个方法两个
// 语义**。
type SubscriptionStore interface {
	repository.SubscriptionDetailReader
	WithSubscriptionSnapshot(ctx context.Context, read func(repository.SubscriptionDetailReader) error) error

	// --- 套餐目录（管理面含停用/软删；用户面由 service 收口过滤） ---
	ListPlans(ctx context.Context, q inputmodel.PlanListQuery) ([]*domain.SubscriptionPlan, int64, error)
	CreatePlan(ctx context.Context, p *domain.SubscriptionPlan) (*domain.SubscriptionPlan, error)
	UpdatePlan(ctx context.Context, p *domain.SubscriptionPlan) (*domain.SubscriptionPlan, error)
	SoftDeletePlan(ctx context.Context, id int64) error

	// --- 订阅 / 周期 / 事件 / 授信 ---
	GetActiveSubscriptionByUser(ctx context.Context, userID int64) (*domain.Subscription, error)
	GetCycle(ctx context.Context, subID int64, cycleIndex, segment int) (*domain.SubscriptionCycle, error)
	InsertEvent(ctx context.Context, e *domain.SubscriptionEvent) error

	// --- 订阅订单（orders 四列，ent 读不到） ---
	GetPendingOrderBySubscription(ctx context.Context, subID int64) (*domain.Order, error)
	SubscriptionOrderMeta(ctx context.Context, orderID int64) (*domain.SubscriptionOrderMeta, error)
}

// subscriptionAmountMax 是 `price`/`allowance` 的服务端上界（**单位**）：
// `1e16` 单位 = $10,000,000。照 `orgFundsAmountMax` 的先例——DB 只有 `>= 0`
// （0023 的 CHECK），上界是应用层判据。三个写面（`CreateSubscriptionPlan` /
// `UpdateSubscriptionPlan` / `PatchSubscriptionTerms`）都校验，`checkout` 只兜底。
const subscriptionAmountMax int64 = 10_000_000_000_000_000

// subscriptionWriteRetryAttempts 订阅写事务的**兜底**重试次数（总尝试 = 3，
// spec §4.2）。判据是 `pgretry.IsRetryableTxErr`（40P01/55P03；**不含 40001**）——
// 业务错（409/404/400）与唯一冲突不重试（重放会重复扣款/重复发放）。
const subscriptionWriteRetryAttempts = 3

// subscriptionEventDetailMax 事件 detail 的字节上限（只放旧/新额度、plan id、原因；
// 超限说明接线错了，不是"用户传了长文本"）。
const subscriptionEventDetailMax = 2048

// subscriptionLocation 归一锚点时区：nil ⇒ UTC（与 `Deps.TimeLocation` 的
// nil = 进程本地**不同**，见该字段注释）。
func subscriptionLocation(loc *time.Location) *time.Location {
	if loc == nil {
		return time.UTC
	}
	return loc
}

// subLocation 返回订阅锚点时区：`New` 一次注入（`Deps.SubscriptionLocation`），
// nil ⇒ **UTC**。这层归一不是冗余：生产路径由 `New` 填好，但直接构造的 `Service`
// （测试替身、降级路径）不带 Deps，锚点推导必须仍然确定——`time.Time.In(nil)` 是
// panic，而不是「回落本地时区」。
func (s *Service) subLocation() *time.Location {
	return subscriptionLocation(s.subLoc)
}

// subscriptionNow 取一次时钟（spec §5：service 入口取一次 now 向下传；repo 不取 now）。
// 用 UTC——所有比较都在绝对时刻上做，落库前一律 `.UTC()`（设计 F7）。
func (s *Service) subscriptionNow() time.Time { return time.Now().UTC() }

// subscriptionTolerance 首期折算的容差 = 2 × `subscription.sweep_interval_seconds`
// （设计 §7.2 F2 第 1 条；D1 的 `ProrationBP` 把它作为参数接收，本函数是唯一来源）。
func (s *Service) subscriptionTolerance() time.Duration {
	secs := s.settingIntOr(domain.SettingSubscriptionSweepIntervalSeconds, 60)
	if secs <= 0 {
		secs = 60
	}
	return time.Duration(2*secs) * time.Second
}

// SubscriptionEnabled 订阅制总开关（运行时设置 `subscription.enabled`，缺省 false）。
// 照 `PaymentEnabled` 先例：**只有用户面**看它——管理员面不受限（运营保留能力）。
func (s *Service) SubscriptionEnabled() bool {
	return s.settingBool(domain.SettingSubscriptionEnabled, false)
}

// withSubscriptionWriteRetry 执行一个订阅写事务（spec §4.2）：40P01/55P03 有界重试，
// 其余立刻返回。
//
// 为什么只重试这两类：它们是**事务级**冲突（死锁/锁不可用），重放安全（订阅写面
// 全是幂等的集合语义：唯一键 + 条件迁移）；`40001`（序列化失败）不在白名单——本仓
// 没有 SERIALIZABLE 隔离级别，见到它说明别的地方改错了，重试会掩盖。
func (s *Service) withSubscriptionWriteRetry(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; attempt < subscriptionWriteRetryAttempts; attempt++ {
		if err = fn(); err == nil {
			return nil
		}
		if !pgretry.IsRetryableTxErr(err) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * 20 * time.Millisecond):
		}
	}
	return err
}

// mapSubscriptionWriteErr 订阅写事务的错误面：重试耗尽的事务冲突 ⇒ 409（不是 500，
// 与 `mapOrgWriteErr` 同口径）；其余走既有仓储映射（NotFound/Conflict/InvalidInput）。
func mapSubscriptionWriteErr(err error) error {
	if err == nil {
		return nil
	}
	if pgretry.IsRetryableTxErr(err) {
		return fmt.Errorf("%w: concurrent subscription write, retry", ErrConflict)
	}
	return mapRepoErr(err)
}

// --- 条款校验 ---

// validateSubscriptionTerms 校验一份**完整**条款（三个写面共用；条款是整体替换，
// 不做部分合并）。
//
// 越界一律 400：`period_count` 的组合上限（days ≤365 / months ≤36）与 DB 的
// `subscription_plans_period_count_check` 同源；`price/allowance` 的上界
// `subscriptionAmountMax` 是**应用层**判据（DB 只有 >= 0）。
func validateSubscriptionTerms(kind string, count int, price, allowance int64, floor, grace int) error {
	if !domain.ValidPeriodKind(kind) {
		return fmt.Errorf("%w: period_kind %q", ErrInvalidInput, kind)
	}
	if count < 1 {
		return fmt.Errorf("%w: period_count %d", ErrInvalidInput, count)
	}
	if kind == domain.PeriodKindDays && count > 365 {
		return fmt.Errorf("%w: period_count %d exceeds 365 days", ErrInvalidInput, count)
	}
	if kind == domain.PeriodKindMonths && count > 36 {
		return fmt.Errorf("%w: period_count %d exceeds 36 months", ErrInvalidInput, count)
	}
	if price < 0 || price > subscriptionAmountMax {
		return fmt.Errorf("%w: price %d out of range [0, %d]", ErrInvalidInput, price, subscriptionAmountMax)
	}
	if allowance < 0 || allowance > subscriptionAmountMax {
		return fmt.Errorf("%w: allowance %d out of range [0, %d]", ErrInvalidInput, allowance, subscriptionAmountMax)
	}
	if floor < 0 {
		return fmt.Errorf("%w: concurrency_floor %d", ErrInvalidInput, floor)
	}
	if grace < 0 || grace > 30 {
		return fmt.Errorf("%w: grace_days %d out of range [0, 30]", ErrInvalidInput, grace)
	}
	return nil
}

// --- 计划 CRUD（**不发布任何失效**，spec §4.4：计划不参与任何运行期快照） ---

// SubscriptionTermsInput 一份完整条款（套餐写面与「改条款」共用同一个形状——
// 两处校验必须逐字一致，共用结构是这件事最简单的保证）。
type SubscriptionTermsInput struct {
	PeriodKind       string
	PeriodCount      int
	Price            int64
	Allowance        int64
	GroupID          *int64
	ConcurrencyFloor int
	GraceDays        int
}

// SubscriptionPlanInput 建/改套餐的入参（`name` 唯一；`sort`/`enabled` 是展示面）。
type SubscriptionPlanInput struct {
	SubscriptionTermsInput
	Name                string
	Description         string
	RenewAtCurrentPrice bool
	Enabled             bool
	Sort                int
}

// ListSubscriptionPlans 管理面套餐列表（**含停用与软删**）：`q` 原样下传，
// 管理台要能看到下架/已删的行才能恢复或排错。
func (s *Service) ListSubscriptionPlans(ctx context.Context, q inputmodel.PlanListQuery) ([]*domain.SubscriptionPlan, int64, error) {
	plans, total, err := s.store.ListPlans(ctx, q)
	if err != nil {
		return nil, 0, mapRepoErr(err)
	}
	return plans, total, nil
}

// ListAvailableSubscriptionPlans 用户面可售套餐（**只** enabled 且未软删）。
//
// 与 `ListSubscriptionPlans` 分成两个方法而不是一个 `admin bool` 参数：策略必须由
// service 收口——让 handler 传 `IncludeDeleted=true` 是权限面泄漏（越权读只需改一个
// 查询字段）。`subscription.enabled=false` ⇒ `ErrFeatureDisabled`（503，spec §1 降级面）。
func (s *Service) ListAvailableSubscriptionPlans(ctx context.Context, limit, offset int) ([]*domain.SubscriptionPlan, int64, error) {
	if !s.SubscriptionEnabled() {
		return nil, 0, fmt.Errorf("%w: %s", ErrFeatureDisabled, domain.SettingSubscriptionEnabled)
	}
	enabled := true
	plans, total, err := s.store.ListPlans(ctx, inputmodel.PlanListQuery{
		Enabled: &enabled, IncludeDeleted: false, Limit: limit, Offset: offset,
	})
	if err != nil {
		return nil, 0, mapRepoErr(err)
	}
	return plans, total, nil
}

// GetSubscriptionPlan 套餐详情（**含软删行**：存量订阅的 plan_id 仍指向它）。
func (s *Service) GetSubscriptionPlan(ctx context.Context, id int64) (*domain.SubscriptionPlan, error) {
	p, err := s.store.GetPlan(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return p, nil
}

// CreateSubscriptionPlan 建套餐（名称唯一冲突 ⇒ 409；越界 ⇒ 400）。
// **不发布**失效：计划目录不参与任何运行期快照（spec §4.4）。
func (s *Service) CreateSubscriptionPlan(ctx context.Context, in SubscriptionPlanInput) (*domain.SubscriptionPlan, error) {
	if err := validateSubscriptionTerms(in.PeriodKind, in.PeriodCount, in.Price, in.Allowance,
		in.ConcurrencyFloor, in.GraceDays); err != nil {
		return nil, err
	}
	if in.Name == "" {
		return nil, fmt.Errorf("%w: plan name is required", ErrInvalidInput)
	}
	p, err := s.store.CreatePlan(ctx, &domain.SubscriptionPlan{
		Name: in.Name, Description: in.Description,
		PeriodKind: in.PeriodKind, PeriodCount: in.PeriodCount,
		Price: in.Price, Allowance: in.Allowance,
		RenewAtCurrentPrice: in.RenewAtCurrentPrice,
		GroupID:             in.GroupID, ConcurrencyFloor: in.ConcurrencyFloor,
		GraceDays: in.GraceDays, Enabled: in.Enabled, Sort: in.Sort,
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}
	s.log.Info("subscription: plan created", logx.Int64("plan_id", p.ID), logx.String("name", p.Name))
	return p, nil
}

// UpdateSubscriptionPlan 改套餐（整体替换可变列；软删行不许改——先恢复）。
// **不发布**失效。
func (s *Service) UpdateSubscriptionPlan(ctx context.Context, id int64, in SubscriptionPlanInput) (*domain.SubscriptionPlan, error) {
	cur, err := s.store.GetPlan(ctx, id)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	if cur.DeletedAt != nil {
		return nil, fmt.Errorf("%w: plan %d is deleted", ErrInvalidInput, id)
	}
	if err := validateSubscriptionTerms(in.PeriodKind, in.PeriodCount, in.Price, in.Allowance,
		in.ConcurrencyFloor, in.GraceDays); err != nil {
		return nil, err
	}
	if in.Name == "" {
		return nil, fmt.Errorf("%w: plan name is required", ErrInvalidInput)
	}
	p, err := s.store.UpdatePlan(ctx, &domain.SubscriptionPlan{
		ID: id, Name: in.Name, Description: in.Description,
		PeriodKind: in.PeriodKind, PeriodCount: in.PeriodCount,
		Price: in.Price, Allowance: in.Allowance,
		RenewAtCurrentPrice: in.RenewAtCurrentPrice,
		GroupID:             in.GroupID, ConcurrencyFloor: in.ConcurrencyFloor,
		GraceDays: in.GraceDays, Enabled: in.Enabled, Sort: in.Sort,
	})
	if err != nil {
		return nil, mapRepoErr(err)
	}
	s.log.Info("subscription: plan updated", logx.Int64("plan_id", p.ID))
	return p, nil
}

// DeleteSubscriptionPlan 软删套餐（**没有硬删入口**：四表的 plan_id 是 NO ACTION
// 外键，硬删会让历史订阅 23503；存量订阅按已记录条款继续）。**不发布**失效。
func (s *Service) DeleteSubscriptionPlan(ctx context.Context, id int64) error {
	if _, err := s.store.GetPlan(ctx, id); err != nil {
		return mapRepoErr(err)
	}
	if err := s.store.SoftDeletePlan(ctx, id); err != nil {
		return mapRepoErr(err)
	}
	s.log.Info("subscription: plan soft-deleted", logx.Int64("plan_id", id))
	return nil
}

// --- 订阅列表 / 详情（管理面） ---

// ListSubscriptions 管理面订阅列表（用户/状态/时间窗；`total` 与行集同条件）。
func (s *Service) ListSubscriptions(ctx context.Context, q inputmodel.SubscriptionListQuery) ([]*domain.Subscription, int64, error) {
	if q.Status != nil && !validSubscriptionStatus(*q.Status) {
		return nil, 0, fmt.Errorf("%w: status %q", ErrInvalidInput, *q.Status)
	}
	subs, total, err := s.store.ListSubscriptions(ctx, q)
	if err != nil {
		return nil, 0, mapRepoErr(err)
	}
	return subs, total, nil
}

// SubscriptionDetail 订阅详情（周期历史 + 事件时间线 + 当前授信余额）。
type SubscriptionDetail struct {
	Subscription *domain.Subscription
	Plan         *domain.SubscriptionPlan
	Cycles       []*domain.SubscriptionCycle
	CyclesTotal  int64
	Events       []*domain.SubscriptionEvent
	EventsTotal  int64
	OpenCycle    *domain.SubscriptionCycle
	// Grant 最新未收口且有关联的段的授信，不一定来自 OpenCycle。
	Grant *domain.TempBalance
}

func subscriptionHistoryWindow(w inputmodel.SubscriptionHistoryWindow) (int, int, error) {
	limit, offset := 20, 0
	if w.Limit != nil {
		limit = *w.Limit
	}
	if w.Offset != nil {
		offset = *w.Offset
	}
	if limit < 1 || limit > 100 || offset < 0 {
		return 0, 0, ErrInvalidInput
	}
	return limit, offset, nil
}

// GetSubscription 保留完整周期和最新 100 条事件，供无窗口读和自动续费写后重读。
func (s *Service) GetSubscription(ctx context.Context, id int64) (*SubscriptionDetail, error) {
	return s.GetSubscriptionPage(ctx, id, inputmodel.SubscriptionHistoryWindow{}, inputmodel.SubscriptionHistoryWindow{})
}

// GetSubscriptionPage 任一历史参数启用两组独立窗口，当前段和授信不受翻页影响。
func (s *Service) GetSubscriptionPage(ctx context.Context, id int64, cycles, events inputmodel.SubscriptionHistoryWindow) (*SubscriptionDetail, error) {
	cl, co, err := subscriptionHistoryWindow(cycles)
	if err != nil {
		return nil, err
	}
	el, eo, err := subscriptionHistoryWindow(events)
	if err != nil {
		return nil, err
	}
	paged := cycles != (inputmodel.SubscriptionHistoryWindow{}) || events != (inputmodel.SubscriptionHistoryWindow{})
	var detail SubscriptionDetail
	read := func(store repository.SubscriptionDetailReader) error {
		sub, err := store.GetSubscription(ctx, id)
		if err != nil {
			return err
		}
		detail.Subscription = sub
		var grantID *int64
		if paged {
			pages, err := store.ListCyclePages(ctx, []int64{id}, cl, co)
			if err != nil {
				return err
			}
			page := pages[id]
			detail.Cycles, detail.CyclesTotal, grantID = page.Cycles, page.Total, page.GrantID
			detail.OpenCycle, err = store.GetOpenCycle(ctx, id)
			if err != nil {
				return err
			}
		} else {
			el = 100
			detail.Cycles, err = store.ListCycles(ctx, id)
			if err != nil {
				return err
			}
			detail.CyclesTotal = int64(len(detail.Cycles))
			grantID = openSubscriptionGrantID(detail.Cycles)
			for i := len(detail.Cycles) - 1; i >= 0; i-- {
				if detail.Cycles[i].SettledAt == nil {
					detail.OpenCycle = detail.Cycles[i]
					break
				}
			}
		}
		detail.Events, detail.EventsTotal, err = store.ListEventsPage(ctx, id, el, eo)
		if err != nil {
			return err
		}
		// 套餐是附加信息；只有缺行才降级，连接故障等必须传播。
		switch plan, planErr := store.GetPlan(ctx, sub.PlanID); {
		case planErr == nil:
			detail.Plan = plan
		case errors.Is(planErr, storeerr.ErrNotFound):
			// 仍可按订阅快照条款读取。
		default:
			return planErr
		}
		if grantID != nil {
			grant, grantErr := store.GetTempBalance(ctx, *grantID)
			if grantErr != nil && !errors.Is(grantErr, storeerr.ErrNotFound) {
				return grantErr
			}
			if grant != nil && grant.UserID == sub.UserID {
				detail.Grant = grant
			}
		}
		return nil
	}
	if err := s.readSubscriptionDetails(ctx, paged, read); err != nil {
		return nil, mapRepoErr(err)
	}
	return &detail, nil
}

// 分页时从订阅到授信共用一个快照；无窗口的完整历史沿用原读路径。
func (s *Service) readSubscriptionDetails(ctx context.Context, paged bool, read func(repository.SubscriptionDetailReader) error) error {
	if paged {
		return s.store.WithSubscriptionSnapshot(ctx, read)
	}
	return read(s.store)
}

// 详情和用户列表都按 (cycle_index, segment) 升序取回周期。先选最近未收口且
// 有关联的段，再查余额；该行已不存在时不能回退到旧段。
func openSubscriptionGrantID(cycles []*domain.SubscriptionCycle) *int64 {
	for i := len(cycles) - 1; i >= 0; i-- {
		c := cycles[i]
		if c.SettledAt == nil && c.GrantTempBalanceID != nil {
			return c.GrantTempBalanceID
		}
	}
	return nil
}

// validSubscriptionStatus 状态词表校验（`subscriptions.status` 的五值）。
func validSubscriptionStatus(st domain.SubscriptionStatus) bool {
	switch st {
	case domain.SubscriptionStatusPending, domain.SubscriptionStatusActive,
		domain.SubscriptionStatusGrace, domain.SubscriptionStatusExpired,
		domain.SubscriptionStatusCanceled:
		return true
	}
	return false
}

// --- 用户面读 ---

// ListUserSubscriptions 不指定周期窗口时仍批读完整历史。
func (s *Service) ListUserSubscriptions(ctx context.Context, userID int64, limit, offset int) ([]SubscriptionDetail, int64, error) {
	return s.ListUserSubscriptionsPage(ctx, userID, inputmodel.UserSubscriptionQuery{Limit: limit, Offset: offset})
}

// ListUserSubscriptionsPage 只取当前身份的一页，再各批读一次周期和本人授信。
func (s *Service) ListUserSubscriptionsPage(ctx context.Context, userID int64, q inputmodel.UserSubscriptionQuery) ([]SubscriptionDetail, int64, error) {
	// 管理面 UserID=0 表示不筛选，必须在构造共享查询前拒绝缺失的身份。
	if userID <= 0 {
		return nil, 0, fmt.Errorf("%w: missing user", ErrInvalidInput)
	}
	if !s.SubscriptionEnabled() {
		return nil, 0, fmt.Errorf("%w: %s", ErrFeatureDisabled, domain.SettingSubscriptionEnabled)
	}
	if q.Limit > 20 || q.SubscriptionID != nil && *q.SubscriptionID <= 0 {
		return nil, 0, ErrInvalidInput
	}
	limit, offset, err := subscriptionHistoryWindow(q.Cycles)
	if err != nil {
		return nil, 0, err
	}
	paged := q.Cycles != (inputmodel.SubscriptionHistoryWindow{})
	var page []SubscriptionDetail
	var total int64
	read := func(store repository.SubscriptionDetailReader) error {
		subs, count, err := store.ListSubscriptions(ctx, inputmodel.SubscriptionListQuery{
			UserID: userID, Limit: q.Limit, Offset: q.Offset,
			SubscriptionID: q.SubscriptionID, ActiveOnly: q.ActiveOnly,
		})
		if err != nil {
			return err
		}
		total = count
		page = make([]SubscriptionDetail, len(subs))
		if len(subs) == 0 {
			return nil
		}
		subIDs := make([]int64, len(subs))
		for i, sub := range subs {
			subIDs[i] = sub.ID
		}
		var cycles map[int64][]*domain.SubscriptionCycle
		var histories map[int64]domain.SubscriptionCyclePage
		if paged {
			histories, err = store.ListCyclePages(ctx, subIDs, limit, offset)
		} else {
			cycles, err = store.ListCyclesBySubscriptionIDs(ctx, subIDs)
		}
		if err != nil {
			return err
		}
		grantIDs := make([]int64, 0, len(subs))
		grantRows := make([]int, 0, len(subs))
		for i, sub := range subs {
			history := histories[sub.ID]
			if !paged {
				history.Cycles = cycles[sub.ID]
				history.Total = int64(len(history.Cycles))
				history.GrantID = openSubscriptionGrantID(history.Cycles)
			}
			page[i] = SubscriptionDetail{Subscription: sub, Cycles: history.Cycles, CyclesTotal: history.Total}
			if id := history.GrantID; id != nil {
				grantIDs = append(grantIDs, *id)
				grantRows = append(grantRows, i)
			}
		}
		if len(grantIDs) != 0 {
			grants, err := store.GetUserTempBalancesByIDs(ctx, userID, grantIDs)
			if err != nil {
				return err
			}
			for j, i := range grantRows {
				page[i].Grant = grants[grantIDs[j]]
			}
		}
		return nil
	}
	if err := s.readSubscriptionDetails(ctx, paged, read); err != nil {
		return nil, 0, mapRepoErr(err)
	}
	return page, total, nil
}

// GetUserActiveSubscription 我当前的活跃订阅（`pending/active/grace`）；没有 →
// `(nil, nil)`。
//
// **不受** `subscription.enabled` 约束：控制台用它决定是否显示「订阅」入口，
// 返回 503 会让页面在功能关闭时连"没有订阅"都表达不出来（与列表面的降级不同）。
func (s *Service) GetUserActiveSubscription(ctx context.Context, userID int64) (*domain.Subscription, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("%w: missing user", ErrInvalidInput)
	}
	sub, err := s.store.GetActiveSubscriptionByUser(ctx, userID)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return sub, nil
}

// --- 状态派生 ---

// cycleAtPeriodEnd 找出「期末 == 给定边界」的周期行（没有 → nil）。
//
// 用于 `GrantSubscriptionCycle` 的重放判定：`subscriptions.period_end` 由 `issueTx`
// 在**建行之后**推进，所以某个周期行的 `period_end` 与订阅当前 `period_end` 相等，
// 说明这一格已经发放过。升级段（同槽 `segment+1`）也满足这条（它的期末不变）。
func cycleAtPeriodEnd(cycles []*domain.SubscriptionCycle, end time.Time) *domain.SubscriptionCycle {
	for i := len(cycles) - 1; i >= 0; i-- {
		if cycles[i].PeriodEnd.Equal(end) {
			return cycles[i]
		}
	}
	return nil
}

// nextBoundary 返回当前周期之后的下一个边界 `B_{k+2}`：从
// `subscriptions.period_end`（= `B_{k+1}`）+ **当前条款**推进一格（设计 §7.2
// "换条款后网格重设原点"）。不迭代 `started_at`、不改 `anchor_day`。
func (s *Service) nextBoundary(sub *domain.Subscription) (time.Time, error) {
	return domain.AdvanceBoundary(sub.PeriodEnd, sub.PeriodKind, sub.PeriodCount, sub.AnchorDay, s.subLocation())
}

// cycleBoundary 返回槽号 `n` 的边界对 `(B_n, B_{n+1})`。
//
// 依据的**不变式**：`subscriptions.period_start/period_end` 恒等于
// `B_m/B_{m+1}`，其中 `m = max(NextCycleIndex-1, 0)`（无周期行时 m = 0，列值就是
// `B_0/B_1`——建行时就填好，与发放无关，设计 F3）。于是：
//
//	n == m      ⇒ (period_start, period_end)          // 首期：还没发过任何槽
//	n == m + 1  ⇒ (period_end, nextBoundary)          // 续发：起点是上一期末
//
// 其它 n 是接线错误。
func (s *Service) cycleBoundary(sub *domain.Subscription, m, n int) (time.Time, time.Time, error) {
	switch {
	case n == m:
		return sub.PeriodStart, sub.PeriodEnd, nil
	case n == m+1:
		next, err := s.nextBoundary(sub)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		return sub.PeriodEnd, next, nil
	}
	return time.Time{}, time.Time{}, fmt.Errorf(
		"%w: cycle slot %d out of range for subscription %d (current slot %d)",
		domain.ErrInternal, n, sub.ID, m)
}

// recomputeStatusTx 由真值五元组派生状态并在需要时落库（设计 §7.1 的**第二处**写点，
// spec §1.1 的 C1 修复）。
//
// 派生用的是与装载期折叠/写路径快照**同一份**判据
// `domain.EffectiveSubscriptionStatus`（spec subscription-entitlement §1.1）：它内建
// 「`source='purchase' AND status='pending'` = 待支付，由订单驱动、不由 `started_at`
// 派生」这一条例外（见文件头），因此这里不再手写那段 if——三处共用同一份四分支。
//
// 返回落库后的状态；不应提前写状态的分支直接用同一份 `EffectiveSubscriptionStatus` 判定。
func (s *Service) recomputeStatusTx(ctx context.Context, tx repository.TxStore, sub *domain.Subscription, now time.Time) (domain.SubscriptionStatus, error) {
	st := domain.EffectiveSubscriptionStatus(sub.Status, sub.Source, sub.StartedAt,
		sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt, now)
	if st == sub.Status {
		return st, nil
	}
	if err := tx.UpdateSubscriptionStatus(ctx, sub.ID, st); err != nil {
		return sub.Status, err
	}
	sub.Status = st
	return st, nil
}

// --- 审计事件 ---

// insertEventTx 写一条订阅事件（与状态迁移同事务；`detail` 只放非敏感值）。
// `cycleIndex < 0` 表示不带槽号（NULL）。
func (s *Service) insertEventTx(ctx context.Context, tx repository.TxStore, subID int64, cycleIndex int, action string, actor domain.SubscriptionActorKind, actorID int64, detail map[string]any) error {
	e := &domain.SubscriptionEvent{
		SubscriptionID: subID,
		Action:         action,
		ActorKind:      actor,
		ActorID:        actorID,
	}
	if cycleIndex >= 0 {
		n := cycleIndex
		e.CycleIndex = &n
	}
	if len(detail) > 0 {
		raw, err := json.Marshal(detail)
		if err != nil {
			return fmt.Errorf("%w: marshal subscription event detail: %w", domain.ErrInternal, err)
		}
		if len(raw) > subscriptionEventDetailMax {
			return fmt.Errorf("%w: subscription event detail too large (%d bytes)", domain.ErrInternal, len(raw))
		}
		e.Detail = raw
	}
	return tx.InsertEvent(ctx, e)
}

// --- 后台开通（POST /admin/subscriptions） ---

// AdminSubscriptionInput 后台开通入参（`starts_at` 是锚点，可过去/将来）。
type AdminSubscriptionInput struct {
	UserID    int64
	PlanID    int64
	StartsAt  time.Time
	AutoRenew bool
	ActorID   int64
}

// CreateSubscription 后台开通订阅（`source='admin'`、**免单**、无订单，spec §1）。
//
// 两条建行路径（将来挂起 / 立即开通）共用同一份时间真值：
// `anchor_day = day(started_at in subLoc)`、`period_start = B_0 = started_at`、
// `period_end = B_1 = AdvanceBoundary(started_at, 条款, subLoc)`——**边界只由
// `started_at` 决定，与发放时机无关**（设计 F3）。
//
//   - `starts_at > now` ⇒ 只建行（`pending`），E 的 sweep 到点发放；
//   - 否则 ⇒ 同事务立即 `issue(n=0, segment=0, orderID=nil, charged=0)`。
//     若首期已整期过去/折算不足 ⇒ `cycle_skipped` 事件，行保持派生状态（终态）。
//
// **不受** `subscription.enabled` 约束（管理员面，spec §1 降级面）。
func (s *Service) CreateSubscription(ctx context.Context, in AdminSubscriptionInput) (*domain.Subscription, error) {
	if in.UserID <= 0 {
		return nil, fmt.Errorf("%w: missing user", ErrInvalidInput)
	}
	plan, err := s.store.GetPlan(ctx, in.PlanID)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return nil, fmt.Errorf("%w: plan %d", ErrPlanUnavailable, in.PlanID)
		}
		return nil, mapRepoErr(err)
	}
	if plan.DeletedAt != nil {
		return nil, fmt.Errorf("%w: plan %d is deleted", ErrPlanUnavailable, in.PlanID)
	}
	if err := validateSubscriptionTerms(plan.PeriodKind, plan.PeriodCount, plan.Price,
		plan.Allowance, plan.ConcurrencyFloor, plan.GraceDays); err != nil {
		return nil, err
	}
	now := s.subscriptionNow()
	startedAt := now
	if !in.StartsAt.IsZero() {
		startedAt = in.StartsAt.UTC()
	}
	anchorDay := startedAt.In(s.subLocation()).Day()
	boundaryEnd, err := domain.AdvanceBoundary(startedAt, plan.PeriodKind, plan.PeriodCount, anchorDay, s.subLocation())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	status := domain.SubscriptionStatusOf(startedAt, boundaryEnd, in.AutoRenew, plan.GraceDays, nil, now)

	var out *domain.Subscription
	err = s.withSubscriptionWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			sub, err := tx.CreateSubscription(ctx, &domain.Subscription{
				UserID: in.UserID, PlanID: plan.ID,
				PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
				Price: plan.Price, Allowance: plan.Allowance, GroupID: plan.GroupID,
				ConcurrencyFloor: plan.ConcurrencyFloor, GraceDays: plan.GraceDays,
				Status: status, Source: domain.SubscriptionSourceAdmin,
				StartedAt: startedAt, PeriodStart: startedAt, PeriodEnd: boundaryEnd,
				AnchorDay: anchorDay, AutoRenew: in.AutoRenew,
			})
			if err != nil {
				return err
			}
			if err := s.insertEventTx(ctx, tx, sub.ID, -1,
				domain.SubscriptionEventAdminGrantNoOrder, domain.SubscriptionActorAdmin,
				in.ActorID, map[string]any{
					"plan_id": plan.ID, "starts_at": startedAt.Format(time.RFC3339),
					"free": true,
				}); err != nil {
				return err
			}
			if !startedAt.After(now) {
				if _, err := s.issueTx(ctx, tx, sub, 0, 0, nil, 0,
					domain.SubscriptionActorAdmin, in.ActorID, now); err != nil {
					return err
				}
			}
			out = sub
			return nil
		})
	})
	if err != nil {
		return nil, mapSubscriptionWriteErr(err)
	}
	// 订阅行变了 ⇒ 组资格/并发 floor 的输入也变了：本地 inv.Keys()（NOTIFY 自播
	// 被跳过——只 publish 本地不生效）+ 跨实例 publish{Users, Keys}。
	s.inv.Keys()
	s.publish(ctx, notify.Change{Users: true, Keys: true})
	s.log.Info("subscription: admin grant", logx.String("lane", "grant"),
		logx.Int64("subscription_id", out.ID), logx.Int64("plan_id", out.PlanID),
		logx.Int64("user_id", out.UserID), logx.String("status", string(out.Status)))
	return out, nil
}

// PatchSubscriptionTerms 改**条款**（影响后续每期；设计 §7.5「条款变更 vs 本期覆盖」
// 的上半句）。
//
// 语义边界（必须与 `PatchSubscriptionCycle` 分清）：
//   - 本方法只写 `subscriptions` 的七列条款；**不改**当前周期行、**不改**授信行；
//   - 因此下一期按新条款重新发放（自动回到套餐值），本期不受影响；
//   - **不校验降级**（管理员显式动作，spec §1 明写；降级拒绝只属于用户的
//     `ChangeSubscription`）。
func (s *Service) PatchSubscriptionTerms(ctx context.Context, subID int64, in SubscriptionTermsInput, actorID int64) (*domain.Subscription, error) {
	if err := validateSubscriptionTerms(in.PeriodKind, in.PeriodCount, in.Price,
		in.Allowance, in.ConcurrencyFloor, in.GraceDays); err != nil {
		return nil, err
	}
	var out *domain.Subscription
	err := s.withSubscriptionWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			sub.PeriodKind, sub.PeriodCount = in.PeriodKind, in.PeriodCount
			sub.Price, sub.Allowance = in.Price, in.Allowance
			sub.GroupID, sub.ConcurrencyFloor, sub.GraceDays = in.GroupID, in.ConcurrencyFloor, in.GraceDays
			if err := tx.UpdateSubscriptionTerms(ctx, sub); err != nil {
				return err
			}
			// 事件是 `terms_override`（**不是** `cycle_override`）：本方法只改后续每期的
			// 条款、不动当前周期行/授信（设计 §7.5 的上半句）。两者共用一个词会让报表
			// 分不清"改了这一期"与"改了以后每期"（spec §1 的事件清单把它们分开）。
			if err := s.insertEventTx(ctx, tx, sub.ID, -1, domain.SubscriptionEventTermsOverride,
				domain.SubscriptionActorAdmin, actorID, map[string]any{
					"scope": "terms", "price": in.Price, "allowance": in.Allowance,
					"period_kind": in.PeriodKind, "period_count": in.PeriodCount,
				}); err != nil {
				return err
			}
			out = sub
			return nil
		})
	})
	if err != nil {
		return nil, mapSubscriptionWriteErr(err)
	}
	// 条款（组/并发 floor/宽限天数）变了 ⇒ 权益输入变了：本地 Keys + 远端 Keys。
	s.inv.Keys()
	s.publish(ctx, notify.Change{Users: true, Keys: true})
	s.log.Info("subscription: terms patched", logx.String("lane", "grant"),
		logx.Int64("subscription_id", out.ID), logx.Int64("price", out.Price),
		logx.Int64("allowance", out.Allowance))
	return out, nil
}

// PatchSubscriptionCycle 改**本期**额度（`granted_amount` + 授信行金额；设计 §7.5
// 「条款变更 vs 本期覆盖」的下半句）。
//
// 前置（spec §1）：
//   - 目标周期必须 `settled_at IS NULL`（已收口 ⇒ 409）；
//   - `grant_temp_balance_id IS NULL`（0 额周期，无授信行可调）⇒ 409。
//
// `delta = newGranted - oldGranted`，新授信金额 = `GREATEST(0, 锁读值 + delta)`
// ——**调小不追缴**（额度是上限语义，已用照实结算）、**不倒扣**（不为负）。
// 不改条款 ⇒ 下一期按 `allowance` 重新发放（自动回到套餐值）。
func (s *Service) PatchSubscriptionCycle(ctx context.Context, subID int64, cycleIndex int, granted int64, actorID int64) (*domain.SubscriptionCycle, error) {
	if granted < 0 || granted > subscriptionAmountMax {
		return nil, fmt.Errorf("%w: granted_amount %d", ErrInvalidInput, granted)
	}
	var out *domain.SubscriptionCycle
	err := s.withSubscriptionWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			if _, err := tx.GetSubscriptionForUpdate(ctx, subID); err != nil {
				return err
			}
			// 锁序：先周期行（GetOpenCycleForUpdate = FOR UPDATE），再授信行。
			cycle, err := s.lockOpenCycle(ctx, tx, subID)
			if err != nil {
				return err
			}
			if cycle == nil || cycle.CycleIndex != cycleIndex {
				return fmt.Errorf("%w: subscription %d has no open cycle at index %d",
					ErrConflict, subID, cycleIndex)
			}
			if cycle.GrantTempBalanceID == nil {
				return fmt.Errorf("%w: cycle %d has no grant to override",
					ErrConflict, cycle.CycleIndex)
			}
			amount, err := tx.LockTempBalanceAmount(ctx, *cycle.GrantTempBalanceID)
			if err != nil {
				return err
			}
			delta := granted - cycle.GrantedAmount
			next := amount + delta
			if next < 0 {
				next = 0
			}
			if err := tx.SetTempBalanceAmount(ctx, *cycle.GrantTempBalanceID, next); err != nil {
				return err
			}
			if err := tx.UpdateCycleGranted(ctx, cycle.ID, granted); err != nil {
				return err
			}
			if err := s.insertEventTx(ctx, tx, subID, cycle.CycleIndex,
				domain.SubscriptionEventCycleOverride, domain.SubscriptionActorAdmin, actorID,
				map[string]any{
					"scope": "cycle", "cycle_index": cycle.CycleIndex,
					"old_granted": cycle.GrantedAmount, "new_granted": granted,
					"old_amount": amount, "new_amount": next,
				}); err != nil {
				return err
			}
			cycle.GrantedAmount = granted
			out = cycle
			return nil
		})
	})
	if err != nil {
		return nil, mapSubscriptionWriteErr(err)
	}
	s.publish(ctx, notify.Change{Users: true})
	s.log.Info("subscription: cycle overridden", logx.String("lane", "grant"),
		logx.Int64("subscription_id", subID), logx.Int("cycle_index", out.CycleIndex),
		logx.Int64("grant_units", out.GrantedAmount))
	return out, nil
}

// GrantSubscriptionCycle 补发一个周期（`POST /admin/subscriptions/{id}/grant`，spec §1）：
//
//	吊销后拒绝；到点后 n = NextCycleIndex，若本用户该槽已付则留给履约，
//	否则收口上一期 → issue(n, segment=0, orderID=nil, charged=0) → 发放成功才关该槽未决单。
//
// 幂等（spec §1「已发放 ⇒ 返回既存周期」/§5 的幂等清单）有**两条**入口：
//   - 该槽已发放 ⇒ `IssueOutcomeAlready` + 既存周期行（唯一键是闸门，不是错误）；
//   - **串行重放**：上一次补发已经把 `period_end` 推到将来，此刻"到点判据"会把同一个
//     请求判成 409。正解是把**当前这一格**返回（`already` + 该周期行）——管理员重试/
//     双提交不该看到一个"没到点"的冲突。
//
// 只有「从未发放过任何周期」（排期未开通的 pending 行，`period_end` 在将来且没有对应
// 周期行）才是真·未到点 ⇒ 409。
func (s *Service) GrantSubscriptionCycle(ctx context.Context, subID int64, actorID int64) (IssueOutcome, *domain.SubscriptionCycle, error) {
	now := s.subscriptionNow()
	outcome := IssueOutcomeSkipped
	var out *domain.SubscriptionCycle
	err := s.withSubscriptionWriteRetry(ctx, func() error {
		outcome, out = IssueOutcomeSkipped, nil
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			st := domain.EffectiveSubscriptionStatus(sub.Status, sub.Source, sub.StartedAt,
				sub.PeriodEnd, sub.AutoRenew, sub.GraceDays, sub.CanceledAt, now)
			if st == domain.SubscriptionStatusCanceled {
				return fmt.Errorf("%w: subscription %d is %s", ErrSubscriptionInactive, subID, st)
			}
			if sub.PeriodEnd.After(now) {
				cycles, err := tx.ListCycles(ctx, subID)
				if err != nil {
					return err
				}
				// 已发放的重放（见方法注释）：当前这格的周期行已经存在 ⇒ 返回它
				// （`already` + 既存行），不报 409、也不写入任何东西。
				// 判据是「周期行的 period_end == subscriptions.period_end」：`issueTx`
				// 是唯一推进时间真值的写点（`UpdateSubscriptionActivation` 紧跟在
				// `InsertCycle` 之后），因此两者相等只可能来自一次已完成的发放。
				if cur := cycleAtPeriodEnd(cycles, sub.PeriodEnd); cur != nil {
					outcome, out = IssueOutcomeAlready, cur
					return nil
				}
				return fmt.Errorf("%w: subscription %d period ends at %s",
					ErrConflict, subID, sub.PeriodEnd.Format(time.RFC3339))
			}
			n, err := tx.NextCycleIndex(ctx, sub.ID)
			if err != nil {
				return err
			}
			paid, err := hasPaidSlotTx(ctx, tx, sub, n)
			if err != nil {
				return err
			}
			if paid {
				return fmt.Errorf("%w: subscription %d cycle %d is already paid", ErrConflict, sub.ID, n)
			}
			if err := s.closeExpiredCycleTx(ctx, tx, sub.ID); err != nil {
				return err
			}
			outcome, err = s.issueTx(ctx, tx, sub, n, 0, nil, 0,
				domain.SubscriptionActorAdmin, actorID, now)
			if err != nil {
				return err
			}
			// 只有实际补发才取代这一槽的未决单；跳过时仍由 sweep 决定终态。
			if outcome == IssueOutcomeIssued {
				if err := tx.ClosePendingSubscriptionOrders(ctx, sub.ID, n, 0); err != nil {
					return err
				}
			}
			// 三个结局里有两个会留下周期行（issued / already）：两者都回读同一行，
			// 让调用方拿到「这一槽现在长什么样」。skipped 没有行，`out` 保持 nil。
			if outcome != IssueOutcomeSkipped {
				existing, getErr := tx.GetCycleForUpdate(ctx, subID, n, 0)
				if getErr != nil {
					return getErr
				}
				out = existing
			}
			return nil
		})
	})
	if err != nil {
		return IssueOutcomeSkipped, nil, mapSubscriptionWriteErr(err)
	}
	// 补发推进 period_end ⇒ 派生状态/权益变化：本地 Keys + 远端 Keys。
	s.inv.Keys()
	s.publish(ctx, notify.Change{Users: true, Keys: true})
	s.log.Info("subscription: cycle granted", logx.String("lane", "grant"),
		logx.Int64("subscription_id", subID), logx.String("outcome", string(outcome)))
	return outcome, out, nil
}

// RevokeSubscription 吊销 / 立即终止（`/revoke`，也承载设计里的 `/cancel`——两者在
// 设计 §7.5 是同一件事：仅收口、不追缴）。
//
// 顺序按**锁序**（不是 spec §1 的叙述顺序）：先 `closeCycle(current,'revoke')`
// （周期行 → 授信行），再写 `canceled_at`（subscriptions 最后）。
// `closeCycle` 的 revoke 分支把授信行零化——**不倒扣**（设计 D5：不产生负余额）。
// **不扣余额、不追缴**已用成本。
func (s *Service) RevokeSubscription(ctx context.Context, subID int64, actorID int64) (*domain.Subscription, error) {
	now := s.subscriptionNow()
	var out *domain.Subscription
	err := s.withSubscriptionWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			// 既有未决单先关，和付款回调保持「订单 → 订阅」的锁序。
			if err := tx.ClosePendingSubscriptionOrders(ctx, subID, -1, -1); err != nil {
				return err
			}
			sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			// 拿到订阅锁后用新语句收掉等待期间提交的续费单，幂等重放也不能跳过。
			// 只关 pending；新单仍可能与付款回调争锁，40P01/55P03 由外层整事务重试。
			if err := tx.ClosePendingSubscriptionOrders(ctx, subID, -1, -1); err != nil {
				return err
			}
			if _, err := s.recomputeStatusTx(ctx, tx, sub, now); err != nil {
				return err
			}
			if sub.Status == domain.SubscriptionStatusCanceled {
				out = sub // 幂等：已吊销 ⇒ 原样返回（事件不重复写）
				return nil
			}
			open, err := s.lockOpenCycle(ctx, tx, subID)
			if err != nil {
				return err
			}
			if _, err := s.closeCycleTx(ctx, tx, open, domain.SubscriptionCloseReasonRevoke); err != nil {
				return err
			}
			if err := tx.SetCanceledAt(ctx, sub.ID, now); err != nil {
				return err
			}
			if err := s.insertEventTx(ctx, tx, sub.ID, -1,
				domain.SubscriptionEventRevoked, domain.SubscriptionActorAdmin, actorID,
				map[string]any{"reason": "admin_revoke"}); err != nil {
				return err
			}
			sub.CanceledAt = &now
			sub.Status = domain.SubscriptionStatusCanceled
			out = sub
			return nil
		})
	})
	if err != nil {
		return nil, mapSubscriptionWriteErr(err)
	}
	// 吊销 ⇒ 订阅授予立即收回（组资格 + floor）：本地 Keys + 远端 Keys。
	s.inv.Keys()
	s.publish(ctx, notify.Change{Users: true, Keys: true})
	s.log.Info("subscription: revoked", logx.String("lane", "revoke"),
		logx.Int64("subscription_id", subID))
	return out, nil
}

// SetSubscriptionAutoRenew 用户「续订 / 不再续订」（`auto_renew`）。
//
// 只能改**自己的**、**非终态**的订阅（spec §1）：`sub.UserID != userID` ⇒ 404
// （刻意用 NotFound 而不是 Forbidden——不暴露"别人的订阅存在"这个事实，与
// `internal/auth/org.go:143` 的 404 防存在性 Oracle 同一纪律）。
// 关掉开关**不改**当前周期（期末自然 `expired`，不白拿 `grace_days`）。
func (s *Service) SetSubscriptionAutoRenew(ctx context.Context, userID, subID int64, enabled bool) (*domain.Subscription, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("%w: missing user", ErrInvalidInput)
	}
	now := s.subscriptionNow()
	var out *domain.Subscription
	err := s.withSubscriptionWriteRetry(ctx, func() error {
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			if sub.UserID != userID {
				return fmt.Errorf("%w: subscription id=%d", storeerr.ErrNotFound, subID)
			}
			st, err := s.recomputeStatusTx(ctx, tx, sub, now)
			if err != nil {
				return err
			}
			switch st {
			case domain.SubscriptionStatusExpired, domain.SubscriptionStatusCanceled:
				return fmt.Errorf("%w: subscription %d is %s", ErrSubscriptionInactive, subID, st)
			}
			if err := tx.SetAutoRenew(ctx, sub.ID, enabled); err != nil {
				return err
			}
			action := domain.SubscriptionEventAutoRenewOff
			if enabled {
				action = domain.SubscriptionEventAutoRenewOn
			}
			if err := s.insertEventTx(ctx, tx, sub.ID, -1, action,
				domain.SubscriptionActorUser, userID, nil); err != nil {
				return err
			}
			sub.AutoRenew = enabled
			out = sub
			return nil
		})
	})
	if err != nil {
		return nil, mapSubscriptionWriteErr(err)
	}
	// auto_renew 是派生状态的输入之一（期末是否进 grace ⇒ 是否保留权益）：
	// 本地 Keys + 远端 Keys（spec subscription-entitlement §1.4 的七条之一）。
	s.inv.Keys()
	s.publish(ctx, notify.Change{Users: true, Keys: true})
	s.log.Info("subscription: auto renew", logx.Int64("subscription_id", subID),
		logx.Bool("auto_renew", enabled))
	return out, nil
}

// --- checkout（用户面下单） ---

// SubscriptionCheckoutInput 下单入参（`pay_type` 走既有选路，与充值单同一入口）。
type SubscriptionCheckoutInput struct {
	PlanID  int64
	PayType string
}

// CheckoutResult 订阅下单结果（= `CreateOrderResult` 同形 + `subscription_id`）。
type CheckoutResult struct {
	Order          *domain.Order
	PayURL         string
	SubscriptionID int64
}

// ceilCents 把金额单位换算成 USD **分**（向上取整）：渠道金额与上限判据都按分。
// `price` 上界 1e16 单位、`MoneyUnitsPerCent` = 1e7 ⇒ 加法不溢出。
func ceilCents(units int64) int64 {
	if units <= 0 {
		return 0
	}
	return (units + domain.MoneyUnitsPerCent - 1) / domain.MoneyUnitsPerCent
}

// CheckoutSubscription 用户下单（`POST /api/user/subscriptions/checkout`，spec §1）。
//
// 单事务建 **pending 订阅行 + 订阅订单**（v13 注 1：`orders` 没有条款快照列，回调时
// 无法安全重建条款 ⇒ 必须在 checkout 时刻按 D6 锁价）：
//
//	① 总开关（否则 503）→ ② 套餐可用性（404）→ ③ 金额上界/报价（400）
//	→ ④ 事务：清理陈旧 pending → recomputeStatus → 有活跃 ⇒ 409
//	   → 建 pending 订阅行 + 订单 → ⑤ buildPayURL（失败 ⇒ 关单 + canceled + 事件）
//	→ ⑥ publish{Users:true}
//
// 并发双开的兜底是 `subscriptions_one_active_user`（pending 在索引里）+
// `orders.out_trade_no` UNIQUE + 单事务——**不**依赖 orders 的部分唯一（那两条在
// `0024`，本切片不做）。
func (s *Service) CheckoutSubscription(ctx context.Context, userID int64, in SubscriptionCheckoutInput) (*CheckoutResult, error) {
	if userID <= 0 {
		return nil, fmt.Errorf("%w: missing user", ErrInvalidInput)
	}
	if !s.SubscriptionEnabled() {
		return nil, fmt.Errorf("%w: %s", ErrFeatureDisabled, domain.SettingSubscriptionEnabled)
	}
	// 套餐可用性：错误在**事务内、活跃订阅判定之后**派发——spec §1 的顺序是
	// 「清理陈旧 pending → recomputeStatus → 有活跃 ⇒ 409 → plan 不可用 ⇒ 404」。
	// 为什么先记下错误而不是立刻返回：两者同时成立时（有活跃 + 坏 plan）必须是 409
	// （提示"去改单/续订"），而不是把用户打发去换套餐。代价是 404 路径会回滚刚刚做的
	// 弃单清理——清理本身幂等，下一次 checkout 会重做。
	plan, planErr := s.store.GetPlan(ctx, in.PlanID)
	if planErr == nil && (plan.DeletedAt != nil || !plan.Enabled) {
		planErr = storeerr.ErrNotFound
	}
	if planErr != nil && !errors.Is(planErr, storeerr.ErrNotFound) {
		return nil, mapRepoErr(planErr)
	}

	// 金额上界与渠道报价（`plan` 不可用时整段跳过——输入不存在，最终错误必须是 404）。
	// `usdCents = ceil(price / MoneyUnitsPerCent)`，再复用充值单同一套上限判据（F46）：
	// 超限是 400，而不是让 resolveChannel 过滤成 503。
	var (
		resolved    Resolved
		payMinor    int64
		boundaryEnd time.Time
	)
	now := s.subscriptionNow()
	anchorDay := now.In(s.subLocation()).Day()
	ttl := s.settingIntOr(domain.SettingOrderTTLMinutes, 30)
	if ttl <= 0 {
		ttl = 30
	}
	var err error
	if planErr == nil {
		if plan.Price <= 0 {
			return nil, fmt.Errorf("%w: plan %d price must be positive", ErrInvalidInput, plan.ID)
		}
		if err := validateSubscriptionTerms(plan.PeriodKind, plan.PeriodCount, plan.Price,
			plan.Allowance, plan.ConcurrencyFloor, plan.GraceDays); err != nil {
			return nil, err
		}
		usdCents := ceilCents(plan.Price)
		resolved, err = s.resolveChannel(ctx, in.PayType, usdCents)
		if err != nil {
			if errors.Is(err, domain.ErrUnknownPayType) {
				return nil, fmt.Errorf("%w: unknown pay_type %q", ErrInvalidInput, in.PayType)
			}
			if errors.Is(err, domain.ErrNoEligibleAccount) {
				return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
			}
			return nil, err
		}
		ch := resolved.Channel
		maxUSD := effectiveMaxUSD(ch.MaxUSD, ch.RateMicro)
		if maxUSD <= 0 || amountExceedsMaxUSD(usdCents, maxUSD) {
			return nil, fmt.Errorf("%w: subscription price exceeds the channel representable range (max %d USD)",
				ErrInvalidInput, maxUSD)
		}
		payMinor, err = quotePayMinor(plan.Price, ch.RateMicro)
		if err != nil {
			return nil, fmt.Errorf("%w: price %d under rate %d", ErrInvalidInput, plan.Price, ch.RateMicro)
		}
		if payMinor < 1 {
			return nil, fmt.Errorf("%w: pay amount rounds down to 0 (B4)", ErrInvalidInput)
		}
		// 回调基址缺失在**建行前**判 503：一次配置错误不该在库里留下 pending 行与订单。
		if s.notifyBaseURL() == "" {
			return nil, fmt.Errorf("%w: %s", ErrUnavailable, domain.SettingNotifyBaseURL)
		}
		boundaryEnd, err = domain.AdvanceBoundary(now, plan.PeriodKind, plan.PeriodCount,
			anchorDay, s.subLocation())
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
	}
	outTradeNo, err := randomOrderNo(now)
	if err != nil {
		return nil, fmt.Errorf("%w: generate out_trade_no: %w", domain.ErrInternal, err)
	}

	// 订阅单的槽位快照：checkout 恒写 0/0（首期），履约按 meta 取用。
	firstSlot, firstSegment := 0, 0
	var (
		createdSub *domain.Subscription
		createdOrd *domain.Order
	)
	err = s.withSubscriptionWriteRetry(ctx, func() error {
		createdSub, createdOrd = nil, nil
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			// ④a 弃单清理（spec §1.1）：**一条 SQL** 把「没有有效未决订阅单」的
			// `source='purchase'` pending 行置 canceled。判定谓词只此一处
			// （`NOT EXISTS(orders … expires_at > now())`，带 `o.user_id` 条件，见仓储
			// 的 `CancelAbandonedPurchasePendings`）——不再"先读未决单、再在 Go 里比
			// `expires_at`"（两趟往返之间订单可能刚被付款，且谓词会分叉）。
			// 被取消的行在同一事务里补 `checkout_abandoned` 审计事件。
			//
			// 同一条语句还关掉该用户名下**挂在终态订阅上**（canceled/expired）与孤儿
			// （`subscription_id IS NULL`）的未决订阅单（0024 复核轮 F1）：那些单永远
			// 发不出授信，却占着 `orders_one_pending_subscription_per_user` 的唯一名额
			// ⇒ 不在这里清掉，用户接下来的 checkout 会在 ④d 撞 23505 而永久 409。
			// 清完才进 ④b/④c/④d，因此「旧终态单 + 新 pending 订阅」可以同事务落地。
			canceled, err := tx.CancelAbandonedPurchasePendings(ctx, userID)
			if err != nil {
				return err
			}
			for _, canceledID := range canceled {
				if err := s.insertEventTx(ctx, tx, canceledID, -1,
					domain.SubscriptionEventCheckoutAbandoned,
					domain.SubscriptionActorUser, userID,
					map[string]any{"reason": "stale_pending_order"}); err != nil {
					return err
				}
			}
			// ④b 收敛该用户已存行的派生状态，再判「一人一活跃」（pending/active/grace）。
			// 刚被清理掉的行已经是 canceled，不会从这里再冒出来。
			active, lockErr := tx.GetActiveSubscriptionForUserForUpdate(ctx, userID)
			if lockErr != nil {
				return lockErr
			}
			if active != nil {
				st := domain.EffectiveSubscriptionStatus(active.Status, active.Source, active.StartedAt,
					active.PeriodEnd, active.AutoRenew, active.GraceDays, active.CanceledAt, now)
				switch st {
				case domain.SubscriptionStatusExpired:
					pending, err := s.renewalPendingTx(ctx, tx, active, now, true)
					if err != nil {
						return err
					}
					if pending {
						return fmt.Errorf("%w: subscription %d awaiting renewal", ErrSubscriptionExists, active.ID)
					}
					if err := s.expireSubscriptionTx(ctx, tx, active, now); err != nil {
						return err
					}
				case domain.SubscriptionStatusCanceled:
					if _, err := s.recomputeStatusTx(ctx, tx, active, now); err != nil {
						return err
					}
				default:
					return fmt.Errorf("%w: user %d has subscription %d (%s)",
						ErrSubscriptionExists, userID, active.ID, st)
				}
			}
			// 到这里才派发 plan 不可用（spec §1 的顺序：409 先于 404）。
			if planErr != nil {
				return fmt.Errorf("%w: plan %d", ErrPlanUnavailable, in.PlanID)
			}
			// ④c 预建 pending 订阅行（条款 = plan 当前值 = D6 锁价；锚点 = checkout 时刻）。
			sub, err := tx.CreateSubscription(ctx, &domain.Subscription{
				UserID: userID, PlanID: plan.ID,
				PeriodKind: plan.PeriodKind, PeriodCount: plan.PeriodCount,
				Price: plan.Price, Allowance: plan.Allowance, GroupID: plan.GroupID,
				ConcurrencyFloor: plan.ConcurrencyFloor, GraceDays: plan.GraceDays,
				Status: domain.SubscriptionStatusPending, Source: domain.SubscriptionSourcePurchase,
				StartedAt: now, PeriodStart: now, PeriodEnd: boundaryEnd,
				AnchorDay: anchorDay, AutoRenew: false,
			})
			if err != nil {
				// 双开并发兜底（spec §1「双开并发兜底」）：`subscriptions_one_active_user`
				// （**pending 在索引内**）是事务内的最后一道闸门——上面的
				// `GetActiveSubscriptionForUserForUpdate` 看不见未提交的兄弟行。
				// 仓储把 23505（`subscriptions_one_active_user`）归一成 ErrConflict，
				// 这里翻成用户面的同义 409（`ErrSubscriptionExists`，spec §8 S9 要求
				// 双开败者也是 409 类）；23503（user 被并发删除）也走这条，同样是 409。
				if errors.Is(err, storeerr.ErrConflict) {
					return fmt.Errorf("%w: user %d lost the concurrent checkout race",
						ErrSubscriptionExists, userID)
				}
				return err
			}
			// ④d 同一事务建订单（status/created_at/expires_at 一并落库）。
			ord, err := tx.CreateSubscriptionOrder(ctx, &domain.Order{
				OutTradeNo: outTradeNo, UserID: userID,
				Provider: resolved.Provider, AccountKey: resolved.AccountKey,
				Status: domain.OrderStatusPending, CreditMilli: plan.Price, PayMinor: payMinor,
				Currency: resolved.Channel.Currency, RateMicro: resolved.Channel.RateMicro,
				PayType:   resolved.Channel.PayType,
				CreatedAt: now, ExpiresAt: now.Add(time.Duration(ttl) * time.Minute),
				Kind: domain.OrderKindSubscription, SubscriptionID: &sub.ID,
				CycleIndex: &firstSlot, Segment: &firstSegment,
			})
			if err != nil {
				// 0024 的 `orders_one_pending_subscription_per_user` 兜住「该用户已有另一张
				// 未决订阅单」：正常路径在 ④a 已被 `CancelAbandonedPurchasePendings` 关掉，
				// 走到这里说明是**并发**（两个 checkout 各自先过了 ④b）或历史脏数据。
				// 用户的语义是同一个 409（「已有未决订阅」），而不是 500——这一事务整体
				// 回滚，刚建的 pending 订阅行不会留下。
				if errors.Is(err, storeerr.ErrConflict) {
					return fmt.Errorf("%w: user %d has a pending subscription order", ErrSubscriptionExists, userID)
				}
				return err
			}
			createdSub, createdOrd = sub, ord
			return nil
		})
	})
	if err != nil {
		return nil, mapSubscriptionWriteErr(err)
	}
	// ⑤ 签支付 URL（用选路时那份 cfg：TOCTOU 下账户随后改动不影响本单）。
	// 失败 ⇒ `abandonCheckout`（关单 + pending 行 canceled + `checkout_payurl_failed`，
	// 独立事务），然后按 503 返回。
	payURL, err := s.buildPayURL(createdOrd, resolved.Config)
	if err != nil {
		s.abandonCheckout(ctx, createdSub, createdOrd, now)
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	// ⑥ 发布一次 `{Users:true}`（成功路径的**唯一**发布点；失败路径在 abandonCheckout 里）。
	s.publish(ctx, notify.Change{Users: true})
	s.log.Info("subscription: checkout", logx.String("lane", "checkout"),
		logx.Int64("subscription_id", createdSub.ID), logx.Int64("plan_id", plan.ID),
		logx.Int64("user_id", userID), logx.Int64("charged_units", plan.Price))
	return &CheckoutResult{Order: createdOrd, PayURL: payURL, SubscriptionID: createdSub.ID}, nil
}

// abandonCheckout 签 URL 失败后的收尾（spec §1）：关单 + pending 行 `canceled`
// + 事件 `checkout_payurl_failed`。
//
// **独立事务**：主事务已经提交（订单与 pending 行都在库里），失败在这里补偿；
// 补偿本身再失败只记 Error 日志——DB 里留一张 pending 单 + 一行 pending 订阅行
// 是"可自愈"的形态（checkout 的弃单清理会在下一次下单时收掉它）。
func (s *Service) abandonCheckout(ctx context.Context, sub *domain.Subscription, ord *domain.Order, now time.Time) {
	reason := domain.OrderFailReasonInternal
	if err := s.closeOrderAfterPayURLFailure(ctx, ord.ID, &reason); err != nil {
		s.log.Warn("subscription: close order after pay url failure",
			logx.String("out_trade_no", ord.OutTradeNo), logx.Error(err))
	}
	err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.SetCanceledAt(ctx, sub.ID, now); err != nil {
			return err
		}
		return s.insertEventTx(ctx, tx, sub.ID, -1,
			domain.SubscriptionEventCheckoutPayURLFailed, domain.SubscriptionActorUser,
			sub.UserID, map[string]any{"out_trade_no": ord.OutTradeNo})
	})
	if err != nil {
		s.log.Warn("subscription: cancel pending row after pay url failure",
			logx.Int64("subscription_id", sub.ID), logx.Error(err))
	}
	s.publish(ctx, notify.Change{Users: true})
}

// --- 升级（`/change`，通过 / 立即生效 / 只能升不能降） ---

// ChangeSubscription 管理员或用户把订阅升级到另一个套餐（设计 §7.5 D3；spec §1
// 「升级」段的逐条口径）。**只允许升级**：降级一律 400（`ErrDowngradeNotAllowed`）。
//
// 事务步骤严格按锁序（`cycles → temp_balances → users → subscriptions`）：
//
//	① 锁订阅行 → ② recomputeStatus（前置：必须 active 且 `period_start <= now <
//	period_end`，否则 409——防"零元升级"） → ③ 降级判据（128 位交叉相乘）
//	→ ④ `bp = RemainingRatioBP(period_start, period_end, now)`
//	→ ⑤ `应发 = GrantedUnits(newAllowance, bp)`
//	→ ⑥ `应收 = CeilUnitsByRatio(newPrice, period_end−now, period_end−period_start)`
//	   （**精确 ceil**；按 bp 算会少收）
//	→ ⑦ `closeCycle(cur,'upgrade')` → 折抵 = min(unused, 应收)
//	→ ⑧ 旧授信零化 → ⑨ 条件扣实收（不足 ⇒ 400，整事务回滚）
//	→ ⑩ 建 `status='paid'` 内部订单（现金流唯一口径）
//	→ ⑪ 同槽 `segment+1` 新周期行 + `UpdateCycleUpgrade` 一次写齐
//	→ ⑫ 条款整体替换（**不改时间真值**：`period_start/period_end` 仍是
//	   `B_n/B_{n+1}`，`started_at/anchor_day` 不变）。
//
// 「网格原点重设」只作用于**下一周期**：`nextBoundary` 从 `subscriptions.period_end`
// + 新条款推进一格，因此 `B_{n+1}` 之后的边界按新条款走，当前周期不被重写。
func (s *Service) ChangeSubscription(ctx context.Context, subID, planID, actorID int64) (*domain.Subscription, error) {
	now := s.subscriptionNow()
	target, err := s.store.GetPlan(ctx, planID)
	if err != nil {
		if errors.Is(err, storeerr.ErrNotFound) {
			return nil, fmt.Errorf("%w: plan %d", ErrPlanUnavailable, planID)
		}
		return nil, mapRepoErr(err)
	}
	if target.DeletedAt != nil || !target.Enabled {
		return nil, fmt.Errorf("%w: plan %d", ErrPlanUnavailable, planID)
	}
	if err := validateSubscriptionTerms(target.PeriodKind, target.PeriodCount, target.Price,
		target.Allowance, target.ConcurrencyFloor, target.GraceDays); err != nil {
		return nil, err
	}
	if target.Price <= 0 {
		return nil, fmt.Errorf("%w: plan %d price must be positive", ErrInvalidInput, planID)
	}

	var (
		out               *domain.Subscription
		bp                int
		granted           int64
		discount, charged int64
	)
	err = s.withSubscriptionWriteRetry(ctx, func() error {
		out = nil
		bp, granted, discount, charged = 0, 0, 0, 0
		return s.store.WithTx(ctx, func(tx repository.TxStore) error {
			sub, err := tx.GetSubscriptionForUpdate(ctx, subID)
			if err != nil {
				return err
			}
			// ② 前置：收敛状态后必须 active 且落在当前周期内（否则 409）。
			st, err := s.recomputeStatusTx(ctx, tx, sub, now)
			if err != nil {
				return err
			}
			if st != domain.SubscriptionStatusActive ||
				now.Before(sub.PeriodStart) || !now.Before(sub.PeriodEnd) {
				return fmt.Errorf("%w: subscription %d is %s outside [%s, %s)",
					ErrSubscriptionInactive, subID, st,
					sub.PeriodStart.Format(time.RFC3339), sub.PeriodEnd.Format(time.RFC3339))
			}
			// ③ 降级判据：归一化日价必须严格增大（128 位交叉相乘，禁整数除后比）。
			if domain.DowngradeNotAllowed(sub.Price, sub.PeriodKind, sub.PeriodCount,
				target.Price, target.PeriodKind, target.PeriodCount) {
				return fmt.Errorf("%w: daily rate of plan %d does not exceed plan %d",
					ErrDowngradeNotAllowed, target.ID, sub.PlanID)
			}
			// ④ 剩余比例（分母用 subscriptions.period_start/period_end 名义口径）。
			bp = domain.RemainingRatioBP(sub.PeriodStart, sub.PeriodEnd, now)
			// ⑤ 应发：与存储的 bp 自洽（误差 ≤1 单位）。
			granted = domain.GrantedUnits(target.Allowance, bp)
			// ⑥ 应收：精确 ceil（不用 bp，否则按 floor 少收）。
			due := domain.CeilUnitsByRatio(target.Price,
				int64(sub.PeriodEnd.Sub(now)), int64(sub.PeriodEnd.Sub(sub.PeriodStart)))
			// ⑦ 收口当前段（锁序第一步）。
			cur, err := s.lockOpenCycle(ctx, tx, subID)
			if err != nil {
				return err
			}
			if cur == nil {
				return fmt.Errorf("%w: subscription %d has no open cycle", ErrSubscriptionInactive, subID)
			}
			settlement, err := s.closeCycleTx(ctx, tx, cur, domain.SubscriptionCloseReasonUpgrade)
			if err != nil {
				return err
			}
			discount = settlement.Unused
			if discount > due {
				discount = due
			}
			charged = due - discount
			// ⑧ 旧授信作废（`amount=0` 且 `expires_at=now`：权益立即终止）。
			if cur.GrantTempBalanceID != nil {
				if err := tx.ZeroTempBalance(ctx, *cur.GrantTempBalanceID); err != nil {
					return err
				}
			}
			// ⑨ 条件扣实收（锁序第三步 users）。余额不足 ⇒ 400 且整事务回滚
			//（条款不变、旧授信不作废、周期不收口）。
			//
			// 锁序注记（spec §4.2 的全序是 `cycles → temp_balances → users → subscriptions`）：
			// ⑨ 之后确实还会写 `temp_balances`（⑪ 的 `CreateTempBalanceReturningID`
			// **INSERT 新行**），但那是**新行**——它不是"回头给既有行加锁"，别的车道在
			// 本事务提交前看不到它，因此不会与 FEFO 结算语句的
			// `temp_balances → users` 形成环。全序约束的是**对既有行的加锁**（`FOR UPDATE`
			// / `UPDATE … WHERE id=`）；把"新行 INSERT 也算反向"会让这条注释与代码
			// 永久打架（同一条注记见 `internal/repository/AGENTS.md` 的锁序段）。
			if charged > 0 {
				balanceAfter, ok, err := tx.DebitUserBalanceIfEnough(ctx, sub.UserID, charged)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("%w: user %d needs %d units", ErrInsufficientBalance, sub.UserID, charged)
				}
				note := fmt.Sprintf("subscription #%d upgrade to plan #%d", sub.ID, target.ID)
				if err := tx.CreateBalanceLog(ctx, &domain.BalanceLog{
					UserID: sub.UserID, Amount: -charged, BalanceAfter: balanceAfter,
					Source: domain.BalanceSourceSubscriptionCharge, OperatorID: actorID,
					Note: &note,
				}); err != nil {
					return err
				}
			}
			// ⑩ 内部 paid 订单（余额支付是同步的，直接 paid；§12 现金流唯一口径）。
			outTradeNo, err := randomOrderNo(now)
			if err != nil {
				return fmt.Errorf("%w: generate out_trade_no: %w", domain.ErrInternal, err)
			}
			slot, segment := cur.CycleIndex, cur.Segment+1
			paidAt := now
			ord, err := tx.CreateSubscriptionOrder(ctx, &domain.Order{
				OutTradeNo: outTradeNo, UserID: sub.UserID,
				Provider: domain.ProviderName("balance"), AccountKey: "",
				Status: domain.OrderStatusPaid, CreditMilli: charged,
				PayMinor: charged / domain.MoneyUnitsPerCent, Currency: "USD",
				RateMicro: 1_000_000, PayType: "balance", CreatedAt: now, PaidAt: &paidAt,
				ExpiresAt: now, Kind: domain.OrderKindSubscription,
				SubscriptionID: &sub.ID, CycleIndex: &slot, Segment: &segment,
			})
			if err != nil {
				return err
			}
			// ⑪ 新周期行：同槽、`segment+1`（不能覆盖旧行——唯一键是发放幂等闸门）。
			cycleID, inserted, err := tx.InsertCycle(ctx, &domain.SubscriptionCycle{
				SubscriptionID: sub.ID, CycleIndex: slot, Segment: segment,
				PlanID: target.ID, PeriodKind: target.PeriodKind, PeriodCount: target.PeriodCount,
				Price: target.Price, Allowance: target.Allowance, GroupID: target.GroupID,
				ConcurrencyFloor: target.ConcurrencyFloor, GraceDays: target.GraceDays,
				PeriodStart: now, PeriodEnd: sub.PeriodEnd, OrderID: &ord.ID,
			})
			if err != nil {
				return err
			}
			if !inserted {
				return fmt.Errorf("%w: subscription %d slot %d segment %d already issued",
					ErrConflict, subID, slot, segment)
			}
			var tempID *int64
			if granted > 0 {
				note := fmt.Sprintf("sub:%d:%d:%d", sub.ID, slot, segment)
				id, err := tx.CreateTempBalanceReturningID(ctx, sub.UserID, granted, &sub.PeriodEnd, &note)
				if err != nil {
					return err
				}
				tempID = &id
			}
			changeKind := string(domain.SubscriptionChangeUpgrade)
			if err := tx.UpdateCycleUpgrade(ctx, cycleID, changeKind, bp, granted,
				discount, charged, tempID, &ord.ID); err != nil {
				return err
			}
			// ⑫ 条款整体替换（**时间真值不动**：period_start/period_end 仍是
			// B_n/B_{n+1}，started_at/anchor_day 不变）。
			sub.PlanID = target.ID
			sub.PeriodKind, sub.PeriodCount = target.PeriodKind, target.PeriodCount
			sub.Price, sub.Allowance = target.Price, target.Allowance
			sub.GroupID = target.GroupID
			sub.ConcurrencyFloor, sub.GraceDays = target.ConcurrencyFloor, target.GraceDays
			if err := tx.UpdateSubscriptionTerms(ctx, sub); err != nil {
				return err
			}
			if err := s.insertEventTx(ctx, tx, sub.ID, slot,
				domain.SubscriptionEventCycleOverride, domain.SubscriptionActorAdmin, actorID,
				map[string]any{
					"scope": "upgrade", "plan_id": target.ID, "cycle_index": slot,
					"segment": segment, "proration_bp": bp, "granted_units": granted,
					"due_units": due, "credit_discount": discount, "charged_units": charged,
				}); err != nil {
				return err
			}
			out = sub
			return nil
		})
	})
	if err != nil {
		return nil, mapSubscriptionWriteErr(err)
	}
	// 余额已变更 ⇒ 本地 auth + 余额快照刷新，再广播其余实例（照 user.go 的先例）；
	// 升级同时整体替换条款（组/并发 floor）⇒ 权益输入也变了，Keys 位必须同一
	// 条 NOTIFY 一起发（本地 inv.Keys() 同款）。
	s.inv.Users()
	s.inv.Keys()
	s.publish(ctx, notify.Change{Users: true, Keys: true})
	// 日志字段照 spec §6 的清单：`proration_bp/grant_units/credit_discount/charged_units`
	// 必须是**这一笔**的真实值（写死 0 会让升级对账失去唯一的运行期证据）。
	s.log.Info("subscription: upgraded", logx.String("lane", "upgrade"),
		logx.Int64("subscription_id", out.ID), logx.Int64("plan_id", out.PlanID),
		logx.Int("proration_bp", bp), logx.Int64("grant_units", granted),
		logx.Int64("credit_discount", discount), logx.Int64("charged_units", charged))
	return out, nil
}
