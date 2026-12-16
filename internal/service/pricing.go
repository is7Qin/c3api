// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/pkg/logx"
)

// modelPrices 是 S1 快表的一行（spec §16.1）：装载期由 entries/variants 派生，
// 与 entries 同一快照版本。resolved 只在「无全局变体」时非 nil——unconditional
// 基底预计算值（与 tier/tokens/at 无关，故热路径可跳过 tz 归一直接返回）。
type modelPrices struct {
	entry    *domain.PriceEntry
	variants []*domain.PriceVariant
	resolved *domain.ResolvedPrices
}

// groupPriceSlot 是一个 (group, model) 覆盖的解析槽（spec §16.2）：ov 是规则层；
// resolved 是 S2 预计算值（仅「基底无变体 + 首规则无条件」或「自立价且单条
// 无条件规则」时非 nil），其余走条件层慢路径。
type groupPriceSlot struct {
	ov       *domain.GroupPriceOverride
	resolved *domain.ResolvedPrices
}

// priceSnapshot 定价快照（spec §5.1 r4.5）：四张视图在同一次 atomic Store 原子换。
//
//	entries/variants  既有消费方零迁移（编译道 ResolvedPricesByModel、展示投影等）；
//	models            S1 快表（由 entries/variants 派生；与 entries 同版本）；
//	overrides         组覆盖视图（nil = 特性未使用；nil-map 读是 0 分配零成本标志）。
type priceSnapshot struct {
	entries   map[string]*domain.PriceEntry
	variants  map[string][]*domain.PriceVariant
	models    map[string]*modelPrices
	overrides map[int64]map[string]*groupPriceSlot
}

const pricingReloadPage = 1000

// pricingReloadDetachTimeout 定价写面统一出口内 DB 重载的有界超时：脱离请求 ctx
// （WithoutCancel）避免客户端断开吞掉快照换代，有界避免写面被慢装载拖住
// （先例 reloadSupplierView，service.go）。
const pricingReloadDetachTimeout = 30 * time.Second

// ReloadPricingAndNotifyCompiler 快照重载 + 编译通知（定价写面统一出口）：
// 重载前后解析价格不变 → 静默（同值 PUT 不驱逐重编译）；变化 → 非阻塞通知。
// 管理面冷路径，O(模型数) 纯内存比较。
func (s *Service) ReloadPricingAndNotifyCompiler() {
	s.reloadPricingAndNotifyCompiler(context.Background())
}

