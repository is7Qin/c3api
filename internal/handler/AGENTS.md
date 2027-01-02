# internal/handler — 管理面 HTTP 边界（oapi-codegen 路由 + 实现）

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲
> handler 根包（`/api/admin`）的接线与请求边界。

## 职责 / 入口

- `api.gen.go` 是 `openapi/openapi.yaml` 经 `go generate ./internal/handler/`
  生成的 **ServerInterface + 类型 + chi 路由**（生成物，禁止手改）。新增/修改
  管理端点：改 openapi → 重生成 → 在 `AdminAPI` 实现方法 → 跑 `pnpm gen:api`（web）。
- `handler.go` 的 `AdminAPI` 把生成接口转发到 `service.Service`；业务规则、
  哨兵错误、准入/期限全部在 service。用户面在 `user/`，供应商面在 `supplier/`；
  本包不含 `/v1`（在 `internal/proxy`）。
- 错误写出统一走 `internal/httpface`：`WriteServiceErr` 是 service
  哨兵→HTTP 状态的唯一映射；未知错误一律 500 `internal error`（不回显内部细节）。
- 严格解码：管理面请求体默认 `httpface.Decode`（`DisallowUnknownFields` +
  trailing-data 检查 + 1 MiB 上限）。探测端点
  `PostAccountsIdTest` 使用 `httpface.DecodeLimit(..., domain.ProbeMaxRequestBytes)`
  （8 MiB），并把 `nullable.Nullable[string]` 的 `input/image_mode/image_url`
  按三态投影成 `*string`：缺席/null → nil，显式值（含空串）→ 非 nil。

### 生成面边界（P4 起 tag **携带鉴权模型**，不是命名偏好）

`go generate` 在本目录产出**六个独立包**（`generate.go` 的 directive 是唯一事实源）：

| 包 | directive | 装什么 / 鉴权模型 |
|---|---|---|
| `handler`（本包） | `-exclude-tags user,supplier,payment,payment-admin,org` | 管理面（`/api/admin/*`，`BaseURL=/api/admin`）+ `organizations`/`orders`/`ops` 等相对路径 tag；adminAuth |
| `user/` | `-include-tags user` | `/api/user/*` 含 `/api/user/me/*`；register/login 公开，其余 RequireJWT |
| `supplier/` | `-include-tags supplier` | `/api/user/supplier/*`；RequireJWT + RequireRole |
| `payment/` | `-include-tags payment` | `/api/payment/*` 公开回调（无鉴权） |
| `paymentadmin/` | `-include-tags payment-admin` | `/api/admin/payment/*`（挂 admin 鉴权组） |
| `org/` | `-include-tags org -package org -o org/api.gen.go` | **只装** `/api/user/org/*`（绝对 spec path、无独立 BaseURL）；整组 `RequireIdentity → RequireOrgOwner` |

- **admin 排除表必须含 `org`**：漏加 ⇒ owner 端点混进 admin 生成物（编译期缺实现，
  或管理面静默多出非管理端点）。**admin 组织端点留在 `organizations` tag**：相对路径
  （`/organizations…`）+ `BaseURL=/api/admin`；绝对路径的 owner 面是**另一个包/另一种
  鉴权模型**，不得合并（相对与绝对路径不能同包共存）。
- **`/api/user/me/*` 进既有 user tag**（**6 op**，JWT-only 本人面）：它不需要 owner 门，
  混进 org tag 会逼出逐路由白名单。两条非 P4 的落点理由都不是命名偏好：
  - 第 5 条 `POST /api/user/me/org`（**用户自建组织**，spec org-admin-completeness S1）：
    `/api/user/org/**` 整组 `RequireIdentity → RequireOrgOwner`，无成员资格即 404，而
    「还没有组织」恰好是本端点的目标用户 ⇒ 放错 tag 会让创建按钮对所有人 404。
  - 第 6 条 `POST /api/user/me/org/leave`（**成员自退**，spec org-member-selfservice S2）：
    目标用户是**普通成员**，owner 门对成员恒 404；成员唯一的「自己的行」通道就是 me 面。
    语义：软删 `org_members.status='removed'`（不硬删）+ 审计 `member_leave`（actor =
    target = 本人）+ `invalidateOrgMembership`；actor 是 owner ⇒ 409（U1，事务前 + 事务内
    二次判定），无 active 资格/重复 ⇒ 404。
  护栏：`org_authz_boundary_test.go` 的 meRoot 前缀规则（tag 必须恰为 user + 必须进 user
  生成包）+ `org_scope_fence_pg_test.go` 的 me 面计数门（4→5→**6**）。
- **管理面组织列表的响应是信封**（`{items,total}`，spec org-admin-completeness S2）：
  `GET /api/admin/organizations` 从裸数组改为 `OrganizationList`，新增
  `search`（组织名 **或** 成员/owner 邮箱，`%`/`_` 已转义）/`status`（非法值 ⇒ **400**，
  与 `GET /users` 的 `role` 宽松口径故意不同）/`limit`+`offset`。搜索谓词的唯一实现与
  `total` 的同源关系在 `internal/repository`（`orgListWhere`）；本层只搬运参数。
  ⚠ 这是**破坏性契约变更**（外部调用方需适配），`pnpm gen:api` 同批更新 `schema.d.ts`。
