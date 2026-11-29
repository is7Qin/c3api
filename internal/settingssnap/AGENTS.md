# internal/settingssnap — settings 全量内存快照

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。

## 职责

`settingssnap.go` 的 `Snapshot` / `New` / `SettingsLoader`：settings 全量内存快照的**唯一事实源**。
`Service` 与 `MailWorker` 同源共享单个 `*Snapshot`（单指针，无双快照分叉）。

## 不变量

- **叶子包**：仅依赖 `internal/domain` + `pkg/logx` + 标准库。**不 import `internal/repository`**
  （防环——`SettingsLoader` 窄接口由 repos/fakeStore 结构性满足）。
- **单指针共享**：不要造第二个快照实例，否则两处会漂移。
- **解析型设置从新 map 解析**（`domain.CaptchaSetting` 是现行唯一一例）：`Reload` 里
  必须从刚构造的 `m` 取原始值（`captchaValue(m)`）再 `domain.ParseCaptchaConfig`，
  **不得**用 `s.Value(key)`——那读的是上一代 `ptr`，写在 `s.ptr.Store(&m)` 之前，
  会让"保存要两次才生效"（AC-13 专抓这一条）。解析失败只 ERROR 日志、**显式
  `Store(nil)`** ⇒ 上层 fail-closed 503。**刻意不保留上次的好值**：上次好值是"全关"、
  而库里现在写着 `login:true` 时，保留旧值就是静默零防护（fail-open），比 503 危险得
  多；而 fail-closed 的逃生门只是一行 `DELETE`（`ParseCaptchaConfig("")` 返非 nil 空
  配置 ⇒ 全关）。`s.log` 可为 nil（`New(store, nil)`），`logx.Logger.Error` 对 nil
  接收者直接返回。

## 验证

```bash
go test ./internal/settingssnap/ -count=1
```