func (s *Service) reloadPricingAndNotifyCompiler(ctx context.Context) {
	// 重载必须脱离请求 ctx（spec §5.3 r4：客户端断开不得吞掉快照换代）；有界超时
	// 让写面不被慢装载拖住。publish 自身已 WithoutCancel，无需重复 detach。
	reloadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pricingReloadDetachTimeout)
	defer cancel()
	// 未装配编译通知面 = 纯重载（测试/降级路径），连 before 快照都省了。
	// 定价写面统一出口：全部 6 处写面（5 手工写面 + pricing sync worker 的
	// Reload 回调）汇聚于此；跨实例传播不依赖编译通知的变化检测，无条件发布。
	if s.compileNotify == nil {
		s.reloadPricing(reloadCtx)
		s.publish(ctx, notify.Change{Pricing: true})
		return
	}
	at := time.Now()
	before := s.ResolvedPricesByModel(at)
	s.reloadPricing(reloadCtx)
	after := s.ResolvedPricesByModel(at)
	// 相等性唯一主人是编译道（scheduler.EqualResolvedPrices）：service 不再
	// 手写对偶比较，字段增减自动跟随。
	if !maps.EqualFunc(before, after, scheduler.EqualResolvedPrices) {
		s.compileNotify.RequestCompile()
	}
	// 跨实例传播不依赖上面的变化检测：同值写本地静默编译，但对端实例仍需
	// 重载（快照内容一致则重载无害）。
	s.publish(ctx, notify.Change{Pricing: true})
}
func (s *Service) ReloadPricingCtx(ctx context.Context) error {
	m, err := s.loadPricingSnapshot(ctx)
	if err != nil {
		return err
	}
	s.priceSnapshot.Store(m)
	return nil
}
func (s *Service) reloadPricing(ctx context.Context) {
	m, err := s.loadPricingSnapshot(ctx)
	if err != nil {
		return
	}
	s.priceSnapshot.Store(m)
}
func (s *Service) loadPricingSnapshot(ctx context.Context) (*priceSnapshot, error) {
	var all []*domain.PriceEntry
	for offset := 0; ; offset += pricingReloadPage {
		rows, _, err := s.store.ListPriceEntries(ctx, inputmodel.ListQuery{Limit: pricingReloadPage, Offset: offset, Sort: "model", Order: "asc"}, nil, nil, nil, "")
		if err != nil {
			s.log.Warn("pricing snapshot reload failed", logx.Error(err))
			return nil, err
		}
		all = append(all, rows...)
		if len(rows) < pricingReloadPage {
			break
		}
	}
	variants, err := s.store.ListAllPriceVariants(ctx)
	if err != nil {
		s.log.Warn("pricing variant snapshot reload failed", logx.Error(err))
		return nil, err
	}
	// 第三路：组价格覆盖（spec §5.2）。失败 → 整次装载失败（保留旧快照；
	// 启动期即 fail-fast 门——RequiredVersion=8 保证新二进制不会被旧库放行）。
	overrides, err := s.store.ListAllGroupPriceOverrides(ctx)
	if err != nil {
		s.log.Warn("pricing group override snapshot reload failed", logx.Error(err))
		return nil, err
	}
	entriesMap := make(map[string]*domain.PriceEntry, len(all))
	for _, e := range all {
		entriesMap[e.Model] = e
	}
	vMap := make(map[string][]*domain.PriceVariant)
	for _, v := range variants {
		vMap[v.Model] = append(vMap[v.Model], v)
	}
	for _, lst := range vMap {
		slices.SortFunc(lst, func(a, b *domain.PriceVariant) int { return cmp.Compare(a.Seq, b.Seq) })
	}
	return buildPricingSnapshot(entriesMap, vMap, overrides, time.Now()), nil
}

// buildPricingSnapshot 由三路原始数据装配派生视图（S1 models 快表 + S2 slot.resolved，
// spec §16.1/§16.2）。纯内存：只调 domain 纯函数、无 DB/锁；任何单条预计算失败只让
// 该 slot 走慢路径，不得让整次装载失败。
//
// at 是「装载基准时刻」——预计算的值只用于无变体基底/无条件首规则形态，其结果与
// tier/tokens/时间无关（无变体 ⇒ 无时间条件；无条件规则恒命中），故可安全跨请求复用。
func buildPricingSnapshot(entries map[string]*domain.PriceEntry, variants map[string][]*domain.PriceVariant,
	overrides []*domain.GroupPriceOverride, at time.Time) *priceSnapshot {
	snap := &priceSnapshot{
		entries:  entries,
		variants: variants,
		models:   make(map[string]*modelPrices, len(entries)),
	}
	// S1：无变体模型装载期预计算最终价（热路径 1 次 map 探测直接返回）。
	for model, entry := range entries {
		mp := &modelPrices{entry: entry, variants: variants[model]}
		if len(mp.variants) == 0 {
			if rp, ok := domain.ResolveEntryPrices(entry, nil, "", 0, at); ok {
				mp.resolved = &rp
			}
		}
		snap.models[model] = mp
	}
	if len(overrides) == 0 {
		return snap // overrides 保持 nil：特性未使用 = 热路径 1 次 nil-map 读
	}
	snap.overrides = make(map[int64]map[string]*groupPriceSlot, len(overrides))
	for _, ov := range overrides {
		if ov == nil {
			continue // 装配错误防御（装载 SQL 不会产生 nil）
		}
		byModel := snap.overrides[ov.GroupID]
		if byModel == nil {
			byModel = make(map[string]*groupPriceSlot, 1)
			snap.overrides[ov.GroupID] = byModel
		}
		byModel[ov.Model] = buildGroupPriceSlot(snap, ov, at)
	}
	return snap
}

