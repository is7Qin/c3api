// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/risk"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/logx"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// --- 可读失败文案（spec-commit-state-and-round-billing §3.2） ---
//
// abort / timeout 的 error_message **禁止**落库内部文案（用户实证：中止行的
// 错误信息列出现 `failed to get reader: failed to read frame header: EOF`）。
// 这两类是「谁先结束」与「等不到产出」的网关侧结论，落可读结论即可；原始
// error 仍进进程日志（debug 面），但不进用户可见字段。
const (
	// msgClientAbortedBeforeDone 客户端在响应完成前结束（干净关闭或裸断）。
	msgClientAbortedBeforeDone = "客户端在响应完成前断开"
	// msgUpstreamTimeoutNoOutput 网关等上游产出的预算内零产出。
	msgUpstreamTimeoutNoOutput = "上游在预算内未产出"
)

// errGatewayUpstreamTimeout 是网关流预算（p.cfg.UpstreamStreamTimeout /
// p.cfg.UpstreamTimeout）到期的**可识别 cause**（spec §3.1）。
//
// 为什么必须存在：各 caller 用 `context.WithTimeoutCause(ctx, budget, 本哨兵)`
// 从**客户端请求 ctx** 派生网关 ctx；父 ctx 到期（客户端自己的 deadline）与
// 网关预算到期都会让 `ctx.Err() == context.DeadlineExceeded`。旧实现只看这一点，
// 于是客户端 deadline 被错记成上游问题（network）。用 `context.Cause(ctx)` 比对
// 哨兵才能把两者分开：命中哨兵 ⇒ timeout（上游侧），否则 ⇒ abort（客户端侧）。
var errGatewayUpstreamTimeout = errors.New("proxy: gateway upstream stream budget exhausted")

// streamTruncated 上游「干净结束但没到终态」这一事实的类型化表示
// （spec ws-close-truth §3 D2）。
//
//   - content = 是否已向客户端交付过真实内容（门前由源 kind 派生，见
//     responsesFrameInfo.Content）；
//   - code    = WS 关闭码（0 = 没观测到 close frame，纯 HTTP 车道恒 0）。
//
// **字段名必须为 code**：`statusOf` 有反射兜底，按字段名 `StatusCode` 取 HTTP 码
// （forward.go 的 statusOf 反射分支）。叫 StatusCode / Status 会让 WS 关闭码 1011
// 被当成 HTTP 503——归因状态码绝对不与关闭码共用字段。
//
// 为什么是类型不是一个哨兵：旧实现只有一句英文文案，于是「有没有交付过内容」这个
// 布尔被塞进「文案种类」里（两个哨兵），归因点再按文案反推。现在事实是字段。
type streamTruncated struct {
	content bool
	code    int
}

// closeWord 是**唯一**的码词构造函数（只产码词：不含外壳、不含括号）。
//   - code > 0 ⇒ "ws close 1011"
//   - code == 0 ⇒ "无关闭码"
//
// 关闭码只是事实（spec §3 D3）：本函数不查表、不映射归因/冷却；要按码加重惩罚
// 请在控制台加规则（`error_message_contains: "ws close 1011"`）。
func closeWord(code int) string {
	if code > 0 {
		return "ws close " + strconv.Itoa(code)
	}
	return "无关闭码"
}

// contentWord 交付事实的措辞（与 closeWord 同层：只产词，不拼外壳）。
func contentWord(content bool) string {
	if content {
		return "已交付内容"
	}
	return "未交付内容"
}

// Error 是**唯一**的外壳组装点（UTF-8 完整句只有这一处）：
//
//	上游在终态前结束（ws close 1011；未交付内容）
//
// reason 不在这里：上游可控文本只进进程日志（debug 面），见 truncationOf。
func (e *streamTruncated) Error() string {
	return "上游在终态前结束（" + closeWord(e.code) + "；" + contentWord(e.content) + "）"
}

