// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 通用上游拒绝观测（spec `siwc-platform-input-normalization` §3.2.2 / V7）的验收
// 用例：
//   - 日志面契约（固定文案字面量、精确键集、逐字段上限）；
//   - 限频键 `(template_id, format, up_code)` 与 `up_code` 的复制+截断；
//   - 四个上游自由文本字段（`up_message`/`up_code`/`up_type`/`up_param`）的脱敏
//     （四条回显来源 + 整份日志文件面）与 `up_code`/`up_type`/`up_param` 的 64 rune
//     上限；**脱敏先于截断**（key 跨字段上限时的前缀泄漏回归，见
//     `...RedactBeforeTruncate`）；
//   - 指纹有界（distinct/深度/节点上限 ⇒ `req_shape_trunc`；深度上限处**只有值仍
//     是容器**才置 `trunc`，对象成员与数组元素同判）与客户端内容面豁免
//     （`metadata`/`client_metadata`/`turn_metadata`/`*.properties` 子树整体不下探：
//     不占节点/深度预算、不置 `trunc`）；
//   - 四条车道（responses 直连 / chat→responses 转换 / gemini 原生 / search）各
//     一条且钉住 `format`/`route_format`，并钉住落点回归（4xx 不可计费 ⇒ 零
//     `usage_logs` 行、`attempt_logs` 恰一行带 latency）；直连车道另有一格
//     **车道级脱敏**（真实夹具账号 key 被上游回显 ⇒ 日志只剩 `[redacted]`），钉住
//     `pipeline.go` 传对 `upstreamKeyOf(sel)`；
//   - siwc 平台面拒绝形状只作为**数据**出现（无专用分支）；
//   - WS 车道结构性零输出（`len(body) > 0` 判据）——**真派发**后再断言，否则用例
//     恒绿（只拨号不写首帧 = 一次 attempt 都没发生）。
//
// 进程级限频表是全局状态：每个子用例开头 `resetUpstreamRejectGate`（同包测试
// 串行，t.Parallel=0），并尽量用唯一 template_id/up_code 做第二道隔离。

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

// wantUpstreamRejectWarnMessage 是日志面固定文案的**字面量**断言源：故意不从生产
// 常量 `upstreamRejectWarnMessage` 取（否则改生产文案时测试会跟着绿）。
const wantUpstreamRejectWarnMessage = "upstream rejected request; request shape fingerprint recorded"

// upstreamRejectObservedKeys 观测行的完整键集（caller/level/msg/ts + 15 个字段）。
// 键集是日志面契约：新增/删除字段必须同提交改这里。
var upstreamRejectObservedKeys = []string{
	"caller", "level", "msg", "ts",
	"request_id", "format", "route_format", "account_id", "template_id", "quality_lane",
	"up_status", "up_code", "up_type", "up_param", "up_message",
	"req_top_keys", "req_type_hist", "req_key_hist", "req_shape_trunc",
}

// resetUpstreamRejectGate 清空进程级限频表（子用例隔离用；同包测试串行）。
func resetUpstreamRejectGate() {
	upstreamRejectGate.Range(func(k, _ any) bool {
		upstreamRejectGate.Delete(k)
		return true
	})
}

// rejectWarnFixture 观测用例的日志面夹具：warn 级临时文件 logger + 记录读取。
type rejectWarnFixture struct {
	logger *logx.Logger
	path   string
}

func newRejectWarnFixture(t *testing.T) *rejectWarnFixture {
	t.Helper()
	logger, out := newPatchWarnLogger(t)
	return &rejectWarnFixture{logger: logger, path: out}
}

// attach 把 logger 挂到夹具代理上：生产 logger 在构造期注入（`New` 的第六参），
// 测试夹具构造完再挂——避免为一条观测给每个既有夹具加形参。
func (f *rejectWarnFixture) attach(p *Proxy) *Proxy {
	p.log = f.logger
	return p
}

// records 排空并解析 WARN 行。
func (f *rejectWarnFixture) records(t *testing.T) []map[string]any {
	t.Helper()
	require.NoError(t, f.logger.Sync())
	return warnLogRecords(t, f.path)
}

// TestUpstreamRejectObserveLogContract 日志面契约：固定文案 + 精确键集 + 上游字段
// + 指纹 + 「不出现请求内容」。
func TestUpstreamRejectObserveLogContract(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}

	// 请求体：responses 形（协议转换后的形状），带客户端内容容器（`metadata` 与
	// tools parameters 的 `properties`）——两者都不得进日志。
	const body = `{"model":"gpt-4o","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"function_call","name":"f","arguments":"{\"patient_id\":\"p-42\"}"}],` +
		`"metadata":{"secret_marker":"user-private"},"store":false,"stream":true}`
	// 上游拒绝体：siwc 平台面的 `subscription_sharing_unsupported_capability` 形状，
	// message 里带换行（必须被压平）。
	const respBody = `{"error":{"code":"subscription_sharing_unsupported_capability",` +
		`"message":"User subscription sharing currently supports only text, image, and file messages.\n` +
		`Remove unsupported input items.","param":"input","type":"invalid_request_error"}}`

	p.observeUpstreamReject("req-obs-1", domain.FormatOpenAIResponses, "", 42, 7, "",
		api.AttemptLanePrimary, 400, []byte(body), []byte(respBody), nil)

	recs := fx.records(t)
	require.Len(t, recs, 1, "一次 4xx attempt ⇒ 恰一条 WARN")
	rec := recs[0]
	require.Equal(t, wantUpstreamRejectWarnMessage, rec["msg"], "固定文案是日志面契约（字面量断言）")
	require.Equal(t, "warn", rec["level"])
	require.Len(t, rec, len(upstreamRejectObservedKeys), "日志行键集精确（多一个少一个都是契约变更）")
	for _, k := range upstreamRejectObservedKeys {
		require.Contains(t, rec, k, "缺字段 %s", k)
	}

	require.Equal(t, "req-obs-1", rec["request_id"])
	require.Equal(t, "openai-responses", rec["format"])
	require.Equal(t, "openai-responses", rec["route_format"], "routeFormat 为空 ⇒ 回落 format")
	require.Equal(t, float64(42), rec["account_id"])
	require.Equal(t, float64(7), rec["template_id"])
	require.Equal(t, "primary", rec["quality_lane"], "quality_lane = attempt.Lane")
	require.Equal(t, float64(400), rec["up_status"])
	require.Equal(t, "subscription_sharing_unsupported_capability", rec["up_code"])
	require.Equal(t, "invalid_request_error", rec["up_type"])
	require.Equal(t, "input", rec["up_param"])
	require.Equal(t, "User subscription sharing currently supports only text, image, and file messages. "+
		"Remove unsupported input items.", rec["up_message"], "控制字符/换行压平成空格")
	require.False(t, rec["req_shape_trunc"].(bool), "浅请求体不触发截断")

	// 指纹：顶层键排序、type 直方图、成员名直方图。
	require.Equal(t, "input,metadata,model,store,stream", rec["req_top_keys"])
	typeHist := rec["req_type_hist"].(string)
	require.Contains(t, typeHist, "function_call=1", "responses item 类型进 type 直方图：%s", typeHist)
	require.Contains(t, typeHist, "input_text=1")
	require.Contains(t, typeHist, "message=1")
	keyHist := rec["req_key_hist"].(string)
	require.Contains(t, keyHist, "content=1")
	require.Contains(t, keyHist, "role=1")

	// 「绝不出现请求内容」：客户端内容容器的键名/值都不得进日志。
	raw, err := os.ReadFile(fx.path)
	require.NoError(t, err)
	for _, leak := range []string{"secret_marker", "user-private", "patient_id", "p-42"} {
		require.NotContains(t, string(raw), leak, "WARN 不得打印客户端内容（%s）", leak)
	}
}

