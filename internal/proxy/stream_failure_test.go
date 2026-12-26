// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- classifyStreamFailure 纯函数单测（spec §3 序 1–5 五档 + 0b/0c） ---

// statusCarryingPayload 既是 PayloadError（经 Unwrap 可达）又实现 StatusCode()：
// 用来证明序 1 命中后**不再**问 statusOf（否则会拿到 503 而不是 0）。
type statusCarryingPayload struct{ err error }

func (e statusCarryingPayload) Error() string   { return e.err.Error() }
func (e statusCarryingPayload) Unwrap() error   { return e.err }
func (e statusCarryingPayload) StatusCode() int { return http.StatusServiceUnavailable }

// TestClassifyStreamFailureFiveSteps 五档各一条：序 1（流内错误载荷）、序 2
// （429）、序 3（4xx）、序 4（5xx）、序 5（断流/关闭帧）。
func TestClassifyStreamFailureFiveSteps(t *testing.T) {
	payload := &sserelay.PayloadError{Type: "server_error", Message: inbandOverloadMsg}

	t.Run("序 1 流内错误载荷 ⇒ 5xx + 不合成状态", func(t *testing.T) {
		f := classifyStreamFailure(payload)
		require.Equal(t, domain.Err5xx, f.ET)
		require.Equal(t, rule.Kind5xx, f.Kind)
		require.Zero(t, f.Status, "上游没给过状态码 ⇒ 0（不合成，§3.1）")
		require.Contains(t, f.Message, inbandOverloadMsg, "message 取上游原文")
	})

	t.Run("序 1 不调用 statusOf", func(t *testing.T) {
		// 该错误链上同时挂着 StatusCode()=503：若序 1 之后仍问 statusOf，
		// Status 会变成 503。断言 0 即证明没问。
		f := classifyStreamFailure(statusCarryingPayload{err: payload})
		require.Equal(t, domain.Err5xx, f.ET)
		require.Zero(t, f.Status, "序 1 命中即返回：不得再问 statusOf")
	})

	t.Run("序 2 429 ⇒ 429 + 原状态", func(t *testing.T) {
		f := classifyStreamFailure(&fakeEnvelope{status: http.StatusTooManyRequests, body: `{"error":{"message":"rate limited"}}`})
		require.Equal(t, domain.Err429, f.ET)
		require.Equal(t, rule.Kind429, f.Kind)
		require.Equal(t, http.StatusTooManyRequests, f.Status)
		require.Contains(t, f.Message, "rate limited", "信封 message 优先")
	})

	t.Run("序 3 4xx ⇒ 4xx + 原状态", func(t *testing.T) {
		f := classifyStreamFailure(&fakeEnvelope{status: http.StatusUnprocessableEntity, body: `{"error":{"message":"bad shape"}}`})
		require.Equal(t, domain.Err4xx, f.ET)
		require.Equal(t, rule.Kind4xx, f.Kind)
		require.Equal(t, http.StatusUnprocessableEntity, f.Status)
	})

	t.Run("序 4 5xx ⇒ 5xx + 原状态", func(t *testing.T) {
		f := classifyStreamFailure(&fakeEnvelope{status: http.StatusInternalServerError, body: `{"error":{"message":"boom"}}`})
		require.Equal(t, domain.Err5xx, f.ET)
		require.Equal(t, rule.Kind5xx, f.Kind)
		require.Equal(t, http.StatusInternalServerError, f.Status)
	})

	t.Run("序 5 无状态（关闭帧/EOF）⇒ network + 0", func(t *testing.T) {
		f := classifyStreamFailure(errors.New("failed to get reader: failed to read frame header: EOF"))
		require.Equal(t, domain.ErrNetwork, f.ET)
		require.Equal(t, rule.KindNetwork, f.Kind)
		require.Zero(t, f.Status)
		require.Contains(t, f.Message, "EOF", "无信封 ⇒ 退 err.Error()")
	})

	t.Run("nil cause 不 panic", func(t *testing.T) {
		f := classifyStreamFailure(nil)
		require.Equal(t, domain.ErrNetwork, f.ET, "无原因（防御路径）落序 5")
		require.Zero(t, f.Status)
		require.Empty(t, f.Message)
		require.Nil(t, f.message(), "空 message ⇒ NULL（不留空串）")
	})
}

