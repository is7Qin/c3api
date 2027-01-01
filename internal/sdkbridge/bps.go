// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	bpssdk "github.com/is7Qin/bps-sdk"
	bpsredis "github.com/is7Qin/bps-sdk/redisstore"
	"github.com/redis/go-redis/v9"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

// ErrBPSProfileRequired is returned before any client/auth construction when a
// BPS account has no complete persisted DeviceProfile.
var ErrBPSProfileRequired = errors.New("sdkbridge: BPS device profile required")

// ErrBPSIdentityMismatch means the selected credential has an incomplete identity or OAuth pair.
var ErrBPSIdentityMismatch = errors.New("sdkbridge: BPS upstream account identity mismatch")

// ErrBPSLoanMismatch is a local handoff failure, never an upstream verdict.
var ErrBPSLoanMismatch = errors.New("sdkbridge: invalid BPS loan")

// ErrBPSStoreUnavailable means the adapter was constructed without the
// persistence seam required by refresh-token rotation.
var ErrBPSStoreUnavailable = errors.New("sdkbridge: BPS token store unavailable")

// ErrBPSEgressRequired prevents a BPS credential from silently using the
// process default HTTP client or an unbound proxy path.
var ErrBPSEgressRequired = errors.New("sdkbridge: BPS egress required")

// BPS transport is derived from the request format. There is no provider-owned
// transport field in domain.Template, AccountCredential, or Selection.
type BPSTransport uint8

const (
	BPSTransportHTTP BPSTransport = iota
	BPSTransportWS
)

func (t BPSTransport) String() string {
	if t == BPSTransportWS {
		return "ws"
	}
	return "http"
}

// BPSFormatTransport is the single format-to-transport authority used by the
// adapter and its tests.
func BPSFormatTransport(format domain.RequestFormat) (BPSTransport, error) {
	switch format {
	case domain.FormatOpenAIResponses:
		return BPSTransportHTTP, nil
	case domain.FormatOpenAIResponsesWS:
		return BPSTransportWS, nil
	default:
		return 0, fmt.Errorf("%w: format %q", credential.ErrUnsupported, format)
	}
}

// BPS shares the scheduler's resource table. Token persistence and refresh
// coordination remain SDK-owned, independent of the runtime K/E fence.
type BPS struct {
	redisStore *bpsredis.Store
	storeErr   error
	failure    FailureHandler
	table      *BPSClientTable
}

func NewBPSWithTable(rdb redis.Scripter, table *BPSClientTable, failure FailureHandler) *BPS {
	store, err := bpsredis.New(rdb)
	return &BPS{redisStore: store, storeErr: err, failure: failure, table: table}
}

// BPSRequestSource is the one frozen input bundle for a BPS attempt. Keeping
// credential, format, and egress together prevents callers from mixing a
// current AccountExt with a stale selection or a different egress.
type BPSRequestSource struct {
	Credential domain.AccountCredential
	Format     domain.RequestFormat
	Egress     *egress.Client
	Loan       domain.BPSLoan // borrowed only until Prepare returns
	// Transport is the template-level Responses egress (""/"http"/"ws"), the same
	// knob Codex uses. It only matters for the HTTP client lane: the WS client
	// lane already speaks WebSocket to the upstream. "ws" here means "dial BPS
	// over WebSocket but keep streaming SSE to an HTTP client.
	Transport domain.CodexResponsesTransport
	// ReuseKey opts an HTTP→WS attempt into tenant/session-scoped reuse. Zero bypasses the idle cache.
	ReuseKey [32]byte
	// Probe marks an admin or catalog test call: it must not mutate account health, so
	// neither Prepare nor the returned value reports fatal failures, and the
	// transport is taken from Transport ("" = HTTP) instead of Format.
	Probe bool
}

