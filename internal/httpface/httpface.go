// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package httpface 是 HTTP 响应面的**收敛点**：错误体、JSON 写出、分页/统计窗口
// 参数解析。管理面（internal/handler）、用户面（handler/user）、传输壳
// （internal/server）与 auth 中间件共用这一份。
//
// 边界（必须守）：
//   - 只放「HTTP 报文层的形状与序列化」，不放业务语义；
//   - 不新增对 internal/handler、internal/service、internal/repository 的依赖；
//   - 新依赖必须依然是叶子级（domain / service/errors）。
//
// 历史：本包原住在 handler 子树下，是纯位置错误（server/auth 因此要在架构账本里
// 登记 P6 债）。搬到顶层是纯搬包、零逻辑改动；代价是 allow 矩阵多了三条显式
// 白名单（handler/server/auth 各一条）——依赖还在，只是从「寄生在 handler
// 子树里」变成了「顶层中立包 + 显式边」。
package httpface

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	serviceerr "github.com/is7qin/c3api/internal/service/errors"
)

// WriteJSON 写 JSON 响应（Content-Type application/json + encoder 编码，
// 含尾换行——与各包历史副本逐字节一致）。
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteErr 写 {"error": msg} JSON 信封。
func WriteErr(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]any{"error": msg})
}

// 统计响应回显头（spec-stats-window-plan-2026-09-25 §4.4(b)）：三个 200 体是
// **裸数组**（加字段即破契约）⇒ 生效窗口与实际存储只能走响应头。
const (
	// HeaderStatsEffectiveFrom 本次读取真正使用的窗口下界（RFC3339，UTC）。
	HeaderStatsEffectiveFrom = "X-Stats-Effective-From"
	// HeaderStatsEffectiveTo 本次读取真正使用的窗口上界（RFC3339，UTC，半开）。
	HeaderStatsEffectiveTo = "X-Stats-Effective-To"
	// HeaderStatsStorage 本次读取实际使用的存储（cube|raw）。
	HeaderStatsStorage = "X-Stats-Storage"
)

// WriteStatsEcho 写三个回显头，值**直接取自 service 判定后回传的 Exec**。
// 调用方绝不重算窗口判定：判定 owner 只有 domain.Admit 一处（重算即第二份
// 判定，而两份判定的 now 不同还可能给出不同窗口，回显就会撒谎）。
//
// 无跨源部署（管理台/用户台同源由本进程服务），故不需要
// Access-Control-Expose-Headers；若将来跨源，这三个头必须先暴露。
func WriteStatsEcho(w http.ResponseWriter, exec domain.Exec) {
	h := w.Header()
	h.Set(HeaderStatsEffectiveFrom, exec.From.UTC().Format(time.RFC3339))
	h.Set(HeaderStatsEffectiveTo, exec.To.UTC().Format(time.RFC3339))
	h.Set(HeaderStatsStorage, exec.Storage.String())
}

// ClampLimit 分页 limit 统一钳制（上限 200，与 /usage_logs 同语义）：超限
// 裁剪到 200；≤0 原样透传（repo 归一下限 ≤0→20）。管理面误操作
// limit=2147483647 不再全表物化（spec 2026-08-17 边界收敛，6 端点共享）。
func ClampLimit(l int) int {
	if l > 200 {
		return 200
	}
	return l
}

