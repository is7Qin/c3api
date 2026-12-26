// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
)

var (
	errFileRequest  = &formatError{status: http.StatusBadRequest, msg: "invalid file request"}
	errFileUpstream = &formatError{status: http.StatusBadGateway, msg: "upstream rejected file operation"}
)

// Files JSON (including guard errors) always calls WriteHeader. Start its
// budget here, not before the upload, admission wait or upstream request.
// Content streams instead set the remaining upstream deadline before copying.
type filesWriter struct {
	http.ResponseWriter
	*http.ResponseController
	timeout time.Duration
}

func (w filesWriter) WriteHeader(status int) {
	_ = w.SetWriteDeadline(time.Now().Add(w.timeout))
	w.ResponseWriter.WriteHeader(status)
}

// Resource operations share Responses admission, but are not model calls:
// no inference price check, retry loop, attempt outcome or usage record.
func (p *Proxy) handleFiles(out http.ResponseWriter, r *http.Request) {
	w := filesWriter{out, http.NewResponseController(out), p.cfg.UpstreamTimeout}
	// net/http clears the deadline after its final buffered flush, before
	// connection reuse. Clearing here would leave that flush unbounded.
	w.Header().Set("Cache-Control", "private, no-store")
	reqID := newReqID()
	ctx, rm, _, ok := p.guardPipeline(w, r, domain.FormatOpenAIResponses, reqID, time.Now(), true)
	if !ok {
		return
	}
	defer p.inflight.Add(-1)
	defer rm.releaseGate()
	var rejected scheduler.RejectionSet
	if e := p.serveFiles(ctx, w, r, rm, reqID, &rejected); e != nil && e != errAdmissionCancelled && r.Context().Err() == nil {
		p.admission.busyRejection(e, rejected)
		if e.status == http.StatusBadRequest {
			writeInvalidRequestError(w, rm.format, e.status, e.msg)
		} else {
			writeErr(w, e)
		}
	}
}

func (p *Proxy) serveFiles(ctx context.Context, w http.ResponseWriter, r *http.Request, rm *reqMeta, reqID string, rejected *scheduler.RejectionSet) *formatError {
	if fileHeaderOverride(r.Header) {
		return errFileHeaders
	}
	if p.cont == nil {
		return errFileUnavailable
	}
	if r.Method != http.MethodPost && (r.ContentLength != 0 || len(r.TransferEncoding) != 0) {
		return errFileRequest
	}
	id := chi.URLParam(r, "file_id")
	if r.Method == http.MethodGet && id == "" {
		return p.listFiles(ctx, w, r.URL.RawQuery, rm)
	}
	if r.URL.RawQuery != "" || r.URL.RawPath != "" {
		return errFileRequest
	}
	var rec *continuation.FileRecord
	var upload fileUpload
	if r.Method == http.MethodPost {
		active := p.fileSpools.Add(1)
		defer p.fileSpools.Add(-1)
		if active > 4 {
			return errConcurrency
		}
		spool, err := os.CreateTemp("", "c3api-files-*")
		if err != nil {
			return errFileUnavailable
		}
		defer os.Remove(spool.Name())
		defer spool.Close()
		upload.file = spool
		if e := upload.read(w, r, p.cfg.MaxBodySize); e != nil {
			return e
		}
	} else {
		if !domain.ValidManagedFileID(id) {
			return errFileRequest
		}
		recs, e := p.lookupFiles(ctx, rm, []string{id})
		if e != nil {
			return e
		}
		rec = &recs[0]
		if r.Method == http.MethodGet {
			if !strings.HasSuffix(r.URL.Path, "/content") {
				writeJSON(w, http.StatusOK, fileMetadata(*rec))
				return nil
			}
			if rec.Bytes > p.cfg.MaxBodySize {
				return errBody
			}
		}
	}

	d := p.admitFileResource(ctx, r, rm, reqID, rec)
	if d.local != nil {
		*rejected = d.rejected
		return d.local
	}
	defer d.release()
	key, err := p.credentialFor(d.sel)
	if err != nil || key == "" {
		return errFileUnavailable
	}
	base, hc := d.sel.BaseURL, d.sel.Egress.HTTP()
	ctx, cancel := context.WithTimeout(ctx, p.cfg.UpstreamTimeout)
	defer cancel()
	switch r.Method {
	case http.MethodPost:
		resp, err := p.clients.FilesCreate(ctx, base, key, upload.name, upload.seconds, upload.file, upload.size, hc)
		if err != nil {
			noteProxyFailure(ctx, &d.plan, err)
			return errFileUpstream
		}
		defer resp.Body.Close()
		created, ok := upload.confirm(resp, key)
		if !ok {
			return errFileUpstream
		}
		created.TemplateID = d.attempt.TemplateID
		created.Binding = continuation.Binding{AccountID: d.attempt.AccountID, IdentityRevision: d.attempt.IdentityRevision,
			Fingerprint: domain.CandidateFingerprintVal(pipelineID(d.attempt.CandidateFingerprint)), Egress: scheduler.SelectedPin(&d.plan)}
		if err := p.cont.PublishFile(ctx, fileOwner(rm), created); err != nil {
			// Even a definitive cap refusal leaves no ID fence. Another owner
			// can already hold the ID; rely on provider expiry, never DELETE.
			return fileStoreError(err)
		}
		writeJSON(w, http.StatusOK, fileMetadata(created))
	case http.MethodDelete:
		// Fail closed even when the remote outcome is uncertain. No restore.
		if err := p.cont.RevokeFile(ctx, fileOwner(rm), *rec); err != nil {
			return fileStoreError(err)
		}
		resp, err := p.clients.FilesDelete(ctx, base, key, rec.ID, hc)
		if err != nil {
			noteProxyFailure(ctx, &d.plan, err)
			return errFileUpstream
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			var object, deletedID string
			var deleted bool
			if !readFileFields(resp, map[string]any{"object": &object, "id": &deletedID, "deleted": &deleted}) || object != "file" || deletedID != rec.ID || !deleted {
				return errFileUpstream
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "file", "id": rec.ID, "deleted": true})
	case http.MethodGet:
		resp, err := p.clients.FilesContent(ctx, base, key, rec.ID, hc)
		if err != nil {
			noteProxyFailure(ctx, &d.plan, err)
			return errFileUpstream
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !fileIdentityEncoding(resp) || resp.ContentLength >= 0 && resp.ContentLength != rec.Bytes {
			return errFileUpstream
		}
		deadline, _ := ctx.Deadline()
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
		writeFileContent(w, resp.Body, rec.Bytes)
	}
	return nil
}

func fileIdentityEncoding(resp *http.Response) bool {
	enc := resp.Header.Values("Content-Encoding")
	return !resp.Uncompressed && (len(enc) == 0 || len(enc) == 1 && strings.EqualFold(enc[0], "identity"))
}

// Once streaming starts never append JSON or a provider error. Withhold the last
// byte until EOF is proven so a short *or long* stream fails Content-Length.
func writeFileContent(w http.ResponseWriter, body io.Reader, size int64) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if _, err := io.CopyN(w, body, size-1); err != nil {
		return
	}
	last, err := io.ReadAll(io.LimitReader(body, 2))
	if err == nil && len(last) == 1 {
		_, _ = w.Write(last)
	}
}