// 两条**无关闭码**文案常量。内容仍由 streamTruncated.Error() 组装（外壳只有一处），
// 这里只是把它落成字符串给归因表用。
var (
	msgTruncatedAfterContent = (&streamTruncated{content: true}).Error()
	msgTruncatedNoContent    = (&streamTruncated{content: false}).Error()
)

// classifyTruncation 是「无终态截断」的**唯一**归因（两个出口共用，§3 D2）：
// 已交付真实内容 ⇒ 连接级（不罚账号）；零内容 ⇒ 上游责任（5xx，10m）。
//
// Kind 0 的**唯一**合法出口是已提交路径的 streamFailureHealth nil 闸
// （pipeline_observer 的 health == nil 判定）——未提交路径绝不允许走到这里，
// 见 zeroStatusFailureClass。
func classifyTruncation(content bool) streamFailure {
	if content {
		return streamFailure{ET: domain.ErrNetwork, Kind: 0, Message: msgTruncatedAfterContent}
	}
	return streamFailure{ET: domain.Err5xx, Kind: rule.Kind5xx, Message: msgTruncatedNoContent}
}

// truncationCause 是「上游终态前关闭」事实的**唯一**取码点：取关闭码 + 落 debug
// 日志 + 收成 *streamTruncated（唯一形态）。返回 nil ⇒ cause 不含该事实。
//
// log 可为 nil（`logx.Logger` 的 nil 安全契约）：归因入口
// （classifyStreamFailure / zeroStatusFailureClass）是包级函数、手里没有 Proxy，
// 只取码不写日志——debug 痕迹照旧只由车道侧的 truncationOf 产生。
//
// reason 只落进程日志（debug 面）：它是上游可控文本，进 error/health message 会
// 让 `error_message_contains: "overload"` 之类的规则把上游文案当策略输入——
// seed-5xx-503-overload（p16，5xx 侧全透 ⇒ 10m 冷却静默消失，客户端还会拿到原文）
// 与 seed-network-overload（p17，network 侧归一不罚 ⇒ 5s 冷却静默消失）都会被触发。
func truncationCause(cause error, content bool, log *logx.Logger) *streamTruncated {
	code, reason, ok := sdkbridge.WSCloseBeforeTerminal(cause)
	if !ok {
		return nil
	}
	log.Debug("upstream ws closed before terminal",
		logx.Int("ws_close_code", code), logx.String("ws_close_reason", reason))
	return &streamTruncated{content: content, code: code}
}

// truncationOf 把一个「终态前结束」的 cause 收成一条 *streamTruncated
// （两个已提交出口的唯一构造点）：content 是车道事实（门前源 kind），code 是
// 上游事实（SDK 的 close frame；纯 HTTP 车道 / 无 close frame ⇒ 0）。
//
// 返回 nil 表示 cause 既不是干净 EOF（nil）也不是终态前关闭——其它失败保持原样，
// 交给归因函数按既有序列分类。
func (p *Proxy) truncationOf(cause error, content bool) *streamTruncated {
	if cause == nil {
		return &streamTruncated{content: content}
	}
	return truncationCause(cause, content, p.log)
}

// normalizeTruncation 在**进入截断归因前**把 SDK 的原始事实归一化成唯一形态
// `*streamTruncated`（A-M4 结构性收敛）：归因只认这一种形态，不再并行维护第二个
// 谓词（旧实现里 classifyStreamFailure 与 zeroStatusFailureClass 各自判一次
// `sdkbridge.WSCloseBeforeTerminal`，三处写法必须永远保持一致）。
//
// content 取车道事实缺失时的 fail-safe 口径（I7）：未经车道包装 = 转换子车道按
// 设计不产截断（`*streamTruncated`）⇒ 视为「已交付内容」，宁可少一次冷却，不可错罚健康账号。
//
// 已是该形态（含被 fmt.Errorf 包装）或其它错误 ⇒ 原样返回。**调用点必须在
// 序 0b'（SDK 空闲超时）与网关预算之后**：那些事实优先于截断（I2），而归一化会
// 把 cause 换成一条不带原始错误链的截断，先归一化会让它们永远判不中。
func normalizeTruncation(cause error) error {
	if cause == nil {
		return nil
	}
	if _, ok := errors.AsType[*streamTruncated](cause); ok {
		return cause
	}
	if t := truncationCause(cause, true, nil); t != nil {
		return t
	}
	return cause
}

