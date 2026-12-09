// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/internal/service"
)

func decodeBody(r *http.Request, v any) ([]byte, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > 1<<20 {
		return nil, errors.New("request body too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return raw, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return raw, errors.New("unexpected trailing data after JSON body")
		}
		return raw, err
	}
	return raw, nil
}

func isTopLevelModelMappingNull(raw []byte) bool {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	v, ok := m["model_mapping"]
	if !ok {
		return false
	}
	return string(bytes.TrimSpace(v)) == "null"
}

func isBatchModelMappingNull(raw []byte) bool {
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(raw, &outer); err != nil {
		return false
	}
	fieldsRaw, ok := outer["fields"]
	if !ok {
		return false
	}
	if string(bytes.TrimSpace(fieldsRaw)) == "null" {
		return false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(fieldsRaw, &fields); err != nil {
		return false
	}
	v, ok := fields["model_mapping"]
	if !ok {
		return false
	}
	return string(bytes.TrimSpace(v)) == "null"
}

// formatsFromBody 契约格式数组 → 领域格式数组。
func formatsFromBody(in []TemplateCreateSupportedFormats) []domain.RequestFormat {
	out := make([]domain.RequestFormat, 0, len(in))
	for _, f := range in {
		out = append(out, domain.RequestFormat(f))
	}
	return out
}

// formatModelsFromBody 契约 map（格式 → 模型列表）→ 领域 map；nil 输入产出 nil。
func formatModelsFromBody(m *map[string][]string) map[domain.RequestFormat][]string {
	if m == nil {
		return nil
	}
	out := make(map[domain.RequestFormat][]string, len(*m))
	for k, v := range *m {
		out[domain.RequestFormat(k)] = v
	}
	return out
}

func apiModeToDomain(m ModelMappingEntryMode) domain.ModelMappingMode {
	switch m {
	case Explicit:
		return domain.ModelMappingModeExplicit
	case Implicit:
		return domain.ModelMappingModeImplicit
	default:
		return domain.ModelMappingModeInvalid
	}
}

func modelMappingFromBody(m *map[string]ModelMappingEntry) domain.ModelMapping {
	if m == nil {
		return nil
	}
	out := make(domain.ModelMapping, len(*m))
	for k, v := range *m {
		out[k] = domain.ModelMappingEntry{MappedModel: v.MappedModel, Mode: apiModeToDomain(v.Mode)}
	}
	return out
}

// PostTemplates 创建模板（ServerInterface）。
func (h *AdminAPI) PostTemplates(w http.ResponseWriter, r *http.Request) {
	var in TemplateCreate
	raw, err := decodeBody(r, &in)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if isTopLevelModelMappingNull(raw) {
		httpface.WriteErr(w, http.StatusBadRequest, "model_mapping must not be null")
		return
	}
	created, err := h.svc.CreateTemplate(r.Context(), &domain.Template{
		Name:    in.Name,
		BaseURL: httpface.Deref(in.BaseUrl),
		// 透传不做默认值兜底（兜底在 service 层，防直接调用绕过）
		CredentialType:   credential.Type(httpface.Deref(in.CredentialType)),
		SupportedFormats: formatsFromBody(in.SupportedFormats),
		Models:           httpface.Deref(in.Models),
		FormatModels:     formatModelsFromBody(in.FormatModels),
		ModelMapping:     modelMappingFromBody(in.ModelMapping),
	})
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPITemplate(created))
}

// GetTemplates 模板列表（分页/筛选/排序，ServerInterface）。
func (h *AdminAPI) GetTemplates(w http.ResponseWriter, r *http.Request, params GetTemplatesParams) {
	q := inputmodel.ListQuery{
		Limit:  httpface.ClampLimit(int(httpface.Deref(params.Limit))),
		Offset: int(httpface.Deref(params.Offset)),
		Name:   httpface.Deref(params.Name),
		Sort:   httpface.Deref(params.Sort),
		Order:  string(httpface.Deref(params.Order)),
	}
	rows, total, err := h.svc.ListTemplates(r.Context(), q)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	out := make([]Template, 0, len(rows))
	for _, t := range rows {
		out = append(out, toAPITemplate(t))
	}
	httpface.WriteJSON(w, http.StatusOK, TemplateListResponse{Total: total, Rows: out})
}

// GetTemplatesId 模板详情（ServerInterface）。
func (h *AdminAPI) GetTemplatesId(w http.ResponseWriter, r *http.Request, id int64) {
	tpl, err := h.svc.GetTemplate(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPITemplate(tpl))
}