- owner 面 `GET /api/user/org/members` 多了 `q`（email 子串、`total` 随之变成**过滤后**
  计数），新增 `GET /api/user/org/audit`（本组织审计、id 降序、`limit`/`offset`，
  **不带 total**——翻页回看的「本页不满 limit」即末页信号）。两者都整组 owner-only，
  组织 id 恒来自 `OrgScope`，本层不接受任何组织标识参数。
- **服务级路由矩阵必须走真 `server.NewServer`**：`org/router_test.go` 直调
  `orgapi.Router(...)`，绕过 server 的挂载层（P4 的精确路径 `/api/user/org` 不可达
  缺陷正是这样漏掉的）。装配级矩阵在 `internal/server/org_routes_pg_test.go` +
  `org_scope_fence_pg_test.go`；路径前缀 ↔ tag ↔ 生成包的**无 PG** 对拍门是
  `internal/server/org_authz_boundary_test.go`（P5 新端点按前缀规则自动纳入）。
- `codex_account_id.go`：**codex account id 派生策略的唯一实现**（`deriveAccountID`）
  + 在线查询端口 `AccountIDResolver`。
  - `func (h *AdminAPI) deriveAccountID(ctx, typ credential.Type, oauthTok, patKey string) string`
    收拢了此前散在 3 处的同一条策略（`ext_codex.go` 单账号保存 + `ext_codex_import.go`
    两个批量导入的内联循环）：OAuth 走离线解 JWT（`codexproto.DeriveAccountID`，纯函数），
    PAT 走端口在线 whoami，其它类型不派生；**失败/不可派生一律返回 `""`，不阻塞保存**
    （交给 service 层行级必填校验兜底，留空 → 下次保存重试）。
  - 为什么在 handler 私有方法而不是 service/domain：两家都没有「取 account id」的调用链，
    只有管理面需要；下沉是虚假抽象。真有第二个消费者时再上提。
  - **`AccountIDResolver` 的 nil 语义**：未装配 ⇒ **只**对 PAT 分支留空（不 500、不 panic、
    不阻塞保存）；OAuth 分支是纯函数，与端口无关，永远可用。组合根恒装配
    `sdkbridge.PATWhoami{}`，由 `cmd/server/account_id_resolver_wiring_test.go` 的 AST 门禁钉住
    「必须经 `OpsOptions.AccountIDResolver` 构造注入、不许回填 setter」。
  - `AccountIDResolver` **与 `CodexUsageProber` 是两个端口，不要合并**：读额度快照 ≠
    查 account id。合并只是让注入项少一个，却迫使任何只要一边的装配方实现另一边。
- `PostAccountsIdTest` 回的是**原样回执**（`ok / latency_ms / http_status / error?
  / request / response / output_preview / preview_truncated`），**不做判定**：`ok`
  只表示「拿到了上游响应」，没有 success/fail 语义；内容判定属于探测规则。旧字段
  （`success/status_code/format/requested_model/upstream_model/detail/image_previews`）
  已**全部删除**，不留兼容层/别名/deprecated——这是用户裁决的破坏性契约变更。
  **唯一例外是 `output_preview`**：它在 probe-echo-preview 里按**判定面**语义
  **恢复**（配 required 的 `preview_truncated`），不是旧字段的兼容层；
  `image_previews` 仍然删除、不恢复。
  - `output_preview` 是 `domain.ProbeResult.OutputPreview` 的**纯搬运**（已脱敏、
    ≤64 KiB），也就是探测规则 `expect_regex` **唯一**匹配的那份字节——规则测试
    回执（`ProbeRuleRunResult.test`）复用同一个 `accountTestResult` 投影，因此那边
    `verdict` 的判定输入与它是同一次探测的同一份。空串 = 本次没有可读文本投影：
    失败面（`ok=false` 的任意路径、响应体超限、`openai-images` 车道）恒为空；
    **静态凭证**下的文本格式（openai-chat / openai-responses 及
    `openai-responses-ws` 分支 / anthropic）对任意 2xx 都可能非空；`openai-search`
    与 **codex 凭证**下的文本格式（openai-responses 及 `openai-responses-ws` 分支）
    的成功是 **200-only**、200 时同样可能非空——因此本字段与
    `http_status` **不是**单调关系，回执只如实搬运结果。
  - **handler 不得从 `response.body` 反推/解码正文**：正文只有 `res.OutputPreview`
    一个来源。脱敏与 64 KiB 截断只落两处（分工，不是两份实现）：`internal/probe`
    包内的 `finalizeResult`（静态/codex 车道）与 service 侧 BPS 车道的
    `probe.FinalizePreview`。
  - `error` **只在 `ok=false`（传输层失败）时填**：`http_status != 200` 时真实状态
    已在 `http_status`，重复报错只会误导。
  - `response.body` 空响应体时是 `""` **不是 `null`**。`response.truncated` 是
    **body 上限位**（文本 2 MiB / 图片 8 MiB）；`preview_truncated` 是**正文位**
    （`ProbeResult.PreviewTruncated`，为真 ⇒ `answer` 类规则那次判定是 `unknown`
    而不是 `false`）。**两个不同的位，不得混用、不得互相推导**。
  - 这是本包唯一调 `svc.ProbeAccountRaw` 的地方（原文通道）；`encoding=base64` 时
    服务端完成 base64，`bytes` 是**编码前**的字节数。
  - 原文与正文只回显给发起探测的管理员/账号 owner，**绝不写日志、绝不落库**。