// gatewayBudgetError 给「网关预算到期」的传输错误**打标记**（不改文案、不改错误链）：
// 非流式/未提交路径的 ctx 在 helper 内派生并丢弃，归类点（pipeline 的
// classifyFailoverAttempt / writeFailoverExhausted）拿不到它，只能靠错误本身携带
// 这一事实。`Is` 只对哨兵成立，故 `statusOf`/`upstreamBody`/`errors.As` 行为不变。
type gatewayBudgetError struct{ err error }

func (e gatewayBudgetError) Error() string { return e.err.Error() }
func (e gatewayBudgetError) Unwrap() error { return e.err }
func (e gatewayBudgetError) Is(target error) bool {
	return target == errGatewayUpstreamTimeout
}

// markGatewayBudget 网关预算到期时给 err 打标记（其余情形原样返回，含 nil）。
// 调用点全在错误路径（请求失败后一次），不进热路径。
func markGatewayBudget(ctx context.Context, err error) error {
	if err == nil || !errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout) {
		return err
	}
	return gatewayBudgetError{err: err}
}

// zeroStatusFailureClass 零状态（code == 0）失败的类别（§3 归因表）：网关预算
// 到期 = 上游在预算内未产出 ⇒ timeout（seed-timeout 10m）；其余零状态失败仍是
// 传输层断开 ⇒ network（seed-network 5s）。非流式零帧与 SSE 未提交零帧共用这一
// 单一判定——它们都归 pipeline，不在 caller 内归因。
//
// 终态前截断在**未提交**路径上恒 5xx/Kind5xx（spec ws-close-truth §3 D2 + I5）：
// 未提交 = 客户端零内容，交付原则在这里只有一档。**无条件式、不读
// (*streamTruncated).content、永不返回 Kind 0**——`0 == rule.KindOK`，
// pipeline.go 的 kind-less 分支会把它当 ok 事件投递 / 让 Classify 返回空 then
// （于是 SDK 内部错误原文被写给客户端，反模式 #7）。Kind 0 的唯一合法出口是已
// 提交路径的 streamFailureHealth nil 闸。
func zeroStatusFailureClass(cause error) (domain.ErrorType, rule.Kind) {
	// 序 0b 在前（I2：网关预算 > 截断）：预算到期的那次 attempt 不是上游的锅。
	if errors.Is(cause, errGatewayUpstreamTimeout) {
		return domain.ErrTimeout, rule.KindTimeout
	}
	// 序 0b''：终态前结束。SDK 原始事实在这里归一化成 **唯一形态** *streamTruncated
	// （归一化必须在预算检查之后：它会把 cause 换掉，先做会让序 0b 永远判不中）。
	if _, ok := errors.AsType[*streamTruncated](normalizeTruncation(cause)); ok {
		// 未提交 = 客户端零内容 ⇒ 上游责任（恒 5xx，不读 .content）。
		return domain.Err5xx, rule.Kind5xx
	}
	return domain.ErrNetwork, rule.KindNetwork
}

// --- 流失败归因（spec-stream-failure-truth §3，唯一派生） ---
//
// I1：一次 dispatched attempt 只有一个终态归因，由**单一函数**产生；各出口只提供
// 事实（cause / exit kind / usage / 交付事实），不得自行拼 error_type / kind /
// status —— 旧实现每个出口各拼一套（codex HTTP 恒 network、chat/WS 恒 abort），
// 同一次故障在三条路径上得出三种结论。
//
// 热路径纪律（I6）：本文件全部函数只在 relay 返回后的收尾路径调用**一次**，不得
// 进 OnEvent / 逐帧循环（statusOf 含反射兜底，逐帧调用是明确禁止的）。

