// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// account_conditions.go 是 GET /accounts/{id}/conditions 的 HTTP 面
// （spec probe-conditions §4.2/§5.3）。
//
// 两个数据源在同一个响应里出现，契约明示了这一点：
//   - items  = `account_conditions` 的**批末快照**（worker 批末或规则事件驱动刷新）；
//   - labels = 由 `probe_rule_state` **现算**的派生标签。
//
// 因此两者允许在 ≤1 个探测 interval 窗口内不一致。handler 不做任何合并/对齐
// ——那会造出一个既不是快照也不是现算的第三份真值。
//
// 越域与不存在都是 404：作用域判断在 service 的账号读面（account_conditions 没有
// owner 列，`ListAccountConditions` 对越域返回空列表，与「从未观测」同形，不能
// 当越域判据）。条件读不出来（DB 故障）⇒ 500，**绝不**返回空列表伪装「没有条件」。

import (
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// GetAccountsIdConditions 读账号级探测条件投影。
func (h *AdminAPI) GetAccountsIdConditions(w http.ResponseWriter, r *http.Request, id int64) {
	view, err := h.svc.GetAccountConditions(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	items := make([]AccountCondition, 0, len(view.Items))
	for _, cond := range view.Items {
		items = append(items, accountConditionView(cond))
	}
	labels := view.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	httpface.WriteJSON(w, http.StatusOK, AccountConditionsResponse{Items: items, Labels: labels})
}

// accountConditionView 把一行条件投影成契约对象。
//
// type/status 都是枚举的字符串别名：值域由 domain 常量（+ DB CHECK）定义，这里只
// 做类型转换，不做值判断。status 的未知值归一成 unknown（三态里唯一安全的默认：
// 把未知压成 false 会把一批账号报成坏的，压成 true 是谎报健康）。
func accountConditionView(cond domain.AccountCondition) AccountCondition {
	return AccountCondition{
		AccountId:          cond.AccountID,
		Type:               AccountConditionType(cond.Type),
		Status:             probeConditionStatusView(cond.Status),
		Reason:             cond.Reason,
		ObservedAt:         cond.ObservedAt,
		LastTransitionAt:   cond.LastTransitionAt,
		ObservedGeneration: cond.ObservedGeneration,
	}
}

// probeConditionStatusView 把三态投影成契约枚举，未知/空值归一成 unknown。
//
// 判据取 domain.ProbeConditionStatusValid（词表唯一来源）：新增三态成员时这里
// 不需要改，域校验通过就原样透传。
func probeConditionStatusView(status string) ProbeConditionStatus {
	if !domain.ProbeConditionStatusValid(status) {
		return ProbeConditionStatusUnknown
	}
	return ProbeConditionStatus(status)
}