// buildGroupPriceSlot 构造一个覆盖槽并按 spec §16.2 判定 S2 可预计算性：
//
//	情形 A（有基底）：基底无变体（models[model].resolved != nil）且首规则无条件
//	  ⇒ 首中必为首规则（无条件恒命中，后续永不生效），装载期算最终价；
//	情形 B（自立价）：无基底 & mode 非空 & 单条无条件规则 ⇒ 同法预计算；
//	其余（条件规则/基底有变体）：resolved=nil 走条件层。
//
// 首规则无条件判据用 UnconditionalRule() 指针比较：它会返回首条条件全空规则；
// 首规则无条件时返回的必是 rules[0]（装载的 seq 序保证），比较指针零语义歧义。
// 装载期（冷路径）多一次 O(rules) 扫描可接受。
func buildGroupPriceSlot(snap *priceSnapshot, ov *domain.GroupPriceOverride, at time.Time) *groupPriceSlot {
	slot := &groupPriceSlot{ov: ov}
	rules := ov.Rules
	if len(rules) == 0 || rules[0] == nil {
		return slot // ghost/空规则（只可能来自 DB 手改/装配错误）：走慢路径
	}
	u := ov.UnconditionalRule()
	if u == nil || u != rules[0] {
		return slot // 首规则有条件：首中取决于运行时参数，不能预计算
	}
	if mp := snap.models[ov.Model]; mp != nil {
		if mp.resolved == nil {
			return slot // 基底有全局变体：组规则叠加在变体结果上，运行时才能定
		}
		if rp, ok := domain.ResolveEntryPricesForGroup(mp.entry, nil, ov, "", 0, at); ok {
			slot.resolved = &rp
		}
		return slot
	}
	// 全局基底缺失：只有自立价（唯一一条无条件规则 = 合成基底，无条件规则不会再叠加）。
	if ov.Mode != nil && len(rules) == 1 {
		if rp, ok := domain.ResolveEntryPricesForGroup(nil, nil, ov, "", 0, at); ok {
			slot.resolved = &rp
		}
	}
	return slot
}

// ResolvePrices 模型价格解析（成本面：全局基底 + 全局变体；编译道/frontier/管理面
// 成本估算的既有入口，语义与 BASE 完全一致）：快照零 DB 读 + 委托 domain 解析核。
//
// spec §16.1（S1）：每个入口恰好一次 atomic Load；无变体模型由装载期预计算直接
// 返回值（免基线 2 次 map 探测 + 结构体字面量 + 空变体循环，且无需 tz 归一）。
// 有变体模型走 BASE 原体；语义由 TestResolvePricesFastPathParity 逐字段对拍。
//
// 基底尾段**内联**（不抽 helper）：热路径调用帧本身在 A/B 里值 ~1.4ns（MissPath
// +2.75%）。售价面另外复用 groupPrice 做预检与结算的快照查找。
func (s *Service) ResolvePrices(model string, promptTokens int64, tier string, at time.Time) (domain.ResolvedPrices, bool) {
	snap := s.priceSnapshot.Load()
	if snap == nil {
		return domain.ResolvedPrices{}, false
	}
	if mp := snap.models[model]; mp != nil {
		if mp.resolved != nil {
			return *mp.resolved, true
		}
		if s.tzLoc != nil {
			at = at.In(s.tzLoc)
		}
		return domain.ResolveEntryPrices(mp.entry, mp.variants, tier, promptTokens, at)
	}
	return domain.ResolvedPrices{}, false
}