// streamFailure 一次已提交尝试的终态归因（四个字段就是各出口要写的全部结论）。
type streamFailure struct {
	// Status 归因状态：写日志 status_code 与规则事件 HTTPStatus。0 = 上游没给过
	// 状态码（序 1 未命中码表的载荷 / 序 5 断流）——**不是**缺失值，而是「网关不
	// 合成上游没给过的码」这一裁决的表示（§3.1）。序 1 命中码表时会填码表换算出
	// 来的状态（spec-inband-input-error-kind §5.2），那是上游声明的码的等价状态，
	// 不是网关臆造的码。
	Status int
	ET     domain.ErrorType
	Kind   rule.Kind
	// Message 可读原因（上游信封 message 优先，退 err.Error()）：日志
	// error_message 与健康事件 message 同源，空 = 无原因（落库保持 NULL）。
	Message string
	// CooldownFloor 本次失败的**相对冷却下限**（nil = 不加下限，按规则档位冷却）。
	// 只有耗尽族的码带它（`quotaCooldownFloor` 是唯一判据）；载体是相对时长而不是
	// 绝对时刻——健康面只有一套时钟（`sink.go` 的 `Throttle(ttl)`）。
	CooldownFloor *time.Duration
	// Only a WS claim surviving its write verdict can publish this rejection.
	riskEvent *risk.Event // timestamp and release watermark only; no frame storage
}

// upstreamStatusOf 取「这次失败对应的上游状态码」，供**未提交出口**（8 处
// streamExitUncommitted）在交 pipeline 前给出状态：
//
//   - 错误链上的流内载荷（`*sserelay.PayloadError`）带**已知码/已知类型** ⇒ 用码表
//     换算出的状态（`sdkbridge.UpstreamStatusFrom` 是唯一归因入口：`code` 查两族表，
//     `typ` 只查耗尽族）；
//   - 其余（无载荷 / 码与类型都未命中 / 非载荷错误）⇒ `statusOf(err)`，即 BASE 行为。
//
// 与 `classifyStreamFailure` 的序 1 是**同一判据、两处消费**，两处都调
// `sdkbridge.UpstreamStatusFrom`：归类走 failureFromStatus，未提交出口只借状态（body
// 不变，§5.4）。未命中码表时这里回落 `statusOf` 是安全的——`PayloadError` 没有
// StatusCode 字段 ⇒ 反射兜底得 0，与 BASE 逐字等价（那条"序 1 不回落 statusOf"的
// 不变量只约束归因函数，见其注释）。
func upstreamStatusOf(err error) int {
	if pe, ok := errors.AsType[*sserelay.PayloadError](err); ok {
		if status, hit := sdkbridge.UpstreamStatusFrom(pe.Code, pe.Type); hit {
			return status
		}
	}
	return statusOf(err)
}

// quotaExhaustionCooldown 是耗尽族的**相对冷却下限**（§5.3 的保守取值）。
//
// 为什么需要下限：耗尽族走的仍是 `seed-429`（throttle retry_after + use_reset），而
// 该档位的兜底 TTL 只有 30s。额度耗尽不会在 30s 内恢复 ⇒ 30s 重拨只是白打上游。仓库内
// 没有该族的 `Retry-After` / `x-ratelimit-*` / 带内 reset 正面样本，所以取一个保守的
// 常量下限，而不是去猜一个绝对 reset 时刻。
const quotaExhaustionCooldown = 10 * time.Minute