// PutTemplatesId 全量更新模板（ServerInterface）。
func (h *AdminAPI) PutTemplatesId(w http.ResponseWriter, r *http.Request, id int64) {
	var in TemplateCreate
	raw, err := decodeBody(r, &in)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if isTopLevelModelMappingNull(raw) {
		httpface.WriteErr(w, http.StatusBadRequest, "model_mapping must not be null")
		return
	}
	tpl := &domain.Template{
		Name:    in.Name,
		BaseURL: httpface.Deref(in.BaseUrl),
		// 透传不做默认值兜底（兜底在 service 层）
		CredentialType:   credential.Type(httpface.Deref(in.CredentialType)),
		SupportedFormats: formatsFromBody(in.SupportedFormats),
		Models:           httpface.Deref(in.Models),
		FormatModels:     formatModelsFromBody(in.FormatModels),
		ModelMapping:     modelMappingFromBody(in.ModelMapping),
	}
	tpl.ID = id
	updated, err := h.svc.UpdateTemplate(r.Context(), tpl)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, toAPITemplate(updated))
}

// DeleteTemplatesId 删除模板（ServerInterface）。
func (h *AdminAPI) DeleteTemplatesId(w http.ResponseWriter, r *http.Request, id int64) {
	if err := h.svc.DeleteTemplate(r.Context(), id); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, DeletedResponse{Deleted: true})
}

// PostTemplatesBatchDelete 批量删除模板（事务，全成或全败，ServerInterface）。
func (h *AdminAPI) PostTemplatesBatchDelete(w http.ResponseWriter, r *http.Request) {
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
	if err := h.svc.DeleteTemplatesBatch(r.Context(), ids); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, BatchDeleteResponse{Deleted: len(ids)})
}

// PostTemplatesBatchUpdate 批量更新模板（fields 任意子集，ServerInterface）。
func (h *AdminAPI) PostTemplatesBatchUpdate(w http.ResponseWriter, r *http.Request) {
	var in BatchUpdateTemplatesBody
	raw, err := decodeBody(r, &in)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if isBatchModelMappingNull(raw) {
		httpface.WriteErr(w, http.StatusBadRequest, "model_mapping must not be null")
		return
	}
	ids, err := normalizeIDs(in.Ids)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, err := templatePatchFromBody(&in.Fields)
	if err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.svc.UpdateTemplatesBatch(r.Context(), ids, p); err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, BatchUpdateResponse{Updated: len(ids)})
}

// templatePatchFromBody 生成类型 fields → repo patch（nil 字段 = 不更新）。
// 空 fields（无任何字段）视为非法输入。
func templatePatchFromBody(f *TemplatePatch) (inputmodel.TemplatePatch, error) {
	var mm *domain.ModelMapping
	if f.ModelMapping != nil {
		m := modelMappingFromBody(f.ModelMapping)
		mm = &m
	}
	p := inputmodel.TemplatePatch{
		Name:         f.Name,
		BaseURL:      f.BaseUrl,
		Models:       f.Models,
		ModelMapping: mm,
	}
	if f.FormatModels != nil {
		m := formatModelsFromBody(f.FormatModels)
		p.FormatModels = &m
	}
	if f.SupportedFormats != nil {
		fmts := make([]domain.RequestFormat, 0, len(*f.SupportedFormats))
		for _, sf := range *f.SupportedFormats {
			fmts = append(fmts, domain.RequestFormat(sf))
		}
		p.SupportedFormats = &fmts
	}
	if p.Name == nil && p.BaseURL == nil && p.SupportedFormats == nil &&
		p.Models == nil && p.FormatModels == nil && p.ModelMapping == nil {
		return inputmodel.TemplatePatch{}, errors.New("fields must contain at least one field")
	}
	return p, nil
}

// PostTemplatesUpstreamModels 预览上游模型目录（现填 base_url + key，ServerInterface）。
// 只读：不落库、不需要模板存在；key 只在本次请求体内出现（不进日志/错误文本/响应）。
func (h *AdminAPI) PostTemplatesUpstreamModels(w http.ResponseWriter, r *http.Request) {
	var in UpstreamModelsPreviewBody
	if _, err := decodeBody(r, &in); err != nil {
		httpface.WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	out, err := h.svc.FetchUpstreamModelsPreview(r.Context(), service.UpstreamModelsPreviewInput{
		BaseURL: in.BaseUrl,
		APIKey:  in.ApiKey,
	})
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, upstreamModelsResponse(out))
}

// PostTemplatesIdUpstreamModels 用该模板下已保存的账号密钥拉取上游模型目录
// （ServerInterface）。只读：不落库、不选号、不推进任何代际。
func (h *AdminAPI) PostTemplatesIdUpstreamModels(w http.ResponseWriter, r *http.Request, id int64) {
	out, err := h.svc.FetchTemplateUpstreamModels(r.Context(), id)
	if err != nil {
		httpface.WriteServiceErr(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, upstreamModelsResponse(out))
}

// upstreamModelsResponse 领域结论 → 线缆响应（count 是 len(models)，与 models 同源，
// 不让调用方自己数）。
func upstreamModelsResponse(out domain.UpstreamModels) UpstreamModelsResponse {
	models := out.Models
	if models == nil {
		models = []string{}
	}
	return UpstreamModelsResponse{
		Models:    models,
		Endpoint:  out.Endpoint,
		Count:     len(models),
		Truncated: out.Truncated,
	}
}
