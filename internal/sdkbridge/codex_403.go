// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"bytes"
	"errors"
	"net/http"
	"unicode/utf8"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

// ResponsesEntrypoint 是 SDK 调用边界，不是上游实际使用的传输。
type ResponsesEntrypoint string

const (
	RESTStream    ResponsesEntrypoint = "rest_stream"
	RESTNonstream ResponsesEntrypoint = "rest_nonstream"
	WSDial        ResponsesEntrypoint = "ws_dial"
)

// Dial403Facts 只保留 SDK 的枚举值，不持有请求、凭据或条目。
type Dial403Facts struct {
	evidence codexsdk.Dial403Evidence
}

// Dial403Facts 在租约释放前一次比对。提交槽取此刻来源条目上的发布值，
// 不以构造时的 AT 补空，也不跟随后续 Prepare 抬升的身份代际。
func (p Prepared) Dial403Facts(err error, cred *domain.AccountCredential) Dial403Facts {
	de, ok := errors.AsType[*codexsdk.DialError](err)
	if !ok || de == nil || de.StatusCode != http.StatusForbidden || p.entry == nil {
		return Dial403Facts{}
	}
	var snapshot, committed string
	if cred != nil && p.srcRev > 0 && cred.IdentityRevision == p.srcRev && p.entry.sameOAuth(cred) {
		snapshot = cred.OAuthToken
		if rotation := p.entry.rotation.Load(); rotation != nil && rotation.revision == p.srcRev {
			committed = rotation.accessToken
		}
	}
	return Dial403Facts{evidence: de.ForbiddenEvidence(p.entry.auth, snapshot, committed)}
}

// ObserveResponses403 只采样本次 SDK 调用返回的拒绝；不参与归因、重试或凭据决策。
func (a *Codex) ObserveResponses403(p Prepared, err error, reqID string, rowXID int64, entry ResponsesEntrypoint, transport domain.CodexResponsesTransport, facts Dial403Facts) {
	if p.entry == nil || (entry != RESTStream && entry != RESTNonstream && entry != WSDial) {
		return
	}
	// REST 也可能是 HTTPError 包着 DialError；只有后者能证明升级被拒。
	var body []byte
	stage, refreshed := "sdk_http_error", "unknown"
	if de, ok := errors.AsType[*codexsdk.DialError](err); ok && de.StatusCode == http.StatusForbidden {
		body, stage, refreshed = de.Body, "ws_upgrade", "no"
		if de.Refreshed {
			refreshed = "yes"
		}
	} else if he, ok := errors.AsType[*codexsdk.HTTPError](err); ok && he.StatusCode == http.StatusForbidden {
		body = he.Raw
	} else {
		return
	}
	e := p.entry
	if IsInvalidBody(err) || IsFatal(err) || !a.warnGate.Allow(e.accountID, "responses_403/"+string(entry)+"/"+stage) {
		return
	}
	shape, family := codex403Body(body)
	a.rotation.Log.Warn("codex responses 403 evidence",
		logx.String("instance_src", a.instanceSrc), logx.String("request_id", reqID),
		logx.Int64("account_id", e.accountID), logx.Int64("source_identity_revision", p.srcRev),
		logx.Int64("source_failure_epoch", p.failureEpoch), logx.Int64("snapshot_row_xid", rowXID),
		logx.Bool("entry_current", a.clients.isCurrent(e)), logx.Bool("entry_rotation_committed", e.rotation.Load() != nil),
		logx.String("entrypoint", string(entry)), logx.String("selected_transport", transport.Name()),
		logx.String("stage", stage), logx.String("dial_refreshed", refreshed),
		logx.String("body_shape", shape), logx.String("declared_family", family),
		logx.String("dial_vs_sdk", facts.evidence.VsSDK.String()),
		logx.String("dial_vs_snapshot", facts.evidence.VsSnapshot.String()),
		logx.String("dial_vs_local_commit", facts.evidence.VsLocalCommit.String()),
		logx.String("dial_auth_hint", facts.evidence.AuthHint.String()),
		logx.String("dial_error_hint", facts.evidence.ErrorHint.String()),
		logx.String("dial_challenge", facts.evidence.Challenge.String()),
		logx.String("dial_length", facts.evidence.Length.String()))
}

func codex403Body(raw []byte) (shape, family string) {
	if len(raw) > 8192 {
		return "oversize", "unknown"
	}
	body := bytes.TrimSpace(raw)
	if len(body) == 0 {
		return "empty", "unknown"
	}
	for _, prefix := range []string{"<!doctype html", "<html"} {
		if len(body) >= len(prefix) && bytes.EqualFold(body[:len(prefix)], []byte(prefix)) {
			return "html", "unknown"
		}
	}
	// TrimSpace 还会剥掉 JSON 不允许的空白；只用于上面的空体和 HTML 判断。
	if !domain.ShallowJSON(raw, 32) || !utf8.Valid(raw) || !gjson.ValidBytes(raw) {
		return "other", "unknown"
	}
	root := gjson.ParseBytes(raw)
	code := root.Get("error.code")
	if !code.Exists() || (code.Type == gjson.String && code.Str == "") {
		code = root.Get("code")
	}
	// Result.Str 只取 JSON 字符串；不把数字、对象或自由文本转成族键。
	d := domain.UpstreamDecl{Code: code.Str, Type: root.Get("error.type").Str}
	switch d.KnownFamily() {
	case domain.DeclCredential:
		return "json", "credential"
	case domain.DeclNotFound:
		return "json", "endpoint"
	case domain.DeclRateLimited:
		return "json", "capacity"
	case domain.DeclNotIncluded:
		return "json", "not_included"
	case domain.DeclRejected:
		return "json", "request"
	case domain.DeclUpstream:
		return "json", "server"
	default:
		return "json", "unknown"
	}
}