// statusFieldCarrier 只暴露 `StatusCode` **字段**（无 StatusCode() 方法）：钉住
// statusOf 的反射兜底分支在 upstreamStatusOf 的回落路径上仍然有效（SDK 的
// *HTTPError 就是这种"字段而非方法"的形态）。
type statusFieldCarrier struct{ StatusCode int }

func (e statusFieldCarrier) Error() string { return "upstream HTTP error" }

// TestClassifyPayloadFailure 序 1 的**码优先**归类（spec-inband-input-error-kind
// §5.2 / A8）：已知码 ⇒ 码表状态（本用例覆盖输入内容族 ⇒ 400/4xx；配额/限流族 ⇒ 429
// 见 TestStreamFailureQuotaCode）；码缺失或未知 ⇒ 维持 5xx + 状态 0，且**绝不回落
// statusOf**（未知即"上游坏了"，保留换号）。
func TestClassifyPayloadFailure(t *testing.T) {
	t.Run("已知码 context_length_exceeded ⇒ 400/4xx/4xx", func(t *testing.T) {
		f := classifyStreamFailure(&sserelay.PayloadError{
			Type: "server_error", Message: inbandOverloadMsg, Code: "context_length_exceeded",
		})
		require.Equal(t, domain.Err4xx, f.ET, "输入内容类码归 4xx（不换号、不冷却）")
		require.Equal(t, rule.Kind4xx, f.Kind)
		require.Equal(t, 400, f.Status, "状态来自 SDK 码表（唯一转发），不是网关臆造")
		require.Contains(t, f.Message, inbandOverloadMsg, "message 仍取上游原文")
	})

	t.Run("已知码大小写变体 ⇒ 同一状态", func(t *testing.T) {
		f := classifyStreamFailure(&sserelay.PayloadError{Message: "m", Code: "Content_Policy_Violation"})
		require.Equal(t, rule.Kind4xx, f.Kind)
		require.Equal(t, 400, f.Status, "码表大小写不敏感（SDK 侧归一）")
	})

	t.Run("码缺失 ⇒ 0/5xx/5xx（BASE 行为）", func(t *testing.T) {
		f := classifyStreamFailure(&sserelay.PayloadError{Type: "server_error", Message: inbandOverloadMsg})
		require.Equal(t, domain.Err5xx, f.ET)
		require.Equal(t, rule.Kind5xx, f.Kind)
		require.Zero(t, f.Status)
	})

	t.Run("未知码 ⇒ 0/5xx/5xx（未命中码表即上游坏了）", func(t *testing.T) {
		f := classifyStreamFailure(&sserelay.PayloadError{Message: inbandOverloadMsg, Code: "some_unknown_code"})
		require.Equal(t, domain.Err5xx, f.ET, "表外码维持 BASE 口径：上游坏了 + 保留换号")
		require.Equal(t, rule.Kind5xx, f.Kind)
		require.Zero(t, f.Status)
	})

	// 计划额度耗尽的**已固化承载**：码在 `error.type`、`error.code` 为空。归因与冷却
	// 下限都认它，否则这一族会继续被写成「上游坏了」（5xx/0）并拿 10m 的端点故障档。
	t.Run("耗尽码落 error.type ⇒ 429 + 10m 相对下限", func(t *testing.T) {
		f := classifyStreamFailure(&sserelay.PayloadError{Message: inbandOverloadMsg, Type: "usage_limit_reached"})
		require.Equal(t, domain.Err429, f.ET)
		require.Equal(t, rule.Kind429, f.Kind)
		require.Equal(t, http.StatusTooManyRequests, f.Status)
		require.NotNil(t, f.CooldownFloor, "耗尽族必须带相对冷却下限")
		require.Equal(t, 10*time.Minute, *f.CooldownFloor)
	})

	t.Run("码缺失 + 状态载体(503) ⇒ 仍 0/5xx（不回落 statusOf）", func(t *testing.T) {
		f := classifyStreamFailure(statusCarryingPayload{err: &sserelay.PayloadError{Message: inbandOverloadMsg}})
		require.Equal(t, domain.Err5xx, f.ET)
		require.Zero(t, f.Status, "序 1 未命中码表即返回：不得再问 statusOf")
	})

	t.Run("已知码 + 状态载体(503) ⇒ 400（码优先于 status）", func(t *testing.T) {
		f := classifyStreamFailure(statusCarryingPayload{err: &sserelay.PayloadError{
			Message: inbandOverloadMsg, Code: "context_length_exceeded",
		}})
		require.Equal(t, domain.Err4xx, f.ET, "码比 status 更权威：上游声明的输入类拒绝")
		require.Equal(t, 400, f.Status)
	})

	t.Run("包装过的载荷仍能取到码", func(t *testing.T) {
		err := fmt.Errorf("relay: %w", &sserelay.PayloadError{Message: "m", Code: "invalid_prompt"})
		f := classifyStreamFailure(err)
		require.Equal(t, rule.Kind4xx, f.Kind)
		require.Equal(t, 400, f.Status)
	})
}

