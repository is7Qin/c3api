// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 「终态前结束」的归因门禁（spec ws-close-truth §3 D2/D3、§4 A8/A9）。
//
// 一条原则取代码表：
//   - 已交付真实内容 ⇒ 连接级（ErrNetwork / Kind 0，不投递健康）；
//   - 零内容 ⇒ 上游责任（Err5xx / Kind5xx，种子 10m）。
//
// 关闭码只是**事实**：它只进可读文案（closeWord），reason 只进进程日志。码→归因/
// 冷却的映射不进 Go——要按码加重惩罚请在控制台加规则（`error_message_contains`）。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/coder/websocket"
	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
)

// truncationReason 上游可控的关闭 reason（真实过载文案：含小写 "overload"，正是
// seed-5xx-503-overload 的匹配词——它绝不能进 message，否则 10m 冷却会静默消失）。
const truncationReason = "Our servers are currently overloaded. Please try again later."

// TestTruncationTextTruthTable A8：四条 Error() 文案逐字相等 + 两条归因档位。
func TestTruncationTextTruthTable(t *testing.T) {
	for _, tc := range []struct {
		content bool
		code    int
		want    string
	}{
		{true, 1011, "上游在终态前结束（ws close 1011；已交付内容）"},
		{false, 1011, "上游在终态前结束（ws close 1011；未交付内容）"},
		{true, 0, "上游在终态前结束（无关闭码；已交付内容）"},
		{false, 0, "上游在终态前结束（无关闭码；未交付内容）"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			e := &streamTruncated{content: tc.content, code: tc.code}
			require.Equal(t, tc.want, e.Error(), "外壳与括注只由 streamTruncated.Error() 组装")
		})
	}

	// closeWord 只产码词（不含外壳、不含括号），contentWord 只产交付措辞。
	require.Equal(t, "ws close 1011", closeWord(1011))
	require.Equal(t, "ws close 1000", closeWord(1000), "正常关闭也是事实，不放行特例")
	require.Equal(t, "无关闭码", closeWord(0))
	require.Equal(t, "已交付内容", contentWord(true))
	require.Equal(t, "未交付内容", contentWord(false))

	// 归因表两行：content ⇒ 连接级（Kind 0 不投递健康）；零内容 ⇒ 上游责任 5xx。
	after := classifyTruncation(true)
	require.Equal(t, domain.ErrNetwork, after.ET)
	require.Zero(t, after.Kind, "已交付内容 ⇒ Kind 0（不投递健康事件）")
	require.Equal(t, "上游在终态前结束（无关闭码；已交付内容）", after.Message)

	none := classifyTruncation(false)
	require.Equal(t, domain.Err5xx, none.ET)
	require.Equal(t, rule.Kind5xx, none.Kind)
	require.Equal(t, "上游在终态前结束（无关闭码；未交付内容）", none.Message)

	// 关闭码进文案，reason 永不进——即便它含规则匹配词。
	msg := (&streamTruncated{content: false, code: 1011}).Error()
	require.Contains(t, msg, "ws close 1011")
	require.NotContains(t, msg, "overloaded", "reason 只进进程日志（D3）")
}

// TestClassifyStreamFailureTruncationCarriesCloseCodeOnly A8/A9：SDK 的「终态前
// 关闭」事实进归因时只剩**码词**，reason 不参与任何结论。
func TestClassifyStreamFailureTruncationCarriesCloseCodeOnly(t *testing.T) {
	closed := &codexsdk.WSClosedBeforeTerminal{Code: 1011, Reason: truncationReason}

	// 未包装的 SDK 事实（转换子车道按设计不产截断错误 `*streamTruncated`）：码只影响文案，内容交付
	// 事实缺失 ⇒ 按「已交付内容」fail-safe（I7：不可错罚健康账号）。
	f := classifyStreamFailure(closed)
	require.Equal(t, domain.ErrNetwork, f.ET)
	require.Zero(t, f.Kind, "内容事实缺失 ⇒ fail-safe 走连接级，不冷却账号")
	require.Equal(t, "上游在终态前结束（ws close 1011；已交付内容）", f.Message)
	require.NotContains(t, f.Message, "overloaded", "reason 不得进 error/health message")

	// 车道包装后的形态（含 content 事实）：码仍只影响文案。
	wrapped := &streamTruncated{content: false, code: 1011}
	f = classifyStreamFailure(wrapped)
	require.Equal(t, domain.Err5xx, f.ET)
	require.Equal(t, rule.Kind5xx, f.Kind)
	require.Equal(t, "上游在终态前结束（ws close 1011；未交付内容）", f.Message)

	// errors.As 必须穿透包装（适配层判据与归因共用同一结论）。三元组是唯一判据：
	// 布尔谓词 IsWSClosedBeforeTerminal 已删除（生产引用为 0）。
	code, reason, ok := sdkbridge.WSCloseBeforeTerminal(fmt.Errorf("stream body: %w", closed))
	require.True(t, ok)
	require.Equal(t, 1011, code)
	require.Equal(t, truncationReason, reason, "reason 取得到（只落进程日志），但不进文案")
}