func TestUpstreamRejectObserveToolInput(t *testing.T) {
	// 实参的直接成员是深度 6 的标量，不能靠深度裁剪隐藏泄漏或节点超限。
	var large strings.Builder
	for i := range 20001 {
		large.WriteString(`"k` + strconv.Itoa(i) + `":0,`)
	}
	for _, tc := range []struct{ name, content, want string }{
		{"type first", `{"type":"tool_use","input":{"type":"private_value"}}`, "tool_use=1"},
		{"input first", `{"input":{"type":"private_value"},"type":"tool_use"}`, "tool_use=1"},
		{"large input", `{"type":"tool_use","input":{` + large.String() + `"type":"private_value"}},{"type":"text"}`, "text=1,tool_use=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetUpstreamRejectGate()
			fx := newRejectWarnFixture(t)
			p := &Proxy{log: fx.logger}
			body := []byte(`{"messages":[{"content":[` + tc.content + `]}]}`)
			p.observeUpstreamReject("req-tool", domain.FormatAnthropic, "", 42, 8, "",
				api.AttemptLanePrimary, 400, body, []byte(`{"error":{"code":"bad_tool"}}`), nil)

			recs := fx.records(t)
			require.Len(t, recs, 1)
			logBytes, err := os.ReadFile(fx.path)
			require.NoError(t, err)
			require.NotContains(t, string(logBytes), "private_value")
			require.Equal(t, tc.want, recs[0]["req_type_hist"])
			require.Equal(t, false, recs[0]["req_shape_trunc"])
		})
	}
}

func TestUpstreamRejectObserveOwnedFingerprint(t *testing.T) {
	b := []byte(`{"input":[{"type":"message","content":[{"type":"input_text"}]},{"type":"function_call_output","output":[{"type":"input_image"}]}]}`)
	top, types, keys, cut := upstreamRejectFingerprint(b)
	clear(b)
	require.Equal(t, "input", top)
	require.Equal(t, "function_call_output=1,input_image=1,input_text=1,message=1", types)
	require.Equal(t, "content=1,input=1,output=1,type=2", keys)
	require.False(t, cut)
}

func TestUpstreamRejectObserveGateConcurrent(t *testing.T) {
	var gate sync.Map
	startTime := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	const minute = int64(time.Minute)
	for i := range 32 {
		key := upstreamRejectGateKey{templateID: int64(i + 1), format: domain.FormatOpenAIResponses, upCode: "test"}
		for _, now := range []int64{startTime, startTime + minute} {
			start := make(chan struct{})
			var ready, done sync.WaitGroup
			var wins atomic.Int32
			ready.Add(24)
			for range 24 {
				done.Go(func() {
					ready.Done()
					<-start
					if claimWarn(&gate, key, now, int64(upstreamRejectWarnInterval)) {
						wins.Add(1)
					}
				})
			}
			ready.Wait()
			close(start)
			done.Wait()
			require.Equal(t, int32(1), wins.Load(), "template=%d, now=%d", key.templateID, now)
			require.False(t, claimWarn(&gate, key, now+minute-1, int64(upstreamRejectWarnInterval)))
		}
	}
}

func TestUpstreamRejectObserveWarnSuppressionAllocs(t *testing.T) {
	var rejects, patches sync.Map
	reject := upstreamRejectGateKey{templateID: 1, format: domain.FormatOpenAIResponses, upCode: "test"}
	patch := bodyPatchWarnKey{templateID: 1, format: domain.UpstreamPathResponses}
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC).UnixNano()
	require.True(t, claimWarn(&rejects, reject, now, int64(upstreamRejectWarnInterval)))
	require.True(t, claimWarn(&patches, patch, now, int64(bodyPatchWarnInterval)))
	require.Zero(t, testing.AllocsPerRun(1000, func() {
		claimWarn(&rejects, reject, now+1, int64(upstreamRejectWarnInterval))
		claimWarn(&patches, patch, now+1, int64(bodyPatchWarnInterval))
	}))
}

func BenchmarkUpstreamRejectGateSuppressed(b *testing.B) {
	b.Cleanup(upstreamRejectGate.Clear)
	upstreamRejectGateAllow(1, domain.FormatOpenAIResponses, "test")
	for b.Loop() {
		upstreamRejectGateAllow(1, domain.FormatOpenAIResponses, "test")
	}
}

func BenchmarkUpstreamRejectFingerprint(b *testing.B) {
	for _, tc := range []struct{ name, body string }{
		{"small", `{"type":"message"}`},
		{"1MiB", `{"type":"message","text":"` + strings.Repeat("x", 1<<20) + `"}`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := []byte(tc.body)
			b.ReportAllocs()
			for b.Loop() {
				upstreamRejectFingerprint(body)
			}
		})
	}
}

// TestUpstreamRejectObserveGateKeyed 限频键 `(template_id, format, up_code)`：
// 同键 1 分钟 1 条、不同维各自计数、`up_code` 入键前复制并截断 ≤64。
func TestUpstreamRejectObserveGateKeyed(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	call := func(tpl int64, format domain.RequestFormat, respBody string) {
		p.observeUpstreamReject("req-gate", format, "", 42, tpl, "", api.AttemptLanePrimary, 400, body, []byte(respBody), nil)
	}
	bad := `{"error":{"code":"gate_code","message":"nope"}}`
	call(101, domain.FormatOpenAIResponses, bad)
	call(101, domain.FormatOpenAIResponses, bad) // 同键：1 分钟内抑制
	call(102, domain.FormatOpenAIResponses, bad) // 不同 template_id
	call(101, domain.FormatOpenAIChat, bad)      // 不同 format
	call(101, domain.FormatOpenAIResponses, `{"error":{"code":"other_code","message":"nope"}}`)

	recs := fx.records(t)
	require.Len(t, recs, 4, "同键 1 条；template/format/up_code 各自计数")
	for _, rec := range recs {
		require.Equal(t, wantUpstreamRejectWarnMessage, rec["msg"])
	}

	// up_code 复制 + 截断 ≤64：两个只在 64 字符之后不同的码必须落进**同一**限频键
	// （第二条被抑制），且落日志的 up_code 长度 ≤64（不得持有 respBody 子串）。
	resetUpstreamRejectGate()
	longPrefix := strings.Repeat("a", upstreamRejectCodeMaxLen)
	call(103, domain.FormatAnthropic, `{"error":{"code":"`+longPrefix+`-one","message":"x"}}`)
	call(103, domain.FormatAnthropic, `{"error":{"code":"`+longPrefix+`-two","message":"x"}}`)
	recs = fx.records(t)
	require.Len(t, recs, 5, "截断后同键 ⇒ 第二次被抑制（前 4 条 + 新增 1 条）")
	last := recs[len(recs)-1]
	require.Len(t, last["up_code"].(string), upstreamRejectCodeMaxLen, "up_code 截断到 64")
}