// groupPrice 结算和预检共享同一快照查找：S2 组预计算、无覆盖时 S1 基底预计算，
// 否则返回两层原始规则。缺全局基底的组仍可自立价。每个入口只 Load 一次。
func (snap *priceSnapshot) groupPrice(groupID int64, model string) (cached *domain.ResolvedPrices, entry *domain.PriceEntry, variants []*domain.PriceVariant, ov *domain.GroupPriceOverride) {
	if snap == nil {
		return
	}
	if g := snap.overrides[groupID]; g != nil {
		if slot := g[model]; slot != nil {
			if slot.resolved != nil {
				return slot.resolved, nil, nil, nil
			}
			ov = slot.ov
		}
	}
	if mp := snap.models[model]; mp != nil {
		if ov == nil && mp.resolved != nil {
			return mp.resolved, nil, nil, nil
		}
		entry, variants = mp.entry, mp.variants
	}
	return
}

// ResolvePricesForGroup 售价面结算（组覆盖不影响成本面 ResolvePrices/ResolvedPricesByModel）。
func (s *Service) ResolvePricesForGroup(groupID int64, model string, promptTokens int64, tier string, at time.Time) (domain.ResolvedPrices, bool) {
	cached, entry, variants, ov := s.priceSnapshot.Load().groupPrice(groupID, model)
	if cached != nil {
		return *cached, true
	}
	if s.tzLoc != nil {
		at = at.In(s.tzLoc)
	}
	return domain.ResolveEntryPricesForGroup(entry, variants, ov, tier, promptTokens, at)
}

// PrecheckPricesForGroup 只返回可计价性；实际用量和结算时的快照仍由 ResolvePricesForGroup 决议。
func (s *Service) PrecheckPricesForGroup(groupID int64, model, tier string, at time.Time, format domain.RequestFormat) domain.PriceStatus {
	cached, entry, variants, ov := s.priceSnapshot.Load().groupPrice(groupID, model)
	if cached != nil {
		return cached.PriceStatus(format, true)
	}
	if s.tzLoc != nil {
		at = at.In(s.tzLoc)
	}
	return domain.PrecheckEntryPricesForGroup(entry, variants, ov, tier, at, format)
}

// ResolvedPricesByModel 编译道价格源：整张定价快照 → 模型→生效单价映射
// （routing compiler pricesFn 的装配面）。基底解析口径：tier 空、
// promptTokens=0、at 由调用方给定（经 tzLoc 归一，与 ResolvePrices 同纪律）；
// 缺价与溢出的模型都不进映射（compiler 侧 costKnown=false 落 Explore）。
// 快照未加载返回 nil（编译道按无价处理，不 panic）。
// 冷路径（compile lane 后台专用），O(模型数) 纯内存。
func (s *Service) ResolvedPricesByModel(at time.Time) map[string]domain.ResolvedPrices {
	snap := s.priceSnapshot.Load()
	if snap == nil {
		return nil
	}
	if s.tzLoc != nil {
		at = at.In(s.tzLoc)
	}
	out := make(map[string]domain.ResolvedPrices, len((*snap).entries))
	for model, entry := range (*snap).entries {
		if rp, ok := domain.ResolveEntryPrices(entry, (*snap).variants[model], "", 0, at); ok {
			out[model] = rp
		}
	}
	return out
}