- `account_conditions.go`：`GET /accounts/{id}/conditions` 的唯一实现。响应里有两个
  **不同时点**的同一份观测，契约明示、handler 不做对齐/合并：`items` = `account_conditions`
  的批末快照（`probe.availability` / `probe.assertion`），`labels` = 由
  `probe_rule_state` **现算**的派生标签（key → value；**词表由规则声明**决定，
  `probe.quality=degraded` 只是种子之一，本层不认识任何 label 字面量）。两者判据
  **同源**（labels 现算走仓储的 `AccountConditionLabels`，与条件聚合同一 fresh 片段：
  `probed_at` 非空 + 规则/身份代际双向 fencing），因此差异只来自时间窗：≤1 个探测
  interval，且方向恒为 **labels 不旧于 items**（现算 vs 最近一次刷新）。两者不得改用
  「只有计数、没有 fresh 判据」的状态列表过滤——那会让停用/编辑（revision+1）后或 0008
  遗留格（`probed_at IS NULL`）永久挂着标签。越域/缺失一律 404（走既有账号读面的作用域谓词，与
  `/accounts/{id}/ext` 同构）；条件读不出来 ⇒ 500，**绝不**返回空列表伪装「无条件」。
  `type`/`status` 只做字符串→枚举转换；未知/空 status 归一成 `unknown`（三态里唯一
  安全的默认）。
- `probe_rule.go` 的视图映射是**纯搬运**：`targets` 的空维度映射成 nil 指针（生成的
  `*[]int64` + omitempty ⇒ 省略键，与库内规范形一致）；`target_summary` 三维恒非 nil
  （required 数组不得是 null）；`targets_corrupt` 与 `targets={}` 同帧返回；状态格的
  七事实列原样透传、`probed_at` 可空（遗留行是 JSON null）；状态格**没有**
  `outcome`/`reason` 字段（0011 之后库里也没有），`labels` 只取
  `state.Labels.Match(state)`（声明与 `kind` 都是仓储 join 回来的**行所属规则**值，
  导出但**不进契约**）；`ProbeRuleVerdict` 由 `domain.Observation` 装配（`domain.Judge`
  已删除，不得复活），其 `labels` 直接搬 `res.Labels`（service 经 `probeRuleLabels`
  取得声明——该函数是行为面唯一入口，脏值 fail-closed ⇒ 400，文案点名具体 label 的
  解析错误——所以 `res.Labels` 的值永远来自可解析的声明）——本层**不得**再写一遍
  「计数 ≥ 阈值」，也不得认识任何 label key/value。
  `rule_id`/`account_id`/`label` 是状态列表仅剩的三个筛选参数（`label=key=value`
  由 `domain.ParseLabelKeyValue` 解析，非法 ⇒ 400；旧的 `outcome`/`degraded` 参数已随
  契约删除，请求里带上它不产生任何过滤）。
  **脏 labels 三面**（库内 jsonb 解析失败 ⇒ `ProbeRule.LabelsCorrupt` ≡
  `repository.ProbeRuleRow.LabelsErr != nil`，与 `targets_corrupt` **是两个独立位**）：
  展示面 200 + `labels={}` + `labels_corrupt=true`；行为面（保存/测试）400——保存面
  文案点名违规字段，测试面文案点名到**具体 label 的解析错误**（service 的
  `errProbeRuleLabelsUnreadable` 把 `LabelsErr` 括注进回执：哪条 label、哪个字段）；
  worker 跳过该规则并在 `/ops/workers` 的 `probeRules.labels_corrupt` 计数。
  **规则的每个契约字段都必须双向搬运**：`probeRuleView` 要投影 `labels`（required 且
  不 omitempty，漏了就是恒 `{}` 的假值——而 `{}` 是「这条规则不打任何 label」的合法值，
  错了也看不出）、`probeRuleInputFrom` 要读 `in.Labels`（漏了用户写的声明会被清成 `{}`，
  写面照旧 200 = 静默数据丢失）。这两条是 P6 的两个 Critical（C1/C2）在本单的接棒者：
  契约生成对了、`go generate` 零漂移、字段名 grep 全绿，但功能不可用。门禁：
  `TestProbeRuleContractKeysAllProjected`（AST 门：`ProbeRule`/`ProbeRuleInput`
  以及账号测试回执的 `AccountTestResult` 的**每个** json 键都必须在对应搬运函数体
  里出现；自锚按 case 指定——`ProbeRule`/`ProbeRuleInput` 覆盖 `labels`，
  `AccountTestResult` 覆盖 `output_preview`）、
  `TestProbeRuleLabelsRoundTrip`（真库端到端：POST 非种子 key ⇒ 响应/GET/DB 一致，
  PUT 缺键 ⇒ `{}`）、`TestProbeRuleLabelsCorrupt`（展示面的脏值两面互不污染）。
