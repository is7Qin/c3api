# internal/service/errors — service 层错误哨兵（`serviceerr`）

> 根 `AGENTS.md` 覆盖项目级约定；与 `storeerr` / `paymenterr` 的分工见各自 `AGENTS.md`。

## 为什么是独立叶子包

**叶子包（零内部依赖）**：不 import `internal/service` 或任何上层包，否则形成
`service → 本包 → service` 的 **import 环**。

`service` 包以**别名 re-export**（`var ErrNotFound = serviceerr.ErrNotFound` 等）保持既有引用
（`errors.Is(err, service.ErrXxx)`）**同一哨兵实例**语义——80+ 调用点零改动。

## 不变量

- **16 个哨兵**（package 名是 `serviceerr`，目录名是 `errors`；本次 +2 =
  `ErrCaptchaRejected` 400 / `ErrCaptchaUnavailable` 503——原文档写的 8 是早期值，
  实际以本变量块为准）。captcha 这一对与 provider 侧的
  `domain.ErrCaptchaTokenRejected` **不是同一个值**：上层 `httpface` 只认本包的，
  provider 那条永不进 HTTP 响应。
- **必须是同一 error 值**：`service` 侧只留别名，**不要** `errors.New` 新实例。
- `StatsWindowError` 是带机读字段的类型化错误（`httpface.WriteServiceErr` 用 `errors.As` 取它，
  **禁止字符串嗅探**）。
- **HTTP 状态映射表在 `internal/httpface`**，不在本包。

## 验证

```bash
go test ./internal/service/errors/ -count=1
```

## 订阅制六哨兵（spec `subscription-service` §4.1）

`ErrDowngradeNotAllowed` / `ErrInsufficientBalance` → `ErrInvalidInput`（400）、
`ErrSubscriptionExists` / `ErrSubscriptionInactive` → `ErrConflict`（409）、
`ErrPlanUnavailable` → `ErrNotFound`（404）、`ErrFeatureDisabled` → `ErrUnavailable`（503）。
六条都用 `subscriptionError{msg, wrap}` 载体（干净文案 + `Unwrap` 到既有已映射哨兵），
**HTTP 状态由 D2b 决定**——本切片只保证 `errors.Is(err, ErrInvalidInput|ErrConflict|ErrNotFound|
ErrUnavailable)` 全部成立，因此 `httpface` 一行都不用改。

