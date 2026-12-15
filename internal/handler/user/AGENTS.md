# internal/handler/user — 用户面 `/api/user/*`

> 根 `AGENTS.md` 覆盖项目级约定；`internal/handler`（根包）= 管理面 `/api/admin/*`，
> 传输装配在 `internal/server`。

## 职责

用户面路由实现（`router.go` 装配）：register / login 公开，其余 `RequireJWT`。

一资源一文件：`keys.go`（客户端 key）/ `usage.go` / `stats.go` / `orders.go` /
`subscriptions.go`（订阅制 4 op）/ `groups.go` / `redemptions.go` / `management_keys.go` /
`temp_balances.go` / `payment_methods.go` / `models.go` / `errlogs.go` / `features.go` /
`custom_pages.go` / `balance_warning.go` / `auth.go` / `convert.go` / `handler.go`。端口与测试夹具
在 `rule_port.go` / `rule_port_test.go`。

`api.gen.go` 是 **oapi-codegen 生成物，禁止手改**（见 `internal/handler/generate.go`）。

## 订阅制用户面（`subscriptions.go`，spec `subscription-api` D2b，4 op）

`GET /api/user/subscription-plans`、`GET /api/user/subscriptions`、
`POST /api/user/subscriptions/checkout`、`POST /api/user/subscriptions/{id}/auto-renew`
（tag `user`；鉴权 = Router 的 `RequireIdentity`，本层零鉴权代码）。

- **归属在 handler 判**：列表不接任何 `user_id` 参数（service 的 `ListUserSubscriptions(userID)`
  是唯一入口）；`auto-renew`/`checkout` 把 `currentUserID(r)` 传进 service，他人订阅由 service
  判 NotFound ⇒ **404**（与"不存在"同形，不泄露存在性）。
- **运维字段不下发**：`UserSubscription` 只有 `{subscription, cycles, grant}`——没有
  events / actor / detail / raw_notify / fail_reason / credit_milli。防线是**生成类型**（字段不存在），
  不是运行时白名单。
- **`GetUserSubscriptions` 的分页上限是 20（= 缺省值）**：当前页每行都要经 `GetSubscription`
  组装周期历史 + 授信行（4–5 次往返、且会读全部 events）⇒ `page_size > 20` 直接 **400**。
  用本文件私有的 `subscriptionPageToQuery`，**不要**改共享 `pageToQuery`（上限 100，服务模型
  目录等读面）——两者上限来自不同的成本理由。**不要**为了省往返把 cycles/grant 省掉（设计 §13
  的「我的订阅 + 周期历史 + 授信余额」是一个不可拆的读面）。
- **分页必须乘前判溢出、offset 必须夹 `[0,total]`**：`page` 由生成路由按
  `strconv.ParseInt(…, 64)` 解析 ⇒ `?page=9223372036854775807` 是合法入站值，而
  `(page-1)*page_size` 会溢出成**负数** ⇒ `subs[offset:end]` 下界越界 **panic**（生产 =
  500 + `panic recovered` 栈日志，一个已登录用户就能稳定触发）。守卫是
  `p-1 > math.MaxInt/size ⇒ 400`（商判、不夹到最后一页——静默给出错位的数据切片比 400 更坏），
  `offset` 上界夹到 `total`（越界页 ⇒ 空页），下界也夹一次防御。`page <= 0` 按第 1 页
  （与共享 `pageToQuery` 同口径）：下界归一、上界 400 是**刻意的不对称**。回归用例在
  `TestUserSubscriptionListAndPaging`（`?page=MaxInt64` 必须 400 且不 panic）。
- **已知 I/O（不改 service）**：当前页每行的 `GetSubscription` 会读该订阅**全部** events
  （上限 100 条）后**丢弃**——用户面契约里没有 events（生成类型里就不存在该字段）。这是
  "每行 4–5 次往返"里最贵的一跳；要省只能给 service 加一个"不含 events"的读入口，那属于
  service 面改动，不在本切片的允许路径内，故**登记为已知项**而不是在 handler 里重新拼装
  （重新拼装 = 第二份 cycles/grant 聚合，必然与详情面分叉）。