- `pricing_port.go`：`PricingSync` 是**本包声明的消费方接口**（只有 `SyncNow` +
  `Preview` 两个方法，返回 `internal/pricingresult` 的中立结果值）。实现在
  `internal/pricing`（方法集是超集 ⇒ 自动满足），由组合根 `cmd/server` 注入到
  `OpsOptions.PricingSync`。**不要把字段类型改回 `*pricing.SyncWorker`**——那会让
  本包重新认识 pricing 的 fetcher/repo/settings/cron/worker 实现面（就是被清掉的那条债）。

## 人工核账（`orders.go`）

- 管理面 `orders` tag，走真实 `adminAuth`（JWT 或管理 key）。`POST /orders/manual`、
  `POST /orders/{id}/force-pay` 和 `POST /orders/{id}/close` 先拒绝 query，再按 4096 字节
  限制严格解码（JSON v2，拒未知/重复键、显式 null、非法 UTF-8 和尾随值），不复原正文。
  只有普通关单接受空体、`{}` 或 `{"force":false}`；此时禁止 `password` 和 `reason`。
- 新增、补收及 `force:true` 关单从 `requireFundsActor` 取具名操作者，密码只交给 service
  做本次复核，不入日志、回执或审计。`writeOrderCommandErr` 只输出固定消息，不能把原错误链
  交给 `WriteServiceErr`；强关查到已付仍走网关入账，失败保留 502 与可判定的 `fail_reason`。
  关单响应只代表本次操作时的快照。收款重放返回既有结果，不代表再次到账。
- 仅管理详情 `GET /orders/{id}` 从同快照投影 `kind`、`exact_amount_usd`、`can_force_pay` 与
  `admin_actions`（无动作 `[]`）。旧金额仍两位小数；列表、同步、关单、处置不逐行查凭证，
  用户订单不投影人工审计。验收：`TestOrderAdminHTTPPG`、`TestPaymentVerifiedCloseQuery`。

## SIWC 登录面（`siwc_login.go`）

- 两个端点（管理面 `POST /api/admin/accounts/codex-siwc-login[/complete]`；供应商面
  `/api/user/supplier/accounts/codex-siwc-login[/complete]` 是 `supplier_surface.go` 的
  **类型化直调 wrapper**，字段层零差异化）。本层只做「严格解码 → 调 service → 投影
  wire 值」，不复制任何判据。
- `pending` 七字段的搬运在 `siwcPendingFromWire`/`siwcPendingToWire` **逐字段显式**
  完成（生成物字段名是 `Id`/`Uri`）；隐式转换会在字段集合变化时静默丢数据。
- 响应形状：发起 = `{authorize_url, pending}`（**没有** `status`）；完成 = 三态共用
  `SIWCLoginResult`（`status` 恒非空）。`authorized` 才带账号字段；`reauth_required`
  带新 `authorize_url` + 新 pending；`denied` 时只有 `status` 有意义，其余账号字段为
  `null`（openapi 四列 nullable，前端也只读 `status`）。
- **凭据边界**：`callback_url`（含一次性 code）与 `pending.verifier` 只搬运，
  不写日志、不进错误文案、不回显；错误由 `httpface.WriteServiceErr` 归一成固定文案。
- 空请求体容忍（`io.EOF`）只针对发起端点：`template_id` 缺失由 service 归 400。
- **用例名是门禁契约**（P6-F5）：四个 SIWC 用例叫 `TestSIWCLoginStart` /
  `TestSIWCLoginComplete` / `TestSIWCLoginUnavailable` / `TestSIWCLoginSupplierScope`
  （最后一条钉**供应商面**：落库归属必须是 JWT 本人，无 JWT → 401、越域 → 404），
  验收命令 `-run 'TestSIWCLogin|TestSupplierSurfaceRegisteredRoutes'` 才命中得到。
  改名要同步 A13 的验收命令与本文件的「验证」段，否则门禁静默假绿。

## 订阅制管理面（`subscriptions.go`，spec `subscription-api` D2b，14 op）

tag `subscriptions`（**相对路径** ⇒ 根包 + `BaseURL=/api/admin`，adminAuth 自动覆盖；本层零
鉴权代码）。14 个 op 见 `openapi/openapi.yaml`；生成器在编译期强制「声明了就必须实现」。

