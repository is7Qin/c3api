# internal/service — 业务逻辑与探测控制面

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲 service
> 目录职责与探测入口的控制面契约。

## 职责 / 入口

- 一资源一文件；错误哨兵在 `internal/service/errors`；全部持久化经 `Store`。
- 单账号单模型探测入口：`ProbeAccount`（`probe.go`）。它负责输入校验、组装
  `domain.ProbeSpec`（非 BPS）或 `BPSAccountProbeRequest`（BPS）、读取账号/模板/凭据、
  写一条 `account_probe` 审计。BPS 走 `Deps.BPSProbe`；`Prober==nil` 仅非 BPS 为 500，
  `BPSProbe==nil` 为 BPS 装配错误；仅 BPS 分支调 `probe.FinalizePreview` 与
  `probe.ErrorCodeDetail`。
- **准入**：`probe_limit.go` 的 `probeLimiter` 在**仓储读取之前**获取，容量严格为
  `domain.ProbeMaxConcurrency` 个执行槽 + `domain.ProbeMaxWaiters` 个等待位；
  等待位只在排队期间持有。队列满 → 固定 `probe busy`。
- **唯一总期限**：service 在输入校验后创建 `context.WithTimeout(ctx, domain.ProbeTimeout)`；
  store 读取、凭据读取和 `Prober.Probe` 共用这一个 `pctx`。每次 store 返回后、
  模板/出口/凭据校验后、OAuth 过期早退前、调用 prober 前都要先检查 `pctx.Err()`：
  已过期/取消 → `status_code=0` 的固定结论，不再触达后续依赖。
- **日志边界**：只有形成 200 探测结论的路径恰好一条 `account_probe`——准入
  busy/ctx、OAuth 过期早退、prober 结果。validation/404/500/未装配不写。日志字段
  只有账号/格式/模型/状态/延迟/success/error；`output_preview`、`image_previews`
  与请求字段绝不写日志。

## 上游模型目录（template_models.go）

- 两个只读入口：`FetchTemplateUpstreamModels(ctx, id)`（用该模板下已保存的账号
  密钥）与 `FetchUpstreamModelsPreview(ctx, UpstreamModelsPreviewInput)`（现填
  `base_url` + `api_key`，不落库）。两者共用 `fetchUpstreamModels` 一个执行核心：
  准入 → 组装请求 → `modelLister` 判空 → 唯一总期限 → 执行 → 错误映射 → 恰好一条
  日志（`upstream_models`；字段只有 `template_id`/`count`/`truncated`/`duration_ms`，
  失败再加 `status`/`reason`；**base_url / api_key / 响应体绝不进日志**）。
- **准入独立**：`modelsLimiter` 由 `newLimiter(domain.UpstreamModelsMaxConcurrency,
  domain.UpstreamModelsMaxWaiters)` 构造（2 执行 + 8 等待），与 `probeGate` 共用
  实现但**容量独立**——管理面刷目录不得挤占人工探测槽。仍在任何存储读取之前
  获取，满 → 429 `upstream models fetch busy`（`errProbeBusy` 唯一信号）。
- **判定顺序是契约**（已存路径，全部在发请求之前）：模板存在（404）→
  `tpl.CredentialType.UsesStaticKey()`（BPS/codex 族 → 400）→ 该模板下**启用**且
  有 `upstream_key` 的账号按 id 升序首中（`ListAccounts` 分页扫全再排序，查询面
  没有「密钥非空」谓词，`LIMIT 1` 会把空密钥首行误判成「没有账号」）→
  `domain.EffectiveBaseURL`（空 → 400）→ 出口 fail-closed（绑定不可用 → 400
  `账号出口绑定不可用`，绝不回落直连）→ `modelLister == nil`（装配错误 → 500）。
  静态通道判据必须早于 base_url 解析：BPS 有固定端点，顺序反了就会对 BPS 端点发
  `/v1/models`。
- **地址**：`upstreamModelsEndpoint` 复用 `validateBaseURL`（可解析 + 拒 `/v1`
  结尾）+ 剥尾斜杠拼 `domain.UpstreamModelsPathTail`（`/v1/models`）；完整 URL 上限
  `domain.UpstreamModelsMaxBaseURLLen`。**不收紧** scheme 白名单（那会改变既有
  base_url 的接受集，属另一任务）：非 http(s) 在传输层以固定 502 显式失败。
- **错误映射**：`*domain.UpstreamModelsStatusError` → `fmt.Errorf("%w: %s",
  ErrUpstream, statusErr.Error())`（文案是「前缀: 固定文案 (status N)」，全部由
  domain 的 `Error()` 拼好）→ 502；日志用的 `status`/`reason` 在映射**之前**从
  状态错误取出（不回头解析文案）。`context.Canceled` 原样透传（客户端断连不是上游
  故障）；未知错误 → `ErrUpstream` + 固定前缀。**不用** `ErrUnavailable`，不新增
  哨兵。
- **只读**：不落库、不改账号状态、不计费、不进调度/规则；出口判据与探测同源
  （`acc.Proxy.EgressSpec()`）；不下发 `request_patch`（目录 GET 没有请求格式）。

## 探测输入契约（account-probe-content）

- `AccountProbeRequest` 的 `Input` / `ImageMode` / `ImageURL` 是 `*string` 三态：
  `nil` = 缺省或显式 null（同义）；非 nil = 显式值（**含空串**，不能压成 nil）。
- `probeFormats` 七值：chat / responses / responses-ws / anthropic / images / search / gemini
  （gemini 走 `/v1beta/models/{model}:generateContent`，鉴权头 `x-goog-api-key`）。
- **全部无存储校验在 store 与准入之前完成**（非法输入只返回固定文案，不占探测槽）：
  - `input`：缺省/null → 格式默认值（文本 `hi`、images generations
    `A simple red apple on a white table`、images edits `Turn this image into a
    watercolor painting`、search `OpenAI`）；显式值先 `TrimSpace`，空 →
    `probe input is empty`，trim 后 UTF-8 字节 >8192 → `probe input exceeds 8192 bytes`。
  - `image_mode`：images 缺省/null → `generations`；空串/非法 →
    `probe image mode invalid`；非 images 出现任何非 null 值（含空串）→
    `probe image mode unexpected`。
  - `image_url`：任何非 null 值 UTF-8 字节 >6 MiB → `probe image url exceeds 6 MiB`；
    非 images 出现任何非 null 值（含空串）→ `probe image url invalid`；edits
    缺省/null/空串 → `probe image url required`，非空值必须 http(s) 或
    `data:image/<mime>;base64,...`（否则 `probe image url invalid`）；generations
    非空值 → `probe image url invalid`。
  - 校验错误文案固定、**不回显 image_url/原值**；`WriteServiceErr` 只能看到固定文案。
- 模板资格仍由 `Template.FormatSupports(format, model)` + `Serves/HasModelSpace`
  判定；`openai-images`/`openai-search` 必须显式出现在模板 `supported_formats`。
- 组装 `ProbeSpec` 时把已校验的 `Input`/`ImageMode`/`ImageURL` 原样传入；prober
  不再提供第二份默认值。

## 探测规则的服务面（spec probe-conditions）

- **写面校验矩阵**（`probe_rule.go` 的 `validateProbeRuleInput`/`validateProbeRuleFields`/
  `validateProbeRuleTargets`，纯函数、不查库）：`format` 只允许四值文本格式；`kind`
  = `answer|reachability|latency`；`kind != answer` ⇒ `expect_regex` 必须为空；
  `latency` ⇒ `latency_budget_ms >= 1`，其余 kind ⇒ 必须为 0（与迁移 CHECK 双向等价）；
  `labels`——唯一判据是 `domain.NormalizeLabels`（= Marshal + Parse 往返，fail-closed：
  未知事实、非 object、阈值 < 1、非法 key/value、> 8 条、`when` 空或非 object 一律 400，
  **绝不**折成 `{}`），错误文案由 service 包一层 `ErrInvalidInput` ⇒ handler 映射 400；
  **服务端不种子**（缺省 = `{}`，新建 answer 规则的种子初值是**前端**表单，spec §4.5）；
  选择器 id `> 0`、单维 ≤ 200、合计 ≤ 500、
  去重升序（`domain.CanonicalTargets`，空维度**省略键**）。门禁：`TestProbeRuleValidate`。**写面不校验引用存活**（U2 裁决）：软删/不存在/他人的 id
  一律 200 落库，由读面 `target_summary.unmatched` 报告——写面与读面若各有一套
  引用判据，分叉格正是「软删的分组」。
- **脏 targets 三面**（库内 jsonb 解析失败，`repository.ProbeRuleRow.TargetsErr`
  逐条携带 + `domain.ProbeRule.TargetsCorrupt` 同点置位）：
  - 展示面（`ListProbeRules`/`GetProbeRule`）⇒ 200，`targets={}` + `targets_corrupt=true`，
    该条 `target_summary` 留空（不整页 500，也不猜）；
  - 行为面（`RunProbeRuleOnce` 与成员校验，经 `probeRuleTargets` **唯一入口**）⇒
    400 `rule targets unreadable; PUT to repair`，**绝不**把脏值当空选择器求解
    （空 = 探全部账号，就是 fail-open）；
  - worker ⇒ 该规则整条跳过 + `targets_corrupt` 计数 + 推进它的历史命中集到期，
    其它规则照跑（见 `probe_rule_worker.go`）。
- **脏 labels 三面**（库内 jsonb 解析失败，`repository.ProbeRuleRow.LabelsErr` 逐条
  携带 + `domain.ProbeRule.LabelsCorrupt` 同点置位；与 `targets_corrupt` 是**两个
  独立位**，成因与处置都不同）：
  - 展示面（`ListProbeRules`/`GetProbeRule`）⇒ 200，`labels={}` + `labels_corrupt=true`
    （`{}` 是「这条规则不打任何 label」的**合法值**，所以必须靠标记位区分「没声明」与
    「读不懂」）；
  - 行为面（保存/测试）⇒ 400：保存面经 `domain.NormalizeLabels`（入参校验，文案点名
    违规 label 与字段）；测试面经 `probeRuleLabels` **唯一入口**（读库内声明，脏值
    fail-closed ⇒ 400，`cause` 是仓储的 `LabelsErr`——括注进文案、不进错误链，
    `ErrInvalidInput` 仍是 400 面唯一哨兵；`{}` 若被当成解析结果会让测试回执把
    「读不懂」显示成「没声明」）；
  - worker ⇒ 该规则整条跳过 + `labels_corrupt` 计数（`/ops/workers` 的
    `probeRules.labels_corrupt`），其它规则照跑。
- **条件投影刷新**（`probe_rule_conditions.go`，`refreshProbeConditions` 是唯一入口，
  **未导出**）：触发点只有两处——worker 每 tick 批末（本 tick 真探过的账号）与规则
  编辑/删除的历史命中集（事件驱动）。第 ② 个触发点的两条写路径**同构**：历史命中集
  一处读 `ListProbeRuleStates`（编辑：状态行还在），一处由删除语句回传（删除：行已
  随 CASCADE 消失，只能由 `DeleteProbeRule` 的返回值给出），但 ctx 构造
  （`probeConditionsRefreshContext` = `context.WithoutCancel` + 30s 上限）与计数
  落点（`refreshProbeConditions`）是同一份 ⇒ 两条路径在 best-effort、取消免疫、
  `conditions_refreshed`/`conditions_deleted` 覆盖三点上完全一致。纪律：必须在写
  事务**提交后**调用、best-effort（失败只体现为计数差额，不让已提交的编辑/删除
  500）、脱离请求取消（写已提交，客户端断连不该让条件停在旧值）。聚合实现与 SQL
  在 `internal/repository/account_conditions_repo.go`（无条件重算、新鲜度只认
  `probed_at`），service 不复制判据；**数据层门面不自己刷新**（
  `Repository.DeleteProbeRule` 纯委托，只保证「删 + 取回命中集」同语句原子）。
