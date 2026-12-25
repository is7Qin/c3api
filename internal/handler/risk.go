// SPDX-License-Identifier: AGPL-3.0-or-later

package handler

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// RiskControl is the admin port only; the worker and billing view stay outside HTTP.
type RiskControl interface {
	Policy(context.Context) (domain.RiskPolicy, error)
	SavePolicy(context.Context, domain.RiskPolicy) error
	Search(context.Context, domain.RiskFilter) (domain.RiskPage, error)
	Release(context.Context, string) error
}

// Never reflect decoder, store or wrapped errors: even a malformed field may contain a session ID.
func riskError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrRiskInvalid):
		httpface.WriteErr(w, http.StatusBadRequest, domain.ErrRiskInvalid.Error())
	case errors.Is(err, domain.ErrRiskConflict):
		httpface.WriteErr(w, http.StatusConflict, domain.ErrRiskConflict.Error())
	default:
		httpface.WriteErr(w, http.StatusServiceUnavailable, domain.ErrRiskUnavailable.Error())
	}
}

func (h *AdminAPI) GetRiskPolicy(w http.ResponseWriter, r *http.Request) {
	if h.ops.Risk == nil {
		riskError(w, domain.ErrRiskUnavailable)
		return
	}
	p, err := h.ops.Risk.Policy(r.Context())
	if err != nil {
		riskError(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, p)
}

// Reject duplicate/unknown fields and invalid UTF-8. The domain uses zero as
// "omitted"; an explicit null, empty string or zero must not widen a search.
// Remaining seconds are the only bounds where zero has a distinct meaning.
func decodeRiskBody(r *http.Request, dst any) bool {
	body, err := httpface.DecodeRaw(r)
	if err != nil || json.Unmarshal(body, dst, json.RejectUnknownMembers(true)) != nil {
		return false
	}
	var fields map[string]any
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		return false
	}
	for key, v := range fields {
		if v == nil || v == "" || (v == float64(0) && key != "min_remaining_seconds" && key != "max_remaining_seconds") {
			return false
		}
	}
	return true
}

func (h *AdminAPI) PutRiskPolicy(w http.ResponseWriter, r *http.Request) {
	var in RiskPolicy
	if !decodeRiskBody(r, &in) {
		riskError(w, domain.ErrRiskInvalid)
		return
	}
	if h.ops.Risk == nil {
		riskError(w, domain.ErrRiskUnavailable)
		return
	}
	p := domain.RiskPolicy{Mode: string(in.Mode), TTLHours: in.TtlHours, Capacity: in.Capacity}
	if err := h.ops.Risk.SavePolicy(r.Context(), p); err != nil {
		riskError(w, err)
		return
	}
	httpface.WriteJSON(w, http.StatusOK, p)
}

func (h *AdminAPI) SearchRiskSessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var in RiskFilter
	if r.URL.RawQuery != "" || !decodeRiskBody(r, &in) {
		riskError(w, domain.ErrRiskInvalid)
		return
	}
	for _, bound := range []*time.Time{in.FirstFrom, in.FirstTo, in.LastFrom, in.LastTo, in.ExpiresFrom, in.ExpiresTo} {
		if bound != nil && bound.IsZero() {
			riskError(w, domain.ErrRiskInvalid)
			return
		}
	}
	if h.ops.Risk == nil {
		riskError(w, domain.ErrRiskUnavailable)
		return
	}
	page, err := h.ops.Risk.Search(r.Context(), domain.RiskFilter{
		UserID: httpface.Deref(in.UserId), KeyID: httpface.Deref(in.KeyId),
		GroupID: httpface.Deref(in.GroupId), AccountID: httpface.Deref(in.AccountId),
		Session: httpface.Deref(in.SessionId), Source: string(httpface.Deref(in.Source)), Model: httpface.Deref(in.Model),
		Type: string(httpface.Deref(in.Type)), Mode: string(httpface.Deref(in.Mode)),
		MinCount: httpface.Deref(in.MinCount), MaxCount: httpface.Deref(in.MaxCount),
		FirstFrom: httpface.Deref(in.FirstFrom), FirstTo: httpface.Deref(in.FirstTo),
		LastFrom: httpface.Deref(in.LastFrom), LastTo: httpface.Deref(in.LastTo),
		ExpiresFrom: httpface.Deref(in.ExpiresFrom), ExpiresTo: httpface.Deref(in.ExpiresTo),
		MinRemainingSeconds: in.MinRemainingSeconds, MaxRemainingSeconds: in.MaxRemainingSeconds,
		Limit: httpface.Deref(in.Limit), Cursor: httpface.Deref(in.Cursor),
	})
	if err != nil {
		riskError(w, err)
		return
	}
	out := RiskPage{Total: page.Total, Capacity: page.Capacity, Warning: page.Warning, Now: page.Now, Rows: make([]RiskSession, len(page.Rows))}
	if page.NextCursor != "" {
		out.NextCursor = &page.NextCursor
	}
	for i, row := range page.Rows {
		out.Rows[i] = RiskSession{
			Id: row.ID, UserId: row.UserID, KeyId: row.KeyID, GroupId: row.GroupID, AccountId: row.AccountID,
			SessionId: row.Session, Source: RiskSource(row.Source), Model: row.Model, Type: RiskType(row.Type),
			Mode: RiskMode(row.Mode), Count: row.Count, FirstAt: row.FirstAt, LastAt: row.LastAt, ExpiresAt: row.ExpiresAt,
		}
	}
	httpface.WriteJSON(w, http.StatusOK, out)
}

func (h *AdminAPI) DeleteRiskSession(w http.ResponseWriter, r *http.Request, id RiskRecordID) {
	if h.ops.Risk == nil {
		riskError(w, domain.ErrRiskUnavailable)
		return
	}
	if err := h.ops.Risk.Release(r.Context(), id); err != nil {
		riskError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