// TestUpstreamStatusOf 未提交出口的状态取值（spec-inband-input-error-kind §5.4 / A9）：
// 载荷带已知码 ⇒ 该状态；其余 ⇒ statusOf（BASE 行为）。三组对照：已知码载荷 /
// 状态载体 / 连接级错误。
func TestUpstreamStatusOf(t *testing.T) {
	t.Run("已知码载荷 ⇒ 码表状态（含包装）", func(t *testing.T) {
		pe := &sserelay.PayloadError{Message: "input too long", Code: "context_length_exceeded"}
		require.Equal(t, 400, upstreamStatusOf(pe), "已知码 ⇒ 400（不换号、不冷却）")
		require.Equal(t, 400, upstreamStatusOf(fmt.Errorf("relay: %w", pe)), "错误链上的载荷同样可取")
	})

	t.Run("状态载体 ⇒ 其状态（方法面与字段反射面）", func(t *testing.T) {
		require.Equal(t, http.StatusUnprocessableEntity,
			upstreamStatusOf(&fakeEnvelope{status: http.StatusUnprocessableEntity}), "StatusCode() 方法面")
		require.Equal(t, http.StatusBadGateway,
			upstreamStatusOf(&statusFieldCarrier{StatusCode: http.StatusBadGateway}),
			"StatusCode 字段（指针形态 = SDK *HTTPError 同形：字段而非方法，靠反射兜底）")
		require.Equal(t, http.StatusServiceUnavailable,
			upstreamStatusOf(statusFieldCarrier{StatusCode: http.StatusServiceUnavailable}), "值形态同样命中反射兜底")
	})

	t.Run("连接级/无状态 ⇒ 0", func(t *testing.T) {
		require.Zero(t, upstreamStatusOf(errors.New("failed to get reader: EOF")), "BASE 行为：连接级返 0")
		require.Zero(t, upstreamStatusOf(nil), "nil ⇒ 0（不 panic）")
	})

	t.Run("载荷无码/未知码 ⇒ 回落 statusOf", func(t *testing.T) {
		require.Zero(t, upstreamStatusOf(&sserelay.PayloadError{Message: "m"}), "无码载荷没有 StatusCode ⇒ 0")
		require.Zero(t, upstreamStatusOf(&sserelay.PayloadError{Message: "m", Code: "some_unknown_code"}),
			"未知码不在任何表里 ⇒ 落回 statusOf")
		require.Equal(t, http.StatusServiceUnavailable, upstreamStatusOf(statusCarryingPayload{err: errors.New("boom")}),
			"回落路径确实在问 statusOf（载体给 503）")
	})

	// 耗尽族的**已固化承载**：码在 `error.type`、`error.code` 为空。只看 `code` 会把它
	// 当未知码（未提交出口 502、已提交面 5xx），故 `typ` 回退只查耗尽族这一张已知表。
	t.Run("耗尽码落 error.type ⇒ 429", func(t *testing.T) {
		require.Equal(t, http.StatusTooManyRequests,
			upstreamStatusOf(&sserelay.PayloadError{Message: "m", Type: "usage_limit_reached"}),
			"耗尽族经 type 回退归 429（与 classifyStreamFailure 序 1 同源）")
		require.Equal(t, http.StatusTooManyRequests,
			upstreamStatusOf(&sserelay.PayloadError{Message: "m", Type: "Usage_Limit_Reached"}),
			"大小写不敏感（判据在 SDK 的那张表里）")

		// 反例：**普通限流码**落在 type 上**不**回退——`error.type` 不是可靠的分档源
		// （`{"type":"error","code":"invalid_request_error"}` 会退化成字面量 "error"），
		// 回退只覆盖有实证承载形状的耗尽族。这四码作为 `code` 时照旧 ⇒ 429（序 1）。
		for _, typ := range []string{"rate_limit", "rate_limit_exceeded", "rate_limit_error", "too_many_requests"} {
			require.Zero(t, upstreamStatusOf(&sserelay.PayloadError{Message: "m", Type: typ}),
				"普通限流码 %q 不参与 type 回退 ⇒ 仍是 BASE 的 5xx/0 口径", typ)
		}
	})

	t.Run("已知码 + 状态载体 ⇒ 码表状态优先", func(t *testing.T) {
		require.Equal(t, 400, upstreamStatusOf(statusCarryingPayload{err: &sserelay.PayloadError{
			Message: "m", Code: "cyber_policy",
		}}), "与 classifyStreamFailure 序 1 同一判据：码优先于 status")
	})
}