// validation helpers
func (s *Service) UpsertPriceEntry(ctx context.Context, m *inputmodel.PriceEntryManual) (*domain.PriceEntry, error) {
	if m.Model == "" {
		return nil, fmt.Errorf("%w: model is required", ErrInvalidInput)
	}
	if !m.Mode.Valid() {
		return nil, fmt.Errorf("%w: invalid mode %q", ErrInvalidInput, m.Mode)
	}
	switch m.Mode {
	case domain.PriceModeToken:
		if m.InputPerM == nil || m.OutputPerM == nil {
			return nil, fmt.Errorf("%w: token mode requires input_per_m+output_per_m", ErrInvalidInput)
		}
	case domain.PriceModeCall:
		if m.PricePerCall == nil {
			return nil, fmt.Errorf("%w: call mode requires price_per_call", ErrInvalidInput)
		}
	case domain.PriceModeImage:
		if m.ImgInTokPerM == nil && m.ImgOutTokPerM == nil && m.PricePerImage == nil {
			return nil, fmt.Errorf("%w: image mode requires at least one image component", ErrInvalidInput)
		}
	}
	nonNeg := func(v *int64, name string) error {
		if v != nil && *v < 0 {
			return fmt.Errorf("%w: %s must be >=0", ErrInvalidInput, name)
		}
		return nil
	}
	for _, f := range []struct {
		name string
		v    *int64
	}{
		{"input_per_m", m.InputPerM}, {"output_per_m", m.OutputPerM}, {"cache_read_per_m", m.CacheReadPerM}, {"cache_write_per_m", m.CacheWritePerM},
		// 1h 缓存写价（spec 2026-12-01-cache-ttl-billing R2.5）：负值 = 400；nil 合法
		// （未发布 → 成本回退 5m 价），0 合法（显式免费）。
		{"cache_write_1h_per_m", m.CacheWrite1hPerM},
		{"price_per_call", m.PricePerCall}, {"img_in_tok_per_m", m.ImgInTokPerM}, {"img_out_tok_per_m", m.ImgOutTokPerM}, {"price_per_image", m.PricePerImage},
	} {
		if err := nonNeg(f.v, f.name); err != nil {
			return nil, err
		}
	}
	p, err := s.store.UpsertPriceEntryManual(ctx, m)
	if err != nil {
		return nil, err
	}
	s.reloadPricingAndNotifyCompiler(ctx)
	return p, nil
}

// DeletePriceEntry 删除手动价格条目；同一事务级联删除全部组对该模型的覆盖
// （spec §7.4：否则基底消失后补丁型覆盖残留 ⇒ 该组该模型 402 且写面无法清理）。
// 覆盖父行删除数记日志（级联语义见 docs/admin-api.md）。
func (s *Service) DeletePriceEntry(ctx context.Context, model string) error {
	var groupOverridesDeleted int64
	err := s.store.WithTx(ctx, func(tx repository.TxStore) error {
		if err := tx.DeletePriceVariantsByModel(ctx, model); err != nil {
			return err
		}
		if err := tx.DeletePriceEntryManual(ctx, model); err != nil {
			return err
		}
		n, err := tx.DeleteGroupPriceOverridesByModel(ctx, model)
		if err != nil {
			return err
		}
		groupOverridesDeleted = n
		return nil
	})
	if err != nil {
		return mapRepoErr(err)
	}
	s.log.Info("price entry deleted",
		logx.String("model", model), logx.Int64("group_overrides_deleted", groupOverridesDeleted))
	s.reloadPricingAndNotifyCompiler(ctx)
	return nil
}

func (s *Service) GetPriceEntry(ctx context.Context, model string) (*domain.PriceEntry, error) {
	pe, err := s.store.GetPriceEntry(ctx, model)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return pe, nil
}

func (s *Service) ListPriceEntries(ctx context.Context, q inputmodel.ListQuery, source *domain.PricingSource, mode *domain.PriceMode, provider *string, model string) ([]*domain.PriceEntry, int64, error) {
	if source != nil && !source.Valid() {
		return nil, 0, fmt.Errorf("%w: invalid source %q", ErrInvalidInput, *source)
	}
	if mode != nil && !mode.Valid() {
		return nil, 0, fmt.Errorf("%w: invalid mode %q", ErrInvalidInput, *mode)
	}
	if err := validateListQuery(q, listSortFields["price_entries"]); err != nil {
		return nil, 0, err
	}
	// sort=relevance 只在有搜索词时有意义（相关性阶梯的分母就是那个词）。这里只判
	// 「有没有词」，不算排序——阶梯的唯一实现在 repository（service 复制一份就是第
	// 二套打分）。
	if q.Sort == "relevance" && strings.TrimSpace(model) == "" {
		return nil, 0, fmt.Errorf("%w: sort=relevance requires a model filter", ErrInvalidInput)
	}
	return s.store.ListPriceEntries(ctx, q, source, mode, provider, model)
}

