// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/is7qin/c3api/internal/codexproto"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/pkg/logx"
)

// CodexUsageProber codex 额度快照数据源（*sdkbridge.Codex 满足——组合根经
// OpsOptions.UsageSnap 构造注入；接口化供测试注入）。
type CodexUsageProber interface {
	GetUsageSnapshot(ctx context.Context, cred *domain.AccountCredential) (*domain.CodexUsageSnapshot, error)
}

// GetAccountsUsage 账号用量聚合（/api/admin/accounts/usage——统一 usage API 查询
// 面 spec 2026-08-18，ServerInterface）。参数解析与校验在 handler 层：
// account_ids 逗号分隔必填（非数字/空/去重后 >100 → 400）；窗口**两形态恰择一**
// （P3，spec §7.3）：from+to 绝对窗口，或 window 时长串相对窗口（服务端自持
// `h.now`：to = 整点向上取整、from = to − window）。两态都给 / 只给一端 / 都不给
// → 400 `window_ambiguous`；`window` 不是时长串（如 `7d`）→ 400 `window_invalid`。
// **本端点不再有"缺省 = 当天"**（那正是"两态都不给"的第三种形态，双路径按裁决
// 删除而非兼容；调用方必须显式说出它要哪一段）。响应 items 恒 = account_ids
// 去重后全量（无记录账号 gateway 全 0——前端免补零），顺序 = 去重后顺序。
//
// **窗口上限与覆盖率在 service 层判定**（domain.Admit，KindUsageAgg：raw cost
// 90d + usage_logs 覆盖率）——本 handler 只把线上形态解码成一对绝对时刻，
// 倒序（from 不早于 to）也由 Admit step 1 报 400（window_invalid），不再有第二
// 份形状校验（spec §4.5：全区间 GROUP BY 无 LIMIT 的真实成本洞在 service 补掉）。
func (h *AdminAPI) GetAccountsUsage(w http.ResponseWriter, r *http.Request, params GetAccountsUsageParams) {
	if _, err := resolveStatsZone(params.Timezone); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	ids, err := parseAccountIDs(params.AccountIds)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	from, to, err := httpface.ResolveStatsWindow(params.From, params.To, params.Window, h.now())
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	items, err := h.svc.AccountsGatewayUsage(r.Context(), ids, from, to)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	h.assembleUpstream(r.Context(), items)
	out := make([]AccountUsageItem, 0, len(items))
	for _, it := range items {
		out = append(out, toAPIAccountUsageItem(it))
	}
	httpface.WriteJSON(w, http.StatusOK, AccountsUsageResponse{Items: out})
}

