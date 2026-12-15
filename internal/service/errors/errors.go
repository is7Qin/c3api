// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package serviceerr 定义 service 层错误哨兵（单一真相）。
//
// 叶子包（零内部依赖）：不 import internal/service 或任何上层包，否则形成
// service → 本包 → service 的 import 环。service 包以别名 re-export
// （var ErrNotFound = serviceerr.ErrNotFound 等）保持既有引用
// （errors.Is(err, service.ErrXxx)）同一哨兵实例语义——80+ 调用点零改动。
package serviceerr

import (
	"errors"
	"fmt"

	"github.com/is7qin/c3api/internal/domain"
)

var (
	ErrNotFound     = errors.New("service: not found")
	ErrInvalidInput = errors.New("service: invalid input")
	ErrConflict     = errors.New("service: conflict")
	// ErrEmailExists 邮箱已被注册（自助注册 RegisterUser / 管理面 CreateUser）→
	// 409。独立哨兵：Error() 面向客户端可读、刻意不含内部 "service: " 前缀；
	// Unwrap 到 ErrConflict，故 httpface 的 409 映射与 errors.Is(err, ErrConflict)
	// 判定均不变——仅把响应文案从裸哨兵换成清晰原因（"email already registered"）。
	ErrEmailExists error = emailExistsError{}
	// ErrPreconditionFailed 乐观锁前置条件不满足（PATCH 的 If-Match 陈旧 → 412）。
	// 与 ErrConflict（body-CAS 陈旧 → 409，仅 recover 的 expected_revision）刻意
	// 分码：header 前置条件与 body-CAS 是两类不同的陈旧判据。
	ErrPreconditionFailed = errors.New("service: precondition failed")
	// ErrForbidden 授权复核失败（spec 2026-10-09 §6.5 I5：静态 admin token / 写事务内
	// 操作者 status/role/token_version 复核不通过 ⇒ 403）。
	ErrForbidden             = errors.New("service: forbidden")
	ErrInvalidCredentials    = errors.New("service: invalid email or password")
	ErrSignupDisabled        = errors.New("service: signup disabled")
	ErrTooManyRequests       = errors.New("service: too many requests")
	ErrMailNotConfigured     = errors.New("service: mail not configured")
	ErrMailQueueFull         = errors.New("service: mail queue full")
	ErrMailChannelTestFailed = errors.New("service: mail channel test failed")
	// ErrUnavailable 可选能力未装配（依赖注入缺省）→ 503。与「故障」区分：
	// 这是部署形态缺失（如未注入协议面），不是瞬时错误。
	ErrUnavailable = errors.New("service: unavailable")
	// ErrUpstream 上游认证/管理端点不可用 → 502。错误细节只进日志（认证端点
	// 响应体可能带内部追踪串，不透给客户端）。
	ErrUpstream = errors.New("service: upstream unavailable")
	// ErrCaptchaRejected 人机验证判定失败（token 无效/过期/重放/action 不符）→ 400。
	// 与 provider 侧的 domain.ErrCaptchaTokenRejected 是**两个不同的哨兵**：那个
	// 永不出现在 HTTP 响应里（只可能是诊断语境），HTTP 层用这一条。
	ErrCaptchaRejected = errors.New("service: captcha verification failed")
	// ErrCaptchaUnavailable 人机验证不可判定（配置不全/provider 未注册/上游或
	// store 故障）→ 503。所有不可用路径的响应体必须**字节相同**（AC-6）。
	ErrCaptchaUnavailable = errors.New("service: captcha unavailable")

	// --- 订阅制（任务 spec `subscription-service` §4.1）---
	//
	// 六条哨兵**全部 Unwrap 到既有已映射哨兵**（`httpface` 的 400/404/409/503 映射
	// 一条不改，HTTP 状态由 D2b 决定）：独立哨兵的意义是让 service/测试能精确判定
	// 失败原因，而不是把「余额不足」伪装成「参数非法」。
	//
	// 为什么用 `subscriptionError` 而不是六个 `errors.New`：干净文案要面向客户端
	// （不能带内部 "service: " 前缀），同时又必须 `errors.Is(err, ErrInvalidInput)`
	// 成立——这正是 `ErrEmailExists` 的形态（`Unwrap → ErrConflict`），这里把它参数化。
	ErrDowngradeNotAllowed  error = subscriptionError{"subscription downgrade is not allowed", ErrInvalidInput}
	ErrInsufficientBalance  error = subscriptionError{"insufficient balance for subscription upgrade", ErrInvalidInput}
	ErrSubscriptionExists   error = subscriptionError{"an active subscription already exists; change or resume it instead", ErrConflict}
	ErrSubscriptionInactive error = subscriptionError{"subscription is not active", ErrConflict}
	ErrPlanUnavailable      error = subscriptionError{"subscription plan is unavailable", ErrNotFound}
	ErrFeatureDisabled      error = subscriptionError{"feature is disabled", ErrUnavailable}
)