// quotaCooldownFloor 给出这次失败的相对冷却下限（nil = 不加下限）。
//
// 唯一判据是 SDK 的耗尽族枚举（`sdkbridge.IsQuotaExhaustion`，大小写不敏感）：普通
// 限流码（`rate_limit` / `rate_limit_exceeded` / …）**不在**耗尽族 ⇒ nil，保持 30s
// 兜底——它们确实是瞬态的，10m 会把一个快速恢复的账号按住十分钟。宿主不持有任何
// 「哪些码算耗尽」的码集副本。
//
// `code` 与 `typ` 都要看：上游可能把耗尽码放在 `error.type` 里（`error.code` 为空），
// 与 `sdkbridge.UpstreamStatusFrom` 的归因口径同源——同一帧在「状态」与「冷却」两处
// 不得给出不同结论。
func quotaCooldownFloor(code, typ string) *time.Duration {
	if !sdkbridge.IsQuotaExhaustion(code) && !sdkbridge.IsQuotaExhaustion(typ) {
		return nil
	}
	floor := quotaExhaustionCooldown
	return &floor
}

// cooldownFloorValue 把「可空下限」折成事件/调度器接受的 0 值口径（nil ⇒ 0 = 无下限）。
//
// 只在两处载体边界使用：健康事件（`AttemptHealthEvent.CooldownFloor`）与调度器
// （`MarkResultWithCooldownFloor` 的形参）。它们用 `time.Duration` 而不是指针，是因为
// 零值恰好就是"无下限"——多一层指针只会让两个调用点各自判空。
func cooldownFloorValue(floor *time.Duration) time.Duration {
	if floor == nil {
		return 0
	}
	return *floor
}

// quotaCooldownFloorOf 从错误链上取下限（未提交出口用）。
//
// 码有两个来源，都只经同一个 `quotaCooldownFloor` 判据（不复制码集）：
//   - 流内载荷（`*sserelay.PayloadError`）：上游把失败声明投在数据帧里；
//   - 首帧守卫折算出的 `*HTTPError`：siwc 守卫在承诺 200 之前把失败声明翻成了
//     typed status，错误链上没有载荷——但码还在（`HTTPError.Code`，经
//     `sdkbridge.HTTPErrorCode` 回读）。只看载荷会把「码已折算成状态」误当成
//     「没有码」，同一账号同一个耗尽码因此在未提交面落回 30s、已提交面 10m。
//
// 其余（传输层失败 / 真实 HTTP 429 响应没有载荷码）⇒ nil：那些路径确实没有"码"这个
// 事实，按规则档位冷却就是 BASE 行为，不给它们编一个下限。
func quotaCooldownFloorOf(err error) *time.Duration {
	if pe, ok := errors.AsType[*sserelay.PayloadError](err); ok {
		return quotaCooldownFloor(pe.Code, pe.Type)
	}
	if code := sdkbridge.HTTPErrorCode(err); code != "" {
		return quotaCooldownFloor(code, "")
	}
	return nil
}

// failureFromStatus 是「状态码 → 归类档」的**唯一**映射（序 2–5 与序 1 的码表命中
// 共用同一张表）：429 ⇒ 429 档；4xx ⇒ 4xx 档；5xx ⇒ 5xx 档；其余（0 = 上游没给过
// 状态码）⇒ 连接级 network。Message 由调用方填（各入口的文案来源不同）。
func failureFromStatus(status int) streamFailure {
	switch {
	case status == http.StatusTooManyRequests:
		return streamFailure{Status: status, ET: domain.Err429, Kind: rule.Kind429}
	case status >= 400 && status <= 499:
		return streamFailure{Status: status, ET: domain.Err4xx, Kind: rule.Kind4xx}
	case status >= 500 && status <= 599:
		return streamFailure{Status: status, ET: domain.Err5xx, Kind: rule.Kind5xx}
	default: // 序 5：关闭帧 / EOF / 读失败（statusOf == 0）
		return streamFailure{ET: domain.ErrNetwork, Kind: rule.KindNetwork}
	}
}