- **`auto-renew` 写后重读**：`SetSubscriptionAutoRenew` 的返回行没有周期历史与授信余额，
  直接下发会让同一个 `UserSubscription` 类型随端点变形 ⇒ 写完再 `GetSubscription` 组装一次。
- **每个用户面写面的 required 键都要判「在场」**（`httpface.DecodeRequiredScalar[T]`，与管理面
  同一份判据；键清单是同文件顶部的具名变量 `postUserSubscriptionCheckoutRequiredKeys`（2）与
  `postUserSubscriptionAutoRenewRequiredKeys`（1））：
  - `auto-renew` 的 `enabled`：生成类型是 `bool`，键缺席 / 显式 `null` / 显式 `false` 解码后无法
    区分（`json.Unmarshal(null, &bool)` 是静默 no-op）⇒ 少写一个字段或写 `null` 会把**已开**的
    自动续费静默关掉（200 + 一条 `auto_renew_off`，用户下次到期就不再续订）。缺键 / `null` /
    整体 `null` ⇒ **400 `enabled is required`**，且在任何写之前（不留事件、不改行）；显式
    `false`/`true` 仍合法。
  - `checkout` 的 `plan_id`/`pay_type`：缺键 / `null` ⇒ **400 `<key> is required`，且不建 pending
    订阅行**（拦截在任何写之前）。显式 `plan_id: 0` 是"给了个 0"（service 找不到套餐 ⇒ 404），
    显式 `pay_type: ""` 是"给了个空渠道名"（service 判未知渠道 ⇒ 400）——本层只拒"没给"。
  - 清单与契约的漂移是机械门禁：`subscriptions_contract_test.go` 的
    `TestSubscriptionRequiredKeysMatchOpenAPI` 解析 `openapi/openapi.yaml` 的 `required` 与上面
    两个变量逐字比对（本包不 import `internal/handler`，故自带一份极小的只读解析）。
- **checkout 响应是 `CreateOrderResponse` 同形 + `subscription_id`**：`amount_usd`/
  `pay_amount`/`rate` 保持 **string**（`FormatUSDFromMilli`/`FormatMinor`/`FormatRateMicro`），
  订阅侧的 USD `number` 字段不混入该响应。
- **503 有两条**（用户面 4 个 op 同口径）：
  - `subscription.enabled=false` ⇒ **读面 + checkout + `auto-renew` 全 503**。读面与 checkout
    由 service 判（`ErrFeatureDisabled`）；**`auto-renew` 由 handler 显式判**
    （`if !h.svc.SubscriptionEnabled()`，因为 `SetSubscriptionAutoRenew` 只认订阅状态，不认
    "用户面是否开放"）。三条路径的 503 body 必须**逐字相同**
    （`feature is disabled: subscription.enabled`，由 `subscriptionDisabledErr()` 构造同一个
    哨兵包装）——前端/运维只该认一条文案。
  - `payment.enabled=false` ⇒ checkout 503（**handler 面**显式拦：D2a 的
    `CheckoutSubscription` 只判订阅开关，而"支付已停售"不能让用户继续拿到已签名的 pay_url；
    这是销售面看开关（F16）的兑现，不改 service 语义）。body 用 `paymentDisabledErr()`，与
    充值单路径（`service.CreateOrder`）**字节相同**。
  两条都在建行/写事件之前，库里不会留 `pending` 行、也不会留 `auto_renew_*` 事件。
- **开关与 features**：`GetUserFeatures` 每请求读设置快照（`f.Subscription = h.svc.SubscriptionEnabled()`），
  `false` 时用户面订阅端点 503、控制台隐藏入口；**管理面不受限**。
- **生成枚举常量名可能没有类型前缀、且随新枚举漂移**：本包的 `userapi.Active/Disabled`
  就是 oapi-codegen 去冲突逻辑（顺序相关）的产物（原本是 `UserStatusActive/UserStatusDisabled`）。
  ⇒ **不得把生成的常量名当契约**：断言只按字符串值（`string(x)` / 字面量），别写进文档或前端
  约定；出现漂移就改断言，**绝不手改 `api.gen.go`**。