// subscriptionError 订阅哨兵载体：干净文案 + Unwrap 到既有已映射哨兵。
// 值类型（零指针、可比较）⇒ 哨兵以值比较，`errors.Is(err, ErrXxx)` 稳定。
type subscriptionError struct {
	msg  string
	wrap error
}

func (e subscriptionError) Error() string { return e.msg }
func (e subscriptionError) Unwrap() error { return e.wrap }

// emailExistsError 邮箱重复哨兵：干净文案 + Unwrap → ErrConflict（409）。零值
// 结构体，哨兵以值比较（errors.Is(err, ErrEmailExists) 稳定）。
type emailExistsError struct{}

func (emailExistsError) Error() string { return "email already registered" }
func (emailExistsError) Unwrap() error { return ErrConflict }

// StatsWindowError 统计窗口拒绝的**线缆载体**（spec §4.4(d)：一个哨兵 + 一个
// 载体类型）：判定属 domain.Admit（本类型不做任何判定），它只把该判定接到既有
// 校验哨兵上——httpface 的 400 映射按哨兵判，语义与引入前完全一致——并携带
// §4.4(c) 的机读字段（httpface 用 errors.As 取值，**禁字符串嗅探**）。
//
// **位置**：本类型必须同时对生产方（internal/service）与序列化方
// （internal/httpface）可见，而 httpface **不能** import internal/service：
// service → internal/auth → httpface 已成环（internal/auth/middleware.go 用
// httpface 写错误响应）。故载体落在本叶子包，service 以类型别名 re-export
// （与 ErrXxx 哨兵同一手法、同一理由），调用点仍写 service.StatsWindowError；
// 这是位置选择，不是第二套类型。
type StatsWindowError struct {
	domain.StatsWindowError
}

// Unwrap 拒绝一律映射既有校验哨兵：errors.Is(err, ErrInvalidInput) 恒成立
// （400 映射的唯一依据，语义与此前各校验 helper 的哨兵一致）。
func (e *StatsWindowError) Unwrap() error { return ErrInvalidInput }

// CarriesWindowFields 该拒绝是否携带 storage / limit_seconds / retention_days /
// effective_* 字段。**白名单**（fail-closed）：只有真正知道"实际存储/上限/截止/
// 生效窗口"的判定才携带——新增拒绝原因默认不携带，绝不自带伪造事实。
// 不带的两类都是"参数本身非法"（`window_invalid`：必填/倒序/时长串不可解析；
// `window_ambiguous`：from/to/window 未恰择一）：它们没有判定出的存储、上限、
// 截止或生效窗口——把被拒的请求窗口回显成生效窗口就是伪造事实（J2b）。
func (e *StatsWindowError) CarriesWindowFields() bool {
	switch e.Reject {
	case domain.StatsRejectWindowTooLong, domain.StatsRejectRawHorizon, domain.StatsRejectCubeHorizon:
		return true
	}
	return false
}

// StatsDaysError 报表 `days` 上限拒绝的线缆载体（P5，spec K17）：报表窗口
// `days` 的天数上限 = **运行时** `usage.stats_retention_days`（与 retention worker
// 同一事实源），超限 ⇒ 400，且错误体必须回带 `max_days` 让前端收敛选择器
// （httpface 用 errors.As 取值，禁字符串嗅探）。
//
// 与 StatsWindowError 的分工：那个承载 from/to 窗口判定的机读字段
// （storage/limit_seconds/retention_days/effective_*），本类型只承载报表的
// 「天数上限」语义（`days` 是端点的天数参数，不是统计窗口形态）——两者不互相
// 复用字段，避免把「days 上限」伪装成「窗口跨度上限」。
type StatsDaysError struct {
	// Days 请求的天数（回显用于错误文案，不含内部细节）。
	Days int
	// MaxDays 运行时上限（= usage.stats_retention_days；> 0 —— 0 = 无上限时不产生本错误）。
	MaxDays int
}

func (e *StatsDaysError) Error() string {
	return fmt.Sprintf("service: report days %d exceeds max_days %d (usage.stats_retention_days)", e.Days, e.MaxDays)
}

// Unwrap 同 StatsWindowError：拒绝一律映射既有校验哨兵（400 映射的唯一依据）。
func (e *StatsDaysError) Unwrap() error { return ErrInvalidInput }