// TestTruncationDoesNotSwallowRequestLevelTooLarge I4（前半）：1009 是**请求级**
// 确定性事实（请求帧超过上游宣告上限），不能被截断收口吞掉——否则 pipeline 的
// `IsWSMessageTooLarge` 早退失效（lazy HTTP 回退判据与 400 映射都会消失，于是
// 一次客户端过错被记成账号的网络故障）。
func TestTruncationDoesNotSwallowRequestLevelTooLarge(t *testing.T) {
	tooLarge := fmt.Errorf("ws send: %w", codexsdk.ErrWSMessageTooLarge)
	require.True(t, sdkbridge.IsWSMessageTooLarge(tooLarge))

	for _, content := range []bool{true, false} {
		closed, diag := truncationCause(tooLarge, content)
		require.Nil(t, closed, "1009 不得被收成截断：请求级事实必须原样上抛给 pipeline")
		require.Zero(t, diag)
	}

	// 对照：真正的「终态前关闭」事实才收成截断（关闭码原样进文案）。
	closed, _ := truncationCause(&codexsdk.WSClosedBeforeTerminal{Code: 1009}, true)
	require.NotNil(t, closed)
	require.Contains(t, closed.Error(), "ws close 1009")
}

// TestTruncationReasonOnlyInProcessLog D3：reason 只落**进程日志**（debug 面），
// message 只带码词。理由：未提交路径的规则事件 message 取 err.Error() 原文，而
// seed-5xx-503-overload 的 `error_message_contains: "overload"` 会把上游 reason
// 当策略输入——冷却静默消失、客户端拿到上游原文。
func TestTruncationReasonOnlyInProcessLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "proxy.log")
	logger, err := logx.New("debug", logPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = logger.Close() })

	wrapped, diag := truncationCause(&codexsdk.WSClosedBeforeTerminal{Code: 1011, Reason: truncationReason}, false)
	require.NotNil(t, wrapped)
	require.NotContains(t, wrapped.Error(), "overloaded", "截断文案只含码词，不含 reason")
	raw, err := os.ReadFile(logPath)
	require.NoError(t, err)
	require.Empty(t, raw, "提取关闭码不得提前触发诊断")

	diag.debug(logger)
	require.NoError(t, logger.Sync())
	raw, err = os.ReadFile(logPath)
	require.NoError(t, err)
	text := string(raw)
	require.Contains(t, text, "upstream ws closed before terminal", "关闭事实必须有进程日志痕迹")
	require.Contains(t, text, `"ws_close_code":1011`)
	require.Contains(t, text, truncationReason, "reason 落在 debug 面（唯一去处）")
}