// classifyStreamFailure 唯一归因函数（spec §3 序 1–5）。序 0a–0c（客户端侧结束）
// 由 classifyStreamExit 承担，不进入本函数——本函数返回的 ET 恒为失败类别。
//
// 序 1 命中时**不调用 statusOf**：PayloadError 承载的是上游声明的 `code`（不是
// status），状态只从码表换算；码未命中表 ⇒ 5xx + 状态 0 直接返回，**绝不**回落
// statusOf——这是既有不变量（未知码即"上游坏了"，保留换号），
// `stream_failure_test.go` 的「序 1 不调用 statusOf」子用例用带 StatusCode()=503 的
// 载荷钉住它。
func classifyStreamFailure(cause error) streamFailure {
	// 序 0b'：SDK WS 读空闲超时——上游连接活着但预算内零产出（§5）。必须排在
	// statusOf 之前：该哨兵**不**包装 any 状态（statusOf 会返 0，落到序 5 被记成
	// network）。文案落可读结论：SDK 自述文本属于库内部文案（§3.2）。
	if sdkbridge.IsWSIdleTimeout(cause) || sdkbridge.IsBPSIdleTimeout(cause) {
		return streamFailure{ET: domain.ErrTimeout, Kind: rule.KindTimeout, Message: msgUpstreamTimeoutNoOutput}
	}
	// 序 0b'：网关预算到期（非流式/未提交路径把该事实挂在错误链上，见
	// markGatewayBudget）——同一条判定，避免两条路径各写一套。
	if errors.Is(cause, errGatewayUpstreamTimeout) {
		return streamFailure{ET: domain.ErrTimeout, Kind: rule.KindTimeout, Message: msgUpstreamTimeoutNoOutput}
	}
	// 序 0b''：终态前结束（无终态截断，spec ws-close-truth §3 D2）。进归因前先把
	// SDK 的原始事实归一化成 **唯一形态** *streamTruncated（见 normalizeTruncation）
	// ——归因表只有一张（classifyTruncation），两个入口都只认这一种形态：
	//
	//  - 车道已包装的形态带交付事实（content 字段是车道事实）；
	//  - 未经车道包装的形态（转换子车道按设计不产截断错误 `*streamTruncated`）在
	//    归一化时按「已交付内容」fail-safe 补齐（§8 U3/I7）。
	//
	// 关闭码**只影响文案**：任何码（1011 也一样）都不得拼接 reason，码→归因/冷却的
	// 映射不进 Go。归一化必须排在序 0b' 两条之后：SDK 空闲超时与网关预算优先（I2）。
	if t, ok := errors.AsType[*streamTruncated](normalizeTruncation(cause)); ok {
		f := classifyTruncation(t.content)
		// 码只影响文案：外壳与括注的唯一组装点是 streamTruncated.Error()。
		f.Message = t.Error()
		return f
	}
	msg := failureMessage(cause)
	// 序 1：流内错误载荷 —— 上游已明确表态。优先于客户端取消（序 1 竞态）：
	// 上游语义权威高于客户端侧信号，归因不得被取消覆盖。
	//
	// **码优先于 status**（spec-inband-input-error-kind §5.2）：载荷带**已知码/已知
	// 类型** ⇒ 用码表换算出状态归类。唯一的查表入口是 sdkbridge 的
	// `UpstreamStatusFrom`（`code` 查两族表，`typ` **只**查耗尽
	// 族）。码表是**两族**（spec-siwc-quota-error-semantics D2/D3），两族的结论不同，
	// 别把这里读成"码表 = 输入内容类"：
	//   - **输入内容族** ⇒ 400/4xx ⇒ 不换号、不冷却（同一请求换任何账号都会同样失败）；
	//   - **配额/限流族** ⇒ 429 ⇒ **换号照旧**：pipeline 的 429 分支先 Classify +
	//     MarkResult 再继续 failover（与 5xx 在"换不换号"上等价）。状态与失败种类两项
	//     都变了，事实口径是：客户端可见状态从 5xx/502 变成 429，事件 kind 从 5xx 变成
	//     429 ⇒ 命中的是 `seed-429`（`internal/rule/engine.go`：throttle retry_after +
	//     use_reset）。相对冷却 = **max(规则档位, `quotaCooldownFloor` 给出的下限)**：
	//     耗尽族（额度用完，30s 内不会恢复）带 **10m** 下限，普通限流码不带 ⇒ 仍是
	//     `seed-429` 的 30s 兜底。下限经 `Health.Throttle(ttl)` 的相对 TTL 通道生效，
	//     `ResetAt` 保持 nil ⇒ 异步额度补拉（`sink.go` 的 `use_reset && ResetAt == nil`
	//     那一支）照旧能把真实 reset 时刻补进来。
	//
	// 码与类型都未知 ⇒ 维持 5xx + 状态 0 并**直接返回**，绝不回落 statusOf（未知即
	// "上游坏了"，保留换号）。状态只经 failureFromStatus 这一张表，不在本函数里另写
	// switch。
	if pe, ok := errors.AsType[*sserelay.PayloadError](cause); ok {
		return classifyPayloadFailure(pe, 0, msg)
	}
	// 序 2–5：状态驱动。`PayloadError.Type` 不能单独用来**分档**（`{"type":"error",
	// "code":"invalid_request_error"}` 会退化成字面量 "error"，真类别在 code 里）——序 1
	// 的 `typ` 回退只查一张已知表（耗尽族），未命中即回落到这里的状态驱动，不是分档。
	f := failureFromStatus(statusOf(cause))
	f.Message = msg
	return f
}