- **越域**：`DeleteProbeRule`/`UpdateProbeRule` 先过账号/规则读面 ⇒ 他人 id 404 且
  **不触发任何刷新**；`GetAccountConditions` 的 404 同样走既有账号读面
  （`account_conditions` 没有 owner 列，`ListAccountConditions` 对越域返回空列表
  ——它与「从未观测」同形，不能当越域判据）；条件读面 DB 故障 ⇒ 500，不返回空列表
  伪装「无条件」。
- **条件读面的两项不同时点**：`GetAccountConditions` 的 `items` 是投影快照
  （`ListAccountConditions`），`labels` **现算**走 `AccountConditionLabels`——与聚合
  **同一 fresh 片段**（`probed_at` 非空 + 双向 fencing），判据是**规则声明的 labels**
  （服务端不认识任何 label key/value 字面量）。不得退回 `ListProbeRuleStates` 的
  `label` 过滤（那条查询没有 fresh 判据：规则停用/编辑后投影删行而旧格仍命中、
  `probed_at IS NULL` 的遗留格也照命中 ⇒ labels 与 items 永久错位，P7-F1）。因此两者的
  差异只来自时间窗（≤1 interval），方向恒为 **labels 不旧于 items**；labels 读不出来 ⇒
  500（不是空标签）。脏 `labels`（库内解析失败）在展示面表现为 `{}` + `labels_corrupt`，
  **不**影响 items（两条正交事实）。
  杀变异用例（漏了全仓不红，spec A6）：service 的
  `TestProbeLabelsAnswerCounterNeedsAnswerKind`（reachability 规则上的陈旧 answer 计数
  不得命中；删掉 (c) 面 SQL 的 `f.kind = 'answer'` 即红 / 脏 `when` 不得命中也不得 500）
  与 `TestProbeLabelsPerRuleThreshold`（阈值 5 + 计数 3 不命中、同账号再来阈值 3 的
  声明才命中；把阈值换成字面量即红）。
- **label 的求值来源**：`ProbeRuleRunResult.Labels` 由 service 经 `probeRuleLabels`
  （行为面**唯一入口**：脏值 fail-closed ⇒ 400，文案点名具体 label 的解析错误）取得
  声明后 `Match(state)` 求得（旁注没有落库行 ⇒ `Kind` 与声明都取 `rule`），
  handler 只搬运；状态列表的声明与 kind 由仓储 join 带回（`ProbeRuleState.Labels` /
  `.Kind`，导出但不进契约，handler 用 `state.Labels.Match(state)`）。
  服务层不写死任何 label key/value/阈值，也不做内联比较。门禁：
  `TestProbeLabelsPerRuleThreshold`（同一计数在两条不同声明的规则上结论必须不同）。
- **哨兵**（§5.4）：`errProbeSkipBudget` / `errProbeSkipFlight`（跳过 =
  `probeRuleSkipError`，推进到期、不写事实列）与 `errProbeLocalUnusable`（账号已删/
  模型不适用/凭据缺失；有自己的计数，**不是** skip）。`targets` 脏值不走哨兵。
- **可观测性**：`ProbeRuleRunner.Stats()` 九计数（`probed` 只统计 `SaveState` 成功的行、
  `skipped_budget`/`skipped_flight`/`lock_missed`/`local_unusable`/`targets_corrupt`/
  `labels_corrupt`/`conditions_refreshed`/`conditions_deleted`），计数器挂在 `Service` 上
  （请求路径的条件重算也往里加），worker 经 `probeRuleCounters()` 共享同一份；
  字段清单同步义务在 openapi 的 `WorkerStatus.stats`。worker 仍不 import `logx`、
  不写日志。

## SIWC 登录编排（`siwc_login.go`，spec §8 A12/A12b）

- **无服务端会话**：pending（state/nonce/PKCE verifier/device_id/redirect_uri/client_id/
  agent_name）由浏览器持有并在 `complete` 回传；service 不落中转状态、不设 TTL、不用
  Redis。`SIWCProvider`（`service.Deps.SIWCLogin`）是协议面端口，实现只在 `sdkbridge`。
- **判定顺序是契约**：`Start` = provider 装配 → 模板类型（`credential.TypeSIWC`）→
  分组存在 → 出口可绑 → 生成 pending；`Complete` = 必填字段（state/verifier/
  callback_url，缺失 → 400）→ 同一套模板/分组/代理 → **才**换码。授权码一次性，先换码
  再拒绝会烧掉用户刚批准的授权。
- **状态是返回值，不是错误**：`authorized`（落库）/`reauth_required`（透传新
  `authorize_url` + 新 pending，`client_id` 已换成回调签发值，**不落库**）/`denied`
  （200，无账号字段）。`reauth_required` 却没有 pending = 装配缺陷 ⇒ 502。
- **错误映射**：`domain.ErrSIWCCallbackInvalid` → 400（形状/state 错，**不是 502**，
  不消费授权码）；`domain.ErrSIWCScopeMissing` → 502 + 「去上游开启计划用量」提示；
  `*domain.SIWCError` → 502，日志只带 `op`/`status`/`request_id`，**body 与
  code/verifier/callback_url 一律不进日志、不进响应文案**。
- **落库复用批量导入核心**：`siwcImportRow` → `newSIWCOAuthRow` → `importCodexAccounts
  (..., TypeSIWC, config)`；幂等键 `(codex_email, codex_account_id=id_token.sub)`。
  新建 = 导入缺省配置（凭据列组判据读能力位 `credType.UsesOAuthColumns()`）；已存在 =
  `updateCodexCredentials` → `AdminReimportAccountExtCAS`，凭据写和清软删同一事务、
  共用首次读取的 C 和 `deleted_at`。只更新对应列组；SIWC/BPS 同时替换自己的 profile，
  以免旧 `client_id` 配新 RT 下次刷新 `invalid_grant`。安装位由仓储自锁内信封沿用，
  不改失效状态或 E。普通编辑与 SDK 轮转不清软删。
- **创建面**：`CreateAccount` 对 `tpl.CredentialType.LoginOnly()`（BPS/SIWC）一律 400，
  判据读能力位而不是类型字面量（谓词预算因此收缩：`service/account.go` 5→4、全局 55→54）。
  **文案按类型分流**：BPS 那句 `use device login to create a BPS account` 是既有契约
  （spec F18 逐字引用），SIWC 给 `use siwc login to create a siwc account`；表外/未来
  登录专属类型落到通用文案。两类共用一句会把操作者指向错误的续期动作（门禁：
  `TestSIWCLoginCreateAccountRejectsGenericCreate` 同时断言两侧文案 +
  `TestCreateAccountRejectsBPSTemplate` 钉住 BPS 原文）。
- **模板切换围栏**（P6b 起叫「上游面围栏」）：`PatchAccount`、批量面
  （`repository.batch.go` 的 `UpdateAccountsBatch`）与模板改型面
  （`repository/template_repo.go` 的 `UpdateTemplate`）**同一个判据**
  `credential.Type.SameUpstreamFace`——问「这两个类型是不是打同一个上游面」。
  同面 `oauth ↔ pat` 照旧放行；跨面一律 400，文案统一带
  `credential.FaceBoundaryHint`（「static-key / codex backend / BPS / SIWC platform」）。
  它取代了先后两条位比较，两条都漏格子：`IsBPS() == IsBPS()` 放行
  `siwc ↔ codex-oauth`（同通道跨面）与 `BPS ↔ SIWC`（异通道跨面）；
  `LoginOnly() != LoginOnly()` 堵住前者、仍放行后者。**别在调用方复写这条判断**，
  也别用 `LoginOnly()` 当「能不能换」的近似——它是**创建面**轴，同一类型可以
  「登录专属但面相同」也可以「非登录专属却跨面」。
  门禁：`TestTemplateSwitchUpstreamFacePatch`（PATCH 5 放行 + 6 拒绝，逐条断言文案与
  行不变）、`TestTemplateSwitchUpstreamFaceBatchRejectsCrossFacePG`（批量 4 条拒绝 +
  同面放行，真库）、`TestTemplateSwitchUpstreamFaceUpdatePG`（模板改型 3 条拒绝 +
  同面放行，真库，在 `internal/repository`）。
- **列组校验**：`validateAccountExt` 的 `case credential.TypeSIWC` 只允许 oauth 列组
  （禁 `codex_pat_key`、要 `codex_oauth_token`），与 oauth/BPS 分支同形；安装位非空是
  全局域不变量（SIWC 照常生成，只是不发送）。
- **探测**：`ProbeAccount` 的凭据分支是**合并的** `case credential.TypeCodexOAuth,
  credential.TypeSIWC`（两者同 oauth 列组、同样不能刷新），过期文案由
  `domain.ProbeTokenExpiredError(tpl.CredentialType)` 一处投影（codex 文案 /
  `domain.ProbeErrorSIWCTokenExpired`），过期早退不发网络请求。不要在 service 里再写
  `if t == TypeSIWC { … }` 的第二份投影：`TestProbeSIWC` 的 codex 对照子用例会红。
- 门禁：`TestSIWCLogin*`（fake provider，编排/幂等/冲突）、`TestSIWCLoginPgRelogin...`
  （真库：client_id 与新 RT 同源、pat 恒空、installation_id 不变）、`TestProbeSIWC`、
  `TestAccountExtSIWCValidation`、`TestSIWCWiring`（未装配 ⇒ 503 + `Features()` 含
  `siwc_login`）。

## 不变量