// TestZeroStatusFailureClassNeverReturnsKindOKForTruncation A9（N1 回归）：
// 未提交路径的截断恒 5xx/Kind5xx，**不读 .content、永不返回 Kind 0**。
//
// `0 == rule.KindOK`：pipeline 的零状态分支会把它当 ok 事件投递 / 让 Classify
// 返回空 then（于是 SDK 内部错误原文被写给客户端，反模式 #7）。
func TestZeroStatusFailureClassNeverReturnsKindOKForTruncation(t *testing.T) {
	cases := []struct {
		name  string
		cause error
	}{
		{"截断（已交付内容）", &streamTruncated{content: true}},
		{"截断（未交付内容）", &streamTruncated{content: false}},
		{"SDK 关闭事实", &codexsdk.WSClosedBeforeTerminal{Code: 1011, Reason: truncationReason}},
		{"包装后的截断", fmt.Errorf("…: %w", &streamTruncated{content: true})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			et, kind := zeroStatusFailureClass(tc.cause)
			require.Equal(t, domain.Err5xx, et, "未提交 = 客户端零内容 ⇒ 上游责任")
			require.Equal(t, rule.Kind5xx, kind)
			require.NotZero(t, kind, "Kind 0 == rule.KindOK：未提交路径绝不允许（pipeline 会当 ok 事件投递）")
		})
	}

	// 对照：既有两档不受影响（预算到期 ⇒ timeout；其余零状态 ⇒ network）。
	et, kind := zeroStatusFailureClass(errGatewayUpstreamTimeout)
	require.Equal(t, domain.ErrTimeout, et)
	require.Equal(t, rule.KindTimeout, kind)
	et, kind = zeroStatusFailureClass(io.ErrUnexpectedEOF)
	require.Equal(t, domain.ErrNetwork, et)
	require.Equal(t, rule.KindNetwork, kind)
}

// TestZeroStatusFailureClassNormalizationFollowsBudget A-N3 次序回归：SDK 关闭事实
// 的归一化必须发生在**网关预算判定之后**（`normalizeTruncation` 的调用位置）。
//
// 反例即最易踩的写法——把归一化提到函数入口：`markGatewayBudget` 包住的那条
// **SDK 原始事实**会被换成一条**不带原始错误链**的 `*streamTruncated`，预算哨兵随之
// 消失 ⇒ 该段从 timeout（seed-timeout 10m，上游零产出）翻成 5xx（罚上游故障），
// I2 的「网关预算 > 截断」被静默推翻。判别性全在第二段（第一段是已归一化形态，
// 归一化遇到 `*streamTruncated` 会原样返回、哨兵不丢；两段一起钉住「只归一化一次、
// 且不抢在序 0b 之前」）。
func TestZeroStatusFailureClassNormalizationFollowsBudget(t *testing.T) {
	// 与 caller 相同的注入形态：WithTimeoutCause + 预算哨兵（0 期限 ⇒ 立即到期）。
	gwCtx, gwCancel := context.WithTimeoutCause(context.Background(), 0, errGatewayUpstreamTimeout)
	defer gwCancel()
	<-gwCtx.Done()

	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"预算标记 + 已归一化截断", markGatewayBudget(gwCtx, &streamTruncated{content: false})},
		{"预算标记 + SDK 原始关闭事实", markGatewayBudget(gwCtx, &codexsdk.WSClosedBeforeTerminal{Code: 1011, Reason: truncationReason})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, tc.cause, errGatewayUpstreamTimeout, "预算哨兵必须在错误链上")
			et, kind := zeroStatusFailureClass(tc.cause)
			require.Equal(t, domain.ErrTimeout, et, "序 0b（网关预算）优先于 0b''（截断）")
			require.Equal(t, rule.KindTimeout, kind, "落 seed-timeout（10m），不是 seed-5xx")
		})
	}

	// 对照：没有预算标记时两者仍归 5xx（归一化照旧生效，次序约束没削弱 0b''）。
	for _, cause := range []error{
		&streamTruncated{content: false},
		&codexsdk.WSClosedBeforeTerminal{Code: 1011, Reason: truncationReason},
	} {
		et, kind := zeroStatusFailureClass(cause)
		require.Equal(t, domain.Err5xx, et)
		require.Equal(t, rule.Kind5xx, kind)
	}
}