// Accept provider extensions but never project them, bind on case-insensitive
// matches or let a duplicated identifier select a different file.
func readFileFields(resp *http.Response, fields map[string]any) bool {
	const maxMetadata = 64 << 10
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated || !fileIdentityEncoding(resp) || resp.ContentLength > maxMetadata {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	var raw map[string]json.RawMessage
	if err != nil || len(b) > maxMetadata || !utf8.Valid(b) || !domain.ShallowJSON(b, 16) || json.Unmarshal(b, &raw) != nil ||
		duplicateTopLevelKey(b, []string{"object", "id", "purpose", "filename", "bytes", "created_at", "expires_at", "deleted"}) != "" {
		return false
	}
	for name, dst := range fields {
		if json.Unmarshal(raw[name], dst) != nil {
			return false
		}
	}
	return true
}

func fileMetadata(rec continuation.FileRecord) map[string]any {
	return map[string]any{"object": "file", "id": rec.ID, "purpose": "user_data", "filename": rec.Filename,
		"bytes": rec.Bytes, "created_at": rec.CreatedAt, "expires_at": rec.ExpiresAt}
}

func (p *Proxy) listFiles(ctx context.Context, w http.ResponseWriter, raw string, rm *reqMeta) *formatError {
	if len(raw) > 512 {
		return errFileRequest
	}
	q, err := url.ParseQuery(raw)
	// ParseQuery merges repeated names and skips empty entries. Each pair
	// must instead name exactly one distinct, supported parameter.
	if err != nil || raw != "" && len(q) != strings.Count(raw, "&")+1 {
		return errFileRequest
	}
	limit, desc, after := 100, true, ""
	for name, values := range q {
		value := values[0]
		switch name {
		case "limit":
			v, err := strconv.ParseUint(value, 10, 8)
			if err != nil || v < 1 || v > 100 {
				return errFileRequest
			}
			limit = int(v)
		case "purpose":
			if value != "user_data" {
				return errFileRequest
			}
		case "order":
			if value != "asc" && value != "desc" {
				return errFileRequest
			}
			desc = value == "desc"
		case "after":
			if !domain.ValidManagedFileID(value) {
				return errFileRequest
			}
			after = value
		default:
			return errFileRequest
		}
	}
	rows, err := p.cont.ListFiles(ctx, fileOwner(rm))
	if err != nil {
		return fileStoreError(err)
	}
	for _, row := range rows {
		if row.TemplateID != p.cfg.FilesTemplateID {
			return errFileStale
		}
	}
	slices.SortFunc(rows, func(a, b continuation.FileRecord) int {
		if desc {
			a, b = b, a
		}
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	if after != "" {
		i := slices.IndexFunc(rows, func(row continuation.FileRecord) bool { return row.ID == after })
		if i < 0 {
			return errFileNotFound
		}
		rows = rows[i+1:]
	}
	page := rows[:min(len(rows), limit)]
	data := make([]map[string]any, len(page))
	for i, row := range page {
		data[i] = fileMetadata(row)
	}
	var first, last *string
	if len(page) != 0 {
		first, last = &page[0].ID, &page[len(page)-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data, "first_id": first, "last_id": last, "has_more": len(rows) > limit})
	return nil
}