// inbandQuotaMsg / inbandQuotaFrame 配额族的**线上原文形状**（spec F2 实测）：
// `200 + event:error`，内层 `error.code` 是配额码、**无** status、无 Retry-After、
// 无 x-ratelimit-* 头。
const inbandQuotaMsg = "The ChatGPT user has reached their Subscription Sharing usage limit. " +
	"Ask the user to try again after their usage limit resets or use an API key instead."

const inbandQuotaFrame = `data: {"type":"error","error":{"code":"subscription_sharing_usage_limit_exceeded","message":"` +
	inbandQuotaMsg + `"}}` + "\n\n"

// TestStreamFailureQuotaCode 序 1 的**配额族**分档（spec-siwc-quota-error-semantics
// A5 / D2 / D3）：配额/限流族的每个码 ⇒ 429 档（`rule.Kind429`），不是 5xx。
//
// 为什么是 429 而不是 5xx/4xx（D3）：配额是账号级、可恢复的事实 ⇒ 换号有意义；
// 4xx 会让同一请求在别的账号上也被判"永久失败"，5xx 会把"限流"写成"上游坏了"。
//
// 码表**不手抄**：遍历 `sdkbridge.QuotaCodes()`（SDK 配额族的唯一转发面）——手抄一份
// 只会让 SDK 扩容时这里静默漏测。
func TestStreamFailureQuotaCode(t *testing.T) {
	codes := sdkbridge.QuotaCodes()
	require.NotEmpty(t, codes, "枚举为空 ⇒ 本用例空跑")
	for _, code := range codes {
		f := classifyStreamFailure(&sserelay.PayloadError{Message: inbandOverloadMsg, Code: code})
		require.Equalf(t, domain.Err429, f.ET, "配额码 %q 必须归 429（不是 5xx）", code)
		require.Equalf(t, rule.Kind429, f.Kind, "配额码 %q ⇒ Kind429（换号照旧；冷却走 seed-429，无 ResetAt ⇒ 30s）", code)
		require.Equalf(t, http.StatusTooManyRequests, f.Status, "码 %q 的状态来自 SDK 码表（唯一转发）", code)
		require.Contains(t, f.Message, inbandOverloadMsg, "message 仍取上游原文")
	}

	// 两族对照：同一载荷形状换成输入内容族仍是 4xx——分档没有互相污染（把配额族
	// 写成「所有已知码都 429」会让这一条红）。
	f := classifyStreamFailure(&sserelay.PayloadError{Message: inbandOverloadMsg, Code: "context_length_exceeded"})
	require.Equal(t, domain.Err4xx, f.ET)
	require.Equal(t, rule.Kind4xx, f.Kind)
	require.Equal(t, http.StatusBadRequest, f.Status)

	// 未提交出口是**同一判据、两处消费**（upstreamStatusOf）：那里也必须 429。
	require.Equal(t, http.StatusTooManyRequests,
		upstreamStatusOf(&sserelay.PayloadError{Message: inbandOverloadMsg, Code: "insufficient_quota"}),
		"未提交出口与归因共用同一张码表")
}

