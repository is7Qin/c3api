# internal/credential — 凭据类型词表

## 职责

- 定义 `credential.Type` 与 `IdentityGroup()`：codex-oauth/codex-pat/siwc 同组
  （同一上游 ChatGPT 身份命名空间），BPS 独立，api_key/custom 各自成组。
- **形态由两张能力表（`caps.go`）单点定义**：`typeCapsTable`（键 `Type`：通道身份 `ch` +
  **上游面 `face`** + `validTplExt` + `supportsContinuation` + `loginOnly` +
  `oauthColumns` + `managedFiles`）与 `channelCapsTable`（键 `Channel`：`validAcctExt`、`convertedResponses`）；
  `UsesStaticKey`/`IsCodex`/`IsBPS`/`UpstreamFace` 等方法是它们的只读投影。
  加列前的判断句写在 `caps.go` 的治理注释里：**它是否由通道唯一决定？** 是 ⇒ 进
  `channelCapsTable`；否 ⇒ 进 `typeCapsTable`。`face` 走后者——`ChannelCodex` 里就有
  两个面。
- `Type.MediaCapabilities` 从已知凭据的上游面派生路由资格，供静态传输投影与 WS 后续帧共用，不保证保真：
  静态与 Codex 后端允许三类已知特性，SIWC 仅允许普通嵌套音频（其中 `input_audio` 块由 SDK 在出站前剔除），
  BPS 和未知类型不具备媒体资格。
  `SupportsManagedFiles` 是独立的逐类型资格，只有 `api_key` 支持。
- **五条正交轴，别互相推导**：通道（`ChannelOf`：谁鉴权，今天 codex/bps/static）≠
  上游面（`UpstreamFace`：打哪个上游面，static-key / codex 后端 / BPS / SIWC 平台面）≠
  能力（`supportsContinuation`：能不能服务端续接）≠ 创建面（`LoginOnly`：只能由专属
  登录流程创建）≠ 凭据列组（`UsesOAuthColumns`：oauth 三列 vs `codex_pat_key`）。现成
  反例：`siwc` 在 codex 通道里但**面是平台面**、**不支持续接**（平台面 `store=false`）且
  **登录专属**；`codex-pat` 与 `codex-oauth` **同通道同面同创建面**却分属两种列组；
  `bps` 在另一通道却也是登录专属 + oauth 列组。`TestContinuationCapabilityIsNotChannel`、
  `TestFaceFrozen` 与 `TestTypeBehaviorFrozen` 各钉住一半。
- **互换性只问面，不问通道/能力/创建面**：`Type.SameUpstreamFace` 是**唯一**消费形状
  （模板切换、模板改型、ext 行 vs 模板三处围栏共用）。调用方**不得**再写位比较——
  `a.IsBPS() == b.IsBPS()` 会放行同通道跨面（`codex-oauth ↔ siwc`）与异通道跨面
  （`bps ↔ siwc`）；`a.LoginOnly() != b.LoginOnly()` 挡住前者却仍放行后者。
  `TestUpstreamFacePartition` 逐对全枚举 7×7 钉住四组划分 + 非法类型恒 false。
- **分发**一律走 `ChannelOf`——调用方按通道分支，不再问类型谓词
  （`internal/proxy` 侧由 `credential_channel_gate_test.go` 的 AST 门禁禁止）。
- `UsesStaticKey`/`IsCodex`/`IsBPS` 仍是调用方判断凭据形态的入口（本轮不改 84 处调用点）；
  但**新**代码要分发时用 `ChannelOf`，别加新的 `Is*` 谓词；判断"是否登录专属"用
  `LoginOnly()`，判断"两个类型能不能互换/共处"用 `SameUpstreamFace`——三件事，别在
  调用方写 `t == TypeBPS || t == TypeSIWC` 或任何位比较。
- 本包**不再承载凭据分发**：`Registry`/`Provider`/`New`/`For` 已删。静态通道的取值由
  `internal/proxy` 的 `credentialFor` 按 `UsesStaticKey()` 直读 `Selection.UpstreamKey`
  （`credential_for_test.go` 锁住返回值与两条错误文案）；别为「以后可能有 HTTP 面多头」
  复活恒等层——真要支持时按 `ChannelOf` 加分支。
- `ErrUnsupported` 仍常驻本包作为**跨包 sentinel**，不得随 Registry 一起删：
  `internal/sdkbridge/bps.go` 在包它，`cmd/server/wiring_billing.go` 在 `errors.Is` 它
  （BPS 探测的凭据不可用 → 400）。

## 不变量