// BPSPrepared freezes all account-scoped facts for one request attempt. The
// underlying SDK client/auth is private; callers cannot supply an AccountExt
// later and accidentally mix a different profile or K.
type BPSPrepared struct {
	accountID        int64
	identityRevision int64
	format           domain.RequestFormat
	transport        BPSTransport
	reuseKey         [32]byte
	upstreamAccount  string
	profile          json.RawMessage
	egress           *egress.Client
	client           *bpssdk.Client
	adapter          *BPS
	entry            *bpsEntry
	bucket           *bpsBucket
	member           domain.BPSMember // independent of the original selection
	failureEpoch     int64
	probe            bool
	closed           atomic.Bool
}

func (p *BPSPrepared) AccountID() int64             { return p.accountID }
func (p *BPSPrepared) IdentityRevision() int64      { return p.identityRevision }
func (p *BPSPrepared) Format() domain.RequestFormat { return p.format }
func (p *BPSPrepared) Transport() BPSTransport      { return p.transport }
func (p *BPSPrepared) UpstreamAccountID() string    { return p.upstreamAccount }
func (p *BPSPrepared) Egress() *egress.Client       { return p.egress }
func (p *BPSPrepared) ProfileJSON() []byte          { return append([]byte(nil), p.profile...) }

// Prepare validates the frozen credentials and borrows a configured data client.
// The caller must Close the handle after draining the response or WS session.
func (a *BPS) Prepare(ctx context.Context, source BPSRequestSource) (*BPSPrepared, error) {
	if a == nil || a.redisStore == nil || a.storeErr != nil || a.table == nil {
		if a != nil && a.storeErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrBPSStoreUnavailable, a.storeErr)
		}
		return nil, ErrBPSStoreUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cred := source.Credential
	if cred.CredentialType != credential.TypeBPS {
		return nil, fmt.Errorf("%w: credential type %q", credential.ErrUnsupported, cred.CredentialType)
	}
	if source.Egress == nil || source.Egress.HTTP() == nil || source.Egress.HTTP().Transport == nil {
		return nil, ErrBPSEgressRequired
	}
	var transport BPSTransport
	if source.Probe {
		// 管理面探测固定走模板传输（空 = HTTP），不按 Format 推导：同一个账号
		// 的 HTTP/WS client 共享 TokenAuth，但探测不该额外造出另一种传输。
		transport = BPSTransportHTTP
		if source.Transport == domain.CodexResponsesTransportWS {
			transport = BPSTransportWS
		}
	} else {
		formatTransport, formatErr := BPSFormatTransport(source.Format)
		if formatErr != nil {
			return nil, formatErr
		}
		transport = formatTransport
		// 模板级出站传输（与 Codex 同一个开关）：HTTP 客户端 + ws 上游 ⇒ SDK 走
		// WebSocket，仍以标准 SSE 回客户端；WS 客户端车道本来就必须 WS，忽略之。
		if source.Transport == domain.CodexResponsesTransportWS {
			transport = BPSTransportWS
		}
	}
	if cred.AccountID <= 0 || cred.IdentityRevision <= 0 || cred.BPSAuthEpoch < 0 || cred.BPSAuthEpoch > cred.IdentityRevision ||
		cred.CodexAccountID == "" || cred.OAuthToken == "" || cred.OAuthRefreshToken == "" {
		return nil, ErrBPSIdentityMismatch
	}
	if err := domain.ValidateBPSProfileJSON(cred.BPSProfile); err != nil {
		return nil, ErrBPSProfileRequired
	}
	p := &BPSPrepared{
		accountID: cred.AccountID, identityRevision: cred.IdentityRevision, failureEpoch: cred.FailureEpoch,
		format: source.Format, transport: transport, upstreamAccount: cred.CodexAccountID,
		profile: append(json.RawMessage(nil), cred.BPSProfile...), egress: source.Egress,
		adapter: a, probe: source.Probe,
	}
	if !source.Probe && source.Format == domain.FormatOpenAIResponses && transport == BPSTransportWS {
		p.reuseKey = source.ReuseKey
	}
	if err := a.borrow(p, cred, domain.BPSProfileHash(p.profile), source.Loan); err != nil {
		p.report(err)
		return nil, err
	}
	return p, nil
}