// assembleUpstream upstream 栏装配（原 service.AccountsUsage 后半段
// 整体搬迁——行为逐分支一致）：逐账号凭据组装（svc.AccountUsageCredential：
// api-key/非 codex → nil cred → null 快照/null 标记；store 故障 → 已在
// service 侧 Warn + null/null）→ **冻结短路**（codex 账号 failed_at 置位 →
// 不打上游，按失效来源标 upstream_error：sdk → auth_expired；rule/空 → 不标；
// 见 svc.AccountUsageFrozen）→ **无额度面短路**（`cred.CredentialType.HasUsageFace()
// == false`：该类型没有上游额度端点 ⇒ 不打上游，标 upstream_error = unsupported；
// 分支序必须排在冻结之后——`auth_expired` 优先）→ codex 账号调
// prober（nil prober = 未装配 → null 快照，与旧 service nil-setter 降级一致）
// → **按类型**映射 upstream_error（`errors.As` 取 *codexproto.Error 的 Kind：
// ErrKindAuthExpired → auth_expired，ErrKindUpstream → upstream_unavailable；
// 未知错误 → Warn + null/null，不误标）。
//
// 为什么判类型而不判哨兵：本包不该认识实现方（internal/sdkbridge）的变量名——
// 那条 import 正是本单清掉的债。分类类型住中立叶子包 internal/codexproto，实现方
// 产出它、消费方认它，双方各不认识对方的包（与 P6-1 的 pricingresult.FetchError
// 同构）。
//
// 失败语义：单账号快照失败不整批失败（其余账号照常）；批内 errgroup 有界
// 并发（8——与适配层 usage 并发上限 8 对齐（sdkbridge.usageFetchConcurrency）：
// 上游并发仍由适配层恒保 ≤8，此处仅并行化编排的 DB 往返/调用分发）；结果按 ids
// 顺序（goroutine 按 index 写 items，保序）。
func (h *AdminAPI) assembleUpstream(ctx context.Context, items []domain.AccountUsage) {
	var g errgroup.Group
	g.SetLimit(8) // 批内并行度（与适配层 usage 并发上限 8 / sdkbridge.usageFetchConcurrency 语义对齐）
	for i := range items {
		g.Go(func() error {
			cred, err := h.svc.AccountUsageCredential(ctx, items[i].AccountID)
			if err != nil {
				return nil // store 故障（service 侧已 Warn）→ null/null，不误标
			}
			if cred == nil {
				return nil // 非 codex（api-key 无凭据）→ null 快照/null 标记
			}
			if h.usageSnap == nil {
				return nil // 未装配 → null 快照（旧 nil-setter 降级语义）
			}
			// 冻结：运行时失效（failed_at）账号不打上游额度端点。失效即从调度
			// 摘除，额度查询无意义；且拨号会反复触发 SDK 凭据刷新判死上报
			// （token revoked 循环 → C 无限增长）。upstream_error 按失效来源映射
			// （Q2）：SDK 判死 = 凭据失效（auth_expired，token 吊销场景展示不变）；
			// 规则引擎判死（凭据未必失效）→ 不标（避免误标"凭据失效"误导运维）。
			// 冻结态读失败（store 故障）→ 记 Warn 后按**未冻结**继续（fail-open：
			// 误标 auth_expired 比多打一次上游更糟；C 增长已由失效上报幂等守卫
			// 兜住，故此处 fail-open 安全）。
			frozen, source, ferr := h.svc.AccountUsageFrozen(ctx, items[i].AccountID)
			if ferr != nil && ctx.Err() == nil {
				h.log.Warn("accounts usage: frozen-state lookup failed", logx.Int64("account_id", items[i].AccountID), logx.Error(ferr))
			}
			if ferr == nil && frozen {
				// 按来源分流（判定序第 2 步，唯一实现在这里）：
				//   - ineligible ⇒ account_ineligible：「账号不满足资格」的正确处置是
				//     换号/调计划/人工恢复，不是重登；报成 auth_expired 会让操作者反复
				//     重登一个重登也不会恢复的账号；
				//   - sdk ⇒ auth_expired（既有 Q2 行为，凭据确实可能失效）；
				//   - rule / 空 ⇒ 不标（规则引擎判死，凭据未必失效）。
				switch source {
				case domain.FailureSourceIneligible:
					e := domain.UpstreamErrorAccountIneligible
					items[i].UpstreamError = &e
				case domain.FailureSourceSDK:
					e := domain.UpstreamErrorAuthExpired
					items[i].UpstreamError = &e
				}
				return nil
			}
			// 无上游额度面：额度端点（wham/usage）只在 Codex 后端面，其余面（siwc 平台面 /
			// bps 面 / 静态面）都没有对应端点 ⇒ 报 unsupported，**不打上游**。判据经
			// `cred.CredentialType.HasUsageFace()`（面列的投影，见 D4），本处**不**按
			// 类型字面量分支。
			//
			// 可达集的边界在这**之前**：没有可用凭据的账号（`api_key` / custom /
			// responses-special，无 ext 行）由 `AccountUsageCredential` 返回 `(nil,nil)`，
			// 更早的 `cred == nil` 分支直接给双 null —— 它们不会走到这里，也就不可能变成
			// unsupported。今天走到这里的是 siwc 与 bps（都有 ext 行且走 oauth 三列）。
			//
			// 必须排在冻结分支**之后**：冻结分支自己按 `failure_source` 映射（sdk ⇒
			// auth_expired；rule/空 ⇒ 不标，返回 null）。顺序倒过来会让"已判死的账号"
			// 一律退化成 unsupported，把上面那一叉（尤其是 rule/空 的"不标"）整个吃掉；
			// 两者是不同的运维事实，且旧行为（冻结优先 + 按来源映射）已有 Q2 用例钉住。
			if !cred.CredentialType.HasUsageFace() {
				e := domain.UpstreamErrorUnsupported
				items[i].UpstreamError = &e
				return nil
			}
			snap, err := h.usageSnap.GetUsageSnapshot(ctx, cred)
			// 分类判**类型**（errors.As），不判实现方的哨兵变量名——见函数头注释。
			var ce *codexproto.Error
			switch {
			case err == nil:
				items[i].Upstream = snap
			case errors.As(err, &ce) && ce.Kind == codexproto.ErrKindAuthExpired:
				e := domain.UpstreamErrorAuthExpired
				items[i].UpstreamError = &e
			case errors.As(err, &ce) && ce.Kind == codexproto.ErrKindUpstream:
				e := domain.UpstreamErrorUpstreamUnavailable
				items[i].UpstreamError = &e
			default:
				// 未知上游错误 → 不误标：null/null（ctx 取消为请求已死信号，
				// 不记 Warn）。
				if ctx.Err() == nil {
					h.log.Warn("accounts usage: account upstream lookup failed", logx.Int64("account_id", items[i].AccountID), logx.Error(err))
				}
			}
			return nil
		})
	}
	// 内部分支恒 nil（单账号失败只记标记）——Wait 仅作在途屏障。
	_ = g.Wait()
}