// TestUpstreamRejectObserveMessageSources `up_message` 五源兜底 + 非 JSON 体 +
// rune 安全截断 200。
func TestUpstreamRejectObserveMessageSources(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	cases := []struct {
		name string
		tpl  int64
		resp string
		want string
	}{
		{"error.message 优先", 401, `{"error":{"message":"err-msg","code":"msg_1"}}`, "err-msg"},
		{"detail 字符串", 402, `{"detail":"Forbidden"}`, "Forbidden"},
		{"detail.message", 403, `{"detail":{"message":"detail-msg"}}`, "detail-msg"},
		{"顶层 message", 404, `{"message":"top-msg"}`, "top-msg"},
		{"非 JSON 体原文兜底", 405, "<html>\n  <body>bad gateway</body>\n</html>",
			"<html>   <body>bad gateway</body> </html>"},
		{"rune 安全截断 200", 406, `{"error":{"code":"msg_6","message":"` + strings.Repeat("错", 260) + `"}}`,
			strings.Repeat("错", 200)},
	}
	for _, tc := range cases {
		before := len(fx.records(t))
		p.observeUpstreamReject("req-msg", domain.FormatOpenAIResponses, "", 42, tc.tpl, "",
			api.AttemptLanePrimary, 400, body, []byte(tc.resp), nil)
		recs := fx.records(t)
		require.Len(t, recs, before+1, "%s：唯一 up_code ⇒ 不被限频抑制", tc.name)
		require.Equal(t, tc.want, recs[len(recs)-1]["up_message"], tc.name)
	}
	recs := fx.records(t)
	require.Len(t, recs, len(cases), "每个用例各一条")
	for _, rec := range recs {
		require.LessOrEqual(t, len([]rune(rec["up_message"].(string))), upstreamRejectMessageMaxLen,
			"up_message rune 上限 200")
	}
}

// TestUpstreamRejectObserveRedactsUpstreamKey 上游 4xx 体回显账号 key ⇒ WARN 的
// **四个上游自由文本字段**都必须已脱敏：仓库硬规则是「上游回显的账号 key 不得进
// 进程日志」（`forward.go` 的 `redactPatchKey` 调用点 + `AGENTS.md` 反模式 #12）。
//
// 覆盖四条来源：`error.message`（真实平台的 `Incorrect API key provided: sk-...`
// 形状）、末源 `respBody` 原文兜底（非 JSON 体，正是「五源兜底会把整块上游体搬进
// 日志」的入口）、`error.code` 与 `error.param`（上游自由文本，与 message 同一
// 危险面——把 key 塞进 code/param 一样能原样落盘）。`error.type` 走同一实现，单独
// 一格钉住。
func TestUpstreamRejectObserveRedactsUpstreamKey(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	const key = "sk-live-0123456789abcdef"
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	cases := []struct {
		name  string
		tpl   int64
		resp  string
		field string // key 被回显进的那个日志字段
	}{
		{"error.message 回显", 501,
			`{"error":{"code":"invalid_api_key","message":"Incorrect API key provided: ` + key +
				`. You can find your API key at https://example.invalid/keys."}}`, "up_message"},
		{"respBody 原文兜底", 502,
			`upstream rejected: credential ` + key + ` is not active for this workspace`, "up_message"},
		{"error.code 回显", 504,
			`{"error":{"code":"` + key + `","message":"bad code","param":"input",` +
				`"type":"invalid_request_error"}}`, "up_code"},
		{"error.param 回显", 505,
			`{"error":{"code":"invalid_param","message":"bad param","param":"` + key + `",` +
				`"type":"invalid_request_error"}}`, "up_param"},
		{"error.type 回显", 506,
			`{"error":{"code":"invalid_type","message":"bad type","param":"input",` +
				`"type":"` + key + `"}}`, "up_type"},
	}
	for _, tc := range cases {
		before := len(fx.records(t))
		p.observeUpstreamReject("req-redact", domain.FormatOpenAIResponses, "", 42, tc.tpl, key,
			api.AttemptLanePrimary, 401, body, []byte(tc.resp), nil)
		recs := fx.records(t)
		require.Len(t, recs, before+1, "%s：唯一 up_code ⇒ 不被限频抑制", tc.name)
		rec := recs[len(recs)-1]
		got, ok := rec[tc.field].(string)
		require.True(t, ok, "%s：%s 是字符串字段", tc.name, tc.field)
		require.Contains(t, got, "[redacted]", "%s：账号 key 必须替换为 [redacted]（%s）", tc.name, tc.field)
		require.NotContains(t, got, key, "%s：原 key 不得出现在 %s", tc.name, tc.field)
	}

	// 整份日志文件面：原 key 一个字节都不许落盘。
	raw, err := os.ReadFile(fx.path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), key, "上游回显的账号 key 不得进进程日志")
	require.Contains(t, string(raw), "[redacted]", "脱敏后的文本必须仍在日志里（不是整字段丢弃）")

	// 限频门的键用**未脱敏**的 `up_code` 原值（脱敏只作用于日志面）：两个不同账号
	// key 各自被回显成 `error.code` 时，门键是两条不同原值 ⇒ 两条 WARN；若误把脱敏值
	// 入键（都是 `[redacted]`），第二条会被当成同键抑制成一条。
	resetUpstreamRejectGate()
	gateFx := newRejectWarnFixture(t)
	gateP := &Proxy{log: gateFx.logger}
	for _, echoed := range []string{"sk-live-key-A-0001", "sk-live-key-B-0002"} {
		gateP.observeUpstreamReject("req-gate-key", domain.FormatOpenAIResponses, "", 42, 507,
			echoed, api.AttemptLanePrimary, 401, body,
			[]byte(`{"error":{"code":"`+echoed+`","message":"bad code"}}`), nil)
	}
	gateRecs := gateFx.records(t)
	require.Len(t, gateRecs, 2, "限频门键是未脱敏原码 ⇒ 两个被回显的 key 各自一条 WARN")
	for _, rec := range gateRecs {
		require.Equal(t, "[redacted]", rec["up_code"], "日志面 up_code 必须已脱敏")
	}

	// 空 key（非静态通道）⇒ 文本原样，脱敏是零成本快路径。
	resetUpstreamRejectGate()
	const plain = `{"error":{"code":"plain_code","message":"plain text"}}`
	p.observeUpstreamReject("req-plain", domain.FormatOpenAIResponses, "", 42, 503, "",
		api.AttemptLanePrimary, 401, body, []byte(plain), nil)
	recs := fx.records(t)
	require.Equal(t, "plain text", recs[len(recs)-1]["up_message"], "空 key ⇒ 原样")
}