// TestStreamFailureUncommittedQuotaStatus 未提交出口的**客户端可见状态**（spec D7 /
// A6 / G5）：首帧即配额错误（零业务帧 ⇒ `streamExitUncommitted`）时，8 处出口把
// `upstreamStatusOf(err)` 交回 pipeline，耗尽收尾的 `passthroughStatus(then, lastCode)`
// 于是从 **502 变成 429**。这是本切片唯一的用户可见变化，所以三段都钉：判据面、
// 状态换算、真 Proxy 端到端。
func TestStreamFailureUncommittedQuotaStatus(t *testing.T) {
	// ① 判据面：未提交出口取到的上游状态。
	payload := &sserelay.PayloadError{
		Message: inbandQuotaMsg, Code: "subscription_sharing_usage_limit_exceeded",
	}
	upstream := upstreamStatusOf(payload)
	require.Equal(t, http.StatusTooManyRequests, upstream, "未提交出口：配额码 ⇒ 上游状态 429")
	require.Equal(t, http.StatusTooManyRequests, upstreamStatusOf(fmt.Errorf("relay: %w", payload)),
		"错误链上的载荷同样取得到")

	// ② 客户端可见状态：耗尽收尾的唯一公式。BASE 口径（码表未命中 ⇒ lastCode 0）是
	// 502 兜底；命中配额码后是 429 —— 502 → 429 就是 D7 的那条变化。
	require.Equal(t, http.StatusBadGateway, passthroughStatus(domain.RuleThen{}, 0),
		"BASE：零状态兜底 502（旧码表把配额码当未知码时用户看到的就是它）")
	require.Equal(t, http.StatusTooManyRequests, passthroughStatus(domain.RuleThen{}, upstream),
		"命中配额码 ⇒ 客户端 429")

	// ③ 端到端：真 Proxy 入口（AIRouter → HandleResponses）+ 假上游，首帧即配额错误。
	// 两个候选账号 ⇒ 顺带钉住 D3 的「429 换号照旧」（两跳都被尝试），客户端最终 429。
	t.Run("端到端：首帧配额错误 ⇒ 客户端 429 且换号照旧", func(t *testing.T) {
		testHealthSink.reset()
		up, u := newCodexScriptUpstream(t, inbandQuotaFrame)
		store := &captureLogStore{}
		p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
			map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10"), 20: codexPATExt(20, "pat-20")},
			up.URL, nil, nil, store)
		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()

		resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":true}`)
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.NoError(t, err)

		require.Equal(t, http.StatusTooManyRequests, resp.StatusCode,
			"未提交 + 配额码 ⇒ 客户端 429（BASE 是 502）；body=%q", body)
		// 普通 4xx 会在这个出口**终态**（不换号）；429 继续 failover —— 这是 D3 的
		// 「与 5xx 在换号上等价」的可执行证据。
		require.Equal(t, 2, u.attempts(), "429 ⇒ 继续换号（两跳都被尝试）")

		require.NoError(t, p.rec.Close(context.Background()))
		waitStoreLogs(t, store, 1)
		rows := storeRows(store)
		require.Equal(t, logTracks{usage: 0, errs: 1, abort: 0}, inbandTracks(rows),
			"未提交失败：usage_logs 0 行、err_logs 恰 1 行；rows=%+v", rows)
		row := inbandErrRow(t, rows)
		require.Equal(t, domain.Err429, row.ErrorType, "归因 429（不是 5xx）")
		require.Equal(t, http.StatusTooManyRequests, row.StatusCode, "落库状态 = 客户端可见状态")
		require.NotNil(t, row.ErrorMessage)
		require.Contains(t, *row.ErrorMessage, inbandQuotaMsg, "err_logs 必须含上游 message")
	})
}