- 探测只读：不落库、不计费、不改账号状态、不进调度/规则/失败统计。
- 固定文案只引用 `domain.ProbeError*`，不在 service 重复字面量。
- `Prober == nil` 是装配错误（500），不降级为 503。
- 写库后的 publish/reload 副作用必须通过 `context.WithoutCancel` 脱离请求取消。仅 `publishAccountChange` 在本地财务重载和路由标记之后另起 1s 广播期限，包含连接池等待。规则、定价等通用 `publish` 保留原有等待策略，规则快照没有周期重载兜底。
- `CreateAccount` 必须经一次 `WithTx` 覆盖账号、写后代理展开及可选分组，无组也不能提前提交。账号写面在提交后经 `publishAccountChange` 先尝试本地财务 Reload，再标记路由和广播。带归属新建、真实归属变更、删除/批删、带归属软删恢复置 `SupplierView`；单纯启停只保留本地屏障。导入/登录按提交成功行合并一次，恢复用 CAS 成功的原 owner 和原 `DeletedAt`，组查询失败不吞归属位。
- 禁止新增 `Set*` 事后回填；构造环结构性消除。
- **组资格失效契约（spec group-entitlement）**：组资格（`KeyMeta.GroupEntitled`）由
  repository 的 `LoadKeys` 在**装载期**算好，所以所有**改变判据输入**的写路径都必须让
  auth 快照全量重载——**本地 `s.inv.Keys()` + 跨实例 `publish(Change{Keys:true})`**。
  NOTIFY 自播被跳过（`notify/listener.go`）⇒ 只 publish 本地不生效；只 `inv.Keys()` 远端
  不生效。六处清单（每处都在这两个面上，加/删一处都要同步改门禁）：
  1. `SetGroupAssignments`（`assignment.go`）——直接授予集合；`{Multipliers, Keys}`
  2. `SetUserGroups`（`assignment_user.go`）——同上（用户维度）；`{Multipliers, Keys}`
  3. `PatchOrganization`（`org.go`）——**仅 `status != nil`**（kill switch 改组织授予活性）
     走 `inv.Multipliers()+inv.Keys()` + 一条 `{Multipliers, Keys}` NOTIFY；`name`-only
     仍走 `invalidateOrgPolicy`（只 Multipliers）
  4. `ReplaceOrgGroupAssignments`（`org.go`）——组织授予集合；`{Multipliers, Keys}`，
     **不发 `Users`**（成员集合未变——既有门 `org_membership_invalidation_test.go`）
  5. `UpdateGroup`（`group.go`）——`visibility` 变更；本地 `inv.Keys()` + 既有
     `publish{Multipliers, Keys}`
  6. `UpdateGroupsBatch`（`group.go`）——**仅 `p.Visibility != nil`**；`inv.Keys()` +
     `publish{Keys:true}`；name-only 批量改名仍**零失效**
  7. **订阅写路径七类**（`subscription.go` / `payment.go` / `order_admin.go`，spec
     `subscription-entitlement` E1）——订阅授予是组资格与并发下限的**第四输入**，任一
     成功写都改变 `LoadKeys` 的折叠输入 ⇒ 本地 `inv.Keys()` + 一条
     `publish{Users:true, Keys:true}`：
     `CreateSubscription`（开通/排期建行）、`PatchSubscriptionTerms`（组/floor/宽限）、
     `GrantSubscriptionCycle`（推进 `period_end`）、`RevokeSubscription`（授予立即收回）、
     `ChangeSubscription`（条款整体替换；本地同时 `inv.Users()`（扣余额）与
     `inv.Keys()`，远端一条 NOTIFY 带两位）、
     `SetSubscriptionAutoRenew`（`auto_renew` 是派生输入：期末是否进 grace ⇒ 是否保留
     权益）、订单履约（`CompleteOrder` 的 `!alreadyPaid` 和 `ForcePayOrder` 的首次发放均走
     `publishOrderFulfillment`，把 pending 推成 active）。
     门禁 `TestSubscriptionEntitlementInvalidation`（PG 七行表驱动）+ 反向门
     `TestSubscriptionEntitlementInvalidationReverseGates`：`PatchSubscriptionCycle`
     （只改本期授信额度）与 `CheckoutSubscription`（建 pending 采购行，**pending 不
     授予**）只发 `Users`、**不**发 `Keys`；`CompleteOrder` 的幂等重放（`alreadyPaid`）
     零失效。
  不改：成员集合写（`ReplaceOrgMembers`/`RemoveOrgMemberByOwner`/`LeaveMyOrganization`/
  `CreateMyOrganization`/邀请接受 → `invalidateOrgMembership` 的 `Users`）、
  `CreateOrganization`/`CreateGroup`、`DeleteGroup`（组内 key 已 `s.keys.Delete` + 远端已有 `Keys`）。
  成员集合写不需要再发 `inv.Keys()`：`KindUsers` 与 `KindKeys` 共用同一次 `Auth.Reload`
  （`invalidate.go:317`），`LoadKeys` 因此重算 `GroupEntitled`。
  **时效上界**：本实例 ≤（去抖窗口 + 一次 `Auth.Reload`）；远端 ≤（NOTIFY + 去抖 +
  Reload）；兜底 auth-sync 60s——**不承诺固定毫秒数**（照 `org_owner.go` 的措辞），
  门禁不测毫秒数。门禁：`TestGroupEntitlementInvalidation`（表驱动 6 路径 + 反向门
  name-only 零失效 / 不触发 Users；删任一处 `Keys` 必红）+
  `TestGroupEntitlementInvalidationPGVisibility`（真 PG 的 public↔private 端到端）。
- **组资格判据唯一 Go 实现 `groupEntitled(ctx, userID, g) (bool, *domain.Subscription, error)`**
  （`key.go`）：`g == nil || 软删 → false`；public → true；`ListAssignmentsByUser` 命中
  → true；`ListOrgGrantsForUser` 命中 → true；**授予期订阅的 `group_id` 命中 → true**
  （第四输入，spec `subscription-entitlement`）。`checkGroupEligible`（建 key/改组的
  可选性 400/404）与 `upsertKeyMetaInMemory` 的三个调用点（`CreateKey` 已过 ⇒ true；
  `UpdateKey` 改组 ⇒ true、未改组 ⇒ `groupEntitled`（**不得**改调 `checkGroupEligible`
  ——老的非授权 key 仅改名/改额度不能 400）；`RotateKey` ⇒ `groupEntitled`）共用它；
  `s.keys == nil` 时调用点跳过那次额外 DB 读。
  - **订阅读在 public/软删短路之前、且只有一个读点**：`grantingSubscription(ctx,
    userID)`（`key.go`）是订阅权益在 service 的**唯一读点**——一次
    `GetActiveSubscriptionByUser` + `domain.EffectiveSubscriptionStatus` 派生 +
    `domain.SubscriptionGrantsEntitlement` 门控，不授予就返回 nil。`groupEntitled` 与
    `ListGroupsForUser` 都调它；并发 floor 与组资格来源无关，public 组上的订阅用户也
    必须拿到那一行，否则本实例写路径的快照与 `LoadKeys` 的装载期折叠分叉。
  - **第二个返回值只代表「授予期」**（判据是 domain 两个函数，不是 `sub.Status`）：
    状态派生与授予面判定都只发生一次，调用方（`upsertKeyMetaInMemory`）**不要**再判
    `sub.Status`——存储列会滞后于真值。
  - `upsertKeyMetaInMemory(k, u, g, entitled, sub)` 同时写 `GroupEntitled` 与
    `UserMaxConc`：后者 = `users.max_concurrency`，仅当它 `!= 0` 且 `sub != nil` 时与
    `sub.ConcurrencyFloor` 取 max（**0 = ∞，floor 不生效**；与 `LoadKeys` 同一句话）。
  - 门禁：`TestUpsertKeyMetaSubscriptionEntitlement`（假件状态/floor 全格）、
    `TestGroupEntitledSubscriptionPG`（真库上「写路径快照 vs `LoadKeys`」逐字段同源 ⇒
    「首请 200、随后 403」的分叉必红）、`TestGroupEntitledSubscriptionCombinationPG`
    （四来源并集，撤销任一仍授予）。
  - **`floor` 不是硬保证**：低余额窗口 `proxy.capLowBalanceUserConc` 会压低快照值、
    多实例 `concShare` 按实例数分摊，请求期还有其它 cap——本层只负责装载期抬高。

## 最近变更

- 2026-12（`credential-rotation-propagation` 结构性收口）：`AccountExtStore` 移除轮转写方法
  （不带旧 AT 谓词的历史签名）——service 侧从来没有生产调用点：SDK 自刷新的落库面由组合根
  直接投 `repos.AccountExts` 给 `sdkbridge.RotationDeps.Store`，写面只剩仓储的
  `WriteOAuthRotationCAS`（K + 旧 AT 双围栏）。**行为零变更**，只是少了一条更宽的路；
  `pg_account_fencing_service_test.go` 的 SDK 刷新用例改为先读当前 AT 再 CAS。

- 2026-12（`subscription-email` E3，续费失败/宽限邮件提醒）：新增邮件模板 purpose
  `subscription_renewal_failed`（`domain.EmailTemplateSubscriptionRenewalFailed`，管理面
  `ListMailTemplates` 的切片 4→5、openapi enum 两处、web 设置页第 **4** 张卡——后端 5 个
  purpose 里 `invite` 在 UI 侧无卡片，是既有缺口）。`MailSendTask`
  加 `PlanName`/`PeriodEnd`/`GraceDays`/`AmountMillis`（金额单位 **1e-9 USD**），`deliver`
  只在 purpose 匹配时填 vars（`{{amount}}` 走 `httpface.FormatUSDFromMilli` 的整数定点路径，
  `{{period_end}}` 由 sweep 侧预格式化）。sweep 侧：`renewOne` 返回 `(outcome, *renewalFailedMail,
  error)`，只有「余额不足且**新建** pending 单」那一轮非 nil，`SweepOnce` 在事务提交后
  `enqueueRenewalMail`（守卫全部静默、不计 `Failures`、队列满丢弃不补发）。**不变量**：邮件
  永不回滚续费、永不发第二封、日志永不出现邮箱（形状门见 sweep 节：位置断言钉住入队点落在
  `case renewErr != nil:` 之后的 `default:` 分支，`user.Email` 只许出现两处；行为面用 fake 的
  40P01/55P03 事务失败证明「载荷已产生但事务没提交 ⇒ 0 封」）。模板 purpose 一致性
  （`Valid()` / 默认模板 / `ListMailTemplates` 顺序）由 `TestMailTemplatePurposesConsistent`
  从 `domain/email.go` 源码发现 purpose 后逐项断言，新增第 6 个 purpose 时三处漏改即红。