// TestUpstreamRejectObserveUpstreamFieldBounds `up_type`/`up_param` 与 `up_code`
// 同属 64 rune 上限（`upstreamRejectCodeMaxLen`）：上游可以把任意长自由文本
// 塞进 `error.type`/`error.param`，不设上限就是无界日志面。截断是 rune 安全的
// （不切半个字符）；脱敏**先于**截断（跨上限的 key 不会只剩前缀，见
// `...RedactBeforeTruncate`）。
func TestUpstreamRejectObserveUpstreamFieldBounds(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	cases := []struct {
		name  string
		tpl   int64
		resp  string
		field string
		want  string
	}{
		{"up_type 5000 字节", 601,
			`{"error":{"code":"cap_type","type":"` + strings.Repeat("a", 5000) + `"}}`,
			"up_type", strings.Repeat("a", upstreamRejectCodeMaxLen)},
		{"up_param 5000 字节", 602,
			`{"error":{"code":"cap_param","param":"` + strings.Repeat("b", 5000) + `"}}`,
			"up_param", strings.Repeat("b", upstreamRejectCodeMaxLen)},
		{"up_param 多字节 rune 安全", 603,
			`{"error":{"code":"cap_param_rune","param":"` + strings.Repeat("错", 5000) + `"}}`,
			"up_param", strings.Repeat("错", upstreamRejectCodeMaxLen)},
	}
	for _, tc := range cases {
		before := len(fx.records(t))
		p.observeUpstreamReject("req-caps", domain.FormatOpenAIResponses, "", 42, tc.tpl, "",
			api.AttemptLanePrimary, 400, body, []byte(tc.resp), nil)
		recs := fx.records(t)
		require.Len(t, recs, before+1, "%s：唯一 up_code ⇒ 不被限频抑制", tc.name)
		got := recs[len(recs)-1][tc.field].(string)
		require.Equal(t, tc.want, got, "%s：截断到 %d rune（不切半个字符）",
			tc.name, upstreamRejectCodeMaxLen)
		require.LessOrEqual(t, len([]rune(got)), upstreamRejectCodeMaxLen,
			"%s：日志面 ≤64 rune", tc.name)
	}
}

// TestUpstreamRejectObserveRedactBeforeTruncate 顺序缺陷 F-A 的回归：四个上游自由
// 文本字段**先脱敏、后截断**。
//
// 反过来的实现（先截断、后脱敏）在 key 跨越字段上限时把文本切成 key 的**前缀**，
// `redactPatchKey` 的精确子串替换命中不了 ⇒ 前缀原样落盘（评审实证的三个形状）。
// 三格分别钉住：整值超上限（164 rune 的 key 当 `error.code`/`error.param`）、key 落在
// `error.param` 的 64 rune 边界、key 落在 `up_message` 的 200 rune 边界。
func TestUpstreamRejectObserveRedactBeforeTruncate(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	// observeOnce 跑一格观测（每格唯一 template_id/up_code ⇒ 不被限频抑制）。
	observeOnce := func(t *testing.T, tpl int64, key, respBody string) map[string]any {
		t.Helper()
		before := len(fx.records(t))
		p.observeUpstreamReject("req-order", domain.FormatOpenAIResponses, "", 42, tpl, key,
			api.AttemptLanePrimary, 400, body, []byte(respBody), nil)
		recs := fx.records(t)
		require.Len(t, recs, before+1, "唯一 up_code ⇒ 不被限频抑制")
		return recs[len(recs)-1]
	}
	// requireNoKeyPrefix 断言文本里没有 key 的任一 ≥4 rune 前缀（含完整 key）。
	requireNoKeyPrefix := func(t *testing.T, text, key, name string) {
		t.Helper()
		for n := 4; n <= len(key); n++ {
			require.NotContains(t, text, key[:n],
				"%s：不得含 key 的 %d rune 前缀（跨上限的前缀泄漏）", name, n)
		}
	}

	t.Run("① 164 rune key 整值当 error.code / error.param", func(t *testing.T) {
		// key（164 rune）远长于 64 rune 上限：先截断的实现只留 64 rune 前缀，脱敏
		// 命中不了；先脱敏的实现整值替换 ⇒ 字段恰为 `[redacted]`。
		longKey := "sk-" + strings.Repeat("9", 161) // 3 + 161 = 164 rune
		require.Len(t, []rune(longKey), 164)
		require.Greater(t, len([]rune(longKey)), upstreamRejectCodeMaxLen,
			"key 必须长于字段上限，否则本格测不到顺序")

		rec := observeOnce(t, 701, longKey,
			`{"error":{"code":"`+longKey+`","message":"bad code","param":"`+longKey+`"}}`)
		require.Equal(t, "[redacted]", rec["up_code"], "up_code：先脱敏后截断 ⇒ 整值替换")
		require.Equal(t, "[redacted]", rec["up_param"], "up_param：先脱敏后截断 ⇒ 整值替换")

		// 整份日志文件面：key 的任一 ≥4 rune 前缀都不许落盘。
		raw, err := os.ReadFile(fx.path)
		require.NoError(t, err)
		requireNoKeyPrefix(t, string(raw), longKey, "整份日志文件")
	})

	t.Run("② 24 rune key 落在 error.param 第 41 字符处", func(t *testing.T) {
		// key 从第 41 个字符起、长 24 rune ⇒ 恰在 64 rune 上限处结束（字段后方还有
		// 文本，所以确实发生截断）。先截断的实现把**整个 key**留在字段里。
		key := "sk-live-" + strings.Repeat("z", 16) // 8 + 16 = 24 rune
		require.Len(t, []rune(key), 24)
		param := strings.Repeat("p", 40) + key + strings.Repeat("q", 40)
		rec := observeOnce(t, 702, key,
			`{"error":{"code":"param_straddle_41","param":"`+param+`"}}`)

		field := rec["up_param"].(string)
		require.Equal(t, strings.Repeat("p", 40)+"[redacted]"+strings.Repeat("q", 14), field,
			"先脱敏后截断：40 个 p + [redacted] + 余下的 14 个 q（共 64 rune）")
		requireNoKeyPrefix(t, field, key, "up_param（key 起于第 41 字符）")
	})

	t.Run("②′ 24 rune key 跨过 64 rune 上限（只剩前缀）", func(t *testing.T) {
		// key 从第 49 个字符起 ⇒ 截断落在 key 内部（先截断的实现只剩前 16 rune）。
		// 这是「看起来只泄漏一小段」的形状，正是脱敏命不中的直接证据。
		key := "sk-live-" + strings.Repeat("z", 16)
		param := strings.Repeat("p", 48) + key + strings.Repeat("q", 40)
		rec := observeOnce(t, 704, key,
			`{"error":{"code":"param_straddle_49","param":"`+param+`"}}`)

		field := rec["up_param"].(string)
		require.Equal(t, strings.Repeat("p", 48)+"[redacted]"+strings.Repeat("q", 6), field,
			"先脱敏后截断：48 个 p + [redacted] + 余下的 6 个 q（共 64 rune）")
		requireNoKeyPrefix(t, field, key, "up_param（key 跨上限）")
	})

	t.Run("③ key 跨 up_message 的 200 rune 边界", func(t *testing.T) {
		// key 从第 191 个字符起 ⇒ 先截断的实现只剩 key 的前 10 rune（前缀落盘）。
		key := "sk-live-" + strings.Repeat("z", 16)
		msg := strings.Repeat("m", 190) + key + strings.Repeat("n", 40)
		rec := observeOnce(t, 703, key,
			`{"error":{"code":"message_straddle","message":"`+msg+`"}}`)

		field := rec["up_message"].(string)
		require.Equal(t, strings.Repeat("m", 190)+"[redacted]", field,
			"先脱敏后截断：200 rune 恰好装下 190 个 m + [redacted]")
		requireNoKeyPrefix(t, field, key, "up_message（key 跨 200 rune 边界）")
	})
}