- 新增类型的动作 = `typeCapsTable` 加一行 + `IdentityGroup` 补 case + 同步 `caps_test.go` 的
  三张手抄矩阵（`TestTypeBehaviorFrozen` / `TestChannelFrozen` / `TestFaceFrozen`）
  + 全枚举划分 `TestUpstreamFacePartition`。
  漏改**表行或任一 golden** → 红；但只加 `Type` 常量、不加表行 → 编译通过、全门禁绿，
  此时 `Valid()` 恒 false，该类型被上游 fail-closed 显式拒绝，不会被静默选中。
  新增 `Channel` 常量则必须给 `channelCapsTable` 补行（`TestCapsTablesSplitByAxis` 钉住覆盖率：
  漏行会让 `ValidAccountExt` 静默恒 false）。拆表后 `validAcctExt` 与通道矛盾在类型上不可表达；
  剩下的列之间**不存在跨列不变量**（`ch` ⇔ `validTplExt`、`ch` ⇔ `oauthColumns` 都是错的
  断言：codex-pat 与 codex-oauth 同通道却不同列组）。**golden 仍是唯一的跨类型锁**；
  表外语义（13 个布尔谓词恒 false、`IdentityGroup` 自成一组）由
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
- `oauthColumns` 只回答「凭据存在哪组列」，**不**回答「能不能刷新/怎么轮转写回」。同键
  重导都走 `AdminReimportAccountExtCAS`：codex-oauth 只写三列，SIWC 还要与 `siwc` 子树
  同源替换。SDK 刷新仍走 `WriteOAuthRotationCAS`（K + 旧 AT 双围栏），与重导无关。

## 最近变更

- 2026-12（`platform-session-sticky-slots`）：新增 `Type.SupportsConversationBook()`
  （= `UpstreamFace() == FaceCodexBackend`，与 `HasUsageFace` 同源同表达式）与它的
  **函数形转发** `SupportsConversationBook(t Type)`（调度层的装配点手里是一枚 `Type`
  值）。它不是新轴/新位：**会话簿只服务 codex 后端面**——平台面 SIWC 是 `store=false`，
  SDK 对「平台面 + WithConversation」显式拒绝（`ErrSIWCProfileUnsupported`）。唯一消费
  点是调度层的 `bookable`（`Selection.Conversation` 的第二个合取项）；`internal/proxy`
  不得按凭据类型分支，适配层原先的同款豁免已随本切片删除。`TestPredicatesOnUnknownType`
  枚举 11→**12** 个谓词；新增 `TestSupportsConversationBook`（7 类型真值表 + 与
  `HasUsageFace` 逐类型一致）与 `TestConversationBookCapabilityIsNotContinuation`
  （替身类型证明两位独立）。golden 未扩列（派生投影不加可漂移位）。
- 2026-12（`siwc-quota-error-semantics` D4）：新增 `Type.HasUsageFace()`
  （= `UpstreamFace() == FaceCodexBackend`，golden 扩到 7 类型 × **16** 行为，
  `TestPredicatesOnUnknownType` 枚举 10→**11** 个谓词）。它不是新轴、也不是新判定：
  只是「额度端点 `wham/usage` 只存在于 Codex 后端面」这条事实的**面列投影**，唯一
  消费者是 `/api/admin/accounts/usage`（无额度面 ⇒ `upstream_error="unsupported"`，
  不打上游）。名字刻意不带 `Is`/`Codex`/`BPS`/`ResponsesProvider`：`caps_test.go` 的
  「唯一投影」门禁与 `predicate_budget_test.go` 的调用点预算都不该为它张口子。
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
- 2026-12（`codex-siwc-login` P6b）：新增**上游面轴** `typeCaps.face` + `Face` 四常量
  （`FaceStaticKey`/`FaceCodexBackend`/`FaceBPS`/`FaceSIWCPlatform`）+ 投影
  `Type.UpstreamFace()` 与唯一消费形状 `Type.SameUpstreamFace()`，以及三处围栏共用的
  文案 `FaceBoundaryHint`。它**取代**两处的位比较：`IsBPS()==IsBPS()` 与
  `LoginOnly()!=LoginOnly()`。golden 扩到 7 类型 × 15 行为，新增 `TestFaceFrozen` 与
  `TestUpstreamFacePartition`（四组划分逐对全枚举 + 非法类型恒 false）；谓词预算因
  消掉 3 处 `IsBPS()` 选择器收缩（`mapping.go` 6→4、`template_repo.go` 4→3、
  repository 26→23、全局 50→47）。

## 验证

```bash
go test ./internal/credential -count=1
go test ./internal/credential -run 'TestTypeBehaviorFrozen|TestChannelFrozen|TestFaceFrozen|TestUpstreamFace|TestPredicate' -count=1
```
