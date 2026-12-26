// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"context"
	"fmt"
	"net/http"

	"github.com/oapi-codegen/nullable"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
)

// —— codex 凭据批量导入（batch-import-codex-oauth / batch-import-codex-pat；
// 契约层——结构校验（items ≤100 原始条数 / template_id 必填 → 400）+ 响应组装；
// 行级校验/落库在 service 共享核心） ——

// PostAccountsBatchImportCodexOauth 批量导入 codex-oauth 凭据（ServerInterface）。
// 结构错误（items 空/超 100、template_id 缺）→ 400；行级失败归 failed（HTTP 恒
// 200——行级语义，全部失败也 200）。
func (h *AdminAPI) PostAccountsBatchImportCodexOauth(w http.ResponseWriter, r *http.Request) {
	var in CodexOAuthImportBody
	if err := decodeAccountProxyBody(r, &in, false); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if len(in.Items) == 0 || len(in.Items) > 100 {
		httpface.WriteErr(w, http.StatusBadRequest, "items must contain 1-100 entries")
		return
	}
	codexCfg, err := codexImportConfigFromBody(r.Context(), in.Enabled, in.CacheDomain, in.UpstreamCostMultiplier, in.ProxyId, in.ProxyIds, in.SupplierUserId)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	items := make([]domain.CodexOAuthImportItem, len(in.Items))
	for i, it := range in.Items {
		accountID := it.CodexAccountId
		if accountID == "" {
			// account id 缺省补全：离线解 JWT claims（派生策略唯一实现在
			// codex_account_id.go 的 deriveAccountID；空 token 由纯函数短路返回空，
			// 故此处不必前置判空。仍空 → service 行级必填校验照常 failed）。
			accountID = h.deriveAccountID(r.Context(), credential.TypeCodexOAuth, it.CodexOauthToken, "")
		}
		items[i] = domain.CodexOAuthImportItem{
			CodexEmail:             it.CodexEmail,
			CodexAccountID:         accountID,
			CodexOAuthToken:        it.CodexOauthToken,
			CodexOAuthRefreshToken: it.CodexOauthRefreshToken,
			CodexOAuthExpiresAt:    it.CodexOauthExpiresAt,
			MaxConcurrency:         it.MaxConcurrency,
		}
	}
	res, err := h.svc.ImportCodexOAuthAccounts(r.Context(), items, &in.TemplateId, in.GroupId, codexCfg)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIImportResult(res))
}

// PostAccountsBatchImportCodexPat 批量导入 codex-pat 凭据（ServerInterface；
// 结构校验与响应组装同 oauth 端点）。
func (h *AdminAPI) PostAccountsBatchImportCodexPat(w http.ResponseWriter, r *http.Request) {
	var in CodexPATImportBody
	if err := decodeAccountProxyBody(r, &in, false); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if len(in.Items) == 0 || len(in.Items) > 100 {
		httpface.WriteErr(w, http.StatusBadRequest, "items must contain 1-100 entries")
		return
	}
	codexCfg, err := codexImportConfigFromBody(r.Context(), in.Enabled, in.CacheDomain, in.UpstreamCostMultiplier, in.ProxyId, in.ProxyIds, in.SupplierUserId)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	items := make([]domain.CodexPATImportItem, len(in.Items))
	for i, it := range in.Items {
		accountID := it.CodexAccountId
		if accountID == "" {
			// account id 缺省补全：在线 whoami（同一个 deriveAccountID；resolver 未装配 /
			// 空 key → 留空，不阻塞导入）。失败/仍空 → service 行级必填校验照常 failed）。
			accountID = h.deriveAccountID(r.Context(), credential.TypeCodexPAT, "", it.CodexPatKey)
		}
		items[i] = domain.CodexPATImportItem{
			CodexEmail:     it.CodexEmail,
			CodexAccountID: accountID,
			CodexPATKey:    it.CodexPatKey,
			MaxConcurrency: it.MaxConcurrency,
		}
	}
	res, err := h.svc.ImportCodexPATAccounts(r.Context(), items, &in.TemplateId, in.GroupId, codexCfg)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPIImportResult(res))
}

func codexBindingFromBody(ctx context.Context, proxyID *int64, proxyIDs AccountProxyIDsInput, supplier nullable.Nullable[int64]) (domain.CodexImportConfig, error) {
	owner, err := creationSupplierUserID(ctx, supplier)
	if err != nil {
		return domain.CodexImportConfig{}, err
	}
	ids, err := requiredScalar(proxyIDs, "proxy_ids")
	return domain.CodexImportConfig{ProxyID: proxyID, ProxyIDs: ids, SupplierUserID: owner}, err
}

// body 级配置先于逐行补全（PAT whoami）校验，归属与普通创建同一投影。
func codexImportConfigFromBody(ctx context.Context, enabled *bool, cacheDomain *string, mult *float64, proxyID *int64, proxyIDs AccountProxyIDsInput, supplier nullable.Nullable[int64]) (domain.CodexImportConfig, error) {
	cfg, err := codexBindingFromBody(ctx, proxyID, proxyIDs, supplier)
	if err != nil {
		return cfg, err
	}
	cfg.Enabled, cfg.CacheDomain = enabled, cacheDomain
	if mult != nil {
		bp, err := normalToMult(*mult)
		if err != nil {
			return cfg, fmt.Errorf("upstream_cost_multiplier: %w", err)
		}
		cfg.UpstreamCostMultiplierBp = &bp
	}
	if _, err := domain.RequestedProxyIDs(cfg.ProxyID, cfg.ProxyIDs); err != nil {
		return cfg, service.ErrInvalidInput
	}
	return cfg, nil
}

// toAPIImportResult 领域结果 → 契约类型（行级 failed 直透 index/error）。
func toAPIImportResult(res *domain.ImportResult) ImportResult {
	out := ImportResult{Imported: res.Imported, Updated: res.Updated}
	out.Failed = make([]ImportFailedItem, 0, len(res.Failed))
	for _, f := range res.Failed {
		out.Failed = append(out.Failed, ImportFailedItem{Index: f.Index, Error: f.Error})
	}
	return out
}