// TestUpstreamRejectObserveFingerprintBounds 指纹有界：distinct/深度/节点上限都
// 显式回传 `req_shape_trunc`；客户端内容容器整棵子树不入账。
func TestUpstreamRejectObserveFingerprintBounds(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	respBody := []byte(`{"error":{"code":"bounds","message":"nope"}}`)
	observe := func(tpl int64, body string) map[string]any {
		p.observeUpstreamReject("req-bounds", domain.FormatOpenAIResponses, "", 42, tpl, "",
			api.AttemptLanePrimary, 400, []byte(body), respBody, nil)
		recs := fx.records(t)
		return recs[len(recs)-1]
	}

	t.Run("type distinct 上限 + other", func(t *testing.T) {
		var items []string
		for i := 0; i < 20; i++ {
			items = append(items, `{"type":"type_`+string(rune('a'+i))+`"}`)
		}
		rec := observe(201, `{"input":[`+strings.Join(items, ",")+`]}`)
		hist := rec["req_type_hist"].(string)
		require.Contains(t, hist, "other=", "distinct 超限 ⇒ 余项折叠进 other：%s", hist)
		require.LessOrEqual(t, strings.Count(hist, "="), upstreamRejectTypeDistinctMax+1,
			"distinct ≤12 + other：%s", hist)
		require.True(t, rec["req_shape_trunc"].(bool), "distinct 超限必须显式回传截断")
	})

	t.Run("键名 distinct 上限 + other", func(t *testing.T) {
		var keys []string
		for i := 0; i < 20; i++ {
			keys = append(keys, `"k_`+string(rune('a'+i))+`":1`)
		}
		rec := observe(202, `{"input":{`+strings.Join(keys, ",")+`}}`)
		hist := rec["req_key_hist"].(string)
		require.Contains(t, hist, "other=", "键名 distinct 超限 ⇒ other：%s", hist)
		require.LessOrEqual(t, strings.Count(hist, "="), upstreamRejectKeyDistinctMax+1,
			"distinct ≤16 + other：%s", hist)
		require.True(t, rec["req_shape_trunc"].(bool))
	})

	t.Run("深度上限", func(t *testing.T) {
		// 8 层嵌套：成员 `f` 落在深度 6 = 上限且值是对象 ⇒ 不下探并置 trunc
		// （更深的 `g`/`h`/`type` 都不可观测）。
		rec := observe(203, `{"a":{"b":{"c":{"d":{"e":{"f":{"g":{"h":{"type":"deep"}}}}}}}}}`)
		require.True(t, rec["req_shape_trunc"].(bool), "深度上限命中 ⇒ trunc")
	})

	t.Run("数组分支深度上限", func(t *testing.T) {
		// 8 层嵌套数组：第 5 层数组的元素（第 6 层数组）落在深度 6 = 上限 ⇒ 不下探并
		// 置 trunc（值仍是容器 ⇒ 里面有不可观测的成员）；无该判据时数组递归无界。
		var b strings.Builder
		b.WriteString(`{"a":`)
		b.WriteString(strings.Repeat("[", 8))
		b.WriteString(`1`)
		b.WriteString(strings.Repeat("]", 8))
		b.WriteString(`}`)
		rec := observe(206, b.String())
		require.True(t, rec["req_shape_trunc"].(bool), "数组嵌套深度上限命中 ⇒ trunc")
	})

	t.Run("数组分支与对象分支同深", func(t *testing.T) {
		// 数组元素在 depth+1 == type 深度上限时**不得**再下探（与对象分支的
		// `memberDepth < 上限` 同判）。`{"a":[[[[[{"type":"x"}]]]]]}` 的 object 落在
		// 深度 6：旧判据（`>`）会多探一层把 `type=x` 采进直方图且**不置 trunc**；
		// 本条用例把「数组比对象深一层」钉死（`>=`）。
		rec := observe(216, `{"a":[[[[[{"type":"x"}]]]]]}`)
		require.True(t, rec["req_shape_trunc"].(bool), "数组元素在深度上限处 ⇒ 显式回传截断")
		require.Equal(t, "", rec["req_type_hist"], "深度上限处的 `type` 值不可观测（不得多探一层）")
	})

	t.Run("数组深度上限处的标量元素不置 trunc", func(t *testing.T) {
		// 镜像对象分支：深度上限处**只有值仍是容器**才置 trunc。`{"a":[[[[[1]]]]]}` 的
		// 标量叶落在深度 6 = 上限，那里没有不可观测的成员 ⇒ 不虚报截断；无条件过报会
		// 让「数组套标量」永远显示形状被截（与对象分支的 `{"a":{"b":{"c":{"d":{"e":
		// {"f":1}}}}}}` 同判）。
		rec := observe(217, `{"a":[[[[[1]]]]]}`)
		require.False(t, rec["req_shape_trunc"].(bool), "标量叶在深度上限处 ⇒ 不虚报截断")
		// 对象分支的对照臂：同样的深链换成分成员、标量叶 ⇒ 同样不置 trunc。
		rec = observe(218, `{"a":{"b":{"c":{"d":{"e":{"f":1}}}}}}`)
		require.False(t, rec["req_shape_trunc"].(bool), "对象分支同判（标量成员在深度上限处）")
	})

	t.Run("节点上限", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(`{"input":[`)
		for i := 0; i < upstreamRejectNodeMax+50; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('0')
		}
		b.WriteString(`]}`)
		rec := observe(204, b.String())
		require.True(t, rec["req_shape_trunc"].(bool), "节点上限命中 ⇒ trunc")
	})

	t.Run("客户端内容容器整棵子树不入账", func(t *testing.T) {
		rec := observe(205, `{"metadata":{"secret_marker":"v","nested":{"patient_id":"p"}},`+
			`"tools":[{"type":"function","parameters":{"type":"object","properties":{"ssn":{"type":"string"}}}}]}`)
		keyHist := rec["req_key_hist"].(string)
		for _, leak := range []string{"secret_marker", "nested", "patient_id", "ssn", "metadata", "properties"} {
			require.NotContains(t, keyHist, leak, "客户端内容容器不得进键名直方图（%s）：%s", leak, keyHist)
		}
		require.Equal(t, "metadata,tools", rec["req_top_keys"], "顶层键面保留协议键")
	})

	t.Run("metadata 体量不挤占观测预算", func(t *testing.T) {
		// 2 万成员的 `metadata`（超过节点上限）：整棵子树不下探 ⇒ 不占节点/深度
		// 预算、不置 trunc，`input[].type` 照旧可见（被拒类型不能被客户端元数据
		// 挤出日志）。
		var b strings.Builder
		b.WriteString(`{"metadata":{`)
		for i := 0; i < upstreamRejectNodeMax+50; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`"k_`)
			b.WriteString(strconv.Itoa(i))
			b.WriteString(`":0`)
		}
		b.WriteString(`},"input":[{"type":"mcp_call"}]}`)
		rec := observe(213, b.String())
		require.Contains(t, rec["req_type_hist"].(string), "mcp_call=1",
			"被拒 item 类型必须在指纹里可见：%v", rec["req_type_hist"])
		require.False(t, rec["req_shape_trunc"].(bool), "metadata 子树不占节点/深度预算 ⇒ 无截断")
	})

	t.Run("嵌套 properties 的 function tool", func(t *testing.T) {
		// `tools[].parameters.properties` 里再嵌对象：排除容器整棵不下探 ⇒ 客户端
		// schema 的深度不会把观测面顶成截断。
		rec := observe(214, `{"tools":[{"type":"function","parameters":{"type":"object",`+
			`"properties":{"a":{"type":"string","nested":{"deeper":{"deepest":{"x":1}}}}}}}]}`)
		require.False(t, rec["req_shape_trunc"].(bool), "properties 子树不占深度预算 ⇒ 无截断")
		typeHist := rec["req_type_hist"].(string)
		require.Contains(t, typeHist, "function=1", "工具类型仍可见：%s", typeHist)
		require.NotContains(t, typeHist, "string", "schema 里的 type 值是客户端内容，不得进日志：%s", typeHist)
	})

	t.Run("client_metadata / turn_metadata 成员名不入键名直方图", func(t *testing.T) {
		rec := observe(215, `{"client_metadata":{"session_id":"s-1","nested_map":{"tenant_id":"t"}},`+
			`"input":[{"type":"message","turn_metadata":{"trace_id":"tr-1","owner_email":"a@b"}}]}`)
		keyHist := rec["req_key_hist"].(string)
		for _, leak := range []string{
			"client_metadata", "session_id", "nested_map", "tenant_id",
			"turn_metadata", "trace_id", "owner_email",
		} {
			require.NotContains(t, keyHist, leak, "元数据容器（含容器名）不得进键名直方图（%s）：%s", leak, keyHist)
		}
		require.Contains(t, keyHist, "type=1", "协议键照旧采集：%s", keyHist)
		require.False(t, rec["req_shape_trunc"].(bool))
	})
}