// 只有原生入站 WS 提供显式 status 兜底；SSE 等路径传 0。业务码始终优先。
func classifyPayloadFailure(pe *sserelay.PayloadError, status int, msg string) streamFailure {
	if code, hit := sdkbridge.UpstreamStatusFrom(pe.Code, pe.Type); hit {
		status = code
	} else if status < 400 || status > 599 {
		return streamFailure{ET: domain.Err5xx, Kind: rule.Kind5xx, Message: msg}
	}
	f := failureFromStatus(status)
	f.Message = msg
	f.CooldownFloor = quotaCooldownFloor(pe.Code, pe.Type)
	return f
}

// streamFailureHealth 归因 → 健康事件（I4：chat / 入站 WS / codex HTTP 三条路径
// 必须给出同一个 kind/status/message）。Kind == 0 表示本次归因不投递健康（序 0c
// 客户端侧结束）⇒ nil，调用方直接把 nil 交给观测，不必各自判断。
func streamFailureHealth(f streamFailure) *AttemptHealthEvent {
	if f.Kind == 0 {
		return nil
	}
	return &AttemptHealthEvent{
		Kind:          f.Kind,
		Status:        f.Status,
		ErrorMessage:  f.Message,
		CooldownFloor: cooldownFloorValue(f.CooldownFloor),
	}
}

// timeoutHealth 冷却条件（§5）：timeout **仅在本轮零业务帧**时携带健康事件。
// 已发业务帧的 timeout 只记日志不冷却（与 abort 同档）——上游已产出真实业务帧，
// 把它当「一点都没产出」罚 10 分钟等于把客户端侧或长尾成本算到上游头上。
//
// businessFramesSent 由各出口用**现成**的交付事实提供（sserelay.Output 的
// BusinessFrameSent() / AttemptOutcome.BusinessFrameSent），不新造计数器。
func timeoutHealth(f streamFailure, businessFramesSent bool) *AttemptHealthEvent {
	h := streamFailureHealth(f)
	if h != nil && h.Kind == rule.KindTimeout && businessFramesSent {
		return nil
	}
	return h
}