- **测试**：`internal/handler/subscription_routes_test.go`（根包——用户面路由要走真实
  `userapi.Router` 才有鉴权分流；越权 404、运维字段缺席、分页 400 与**溢出回归**
  （`?page=MaxInt64` 不 panic）、checkout 形状/未知 plan 404/两条 503 文案、
  auto-renew 写后重读、`subscription.enabled` 闸门与 required `enabled`
  （`{}`/`{"enabled":null}`/整体 `null` ⇒ 400 且**行与事件都没动**；显式 `false`/`true` ⇒ 200
  并各写一条 `auto_renew_off`/`auto_renew_on`）、checkout 的两个 required 键
  （`TestUserSubscriptionCheckoutRequiredKeys`：缺键/`null` ⇒ 400 且 `store.subs` 为空）。
  契约对齐门禁在本包的 `subscriptions_contract_test.go`。

## 不变量

- **生成物不手改**：改 API 走 `openapi/openapi.yaml` → `go generate` → 实现 → 前端 `pnpm gen:api`。
- **handler 只做 JSON 解码与类型转换**，业务校验在 `service`（写面唯一校验权威）。
  重复判定只可能与 service 分歧。
- **`supplier` 角色不得访问 `/api/admin/*`**（见 `internal/AGENTS.md` 角色模型）。
- **本包不 import `internal/rule`**（P6-3 已断链，`productionLedger` 那条债已删）。
  `err_logs` 行级脱敏走本包自己声明的端口 `ErrLogClassifier`（`rule_port.go`）：

  ```go
  ClassifyErrLog(ctx context.Context, in ErrLogQuery) (msg string, ok bool)
  ```

  端口签名里**不出现 `rule.*`**——`ErrLogQuery` 只含用户面真有的标量
  （`AccountID/TemplateID/GroupID/Model/Kind/HTTPStatus/ErrorMessage`），`Kind` 是
  `domain.RuleKind`。实现是组合根注入的薄适配器（`cmd/server/errlog_classifier.go`
  的 `errLogClassifier`，把 `ErrLogQuery` 翻成 `rule.Event` 再调 `Classify`）。
  ⚠ 同理**不要**把 `rule.Event` 整个搬进本包：它还含 `RouteClassID` /
  `QualityClassID` / `CandidateFingerprint` / `ExpectedIdentityRevision` 等执行面
  身份字段，用户面语义无关。
- **`h.rules != nil` 的 nil 语义是「端口缺席 ⇒ 不脱敏」**（`convert.go` 的
  `toAPIErrLog`）：组合根恒装配，nil 只出现在测试里。⚠ 这个降级**不会**让任何测试
  变红——漏接适配器的后果是用户看到平台内部错误原文。装配点由
  `cmd/server/errlog_classifier_wiring_test.go` 的 AST 门禁钉死，改装配必须让那条绿。
- `unifiedMessage`（本包私有）与 `internal/rule.UnifiedMessage` 是**同一个公式的
  两份实现**：`msg = CustomMessage != nil ? *CustomMessage : upstream`。私有实现
  是为不 import 引擎，所以"改一处必须改另一处"由
  `rule_port_test.go` 的 `TestUnifiedMessageMatchesRule` 对照钉住。⚠ 两者的第二个
  参数（上游正文）**都未被使用**——不要"顺手"用上，那会与 rule 版分叉。
- 本包的**同包测试**仍 import `internal/rule`（`ruleEngineClassifier` 夹具，在
  `rule_port_test.go`）：`convert_test` / `errlog_status_boundary_test` 必须装
  **真实**引擎才能证明「种子规则/透传规则真的生效」「`status_code=0 ⇒ 带
  http_status 的规则不匹配」。这是登记在 `internal/architecture` **`testLedger`**
  的夹具需求，不是生产边；换成 fake 就变成测替身。

## 验证

```bash
go test ./internal/handler/user/ -count=1
```