func TestUpstreamRejectObserveNodeBudget(t *testing.T) {
	// 根 + 5 层容器，最后一个深度 6 的标量恰好是第 n 个节点。
	for _, n := range []int{19999, 20000, 20001} {
		t.Run("array/"+strconv.Itoa(n), func(t *testing.T) {
			body := `{"a":[[[[[` + strings.Repeat(`0,`, n-7) + `0]]]]]}`
			_, _, _, trunc := upstreamRejectFingerprint([]byte(body))
			require.Equal(t, n > 20000, trunc)
		})
		t.Run("object/"+strconv.Itoa(n), func(t *testing.T) {
			body := `{"a":{"b":{"c":{"d":{"e":{` + strings.Repeat(`"x":0,`, n-7) + `"type":"item"}}}}}}`
			_, types, _, trunc := upstreamRejectFingerprint([]byte(body))
			require.Equal(t, n > 20000, trunc)
			if trunc {
				require.Empty(t, types)
			} else {
				require.Equal(t, "item=1", types)
			}
		})
	}
	t.Run("排除子树不挤掉预算内最后一个成员", func(t *testing.T) {
		body := `{"headers":{"type":"private"},"input":[` + strings.Repeat(`0,`, 19996) + `0],"type":"last"}`
		top, types, keys, trunc := upstreamRejectFingerprint([]byte(body))
		require.False(t, trunc)
		require.Equal(t, "headers,input,type", top)
		require.Equal(t, "last=1", types)
		require.Equal(t, "input=1,type=1", keys)
	})
	t.Run("内层超预算后不再采集顶层排除容器名", func(t *testing.T) {
		// 根和 input 各占一个节点；仅用尽预算时，metadata 名仍应可见。
		for _, tc := range []struct {
			children int
			top      string
			trunc    bool
		}{
			{19998, "input,metadata", false},
			{19999, "input", true},
		} {
			body := `{"input":[` + strings.Repeat(`0,`, tc.children-1) + `0],"metadata":{"type":"private"}}`
			top, types, keys, trunc := upstreamRejectFingerprint([]byte(body))
			require.Equal(t, tc.trunc, trunc)
			require.Equal(t, tc.top, top)
			require.Empty(t, types)
			require.Equal(t, "input=1", keys)
		}
	})
	t.Run("达到预算后排除容器名仍可见，首个超预算节点起全部停止", func(t *testing.T) {
		prefix := `{"input":[` + strings.Repeat(`0,`, 19997) + `0],"headers":{"type":"private"}`
		for _, rest := range []string{"", `,"type":"late","model":0,"metadata":{}`} {
			top, types, keys, trunc := upstreamRejectFingerprint([]byte(prefix + rest + `}`))
			require.Equal(t, rest != "", trunc)
			require.Equal(t, "headers,input", top)
			require.Empty(t, types)
			require.Equal(t, "input=1", keys)
		}
	})
}

func TestUpstreamRejectObserveDepthCutKeepsSiblings(t *testing.T) {
	for _, deep := range []string{
		`{"b":{"c":{"d":{"e":{"f":{"type":"deep"}}}}}}`,
		`[[[[[{"type":"deep"}]]]]]`,
	} {
		body := `{"a":` + deep + `,"input":[{"type":"later"}],"metadata":{}}`
		top, types, keys, trunc := upstreamRejectFingerprint([]byte(body))
		require.True(t, trunc)
		require.Equal(t, "a,input,metadata", top)
		require.Equal(t, "later=1", types)
		require.Contains(t, keys, "type=1")
	}
}

func TestUpstreamRejectObserveTopKeyClipping(t *testing.T) {
	for _, tc := range []struct{ prefix, want string }{
		{`"bad-name":0,`, "input"},
		{`"schema":{},"properties":{},"headers":{},"arguments":{},"z":0,"y":0,"x":0,"w":0,"v":0,"u":0,"t":0,"s":0,"r":0,"q":0,"p":0,"o":0,`,
			"arguments,headers,o,p,properties,q,r,s,schema,t,u,v,w,x,y,z"},
	} {
		top, types, keys, trunc := upstreamRejectFingerprint([]byte(`{` + tc.prefix + `"input":[{"type":"item"}]}`))
		require.True(t, trunc)
		require.Equal(t, tc.want, top, "取前 16 个合法键，再排序")
		require.Equal(t, "item=1", types)
		require.Contains(t, keys, "input=1")
	}
}

func TestUpstreamRejectObserveFieldClipping(t *testing.T) {
	// 各字段独立到达 300 / 301 字符：9 × 29 + 末项 30 / 31 + 9 个逗号。
	for _, n := range []int{300, 301} {
		var top, types, keys []string
		for i := range 10 {
			width := 21
			if i == 9 {
				width = 22 + (n - 300)
			}
			prefix := strings.Repeat(string(rune('a'+i)), width)
			top = append(top, `"`+prefix+`metadata":0`) // 只进顶层键
			types = append(types, `{"type":"`+prefix+`_value"}`)
			keys = append(keys, `"`+prefix+`_field":0`)
		}
		for _, tc := range []struct{ field, body string }{
			{"top", `{` + strings.Join(top, ",") + `}`},
			{"types", `{"input":[` + strings.Join(types, ",") + `]}`},
			{"keys", `{` + strings.Join(keys, ",") + `}`},
		} {
			t.Run(tc.field+"/"+strconv.Itoa(n), func(t *testing.T) {
				top, types, keys, trunc := upstreamRejectFingerprint([]byte(tc.body))
				require.Len(t, map[string]string{"top": top, "types": types, "keys": keys}[tc.field], 300)
				require.Equal(t, n > 300, trunc)
			})
		}
	}
}