// typOnlyExhaustionFrame 是 `usage_limit_reached` 的**实证承载**：码在 `error.type`，
// `error.code` 为空（spec §5.4）。它在流内失败面的结论必须与「码在 error.code」同档。
const typOnlyExhaustionFrame = `data: {"type":"error","error":{"type":"usage_limit_reached","message":"` +
	inbandQuotaMsg + `"}}` + "\n\n"

// TestStreamFailureExhaustionFace 耗尽族的**两面连带**（spec §4 / V8 ⑤）：`typ` 承载的
// 耗尽码在流内失败面 ⇒ ① `seed-429` 档（kind 429、文案 `rate limited`）②客户端
// `Retry-After: 1` ③`err_logs.error_type=429` 且 `commit_state=upstream_responded`
// ④该账号的 health 冷却目标 **≥ 10m**（相对下限，§5.3）。
//
// 为什么四段都要：①③ 是归因（429 而不是 5xx），② 是客户端可见的重试提示，④ 是
// 「耗尽族不只是换个码，还要把该账号按 10m 档压住」——只有 ④ 能把「码表命中」与
// 「冷却生效」连起来；`TestStreamFailureQuotaCode` 只管 ①，`sink_cooldown_floor_test.go`
// 只管 ④ 的精确等值，本条钉住两者在**真 Proxy 入口**上同时成立。
func TestStreamFailureExhaustionFace(t *testing.T) {
	// ① 判据面：typ 承载 ⇒ 与 code 承载同结论（`UpstreamStatusFrom` 的 typ 只查耗尽族）。
	f := classifyStreamFailure(&sserelay.PayloadError{Message: inbandQuotaMsg, Type: "usage_limit_reached"})
	require.Equal(t, domain.Err429, f.ET, "typ 承载的耗尽码同样归 429")
	require.Equal(t, rule.Kind429, f.Kind, "⇒ seed-429 档（不是 5xx）")
	require.Equal(t, http.StatusTooManyRequests, f.Status)

	// ②~④ 真 Proxy 入口：两个候选账号 ⇒ 顺带钉住 429 换号照旧。
	testHealthSink.reset()
	hr := newHealthReadback(t)
	up, u := newCodexScriptUpstream(t, typOnlyExhaustionFrame)
	store := &captureLogStore{}
	p, _ := newTestCodexRespProxy(t, credential.TypeCodexPAT,
		map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10"), 20: codexPATExt(20, "pat-20")},
		up.URL, nil, nil, store)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":true}`)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode,
		"typ 承载的耗尽码 ⇒ 客户端 429；body=%q", body)
	require.Equal(t, "1", resp.Header.Get("Retry-After"),
		"429 且无上游头 ⇒ fallback 1（applyPassthroughHeader 的既有语义）")
	require.Equal(t, 2, u.attempts(), "429 ⇒ 换号照旧（两跳都被尝试）")

	// ③ 落库面：错误明细一行、归因 429、提交态 upstream_responded（200 已到、零业务帧）。
	require.NoError(t, p.rec.Close(context.Background()))
	waitStoreLogs(t, store, 1)
	rows := storeRows(store)
	row := inbandErrRow(t, rows)
	require.Equal(t, domain.Err429, row.ErrorType)
	require.Equal(t, http.StatusTooManyRequests, row.StatusCode)
	require.NotNil(t, row.CommitState)
	require.Equal(t, CommitUpstreamResponded.String(), *row.CommitState,
		"上游 200 已到、零业务帧 ⇒ upstream_responded")

	// ④ 健康面：两个失败账号都按「不低于 10m」冷却（相对下限只延长，不缩短）。
	p.sched.FlushRules()
	floor := 10*time.Minute - 5*time.Second // 允许时钟抖动，不允许量级偏差
	for _, accountID := range []int64{10, 20} {
		states := hr.statesFor(t, accountID)
		require.Len(t, states, 1, "账号 %d 必须有一条 health 记录", accountID)
		for key, st := range states {
			require.Equal(t, scheduler.StateRetryAfter, st, "账号 %d 进冷却（RetryAfter 档）", accountID)
			require.NotEmpty(t, key.Quality)
		}
		for key, e := range hr.h.View() {
			if key.AccountID != accountID {
				continue
			}
			until := time.UnixMilli(e.ExpiresAt)
			require.GreaterOrEqualf(t, until.Sub(time.Now()), floor,
				"耗尽族冷却目标必须 ≥10m（实际 %s）", until.Sub(time.Now()))
		}
	}
}