// streamFailureOf 已提交 / 写失败出口的终态归因入口（spec §3 序 0b–0c + 1–5）。
//
// classifyStreamFailure 只吃 cause（序 1–5），而 streamExitWriteFailed 同时覆盖
// 三类完全不同的事实：**下游写不进去**（客户端侧结束 ⇒ 序 0c，abort）、**请求
// 父 ctx 自己的 deadline 到期**（同样是客户端侧结束 ⇒ abort）与**网关自己的
// UpstreamStreamTimeout 到期**（网关侧失败 ⇒ 序 0b，timeout）。
//
// 三分只能看 ctx，因此单列在此（`context.Cause` 比对网关哨兵），各出口不再自建
// 第二套判定：
//
//  1. `errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout)` ⇒ timeout（上游
//     在预算内未产出，冷却策略见 seed-timeout）；
//  2. 其余任何 `ctx.Err() == context.DeadlineExceeded`（= 请求 parent 自己的
//     deadline 到期）⇒ abort（**不再记 network**：客户端自己的期限不是上游问题）；
//  3. 其余（下游连接断裂 / SelfCanceled）⇒ abort。
//
// 序 0a（客户端先取消、非 Output 自取消）不经过本函数：调用方直接记 abort 且不
// 投递健康（I3/I8）。
func streamFailureOf(ctx context.Context, kind streamExitKind, cause error) streamFailure {
	switch kind {
	case streamExitClientCancel:
		// 序 0a：客户端侧结束。调用方一般不走到这里（0a 直接记 abort），此处给出
		// 同一结论，保证任何入口都不会把它误判成上游失败。
		return streamFailure{ET: domain.ErrAbort, Message: msgClientAbortedBeforeDone}
	case streamExitWriteFailed:
		// 下面按 context.Cause 分 0b / 0c。
	default:
		return classifyStreamFailure(cause)
	}
	if errors.Is(context.Cause(ctx), errGatewayUpstreamTimeout) {
		// 序 0b：网关自己的流预算到期（上游不产出），不是客户端结束。
		return streamFailure{ET: domain.ErrTimeout, Kind: rule.KindTimeout, Message: msgUpstreamTimeoutNoOutput}
	}
	// 序 0c：客户端侧结束——父 ctx 自己的 deadline 到期、SelfCanceled、下游连接
	// 断裂都在此列。旧实现在这里判 `ctx.Err() == DeadlineExceeded` 并记 network，
	// 把客户端期限错当成上游故障（§3.1 P0）。
	return streamFailure{ET: domain.ErrAbort, Message: msgClientAbortedBeforeDone}
}

// handled 在收尾完成后只回传可观测的本跳 4xx，不合成 body，不重开分类。
func (f streamFailure) handled(err error) (int, []byte, bool, error) {
	if f.Status >= 400 && f.Status < 500 {
		pe, _ := err.(*sserelay.PayloadError)
		read := err
		if event, ok := err.(*responsesEventFailure); ok && event.input.code != "" {
			read = event.Err // 只认本次 WS 读体的输入投影，未提交诊断信封不是读标记。
		}
		if raw, _ := sdkbridge.ResponsesReadPayload(read); pe != nil || raw != nil {
			return f.Status, nil, true, err
		}
	}
	return 0, nil, true, nil
}

// userFacingFailureMessage 落库 error_message 的统一出口：abort / timeout 落
// 可读文案（§3.2 禁止库内部文本），其余类别沿用 causeMessage（上游信封原文优先）。
// 空 = 无原因（落库保持 NULL 语义）。
func userFacingFailureMessage(et domain.ErrorType, cause error) *string {
	switch et {
	case domain.ErrAbort:
		m := msgClientAbortedBeforeDone
		return &m
	case domain.ErrTimeout:
		m := msgUpstreamTimeoutNoOutput
		return &m
	}
	return causeMessage(cause)
}

// failureMessage 归因文本（与日志 error_message 同一口径，复用 causeMessage）：
// 上游信封 message 优先，退 err.Error()，两者都空 ⇒ 空串（落库保持 NULL 语义）。
func failureMessage(cause error) string {
	if event, ok := cause.(*responsesEventFailure); ok && event.input.code != "" {
		return event.input.message // 同源文案已经有界；空值不回退 SDK 错误文本。
	}
	if m := causeMessage(cause); m != nil {
		return *m
	}
	return ""
}

// message 归因文本的落盘形式（空 ⇒ nil，保持 NULL 语义：不留空串）。
func (f streamFailure) message() *string {
	if f.Message == "" {
		return nil
	}
	m := f.Message
	return &m
}