- 2026-12（`subscription-contract` 0024，契约步的业务清理，spec §1.1 / C24-8 / 复核 F1·L8）：
  三条生产行为改动，全部为了让 `orders` 的两条**部分唯一**在真实数据上可满足——
  1. **checkout 关旧未决订阅单**：`CancelAbandonedPurchasePendings` 的单条 SQL 变成
     数据修改 CTE（判定 + 取消订阅行 + 关掉那张过期单），service 侧代码不变。不关那张
     过期单的话，`orders_one_pending_subscription_per_user` 会挡住紧接着的 checkout 新单
     ⇒ 用户永久 409。PG：`TestSubscriptionContractCleanup_PG` 的 checkout 子用例。
     **复核轮 F1 补的第三个洞**：订阅早已 `canceled`/`expired`（吊销、到期、旧版本的弃单
     清理）时，它名下的 pending 单不会被「本语句刚取消的行」覆盖到，同样占名额 ⇒ 第三条
     CTE（`stale`）把该用户名下「挂在终态订阅上」与 `subscription_id IS NULL` 的孤儿未决单
     一起关掉；`active`/`grace`/`pending` 订阅名下的单**不动**（那是用户正在付的钱）。
     PG 双向判据：`TestSubscriptionContractCleanup_PG` 的「canceled 遗留单 ⇒ checkout 成功、
     旧单 closed」与「active/grace ⇒ 仍 409、单不动」；fake 镜像见
     `TestSubscriptionOrderCleanupFakeMirror`。**迟到付款口径**：被关掉的单若仍收到成功
     回调，走既有「已关单收到成功通知」分支（`fail_reason='closed'`）——不建周期、不发
     授信、**不写账务行**，钱留在渠道侧等人工退款；`closed` 永不进
     `Σ orders(kind='subscription', status='paid').credit_milli` 的现金流快照。
  2. **吊销/终止关全槽**：`RevokeSubscription` 现在调
     `ClosePendingSubscriptionOrders(subID, -1, -1)`（`-1` = 全槽哨兵，签名不变），
     `terminateSkippedSlotTx` 与 `expireOne` 也从「按槽」改成全槽——终态订阅的任何未决单
     都不可能再被发放，按槽关单会让别的槽（续费槽的余额不足单、升级段历史单）永远挂在
     用户列表里。`terminateSkippedSlotTx` 的 `slot` 形参因此删除（五个调用点同步）。
     **锁序**：吊销先关既有未决单（与付款回调同向），再取 `GetSubscriptionForUpdate`，
     拿锁后用新语句再关全槽，覆盖等待期间提交的续费单；已吊销重放也先关单再返回。
     新单仍可能与付款回调争锁，由 `withSubscriptionWriteRetry` 对 40P01/55P03 有界重试。
  3. **sweep 遇槽级唯一 ⇒ Warn 不失败**：`renewWithBalanceTx` 建续费单的 **23505** 打成
     哨兵 `errPendingSlotConflict`（事务仍必须回滚——PG 在语句报错后不能再 COMMIT），
     `renewOne` 在**事务外** `Warn(reason=pending_slot_conflict)`，冲突本身不计 `Failures`。
     只有零宽限且 `repository.IsPendingSegmentConflict` 命中才另起事务复核：锁订阅后仍为
     原期原槽、未跨整期、无本用户已付单，且能锁住同槽他人未决单，才走自然到期。
     宽限内或阻塞消失、订单忙、其他唯一冲突均跳过；复核事务失败仍上报。
     见 `TestSweepRenewalSlotConflict_PG` / `TestSweepRenewalBlockerAtomicity_PG`。
     **复核轮 L8**：判定用 `repository.IsUniqueViolation`（SQLSTATE 23505），**不是**
     `errors.Is(err, ErrConflict)`——仓储把 23505 与 23503 都归一成 `ErrConflict`，外键
     竞态若被误标成 `pending_slot_conflict` 就会被吞成 Warn、`/ops` 永远绿。判据单测
     `TestPendingSlotConflictClassification` + `TestIsUniqueViolation`。
     **backlog（未做）**：`Stats()` 没有「本轮跳过几次预期冲突」的计数键（新增统计键要同步
     openapi + 两份 locales + `DYNAMIC_SENTINELS`，属另一个切片）；当前唯一信号是日志。
- 2026-12（`subscription-sweep` E2，同类残留收口「两条 lag 终止的权益回收」）：
  `activationLagTx` / `renewalLagTx` 从 `UpdateSubscriptionStatus(expired)` 改为走
  **`terminateSkippedSlotTx`**（`canceled_at` + `status='canceled'` 成对写 + 关全槽未决单；
  `renewalLagTx` 因此多一个 `now` 形参）。为什么：lag 只保证「整期已过」，而
  `grace_days` 与周期长度是两个独立条款 ⇒ `period_end <= now < period_end + grace`
  （A 的迟到首期、B 的 `grace_days > period` 短周期套餐）时只写 `expired` 的行派生仍是
  `grace` ⇒ 权益没回收、付款回调能把 grace 写回 `status` 让行重回候选（每笔付款一对事件）。
  **事件词与 `late_payment_manual` / `ClosePendingSubscriptionOrders` 全不动**
  （`cycle_skipped`/`expired` 仍是 `reason=*_lag`），`/ops` 的 `expired` 仍按终止数计。
  动作 C 的自然到期**保留 `expired`**（宽限窗口内 C 不跑，`grace_days=0`/`auto_renew=false`
  时派生即 expired ⇒ 没有权益残留窗口；「自然到期」与「发不出授信而终止」是两个报表事实）。
  PG 新增 `TestSweepLagTerminalReclaimsEntitlement_PG`（A/B 各：两列成对 / 派生 canceled
  不授予 / 重跑无新增事件 / 回调不复活），变异验证：改回 `UpdateSubscriptionStatus(expired)`
  ⇒ ①/②/④ 红（② 实测 `effective=grace`，④ 实测回调后 `status=grace`）。
- 2026-12（`subscription-sweep` E2，rebase 复核的 Low「权益回收」）：折算不足的终止从
  `UpdateSubscriptionStatus(expired)` 改为 **`SetCanceledAt`**（`canceled_at` +
  `status='canceled'` 成对写，照 `payment.go` 的「钱已收但发不出」先例）。
  为什么：`status` 单落 `expired` 时 `domain.EffectiveSubscriptionStatus` 在
  `period_end + grace` 之内仍派生出 `grace` ⇒ 权益没回收，且付款回调的
  `recomputeStatusTx` 会把 grace 写回 `status` ⇒ 行重回 B 候选再终止一次（每笔付款一对
  事件、`/ops` 的 `expired` 重复计数）。`terminateSkippedSlotTx` 因此多一个 `now` 形参
  （`skipProratedCycleTx` 同步），`sub.CanceledAt/sub.Status` 在内存里一并更新；
  `ClosePendingSubscriptionOrders` 与 `expired(reason=proration_zero)` 事件保持不动。
  `/ops` 的 `expired` 指标语义澄清为「**终止收口**累计」（openapi stats 注释）：
  折算不足的终止落 `canceled`，不再字面等于「落 expired 的行」。PG 新增
  `TestSweepProratedTerminalReclaimsEntitlement_PG`（①权益消失 ②两列成对 ③重跑无新增
  事件 ④付款回调不复活），变异验证：改回 `UpdateSubscriptionStatus(expired)` ⇒
  ①（派生仍是 `grace`）与 ④（回调把 status 写回 `grace`）红。
- 2026-12（`subscription-sweep` E2，整支评审 L1/L2）：新增「折算不足 ⇒ **终止**」与
  「终止 ⇒ **关闭该订阅全槽的未决续费单**」（0024 起为全槽；详见上文 sweep 节）两条钱/UX 收口：
  `issueRenewalTx` 的 skipped 分支（以及动作 A 的 admin 免单 skipped 分支）改调
  `terminateSkippedSlotTx` 并把结局映射为 `sweepRenewExpired` / `sweepActivateExpired`；
  四条终止路径（C / B-lag / proration / A-lag）在落 expired 后调
  `repository.ClosePendingSubscriptionOrders`；`mismatchTx` 删掉恒为 `(worker, 0)` 的
  `actor/actorID` 两形参（五个调用点同款）。**生产行为改动仅限这四条终止路径**：
  已付/免单却发不出授信的行不再每 tick 重写事件，订阅终止时那一槽的待支付单被关掉。
  PG 面新增 `TestSweepProratedPaidOrderTerminal_PG`（两轮事件计数不增长）与
  `TestSweepTerminationClosesPendingOrders_PG`（四条路径 + 用户列表 + 付款回调
  fail+closed）；两条都用变异验证（撤掉终止/撤掉关单各自必红）。
- 2026-12（`subscription-sweep` E2，spec v6 口径登记）：① 慢轮阈值是 **`>= 5s`**
  （`sweepRoundIsSlow(threshold) == true`，单测钉住下界与阈值本身）；② 动作 D 的候选
  查询**用库时钟**——`ListSweepAbandonedUserIDs` 的形参 `now` 仅为接口一致而保留，
  谓词里的 `o.expires_at > now()` 是 PG 服务端时间（与 `CancelAbandonedPurchasePendings`
  同一份谓词文本，单源）；③ `mismatchTx` 收敛为 `(sub, ord, slot, lane)` 四形参。
- 2026-12（`subscription-sweep` E2，评审 B2 的 3 Low）：上文 sweep 节的 A24 口径修正为
  「动作 A 的**admin 免单分支**不改 `sub.Price`；**采购 paid 单分支**经 `issueRenewalTx`
  置 `sub.Price=charged`」，并新增一条**只登记不修**的残留（跨用户/多余 paid 单审计每
  tick 复写，去重口径按 `(order_id, slot)` 留给 F）。测试面：`isSweepExpectedRaceErr`
  收紧为 `pgretry.IsRetryableTxErr || repository.ErrConflict`（不再宽放
  `domain.ErrInternal`，避免掩盖 `cycleBoundary` 一类真错）；`SubscriptionSweepStats` 与
  openapi 的 `issue_lag_seconds` / `renewal_pending_orders` / `expired` 注释补上终态与
  终止路径口径。**无生产行为改动**。
- 2026-12（`subscription-entitlement` E1 + 复评）：`groupEntitled` 加**订阅授予**第四
  输入并把签名改为 `(bool, *domain.Subscription, error)`（订阅读在 public/软删短路
  之前，返回的订阅行只在授予期非 nil）；复评后订阅读抽成 `grantingSubscription`
  单点（`ListGroupsForUser` 共用）并用 `domain.SubscriptionGrantsEntitlement` 收口
  授予判据；`ListGroupsForUser` 补订阅组来源（见上文）；`checkGroupEligible` 改返回
  `(*domain.Group, *domain.Subscription, error)`（历史 2 个生产调用点 + 4 个测试点）；
  `upsertKeyMetaInMemory` 加 `sub` 参数并写 `UserMaxConc`（floor 语义 max、0=∞）；
  订阅七条写路径补 `inv.Keys()` + `publish{Users, Keys}`（含 `CompleteOrder` 尾部
  `if !alreadyPaid`）；`recomputeStatusTx` 改用 `domain.EffectiveSubscriptionStatus`
  （与装载期/写路径同一份判据）。新增 `TestUpsertKeyMetaSubscriptionEntitlement`、
  `TestGroupEntitledSubscriptionPG`、`TestGroupEntitledSubscriptionCombinationPG`、
  `TestSubscriptionEntitlementInvalidation{PG 七行}` 与反向门。
- **`ListGroupsForUser` 含订阅授予组**（E1 复评 lead 裁决①，2026-12）：用户可见组
  列表是**四来源并集**——public + 直接授予 + 组织授予 + **订阅授予**（授予期订阅的
  `group_id`，判据仍是 `grantingSubscription` ⇒ 与请求期硬判据同一句话）。这一支是
  必要的：硬判据放行而列表里没有 ⇒ 用户「能用却选不到」（键页选择器与
  `/api/user/models` 的按组模型面都从这份列表派生）。软删组不可见（订阅授予的组 id
  直接从订阅行来、没经过 org 授予 SQL 的软删过滤，由本层丢弃）；同一组被多个来源命中
  只出现一次；两个来源的缺失组合并进**同一次** `GetGroupsByIDs`（不是每来源一条）。
  查询口径：**零额外批量取组**，但订阅点读是**固定新增的 1 次查询**（`grantingSubscription`
  一次、与组数无关）——不是「零额外查询」，也不随组数增长。
  订阅授予不带倍率（套餐行没有倍率列）⇒ 不进 `orgMult` 候选。门禁
  `TestListGroupsForUserSubscriptionGrant`（active/grace 可见；purchase-pending /
  admin-pending / expired / canceled / 存储终态 / 纯额度套餐 / 无订阅 / 组软删不可见）+
  `TestListGroupsForUserSubscriptionDedupe`（org×订阅、public×订阅去重 + 单次批量取组 +
  `GetActiveSubscriptionByUser` 计数 = 1：改成逐组读订阅的 N+1 必红）。
