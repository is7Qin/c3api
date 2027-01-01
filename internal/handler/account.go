// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/oapi-codegen/nullable"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/inputmodel"
)

// 导入/登录的 *int64 无法区分缺席和显式 null。用与生成类型相同的键匹配规则
// 只判两键是否同传；值仍由严格解码和 service 的统一绑定判据处理。
func decodeAccountProxyBody(r *http.Request, dst any, batch bool) error {
	raw, err := httpface.DecodeRaw(r)
	if err != nil {
		return err
	}
	if err := httpface.Decode(r, dst); err != nil {
		return err
	}
	type proxyKeys struct {
		ID  json.RawMessage `json:"proxy_id"`
		IDs json.RawMessage `json:"proxy_ids"`
	}
	var body struct {
		proxyKeys
		Fields proxyKeys `json:"fields"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return err
	}
	keys := body.proxyKeys
	if batch {
		keys = body.Fields
	}
	if keys.ID != nil && keys.IDs != nil {
		return errors.New("proxy_id and proxy_ids are mutually exclusive")
	}
	return nil
}

// PostAccounts 创建账号（ServerInterface）。创建体是唯一字段模型的别名
// （AccountCreate = AccountConfigPatch + required[name,template_id]），直接复用
// 同一个三态转换；Name/TemplateID 必填由 service 收口判定。
func (h *AdminAPI) PostAccounts(w http.ResponseWriter, r *http.Request) {
	var in AccountConfigPatch
	if err := decodeAccountProxyBody(r, &in, false); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	p, err := accountConfigFromBody(r.Context(), &in)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := h.svc.CreateAccount(r.Context(), p)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIAccount(domain.AccountScopeFrom(r.Context()), created))
}

// GetAccounts 账号列表（分页/筛选/排序，含运行时视图，ServerInterface）。
//
// group_id 是**三态**（spec 2026-11-17 §1.1）：生成物里它是 `*AccountGroupId`
// （= *int64 别名），故 `params.GroupId` 直接落成 repository 的 `AccountGroupID`
// ——**不得**用「0 = 不过滤」的旧先例读它（`group_id=0` 是「只看未分组」）。
// 负数校验在 service（ErrInvalidInput → 400）。
func (h *AdminAPI) GetAccounts(w http.ResponseWriter, r *http.Request, params GetAccountsParams) {
	q := inputmodel.ListQuery{
		Limit:          httpface.ClampLimit(int(httpface.Deref(params.Limit))),
		Offset:         int(httpface.Deref(params.Offset)),
		Name:           httpface.Deref(params.Name),
		Sort:           httpface.Deref(params.Sort),
		Order:          string(httpface.Deref(params.Order)),
		TemplateID:     httpface.Deref(params.TemplateId),
		Enabled:        params.Enabled,
		AccountGroupID: params.GroupId,
	}
	rows, total, err := h.svc.ListAccountViews(r.Context(), q)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]AccountView, 0, len(rows))
	scope := domain.AccountScopeFrom(r.Context())
	snap := h.inflight(r.Context())
	status := h.svc.GetAccountInflight(r.Context(), rows, snap)
	for _, v := range rows {
		out = append(out, toAPIAccountView(scope, v))
	}
	// 本页补读可能耗尽原观测的剩余有效期；只撤下本页并发，不重读或续期。
	if status != domain.InflightUnavailable && !snap.FreshAt(h.now()) {
		status = domain.InflightUnavailable
		for i := range out {
			out[i].Concurrency = nil
		}
	}
	httpface.WriteJSON(w, http.StatusOK, AccountListResponse{Total: total, Rows: out, InflightStatus: InflightStatus(status)})
}

// GetAccountsId 账号详情（ServerInterface）。
//
// health 是**运行时投影**（调度器健康视图），领域对象不持有它——单独取一次
// 再贴上（spec 2026-11-14 §3.3）：详情与列表因此同源，不出现「列表显示冷却中、
// 详情显示无记录」的割裂。
func (h *AdminAPI) GetAccountsId(w http.ResponseWriter, r *http.Request, id int64) {
	acc, err := h.svc.GetAccount(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := toAPIAccount(domain.AccountScopeFrom(r.Context()), acc)
	if acc.DeletedAt != nil {
		out.UpstreamKey = nil // 历史详情省略编辑字段，而非回显一个可写的空串。
	}
	out.Health = toAPIAccountHealth(h.svc.GetAccountHealth(id))
	httpface.WriteJSON(w, http.StatusOK, out)
}

// GetAccountsIdGroups 账号的全部分组 id（编辑回显；账号缺 id → 404，
// ServerInterface）。
func (h *AdminAPI) GetAccountsIdGroups(w http.ResponseWriter, r *http.Request, id int64) {
	ids, err := h.svc.GetAccountGroups(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, AccountGroupsResponse{GroupIds: ids})
}

// PatchAccountsId 账号配置的部分更新（ServerInterface）。三态见
// accountPatchFromBody；If-Match 可选（缺席 = 不做前置条件检查），陈旧 → 412，
// 语法非法 → 400。
func (h *AdminAPI) PatchAccountsId(w http.ResponseWriter, r *http.Request, id int64, params PatchAccountsIdParams) {
	var in AccountConfigPatch
	if err := decodeAccountProxyBody(r, &in, false); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	p, err := accountPatchFromBody(r.Context(), &in)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	expected, err := parseIfMatch(params.IfMatch)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	acc, err := h.svc.PatchAccount(r.Context(), id, p, expected)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIAccount(domain.AccountScopeFrom(r.Context()), acc))
}

// parseIfMatch 解析 If-Match 前置条件：nil = 缺席（不做前置条件检查）。接受裸
// 整数或一对双引号包裹（`"12"`）；拒绝 W/ 弱校验、多值（逗号）、`*` 与非整数。
func parseIfMatch(raw *string) (*int64, error) {
	if raw == nil {
		return nil, nil
	}
	v := strings.TrimSpace(*raw)
	if strings.HasPrefix(v, `"`) && strings.HasSuffix(v, `"`) && len(v) >= 2 {
		v = v[1 : len(v)-1]
	}
	if v == "" || v == "*" || strings.HasPrefix(v, "W/") || strings.Contains(v, ",") {
		return nil, fmt.Errorf("invalid If-Match %q", *raw)
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid If-Match %q", *raw)
	}
	return &n, nil
}

// DeleteAccountsId 删除账号（ServerInterface）。
func (h *AdminAPI) DeleteAccountsId(w http.ResponseWriter, r *http.Request, id int64) {
	if err := h.svc.DeleteAccount(r.Context(), id); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, DeletedResponse{Deleted: true})
}

// PostAccountsBatchDelete 批量删除账号（事务，全成或全败；删除后调度快照
// 失效由 service invalidate 完成，ServerInterface）。
func (h *AdminAPI) PostAccountsBatchDelete(w http.ResponseWriter, r *http.Request) {
	var in BatchDeleteBody
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	ids, err := normalizeIDs(in.Ids)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.svc.DeleteAccountsBatch(r.Context(), ids); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, BatchDeleteResponse{Deleted: len(ids)})
}

// PostAccountsBatchUpdate 批量更新账号（fields 任意子集；更新后调度快照
// 失效由 service invalidate 完成，ServerInterface）。响应携带每账号的新配置
// 代际。
func (h *AdminAPI) PostAccountsBatchUpdate(w http.ResponseWriter, r *http.Request) {
	var in BatchUpdateAccountsBody
	if err := decodeAccountProxyBody(r, &in, true); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	ids, err := normalizeIDs(in.Ids)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := accountPatchFromBody(r.Context(), &in.Fields)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	revs, err := h.svc.UpdateAccountsBatch(r.Context(), ids, p)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	items := make([]AccountRevision, 0, len(revs))
	for _, rev := range revs {
		items = append(items, AccountRevision{AccountId: rev.AccountID, LifecycleRevision: rev.LifecycleRevision})
	}
	httpface.WriteJSON(w, http.StatusOK, AccountBatchUpdateResponse{Updated: len(revs), Items: items})
}

// PostAccountsIdRecover 失效恢复（fenced CAS）：清失效三字段 + revision +1 →
// 新代际置 PROBING；stale → 409（ServerInterface）。
func (h *AdminAPI) PostAccountsIdRecover(w http.ResponseWriter, r *http.Request, id int64) {
	var in AccountRecoverBody
	if err := httpface.Decode(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	acc, err := h.svc.RecoverAccount(r.Context(), id, in.ExpectedRevision)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIAccount(domain.AccountScopeFrom(r.Context()), acc))
}

// 创建/导入/登录时 null 与缺席同义，但供应商面必须先判原始键是否在场（含 null）。
func creationSupplierUserID(ctx context.Context, field nullable.Nullable[int64]) (*int64, error) {
	if field.IsSpecified() && domain.AccountScopeFrom(ctx).Set {
		return nil, errors.New("supplier_user_id is not writable on the supplier surface")
	}
	if field.IsNull() {
		return nil, nil
	}
	return nullableInt64(field, "supplier_user_id")
}

func accountPatchFromBody(ctx context.Context, f *AccountConfigPatch) (inputmodel.AccountPatch, error) {
	p, err := accountConfigFromBody(ctx, f)
	if err == nil && f.SupplierUserId.IsNull() {
		p.SupplierUserID = new(int64) // 只有补丁用 &0 表示显式解绑。
	}
	return p, err
}

// accountConfigFromBody 生成类型补丁 → repo 补丁：唯一的**线格式投影**
// （tri-state → 内部编码），只做类型转换不做语义判定（字段 bounds/域名语法/
// group 元素规则的唯一权威是 service.validateAccountPatch）。
//
// 按字段类分派（nullable.Nullable[T] 的 IsSpecified/IsNull/MustGet）：
//   - 不可空标量（name/template_id/upstream_key/max_concurrency/enabled/
//     upstream_cost_multiplier）：缺席 → nil（不变）；显式 null → 400（具名字段
//     错误）；有值 → &v（倍率走 normalToMult 换算为 basis points）。
//   - 可空标量（base_url/cache_domain）：缺席 → nil（不变）；显式 null → &""
//     （repo 层"清空"编码：落 NULL）；"" → 400；非空 → &v。
//   - group_ids：原样透传（nil = 不变，[] = 清空，列表 = 替换）。
func accountConfigFromBody(ctx context.Context, f *AccountConfigPatch) (inputmodel.AccountPatch, error) {
	var p inputmodel.AccountPatch
	owner, err := creationSupplierUserID(ctx, f.SupplierUserId)
	if err != nil {
		return p, err
	}
	p.SupplierUserID = owner
	if v, err := requiredScalar(f.Name, "name"); err != nil {
		return p, err
	} else {
		p.Name = v
	}
	if v, err := requiredScalar(f.TemplateId, "template_id"); err != nil {
		return p, err
	} else {
		p.TemplateID = v
	}
	if v, err := requiredScalar(f.UpstreamKey, "upstream_key"); err != nil {
		return p, err
	} else {
		p.UpstreamKey = v
	}
	if v, err := requiredScalar(f.MaxConcurrency, "max_concurrency"); err != nil {
		return p, err
	} else {
		p.MaxConcurrency = v
	}
	if v, err := requiredScalar(f.Enabled, "enabled"); err != nil {
		return p, err
	} else {
		p.Enabled = v
	}
	if f.UpstreamCostMultiplier.IsSpecified() {
		if f.UpstreamCostMultiplier.IsNull() {
			return p, errors.New("upstream_cost_multiplier must not be null")
		}
		bp, err := normalToMult(f.UpstreamCostMultiplier.MustGet())
		if err != nil {
			return p, err
		}
		p.UpstreamCostMultiplierBp = &bp
	}
	if v, err := nullableScalar(f.BaseUrl, "base_url"); err != nil {
		return p, err
	} else {
		p.BaseURL = v
	}
	if v, err := nullableScalar(f.CacheDomain, "cache_domain"); err != nil {
		return p, err
	} else {
		p.CacheDomain = v
	}
	p.GroupIDs = f.GroupIds
	// 两种写法都允许供应商使用。保留标量意图（null → &0），数组仅 [] 表示清空。
	p.ProxyID, err = nullableInt64(f.ProxyId, "proxy_id")
	if err != nil {
		return p, err
	}
	p.ProxyIDs, err = requiredScalar(f.ProxyIds, "proxy_ids")
	return p, err
}

// nullableInt64 归属与旧代理标量的三态投影：缺席 → nil；显式 null → &0（清空）；
// 正值 → &v；非正值 → 400。
func nullableInt64(f interface {
	IsSpecified() bool
	IsNull() bool
	MustGet() int64
}, field string) (*int64, error) {
	if !f.IsSpecified() {
		return nil, nil
	}
	if f.IsNull() {
		zero := int64(0)
		return &zero, nil
	}
	v := f.MustGet()
	if v <= 0 {
		return nil, fmt.Errorf("%s must be positive (use null to clear)", field)
	}
	return &v, nil
}

// requiredScalar 不可空标量的三态投影：缺席 → nil；显式 null → 400；有值 → &v。
func requiredScalar[T any](f interface {
	IsSpecified() bool
	IsNull() bool
	MustGet() T
}, field string) (*T, error) {
	if !f.IsSpecified() {
		return nil, nil
	}
	if f.IsNull() {
		return nil, fmt.Errorf("%s must not be null", field)
	}
	v := f.MustGet()
	return &v, nil
}

// nullableScalar 可空标量的三态投影：缺席 → nil；显式 null → &""（repo 清空
// 编码）；"" → 400；非空 → &v。
func nullableScalar(f interface {
	IsSpecified() bool
	IsNull() bool
	MustGet() string
}, field string) (*string, error) {
	if !f.IsSpecified() {
		return nil, nil
	}
	if f.IsNull() {
		empty := ""
		return &empty, nil
	}
	v := f.MustGet()
	if v == "" {
		return nil, fmt.Errorf("%s must not be empty", field)
	}
	return &v, nil
}