// TestUpstreamRejectObserveTriggerPredicate 触发判据：只 4xx、且两侧体都非空。
func TestUpstreamRejectObserveTriggerPredicate(t *testing.T) {
	resetUpstreamRejectGate()
	fx := newRejectWarnFixture(t)
	p := &Proxy{log: fx.logger}
	body := []byte(`{"model":"gpt-4o","input":"hi"}`)
	respBody := []byte(`{"error":{"code":"predicate","message":"nope"}}`)

	p.observeUpstreamReject("r", domain.FormatOpenAIResponses, "", 1, 301, "", api.AttemptLanePrimary, 200, body, respBody, nil)
	p.observeUpstreamReject("r", domain.FormatOpenAIResponses, "", 1, 301, "", api.AttemptLanePrimary, 399, body, respBody, nil)
	p.observeUpstreamReject("r", domain.FormatOpenAIResponses, "", 1, 301, "", api.AttemptLanePrimary, 500, body, respBody, nil)
	p.observeUpstreamReject("r", domain.FormatOpenAIResponses, "", 1, 301, "", api.AttemptLanePrimary, 400, body, nil, nil)
	p.observeUpstreamReject("r", domain.FormatOpenAIResponses, "", 1, 301, "", api.AttemptLanePrimary, 400, nil, respBody, nil)
	require.Empty(t, fx.records(t), "非 4xx / 任一空体 ⇒ 零输出（WS 车道结构性判据）")

	p.observeUpstreamReject("r", domain.FormatOpenAIResponses, "", 1, 301, "", api.AttemptLanePrimary, 499, body, respBody, nil)
	require.Len(t, fx.records(t), 1, "4xx 且两侧体非空 ⇒ 一条")
}