// TestStreamFailureHealth 归因 → 健康事件：kind/status/message 单一口径；不投递
// 健康（Kind 零值，序 0c）⇒ nil。
func TestStreamFailureHealth(t *testing.T) {
	f := streamFailure{Status: 429, ET: domain.Err429, Kind: rule.Kind429, Message: "rate limited"}
	h := streamFailureHealth(f)
	require.NotNil(t, h)
	require.Equal(t, rule.Kind429, h.Kind)
	require.Equal(t, 429, h.Status, "归因状态透传到规则事件（§4）")
	require.Equal(t, "rate limited", h.ErrorMessage)
	require.False(t, h.Retryable, "Retryable 由观测点按矩阵填，归因不预设")

	require.Nil(t, streamFailureHealth(streamFailure{ET: domain.ErrAbort}),
		"客户端侧结束不投递健康事件（Kind 零值 ⇒ nil）")
}

// G12（spec §3.1 反例门禁）：同一条写失败分别由**网关流预算**与**客户端自己的
// deadline** 触发，类别必须相反（timeout vs abort）。
//
// 旧实现只看 `ctx.Err() == context.DeadlineExceeded`，两者都落 network ⇒ 客户端
// 自己的期限被错记成上游问题（本用例第二段在旧实现上必红）。
func TestStreamFailureGatewayVsClientDeadline(t *testing.T) {
	cause := errors.New("write: broken pipe")

	// 段 1：网关预算到期（caller 用 WithTimeoutCause 注入的哨兵）。
	gwCtx, gwCancel := context.WithTimeoutCause(context.Background(), 0, errGatewayUpstreamTimeout)
	defer gwCancel()
	<-gwCtx.Done()
	f := streamFailureOf(gwCtx, streamExitWriteFailed, cause, "")
	require.Equal(t, domain.ErrTimeout, f.ET, "网关预算到期 ⇒ timeout（上游在预算内未产出）")
	require.Equal(t, rule.KindTimeout, f.Kind, "timeout 带独立 kind ⇒ seed-timeout 命中")
	require.Equal(t, msgUpstreamTimeoutNoOutput, f.Message, "§3.2：落可读文案，不落库内部文本")

	// 段 2：客户端请求 ctx 自己的 deadline 到期（无哨兵）⇒ abort，绝不 network。
	clCtx, clCancel := context.WithTimeout(context.Background(), 0)
	defer clCancel()
	<-clCtx.Done()
	g := streamFailureOf(clCtx, streamExitWriteFailed, cause, "")
	require.Equal(t, domain.ErrAbort, g.ET,
		"客户端自己的 deadline ⇒ abort（旧实现记 network = 把客户端期限当上游故障）")
	require.Zero(t, g.Kind, "abort 不投递健康事件")
	require.NotEqual(t, f.ET, g.ET, "两个 deadline 的类别必须相反")

	// 段 3：无 ctx 期限的真实下行断裂 ⇒ 仍是 abort（0c）。
	h := streamFailureOf(context.Background(), streamExitWriteFailed, cause, "")
	require.Equal(t, domain.ErrAbort, h.ET, "序 0c：客户端侧结束")
	require.Zero(t, h.Kind, "0c 不投递健康事件")

	// 已提交出口回到序 1–5。
	i := streamFailureOf(context.Background(), streamExitCommitted, &fakeEnvelope{status: http.StatusBadGateway}, "")
	require.Equal(t, domain.Err5xx, i.ET, "已提交出口回到序 1–5")
	require.Equal(t, http.StatusBadGateway, i.Status)
}