- **`CompleteOrder` 对充值单也多发 `Keys:true`**（记录在案的代价）：履约尾部是
  **共享**收尾（spec §1.4 逐字 `if !alreadyPaid`），所以 topup 履约同样触发一次
  `Auth.Reload`。代价 = 去抖窗口内一次全量 `LoadKeys`；不按订单 Kind 收窄，因为
  `Kind` 空串是 ent 读面形态、再分叉一条判据的收益 < 成本。若日后把 `LoadKeys` 改成
  更贵的装载（见 repository 的 E1b 触发条件），这里是第一个该复核的调用点。

- 2026-12（`group-entitlement`）：`Invalidator` 接口加 `Keys()`（`NopInvalidator`/
  测试假件 `invRecorder`/`fakeInvalidatorBW` 补齐；生产 `*invalidate.Debouncer` 已有）；
  六个写路径接上本地 `inv.Keys()` + 远端 `Keys:true`（见不变量节清单）；`key.go` 的
  组资格判据收敛成 `groupEntitled` 唯一实现，`upsertKeyMetaInMemory` 加 `entitled` 参数
  写 `KeyMeta.GroupEntitled`。新增 `TestUpsertKeyMetaGroupEntitled`、
  `TestGroupEntitlementInvalidation*`。
- 2026-12（`codex-siwc-login` P6）：创建面文案按类型分流（BPS 原文逐字保留）；探测的
  SIWC 分支与 codex-oauth 合并（文案投影唯一在 `domain.ProbeTokenExpiredError`）；模板
  切换围栏改读 `LoginOnly()`（单条 PATCH + 批量同一条判据，谓词预算
  `service/account.go` 2 处、全局 50 处）；SIWC 的 CAS 写面与 BPS 合并为一次
  `AdminUpsertAccountExtCAS`（profile 树按类型选）。
- 2026-12（`codex-siwc-login` P6b）：模板切换围栏从 `LoginOnly() != LoginOnly()` 改为
  `SameUpstreamFace`（`service/account.go` 的 `PatchAccount`；批量与模板改型两侧在
  repository）。`LoginOnly()` 的**唯一**剩余消费点是 `CreateAccount` 的创建面拒绝
  （`service/account.go:50`）——那是另一条轴，别顺手也换掉。
  门禁文件 `template_switch_login_only_test.go` 随之 `git mv` 成
  `template_switch_upstream_face_test.go` 并重写为逐格矩阵（夹具扩到 7 模板 × 5 账号，
  含 `siwc`/`siwcAlt` 两个同面模板与 `bps`）；谓词预算未变（`service/account.go` 仍是
  2 处——旧判据本来就不计 `Is*` 选择器）。

## 验证

```bash
go test ./internal/service/ -run TestProbe -count=1
go test ./internal/service/ -run 'TestProbeLimiter|TestProbeDeadline|TestProbeLog' -count=1
go test ./internal/service/ -run 'TestProbeOptional|TestProbeImage|TestProbeMultibyte|TestProbeImagesSearch' -count=1
# SIWC 登录（fake provider 编排 + 真库重登 + 探测面）
go test ./internal/service/ -run 'TestSIWCLogin|TestSIWCWiring' -count=1
go test ./internal/service/ -run 'TestTemplateSwitchUpstreamFace' -count=1
TEST_DATABASE_URL="postgres://postgres:c3api@localhost:15432/c3api_test" \
  go test ./internal/service -run 'TestSIWCLoginPg' -count=1
go test ./internal/service/ -run 'TestProbeSIWC|TestAccountExtSIWCValidation' -count=1 -v
```

## 人工核账（`order_admin.go`）

- `GetAdminOrder` 与 `ForcePayOrder` 共用 `canForcePay`：只读 raw 订单和已注册协议能力，不从 ent 零值推断种类。只有未处置的外部充值单可从 closed 补收；托管单须已绑定。订阅只接外部待付首购 0/0，锁内核对本人、状态、未发且无已有付款，按当前条款调用 `issueTx`，非 issued 整笔回滚。
- `ForcePayOrder` / `CreateManualOrder` 先校验形状和操作者本人密码，再交无口令命令给 `settleAdminOrder`。锁序为订单 → 订阅及既有周期 → 按 ID 升序一次锁操作者及受益人。原单锁后下一语句按规范收款号认重；重放只复核操作者和意图。认领失利或新单空读后开关/受益人拦截，先回滚，再用短事务复核一次赢家，不能再建单。
- 凭证、临时订单、履约和最终条件写同一事务。网关和人工充值只走 `creditOrderTx`；关联正向同人同额 `admin_adjust` 不重新入账。人工事务只重试单号/码碰撞和 40P01/55P03，总尝试 ≤3。`publishOrderFulfillment` 只在确认提交的新履约调用一次（Users + Keys）；关联、重放、回滚和提交结果未知不发。

## 订阅制（`subscription.go` / `subscription_issue.go` / `payment.go` 的履约分支，spec `subscription-service` D2a）

- **周期数学只在 `internal/domain`**：本包只调 `AdvanceBoundary` / `ProrationBP` /
  `RemainingRatioBP` / `GrantedUnits` / `CeilUnitsByRatio` / `ShouldSkipCycle` /
  `SubscriptionStatusOf` / `DowngradeNotAllowed`。**禁止**在这里再写一份 128 位乘除
  （升级的降级判据与应收上取整都是 domain 的单一实现）。
- **`status` 是派生载体，派生状态只由 `recomputeStatusTx` 落库**。只需判定时用
  `domain.EffectiveSubscriptionStatus`，不能提前只写 `expired` 让 sweep 看不到仍待处理的行。两个例外是显式动作：
  `issueTx` 发放成功后 `UpdateSubscriptionActivation`（`active`）、`SetCanceledAt`（终态）。
- **`pending` 有两种含义**：`source='purchase'` 的 `pending` = **待支付**（订单驱动），
  `recomputeStatusTx` 必须跳过它；否则 `started_at <= now` 会把未付款行落成 `active`，支付履约撞上
  「已 active ⇒ alreadyPaid」，订单永挂而用户白拿占位。
- **`subscriptions.period_start/period_end` 恒为 `B_m/B_{m+1}`**，`m = max(next-1, 0)`。
  写事务锁订阅后用 `tx.NextCycleIndex` 读下一槽（含已收口段，`max(cycle_index)+1`，无行 ⇒ 0），
  `issueTx` 独立复核 `n == m || n == m+1`。禁止从 `started_at` 迭代或为找槽号加载完整历史；
  `tx.ListCycles` 只留给补发重放按实际期末和段匹配。
- **收口点唯一**：`closeCycleTx` 只在「下一期发放前 / 到期 / 吊销 / 升级」四处被调用，一份实现。
  `lockOpenCycle` 是取「最近未收口周期」的唯一入口（`testBeforeCycleLock`/`testAfterCycleLock`
  两个 A3 并发缝架在它前后）。
- **发布清单**：计划 CRUD **不发布任何失效**（目录不参与运行期快照）；订阅行写成功 ⇒
  本地 `inv.Keys()` + `publish{Users:true, Keys:true}`（订阅授予携带 KeyMeta 派生态：
  组资格第四来源 + 并发 floor，spec `subscription-entitlement` E1）；升级扣余额另
  `inv.Users()`。两条**不**发 `Keys` 的例外见「不变量 → 组资格失效契约」第 7 条
  （`PatchSubscriptionCycle` / `CheckoutSubscription`：pending 不授予）。
- **履约分支不叠加发布/重试**：`fulfillSubscriptionTx` 由 `CompleteOrder` 外层统一收尾
  （`!alreadyPaid` 才 `inv.Users()+publish`），也不自带 40P01/55P03 重试（外层已有）。
  **所有「已收款但无法安全发放」的路径一律 `MarkOrderPaidNoCode`**——钱已到账，让网关无限重试只会
  放大问题；人工处置由事件 + 运行手册承载。
- **②′ 续费分支的形态前提**：`slot == NextCycleIndex && period_end <= now` 只有在订阅仍处于
  `grace` 时才可达（`auto_renew=false` 的订阅在期末就落 `expired`，那时到账的续费单走 ④）。
  已有周期且未跨整期时，若本用户下一槽已有已付单，后到回调只置本单 `paid`；动作 B 按订单 id
  选最早一张补发，并为其余同用户订单各记一次 `double_pay`。无此前已付单仍由回调直接发放。
- **`Deps.SubscriptionLocation`**：订阅锚点时区的**唯一**注入点（`New` 一次进 `subLoc`，
  nil ⇒ UTC；**没有 Set***）。它**不**复用 `TimeLocation`——后者的 nil = 进程本地时区，
  订阅锚点必须是确定的（"每月 1 日 07:00"）。
- **价格上界**：`price`/`allowance` ≤ `subscriptionAmountMax`（1e16 单位 = $10,000,000），
  `CreateSubscriptionPlan`/`UpdateSubscriptionPlan`/`PatchSubscriptionTerms` 三个写面都校验，
  `checkout` 只兜底。DB 只有 `>= 0`。
- **`PatchSubscriptionTerms` vs `PatchSubscriptionCycle`**：前者只改**条款**（影响后续每期），后者
  只改**本期**（`granted_amount` + 授信行），两者混用会让"次月是否重置"不可预期。改条款**不校验
  降级**（管理员显式动作）；降级拒绝只属于用户的 `ChangeSubscription`。审计事件也分开：
  改条款写 `terms_override`，改本期写 `cycle_override`（升级段沿用 `cycle_override` +
  `detail.scope='upgrade'`）；共用一个词会让报表分不清两类变更。
- **checkout 的弃单清理是一条 SQL**：`tx.CancelAbandonedPurchasePendings`（仓储里的
  `NOT EXISTS(orders … expires_at > now())`，带 `o.user_id`）+ 同事务的 `checkout_abandoned`
  事件。**不要**退回"先读未决单、再在 Go 里比 `expires_at`"——两趟往返之间订单可能刚被付款，
  且清理谓词会分叉成两份。
- **checkout 建 pending 行的 23505 走 `ErrSubscriptionExists`**：`subscriptions_one_active_user`
  （pending 在索引内）是双开并发的最后一道闸门，仓储把 23505 归一成 `ErrConflict`，service 在
  `CreateSubscription` 处翻成 `ErrSubscriptionExists`（spec §8 S9：双开败者也是 409 类）。
- **PG 用例**：`internal/service/subscription_pg_test.go`（fake 面：条款校验 / 槽号与边界 /
  状态派生跳过 / 三道门禁 / 自动续费开关；PG 面：开通两路径 / 发放幂等（8 并发）/ 补发 / 改本期 /
  改条款 / 吊销 / 升级（含余额不足回滚、跨套餐二次升级=降级）/ 收口×FEFO 交错 / 下单（含并发双开、
  payURL 失败补偿）/ 履约**逐分支**（①/②/②′a/②′b/②′c/②′d/③/④/`meta.subID==nil`/跨用户脏数据）/
  周期快照）。A3 的并发缝用例**不用 time.Sleep**。