- **金额只在这里换算一次**：契约面是 USD `number` + `format: double`（float64；裸 `number` 会
  生成 `float32`，1 USD 附近 ulp≈120 单位 ⇒ 必须 double），内部/DB 恒「单位」（1e-9 USD）。
  入参 `httpface.USDToUnits`、出参 `httpface.UnitsToUSD`。**handler 不得 clamp/截断**：
  `price_usd:1e300` 溢出成 `MinInt64` ⇒ service 的 `price < 0` 判据 400（fail-closed）；
  自行钳制会静默变成最大合法值。checkout 响应里的 `amount_usd`/`pay_amount`/`rate` 是**另一套**
  表示（既有 `CreateOrderResponse` 的 string，`FormatUSDFromMilli`/`FormatMinor`/
  `FormatRateMicro`）——同一响应里两套金额表示不混型。
- **`include_deleted` 缺省 true**：管理面要能看到软删的套餐才能**排错/审计**（名字为什么冲突、
  这行被谁删的）；用户面由 service 收口（只 enabled 且未软删），handler 不传该开关。
  **软删不可逆**：没有恢复端点（`DeleteSubscriptionPlan` 只写 `deleted_at`），而
  `subscription_plans_name_key` 是**普通唯一索引**（不带 `deleted_at` 谓词）⇒ 被软删的名字
  **永久占用**，同名套餐此后一律 409。"能看见软删行"≠"能恢复"，别在文档/UI 里承诺恢复。
- **`GET /subscriptions` 没有 `plan_id` 谓词**：D2a 的 `SubscriptionListQuery` 只有
  `user_id/status/created_from/created_to` 四轴。要按套餐过滤属报表面（F 切片），别在 handler
  加一个 service 不认识的字段来"看起来支持"。
- **`POST /subscriptions` 的 `starts_at` 必填**：它是锚点（`period_start = B_0 = starts_at`）。
  schema 的 `required` 不是运行时校验（严格解码只拒未知键），故 handler 先判键在场、再显式判
  零值 → 400 `starts_at is required`（键缺席 / 显式 `null` / `0001-01-01T00:00:00Z` 三种同一条
  文案）。**不得**默认 now：那会把"下月开通"静默变成"今天发一期授信"。
- **每个写面的 required 键都要判「在场」——清单是具名变量，别散在调用点**：本包 6 个写面
  （`POST`/`PUT` 套餐、`PATCH` 条款、`POST` 开通、`PATCH` 本期额度、`POST` 升级）各有一个
  `decodeXxx` 函数，键清单是同文件顶部的 `*RequiredKeys` 变量：
  `subscriptionPlanRequiredKeys`（10）、`patchSubscriptionRequiredKeys`（6）+
  `patchSubscriptionNullableKeys`（`group_id`）、`postSubscriptionsRequiredKeys`（3）、
  `patchSubscriptionCycleRequiredKeys`（1）、`postSubscriptionChangeRequiredKeys`（1）。
  判据唯一实现在 `httpface`：`DecodeRequiredScalar[T]`（全部键必须「在场且不是显式 `null`」）
  与 `DecodeRequiredKeys[T]`（多一级 nullable：键必须在场、显式 `null` 合法，用于契约里
  `required` + `nullable: true` 的 `group_id`）。**用户面共用同一份**（别再在两个包各写一份）；
  退回 `httpface.HasJSONKey` 做必填判据会放行 `{"enabled":null}`（它**含**显式 null，只适合
  "出现即拒"的面）。
  为什么必须判：bool/number/string 的**键缺席、显式 `null` 与零值解码后都无法区分**
  （`json.Unmarshal(null, &bool/number)` 是静默 no-op）⇒ 少写一个字段或写 `null` 会把套餐静默
  建成下架（用户面目录看不见）、把 D6 定价基础/排序/grace 静默改成零、把本期授信静默清零
  （却回 200）、把**已开**的自动续费静默关掉（用户面 `auto-renew` 回 200 并写一条
  `auto_renew_off`）、把"下月开通"静默变成"今天发一期授信"、把改条款静默变成"清空组"。
  显式零值（`false`/`0`/`""`）仍然合法——那是真实意图（"先建后上架"/"这一期不给授信"/"不再
  续订"）；`name`/`pay_type` 的空串由 service 判（本层只拒"没给"）。整体 body 为 `null` 也落
  到同一条 400。别用"默认值兜底"绕过——那等于替运营改语义。
  **清单与契约的漂移是机械门禁**：`subscription_contract_test.go` 的
  `TestSubscriptionRequiredKeysMatchOpenAPI` 直接解析 `openapi/openapi.yaml` 的 `required`
  与这些变量逐字比对（契约新增 required 字段而这里漏判 ⇒ 红；把可选字段误设成必填 ⇒ 同样红）。
  契约改 required 时的动作只有一个：改契约 → 改这里那组变量（顺序按契约写，"多个键同时缺失
  报哪个"由它决定）→ 跑门禁。
