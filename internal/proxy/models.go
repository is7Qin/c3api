// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"net/http"
	"strconv"
)

// HandleModels GET /v1/models：OpenAI 兼容模型列表（OpenAI SDK / codex 等
// 客户端用网关 key 拉取可用模型）。数据源 = 调度器内存快照（零 DB）：
// key → meta.GroupID → 组快照 routes → 模型去重排序（scheduler.GroupModels）。
// 端点冷面（非转发热路径）：鉴权通过即放行——不走计费/限流/并发门禁（只读
// 列表端点，OpenAI 语义——声明于注释）；不建新缓存/新快照。空组/无模型 →
// 空 data 数组（200 不 404）；**组资格不通过 → 403 group not entitled**（未
// 授予私有组 / 软删组键——与转发热路径同判，否则私有组模型清单会泄露）；
// 已授权但调度器快照缺失/未加载 → 404（对齐 Select 的 ErrGroupNotFound 语义
// ——鉴权与组资格都过了，只剩快照缺口）。403 不落 err_logs（本端点不调
// recordRejected——既有行为）。
func (p *Proxy) HandleModels(w http.ResponseWriter, r *http.Request) {
	groupID, models, fail := p.lookupGroupModels(r)
	if fail != nil {
		writeErr(w, fail)
		return
	}
	data := make([]modelInfo, 0, len(models))
	for _, m := range models {
		data = append(data, modelInfo{
			ID: m, Object: "model", Created: 0,
			OwnedBy: strconv.FormatInt(groupID, 10),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// lookupGroupModels 两个模型列表端点（`/v1/models` 与 `/v1beta/models*`）的共享
// 内核：鉴权快照 → **组资格**（`KeyMeta.GroupEntitled`）→ 组模型列表（调度器内存
// 快照，**零 DB 零上游**）。
//
// **不含错误写出**：两端的错误信封不同（OpenAI wire vs google envelope），失败返回
// 哨兵指针（`errInvalidKey` / `errGroupNotEntitled` / `errGroupNotFound`），调用方
// 各按自己的格式写出——只有数据源与判定顺序一处，信封各一份（`writeErr` /
// `writeGatewayTypeError`）。
// 失败语义与既有 `/v1/models` 逐字一致：鉴权失败 → 401；**组资格不通过 → 403
// group not entitled**（在 sched.GroupModels 之前判：与 guardPipeline 同一个
// `meta.GroupEntitled` bool，未授予私有组 / 软删组键都落这里——否则私有组模型
// 清单会泄露）；已授权但调度器快照缺失/未加载 → 404（对齐 Select 的
// ErrGroupNotFound）；空组 → 空列表（不是错误）。
func (p *Proxy) lookupGroupModels(r *http.Request) (groupID int64, models []string, fail *formatError) {
	meta, ok := p.auth.Authenticate(r)
	if !ok {
		return 0, nil, errInvalidKey
	}
	// 组资格在调度器快照之前判（软删组键的组资格是 false ⇒ 403，不再是 404）。
	if !meta.GroupEntitled {
		return 0, nil, errGroupNotEntitled
	}
	models, ok = p.sched.GroupModels(meta.GroupID)
	if !ok {
		return 0, nil, errGroupNotFound
	}
	return meta.GroupID, models, nil
}

// modelInfo OpenAI /v1/models 的 data[] 元素（OpenAI 标准 wire）：id = 模型
// 名；object = "model"（固定）；created = 0（无意义字段，OpenAI 客户端仅读
// id）；owned_by = 组 ID 字符串（组名不在快照/鉴权面，零改动取 gid——纯
// 展示字段，客户端不消费）。
type modelInfo struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}