- **`GetSubscriptionForUpdate` 是既有订阅的聚合根锁**（吊销、履约可先锁订单）：
  它把同一订阅的并发写串行化（grant / patch / revoke / upgrade / fulfill 互斥）。
  之后的取锁顺序严格是 `cycles → temp_balances → users → subscriptions`（与 repository
  AGENTS.md 的全序一致）；**禁止**在锁过 users 之后回头**加锁既有** temp/cycles 行。升级路径
  在⑨扣完 users 之后还会 `INSERT` 一条**新**授信行（⑪）——新行不构成反向锁（提交前不可见，
  不与 FEFO 成环），别把它当违例。
- **补发不抢已付槽**：吊销后连重放也拒绝；已到点且本用户下一槽已有已付单 ⇒ 409，留给履约。
  仅当 `issued` 才关本订阅该槽第 0 段的未决单；`skipped` 不提前写终态，留给 sweep 收口。
- **自然到期**：持订阅锁确认有效状态新落 `expired`，由 `expireSubscriptionTx` 统一收口、关全槽、
  重算并写一次 `expired` 事件。checkout 不能抢走已有周期的零宽限续费尝试或仍可补发的已付下一槽；
  迟付回调先检查此前已付槽、再置本单 `paid`，没有待补发槽才自然到期，保留 `late_payment_manual`。
  已终态（含余额不足）不重复收口。
- **`GrantSubscriptionCycle` 的"已发放 ⇒ 返回既存周期"有两条入口**：① 并发补发时第二个事务
  撞 `InsertCycle` 唯一键 ⇒ `IssueOutcomeAlready` + 回读该行；② **串行重放**——上一次补发已把
  `period_end` 推到将来，重放请求命中「期末 == 当前 `period_end` 的周期行」⇒ 同样返回
  `IssueOutcomeAlready` + 那一行（spec §1/§5 的幂等口径）。只有「从未发放过任何周期」
  （排期未开通的 pending 行）才是 409。判据见 `cycleAtPeriodEnd`。

- **支付主题按订单类型加前缀**（spec `subscription-api` D2b §1.5）：`payRequest` 经
  `paySubject(o)` 选前缀，常量只有两个（`paySubjectTopup = "Balance_topup_"`、
  `paySubjectSubscription = "Subscription_"`）。判据是 `domain.Order.Kind`——`CreateSubscriptionOrder`
  （唯一的订阅单写面）显式填 `subscription`，充值单的 `CreateOrder` 不填（零值空串），
  所以「刚建的订单」自带类型信号，**不需要调用方传参**（调用点因此零改动，spec 的允许路径不含
  `subscription*.go`）。**已知残差（有意接受）**：详情页重签 `OrderPayURL` 拿到的是 ent 读回的
  行，`Kind` 恒空 ⇒ 主题退回充值前缀 `Balance_topup_`。这条路径**可达**：`handler/user/orders.go`
  的 `userOrder` 对任何「`pending` 且未过期」的订单实时重签 `pay_url`，而 checkout 建的订阅单
  在付款前正是 `pending`（订单详情里再点支付 = 充值前缀）。主题只是网关账单上的**展示串**，
  不参与验签/金额/入账判定，故残差可接受；要消除只能等 ent 认识 `orders.kind`
  （今天只有 `SubscriptionOrderMeta` 这条 raw 投影能读到它）。两端各有用例：
  `TestPaymentSubjectPrefixByOrderKind`（建单路径 `Subscription_`，充值单不变）与
  `TestPendingSubscriptionOrderResignsWithTopupPrefix`（重签路径退回 topup 前缀）。
- **`fulfillSubscriptionTx` 的 raw 槽号为 nil ⇒ 必须留痕**：`meta.CycleIndex` / `meta.Segment`
  为 nil 时按 0/0 处理**并记一条 Warn**（`reason=null_slot`）。两个 nil 各自独立（任缺一个都留痕）：
  静默降级会把"来路不明的单"伪装成一张正常的首期单，出问题时日志里没有任何痕迹。注释里承诺的
  WARN 与代码必须同时存在（spec D2b §1.5 的第二处小修就是这条曾只有承诺没有实现）。

## 订阅 sweep worker（`subscription_sweep.go`，spec `subscription-sweep` 切片 E2）

- **为什么 worker 在本包**：三个原语（`issueTx` / `closeCycleTx` / `recomputeStatusTx`）是
  私有方法，sweep 必须与「一份发放/收口实现」同包直调（**不引入接口注入**）。
  `importgraph` 允许 `internal/service → internal/worker`（邮件 worker 先例）。
- **每 tick 四动作各一趟有界批**（`subscriptionSweepBatchLimit = 200`，**不循环到 0**）：
  A 排期/已付首单开通 → B 自动续费 → C 到期/宽限收口 → D 弃单清理。单轮时长因此有界；
  积压留给下个 tick（否则 `/ops` 的 `last_success_unix_ms` 会变成谎言，停机预算也会失效）。
  B 独占已到期且已有周期的 active/grace 自动续费行；C 在订阅锁内对可能重叠的行用
  `NextCycleIndex` 复核，已结清周期也算。每个 worker 串行调用 `SweepOnce`；B 满批记住
  扫描时的末键 `renewAfter`，短批清空，查询失败不动，避免余额不足的队首长期挡住队尾。
- **动态间隔**：每轮结束按 settings **现读** `subscription.sweep_interval_seconds`
  （默认 60、下限 10）重臂 timer（照 `pricing/worker.go` 的 cronLoop）。**不要**换成固定
  Ticker——那是构造期常量，改设置必须重启进程才能生效。首轮立即执行，不等第一个 tick。
- **lag 规则（A21，顺序钉死）**：
  - 动作 A：无周期行 ⇒ 边界就是 `subscriptions.period_end`（= `B_1`）；`now >= period_end`
    ⇒ **不发放**：有 paid 单写 `late_payment_manual`，然后**终止**这一行
    （`terminateSkippedSlotTx`：`canceled_at` + `status='canceled'` 成对写 + 关槽 0 未决单）+
    `cycle_skipped(reason=activation_lag)` + `expired(reason=activation_lag)`（终态事件是 F
    终止率的来源；候选谓词 `canceled_at IS NULL` / `status NOT IN ('expired','canceled')`
    保证只写一次）；
  - 动作 B：`nextBoundary = AdvanceBoundary(period_end, 条款)`；`now >= nextBoundary`
    （整周期已过）⇒ **不续费、不扣款、不补发**：paid 单保持 paid + `late_payment_manual`，
    然后**终止**这一行（同一个 `terminateSkippedSlotTx`：收口 → 关**全槽**未决单（0024
    起）→ `SetCanceledAt`）+ `cycle_skipped(reason=renewal_lag)` + `expired(reason=renewal_lag)`。
  - **两处都必须是显式终止，不能借 `recomputeStatusTx`**：`auto_renew=true && grace_days>0`
    的派生式会落 `grace`，于是 A/B 每 tick 再次命中同一行、事件被写爆。
  - **落 `canceled`（不是 `expired`）是权益回收的硬要求**：lag 的触发条件只保证「整期已过」，
    而 `grace_days` 与周期长度是两个独立条款——`period_end <= now < period_end + grace`
    （A 的迟到首期、B 的 `grace_days > period` 短周期套餐）时，只写 `status='expired'` 的
    行派生仍是 `grace` ⇒ 仍在授予面，且付款回调的 `recomputeStatusTx` 会把 grace 写回
    `status` 让行重回候选（每笔付款一对事件）。与折算不足那条终止同因，见
    `terminateSkippedSlotTx`；**事件词不变**（`expired(reason=*_lag)` 表达「到此为止」，
    状态列表达「权益是否算数」）。PG 判据 `TestSweepLagTerminalReclaimsEntitlement_PG`
    （A/B 两条路径各：两列成对 ②派生 canceled+不授予 ③重跑无新增事件 ④回调不复活）。
  - **B/C 自然到期仍落 `expired`**：`sweepExpiryCandidate` 按有效状态确认到期，
    `expireSubscriptionTx` 执行收口。与发不出授信而终止的 `canceled` 是两个报表事实。
- **动作 B 的分支顺序（spec §1.5 钉死）**：先判 lag → ① 同槽 **paid 未发放**单 ⇒ **无条件补发**
  （不扣款/不建单，`charged=订单 credit_milli`）→ ② `grace_days>0 && now >= period_end+grace`
  ⇒ B 在同一事务中自然到期（不扣款）→ ③ 尝试续费：`source='admin'` 免单（`charged=0`、不建单）；`purchase`
  复用/新建 pending 单后 `DebitUserBalanceIfEnough`。
  **`grace_days=0` 必须照常尝试**（否则「默认套餐 grace=0」会把自动续费整体关掉——这是
  spec 的 C 修复）。因此**不要**在 B 里要求派生状态 ∈ {active, grace}：`grace_days=0` 的
  订阅在期末派生就是 `expired`。B 只挡 `canceled`。
- **同槽订单的选取与审计（评审 B 的 Low 2 / M2）**：`selectSlotPaidOrder` 从
  `ListPaidOrdersForSlot`（**不按用户过滤**、`ORDER BY id`）里挑「**本用户最早**一张」发放，
  其余每一张都写审计——本用户多余 ⇒ `double_pay(reason=duplicate_paid_order)`、跨用户 ⇒
  `late_payment_manual(reason=user_mismatch)`（`mismatchTx`，**不发放**）。**不要**退回
  「取最早一张就给谁发」：A 的订阅挂着一张更早的跨用户脏单时，本用户那张已付单会永远发不
  出去（每 tick 只写一条 mismatch），而钱已经收了。未决单方向相反：`GetPendingOrderForSlot`
  **按用户过滤**，别人的未决单既不复用（否则等于用别人的单授权扣本用户），也不删除。
  lag 路径（A/B）是**一次性**收口，只对最早一张已付单写 `late_payment_manual`。
- **已知残留（评审 B2 的 Low 4，只登记不修）**：跨用户 / 多余 paid 单的审计在槽**始终发不
  出去**时会在**每个 tick 复写一条**（本用户没有可发的那张时，`selectSlotPaidOrder` 每轮都为
  他人的每张单写 `user_mismatch`；本用户多张时每轮重写 `duplicate_paid_order`）。这是既有
  行为、**不是回归**：审计在订阅行锁内、幂等可重放，代价只是事件表随 tick 放大。
  **去重口径**（按 `(order_id, slot)` 查已写过则跳过）留给 F 或后续 slice，不在 E2 收口。
- **续费三条分支的共享原语（评审 B 的 Low 3）**：`closeExpiredCycleTx`（`lockOpenCycle` +
  `closeCycleTx(expire)`）与 `issueRenewalTx`（实收价 → `issueTx` → 订单回填 → 结局事件）。
  三个调用点（已付单补发 / admin 免单 / 余额扣款）只写"各自不同的那一步"（建单/扣款），
  收口顺序与结局事件映射**只有一份**。`ord == nil ⇒ charged = 0`；`sub.Price = charged` 是
  全仓唯一的 A24 写点。结局映射：`issued` ⇒（`mode=audit` 时）`renewed`、`already` ⇒
  `double_pay`、`skipped` ⇒ **终止**（`terminateSkippedSlotTx` 把行落 `canceled` +
  `canceled_at`，见下条；`late_payment_manual(reason=prorated_to_zero)` +
  `expired(reason=proration_zero)`，返回 `sweepRenewExpired`）；
  `mode=silent` 时成功事件由调用方写（动作 A 的成功事件是 `scheduled_activated`，不是
  `renewed`）。**新增续费分支必须复用这两个原语**，不要再抄一遍 close/issue/事件。
