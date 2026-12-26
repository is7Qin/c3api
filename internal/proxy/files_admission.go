// SPDX-License-Identifier: AGPL-3.0-or-later
package proxy

import (
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/cespare/xxhash/v2"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/domain"
)

var (
	errFileHeaders     = &formatError{status: http.StatusBadRequest, msg: "project and organization overrides are not supported"}
	errFileNotFound    = &formatError{status: http.StatusNotFound, msg: "file not found"}
	errFileStale       = &formatError{status: http.StatusConflict, msg: "file binding is stale or incompatible"}
	errFileLimit       = &formatError{status: http.StatusTooManyRequests, msg: "file limit exceeded"}
	errFileUnavailable = &formatError{status: http.StatusServiceUnavailable, msg: "file service unavailable"}
)

func (p *Proxy) filesEnabled() bool { return p.cfg.FilesTemplateID > 0 && p.cfg.FilesModel != "" }

func fileOwner(rm *reqMeta) continuation.FileOwner {
	return continuation.FileOwner{UserID: rm.meta.UserID, GroupID: rm.meta.GroupID, KeyID: rm.meta.KeyID}
}

func fileOwnerHash(owner continuation.FileOwner) uint64 {
	var buf [24]byte
	b := binary.LittleEndian.AppendUint64(buf[:0], uint64(owner.UserID))
	b = binary.LittleEndian.AppendUint64(b, uint64(owner.GroupID))
	b = binary.LittleEndian.AppendUint64(b, uint64(owner.KeyID))
	return xxhash.Sum64(b)
}

func fileHeaderOverride(h http.Header) bool {
	for name := range h {
		if strings.EqualFold(name, "OpenAI-Project") || strings.EqualFold(name, "OpenAI-Organization") {
			return true
		}
	}
	return false
}

func fileStoreError(err error) *formatError {
	switch {
	case errors.Is(err, continuation.ErrFileNotFound):
		return errFileNotFound
	case errors.Is(err, continuation.ErrFileConflict):
		return errFileStale
	case errors.Is(err, continuation.ErrFileLimit):
		return errFileLimit
	default:
		return errFileUnavailable
	}
}

// Authorization is for the entire batch, never a partial match. No file ID
// participates in the response-continuation key or chooses its route class.
func (p *Proxy) lookupFiles(ctx context.Context, rm *reqMeta, ids []string) ([]continuation.FileRecord, *formatError) {
	if p.cont == nil || rm == nil {
		return nil, errFileUnavailable
	}
	if rm.wait.enforceDeadline() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, rm.wait.deadline)
		defer cancel()
	}
	recs, err := p.cont.LookupFiles(ctx, fileOwner(rm), ids)
	if err != nil {
		return nil, fileStoreError(err)
	}
	for i := range recs {
		if recs[i].TemplateID != p.cfg.FilesTemplateID || recs[i].Binding != recs[0].Binding {
			return nil, errFileStale
		}
	}
	return recs, nil
}

// Compare full records on promotion: even a reuse of the same ID and account
// after expiry must not silently authorize a different upload.
func (p *Proxy) resolveFiles(in *firstRoute) *formatError {
	recs, e := p.lookupFiles(in.ctx, in.rm, in.media.files)
	if e != nil {
		return e
	}
	if in.files != nil && !slices.Equal(in.files, recs) {
		return errFileStale
	}
	in.files = recs
	return nil
}

func (p *Proxy) fileContinuation(ctx context.Context, rm *reqMeta, protocol, previous, class string, file continuation.Binding) (*continuation.Binding, *formatError) {
	if previous == "" {
		return nil, nil
	}
	b, e := p.contResolveClass(ctx, rm.meta.UserID, rm.meta.GroupID, protocol, previous, class)
	if e != nil {
		return nil, e
	}
	if *b != file {
		return nil, errFileStale
	}
	return b, nil
}

// Resolve independent constraints before even a provisional reservation. The
// matched class may be the default bucket, not the requested model alias.
func (p *Proxy) prepareFiles(in *firstRoute, d *firstDispatch) *formatError {
	if p.cont == nil {
		return errFileUnavailable
	}
	if len(in.media.files) == 0 {
		return nil // upload: a dedicated template, no account pin yet
	}
	if e := p.resolveFiles(in); e != nil {
		return e
	}
	plan, err := p.newPlan(in.identity, in.ref, in.execution, in.direct)
	if err != nil {
		if errors.Is(err, api.ErrPlanNotReady) {
			return errFileUnavailable
		}
		return errFileStale
	}
	b := &in.files[0].Binding
	class := plan.CanonicalClass()
	var e *formatError
	d.binding, e = p.fileContinuation(in.ctx, in.rm, in.protocol, in.media.previous, class, *b)
	if e != nil {
		return e
	}
	in.pinBinding(class, b)
	return nil
}

// A followup cannot move the socket. Compare against the actual dispatched
// attempt (including K), not a newly selected account or a previous WS round.
func (p *Proxy) checkWSFiles(ctx context.Context, media mediaInput) *formatError {
	rm, _ := ctx.Value(ctxKeyReqMeta{}).(*reqMeta)
	recs, e := p.lookupFiles(ctx, rm, media.files)
	if e != nil {
		return e
	}
	b := recs[0].Binding
	d := dispatchFromContext(ctx)
	if d == nil || d.base.TemplateID != p.cfg.FilesTemplateID || !d.matchesBinding(b) {
		return errFileStale
	}
	_, e = p.fileContinuation(ctx, rm, contProtocolWS, media.previous, string(d.base.RouteClassID), b)
	return e
}

// Caller owns guardPipeline's Responses gate. Success returns a promoted lease:
// defer d.release() and dispatch exactly once. On failure only d.local is set.
func (p *Proxy) admitFileResource(ctx context.Context, r *http.Request, rm *reqMeta, reqID string, rec *continuation.FileRecord) firstDispatch {
	if !p.filesEnabled() {
		return firstDispatch{local: errFileNotFound}
	}
	if rm.format != domain.FormatOpenAIResponses {
		return firstDispatch{local: errFileUnavailable}
	}
	in := p.firstRoute(ctx, r, rm, reqID, p.cfg.FilesModel, 0)
	in.nonInference = true
	if rec != nil {
		in.media.files = []string{rec.ID}
		in.files = []continuation.FileRecord{*rec}
	}
	d := p.admitFirst(&in)
	if d.err != nil {
		d.err, d.local = nil, errFileUnavailable
	}
	p.promoteFirst(&in, &d)
	return d
}