func (s *Service) ListPriceVariants(ctx context.Context, model string) ([]*domain.PriceVariant, error) {
	return s.store.ListPriceVariants(ctx, model)
}

// validatePriceRuleEffects 规则效果校验的**唯一实现**（全局价格变体与分组覆盖规则
// 共用）：至少一个效果（mult_bp 或 8 个 set_*）+ multiplier 万分数范围
// [0,100000]（= 正常值 [0,10]，溢出钳制在解析核另有防御，写面必须拒绝）。
// kind 只用于错误文案（"variant"/"rule"），不参与判定。
//
// 为什么共享：效果字段清单若分叉（新增一个 set_* 只加一边），写面会拒绝解析面
// 认可的值（或反之），属于静默契约漂移。条件字段清单同理（domain.IsUnconditionalRule）。
func validatePriceRuleEffects(kind string, rules []*domain.PriceVariant) error {
	for i, r := range rules {
		if r == nil {
			return fmt.Errorf("%w: %s %d is null", ErrInvalidInput, kind, i)
		}
		hasEffect := r.MultBP != nil || r.SetInputPerM != nil || r.SetOutputPerM != nil ||
			r.SetCacheReadPerM != nil || r.SetCacheCreationPerM != nil || r.SetPricePerCall != nil ||
			r.SetImgInTokPerM != nil || r.SetImgOutTokPerM != nil || r.SetPricePerImage != nil
		if !hasEffect {
			return fmt.Errorf("%w: %s seq %d requires at least one effect", ErrInvalidInput, kind, r.Seq)
		}
		if r.MultBP != nil && (*r.MultBP < 0 || *r.MultBP > 100000) {
			return fmt.Errorf("%w: %s seq %d multiplier must be in [0,10]", ErrInvalidInput, kind, r.Seq)
		}
	}
	return nil
}

func (s *Service) ReplacePriceVariants(ctx context.Context, model string, variants []*domain.PriceVariant) ([]*domain.PriceVariant, error) {
	if err := validatePriceRuleEffects("variant", variants); err != nil {
		return nil, err
	}
	// entry existence check? allow variants for non-existent model? For now allow but warn; service layer still writes.
	out, err := s.store.ReplacePriceVariants(ctx, model, variants)
	if err != nil {
		return nil, err
	}
	s.reloadPricingAndNotifyCompiler(ctx)
	return out, nil
}

// ServiceTierPolicy service_tier 转发策略：四个明确档位各取自己的 settings
// 键；TierAuto/未知档 → passthrough（proxy 侧对 auto 短路不查策略）。
func (s *Service) ServiceTierPolicy(tier billing.Tier) billing.TierPolicyMode {
	var key string
	switch tier {
	case billing.TierPriority:
		key = "service_tier_policy_priority"
	case billing.TierFlex:
		key = "service_tier_policy_flex"
	case billing.TierFast:
		key = "service_tier_policy_fast"
	case billing.TierUltrafast:
		key = "service_tier_policy_ultrafast"
	default:
		return billing.TierPolicyPassthrough
	}
	switch s.settingValue(key) {
	case "strip":
		return billing.TierPolicyStrip
	case "reject":
		return billing.TierPolicyReject
	default:
		return billing.TierPolicyPassthrough
	}
}

func (s *Service) PriceSourceURL() string { return s.settingValue("price_source_url") }
func (s *Service) PriceSyncCron() string  { return s.settingValue("price_sync_cron") }

// PriceModels 定价快照 membership（pricing.SyncWorker Preview 的 SnapshotReader
// 实现）：nil = 快照未加载（预览全量 ToAdd）；冷路径，O(模型数) 纯内存拷贝键集。
func (s *Service) PriceModels() map[string]struct{} {
	snap := s.priceSnapshot.Load()
	if snap == nil {
		return nil
	}
	out := make(map[string]struct{}, len((*snap).entries))
	for m := range (*snap).entries {
		out[m] = struct{}{}
	}
	return out
}