// TestUpstreamRejectObserveLanes 四条车道各一条且各自钉住 format/route_format
// （V7①–④）+ 直连车道的车道级脱敏（①′）+ siwc 形状只作为数据 + WS 车道零输出。
func TestUpstreamRejectObserveLanes(t *testing.T) {
	t.Run("① responses 直连", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		// 模拟可取消的上游耗时，让 attempt_logs.latency_ms 的量纲可断言。
		const upstreamLatency = 20 * time.Millisecond
		const upstreamBody = `{"error":{"code":"lane_responses","message":"lane one rejected",` +
			`"param":"input","type":"invalid_request_error"}}`
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(upstreamLatency):
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(upstreamBody))
		}))
		defer up.Close()
		store := &captureLogStore{}
		p := fx.attach(newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIResponses, store))
		attempts := &captureAttemptSink{}
		p.SetAttemptLogs(attempts)

		rec := postViaRouter(p, "/v1/responses", map[string]string{"Authorization": "Bearer ck-1"},
			[]byte(`{"model":"gpt-4o","input":[{"type":"message","role":"user","content":"hi"}]}`))
		// 响应面 = 既有的 4xx 原文透传（观测只加一条 WARN，不改状态码/字节）。
		// **整串相等（golden）而不是 Contains**：透传面是逐字节契约，`Contains`
		// 在「上游体被拼接/加信封」时照旧绿。
		require.Equal(t, http.StatusBadRequest, rec.Code, "4xx 走既有的原文透传面：%s", rec.Body.String())
		require.Equal(t, upstreamBody, rec.Body.String(), "上游错误体逐字节原样透传（既有行为）")

		records := fx.records(t)
		require.Len(t, records, 1)
		require.Equal(t, "openai-responses", records[0]["format"])
		require.Equal(t, "openai-responses", records[0]["route_format"], "直连车道 route_format == format")
		require.Equal(t, "lane_responses", records[0]["up_code"])
		require.Equal(t, "input", records[0]["up_param"])
		require.Equal(t, "lane one rejected", records[0]["up_message"])

		// 落点回归：观测只是多加一条 WARN，不碰落库面——4xx 不可计费 ⇒ usage_logs
		// 零行；而这一跳确实发生过（attempt_logs 恰一行，latency 覆盖上游延时）。
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		require.NoError(t, p.rec.Close(ctx), "排空 usage_logs 通道（无 sleep/轮询）")
		require.NoError(t, p.errlog.Close(ctx))
		store.mu.Lock()
		rows := append([]*domain.UsageLog(nil), store.logs...)
		store.mu.Unlock()
		var usageRows int
		for _, row := range rows {
			if row.ErrorType == domain.ErrNone {
				usageRows++
			}
		}
		require.Zero(t, usageRows, "4xx 不可计费：usage_logs 零行（共享 store 里的错误明细除外）")
		attemptRows := attempts.snapshot()
		require.Len(t, attemptRows, 1, "这一跳确实派发过：attempt_logs 恰一行")
		require.GreaterOrEqual(t, attemptRows[0].LatencyMS, int64(10),
			"上游 20ms 延时必须体现在 latency_ms（≥10 留调用链抖动余量）：%d", attemptRows[0].LatencyMS)
		require.Equal(t, http.StatusBadRequest, attemptRows[0].StatusCode)
	})

	t.Run("①′ 车道级脱敏（夹具账号 key）", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		// 上游回显**夹具账号的真实 key**（`newTestProxyFormatLogs` 的
		// `UpstreamKey: "sk-upstream"`）——这一格钉的是 `pipeline.go` 把
		// `upstreamKeyOf(sel)` 真传进了观测点，而不是 helper 单测里手传的形参。
		// 只测 helper 时，调用点传空串（或传错值）照样全绿。
		const echoedKey = "sk-upstream"
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"lane_redact","message":"Incorrect API key provided: ` +
				echoedKey + `. You can find your API key at https://example.invalid/keys."}}`))
		}))
		defer up.Close()
		p := fx.attach(newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIResponses, &captureLogStore{}))

		rec := postViaRouter(p, "/v1/responses", map[string]string{"Authorization": "Bearer ck-1"},
			[]byte(`{"model":"gpt-4o","input":[{"type":"message","role":"user","content":"hi"}]}`))
		require.Equal(t, http.StatusBadRequest, rec.Code, "4xx 走既有透传面：%s", rec.Body.String())

		records := fx.records(t)
		require.Len(t, records, 1, "这一跳恰一条观测行")
		require.Equal(t, "lane_redact", records[0]["up_code"])
		require.Contains(t, records[0]["up_message"], "[redacted]",
			"车道级：上游回显的账号 key 必须替换为 [redacted]：%v", records[0]["up_message"])
		require.NotContains(t, records[0]["up_message"], echoedKey)

		raw, err := os.ReadFile(fx.path)
		require.NoError(t, err)
		require.NotContains(t, string(raw), echoedKey, "车道级：整份日志文件不得出现夹具账号 key")
		require.Contains(t, string(raw), "[redacted]", "脱敏后的文本仍在日志里")
	})

	t.Run("② chat→responses 转换", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"lane_converted","message":"converted body rejected"}}`))
		}))
		defer up.Close()
		p := fx.attach(newConvertedTestProxy(t, up.URL,
			[]domain.RequestFormat{domain.FormatOpenAIResponses},
			[]domain.ProtocolConvert{domain.ProtocolConvertChatToResp}))

		rec := postViaRouter(p, "/v1/chat/completions", map[string]string{"Authorization": "Bearer ck-1"},
			[]byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`))
		require.GreaterOrEqual(t, rec.Code, 400, "转换车道 4xx 走既有错误面：%s", rec.Body.String())

		records := fx.records(t)
		require.Len(t, records, 1)
		require.Equal(t, "openai-chat", records[0]["format"], "format 取**客户端**格式")
		require.Equal(t, "openai-responses", records[0]["route_format"], "route_format = 转换目标")
		topKeys := records[0]["req_top_keys"].(string)
		require.Contains(t, topKeys, "input", "指纹取自**转换后**的 responses 形：%s", topKeys)
		require.NotContains(t, topKeys, "messages", "不是客户端 chat 形状：%s", topKeys)
		typeHist := records[0]["req_type_hist"].(string)
		require.Contains(t, typeHist, "input_text", "responses content part 类型可见：%s", typeHist)
	})

	t.Run("③ gemini 原生", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"gemini rejected","status":"INVALID_ARGUMENT"}}`))
		}))
		defer up.Close()
		p := fx.attach(newTestProxyFormatLogs(t, up.URL, domain.FormatGemini, &captureLogStore{}))

		rec := postViaRouter(p, "/v1beta/models/gpt-4o:generateContent",
			map[string]string{"Authorization": "Bearer ck-1"},
			[]byte(`{"contents":[{"parts":[{"text":"hi"}]}]}`))
		require.GreaterOrEqual(t, rec.Code, 400, "gemini 4xx 走既有错误面：%s", rec.Body.String())

		records := fx.records(t)
		require.Len(t, records, 1)
		require.Equal(t, "gemini", records[0]["format"])
		require.Equal(t, "gemini", records[0]["route_format"])
		require.Equal(t, float64(400), records[0]["up_status"])
		require.Equal(t, "400", records[0]["up_code"], "gemini 的上游码是数字 ⇒ up_code 是字符串 \"400\"")
		require.Equal(t, "gemini rejected", records[0]["up_message"])
	})

	t.Run("④ search", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		up, _ := newCodexSearchUpstream(t, codexSearchStep{status: 403, body: `{"detail":"Forbidden"}`})
		defer up.Close()
		p, _ := newTestSearchProxy(t, []searchTestAcct{{
			id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream",
		}}, up.URL, nil, &captureLogStore{})
		fx.attach(p)

		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()
		resp := postSearch(t, srv, searchReqBody, "")
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusBadGateway, resp.StatusCode)

		records := fx.records(t)
		require.Len(t, records, 1)
		require.Equal(t, "openai-search", records[0]["format"])
		require.Equal(t, "openai-search", records[0]["route_format"])
		require.Equal(t, float64(403), records[0]["up_status"])
		require.Equal(t, "Forbidden", records[0]["up_message"], "detail 字符串是第二源")
	})

	t.Run("siwc 平台面形状只作为数据", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		// 平台面 400：`subscription_sharing_unsupported_capability`（生产实测形状）。
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"subscription_sharing_unsupported_capability",` +
				`"message":"User subscription sharing currently supports only text, image, and file messages.",` +
				`"param":"input","type":"invalid_request_error"}}`))
		}))
		defer up.Close()
		testProxyLog = fx.logger // codex 夹具的第六参（logger）经包级钩子注入
		t.Cleanup(func() { testProxyLog = nil })
		// 平台面出网 URL 是 api.openai.com（非 codex 后端面）：用允许平台面的假传输。
		testEgressRoundTripper = newFirstFrameGuardTransport(t, up.URL)
		t.Cleanup(func() { testEgressRoundTripper = nil })
		p, _, _ := newTestCodexRespProxyAccs(t, credential.TypeSIWC,
			map[int64]*domain.AccountExt{10: siwcGuardExt(10, "at-siwc-obs", "rt-siwc-obs")},
			up.URL, nil, nil, &captureLogStore{})

		srv := httptest.NewServer(AIRouter(p))
		defer srv.Close()
		resp := postResponses(t, srv, `{"model":"gpt-4o","input":[{"type":"mcp_call","id":"x"}]}`)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		require.Equal(t, http.StatusBadRequest, resp.StatusCode,
			"平台面 400 走既有的原文透传面（观测不改响应）：%s", string(body))

		records := fx.records(t)
		require.Len(t, records, 1)
		require.Equal(t, "openai-responses", records[0]["format"])
		require.Equal(t, "subscription_sharing_unsupported_capability", records[0]["up_code"],
			"siwc 形状作为 up_code **原值**出现（无专用分支）")
		require.Equal(t, "input", records[0]["up_param"])
		require.Equal(t, "invalid_request_error", records[0]["up_type"])
		require.True(t, strings.HasPrefix(records[0]["up_message"].(string), "User subscription sharing"),
			"up_message 原文前缀：%v", records[0]["up_message"])
		typeHist := records[0]["req_type_hist"].(string)
		require.Contains(t, typeHist, "mcp_call=1", "被拒的 item 类型在指纹里可见：%s", typeHist)
	})

	t.Run("Unsupported tool type 形状", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"detail":"Unsupported tool type: mcp"}`))
		}))
		defer up.Close()
		p := fx.attach(newTestProxyFormatLogs(t, up.URL, domain.FormatOpenAIResponses, &captureLogStore{}))

		rec := postViaRouter(p, "/v1/responses", map[string]string{"Authorization": "Bearer ck-1"},
			[]byte(`{"model":"gpt-4o","input":"hi","tools":[{"type":"mcp","name":"srv"}]}`))
		require.GreaterOrEqual(t, rec.Code, 400)

		records := fx.records(t)
		require.Len(t, records, 1)
		require.True(t, strings.HasPrefix(records[0]["up_message"].(string), "Unsupported tool type: mcp"),
			"detail 字符串进 up_message（前缀断言）：%v", records[0]["up_message"])
		require.Equal(t, "", records[0]["up_code"], "该形状没有 code ⇒ up_code 空")
		require.Contains(t, records[0]["req_type_hist"].(string), "mcp=1", "工具类型在指纹里可见")
	})

	t.Run("WS 车道结构性零输出", func(t *testing.T) {
		resetUpstreamRejectGate()
		fx := newRejectWarnFixture(t)
		// WS 拨号 4xx：上游体带 message（`respBody` 非空），但骨架收到的 `body`
		// 是 nil（WS 传 nil）⇒ `len(body) > 0` 判据不命中，零观测行。
		//
		// **必须先真派发**：WS 车道的拨号发生在网关读到首个请求帧之后，只拨号不
		// 写首帧时一次 attempt 都没发生 ⇒ 用例恒绿（观测行的有无与判据无关）。
		// 因此这里写一帧合法 `response.create`，确认上游被拨号、客户端拿到上游
		// 拒绝帧，再断言零观测行；删掉 `len(body) > 0` 判据这条用例必须变红。
		var dials atomic.Int64
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			dials.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"ws_static_denied","message":"ws static denied"}}`))
		}))
		defer up.Close()
		p, srv := wsTestProxy(t, up.URL, domain.FormatOpenAIResponsesWS, &captureLogStore{})
		fx.attach(p)

		c := dialResponsesWS(t, srv)
		defer c.CloseNow()
		require.NoError(t, c.Write(context.Background(), websocket.MessageText,
			[]byte(`{"type":"response.create","model":"gpt-4o","input":"hi"}`)))
		ef := readResponsesWSFrame(t, c)
		require.Contains(t, string(ef), `"type":"error"`, "WS 车道 4xx 仍走既有错误帧面：%s", ef)
		require.Contains(t, string(ef), `"error":{"message":"ws static denied"}`, "上游 message 经错误帧交付：%s", ef)
		require.EqualValues(t, 1, dials.Load(), "首帧之后上游必须被真拨号（否则本用例恒绿）")

		require.Empty(t, fx.records(t), "WS 车道 body==nil ⇒ 零观测行（spec R6 已声明）")
	})
}