// BPSProbeRequest is one admin test call. Egress is the account's resolved
// egress; Transport is the template transport ("" = HTTP) and only selects the
// transport for this probe, never for the data plane.
type BPSProbeRequest struct {
	Credential     domain.AccountCredential
	Egress         *egress.Client
	Transport      domain.CodexResponsesTransport
	Format         domain.RequestFormat
	RequestedModel string
	UpstreamModel  string
	Input          string
}

// ProbeAccount runs one Responses call in probe mode: no account-health
// mutation, shared client/auth with the data plane. Errors return a populated
// ProbeResult; only local failures return err.
func (a *BPS) ProbeAccount(ctx context.Context, req BPSProbeRequest) (domain.ProbeResult, error) {
	prepared, err := a.Prepare(ctx, BPSRequestSource{
		Credential: req.Credential, Format: req.Format, Egress: req.Egress,
		Transport: req.Transport, Probe: true,
	})
	if err != nil {
		return domain.ProbeResult{}, err
	}
	defer prepared.Close()
	payload, err := json.Marshal(map[string]string{"model": req.UpstreamModel, "input": req.Input})
	if err != nil {
		return domain.ProbeResult{}, err
	}
	start := time.Now()
	result, callErr := prepared.Responses(ctx, payload)
	out := bpsProbeResult(callErr, result, req)
	out.LatencyMS = time.Since(start).Milliseconds()
	return out, nil
}

// bpsProbeResult maps one Responses outcome to the shared probe vocabulary.
// Detail is the raw SDK code; the service runs it through the allowlist.
func bpsProbeResult(err error, res BPSResult, req BPSProbeRequest) domain.ProbeResult {
	out := domain.ProbeResult{
		Format: req.Format, RequestedModel: req.RequestedModel, UpstreamModel: req.UpstreamModel,
	}
	if err != nil {
		failure := ClassifyBPSFailure(err)
		out.StatusCode = failure.Status
		out.Detail = bpsErrorCode(err)
		if len(res.Raw) > domain.ProbeMaxBodyBytes || errors.Is(err, bpssdk.ErrResponseTooLarge) {
			out.Error = domain.ProbeErrorBodyTooLarge
			return out
		}
		switch failure.Kind {
		case BPSFailureAccountFatal:
			out.Error = domain.ProbeErrorUpstreamAuth
		case BPSFailurePolicy, BPSFailureModelDenied:
			out.Error = domain.ProbeErrorUpstreamRejected
		case BPSFailureQuota, BPSFailureRateLimit:
			out.Error = domain.ProbeErrorUpstreamRateLimit
		case BPSFailureLocalReject:
			out.Error = domain.ProbeErrorRequestFailed
		case BPSFailureIdleTimeout:
			out.Error = domain.ProbeErrorTimedOut
		case BPSFailureIncomplete:
			out.Error = domain.ProbeErrorStreamFailed
		case BPSFailureAmbiguous:
			out.Error = domain.ProbeErrorUpstream
		case BPSFailureTransport:
			if failure.Dispatched {
				out.Error = domain.ProbeErrorUpstream
			} else {
				out.Error = domain.ProbeErrorRequestFailed
			}
		default:
			out.Error = domain.ProbeErrorUpstream
		}
		return out
	}
	out.StatusCode = http.StatusOK
	if len(res.Raw) > domain.ProbeMaxBodyBytes {
		out.Error = domain.ProbeErrorBodyTooLarge
		return out
	}
	text := bpsOutputText(res.response)
	if text == "" {
		out.Error = domain.ProbeErrorNoUsableOutput
		return out
	}
	out.Success = true
	out.OutputPreview = text
	return out
}