// parseAccountIDs 解析逗号分隔 account_ids（非数字 → 错误）；1-100 条校验 +
// 去重走 normalizeIDs 既有惯例（原始条数检查在前；重复 id 响应 item 唯一，
// 顺序 = 首次出现序）。
func parseAccountIDs(s string) ([]int64, error) {
	if s == "" {
		return nil, errors.New("account_ids is required")
	}
	parts := strings.Split(s, ",")
	ids := make([]int64, 0, len(parts))
	for _, p := range parts {
		id, err := strconv.ParseInt(strings.TrimSpace(p), 10, 64)
		if err != nil {
			return nil, errors.New("account_ids must be comma-separated integers")
		}
		ids = append(ids, id)
	}
	return normalizeIDs(ids)
}

// toAPIAccountUsageItem 领域 item → 契约类型（单位 → USD /1e9 展示换算——
// temp-balances 先例；upstream 快照/错误标记直透）。
func toAPIAccountUsageItem(it domain.AccountUsage) AccountUsageItem {
	item := AccountUsageItem{
		AccountId: it.AccountID,
		Gateway: UsageGatewayStats{
			RawCostUsd:  millisToUSD(it.Gateway.RawCost),
			CostUsd:     millisToUSD(it.Gateway.Cost),
			Requests:    it.Gateway.Requests,
			TotalTokens: it.Gateway.TotalTokens,
		},
	}
	if it.UpstreamError != nil {
		e := AccountUsageItemUpstreamError(*it.UpstreamError)
		item.UpstreamError = &e
	}
	item.Upstream = toAPICodexSnapshot(it.Upstream)
	return item
}

// toAPICodexSnapshot 领域快照 → 契约类型（逐字段拷贝——生成类型独立于 domain，
// 对齐 convert.go 全字段映射惯例；nil 透传）。
func toAPICodexSnapshot(s *domain.CodexUsageSnapshot) *CodexUsageSnapshot {
	if s == nil {
		return nil
	}
	out := &CodexUsageSnapshot{}
	if s.PlanType != "" {
		out.PlanType = &s.PlanType
	}
	if s.RateLimit != nil {
		out.RateLimit = &CodexRateLimit{UsedPercent: s.RateLimit.UsedPercent, ResetAt: s.RateLimit.ResetAt}
	}
	if s.Credits != nil {
		out.Credits = &CodexCredits{Balance: s.Credits.Balance}
	}
	if s.SpendControl != nil {
		out.SpendControl = &CodexSpendControl{
			Limit: s.SpendControl.Limit, Used: s.SpendControl.Used, Remaining: s.SpendControl.Remaining,
			UsedPercent: s.SpendControl.UsedPercent, RemainingPercent: s.SpendControl.RemainingPercent,
		}
	}
	return out
}