- **「折算不足 ⇒ 终止」是钱路径的收口（整支评审 L9-1）**：`issueTx` 在 `bp < 100`（或折算
  后授信为 0）时**不建周期行、也不改订阅状态**，只写一条 `cycle_skipped(prorated_to_zero)`。
  如果命中 skipped 后只是补一条 `late_payment_manual`，行就永远留在 A/B 的候选集里
  （A：`status NOT IN ('expired','canceled')` 且无周期行；B：`status IN ('active','grace')`）
  ⇒ **每个 tick 再写一遍**同一对事件，宽限越长放大越狠（一笔付款把事件表写爆）。因此：
  `issueRenewalTx` 的 skipped 分支与动作 A 的 admin 免单 skipped 分支都调
  `terminateSkippedSlotTx`（收口未收口周期 → 关**全槽**未决单 → **`SetCanceledAt`**，即
  `canceled_at` + `status='canceled'` 成对写），并**恰好各写一次** `cycle_skipped`
  （由 `issueTx` 写）/ `late_payment_manual` / `expired`。终止后候选谓词天然排除该行 ⇒
  重跑不增长（PG `TestSweepProratedPaidOrderTerminal_PG` 连跑两轮钉住）。已收的钱仍留
  `late_payment_manual` 供人工退款。动作 A 的 outcome 是 `sweepActivateExpired`（计入
  `/ops` 的 `expired`，**不**记 `scheduled_activated`）；B 的三条分支返回
  `sweepRenewExpired`。
  **状态列必须是 `canceled`（不是 `expired`）——权益回收**：`domain.EffectiveSubscriptionStatus`
  只把 `purchase+pending` 当例外，其余按真值五元组派生 ⇒ 只写 `status='expired'` 时，
  `canceled_at IS NULL` 且 `grace_days>0` 的行在 `period_end + grace` 之内派生的仍是
  **`grace`** ⇒ `SubscriptionGrantsEntitlement` 为真 ⇒ 组资格/并发 floor **没回收**；
  并且任何付款回调的 `recomputeStatusTx` 会把派生值（grace/active）写回 `status` 列 ⇒
  行重新落进动作 B 的候选（`status IN ('active','grace')`）⇒ 再终止一次（**每笔付款
  一对事件**、`/ops` 的 `expired` 重复计数）。写 `canceled_at` 后派生恒为 `canceled`：
  权益立即回收、B 候选不再命中、付款回调走既有 ④「终态 ⇒ 不复活」。
  **事件词仍是 `expired(reason=proration_zero)`**（F 终止率来源）：事件词表表达「这条
  订阅到此为止」，状态列表达「权益此刻是否算数」，两者不要求同名——别为对齐而改词表。
  PG 判据见 `TestSweepProratedTerminalReclaimsEntitlement_PG`（①权益消失 ②两列成对
  ③重跑无新增事件 ④付款回调不复活；变异：改回 `UpdateSubscriptionStatus(expired)`
  ⇒ ①/④ 必红）。
- **终止必须关闭未决续费单（整支评审 L9-2；0024 起关全槽）**：四条终止路径（动作 B/C 的
  `expireSubscriptionTx`、动作 B 的 `renewalLagTx`、折算为 0 的 `skipProratedCycleTx`/
  `terminateSkippedSlotTx`、动作 A 的 `activationLagTx`）都在同一收口事务中调
  `ClosePendingSubscriptionOrders(subID, -1, -1)`（`-1` = 全槽哨兵；`status='pending' →
  'closed'`，进 `SubscriptionTxStore`）。**为什么是全槽**（spec `subscription-contract`
  §1.1）：落终态之后**任何**槽的单都不可能再被发放，按槽关单会漏掉别的槽（余额不足分支
  留下的续费单、升级段的历史单）⇒ 用户列表里永久「待支付」。`RevokeSubscription` 同样
  走全槽，在订阅锁前后各关一次（先锁既有订单，再收口并发新单；见
  `internal/repository/AGENTS.md` 的锁序残留一节）。
  **落哪个终态**：三条「发不出授信 ⇒ 终止」的路径（A/B 两条 lag + 折算不足）走
  `terminateSkippedSlotTx` 落 `canceled` + `canceled_at`（权益回收，见上两条）；动作 B/C 的
  自然到期/宽限用尽落 `expired`——**别把两者合并**。
  为什么必须关单：订阅落终态后那一槽永远不会再发放（履约分支对 expired/canceled 只写
  `late_payment_manual`），不关单就是用户订单列表里永久挂着一张「待支付」，付了钱什么也
  拿不到。`closed` 是终态：付款回调对 closed 单走既有 **fail + closed**（`CompleteOrder`
  返回 `ErrOrderClosed` → `fail_reason=closed` 的 200 fail，订单不复活）。
  **例外**：余额不足那一轮的 pending 单**不**关闭（`grace_days>0` 时订阅还在宽限，
  用户还能外部渠道补付；`grace_days=0` 派生 expired 的那轮同样留给付款路径的
  `late_payment` 分支）——关单只发生在**显式终止**路径上。
- **`renewal_failed` 只在**新建 pending 单那一轮写一次**（复用单不再写）——否则宽限期的
  每个 tick 都会写一条，事件表被放大成噪音。
- **折算预判在扣款之前（评审 A 的 F3）**：`renewWithBalanceTx` 的**第一句**是
  `ProrationBP(sub.PeriodEnd, nextBoundary, now, tolerance)` + `ShouldSkipCycle(bp, allowance)`
  预判（与 `issueTx` 同一份 domain 判据）；命中 ⇒ **不取单、不建单、不扣款**，直接走
  `skipProratedCycleTx`：`closeCycle(open,'expire')` → `SetCanceledAt`（`canceled_at` +
  `status='canceled'`，权益回收见上条）→
  `cycle_skipped(reason=proration_zero)` → `expired(reason=proration_zero)`。
  为什么必须前置：`issueTx` 在 `bp < 100` 或折算后为 0 时**不建周期行**，先扣款就是
  「收了钱、这一期什么都没有」（宽限尾段最容易命中，例如 30 天套餐只剩 3 小时）。
  bp 恰好 100 时照常扣款（边界值有 PG 用例钉住）。
- **续费价（D6）与「不可收费」跳过（评审 B 的 M3 / Low 1）**：`renewalPrice` **先按 D6 算
  最终价**（`renew_at_current_price && plan 未软删` ⇒ `plan.price`，否则 `subscriptions.price`；
  plan 行消失 ⇒ 用锁定价继续），**再**判最终价 `<= 0`。判据落在最终价上而不是 `sub.Price` 上：
  否则 `renew_at_current_price` + `subscriptions.price=0` 的存量行会被误杀。最终价 `<= 0`
  ⇒ 返回 `errRenewalPriceSkipped` 哨兵（**不是** `ErrInternal`）。和复用未决单金额 `<= 0` 一样，
  不建单、不扣款、不写 `renewal_failed`、不计 `Failures`；宽限内跳过，确已到期则由 B 自然收口。
  反过来，`sub.Price=0 && plan.price>0 && renew_at_current_price` 必须按现价续费。
- **余额不足的终态必须留 `expired` 事件（评审 A 的 F2）**：扣款失败后用 `recomputeStatusTx`
  的**返回值**判终态——只有「写前不是 expired、写后是 expired」的那一轮才写
  `expired(reason=insufficient_balance, order_id, amount_units)`。判据必须是**状态迁移**而
  不是派生值：复用同一张 pending 单的后续 tick 会重放这段，按派生值写就是把事件表放大。
  `grace_days>0` 落 `grace` ⇒ 不写（还没终止）。
- **单轮耗时告警（评审 A 的 F1，spec §5）**：`sweep` 用**真实时钟**（`time.Now`，不是可注入的
  业务时间基准 `w.now`）量一轮耗时，超 `subscriptionSweepSlowRoundThreshold`（5s）Warn 一条，
  带 `took_ms` + 本轮五个计数 + `failures`。**不带 lane**（轮级日志，不是某个订阅的动作）、
  **不新增 Stats 键**（`/ops` 的 14 键是前端与 openapi 的契约；第 14 个 `events_pruned`
  由切片 F 的事件保留期清理贡献）。边界判据是纯谓词
  `sweepRoundIsSlow`（单测直接钉阈值，不需要造慢轮）。
- **`issueTx` 前的 `sub.Price` 口径（A24）**：续费三条分支都在调用前把 `sub.Price` 置为
  **本次实收**（`cycles.price` 由 `issueTx` 用它写，**不落库** `subscriptions.price`）：
  已付单 = 订单金额、余额扣款 = 订单金额、admin 免单 = 0。动作 A（首次发放）要**分两支**看：
  **admin 免单分支**（直调 `issueTx(charged=0)`）**不**改 `sub.Price`——那与 `CreateSubscription`
  的立即开通路径逐字一致（`cycles.price` = 条款价，`charged_amount=0`）；**采购 paid 单分支**
  走共享原语 `issueRenewalTx` ⇒ `sub.Price = charged`（= 订单 `credit_milli`，钱已收），
  因此它的 `cycles.price` 是**实收**、不是条款价。别把「首次发放一律不改价」当不变量。
- **每订阅一个事务，第一句永远是 `GetSubscriptionForUpdate`**（聚合根锁，sweep 是第三处；
  见 repository AGENTS.md）。动作 D 是**显式例外**：弃单清理是按 userID 的单条 UPDATE
  （谓词自身就是全部判据），不锁订阅行，但仍走 `withSubscriptionWriteRetry`。
- **锁序在 sweep 里的可见形态**：`subscriptions → cycles → temp → users → subscriptions`，
  即**先收口（cycles→temp）再扣款（users）**（设计 §7.5 第 3 条）；扣完 users 之后只
  `INSERT` 新周期/新授信行（新行不构成反向锁，与升级路径同款）。
- **失效每批一次**：`inv.Keys()` + `publish{Users:true,Keys:true}`，`changed>0` 才发；
  批内部分订阅失败**也照发**（成功那部分已改库，漏发会让别的实例继续用陈旧权益；
  失败的下个 tick 重试，届时成功会再发一次）。
- **`subscription.enabled=false` 不停止 sweep**：存量订阅必须继续到期/续费；同理
  `billing.enabled=false` 只让外部渠道无法建单，余额扣款/到期收口仍运行（装配点见
  `cmd/server/wiring_run.go`，**不可缺席**槽 `subscriptionSweep`）。
- **指标**（每轮一次，失败保留旧值 + Warn，不阻塞动作）：`issue_lag_seconds`
  （`auto_renew AND canceled_at IS NULL AND status IN ('active','grace')`：**终态排除**是
  对设计 §12 字面的有意偏离，否则面板值随历史订阅单调增长）/ `reclaim_backlog_rows`
  （与回收语句**同一谓词**）/ `renewal_pending_orders`（`cycle_index>0` 排除 checkout 首单，
  `JOIN subscriptions … status NOT IN ('expired','canceled')`）/ `wallet_credit_age_seconds`
  （无覆盖索引、整表回表；耗时**只记录不设门禁**，超过 100ms 必须停下来报告，见 repository
  的 `TestSweepMetrics_PG`）。
