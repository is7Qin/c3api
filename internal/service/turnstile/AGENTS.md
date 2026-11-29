# internal/service/turnstile — Turnstile provider（CAPTCHA 唯一实现）

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。spec：`captcha-provider` §2.3。

## 为什么有这个包

人机验证要做成 provider（K4：可更换），而"换 provider 时什么会变"只有三件事：
选路名、token 有效期、以及"拿 token 问上游拿结论"。这三件事各自成方法 ⇒ `domain.CaptchaProvider`
（3 方法接口）。本包是该接口的 **Turnstile 实现**：一次 `siteverify` POST 换
`(action, err)`，其余判定（purpose 比对、重放消费、HTTP 状态映射）全部在上层。

## 职责 / 入口

`turnstile.go` 的 `New(hc *http.Client)` / `Name` / `TokenValidity` / `Verify`：

- `New(hc)`：HTTP 客户端由组合根注入（`cmd/server/wiring_billing.go` 定 5s 超时、
  不跟随重定向、`Proxy = nil` 不走 HTTP_PROXY）。生产端点恒 `officialURL`，
  `endpoint` 字段**不导出**，测试在同包内白盒构造 `&Provider{hc: srv.Client(), endpoint: srv.URL}`
  ——**不要**为测试导出第二个构造器（那等于给生产开一条"改端点"的后门）。
- `Verify(ctx, secret, token)`：表单只发 `secret` + `response`（**不发 `remoteip`**：
  默认可由请求头伪造；**不发 `idempotency_key`**：对 1:1 转发无意义；**不重试**）。
  5s context 超时不可放宽（§0.3 的前提之一）；响应体 `io.LimitReader(4KiB+1)` 限长。
- `success:false` 按**「谁的错」二分**（唯一规则）：
  - `invalid-input-response` / `timeout-or-duplicate` / `missing-input-response`
    ⇒ `domain.ErrCaptchaTokenRejected`（用户侧，上层 400 且**不记日志**）；
  - `invalid-input-secret` / `missing-input-secret` / `internal-error` / **`bad-request`**
    / 任何未知码 / 空 codes ⇒ transport 错误（上层 503 + Warn）。

## 不变量

- **不 import `pkg/logx`、不写日志**（架构矩阵 `{from: internal/service/turnstile, to: [internal/domain]}`
  钉死）：只有 3 条日志在 `internal/service/captcha.go`，provider 只返回错误值。
- **错误串不含 secret / token**（AC-11）：只有状态码与错误码分类。
- **不比对 purpose/action**：provider 只回答"校验成了、绑的哪个 action"，purpose 的
  生命周期属于编排层。
- **没有豁免分支**（X6）：生产与测试共用同一个 `Verify`；测试造"action 不符"让假服务
  回显错误 action 即可，比跳过校验更真实。
- `bad-request` 归 503 不归 400：它的原文是 "Check request format and parameters"，
  那是我方表单格式问题；归 400 会让一次字段改名表现为「全量静默 400」。

## 验证

```bash
go test -count=1 ./internal/service/turnstile/
```