- **`PatchSubscription` 是七字段全量替换**：service 逐字段赋值（缺席即零值）⇒ 契约把七个字段
  都标 `required`，本层逐键判在场（6 个标量非 `null` + `group_id` 键必须在场、显式 `null` 合法）。
  缺 `period_kind` 在本层就是 400 `period_kind is required`，不会"保持不变"，也不会退化成
  service 的词表错误。
- **`PatchSubscriptionCycle` 的路径段是 `n`（cycle_index）**，body 是 `granted_amount_usd`
  （USD → 单位）；只改本期，下一期回到套餐值。槽号 **`< 0` ⇒ 400**
  （`validCycleIndex`）：交给 service 只会得到一条误导性的 409（"这一格没有未收口周期"），
  而真正的答案是"槽号不合法"——与路径 id `<= 0` 同一条纪律。
- **`cancel` 与 `revoke` 是同一动作的两个端点别名**：都调 `RevokeSubscription`
  （设计 v14 注 2），都幂等（第二次不再写 `subscription_revoked` 事件）。实现共用
  `revokeSubscription` 一个私有方法，别写两份投影。
- **`PostSubscriptionGrant` 的 `skipped` 不是错误**：`cycle: null`（整期已过/折算不足，证据是
  service 已写的 `cycle_skipped` 事件）；`already` 会回读该槽既存周期行。
- **`DeleteSubscriptionPlan` 是 204 无 body 的软删**：四表的 `plan_id` 是 NO ACTION 外键 ⇒
  没有硬删入口；软删后 `GET /subscription-plans/{id}` 仍 200（存量订阅的 `plan_id` 指向它）。
- **路径 id 非法 ⇒ 400**（spec §4.4）：非数字由生成路由的绑定层拒绝，`<= 0` 由
  `validSubscriptionID` 兜（9 个取 id 的 handler 各一行；`cancel`/`revoke` 共用
  `revokeSubscription`，所以两个端点也覆盖）。不要把 `0` 交给 service 换一条误导性的 404
  （"这个套餐不存在"），真正的答案是"id 不合法"。**只用于管理面**——用户面的非本人/不存在
  一律 404（不泄露存在性）。
- **可空 key 不省略**：`SubscriptionDetail.plan`/`grant`、`SubscriptionCycle.change_kind`/
  `close_reason` 等是 required+nullable（生成指针无 `omitempty`）⇒ JSON 恒出现 `null`。
- **生成枚举常量名**（`SubscriptionStatus*`、`PostSubscriptionGrantResponseOutcomeAlready`、
  `SubscriptionPeriodKind*`、`userapi.Active/Disabled` 等）**可能没有类型前缀、且会随新增枚举
  漂移**：oapi-codegen v2.4.1 的去冲突逻辑按"已被前缀化后的键集"比较、**顺序相关**（新增一个
  含同名值的枚举就可能让某个类型退回短名，D2b 的 `UserStatusActive → Active` 就是这样发生的）。
  ⇒ **不得把生成的常量名当契约**：跨包/跨切片只按**字符串值**断言（`string(x)` 或
  `require.Equal(t, "active", …)`），更不要把它们写进文档或前端约定。生成是确定性的
  （两次 `go generate` 逐字节相同），所以漂移只发生在"代码变了"的时候——那时改断言，别手改生成物。
- **测试**：`internal/handler/subscriptions_test.go`（每个 op 一组：映射、金额往返与溢出、
  `include_deleted` 与 `search` 参数原样下传、`starts_at`、时间窗/分页参数原样下传、详情 null 键、
  七字段替换、本期覆盖（含键缺席/显式 `null`/整体 `null` 三种 400 与负槽号 400）、三态发放
  （`issued`/`skipped`/`already`）、cancel/revoke 幂等、升级矩阵与两条**冻结错误串**、
  14 条路由都已注册）。
- **已知项（backlog，不在本切片范围）**：分页共享辅助 `pageToQuery`（`handler/redemption.go`；
  用户面另有一份同构副本 `handler/user/redemptions.go`，函数体只差 `page_size` 上限 1000/100）
  的 `(p-1)*size` **没有乘前溢出守卫** ⇒ `?page=9223372036854775807`（`MaxInt64`）在 64 位 int
  上回绕（默认 `page_size=20` 时是 `-40`），而 8 个列表端点背后是既有共享语义「`Offset < 0` ⇒ 0」
  （`repository/subscription_repo.go` 的 `clampListWindow`、`price_entry_repo.go`、`redemption_repo.go`、
  `order_repo.go`、`user_repo.go` 等）⇒ **静默返回第 1 页**，既无 panic 也无 400；某些
  `page/page_size` 组合还会回绕成巨大正 offset ⇒ 200 空页。**属既有共享语义**，本切片不改：
  要收敛只能改 `pageToQuery` 两处副本（乘前商判 `p-1 > math.MaxInt/size ⇒ 400`），波及 8 个
  端点、须单独评审。用户面「我的订阅」的私有 `subscriptionPageToQuery` 已在 D2b 修复轮加了商判
  ——原先 handler 内切片溢出会 **panic（500）**，改为 SQL 分页后仍保留该 400 守卫。

## 不变量

