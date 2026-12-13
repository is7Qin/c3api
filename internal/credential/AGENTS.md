# internal/credential — 凭据类型词表

## 职责

- 定义 `credential.Type` 与 `IdentityGroup()`：codex-oauth/codex-pat/siwc 同组
  （同一上游 ChatGPT 身份命名空间），BPS 独立，api_key/custom 各自成组。
- **形态由两张能力表（`caps.go`）单点定义**：`typeCapsTable`（键 `Type`：通道身份 +
  `validTplExt` + `supportsContinuation` + `loginOnly` + `oauthColumns`）与
  `channelCapsTable`（键 `Channel`：`validAcctExt`）；`UsesStaticKey`/`IsCodex`/`IsBPS`
  等方法是它们的只读投影。
- **四条正交轴，别互相推导**：通道（`ChannelOf`：谁鉴权，今天 codex/bps/static）≠
  能力（`supportsContinuation`：能不能服务端续接）≠ 创建面（`LoginOnly`：只能由专属
  登录流程创建）≠ 凭据列组（`UsesOAuthColumns`：oauth 三列 vs `codex_pat_key`）。现成
  反例：`siwc` 在 codex 通道里但**不支持续接**（平台面 `store=false`）且**登录专属**；
  `codex-pat` 与 `codex-oauth` **同通道同创建面**却分属两种列组；`bps` 在另一通道却
  也是登录专属 + oauth 列组。`TestContinuationCapabilityIsNotChannel` 与
  `TestTypeBehaviorFrozen` 各钉住一半。
- **分发**一律走 `ChannelOf`——调用方按通道分支，不再问类型谓词
  （`internal/proxy` 侧由 `credential_channel_gate_test.go` 的 AST 门禁禁止）。
- `UsesStaticKey`/`IsCodex`/`IsBPS` 仍是调用方判断凭据形态的入口（本轮不改 84 处调用点）；
  但**新**代码要分发时用 `ChannelOf`，别加新的 `Is*` 谓词；判断"是否登录专属"用
  `LoginOnly()`，别在调用方写 `t == TypeBPS || t == TypeSIWC`。
- 本包**不再承载凭据分发**：`Registry`/`Provider`/`New`/`For` 已删。静态通道的取值由
  `internal/proxy` 的 `credentialFor` 按 `UsesStaticKey()` 直读 `Selection.UpstreamKey`
  （`credential_for_test.go` 锁住返回值与两条错误文案）；别为「以后可能有 HTTP 面多头」
  复活恒等层——真要支持时按 `ChannelOf` 加分支。
- `ErrUnsupported` 仍常驻本包作为**跨包 sentinel**，不得随 Registry 一起删：
  `internal/sdkbridge/bps.go` 在包它，`cmd/server/wiring_billing.go` 在 `errors.Is` 它
  （BPS 探测的凭据不可用 → 400）。

## 不变量

- 新增类型的动作 = `typeCapsTable` 加一行 + `IdentityGroup` 补 case + 同步 `caps_test.go` 的
  两张手抄矩阵（`TestTypeBehaviorFrozen` / `TestChannelFrozen`）。
  漏改**表行或任一 golden** → 红；但只加 `Type` 常量、不加表行 → 编译通过、全门禁绿，
  此时 `Valid()` 恒 false，该类型被上游 fail-closed 显式拒绝，不会被静默选中。
  新增 `Channel` 常量则必须给 `channelCapsTable` 补行（`TestCapsTablesSplitByAxis` 钉住覆盖率：
  漏行会让 `ValidAccountExt` 静默恒 false）。拆表后 `validAcctExt` 与通道矛盾在类型上不可表达；
  剩下的列之间**不存在跨列不变量**（`ch` ⇔ `validTplExt`、`ch` ⇔ `oauthColumns` 都是错的
  断言：codex-pat 与 codex-oauth 同通道却不同列组）。**golden 仍是唯一的跨类型锁**；
  表外语义（10 个布尔谓词恒 false、`IdentityGroup` 自成一组）由
  `TestPredicatesOnUnknownType` / `TestIdentityGroupOnUnknownType` 单独咬住。
- 五个消费层目录（repository/service/domain/sdkbridge/probe）的凭据谓词调用点是**预算**，
  只许变短：`predicate_budget_test.go` 逐文件精确计数 `IsCodex`/`IsBPS`/`IsResponsesProvider`
  的 SelectorExpr（含方法值、作为参数传递），新增与删除都红（预算是清单不是上限）。
- 身份组决定账号查重作用域，不能按名称猜。
- 包内不许新增按类型判定的 helper（`TestCredentialPkgOwnsNoTypePredicateHelper` 反向门禁）。
- BPS 非静态 key；BPS 模板的 `SupportedFormats` 只允许 Responses 两种格式。
- SIWC（`siwc`）是 codex 通道的**能力反例**：`supportsContinuation=false`（OpenAI 平台
  面不允许落盘续接）+ `loginOnly=true`；它复用 oauth 列组（`oauthColumns=true`），协议
  材料在 `codex_identity.siwc` 子树，格式政策只有 Responses 两种（`domain.allowedFormats`）。
- `oauthColumns` 只回答「凭据存在哪组列」，**不**回答「能不能刷新/怎么轮转写回」：codex-oauth
  走 `AdminWriteOAuthRotationCAS`（只写三列），SIWC 必须走 `AdminUpsertAccountExtCAS`
  （oauth 三列 + `siwc` 子树同源替换）。消费点是批量导入的凭据列分支
  （`service/ext_codex_import.go`），别把它当成轮转判据。

## 最近变更

- 2026-12（`codex-siwc-login` S2a）：新增 `TypeSIWC` + `typeCaps.loginOnly` +
  `Type.LoginOnly()` 只读投影；`IdentityGroup` 的 codex 分支扩为三成员；golden 扩到
  7 类型 × 13 行为。
- 2026-12（`codex-siwc-login` S2b）：`CreateAccount` 的 BPS 字面量分支改用
  `Type.LoginOnly()` ⇒ `predicate_budget_test.go` 的 `service/account.go` 计数 5→4、
  service 上限 16→15、全局总量 55→54。**预算是清单不是上限**，因此这次是"删除一个
  调用点"的合法收缩；后续新增 `Is*` 调用点仍必须显式抬预算并在评审里说明理由。
- 2026-12（`codex-siwc-login` P6-F8）：新增 `typeCaps.oauthColumns` +
  `Type.UsesOAuthColumns()` 只读投影（codex-oauth/bps/siwc 为 true，codex-pat 为 false），
  替换 `service/ext_codex_import.go` 里 `oauth || bps || siwc` 的三元 OR 链；golden 扩到
  7 类型 × 14 行为，`TestPredicatesOnUnknownType` 枚举 9→10 个谓词。**两处手抄矩阵仍在
  同一文件**（`caps_test.go`），没有扩散到第二个矩阵文件。

## 验证

```bash
go test ./internal/credential -count=1
go test ./internal/credential -run 'TestTypeBehaviorFrozen|TestChannelFrozen|TestPredicate' -count=1
```
