// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	codexsdk "github.com/is7Qin/codex-sdk"

	"github.com/is7qin/c3api/internal/domain"
)

// Unlike StreamBodyOnce, this call needs both a fresh identity and the SDK's
// direct terminal verdict. Never borrow a live Auth, thread or conversation.
func checkSIWCEligibility(ctx context.Context, rt http.RoundTripper, token, model string) (int, *codexsdk.AccountDisabledError) {
	if rt == nil || ctx.Err() != nil || token == "" || len(model) > domain.ProbeMaxModelLen || strings.TrimSpace(model) == "" {
		return 0, nil
	}
	quoted, err := json.Marshal(model)
	if err != nil {
		return 0, nil
	}
	payload := []byte(`{"model":` + string(quoted) + `,"input":[{"role":"user","content":[{"type":"input_text","text":"Reply only OK."}]}],"stream":true,"store":false,"max_output_tokens":64}`)
	wire := &siwcReviewTransport{base: rt}
	client := codexsdk.NewHTTPClient(codexsdk.SIWCToken(token), codexsdk.WithTransport(wire), codexsdk.WithResponsesTransport(codexsdk.TransportHTTP))
	id := NewThreads(RotatePolicy{}).Open("", "").identity(payload)
	resp, err := client.StreamBody(ctx, payload, id)
	if resp != nil {
		_ = resp.Body.Close() // 200: no first-frame guard, no content read.
		return wire.status, nil
	}
	if ctx.Err() != nil {
		return wire.status, nil
	}
	return wire.status, wire.confirmed(err)
}

type siwcReviewTransport struct {
	base   http.RoundTripper
	sent   atomic.Bool
	status int
	raw    []byte
}

func (t *siwcReviewTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.sent.Swap(true) || req.Response != nil || req.Method != http.MethodPost ||
		req.URL.String() != "https://api.openai.com/v1/responses" || req.Host != req.URL.Host {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("sdkbridge: unexpected eligibility request")
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, errors.New("sdkbridge: eligibility transport failed")
	}
	t.status = resp.StatusCode
	if resp.StatusCode == http.StatusOK {
		return resp, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		// A 101 hands us an upgraded connection whose reads can outlive the request.
		return nil, errors.New("sdkbridge: unexpected eligibility status")
	}
	// StreamBody can classify even a partial prefix. Give it only an entire,
	// bounded body, never a LimitReader whose EOF could hide truncation.
	const limit = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit || (resp.ContentLength != -1 && resp.ContentLength != int64(len(raw))) || !domain.ShallowJSON(raw, 2) {
		return nil, io.ErrUnexpectedEOF
	}
	for _, value := range resp.Header.Values("Content-Length") {
		n, err := strconv.ParseUint(value, 10, 63)
		if err != nil || n != uint64(len(raw)) {
			return nil, io.ErrUnexpectedEOF
		}
	}
	t.raw = raw
	resp.Body = io.NopCloser(bytes.NewReader(raw))
	return resp, nil
}

func (t *siwcReviewTransport) confirmed(err error) *codexsdk.AccountDisabledError {
	disabled, ok := err.(*codexsdk.AccountDisabledError)
	if !ok || disabled == nil || t.status != http.StatusForbidden || disabled.StatusCode != t.status ||
		disabled.Kind != codexsdk.AccountTerminalIneligible || !bytes.Equal(disabled.Raw, t.raw) {
		return nil
	}
	var envelope struct {
		Status int    `json:"status"`
		Type   string `json:"type"`
		Error  struct {
			Code    string         `json:"code"`
			Type    string         `json:"type"`
			Message jsontext.Value `json:"message"`
			Param   *string        `json:"param"`
		} `json:"error"`
	}
	// Missing status/type are allowed; explicit null resets the v2 field to zero.
	envelope.Status, envelope.Type = http.StatusForbidden, "error"
	if json.Unmarshal(t.raw, &envelope, json.RejectUnknownMembers(true)) != nil || envelope.Status != http.StatusForbidden || envelope.Type != "error" {
		return nil
	}
	e := envelope.Error
	if e.Type != "invalid_request_error" || (len(e.Message) > 0 && e.Message[0] != '"') ||
		e.Code == "" || len(e.Code) != len(disabled.Detail) || !strings.EqualFold(e.Code, disabled.Detail) {
		return nil
	}
	for i := range len(e.Code) {
		if e.Code[i] >= utf8.RuneSelf || disabled.Detail[i] >= utf8.RuneSelf {
			return nil
		}
	}
	// The SDK alone owns the code table. Neither Raw nor Detail may reach storage.
	return &codexsdk.AccountDisabledError{StatusCode: t.status, Kind: disabled.Kind}
}