// TestUserFacingFailureMessage §3.2：abort / timeout 的 error_message 必须是可读
// 文案（禁止库内部文本），其余类别保持 causeMessage 的既有口径（上游原文优先）。
func TestUserFacingFailureMessage(t *testing.T) {
	internal := errors.New("failed to get reader: failed to read frame header: EOF")

	for _, et := range []domain.ErrorType{domain.ErrAbort, domain.ErrTimeout} {
		got := userFacingFailureMessage(et, internal)
		require.NotNil(t, got, "abort/timeout 恒有可读文案（不留 NULL）")
		require.NotContains(t, *got, "failed to get reader", "et=%s: 禁止库内部文本", et)
	}
	require.Equal(t, msgClientAbortedBeforeDone, *userFacingFailureMessage(domain.ErrAbort, internal))
	require.Equal(t, msgUpstreamTimeoutNoOutput, *userFacingFailureMessage(domain.ErrTimeout, internal))

	// 其余类别不归一（上游信封原文照旧）。
	payload := &sserelay.PayloadError{Type: "server_error", Message: inbandOverloadMsg}
	require.Equal(t, inbandOverloadMsg, *userFacingFailureMessage(domain.Err5xx, payload))
	require.Nil(t, userFacingFailureMessage(domain.Err5xx, nil), "无原因 ⇒ NULL")
}

// TestQuotaCooldownFloor 相对冷却下限的**唯一判据**（§5.3）：耗尽族 ⇒ 10m，普通限流码
// 与空码 ⇒ nil（规则档位说了算，仍是 `seed-429` 的 30s 兜底）。
//
// 两族的分界由 SDK 的耗尽族枚举回答（`sdkbridge.IsQuotaExhaustion`），宿主不持有码集：
// 这条用例因此同时是「下限不会误伤普通限流」与「宿主没偷偷复制一份码表」的证据——
// 把 `quotaCooldownFloor` 换成自己的码集，SDK 那边扩码时这里会先红。
func TestQuotaCooldownFloor(t *testing.T) {
	exhausted := sdkbridge.QuotaExhaustionCodes()
	require.NotEmpty(t, exhausted, "耗尽族枚举必须可遍历（跨仓门禁与本用例都靠它）")

	for _, code := range exhausted {
		floor := quotaCooldownFloor(code, "")
		require.NotNil(t, floor, "耗尽码 %q 必须带下限", code)
		require.Equal(t, 10*time.Minute, *floor, "耗尽码 %q 的下限是 10m", code)
	}

	// 普通限流四码：**不是**耗尽族 ⇒ 无下限（30s 兜底是对的，它们通常秒级恢复）。
	for _, code := range []string{"rate_limit", "rate_limit_exceeded", "rate_limit_error", "too_many_requests"} {
		require.Nil(t, quotaCooldownFloor(code, ""), "普通限流码 %q 不加重限：它确实是瞬态的", code)
	}

	require.Nil(t, quotaCooldownFloor("", ""), "空码 ⇒ 无下限（不猜）")
	require.Nil(t, quotaCooldownFloor("some_unknown_code", "error"), "表外码 ⇒ 无下限")

	// typ 通道与归因同源：码在 error.type 时同样要下限。
	require.Equal(t, 10*time.Minute, *quotaCooldownFloor("", "usage_limit_reached"),
		"耗尽码落 error.type 时同样带下限（与 UpstreamStatusFrom 的 typ 回退同源）")
	require.Nil(t, quotaCooldownFloor("", "rate_limit_error"), "普通限流码在 type 上不触发下限")

	// 未提交出口的取值器：传输层失败 / 真实 429 响应没有载荷码 ⇒ nil（守卫路径的
	// `*HTTPError.Code` 来源由 `TestSIWCFirstFrameGuardCooldownFloor` 在真 Proxy 上钉住）。
	require.Nil(t, quotaCooldownFloorOf(errors.New("connection reset")), "传输层失败没有码这个事实")
	require.Equal(t, 10*time.Minute, *quotaCooldownFloorOf(&sserelay.PayloadError{Type: "insufficient_quota"}),
		"错误链上的载荷照常取下限")
}