// newWSCloseBeforeTerminalUpstream 收到真实 response.create 后按脚本下发若干帧，
// 随后以指定码 + reason 关闭——「上游把失败表达成关闭连接」的可编程形态
// （真实上游实测：账号 260 的 ws 车道在 0.7–3.0s 内被关闭）。
//
// 预热帧按官方上游应答（SDK HTTP→WS 预热），不进脚本、不触发关闭。
func newWSCloseBeforeTerminalUpstream(t *testing.T, code websocket.StatusCode, reason string, frames ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" && r.URL.Path != "/backend-api/codex/responses" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
			CompressionMode: websocket.CompressionContextTakeover,
		})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, msg, rerr := c.Read(context.Background())
			if rerr != nil {
				return
			}
			if isPrewarmFrame(msg) {
				if err := writePrewarmResponse(c, typ); err != nil {
					return
				}
				continue
			}
			for _, f := range frames {
				if err := c.Write(context.Background(), typ, []byte(f)); err != nil {
					return
				}
			}
			_ = c.Close(code, reason)
			return
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestTruncationWithoutContentIsUpstreamResponsibility A9（端到端）：上游零帧即以
// 1011 + 过载 reason 关闭 ⇒ 未提交截断 ⇒ 5xx/10m，客户端文案由规则给出
// （`Upstream request failed`），reason 与 SDK 原文一律不出现在客户端面。
//
// 判别性：若截断文案里带上 reason，`seed-5xx-503-overload`（p16，全透不惩罚）会
// 抢先命中——冷却静默消失、客户端拿到上游原文。本用例同时断言「有冷却动作」与
// 「文案不含 overloaded」，两条都只能在同一实现下成立。
func TestTruncationWithoutContentIsUpstreamResponsibility(t *testing.T) {
	testHealthSink.reset()
	up := newWSCloseBeforeTerminalUpstream(t, websocket.StatusInternalError, truncationReason)
	store := &captureLogStore{}
	p, _ := newWSErrProxy(t, up.URL, map[int64]*domain.AccountExt{10: codexPATExt(10, "pat-10")}, store)
	pinWSRoute(p, 10)
	srv := httptest.NewServer(AIRouter(p))
	defer srv.Close()

	resp := postResponses(t, srv, `{"model":"gpt-4o","input":"hi","stream":true}`)
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	require.NoError(t, err)
	text := string(body)

	require.Equal(t, http.StatusBadGateway, resp.StatusCode, "零帧截断耗尽 ⇒ 502；body=%q", text)
	require.Contains(t, text, "Upstream request failed", "客户端文案由命中规则给出（seed-5xx）；body=%q", text)
	require.NotContains(t, text, "overloaded", "reason 只进进程日志（D3）；body=%q", text)
	require.NotContains(t, text, "codexsdk", "SDK 内部原文不得透给客户端（反模式 #7）；body=%q", text)

	// 冷却动作存在 ⇒ 命中的是 seed-5xx（p20，10m），不是 seed-5xx-503-overload
	// （p16 的 Then 为空 ⇒ 不惩罚、无动作）。多轮 attempt 都可能投递，全查一遍。
	p.sched.FlushRules()
	events := testHealthSink.eventsFor(10)
	require.NotEmpty(t, events, "未提交截断必须投递 5xx 健康事件（否则账号不会被冷却）")
	for _, ev := range events {
		require.Equal(t, rule.Kind5xx, ev.kind)
		require.Nil(t, ev.status, "上游没给 HTTP 状态 ⇒ 规则事件无 status（零状态截断不合成状态码）")
		require.NotNil(t, ev.action.DurationMs, "种子规则给出的是固定冷却时长")
		require.Equal(t, int64(600000), *ev.action.DurationMs,
			"落 seed-5xx（10m），不是 seed-network（5s）也不是全透")
	}

	// 直接问规则引擎：同一 (kind, message) 的落点。对照行把 reason 拼回去，证明本
	// 用例有鉴别力（拼上 reason 就落 p16 全透 ⇒ 无动作）。
	msg := (&streamTruncated{content: false, code: 1011}).Error()
	then, punish, _ := p.sched.Classify(rule.Event{AccountID: 10, Kind: rule.Kind5xx, ErrorMessage: msg})
	require.True(t, punish, "截断文案必须落 seed-5xx（有惩罚）")
	require.NotNil(t, then.Throttle)
	require.Equal(t, int64(600000), *then.Throttle.DurationMs)
	require.NotNil(t, then.CustomMessage)
	require.Equal(t, "Upstream request failed", *then.CustomMessage)

	then, punish, _ = p.sched.Classify(rule.Event{AccountID: 10, Kind: rule.Kind5xx, ErrorMessage: msg + " " + truncationReason})
	require.False(t, punish, "对照：文案里带 reason 会落 seed-5xx-503-overload（全透）⇒ 冷却消失")
	require.Nil(t, then.Throttle)
	require.Nil(t, then.CustomMessage, "对照：过载规则全透，客户端会拿到上游原文")
}