// bpsOutputText projects the readable assistant text of one Responses result.
// It mirrors the static-responses probe lane: a top-level output_text string
// wins outright, otherwise output[].content[] parts whose type is output_text
// are joined. Reasoning/encrypted parts are ignored. The two lanes must agree
// on the same JSON, otherwise one account shows two different previews
// depending on which adapter happened to serve the probe.
func bpsOutputText(resp *bpssdk.Response) string {
	if resp == nil {
		return ""
	}
	if top := bpsTopLevelOutputText(resp); top != "" {
		return top
	}
	var parts []string
	for _, item := range resp.Output {
		if item.Type != "message" || len(item.Content) == 0 {
			continue
		}
		var content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(item.Content, &content); err != nil {
			continue
		}
		for _, part := range content {
			if part.Type == "output_text" && part.Text != "" {
				parts = append(parts, part.Text)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// bpsTopLevelOutputText reads the top-level output_text convenience field of one
// Responses object.
//
// It prefers resp.Raw (the wire object when the SDK was built with
// WithRawResponse) and falls back to re-marshalling the typed response, which can
// only see the field when the typed value still carries it (direct JSON decode).
// A field the SDK did not keep is simply absent — that yields "".
func bpsTopLevelOutputText(resp *bpssdk.Response) string {
	if len(resp.Raw) > 0 {
		if out := decodeTopLevelOutputText(resp.Raw); out != "" {
			return out
		}
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return ""
	}
	return decodeTopLevelOutputText(out)
}

func decodeTopLevelOutputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var envelope struct {
		OutputText string `json:"output_text"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return ""
	}
	return envelope.OutputText
}

func bpsErrorCode(err error) string {
	var apiErr *bpssdk.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code
	}
	return ""
}

// Probe performs one authenticated catalog/access request on the selected
// egress. It does not synthesize quota windows or alter account health itself.
func (a *BPS) Probe(ctx context.Context, cred domain.AccountCredential, eg *egress.Client) error {
	prepared, err := a.Prepare(ctx, BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponses, Egress: eg, Probe: true})
	if err != nil {
		return err
	}
	defer prepared.Close()
	_, err = prepared.Models(ctx)
	return err
}

// BPSResult is the provider-neutral non-stream result. Raw is a cloned
// standard Responses JSON object and never contains credential/profile data.
type BPSResult struct {
	Raw       json.RawMessage
	RequestID string
	Format    domain.RequestFormat
	// response is the typed SDK response; only in-package probing reads it so
	// the provider-neutral surface stays Raw/RequestID/Format.
	response *bpssdk.Response
}

func (p *BPSPrepared) Responses(ctx context.Context, payload []byte) (BPSResult, error) {
	if p == nil || p.client == nil || p.closed.Load() {
		return BPSResult{}, ErrBPSStoreUnavailable
	}
	response, err := p.client.ResponsesWithKey(ctx, payload, p.reuseKey)
	if err != nil {
		p.report(err)
		return BPSResult{}, err
	}
	raw := append(json.RawMessage(nil), response.Raw...)
	if len(raw) == 0 {
		raw, err = json.Marshal(response)
		if err != nil {
			return BPSResult{}, err
		}
	}
	return BPSResult{Raw: raw, RequestID: response.RequestID, Format: p.format, response: response}, nil
}

func (p *BPSPrepared) Models(ctx context.Context) (*bpssdk.Catalog, error) {
	if p == nil || p.client == nil || p.closed.Load() {
		return nil, ErrBPSStoreUnavailable
	}
	catalog, err := p.client.Models(ctx)
	if err != nil {
		p.report(err)
	}
	return catalog, err
}

func (p *BPSPrepared) StreamBody(ctx context.Context, payload []byte) (*http.Response, error) {
	if p == nil || p.client == nil || p.closed.Load() {
		return nil, ErrBPSStoreUnavailable
	}
	resp, err := p.client.StreamBodyWithKey(ctx, payload, p.reuseKey)
	if err != nil {
		p.report(err)
	}
	return resp, err
}

// BPSStream is the provider-neutral WS frame reader. The bps-sdk Session and
// MessageType stay entirely inside sdkbridge.
type BPSStream struct {
	session *bpssdk.Session
}

func (s *BPSStream) Write(ctx context.Context, typ websocket.MessageType, frame []byte) error {
	if s == nil || s.session == nil {
		return io.ErrClosedPipe
	}
	if typ != websocket.MessageText {
		return bpssdk.ErrInvalidFrame
	}
	return s.session.Write(ctx, bpssdk.MessageText, frame)
}

func (s *BPSStream) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	if s == nil || s.session == nil {
		return websocket.MessageText, nil, io.ErrClosedPipe
	}
	typ, data, err := s.session.Read(ctx)
	if typ != bpssdk.MessageText {
		return websocket.MessageText, append([]byte(nil), data...), bpssdk.ErrInvalidFrame
	}
	return websocket.MessageText, append([]byte(nil), data...), err
}

func (s *BPSStream) Ping(ctx context.Context) error {
	if s == nil || s.session == nil {
		return io.ErrClosedPipe
	}
	return s.session.Ping(ctx)
}

func (s *BPSStream) Close(code websocket.StatusCode, reason string) error {
	if s == nil || s.session == nil {
		return nil
	}
	return s.session.Close(int(code), reason)
}

func (s *BPSStream) CloseNow() {
	if s != nil && s.session != nil {
		_ = s.session.CloseNow()
	}
}

func (p *BPSPrepared) DialFrame(ctx context.Context, frame []byte) (*BPSStream, error) {
	if p == nil || p.client == nil || p.closed.Load() {
		return nil, ErrBPSStoreUnavailable
	}
	if p.transport != BPSTransportWS {
		return nil, fmt.Errorf("sdkbridge: BPS DialFrame requires WS format")
	}
	session, err := p.client.DialFrame(ctx, frame)
	if err != nil {
		p.report(err)
		return nil, err
	}
	return &BPSStream{session: session}, nil
}

// BPSFailureKind is the provider-neutral BPS classifier contract. Policy is a
// cooldown/failover signal and is intentionally not AccountFatal.
type BPSFailureKind uint8

const (
	BPSFailureUnknown BPSFailureKind = iota
	BPSFailureAccountFatal
	BPSFailurePolicy
	BPSFailureModelDenied
	BPSFailureQuota
	BPSFailureRateLimit
	BPSFailureLocalReject
	BPSFailureAmbiguous
	BPSFailureIdleTimeout
	BPSFailureIncomplete
	BPSFailureTransport
)

type BPSFailure struct {
	Kind       BPSFailureKind
	Status     int
	RetryAfter time.Duration
	Dispatched bool
	Err        error
}

type bpsStatusError interface {
	StatusCode() int
}

// IsBPSIdleTimeout identifies a BPS upstream read stall without coupling proxy
// callers to bps-sdk sentinel errors.
func IsBPSIdleTimeout(err error) bool {
	return errors.Is(err, bpssdk.ErrStreamIdleTimeout)
}

func IsBPSAccountFatal(err error) bool {
	return ClassifyBPSFailure(err).Kind == BPSFailureAccountFatal
}

func ClassifyBPSFailure(err error) BPSFailure {
	if err == nil {
		return BPSFailure{}
	}
	failure := BPSFailure{Kind: BPSFailureUnknown, Err: err}
	var status bpsStatusError
	if errors.As(err, &status) {
		failure.Status = status.StatusCode()
	}
	var transportErr *bpssdk.TransportError
	if errors.As(err, &transportErr) {
		failure.Kind = BPSFailureTransport
		failure.Dispatched = transportErr.Dispatched
		if transportErr.Class == bpssdk.ClassAmbiguous {
			failure.Kind = BPSFailureAmbiguous
		}
		return failure
	}
	var ambiguous *bpssdk.AmbiguousCommitError
	if errors.As(err, &ambiguous) {
		failure.Kind = BPSFailureAmbiguous
		failure.Dispatched = true
		return failure
	}
	if errors.Is(err, bpssdk.ErrModelNotAllowed) {
		// 目录已刷新但请求模型不在其中：这是调用方请求的问题，本地 400，不换号重试。
		failure.Kind = BPSFailureLocalReject
		return failure
	}
	if bpssdk.IsAccountFatal(err) {
		failure.Kind = BPSFailureAccountFatal
		return failure
	}
	var policy *bpssdk.PolicyError
	if errors.As(err, &policy) {
		failure.Kind = BPSFailurePolicy
		failure.RetryAfter, _ = bpssdk.PolicyCooldown(err)
		return failure
	}
	var modelDenied *bpssdk.ModelDeniedError
	if errors.As(err, &modelDenied) {
		failure.Kind = BPSFailureModelDenied
		return failure
	}
	var modelChanged *bpssdk.ModelAccessChangedError
	if errors.As(err, &modelChanged) {
		failure.Kind = BPSFailureModelDenied
		failure.RetryAfter = modelChanged.RetryAfter
		return failure
	}
	var quota *bpssdk.QuotaError
	if errors.As(err, &quota) {
		failure.Kind = BPSFailureQuota
		return failure
	}
	var rate *bpssdk.RateLimitError
	if errors.As(err, &rate) {
		failure.Kind = BPSFailureRateLimit
		failure.RetryAfter = rate.RetryAfter
		return failure
	}
	if bpssdk.IsIdleTimeout(err) || errors.Is(err, bpssdk.ErrStreamIdleTimeout) {
		failure.Kind = BPSFailureIdleTimeout
		return failure
	}
	if errors.Is(err, bpssdk.ErrStreamIncomplete) {
		failure.Kind = BPSFailureIncomplete
		return failure
	}
	if bpssdk.IsInvalidRequestBody(err) || errors.Is(err, bpssdk.ErrInvalidFrame) || errors.Is(err, bpssdk.ErrRequestTooLarge) || errors.Is(err, bpssdk.ErrFrameTooLarge) {
		failure.Kind = BPSFailureLocalReject
		return failure
	}
	return failure
}

// BPSLocalRejectMessage turns an SDK pre-dial rejection into an actionable,
// non-sensitive client message. The raw upstream error text never leaves the
// adapter; only these fixed sentences and the offending field name do.
func BPSLocalRejectMessage(err error) string {
	switch {
	case errors.Is(err, bpssdk.ErrModelNotAllowed):
		return strings.TrimPrefix(err.Error(), "bps: ")
	case errors.Is(err, bpssdk.ErrToolCatalogInvalid):
		// 工具错误只会点名客户端自己提交的类型/名字（不含上游原文），带上能让
		// 调用方直接改请求，而不是对着笼统的 400 猜。
		return "BPS rejected the tool definitions: " + bpsErrorDetail(err)
	}
	var invalid *bpssdk.ValidationError
	if errors.As(err, &invalid) && invalid.Field != "" {
		return "invalid request body: " + invalid.Field
	}
	return "invalid request body"
}

// bpsErrorDetail 保留 SDK 校验错误里可执行的那部分（去掉库前缀），并做 UTF-8
// 安全截断。仅用于工具目录类错误：其内容来自客户端提交的 tools。
func bpsErrorDetail(err error) string {
	msg := err.Error()
	for _, prefix := range []string{"bps: ", "bridge: ", "invalid tool catalog: "} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	const maxDetail = 200
	if len(msg) <= maxDetail {
		return msg
	}
	cut := maxDetail
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + "…"
}