// WriteServiceErr 统一把 service 错误映射为 HTTP 状态（映射表唯一一份）。
// 404 输出 err.Error()（service 层已把缺失 id 详情包装进 ErrNotFound，与
// 批量 404 同语义）；未命中哨兵 → 500 "internal error"（不泄露内部细节）。
// 400 额外序列化统计窗口拒绝的机读字段（spec §4.4(c)）。
func WriteServiceErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, serviceerr.ErrNotFound):
		WriteErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, serviceerr.ErrInvalidInput):
		writeInvalidInput(w, err)
	case errors.Is(err, serviceerr.ErrConflict):
		WriteErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, serviceerr.ErrPreconditionFailed):
		WriteErr(w, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, serviceerr.ErrForbidden):
		WriteErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, serviceerr.ErrInvalidCredentials):
		WriteErr(w, http.StatusUnauthorized, err.Error())
	case errors.Is(err, serviceerr.ErrSignupDisabled):
		WriteErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, serviceerr.ErrTooManyRequests):
		WriteErr(w, http.StatusTooManyRequests, err.Error())
	case errors.Is(err, serviceerr.ErrMailNotConfigured):
		WriteErr(w, http.StatusInternalServerError, err.Error())
	case errors.Is(err, serviceerr.ErrMailChannelTestFailed):
		WriteErr(w, http.StatusInternalServerError, err.Error())
	// 人机验证（spec captcha-provider §2.4）：两个哨兵各是一个面——用户侧 token
	// 问题 400（body 逐字 "service: captcha verification failed"，AC-2 断言它），
	// 我方不可判定 503（所有不可用路径 body 字节相同）。400 走普通信封而非
	// writeInvalidInput：captcha 拒绝没有统计窗口的机读字段。
	case errors.Is(err, serviceerr.ErrCaptchaRejected):
		WriteErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, serviceerr.ErrCaptchaUnavailable):
		WriteErr(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, serviceerr.ErrUnavailable):
		WriteErr(w, http.StatusServiceUnavailable, err.Error())
	case errors.Is(err, serviceerr.ErrUpstream):
		WriteErr(w, http.StatusBadGateway, err.Error())
	default:
		WriteErr(w, http.StatusInternalServerError, "internal error")
	}
}

// errBody 错误信封（`{"error": ...}` + 统计窗口拒绝时的可选机读字段）。
// 除 error 外**全部可选**（省略而非零值）：既有客户端不受影响。
type errBody struct {
	Error string `json:"error"`
	// Reason 线缆原因串（§4.4(d) 映射表的唯一来源 = domain.StatsWindowReject.String）。
	Reason string `json:"reason,omitempty"`
	// Storage 判定所依据的实际存储（`window_invalid` 省略——J2b）。
	Storage string `json:"storage,omitempty"`
	// LimitSeconds 成本上限秒数（仅 `window_too_long`；上限 0 = 无上限，故不出现）。
	LimitSeconds int64 `json:"limit_seconds,omitempty"`
	// EffectiveFrom/EffectiveTo 判定后的生效窗口（`window_invalid` 省略——回显
	// 一个"非法的请求窗口"会假装它是生效窗口）。
	EffectiveFrom string `json:"effective_from,omitempty"`
	EffectiveTo   string `json:"effective_to,omitempty"`
	// RetentionDays 覆盖判定所依据的最保守保留天数（仅 `*_horizon`）。
	RetentionDays int `json:"retention_days,omitempty"`
	// MaxDays 报表 `days` 参数的运行时上限（仅 K17 的「天数超限」400；= 运行时
	// usage.stats_retention_days）。前端据此收敛天数选择器（禁前端写死天数）。
	MaxDays int `json:"max_days,omitempty"`
}

// writeInvalidInput 400 路径：先按哨兵判（不变），再以 errors.As 取统计窗口
// 载体补机读字段——**禁字符串嗅探**（spec §4.4(d) 指定的唯一取值手段）。
// 非统计窗口的校验错误（绝大多数 400）走同一信封且零可选字段，字节输出与
// 引入前逐字节一致。
func writeInvalidInput(w http.ResponseWriter, err error) {
	body := errBody{Error: err.Error()}
	// P5 K17：报表 days 超运行时上限 ⇒ 错误体回带 max_days（前端收敛选择器）。
	// 与统计窗口载体是**两个独立类型**（一个是 from/to 窗口判定、一个是天数上限），
	// 各自 errors.As，不互相借用字段。
	if derr, ok := errors.AsType[*serviceerr.StatsDaysError](err); ok {
		body.MaxDays = derr.MaxDays
	}
	if werr, ok := errors.AsType[*serviceerr.StatsWindowError](err); ok {
		// reason 词汇表以 §4.4(d) 映射表为唯一来源，此处不重复枚举。
		body.Reason = werr.Reject.String()
		if werr.CarriesWindowFields() {
			body.Storage = werr.Storage.String()
			body.LimitSeconds = werr.LimitSeconds
			body.RetentionDays = werr.RetentionDays
			body.EffectiveFrom = rfc3339OrEmpty(werr.EffectiveFrom)
			body.EffectiveTo = rfc3339OrEmpty(werr.EffectiveTo)
		}
	}
	WriteJSON(w, http.StatusBadRequest, body)
}

// rfc3339OrEmpty 零值时刻 → 空串（omitempty 省略该字段）。
func rfc3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