- 生成物 `api.gen.go` 不手改；schema/required/nullable/enum/maxLength 变更只能
  通过 `openapi/openapi.yaml` + `go generate`。
- handler 只搬运请求/响应，不做业务校验；400 的字段语义由 service 决定。
  **唯一例外是单位/可表示性换算**（它不是业务规则，是边界语法）：倍率写面的
  「能不能用 1bp 表示」判据必须在 `handler/convert.go` 的 `apiMultiplierToMillis` →
  `httpface.NormalToMultBPChecked` 这一条链上，**七个写面一律冒泡成 400**：
  `POST /groups`、`PUT /groups/{id}`、`PATCH /accounts/{id}`、
  `PUT /prices/variants`、`PUT /groups/{id}/prices/entry`、
  `POST /accounts/batch-import-codex-{oauth,pat}`（body 级，`codexImportConfigFromBody`
  因此**带 error 返回值**）、`PUT /users/{id}/groups` 与 `PUT /groups/{id}/assignments`
  的 `multipliers` map。判据：`v == 0` 或 `v >= 0.0001` 合法，`0 < v < 0.0001` → 400；
  **禁止**在任何写面自写 `int(math.Round(v*10000))`（`PUT /groups/{id}` 曾如此，
  `0.00004` 静默变 0 = 整组免费，是用户实测故障的根因）。门禁：
  `TestMultiplierWriteSurfacesRejectUnrepresentable`（七个入口逐个走 HTTP，
  少一个就红）。
- 探测端点一次请求只调用一次 `svc.ProbeAccountRaw`（其余全部调用方只用
  `svc.ProbeAccount`）；不写库、不计费、不改账号状态。
- 错误响应不得包含上游 body、URL、内部 ID、key/签名或凭据（根反模式 7）。
- **`/accounts/usage` 的用量错误分类判类型，不判哨兵**：`errors.As(err, &ce)` 取
  `*codexproto.Error` 的 `Kind`（`ErrKindAuthExpired` → `auth_expired`；
  `ErrKindUpstream` → `upstream_unavailable`），未知错误走 `default` → `null/null` +
  Warn，**不误标**。
  - **第四个枚举值 `account_ineligible` 只由冻结面的 `failure_source` 分叉产出**（见
    下面 ① 的三分叉）：它与 `auth_expired` 的**运维动作相反**，因此**不得合并**——
    合并会把正确的处置（换号 / 调计划）变成"重新登录"，而重新登录对一个不满足订阅共享
    资格（`subscription_sharing_user_not_eligible`，403，账号级终止）的账号毫无用处。
    `failure_source` 的取值域同时扩到三值（`sdk`/`rule`/`ineligible`），
    `sdkbridge.failure.go` 的 `failureSourceOf` 是唯一推导点（`*AccountDisabledError` 且
    `Kind == AccountTerminalIneligible` ⇒ `ineligible`），来源随失败被**冻结**进
    重试任务（`failureRetryTask.source`），重试车道不会把新来源拍回 `sdk`。
  - **第三个枚举值 `unsupported` 不走错误分类，走凭据类型轴**：额度端点
    （`wham/usage`）只存在于 Codex 后端面，因此 `assembleUpstream` 在**冻结分支之后**
    用 `cred.CredentialType.HasUsageFace() == false` 直接判 `unsupported` 并返回 nil
    快照。**可达集 = 「未冻结 + 有凭据条目 + 面无额度端点」**，今天就是 `siwc`
    （平台面）与 `bps`（BPS 面）——两者都有 ext 行、都走 oauth 三列；而
    `api_key`/`custom`/`responses-special` 没有 ext 行，`AccountUsageCredential` 返回
    `(nil,nil)`，在更早的 `cred == nil` 分支就是**双 null**，永远走不到这里（别在文档
    里把它们写成"会报 unsupported"）。三条硬约束：① 顺序不能倒，而且冻结分支不是
    单一的 `auth_expired`——它按 `failure_source` **三分叉**：`sdk` ⇒ `auth_expired`、
    **`ineligible` ⇒ `account_ineligible`**（账号不满足订阅共享资格：
    `subscription_sharing_user_not_eligible`，403，账号级终止；重登不会恢复，处置与
    "sdk 失效"相反——换号/调计划或人工 `/recover`，不是重新登录）、
    `rule`/空 ⇒ **`null`（不标）**（Q2 映射不变）；顺序倒过来会把这一叉整个吃掉，
    把"规则引擎判死（凭据未必失效）"误标成 unsupported 或 auth_expired；② 不要按
    凭据类型字面量分支（`== credential.TypeSIWC` 之类）——判据是面列的投影，新增类型
    自动正确；③ 不要把"无额度面"上移到 `cred == nil` 之前或把它并进凭据组装——那会把
    「没有凭据」与「有凭据但没额度端点」压成同一个枚举值，丢掉 null/null 的既有语义。
  两处都不要退回：
  - **不要**判 `sdkbridge.ErrAuthExpired` / `sdkbridge.ErrUpstream`——那正是本包
    → sdkbridge 那条 P6 债的来源（P6-2 已清）；实现方换哨兵、加包装层都不该影响分类；
  - **不要**判通用的 `serviceerr.ErrUpstream`——它被多处共享生产，会把无关上游故障
    误标成 codex 用量上游错误。
  分类类型住中立叶子包 `internal/codexproto`（见该包 `AGENTS.md`）。