- **续费失败/宽限提醒（切片 E3，设计 §7.5 的邮件提醒面）**：`renewWithBalanceTx` 只在
  **余额不足且本次新建了 pending 续费单**那一轮返回载荷（`renewalFailedMail`，复用同一张单
  的后续 tick 返回 nil），`renewOne` 把它原样带出事务、**每次尝试重置**（`withSubscriptionWriteRetry`
  会重跑闭包），`SweepOnce` 只在 **`err == nil`（事务已提交）** 时调 `enqueueRenewalMail`。
  三个点都是判据：事务内入队会留下「邮件发了、续费回滚了」的窗口；载荷在重试之间残留会让
  一次失败带出两封；而复用 pending 单那一轮发信会把宽限期放大成 200 封/天的噪音。
  **`enqueueRenewalMail` 的守卫全部静默**（Debug/Warn + 跳过，**不进 `res.Failures`**、不阻塞
  sweep）：未装配 `mailEnqueue`、`mailConfig()` 不 ok（**enabled+host+from+port 四件套**，只判
  `mail.enabled` 会让任务白占队列表位再在 `deliver` 里退化成 `ErrMailNotConfigured`）、用户
  没有邮箱、`GetUser` 失败；`Enqueue` 报错（队列满 `ErrMailQueueFull`）**不回滚续费**——队列
  语义是 auth 车道 cap 256 + 严格优先，续费提醒排在验证码之后，**丢弃不补发**（spec §1 已接受
  并登记）。收件人（`users.email`）在事务提交后才解析（`renewalFailedMail` 刻意不是
  `MailSendTask`）；`{{period_end}}` 由 sweep 侧按 `subLocation()` 预格式化成 RFC3339
  （`renewalMailPeriodEndLayout`，UTC 会串日），`{{amount}}` 是 `FormatUSDFromMilli` 的整数
  定点路径，`{{plan_name}}` 与续费价同一次 `GetPlan`（plan 软删/缺失 ⇒ `#<plan_id>`，**不新增
  查询**）。**日志只有 `lane=renew` / `mail=enqueued|skipped` / `subscription_id` / `reason`**：
  绝不落邮箱/正文/模板变量（`auth_email.go:68` 的 `logx.String("email", …)` 是反例），形状门在
  `subscription_sweep_test.go` 的 `TestSubscriptionSweepMailPrivacyShape`：除了字段黑名单，
  它还用**位置断言**钉住分支绑定（入队点必须在 `case renewErr != nil:` 之后、`switch outcome {`
  之前、`renewOne` 函数体之外，且落在 `default:` 分支的第一段）与**邮箱值落点**
  （`user.Email` 全文件只许出现两处：判空 + 任务字段）。行为面是
  `TestSweepRenewalMailTxFailureSkipsEnqueue`（fake 注入 40P01/55P03；`runClosure` 形态让闭包
  先跑完、提交再失败，证明「载荷已产生但事务没提交 ⇒ 0 封」，真库无法确定性造死锁）。
- **事件词表新增四个 worker 动作**：`scheduled_activated` / `renewed` / `renewal_failed` /
  `expired`（`actor_kind='worker'`）。它们与 HTTP 面的事件共用一张表，admin 页按开放词表
  原样展示（`subscriptions.tsx`），**不为它们建 i18n 叶子**。
- **PG 用例**：`subscription_sweep_pg_test.go`（E2-1 排期/已付首单 / E2-2 续费成功
  （grace=0 与 >0 两档）+ admin 免单 / E2-2′ 续费价 D6（现价 9000 / 软删回落 6000 /
  最终价 0 连跑两轮跳过）/ E2-3 paid 单补发不双扣 / E2-3′ 同槽多单（跨用户最早单不挡本
  用户、同用户多余单 `double_pay`、他人 pending 不复用）/ E2-3″ 折算预判（<1% 不扣款、
  =1% 正常扣款）/ E2-4 余额不足（order pending + grace/expired + 不重复写
  `renewal_failed` + F2 的 `expired` 恰好一条）/ E2-5 整周期滞后 / E2-6 到期与宽限用尽
  （含 `unused_amount` 快照）/ E2-7 弃单 / E2-8 并发（双 worker / **先 sweep 后付款** /
  **先付款后 sweep** / 真并发「白名单错误 + 不变式」三段）/ **L9-1 已付单折算 <1% 终止
  且两轮不放大** / **L9-2 四条终止路径关 pending 单（0024 起全槽）+ 付款回调 fail+closed** /
  **权益回收：折算不足终止**（`TestSweepProratedTerminalReclaimsEntitlement_PG`）与
  **两条 lag 终止**（`TestSweepLagTerminalReclaimsEntitlement_PG`，A/B 各一套夹具：
  `period_end <= now < period_end + grace` 的窗口内 ⇒ 两列成对 / 派生 canceled 不授予 /
  重跑无新增事件 / 付款回调不复活）；非 PG 面（生命周期/动态间隔/单趟有界/失效合并/
  `renewalPrice` 的 D6 与跳过哨兵/慢轮谓词、E3 的入队门真值表
  `TestSweepRenewalMailGate`/`TestSweepRenewalMailLogs`/`TestSweepRenewalMailTxFailureSkipsEnqueue`
  与隐私形状门 `TestSubscriptionSweepMailPrivacyShape`）在 `subscription_sweep_test.go`；E3 的真库触发面
  `TestSweepRenewalReminderMail_PG`（新建 pending 单恰一封 + 变量/时区、重跑不重复、余额足 /
  admin 免单 / 邮件未配置 / 未装配 enqueuer ⇒ 0 封、`Enqueue` 报错不回滚）。续费提醒的
  **worker 面**（purpose-scoped vars、`FormatUSDFromMilli` 定点金额、缺行回退默认模板）在
  `mailer_renewal_test.go`；模板渲染/列表 4→5 在 `mailer_render_test.go`，其中
  `TestMailTemplatePurposesConsistent` 从 `domain/email.go` 源码发现**全部** purpose 再逐项断言
  （`Valid()` / 默认模板非空 / `ListMailTemplates` 顺序），第 6 个 purpose 漏登记三处之一即红。

## 订阅运营报表与事件保留期清理（spec `subscription-reports` 切片 F）

- **入口**：`GetSubscriptionReport(ctx, from, to *time.Time)`（`subscription_report.go`）是
  报表窗口的**唯一**入口：`to` 缺省 = now、`from` 缺省 = `to − min(30d, max_days)`、
  `to` 必须严格晚于 `from`（`ErrInvalidInput` ⇒ 400）、跨度 > `maxDays` ⇒
  **`*ReportWindowError{MaxDays}`**（handler `errors.As` 后**手写 400** 回带 `max_days`——
  本仓唯一的手写 400，因为 `httpface` 是叶子包、不能 import service）。上限来自运行时设置
  `subscription.report_max_days`（缺省 365，脏值托底 Min=1；**禁复用 `StatsDaysError`**——
  那是另一个端点的机读契约）。
- **上限的业务上界 = 36500 天**（`subscriptionReportMaxWindowDays`，100 年），在读取设置
  后、窗口判断前夹一次：窗口判定用 `time.Duration(maxDays)*24*time.Hour`，而 time.Duration
  是 int64 纳秒 ⇒ **~106752 天起回绕成负数**（任意窗口都会被判成超限，`max_days` 还会是
  回绕值）。注册表只约束 HTTP 写入（Min 1、无 Max），库里的脏值仍可能极大；夹上界后
  `window.max_days` 与 400 体里的 `max_days` 都是**生效值**（例：库里 200000 ⇒ 回显
  36500，36501 天窗口 ⇒ 400 + `max_days:36500`）。**不要**把上界挪到 handler 或 httpface。
- **`as_of` 恒 now**（MRR / 生命周期是时点量，与窗口 `to` 独立）；`s.statsClock()` 是唯一
  时钟源（测试注入固定时钟）。`window.from/to` 回显**实际生效**的窗口。
- **六组口径**：现金流按付款时点日桶 / MRR 取未收口周期价（`mrrX10000` + `math/big.Int`：
  `months ⇒ price×120000/count`、`days ⇒ price×304375/count`，四舍五入 `(a + count/2)/count`，
  最后 ÷10⁴ 得「单位」；price 上界 1e16 ⇒ `×120000` 溢出 int64，**禁止**换 float64）/
  套餐分布含未收口周期 / 授信使用率**只统计已收口周期**且分母已含 proration 折算（**禁止
  再乘**）/ 收口原因三组固定、升级组 granted 与 charged **分列** /
  活跃终止的终止数与期初分母是**近似**（`approximate` 恒 true）。
  ⚠ **MRR 的 months/days 档是两种口径，两者不可相加对账**：`months` 档乘的是 12 个月
  （年化口径），`days` 档乘的是 30.4375 天/月（月化口径）⇒ 同一个价格在两种周期条款下
  得到的 MRR 绝对值本就不同。这是 **spec 冻结的公式**（评审 A 已升级为裁决：不改公式），
  实现逐字照抄并由单测钉住；报表把两个档的 MRR 相加只是"按各自口径折算后求和"，不是
  可对账的收入总额。改公式是 spec 级裁决，不是实现期自由。
- **授信使用率的分子是「先累加再相减」**：`分母 = Σ granted_amount`、
  `分子 = max(Σ granted_amount − Σ unused_amount, 0)`（`subscriptionUsedAmount`），**不是**
  逐 plan 行夹零后相加。逐 plan 列（`credit_usage.plans[].used_usd`）仍按行夹零 ⇒ **异常行
  （`unused > granted`，只可能来自数据异常）存在时，总量与 Σ 逐 plan 已用会不一致**（总量
  把该行的负值净额化，逐 plan 显示 0）。这是有意的两级语义：单元行夹零保护单行读数，
  总量守恒保证卡片读数与分母同口径。**不要**为了"表格相加等于合计"把总量改回逐行夹零——
  那会让异常行的负值被静默丢弃（评审 A `Info` 项）。
- **`disclaimer` 恒四条**（服务端英文文案，前端原样渲染——单一事实源；它是报表读数的解释
  条件，不是可翻译的界面文案）。
- **金额一律「单位」上抛**（int64），USD 换算只在 handler（`httpface.UnitsToUSD`）；
  `saturatingAddInt64` / `subscriptionRatioBP`（big.Int 乘法）保证聚合与 bp 不回绕成负数。
- **事件保留期清理在 sweep 内**（`subscription_sweep.go` 的动作 E）：**墙钟**节拍
  `pruneDue`（`now − lastPrune >= 1h`，零值 = 首轮清理）、单批 500、
  `cutoff = now − subscription.events_retention_days`（缺省 365，夹 [30, 36500]）、
  `events_pruned` 累计进 `Stats`（第 14 个键，openapi + locales + DYNAMIC_SENTINELS 同步）。
  **失败只 Warn**：不写 `Failures`/`last_error`、不阻塞其它动作（维护动作不污染业务轮的
  `last_success`）；尝试即计节拍（不逐轮重试、不刷日志）。
- **验证**：`go test ./internal/service -run 'TestSubscriptionReport|TestSubscriptionSweep'`
  （窗口门/MRR 整数公式/使用率/收口/生命周期/迟到 prune 节拍）+
  `TEST_DATABASE_URL=… go test ./internal/repository -run 'TestPGSubscriptionReport'`（真库口径）。