- **本包禁止 import `internal/sdkbridge`**（直接边）。account id 的离线解析与用量错误
  的分类都由 `internal/codexproto` 承载；在线 whoami 走上面那个端口。
  ⚠ `go list -deps ./internal/handler` 仍会列出 sdkbridge——那是经 `service → probe`
  的传递依赖（P6-2 之前就存在），与本包的**直接边**不是一件事。
- **`/pricing/sync` 与 `/pricing/sync/preview` 的 fetch 失败都判 `*pricingresult.FetchError`
  （`errors.As`），并写固定文案 `"pricing sync failed"`**。两条都不要退回：
  - **不要**判哨兵（`pricing.ErrPriceFetch` / `pricingresult` 里的任何变量名）——那会让本包
    认识实现方的变量；
  - **不要**判通用的 `serviceerr.ErrUpstream`——它被 `codex_login`/`payment` 等多处共享生产，
    会把无关上游故障误标成价格同步失败；
  - **不要**改走 `WriteServiceErr` 兜住 `FetchError`——那个 502 分支会把 `err.Error()`
    原样写进响应体（含上游 fetch 原文），既是行为漂移也是信息泄漏。
  门禁：`TestPricingSyncPredicateIsPrecise`（`pricing_port_test.go`）。
- **`POST /pricing/sync/preview` 目前不返回 `entries`**（只回 `to_add/to_update/skipped/
  variants_changed` 四个 int）。契约里已定义 `PricingSyncPreviewResponse.entries`、
  `pricingresult.Preview.Entries` 也已写好并有 pricing 侧测试，所以"顺手补全"是一次**合理
  的独立特性**——但它不是解耦的副作用，**不要在这个口径下顺手做**（单独开单）。
- **账号/模板的「类型兼容」只有一条判据：上游面**（`credential.Type.SameUpstreamFace`，
  P6b）。判据本身住在 service/repository，本包只搬运 400；但它把
  `codex_matrix_test.go` 的 `TestCodexTransitionsAndMixedBatchAtomic` 一格钉死了：
  `codex → api_key` 的换模板（即使 base_url 清空）必须 **400** 且行不变。
  这一格在 P6b 之前断言 200——依据是 `LoginOnly()` 位比较，而同一条位比较同时放行了
  `codex-oauth ↔ siwc` 与 `bps ↔ siwc`。要改回去先读
  `.sdd/plans/codex-siwc-login.p6b-face.md` 的「语义边界」：`api_key ↔ codex-*`
  明确列为**拒绝**格。
- 测试：`go test ./internal/handler/ -run 'TestPostAccountsIdTest|TestProbeSchemaContract'`；
  OpenAPI 契约由 `TestProbeSchemaContract` 锁住（nullable/enum/maxLength/required）。

## 验证

```bash
go generate ./internal/handler/
go test ./internal/handler/ ./internal/httpface/ -count=1
go test -count=1 -run TestMultiplierWriteSurfacesRejectUnrepresentable ./internal/handler/

# P6-2 相关：派生策略 + nil 降级 + 错误分类口径
go test -count=1 -run 'TestDeriveAccountIDTypes|NilResolverDegrades|UsageClassificationByKind' ./internal/handler/
# 装配门禁（cmd/server）：端口必须经 OpsOptions 构造注入
go test -count=1 -run TestAccountIDResolverCtorWiring ./cmd/server/
# 探测规则投影门：契约字段双向搬运（AST）+ labels 真库往返 + 脏值展示 + label 参数
go test -count=1 -run TestProbeRuleContractKeysAllProjected ./internal/handler/
go test -count=1 -run TestProbeRuleLabelsRoundTrip ./internal/handler/
go test -count=1 -run TestProbeRuleLabelsCorrupt ./internal/handler/
go test -count=1 -run TestProbeRuleRunRejectsLabelsUnreadable ./internal/handler/
go test -count=1 -run TestProbeRuleStatesLabelParamInvalid ./internal/handler/
# SIWC 登录两端点（线缆契约 + 三终态投影 + 未装配 503）
# 前缀必须是 TestSIWCLogin（spec A13）：旧名 TestPostAccountsCodexSiwcLogin* 的 -run
# 只命中生成的 operationId 语义、命中不到这里的用例，属「门禁假绿」。
go test -count=1 -run 'TestSIWCLogin|TestSupplierSurfaceRegisteredRoutes' ./internal/handler/
# 直接 import 必须为空（传递依赖见上文说明）
go list -f '{{join .Imports "\n"}}' ./internal/handler | rg -x 'github.com/is7qin/c3api/internal/sdkbridge'
```
