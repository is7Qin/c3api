# Admin API 文档

管理端 API（配置模板 / 账号 / 分组 / 兑换码 / 模型价格 / 日志 / 统计 / 临时额度）。与 AI 推理请求（`/v1/*`，模型请求）相对，本组接口为网关管理面，不对上游转发。

## 通用约定

- **Base URL**：`http://<gateway>/api/admin`
- **认证**：管理面仅认 `platform_admin` 身份——platform_admin JWT（与 `/api/user` 面同签发，快照角色覆盖 claims）或其**管理 key**（`Authorization: Bearer mk-...`，自签发；可达面 = owner 角色闭包）。凭证缺失/错误、或普通 `user` 角色 JWT → `401`（详见「鉴权与 created_by 约定」）。
- **Content-Type**：请求体与响应均为 `application/json`（`rotate-key` 等无请求体操作除外）。
- **错误格式**：非 2xx 响应体为 `{"error": "<消息>"}`。404 的消息含缺失资源 id（如 `service: not found: id=999 missing`），便于定位。
- **ID**：路径参数 `{id}` 为模板/账号/分组的整数 ID。
- **更新语义**：`PUT` 为**全量替换**——请求体中的字段整体覆盖，未提供的字段清零（仅提供部分字段的 `PUT` 会把缺失字段重置为空/零值）。批量 `batch-update` 为**部分更新**（只改 `fields` 中提供的字段）。
- **凭据类型只有一条兼容轴：上游面**（`credential.Type.SameUpstreamFace`）。四个面是 **`static-key`**（`api_key` / `responses-special` / `custom`）、**`codex backend`**（`codex-oauth` / `codex-pat`）、**`BPS`**（`bps`）与 **`SIWC platform`**（`siwc`）。四个写面——账号 `PATCH` 换模板、账号批量换模板、模板改 `credential_type`、`PUT /accounts/{id}/ext` 写凭据行——跨面一律 `400`（`ErrInvalidInput`，不是 `403`/`409`）；同一面内照旧放行（`codex-oauth ↔ codex-pat`、`api_key ↔ custom ↔ responses-special`，以及同类型自身）。**读面不变**：历史遗留的跨面 `account_ext` 行仍可读（模板不是 Responses provider 时按 ext 行自身类型投影），但任何写面都会拒绝——没有回填，也不需要清理存量。
- **列表响应**：templates / accounts / groups 三个旧端点统一返回 `{"total": <满足筛选的总数>, "rows": [...]}`，支持 `limit` / `offset` 分页、筛选参数与白名单 `sort` / `order` 排序（非法 `sort` / `order` → `400`）。兑换码与模型价格为**增强分页范式**（`page` / `page_size`，1-based），见对应章节。
- **金额单位（两个面，勿混）**：**明细/计数面恒为整数「单位」**（`1 USD = 1,000,000,000 单位`，即 **1 单位 = 1e-9 USD**；常量唯一在 `domain.MoneyUnitsPerUSD`）——`usage_logs` 的 `Cost` / `RawCost`、价格快照 `Price*Millis`（**token 侧**每 M token 单位；`PricePerCallMillis` 例外——**单位/单元**：search 每次 / 图片每张，**不除 1e6**）、key 的 `Quota` / `QuotaUsed`、`/routing/frontier` 的 `input_unit_cost`（单位/1M 输入侧 token）；这些字段在 API 边界**原样下发，不做换算**。**聚合/账户面恒为 USD float64**——`users.balance`、`temp_balances.amount_usd` / `total_usd`、兑换码 `value`、`/stats/*` 与 `/overview` 的 `Cost` / `cost_usd` / `raw_cost_usd`；这些字段由服务端按 `单位 ÷ 1e9` 换算后下发。同一含义在两面的类型与量纲不同（如 `usage_logs.Cost` 是整数单位 int64，`/stats/trend` 的 `Cost` 是 USD float64），客户端不得跨面直接比较或相加。
- **历史命名**：列名/字段名里的 `*_millis` / `*_milli` / `credit_milli` 与旧文档的「毫分」措辞，一律**按新单位（1e-9 USD）解读**——列名不改，改列名是另一件事。⚠ 单位变更（1e-5 → 1e-9 USD，spec `money-unit-scale`）由迁移 `0016_money_unit_scale` 一次性把每个金额列 ×10000 完成，**必须先停机滚升**（`replicas=0` → 等心跳过期 → `helm upgrade` → 恢复；preflight 会拒绝有心跳实例时的升级）。

## 枚举值

| 枚举 | 取值 |
|---|---|
| `format`（请求格式） | `openai-chat` / `openai-responses` / `openai-responses-ws` / `openai-images` / `openai-search` / `anthropic` |
| `failure_source`（账号失效来源） | `rule`（规则 `fail_account` 判死）/ `sdk`（凭据 fatal 判死）/ `ineligible`（账号不满足资格：订阅共享等计划约束，`subscription_sharing_user_not_eligible`，403，账号级终止；重登不会恢复，恢复路径是换号 / 调计划 / 人工 `/recover`）；`recover` 清除 |
| 运行时健康（RuntimeHealth，非持久字段） | `READY` / `RETRY_AFTER` / `OPEN` / `PROBING`（探针单 permit）；终态 `FAILED`/`DISABLED` 来自账号生命周期，非健康机状态 |
| `error_type`（日志） | `none` / `429` / `4xx` / `5xx` / `network` / `timeout` / `auth` / `no_account` / `abort` / `billing`（计费拒绝 402） |
| `type`（兑换码） | `balance`（充值余额，面值 USD）/ `concurrency`（加并发数，面值整数）/ `temp_balance`（临时余额，面值 USD，兑换后资源到期） |
| `status`（兑换码） | `active` / `disabled`（不可编辑，仅可失效） |
| `source`（模型价格） | `litellm`（官方价格表拉取）/ `manual`（管理端手动设价，优先级最高） |

---

## 模板 Templates

模板定义上游厂商：base_url、支持的请求格式集合、可服务模型集合、格式级模型覆盖与模型映射。

> **破坏性变更**：`default_format` 已移除（由必填的 `supported_formats` 数组取代），`model_formats` 已移除（由反转为按格式组织的 `format_models` 取代）。`model_mapping` 已由 `map[string]string` 破坏性替换为 `map[string]{mapped_model, mode}`（见下方模型映射合同）。旧数据未迁移，使用旧字段的客户端需按下方新结构调整；本次为破坏性变更，升级需全新部署，无迁移路径。

### 创建模板

`POST /api/admin/templates`

请求体：

```json
{
  "name": "openai-main",
  "base_url": "https://api.openai.com",
  "supported_formats": ["openai-chat", "openai-responses"],
  "models": ["gpt-4o", "gpt-4o-mini"],
  "format_models": { "openai-responses": ["gpt-4o-mini"] },
  "model_mapping": {
    "gpt-4o": { "mapped_model": "gpt-4o-2024-11-20", "mode": "explicit" },
    "gpt-4o-mini-cheap": { "mapped_model": "gpt-4o-mini", "mode": "implicit" }
  }
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `name` | string | ✅ | 模板名 |
| `base_url` | string | ✅* | 上游地址（可带协议前缀，如 `/zen`；**不要以 `/v1` 结尾**——`/v1` 由网关按格式追加：openai 系拼 `/v1/...`，anthropic SDK 自带 `v1` 前缀；以 `/v1` 结尾会被拒（`400`）；`codex-oauth`/`codex-pat`/`siwc` 模板该字段须为空（SDK 默认端点，非空 → `400`），`api_key`/`responses-special` 为可选覆盖） |
| `supported_formats` | string[] | ✅ | 支持的请求格式枚举数组（至少 1 项，项枚举见上；重复/非法枚举返回 `400`） |
| `models` | string[] | 否 | 可服务模型名集合 |
| `format_models` | object | 否 | 格式级模型覆盖：`{格式: [模型名]}`，key 必须是 `supported_formats` 子集、模型必须是 `models` 子集（否则 `400`）；未配置的格式 = 全部 `models` |
| `model_mapping` | object | 否 | 模型映射：`{客户端模型别名: {mapped_model, mode}}`；每条为严格对象 `required: [mapped_model, mode]` 且 `additionalProperties: false`，`mode` 仅 `explicit`/`implicit`，缺失/null/空/未知/旧字符串一律 `400`，无默认值；别名与 `mapped_model` 大小写敏感，拒绝空/纯空白及首尾空白，UI 提交前 trim 并按 trim 后去重校验；恒等映射（`alias == mapped_model`）合法且保留其 `mode`） |

响应 `200`：创建后的模板对象（字段为大写，见下方模板对象结构）。

### 模板对象结构（响应）

```json
{
  "ID": 1,
  "Name": "openai-main",
  "BaseURL": "https://api.openai.com",
  "SupportedFormats": ["openai-chat", "openai-responses"],
  "Models": ["gpt-4o", "gpt-4o-mini"],
  "FormatModels": { "openai-responses": ["gpt-4o-mini"] },
  "ModelMapping": {
    "gpt-4o": { "mapped_model": "gpt-4o-2024-11-20", "mode": "explicit" },
    "gpt-4o-mini-cheap": { "mapped_model": "gpt-4o-mini", "mode": "implicit" }
  },
  "CreatedAt": "2026-08-06T10:00:00Z",
  "UpdatedAt": "2026-08-06T10:00:00Z"
}
```

> 注意：响应字段为 **Go 默认大写命名**（`ID` / `Name` / `BaseURL`…），请求字段为 snake_case。服务创建或更新后的有效空 `ModelMapping` 始终按规范序列化为 `{}`，不会以 `null` 返回。创建和全量 PUT 省略 `model_mapping` 时归一化为 `{}`；显式发送 `model_mapping: null` 返回 `400`。批量更新中省略 `model_mapping` 保留原值，发送 `{}` 清空映射，显式 `null` 返回 `400`。`ModelMapping` 元素为 `{mapped_model, mode}` 严格对象。

### 模板列表

`GET /api/admin/templates`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `limit` | int | 20 | 每页行数（≤0 视为 20） |
| `offset` | int | 0 | 分页偏移（<0 视为 0） |
| `sort` | string | `id` | 白名单：`id` / `name` / `base_url` / `created_at` / `updated_at`；非法值 → `400` |
| `order` | string | `desc` | `asc` / `desc`；其他值 → `400` |
| `name` | string | — | 名称模糊匹配（不区分大小写） |

响应 `200`：

```json
{
  "total": 2,
  "rows": [
    { "ID": 1, "Name": "openai-main", "BaseURL": "https://api.openai.com", "...": "模板对象字段" }
  ]
}
```

### 模板批量操作

`POST /api/admin/templates/batch-delete`

请求体：`{"ids": [1, 2, 3]}`（1–100 条，重复 id 自动去重）。

| 响应 | 说明 |
|---|---|
| `200` | `{"deleted": 3}`（按去重后的条数计）；事务全成或全败 |
| `400` | `ids` 为空或超过 100 条；`fields` 为空（batch-update） |
| `404` | 任一 id 不存在：`{"error": "...id=999 missing..."}`（全败，不部分删除） |

`POST /api/admin/templates/batch-update`

请求体：`{"ids": [1, 2], "fields": {"name": "renamed"}}`。

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `name` | string | 否 | 模板名（非空） |
| `base_url` | string | 否 | 上游地址（可带协议前缀，如 `/zen`，**不要以 `/v1` 结尾**）；`codex-oauth`/`codex-pat`/`siwc` 模板该字段须为空（SDK 默认，非空 → `400`），`api_key`/`responses-special` 为可选覆盖（留空保持不变） |
| `supported_formats` | string[] | 否 | 支持的请求格式枚举数组（至少 1 项，枚举见上；重复/非法枚举 → `400`） |
| `models` | string[] | 否 | 可服务模型集合 |
| `format_models` | object | 否 | 格式级模型覆盖：`{格式: [模型名]}`，key 必须是 `supported_formats` 子集（同批提供时校验）、模型必须是 `models` 子集 |
| `model_mapping` | object | 否 | 模型映射：省略 = 保留不变；显式 `null` → `400`；提供对象 = 全量替换，`{}` = 清空（见批次三态）；每条同创建约束（`mapped_model`+`mode` 必填，`additionalProperties: false`，无默认值） |

`fields` 必须至少提供一字段；`ids` 中任一 id 不存在 → `404`（事务全败）。成功 `200`：`{"updated": 2}`。

### 模型映射 Model Mapping（破坏性合同）

`model_mapping` 是模板的唯一模型映射事实源，类型为 `map[string]ModelMappingEntry`，其中 `ModelMappingEntry = {mapped_model: string, mode: explicit|implicit}`。无第二列/伴生映射，无旧 `map[string]string` 兼容解析，无默认值，无迁移。

**严格对象契约：**
- 每个条目 `required: [mapped_model, mode]` 且 `additionalProperties: false`；缺失/`null`/空字符串/未知 `mode`/旧字符串形态一律 `400`。
- `mapped_model` 与别名（key）大小写敏感；拒绝空、纯空白、首尾空白（服务层校验；UI 在提交前 trim 并按 trim 后结果拒绝重复别名）。
- 恒等映射（`alias == mapped_model`）合法，保留其显式声明的 `mode`。
- 持久化 JSON 严格解码：非法枚举、畸形对象、旧字符串、`null` 均返回仓库加载错误，不回退为 `explicit`；初始加载失败则无可用快照（fail-closed），运行时重载保留上一有效不可变快照并通过快照观测上报错误。
- 空映射规范值恒为 `{}`；`PUT`/`POST` 省略等价 `{}`, `PUT` 全量替换；批次三态见下。

**批次三态（`POST /api/admin/templates/batch-update`）：**
- `fields` 未提供 `model_mapping`（省略）→ 保留不变（不触及已有映射）；显式 `null` → `400`；
- `fields.model_mapping` 提供对象 → 全量替换为该对象所列条目；
- `fields.model_mapping: {}`（零条）→ 清空映射；
- 无按行合并（no per-row merge）。

**运行时身份矩阵：**

| 场景 | 上游请求模型 | `UsageLog.Model` | `UsageLog.MappedModel` | 计价/预检模型 | 客户端响应模型 |
|---|---|---|---|---|---|
| 无映射 | request | request | 空 | request | 透传不变 |
| explicit，目标不同 | target | request | target | target | 透传不变 |
| explicit，恒等目标 | request | request | 空 | request | 透传不变 |
| implicit，目标不同 | target | request | request（即客户端模型） | request | 已识别路径重写为 request |
| implicit，恒等目标 | request | request | request | request | 已识别路径重写为 request |

- `Selection.Model` 保持上游目标与规则/熔断身份；调度器仅一次 map 查找返回 `target+mode`，并导出 `UsageMappedModel`（精确写入 `UsageLog.MappedModel`）与 `ResponseModel`（仅 implicit 时为客户端请求模型，否则空），计价预检取 `UsageMappedModel` 非空即用之，否则取 `Selection.Model`。
- 终局日志/计费以当次选中的 `Selection` 直接为准（成功、已接受流中止、客户端 499、上游 4xx、价格预检拒绝、耗尽熔断取 `lastSel`；本地预选拒绝前无选中则空）。`Search` 全路径不受 `UsageMappedModel`/`ResponseModel` 影响，沿用 `MappedModel = mappedFor(reqModel, sel.Model)` 既有行为。

**可识别响应路径（仅重写已存在的字符串值，不创建缺失字段）：**
- `model`（OpenAI Chat/Responses 等顶层）
- `response.model`（Responses 结构）
- `message.model`（Anthropic `message` 结构）
- 每条 payload 中同时出现的多路径全部重写；`null`/数字/对象/数组/畸形 JSON/无关嵌套 `model`/`[DONE]`/注释/不透明字节一律不触及；HTTP 非 2xx 错误体不重写。

**流式语义（无全流缓冲，逐帧改写）：**
- REST 成功 = 上游返回 2xx 前的成功响应；SSE 成功 = 上游返回 `200` 后逐帧可识别数据帧实时改写，后续流中止不回滚已发出帧；WS 成功 = 上游接受首帧后逐帧可识别上游文本帧实时改写，二进制/不透明帧不改。
- **SSE 顺序**：`sserelay` 调用方配置 `Mapper` 时逐帧先经 `Mapper`（协议转换 + implicit 模型改写），随后在**写出前 seam** `OnEvent` 以**原始未修改事件**回调（TTFT/usage/图像计数/轮次钩子与续接入队统一在此采样，drop 帧也回调；取代旧 post-write `Observer`），再写出（drop 帧不写）。五路 caller、协议转换与 codex responses 走同一 seam。已改变的 SSE 负载保留全部非 `data:` 行（`event`/`id`/`retry`/注释及顺序），仅替换逻辑 `data`，仅在真实 implicit 改写时才可能将多 `data:` 行归一为一行。
- **已提交流中止的错误帧**：客户端已收到 `200`/帧后上游读取失败，网关补写客户端协议 SSE `error` 帧——OpenAI（Chat/Responses/Images）为顶层 `error` 键（`type: server_error`），Anthropic 为 `event: error` + `type:error` 信封（内层 `api_error`）；openai-go 共享 `ssestream` 以顶层 `error` 键判流失败。取消 / 写侧不可用（写失败）不补写。
- **WS 顺序**：上游→客户端文本帧在 `frameHook`/fatal 鉴权与用量/图片嗅探（原始字节）之后、客户端写出之前重写；显式/未映射路径不安装 mapper，不做响应扫描。
- **转换顺序**：原始上游观测 → `ConvertResponse`/`StreamMapper` 协议转换 → 最终面向客户端输出的 implicit 重写 → 客户端写出。转换流式 `StreamMapper.Map` 可能返回零/一/多完整 SSE 帧，helper 遍历整个返回切片逐帧重写，保留帧边界/顺序/元数据与 `[DONE]` 语义。
- 共享 helper 在 `override` 为空、无已识别字符串路径或全部值已相等时返回原切片；已改变 SSE 帧才重建。

**排除项（保持现有字节/行为不变）：**
- 标准 Images：JSON 请求按目标改写，multipart 保持字节一致的请求体/表单模型例外（不重建 multipart）；标准/Codex Images 响应不凭空新增 `model` 字段，无可识别模型字段则字节不变；计费仍按既有 Images 路径。
- Search：完全不透明透传（客户端请求字节直达上游，响应字节直回，固定 `codex-search` 计费与既有 `MappedModel` 日志行为），不使用 `UsageMappedModel`/`ResponseModel`。
- `/v1/models`、映射键路由别名、硬白名单成员、目标准入、调度器分层与规则语义保持不变；错误负载不重写。

> **说明**：本映射合同为破坏性变更，无兼容/迁移/旧形态/默认值/双写/清理 shim；升级需全新部署（新库），旧库残留 `model_mapping` 字符串值在加载时直接报错。

### 模板其他端点

| 方法/路径 | 说明 | 响应 |
|---|---|---|
| `GET /api/admin/templates/{id}` | 单个模板 | `200`：模板对象；`404` 不存在 |
| `PUT /api/admin/templates/{id}` | 全量更新（字段同创建） | `200`：更新后模板对象 |
| `DELETE /api/admin/templates/{id}` | 删除 | `200`：`{"deleted": true}`；`404` 资源不存在（消息含缺失 id）；仍被账号引用时返回 `500`（DB 外键约束） |
| `GET /api/admin/templates/{id}/ext` | 读取模板类型化扩展（编辑回显；生态三类型与 `custom` 模板有 ext 行） | `200`：ext 配置；`404` 无 ext 行 |
| `PUT /api/admin/templates/{id}/ext` | 幂等写入模板类型化扩展（Create/Update 合一；**全列替换**：缺省字段即 NULL 清空） | `200`：写入后的 ext 配置 |

> `PUT /api/admin/templates/{id}` 改 `credential_type` 时，新旧类型必须**同一个上游面**（`static-key` / `codex backend` / `BPS` / `SIWC platform`）——跨面（如 `api_key → codex-oauth`、`codex-oauth → siwc`、`bps → siwc`）→ `400`，模板行保持原值（不会留下与模板矛盾的 `account_ext` 行）。该面返回固定哨兵 `{"error":"service: invalid input"}`，客户端按状态码分支。同面改型（如 `api_key → custom`、`codex-oauth → codex-pat`）照旧允许；`credential_type` 没变时不进入判定。

> `custom` 模板的 `upstream_paths` 是逐格式可选覆盖：键 ∈ `openai-chat` / `openai-responses` / `openai-responses-ws` / `anthropic` / `openai-search` / `openai-images.generations` / `openai-images.edits`，值为该格式的上游路径（可带 query），**留空的键回落该格式默认端点**。
> 注意 `PUT` 是全列替换：只想改 `strip_image_tools` 时，必须把 `GET` 到的 `upstream_paths` 原样带回，否则路径会被一并清空并导致全部端点回落厂商默认。
> 校验：路径先 trim、剥至多一个前导 `/`、限长 1..1024，再过白名单（拒 `\`、`;`、`#`、`@`、空格、控制字符、空段、`.`/`..` 段）；归一后的值落库，避免出现 `/v1/v1/...`。
> 键必须属于上面 7 个之一。**键与 `supported_formats` 不联动**：收窄格式不会删除已存的键，它们成为死配置（对应格式不再被路由），重新放宽后自动生效，也不会让保存失败——控制台保存时原样带回这些键。

> 模板变更（含 base_url / supported_formats / format_models / model_mapping / upstream_paths / request_patch）通过 invalidate 回调即时生效于调度器快照（无需重启）。非流请求由网关自己直发上游、不再经厂商 SDK 客户端；流式与 WS 仍走客户端工厂，同样随 invalidate 重建。

### 上游模型目录（模板模型字段的候选来源）

控制台编辑模板的 `model` / `format_models` 时需要候选模型名。这里提供两条**只读**拉取路径，都请求上游的 `{base_url}/v1/models`（OpenAI 形状）并返回去重升序的模型名：

| 方法/路径 | 说明 | 响应 |
|---|---|---|
| `POST /api/admin/templates/{id}/upstream-models` | 用该模板下**已保存的账号密钥**拉取（无需在控制台输入 key） | `200`：`{models, endpoint, count, truncated}`；`400` 凭据类型不走静态密钥 / 生效 base_url 为空 / 没有已保存密钥的账号 / 账号出口绑定不可用；`404` 模板不存在；`429` 并发闸满；`500` 能力未装配（`ModelLister` 未注入）或内部装配错误 |
| `POST /api/admin/templates/upstream-models` | 预览：用现填的 `{base_url, api_key}` 拉取（不落库，key 只在本次请求内存在） | `200`：同上；`400` 输入非法；`429` 并发闸满；`500` 能力未装配（`ModelLister` 未注入）或内部装配错误 |

判定与边界：

- **地址**：`{base_url}` 取「模板 → 账号覆盖」的生效值（与数据面同一优先级实现），剥尾斜杠后拼 `/v1/models`；路径不得以 `/v1` 结尾（防 `/v1/v1/...`），完整 URL 上限 2048 字节。
- **账号选择**（已存路径）：只在该模板下**启用**账号里找，按 id 升序取**第一个有密钥**的；找不到即 `400`。选中账号若绑定了出口，则必须可用（绑定行缺失/禁用 ⇒ `400`，不回落直连）。
- **凭据类型**：只有走静态密钥的类型（`api_key` / `responses-special` / `custom`）可用；`codex-pat` / `codex-oauth` / `siwc` / BPS 没有「可透传的 Bearer key」，返回 `400`。
- **出站**：与单账号探测**同一份**守卫——origin 锁定、不跟随重定向、响应体上限 2 MiB；失败统一 `502`，文案只有固定前缀 + 上游状态码/本地原因（`response body too large` / `response is not valid JSON` / `response is not a model list`），**不含**上游响应体、URL 或密钥。并发闸 2 执行 + 8 等待，与探测闸**容量独立**（管理面拉目录不挤占人工探测），满则 `429`。
- **路径固定**：目录端点恒为 `{base_url}/v1/models`，**不受** custom 模板的 `upstream_paths` 影响（那张表是逐格式的**推理**出站路径，模型目录没有请求格式）；也不下发模板 `request_patch`（同上，patch 是按格式选择的推理出站声明）——custom 模板若确实要求该 GET 带 patch 头，上游会返回 4xx，本端点以 `502` 显式失败而不是静默降级。
- **边界**：不落库、不改账号状态、不计费、不进规则/调度；上游返回的模型名上限 2000 条（超出置 `truncated=true`）。**空目录是成功**：上游回 `{"data":[]}` ⇒ `200` + `models: []`，控制台在对话框里显示「该上游没有返回任何模型」（成功态空提示，不是错误态）。`502` 的 `response is not a model list` 只管**形状不对**——`data` 缺失、`data` 不是数组或为 `null`、顶层不是对象或为 `null`、`data` 元素本身不是 JSON 对象、元素 `id` 不是字符串、`data` 非空却一条可用 id 都解不出。空目录（`{"data":[]}`）不属于这一面。

示例（预览；key 只用于本次出站，不落库也不回显）：

```bash
curl -sS -X POST "$C3API/api/admin/templates/upstream-models" \
  -H 'Authorization: Bearer <admin key>' -H 'Content-Type: application/json' \
  -d '{"base_url":"https://api.openai.com","api_key":"sk-xxx"}'
# => {"models":["gpt-4o","gpt-4o-mini"],"endpoint":"https://api.openai.com/v1/models","count":2,"truncated":false}
```

### 出站请求修饰器 request_patch（custom 专用）

`template_exts.request_patch` 是 `custom` 模板的**出站请求修饰器**：在网关把请求构造完成、真正出网之前的最后一步，按模板配置覆盖/新增/删除 HTTP 头，并对 JSON 请求体执行 path 级 `set` / `delete`。HTTP 六个出站面（含协议转换车道、images、search）、Responses WS（握手头 + `response.create` 帧体）与单账号探测（probe）共用同一领域对象、同一执行器与同一套语义；与 `upstream_paths` 一样，只在 `credential_type=custom` 时生效；codex / BPS 的 SDK 车道不消费（无 custom 配置）。三条出站面（HTTP / WS / probe）对同一份配置产生**同一 wire 语义**；探测结论（分类/预览/回显）仍由上游响应决定，patch 只改出站头/体，残余失败也不改变探测结论。

**配置形状（PUT body 的 `request_patch` 字段；GET 原样回显）：**

```json
{
  "headers": {
    "User-Agent": "vibe-code/1.0",
    "x-call-source": "vibe_code",
    "Authorization": "Bearer {api_key}"
  },
  "formats": {
    "openai-responses": {
      "headers": { "OpenAI-Beta": "responses=v2" },
      "set": { "metadata.call_source": "vibe_code", "max_output_tokens": 4096 },
      "delete": [ "metadata.client_field" ]
    },
    "anthropic": { "set": { "metadata.user_id": "vibe_code" } }
  }
}
```

| 字段 | 语义 |
|---|---|
| `headers` | 全局层头：键为 HTTP 头名；值非空 = Set（覆盖网关默认与客户端同名头），值 `""` = Del（删除该头） |
| `formats` | 格式层：键 ∈ 八键（与 `upstream_paths` 同一词汇）`openai-chat` / `openai-responses` / `openai-responses-ws` / `anthropic` / `openai-search` / `openai-images.generations` / `openai-images.edits` / `gemini`；未知键 400 |
| `formats.<key>.headers` | 格式层头：逐键覆盖全局层；值 `""` = Del（可覆盖全局层的 Set） |
| `formats.<key>.set` | gjson path → 任意 JSON 值（如 `metadata.call_source`、`input.0.content`、`tools.-1`） |
| `formats.<key>.delete` | gjson path 列表；解析期去重、执行期按 path 排序 |

**语义要点**

- 两层头：全局层 → 格式层逐键覆盖；同一层内归一后同名（`X-A` / `x-a`）是歧义配置 ⇒ 400；跨层同名不是歧义（格式层覆盖全局层）。
- 头名先按 `http.CanonicalHeaderKey` 归一（保存期存规范形，重启后的所有比较也按规范形）；值卫生由 `pkg/headervalid.ValidHeaderValue`（全仓单源）判定：TAB 放行，CR/LF/NUL/DEL 等其他控制字节 400。
- **Host 是特例**：只改 Host 请求头（HTTP 写 `req.Host`，WS 写握手 `DialOptions.Host`），不改 TLS SNI、连接目标与证书校验——上游可据此路由到另一虚拟主机，属配置面责任；空值 = 回落 URL.Host。
- **`{api_key}` 占位符**：仅 header 值支持（全局层与格式层均可、可多次），出网前用当次 attempt 的账号上游 key 原值替换；配置只存占位符，**GET 原样回显占位符**（不替换/不掩码）；body 值不做替换（字面量）。其他 `{...}` 原样保留，没有转义机制。
- body：只对 JSON 对象/数组生效；执行顺序 `delete`（路径排序）→ `set`（路径排序），同一 path 同时出现时 `set` 胜；非 JSON body（如 images edits 的 multipart）结构性跳过、不改写、不告警；JSON 但 sjson 残余失败（保存期已拦，只可能是手工改库的脏值）时原 body 裸透传、请求不中止，并在**日志面**产生固定文案限频 WARN（按 template_id+format 1min，HTTP/WS/probe 三面共用同一份实现与同一张限频表，不打印 path/value/body）。该告警**不经管理面暴露**：ext GET 不返回、无告警查询端点/字段；修复方式是用 PUT 写回正确配置或直接清理脏值。
- **`Accept-Encoding` 是出站响应编码不变量**：任一层非空值保存期 400（空值/Del 允许），运行期读到脏库值也会跳过。它决定上游响应体编码——放行会让 SSE 中继/usage 抽取/响应转换拿到压缩字节，表现为静默漏计费或 500（与 `relayDeny` 剔除入站 `Accept-Encoding` 是两条独立边界，见根 `AGENTS.md`）。
- 不设只读/禁改路径，也不设数量/长度/深度上限（除 admin API 既有 1 MiB 请求体上限）：`model` / `stream` / `tools` / `Authorization` 等都可被改写，后果由操作员承担（见「安全声明」）。

**保存期校验与归一（非法 ⇒ 400）**

- wire 合法性由 `domain.ParseRequestPatch` 唯一入口校验；service 只补 custom-only 策略面：非 `custom` 模板提交非空 `request_patch` ⇒ 400，且先于既有 409 出站传输降级门（与 `upstream_paths` 同一位置）。
- 空层归一 nil：`headers` 空 / `formats` 空 / 单个 format patch 全空 ⇒ 删层；全空 ⇒ `null`（落库 NULL）。header 值为 JSON `null` 与 `""` 同义 = Del。
- path 文法（保存期校验，不靠空文档试跑）：点分键 + 数组下标（可负）+ `\` 逐字节转义 + 可选首字符 `:` force-string-key；拒绝空 path、空段、悬垂转义、控制字节与 `|` `#` `@` `*` `?` `[` `]`（gjson 通配/过滤器/表达式）。**需要字面方括号键时用反斜杠转义**（如 `a\[b\]`）；未转义的 `[` / `]` 一律 400（sjson 会把它们当字面键，属静默语义歧义）。
- `set` 值必须是合法 JSON，保存期做深归一（数字字面量逐字保留，嵌套对象键序/空白收敛），大整数不经 `float64`。**PUT 是全列替换**：`request_patch` 缺省或 `null` = 清空（与 `upstream_paths` 同语义），只想改其它 ext 字段时必须把 GET 到的值原样带回。
- **jsonb 数字规范化**：指数写法落库再回显会展开成十进制（`1e18` → `1000000000000000000`，语义/精度不变）；`>2^53` 的整数字面量（如 `9007199254740993`）逐字保留。需要逐字精确的数值请直接走管理 API。
- 读路径遇到存量脏值（手工改库导致 wire 语义非法）视为未配置：GET 正常返回、不 500、不半应用。

**安全声明**

- **这不是密钥保险箱**：值可为密钥（如 `Authorization: Bearer {api_key}`，或直接写明文 key），GET 原样回显、不做掩码；唯一保护是「仅管理面可见」——`/api/admin/*` 需要 platform_admin，`supplier` 不可达。未来若开放 supplier 自管模板，必须补独立敏感写权限。
- `{api_key}` 只在内存中展开，**永不写日志 / `err_logs` / `usage_logs`、永不回显**；上游在错误报文里回显的账号 key 会在日志落库前被精确替换为 `[redacted]`；返回客户端的 4xx 原文面沿用既有 `transmit` 语义（与今天 `Authorization` 同类暴露，不因本功能扩大）。
- **web 编辑器限制**：浏览器把 JSON 读成 JS number，`>2^53` 的整数在打开编辑器时已被四舍五入；web 对这类值**阻止保存**并提示改用管理 API（admin API 端点级 `UseNumber`，逐字精确）。指数写法在浏览器里的展示以 jsonb 读回值为准。
- 与 `upstream_paths` 的关系：两者同属 `custom` 门（快照里 `Template.Upstream` 指针一次构造，Paths 与 Patch 同源）。模板类型从 `custom` 改成别的类型后，残留 ext 行的路径与修饰**整体失效**（不会静默作用于 api_key / responses-special 等模板）；改回 `custom` 后重新生效。

> 生效链路与 `upstream_paths` 相同：PUT ext 后重建调度快照（`request_patch` 进 planKey ⇒ 新计划叶子），多实例经 NOTIFY 收敛；数据面只读快照里的不可变配置，热路径不重新解析配置。

---

## 账号 Accounts

账号绑定模板并持有上游 API key，是调度的基本单元。**选号顺序不由手工权重决定**——后台 RoutingCompiler 依据持久质量统计、采购成本倍率、缓存域与运行时健康编译不可变路由计划（观测面与缓存亲和语义见「路由观测 Routing」）；账号面只提供三类事实：生命周期（`enabled` / `failed_at` / `failure_source` / `lifecycle_revision`）、采购成本（`upstream_cost_multiplier`）与缓存域（`cache_domain`）。

### 创建账号

`POST /api/admin/accounts`

```json
{
  "name": "a1",
  "template_id": 1,
  "upstream_key": "sk-xxx",
  "cache_domain": "dc-a.example",
  "max_concurrency": 8
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `name` | string | ✅ | 账号名 |
| `template_id` | int | ✅ | 所属模板 ID |
| `base_url` | string | 否 | 账号级覆盖（可带协议前缀，如 `/zen`，不要以 `/v1` 结尾，留空继承模板）；`codex-oauth`/`codex-pat`/`siwc` 关联模板须为空（SDK 默认，非空 → `400`），`api_key`/`responses-special` 为可选覆盖 |
| `upstream_key` | string | ✅* | 上游 API key（`codex-oauth`/`codex-pat`/`siwc` 关联模板可为空，凭据走 `account_ext`；`api_key`/`responses-special` 必填） |
| `cache_domain` | string / null | 否 | 共享缓存域（软亲和一致性哈希的域标识，请求侧显式亲和键语义见「路由观测 Routing」；合法域名形态 ≤253，非法 → `400`）；创建缺省/`null` = 账号私有域；后续更新走 `PATCH /accounts/{id}`（fenced），`null` = 清空回私有域、缺席 = 不变、空串 → `400` |
| `max_concurrency` | int | 否 | 账号并发上限；创建时缺省取服务端配置 `scheduler.default_max_concurrency`（显式提供则用之）。写入期**不做静默钳制**——`0` 会让该账号恒不可被选中，属误配置 |
| `group_ids` | int[] / null | 否 | 所属分组；缺省/`null`/`[]` = 不归组（不归组的账号不进任何组路由，但账号本身可被直接管理） |
| `enabled` | bool | 否 | 管理端启停；创建缺省 `true`，**显式 `false` 生效**（创建即为禁用态） |
| `upstream_cost_multiplier` | number / null | 否 | 采购成本倍率；创建缺省 ×1（存储 `10000` bp），**显式 `0` 生效**（创建即为免费账号，不被缺省 ×1 吞掉）。正常值 `1` = ×1、`0` = 免费、上限 `10` = ×10；边界换算 basis points（存储 `25000` ↔ 显示 `2.5`），越界 → `400`；**非零值最小 `0.0001`（1bp）**：`0 < v < 0.0001` 无法用 basis point 表示 ⇒ `400`（不静默舍成 0 = 免费）。与租户/组计费倍率（`price_multiplier`）完全独立，永不互串 |
| `proxy_id` | int / null | 否 | 出口代理绑定（spec-proxy-pool §3.6）。创建缺省/`0` = 直连；`>0` = 绑定该代理；`<0` → `400`。绑定谓词与 `PATCH` 同源：平台代理仅管理员可分配、私池代理只能承载其主的账号，越界（含不可见）→ `404`。**创建时就该用它**——先建后补绑会让账号的头几个请求走直连 |

创建体是**同一个字段模型** `AccountConfigPatch` 加上必需性投影（`required[name, template_id]`），故上表与 `PATCH /accounts/{id}` 的字段逐一对应；三态规则（可空标量 `null` = 清空、缺席 = 不变、不可空标量 `null` 或可空标量 `""` → `400`）对创建与 `PATCH` 一致。

响应 `200`：账号对象（含嵌套 `Template`）。

### 账号对象结构（响应）

```json
{
  "ID": 1,
  "Name": "a1",
  "TemplateID": 1,
  "Template": { "...": "嵌套模板对象" },
  "UpstreamKey": "sk-xxx",
  "MaxConcurrency": 8,
  "Enabled": true,
  "FailedAt": null,
  "FailureSource": null,
  "LastError": null,
  "LifecycleRevision": 1,
  "UpstreamCostMultiplier": 1.0,
  "CacheDomain": "dc-a.example",
  "LastUsedAt": null,
  "CreatedAt": "2026-08-06T10:00:00Z",
  "UpdatedAt": "2026-08-06T10:00:00Z"
}
```

### 生命周期模型（两轴正交）

| 轴 | 字段 | 语义 |
|---|---|---|
| 启用轴 | `enabled` | 管理端启停（`PATCH /accounts/{id}`，fenced）。禁用 = 不参与选号；**enable 不清失效字段** |
| 失效轴 | `failed_at` + `failure_source`（`rule`/`sdk`/`ineligible`）+ `last_error` | 运行时终态判死（规则 `fail_account` 命中 / SDK 凭据 fatal / 账号不满足资格：订阅共享等计划约束，`subscription_sharing_user_not_eligible`，403，账号级终止）；恢复唯一入口 `POST /accounts/{id}/recover`。**运行时冷却（`health.state = open/retry_after`）也可经同一端点强制清除**——该操作不向上游发起探测 |

- 两轴独立：重新启用不清失效，清除失效不覆盖管理禁用。`failed_at != null` 或 `enabled = false` 时不能派发。路由计划的 Primary、Explore、Degraded 只表示已编译的候选车道，不代表当前可以预留。Explore 也可接收真实请求；实际派发还要通过发布、健康、额度、并发等检查。
- 两个代际分开：`lifecycle_revision`（C，客户端 CAS 令牌）**每次写入** +1；`identity_revision`（K，身份代际）仅在管理面**身份类写入**真的改变取值时 +1。`/recover` 要求 `expected_revision`（即 C），过期 → `409`（重读账号后重试）；PATCH 的 `If-Match` 可选，陈旧 → `412`。SDK 内部 OAuth 自动轮转两个代际都不动——既不失效在途计划，也不失效在途 continuation/fatal fence。
- 瞬时健康（429 节流 / 短时摘除）**不落账号行**——RuntimeHealth（Redis/本地）态，随代际过期。
- **探测目标集 = 服务域 ∩ 规则选择器**：`enabled = false`、`deleted_at != null`（软删）或 `failed_at != null`（运行时判死）的账号**不进入周期探测**，也不计入 `target_summary` 的命中数——显式在 `targets` 里点名它们时，id 会出现在 `unmatched` 里（仍不区分「不存在 / 他人 / 已删 / 已判死」）。`POST /accounts/{id}/recover` 清掉 `failed_at` 后仍启用且符合选择器的账号重新进入目标集：判死是状态，不是删除。该谓词在 repository 里只有一处实现（`probeBaseAccountPredicate`），周期探测与选择器摘要同源渲染。
- **恢复存活账号**：先解决实际原因。凭据失效时先换凭据（OAuth/PAT 走导入或 `PUT /accounts/{id}/ext`，SIWC 走两段式登录，BPS 走设备码登录），再按最新版本调用 `/recover`。SIWC 的 `client_id` 与刷新材料必须同源，不要单独改写 OAuth 列。计划资格不足时应先核实上游资格；重新登录不会修复资格或重置上游额度。人工恢复不写 `PROBING`，不主动探测上游，也不保证立即可选。

### fenced 写端点

| 方法/路径 | 请求体 | 语义 |
|---|---|---|
| `PATCH /api/admin/accounts/{id}` | `AccountConfigPatch`（+ 可选 `If-Match: <C>`） | 账号配置的**唯一**写面：一次调用原子更新 `name` / `template_id` / `base_url` / `upstream_key` / `max_concurrency` / `group_ids` / `enabled` / `cache_domain` / `upstream_cost_multiplier`。三态：可空标量 `null` = 清空、缺席 = 不变、不可空标量 `null` 或可空标量 `""` → `400`；`group_ids: []` = 清空、`group_ids: null` = 不变。`If-Match` 陈旧 → `412`、语法非法（`W/` / 多值 / `*` / 非整数）→ `400`、缺席 = 无条件生效 |
| `POST /api/admin/accounts/{id}/recover` | `{expected_revision}` | 运行时恢复唯一入口（失效 + 冷却共用）：清 `failed_at`/`failure_source`/`last_error` + C +1（K 不变）→ 显式释放 latch + 按账号**尽力**清健康记录（Redis 失败只记日志，不影响 200）→ 通知刷新。**不切 `enabled`** |

成功均 `200` 回显新代际账号对象。已删、不存在或越域 → `404`；存活账号的版本冲突按上表区分。

> `template_id` 换模板受**上游面**约束（判据见「通用约定」）：新旧模板的 `credential_type` 必须同一个面（`static-key` / `codex backend` / `BPS` / `SIWC platform`），跨面 → `400`（`ErrInvalidInput`，不是 `403`/`409`），文案逐字为 `service: invalid input: cannot switch an account across upstream faces (static-key / codex backend / BPS / SIWC platform)`。拒绝是原子的：账号仍挂在旧模板上，同一补丁里的 `base_url` / `upstream_key` 等字段一个都不写。同面内照旧放行（`codex-oauth ↔ codex-pat`、`api_key ↔ custom ↔ responses-special`，以及同类型模板之间搬账号）。只判**换模板**——`template_id` 缺席、或指向当前模板时不进入判定。

### 账号列表（含运行时视图）

`GET /api/admin/accounts`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `limit` | int | 20 | 每页行数 |
| `offset` | int | 0 | 分页偏移 |
| `sort` | string | `id` | 白名单：`id` / `name` / `template_id` / `max_concurrency` / `last_used_at` / `created_at` / `updated_at`；非法值 → `400` |
| `order` | string | `desc` | `asc` / `desc`；其他值 → `400` |
| `name` | string | — | 名称模糊匹配（不区分大小写） |
| `template_id` | int | — | 按所属模板过滤 |

响应 `200`：`total` 与 `rows` 只涵盖当前作用域内匹配筛选条件的存活账号。`inflight_status` 说明本页的集群在途观测是否完整，管理面与供应商面口径相同。

```json
{
  "total": 1,
  "inflight_status": "complete",
  "rows": [
    {
      "ID": 1,
      "Name": "a1",
      "...": "账号对象字段",
      "concurrency": 3,
      "err_rate": 0.05,
      "err_count": 2
    }
  ]
}
```

| 运行时字段 | 说明 |
|---|---|
| `concurrency` | 集群在途租约数。按资源汇总后显示在当前可见账号上。重新接入后，同一绑定仍未释放的旧请求或连接也会占用新账号的并发名额，不表示请求或账务归属改变 |
| `err_rate` | 错误率 EWMA（0.0–1.0，定点 1e6 缩放后输出） |
| `err_count` | 连续错误计数（决定退避指数） |

在途数是周期采样的近似值，不是本机值，也不是准入依据。各节点每 2 秒上报，报告有效期 6 秒。账号列表、总览和用户排行共享集群观测，结果从采集开始计时，最多复用 2 秒。账号分页与观测不是同一时刻的快照。

- `complete`：已覆盖全部已发现的在线成员，`concurrency` 包含零值。
- `partial`：仅汇总有效样本，可能少计；本页只返回观测到的正值，缺项是未知，不是零。
- `unavailable`：本页所有行省略 `concurrency`，不回退到本机计数。若无法核实本页账号与在途占用的对应关系，或组装本页时观测已过期，只降级本页并发，仍返回账号列表，不改变总览和用户排行。旧版响应缺少 `inflight_status` 时也不能视为正常集群值。

### 删除与重新接入

管理面 `/api/admin/accounts` 与供应商面 `/api/user/supplier/accounts` 使用相同的删除、批量导入和登录规则。**删除后，再导入或登录会获得新账号 ID，不会恢复旧 ID。** 这适用于 OAuth/PAT 批量导入、Codex/BPS 设备码登录和 SIWC 登录，不包括静态 Key、手动创建后写扩展、存活账号重导、人工恢复或 SDK 轮转。

- **旧 ID 只读**。单删和批删都解除分组和出口。原作用域可查详情、空分组和网关用量历史，不能通过旧 ID 编辑、转属、恢复、重新删除、读写凭据或向上游探测。日志、统计、探测状态、结算与在途工作的归属仍按原 ID 保留，新 ID 不继承旧收入、消费或质量。不要按邮箱或上游 ID 把旧详情、编辑操作或用量查询指向新账号。
- **重新选择配置**。按完整的 `codex_email` + `codex_account_id` 查重，OAuth/PAT/SIWC 共用身份组，BPS 独立。命中后须与原凭据类型和归属完全一致。供应商面按本人归属，传 `supplier_user_id`（含 `null`）即 `400`；管理面省略或传 `null` 时，首次创建归平台，已有绑定保留原归属。显式指定须为符合资格的供应商或平台管理员，使用私池代理须显式指定匹配归属。账号名默认邮箱；新 ID 的分组、出口、倍率、并发和缓存域按本次请求或创建默认值确定。
- **刷新列表，检查启用状态**。原账号停用，或删除时已失效且来源不是 `rule`（如 `sdk`、`ineligible` 或来源不明），重新接入后先停用。对 OAuth/PAT/SIWC，还须在删除时确认没有未解除的强制额度暂停，否则也先停用，包括升级前已删除的账号；此额度条件不适用于 BPS。普通 429 或普通冷却本身不等于强制额度暂停。新账号不继承旧失效记录，但传 `enabled: true`、重复登录或等到旧窗口到期都不能代替核实资格后单独启用（PATCH 或批量更新）。启用不保证可派发，也不重置上游额度。
- **检查规则与续接**。`probe.targets.accounts` 指向旧 ID 的项保留为 `unmatched`；普通规则的 `when.account_id` 仍只匹配旧 ID，不会自动提示。需要时手动改绑，不要清空维度以免扩大范围。模板和分组条件按新配置匹配。旧钉选不改投；OAuth/PAT 原生续接仍由 SDK 处理，SIWC/BPS 不新增持久续接，不能假定旧前驱一律返回 `409`。网关 key 和客户端会话的独立风控不变。
- **区分会话标识与续接提示**。私有缓存域随 ID 变化。主动选用同一共享域、同一网关 key 和对话时，Codex 仍可能复用线程和轮次 ID，但即使凭据相同，新账号也不会继承旧账号的 `turn-state` 提示。旧格式提示无法确认所属账号；升级后，即使是仍存活的私域账号，在获得新版有效提示前也可能多次缺少提示。这不表示所有 `previous_response_id` 都会失败。无需迁移或删除会话记录。
- **关闭旧连接再重连**。节点确认绑定账号已删除后，原生 Codex/BPS WebSocket 已获准的轮可以结束；旧连接上的后续新轮会被本地拒绝。旧连接未关闭仍占并发名额，尤其上限为 1 时，重连未必立即成功。重连按当时可用资源重新选号，不保证续接原会话。

升级与回退必须停机，见 [0028 操作步骤](../deploy/helm/README.md#account-re-entry-0028)。先冻结管理写和新流量，排空请求、WebSocket 与后台写，停掉所有旧进程并确认心跳和并发上报过期，不清空 Redis 或历史记录。预留建索引时间，迁移后核实版本 0028、契约 0024，统一启动新版并验证就绪、路由、账号与绑定，再恢复服务。不支持混版；仅在同一维护窗内、确认写入与流量均未恢复且通过回退检查时可退到 0027，之后只做前向修复。

### 账号批量操作

`POST /api/admin/accounts/batch-delete`

请求体：`{"ids": [1, 2]}`（1–100 条，重复自动去重）。

| 响应 | 说明 |
|---|---|
| `200` | `{"deleted": 2}`（按去重后的条数计）；事务全成或全败 |
| `400` | `ids` 为空或超过 100 条 |
| `404` | 任一 ID 不存在、已删或越域，整批不写入 |
| `409` | 删除核验期间身份等条件变化，整批不写入；刷新后确认 |

`POST /api/admin/accounts/batch-update`

请求体：`{"ids": [1], "fields": {"max_concurrency": 16}}`。

`fields` 用的是**同一个字段模型** `AccountConfigPatch`（与 `PATCH /accounts/{id}` 逐字段同语义、含三态规则）——即批量面能改 `PATCH` 能改的全部字段：`name` / `template_id` / `base_url` / `upstream_key` / `max_concurrency` / `group_ids` / `enabled` / `cache_domain` / `upstream_cost_multiplier`。逐字段的类型与约束见上文「创建账号」的字段表（`base_url` 按**合并后**的模板凭据类型判定、`upstream_key` 按**合并后**的模板类型判定等）。

`fields` 必须至少提供一字段；`ids` 中任一 ID 不存在、已删或越域 → `404`（事务全败）。成功 `200`：`{"updated": N, "items": [{"account_id": 1, "lifecycle_revision": 2}, ...]}`——**逐账号**回显新 C，供客户端下一次 CAS。批量面不携带逐账号前置条件（无 `If-Match`），但代际仍逐账号原子 +1；批量改 `group_ids` 时旧组与新组都会被刷新（旧∪新）。

`fields.template_id` 换模板同样受**上游面**约束：跨面（如 `codex-oauth → api_key`、`siwc → codex-oauth`、`bps → siwc`）→ `400`，整批全败、一行都不写（判据在写事务之前逐行判定）。该面返回固定哨兵 `{"error":"service: invalid input"}`（仓储层的面清单文案不上线，客户端按状态码分支）；四个面见「通用约定」：`static-key` / `codex backend` / `BPS` / `SIWC platform`。

### codex 凭据批量导入

`POST /api/admin/accounts/batch-import-codex-oauth`

`POST /api/admin/accounts/batch-import-codex-pat`

供应商面同路径，前缀换为 `/api/user/supplier`。每次请求按输入原序逐行提交，整批不原子。首次创建和删后重新接入都计入 `imported`（新 ID），只有存活账号更新凭据才计入 `updated`（原 ID）。同一批两行同键先重新接入、再更新均成功时，结果是 `imported: 1, updated: 1`。首次成功创建的行决定配置，最后成功的行决定凭据。

部分或全部行失败仍返回 `200`。`failed[].index` 是本次请求 `items` 的**零基原始下标**，不保证失败顺序，不返回成功 ID 列表。类型或归属冲突作为行级失败处理；已确认回滚不会消耗绑定。若提示「提交结果未确认」，不能假定未写入：该请求内后续同键不再写入，其他键继续处理。请先刷新列表核实，不要直接重放整批。

请求体（两端点同构，只有 `items[]` 的元素类型不同）：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `items` | array | ✅ | 1–100 **原始条数**（空/超限 → `400`） |
| `template_id` | int | ✅ | codex 账号归属模板；缺失或非正数 → `400`，不存在或已删 → `404`；**模板 `credential_type` 必须 == 端点类型**（`codex-oauth` / `codex-pat`），错配 → `400` 整批拒绝。**`siwc` 账号不走批量导入**（没有可粘贴的令牌对：client_id 与 refresh token 必须由登录流程同源签发，见「codex 登录（Sign in with ChatGPT，SIWC）」） |
| `group_id` | int / null | 否 | 首次创建或重新接入时归组；缺省不归组；不存在或已删 → **行级 failed**。存活更新忽略该值 |
| `enabled` | bool | 否 | 首次创建默认启用。重新接入时 `false` 表示停用；`true` 或缺省仍受上述自启限制。存活更新不改启停 |
| `cache_domain` | string | 否 | 新建账号的共享缓存域（缺省/空串 = 账号私有域；非空须为合法小写域名 ≤253，非法 → `400` 整批拒绝）——**仅新建行生效** |
| `upstream_cost_multiplier` | number | 否 | 新建账号的采购成本倍率（缺省 ×1；`0`–`10`，`0` = 免费；越界 → `400` 整批拒绝）——**仅新建行生效** |
| `proxy_id` | int | 否 | 新建账号的出口代理绑定（缺省/`0` = 直连；`>0` = 绑定；`<0` → `400` 整批拒绝）——**仅新建行生效**；不可绑/不可见 → **`404` 整批拒绝**（谓词在逐行解析与任何写入之前，零落库） |
| `proxy_ids` | int[] | 否 | 有序出口列表，空数组直连；不可与 `proxy_id` 同传 |
| `supplier_user_id` | int / null | 否 | 仅管理面；见上文归属规则 |

> **仅新建行生效**包括删后重新接入。存活更新不覆盖分组、启停、并发、倍率、缓存域或出口。请求结构、模板和批级配置先做整批校验；组是否有效只在创建或重新接入时逐行检查。

`items[]` 元素（codex-oauth）：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `codex_email` | string | ✅ | 组合幂等键①（codex 登录邮箱）；格式非法 → **行级 failed** |
| `codex_account_id` | string | ✅ | 组合幂等键②（上游账号/空间标识） |
| `codex_oauth_token` | string | ✅ | oauth 访问令牌（与 refresh 成对） |
| `codex_oauth_refresh_token` | string | ✅ | oauth 刷新令牌（与 token 成对） |
| `codex_oauth_expires_at` | string | 否 | RFC3339 过期时间；**解析失败 → 行级 failed**（契约里是原始字符串而非 `date-time`，故不进整批 `400`）；缺省 = 过期未知 → `401` 自愈 |
| `max_concurrency` | int | 否 | 缺省 `25`（**导入面裁决，非账号表默认 8**）；`< 1` → 归 25 |

`items[]` 元素（codex-pat）：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `codex_email` | string | ✅ | 组合幂等键①；格式非法 → 行级 failed |
| `codex_account_id` | string | ✅ | 组合幂等键②（缺省时服务端按 `codex_pat_key` 在线 whoami 补全；仍空 → 行级 failed） |
| `codex_pat_key` | string | ✅ | pat（必填非空） |
| `max_concurrency` | int | 否 | 缺省 `25`；`< 1` → 归 25 |

响应 `200`：

```json
{ "imported": 3, "updated": 1, "failed": [{ "index": 2, "error": "..." }] }
```

| 字段 | 说明 |
|---|---|
| `imported` | 首次创建和删后重新接入的行数 |
| `updated` | 仅更新存活账号凭据的行数 |
| `failed` | 行级失败明细（`index` + `error`）；**整批不原子**，成功行已落库 |

> 成功变更在批末合并通知刷新，无需重启；材料已提交不代表路由已经发布。

### Codex / BPS 设备码登录

`POST /api/admin/accounts/codex-device-login`

`POST /api/admin/accounts/codex-device-login/complete`

供应商面同构：`POST /api/user/supplier/accounts/codex-device-login` 与 `.../complete`（落库归属恒为 JWT 本人）。

用 ChatGPT 或 BPS 账号授权直接建号，不必手工粘贴令牌。**网关不保存待授权会话**：发起响应自带完成所需的全部凭据，用户在浏览器授权后由前端触发 `complete`，服务端当场轮询一次。因此没有 TTL、没有跨实例状态，任意实例都能处理完成调用；浏览器关掉即自然放弃。

**发起**（`provider` 可为 `codex`（默认）或 `bps`，不传归属）→ `200`：

| 字段 | 说明 |
|---|---|
| `device_auth_id` | 上游轮询凭据（短期；`complete` 时原样回传；不落库、不落日志） |
| `user_code` | 展示给用户的一次性码 |
| `verification_uri` | 用户打开并输入 `user_code` 的页面 |
| `interval_seconds` | 上游建议轮询间隔（缺省 5）；`pending` 时前端据此提示用户何时再点 |
| `expires_in_seconds` | 设备码有效期秒数，**恒为正**（上游未下发时按真客户端的 15 分钟上限补齐） |

**完成**请求体：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `device_auth_id` | string | ✅ | 发起响应原样回传 |
| `user_code` | string | ✅ | 发起响应原样回传 |
| `provider` | string | 否 | 与发起时一致；缺省 `codex` |
| `template_id` | int | ✅ | codex 账号归属模板；**`credential_type` 必须匹配 `provider`**（`codex-oauth` / `bps`；`siwc` 不走设备码，见「codex 登录（Sign in with ChatGPT，SIWC）」），错配 → `400` 且不消费上游授权码 |
| `group_id` | int / null | 否 | 新建账号归组（不存在 → `404`） |
| `proxy_id` | int | 否 | 新建账号的出口代理绑定（缺省/`0` = 直连；`>0` = 绑定；`<0` → `400`）；不可绑/不可见 → `404`。**仅新建行生效**（含删后重新接入；存活更新不改出口） |
| `proxy_ids` | int[] | 否 | 有序出口列表，不能与 `proxy_id` 同传 |
| `supplier_user_id` | int / null | 否 | 仅管理面；省略或 `null` 不改变已有归属 |

响应 `200`：

```json
{ "status": "authorized", "account_id": 12, "account_name": "a@example.com",
  "email": "a@example.com", "codex_account_id": "acc-...", "imported": true }
```

| `status` | 含义 | 客户端动作 |
|---|---|---|
| `pending` | 上游尚未看到授权（通常几秒传播延迟） | 保留一次性码，稍后再调 `complete` |
| `authorized` | 已确认提交。首次创建或重新接入返回新 `account_id`、`imported=true`；存活更新返回原 ID、`false`。同时返回 `account_name`、`email`、`codex_account_id` | 停止，刷新列表核实启用状态。授权不保证启用或可派发 |
| `expired` | 设备码过期 | 重新发起 |
| `denied` | 用户拒绝授权 | 重新发起 |

**信任边界（如实表述）**：`device_auth_id` + `user_code` 是一对短期 bearer 凭据——持有二者的**任一已鉴权调用者**都能完成这次登录；网关不做「发起人绑定」（不保存会话、不签名句柄）。它们只在发起者自己的浏览器上下文里流转、不落日志，落库归属由**完成调用者**的作用域决定（供应商面写本人，管理面遵循上述归属规则）。

**顺序保证**：在轮询上游前校验模板、分组、归属与出口。登录只使用完成请求开放的配置，首次创建和重新接入的其他字段走导入默认（邮箱为名、私有域、倍率 ×1、未选代理则直连、并发 25）。存活账号只更新登录材料。BPS profile 在服务端生成，不回显。

错误：`400` 必填字段缺失、模板 ID 非法或存活模板类型错配；`404` 模板或所选分组不存在、已删，或代理不可绑。授权后目标变化或写入冲突返回固定 `409`，存储故障或提交未确认返回 `500`。刷新列表核实，不要重放授权。`502` 上游认证失败；`503` 能力未装配。

### codex 登录（Sign in with ChatGPT，SIWC）

`POST /api/admin/accounts/codex-siwc-login`

`POST /api/admin/accounts/codex-siwc-login/complete`

供应商面同构：`POST /api/user/supplier/accounts/codex-siwc-login` 与 `.../complete`（落库归属恒为 JWT 本人）。

`siwc` 是第四种 codex 通道凭据类型：账号用 ChatGPT 计费身份打 **OpenAI 平台面**（`api.openai.com/v1/responses`），而不是 codex 后端面。它的登录是**两轮**的：第一轮拿到 authorize URL，用户在浏览器里授权后把**回调地址**粘回控制台，服务端换码——若上游要求再授权（`invalid_grant`），第一轮会被原样交回、带着上游签发的 `client_id` 再走一次。

**网关不保存任何登录会话**：pending（`state` / `nonce` / PKCE `verifier` / `device_id` / `redirect_uri` / `client_id` / `agent_name`）由浏览器持有，`complete` 时原样回传。因此没有 Redis、没有 TTL、没有跨实例状态，任意实例都能处理完成调用；关掉页面即自然放弃。

**发起**请求体：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `template_id` | int | ✅ | siwc 账号归属模板；**`credential_type` 必须 == `siwc`**（错配 → `400`），不存在 → `404` |
| `group_id` | int / null | 否 | 新建账号归组（不存在 → `404`） |
| `proxy_id` | int | 否 | 新建账号的出口代理绑定（缺省/`0` = 直连；`>0` = 绑定；`<0` → `400`）；不可绑/不可见 → `404`。**仅新建行生效** |
| `proxy_ids` | int[] | 否 | 有序出口列表，不能与 `proxy_id` 同传 |
| `supplier_user_id` | int / null | 否 | 仅管理面；省略或 `null` 不改变已有归属 |

响应 `200`：

```json
{ "authorize_url": "https://auth.openai.com/api/accounts/authorize?...",
  "pending": { "state": "...", "nonce": "...", "verifier": "...", "device_id": "...",
               "redirect_uri": "http://127.0.0.1:1455/auth/callback",
               "client_id": "", "agent_name": "c3api" } }
```

`pending` 七个字段**一个都不能丢**，`complete` 时要原样回传（它同时是第二轮授权的输入）。归属不写入 `pending`，管理面须在每次完成请求中重新提交所选归属。

**完成**请求体：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `template_id` | int | ✅ | 同发起；缺失/错配 → `400`，**且不消费一次性授权码** |
| `pending` | object | ✅ | 发起响应（或上一轮 `reauth_required` 响应）里的 `pending` 原样回传 |
| `callback_url` | string | ✅ | 浏览器**地址栏**里的完整回调 URL（含 `code` 与 `state`）；形状/`state` 不匹配 → `400`，账号状态不变 |
| `group_id` | int / null | 否 | 新建账号归组（不存在 → `404`，同样不消费授权码） |
| `proxy_id` | int | 否 | 同发起（**仅新建行生效**） |
| `proxy_ids` | int[] | 否 | 有序出口列表，不能与 `proxy_id` 同传 |
| `supplier_user_id` | int / null | 否 | 仅管理面；省略或 `null` 不改变已有归属 |

响应 `200`（三态共用同一形状，`status` 是**返回值**不是 HTTP 状态）：

```json
{ "status": "authorized", "account_id": 12, "account_name": "a@example.com",
  "email": "a@example.com", "codex_account_id": "sub-...", "imported": true }
```

| `status` | 含义 | 客户端动作 |
|---|---|---|
| `authorized` | 已确认提交。首次创建或重新接入返回新 `account_id`、`imported=true`；存活更新返回原 ID、`false`。同时返回 `account_name`、`email`、`codex_account_id` | 停止，刷新列表核实启用状态。授权不保证启用或可派发 |
| `reauth_required` | 上游要求带签发的 `client_id` 再授权一轮 | 用响应里的 `authorize_url` + `pending`（`client_id` 已替换）重走「授权 → 粘贴回调」 |
| `denied` | 用户在浏览器里拒绝授权 | 重新发起（不是错误） |

**信任边界（如实表述，这是本端点最容易误判的一条）**：`pending` 里的 PKCE `verifier` 与 `callback_url` 里的 `code` 是**同一份一次性凭据的两半**——持有二者的任一已鉴权调用者都能完成这次登录；网关不做「发起人绑定」（不保存会话、不签名句柄）。它们不落库、不落日志、错误文案里也绝不回显；落库归属由**完成调用者**的作用域决定（供应商面写本人，管理面遵循上述归属规则）。

**平台不监听 `127.0.0.1:1455`**：`redirect_uri` 是上游 `chatgpt.com` / 本机客户端约定的回环地址，服务端（c3api）与上游都不会向浏览器所在机器发起补充请求。所以「浏览器打开 authorize URL 后页面显示无法连接」是**预期**——用户需要的是**地址栏里那条回调 URL**（`?code=...&state=...`），把它整条粘进控制台即可。控制台的对话框文案也是这样写的，别把它当故障。

**顺序保证**：发起和每次完成（含再次授权）均在调用提供方之前校验模板、分组、归属和出口——授权码一次性，先换码再拒绝会烧掉用户刚批准的授权。落库复用批量导入的同一 upsert 核心（幂等组合键 `codex_email` + `codex_account_id`，后者取 `id_token` 的 `sub`），首次创建和重新接入使用本次完成请求的配置，其余按导入默认；存活更新一次 CAS **整体替换** oauth 三列 + `codex_identity.siwc` 子树（`client_id` 与新 refresh token 必须同源，旧 `client_id` 不会残留；`installation_id` 保持不变）。

错误：`400` 字段缺失/模板 ID 非法/存活模板类型错配/回调形状或 `state` 不匹配（**不是 502**，也不消费授权码）；`404` 模板或所选分组不存在、已删，或代理不可绑；授权后目标变化或写入冲突（含类型、归属不符）返回固定 `409`，存储故障或提交未确认返回 `500`。先刷新列表核实，不要重放授权；`502` 上游换码失败或换码响应缺「直接使用令牌」的 scope（后者文案会提示去上游开启计划用量）；`503` 该能力未装配。

### 账号用量聚合

`GET /api/admin/accounts/usage?account_ids=1,2,3&from=...&to=...`

一次取多个账号的用量视图（前端账号列表免逐账号轮询）。作用域内的已删 ID 仅返回原网关历史，不读取上游；供应商面任一越域 ID 返回 `404`。

| 查询参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `account_ids` | string | ✅ | 逗号分隔账号 id（1–100 条，重复自动去重；空/非数字/超限 → `400`） |
| `from` / `to` | RFC3339 | 与 `window` 恰择一 | 绝对窗口。显式值为绝对时刻，不受时区改写；`from` 不早于 `to` → `400` `reason=window_invalid`。与 `window` 同给、只给一端、或两者都不给 → `400` `reason=window_ambiguous`。**没有「缺省 = 当天」** |
| `window` | string | 与 `from`/`to` 恰择一 | 相对窗口，只收 Go `time.ParseDuration` 时长串（`24h` / `168h` / `720h` / `2160h`）。服务端自持时钟：`to` = 当前时刻向上取整到 UTC 整点、`from` = `to` − `window`，两端恒整点。`7d` 不是时长单位 → `400` `reason=window_invalid` |
| `timezone` | string | 否 | 非法 IANA 名 → `400`。不再决定任何缺省窗口 |

响应 `200`：`{"items": [...]}`，`items` **恒 = `account_ids` 去重后的全量**（无记录账号 gateway 全 0，前端免补零；顺序同去重后顺序）。

每个 item：

| 字段 | 类型 | 说明 |
|---|---|---|
| `account_id` | int64 | 账号 id |
| `gateway` | object | 网关侧聚合（`usage_logs` 实时明细）：`request_count` / `error_count` / token 计数 / `cost_usd` / `raw_cost_usd`（**USD float64**，单位 ÷1e9）；无记录账号全 0 |
| `upstream` | object / null | **codex 上游额度快照**（上游账号的用量与重置时间，百分比口径）——**不是本网关的计费**；已删 / `api-key` / 无凭据账号恒 `null` |
| `upstream_error` | string / null | 上游快照失败分类，判定序自上而下首中即定：① 账号已删、**没有可用凭据**（`api_key` / `custom` / `responses-special` 等无 ext 行的非 codex 账号）或**额度快照源未装配** ⇒ `null`（双 null）；② **已冻结**（`failed_at` 置位）⇒ 按 `failure_source`：`ineligible` ⇒ `account_ineligible`（账号不满足资格：订阅共享等计划约束，**重登不会恢复**，恢复路径是换号 / 调计划 / 人工 `/recover`），`sdk` ⇒ `auth_expired`（凭据失效，重登/换 key 才可能恢复），`rule` / 空（规则引擎判死，凭据未必失效）⇒ **`null`**（不标）——三者是三种不同的运维事实，**不得合并**；③ 未冻结 + **有凭据条目** + 凭据类型**没有上游额度面** ⇒ `unsupported`（额度端点只存在于 Codex 后端面，今天走到这一支的是 `siwc` 平台面与 `bps` 面，因此不发上游请求）；④ 有额度面 ⇒ 调额度端点：成功 ⇒ `null`、凭据 fatal ⇒ `auth_expired`、其余网络/5xx ⇒ `upstream_unavailable`。不变量是**单向 + 反向排他**：有额度面的类型**永不**出现 `unsupported`；无额度面**且有凭据条目**的类型只在**未冻结**时恒 `unsupported`（冻结后由 `failure_source` 决定，见 ②） |

### 账号其他端点

| 方法/路径 | 说明 | 响应 |
|---|---|---|
| `GET /api/admin/accounts/{id}` | 单个账号 | `200`：账号对象（含已删只读历史，不返回旧密钥和出口）；`404` 不存在 |
| `PATCH /api/admin/accounts/{id}` | 部分更新（唯一字段模型 `AccountConfigPatch`，三态语义；可选 `If-Match` 前置条件） | `200`：更新后账号对象；存活账号版本陈旧 → `412`；已删 → `404` |
| `DELETE /api/admin/accounts/{id}` | 删除 | `200`：`{"deleted": true}`；`404` 不存在或已删；核验期间身份变化 → `409` |
| `POST /api/admin/accounts/{id}/test` | 主动探测 | 已删或越域 → `404`，不调用上游 |
| `GET /api/admin/accounts/{id}/groups` | 读取账号的全部分组 id（编辑回显；不随账号列表返回） | `200`：`{"group_ids": [...]}`；已删返回 `{"group_ids": []}` |
| `GET /api/admin/accounts/{id}/ext` | 读取账号类型化鉴权扩展（编辑回显；`codex-oauth` / `codex-pat` / `siwc` / `bps` 账号有 ext 行） | `200`：ext 配置；已删 → `404` |
| `PUT /api/admin/accounts/{id}/ext` | 幂等写入账号类型化鉴权扩展（Create/Update 合一；全列更新含 NULL 清空）；凭据值真变 → 适配层重建 + 身份代际 K +1 | `200`：写入后的 ext 配置；已删 → `404` |

> `PUT /api/admin/accounts/{id}/ext` 的 `credential_type` 必须与账号模板**同一个上游面**（`static-key` / `codex backend` / `BPS` / `SIWC platform`）：跨面 → `400`（`ErrInvalidInput`），不落库、被拒凭据零残留。本端点另有既有的更严格校验——行类型必须与模板类型**完全相等**，因此同面不同型（`codex-pat` 行挂 `codex-oauth` 模板）同样是 `400`；面判据是它背后的存储层不变量，覆盖批量导入、SIWC 登录落库与 OAuth 轮转 CAS 等所有内部写入。**读面不变**：存活账号历史遗留的跨面 ext 行仍可读（模板不是 Responses provider 时按 ext 行自身类型投影，`GET` 照常返回），但任何写面都会拒绝——不回填、也不需要清理存量。

---

## 分组 Groups

分组持有客户端 key（`ck-` 前缀），N:M 绑定账号。AI 请求以分组 key 鉴权，请求在组内账号中调度。

### 创建分组

`POST /api/admin/groups`

```json
{ "name": "bench", "price_multiplier": 2.0 }
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `name` | string | ✅ | 分组名（唯一） |
| `price_multiplier` | number / null | 否 | **价格倍率**（正常值：`1` = ×1、`0` = 免费、上限 `10` = ×10；API 边界与万分数换算——内部存储恒万分数）。缺省/`null` = 不设置（×1）；**显式 `0` = 免费组（创建路径即可设置）**。超界 → `400`；**非零值最小 `0.0001`（1bp）**：`0 < v < 0.0001` 无法用 basis point 表示 ⇒ `400`（不静默舍成 0 = 免费） |
| `service_tier_force` | object / null | 否 | **分组级强制 service tier**：`{ultrafast?: string[], priority?: string[], flex?: string[]}`，值为精确模型名 allowlist。创建：缺省/`null`/`{}` = 无配置；非空对象落库。更新（PUT）：缺省/`null` = 保持原值、非空对象 = 全量替换、显式 `{}` = 清空。档位键的大小写变体按 JSON 字段名折叠等价接受（如 `Priority`）；未知键/别名/含空白键、非数组值、空白或控制字节的模型名、跨档重复、总数超 1000 → `400`（见「强制 service tier（组级）」） |

响应 `200`：创建后的分组对象：

```json
{
  "ID": 1,
  "Name": "bench",
  "Visibility": "public",
  "PriceMultiplier": 2.0,
  "CreatedAt": "2026-08-09T10:00:00+08:00",
  "UpdatedAt": "2026-08-09T10:00:00+08:00"
}
```

### 分组对象结构（响应）

| 字段 | 类型 | 说明 |
|---|---|---|
| `ID` | int64 | 分组 id |
| `Name` | string | 分组名 |
| `Visibility` | `public` / `private` | public 全部用户可选；private 仅授予用户（`/api/admin/groups/{id}/assignments`） |
| `PriceMultiplier` | number（float64） | **价格倍率**（正常值，见上）；计费按 `用户-组专属倍率 ?? 组倍率 ?? ×1` 生效（见「价格倍率语义」章节） |
| `ServiceTierForce` | object | **强制 service tier 配置**：`{ultrafast?: string[], priority?: string[], flex?: string[]}`（精确模型名 allowlist）；**无配置时键省略**（不返回 `null`） |

### 分组列表

`GET /api/admin/groups`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `limit` | int | 20 | 每页行数 |
| `offset` | int | 0 | 分页偏移 |
| `sort` | string | `id` | 白名单：`id` / `name` / `created_at` / `updated_at`；非法值 → `400` |
| `order` | string | `desc` | `asc` / `desc`；其他值 → `400` |
| `name` | string | — | 名称模糊匹配（不区分大小写） |

响应 `200`：`{"total": <总数>, "rows": [分组对象...]}`（不含明文 key）。

### 分组批量操作

`POST /api/admin/groups/batch-delete`

请求体：`{"ids": [1, 2]}`（1–100 条，重复自动去重）。

| 响应 | 说明 |
|---|---|
| `200` | `{"deleted": 2}`；事务全成或全败；删除前先清理各组注册 key |
| `400` | `ids` 为空或超过 100 条 |
| `404` | 任一 id 不存在：`{"error": "...id=999 missing..."}`（全败） |

`POST /api/admin/groups/batch-update`

请求体：`{"ids": [1], "fields": {"name": "renamed"}}`（`name` 非空，`fields` 必须提供）。任一 id 不存在 → `404`（事务全败）。成功 `200`：`{"updated": 1}`。

### 分组其他端点

| 方法/路径 | 说明 | 响应 |
|---|---|---|
| `GET /api/admin/groups/{id}` | 单个分组 | `200`：分组对象 |
| `PUT /api/admin/groups/{id}` | 全量更新分组（`name` / `description` / `visibility` / `price_multiplier` / `protocol_convert` / `service_tier_force`） | `200`：更新后分组对象；`price_multiplier` 缺省 = 保持原值、显式提供（含 `0` = 免费）即写入；`service_tier_force` 缺省/`null` = 保持原值、显式 `{}` = 清空、非空对象 = 全量替换 |
| `DELETE /api/admin/groups/{id}` | 删除（先删注册 key 再删 DB） | `200`：`{"deleted": true}`；`404` 资源不存在（消息含缺失 id） |
| `PUT /api/admin/groups/{id}/assignments` | 设置组的授予用户（替换语义）+ 用户-组专属倍率 | `200`：`{"user_ids": [...], "multipliers": {...}}`；见下方 |
| `PUT /api/admin/groups/{id}/accounts` | 绑定账号集合 | 请求体 `{"account_ids": [1, 2, 3]}`；`200`：`{"updated": true}` |
| `POST /api/admin/groups/{id}/rotate-key` | 轮换分组 key | `200`：`{"key": "ck-<新明文>"}`（旧 key 立即失效） |

> `setGroupAccounts` 为**全量替换**绑定关系（传空数组清空）。变更即时触发调度器快照重建（invalidate）。

### 设置组授予用户 + 用户-组专属倍率

`PUT /api/admin/groups/{id}/assignments`（platform_admin 专属；替换语义：`user_ids` 未列出即撤销，空数组 = 清空）

```json
{
  "user_ids": [3, 7],
  "multipliers": { "3": 2.0, "7": null }
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `user_ids` | int64[] | 完整授予列表（未列出即撤销） |
| `multipliers` | object | 可选：`user_id` → 该用户在该组的**专属价格倍率**（正常值 `0`~`10`；`null` = 清除为未设置 → 回退组倍率）。仅对 `user_ids` 中列出的用户生效；未列出的用户沿用当前值；key 必须 ⊆ `user_ids`（否则 `400`） |

响应 `200`：`{"user_ids": [...], "multipliers": {"3": 2.0, "7": null}}`（`multipliers` 为该组各授予用户的 post-state 专属倍率，`null`/缺省 = 未设置 → 用组倍率）。变更触发余额倍率快照定向刷新（invalidate）。

### 强制 service tier（组级）

分组可配置「档位 → 模型 allowlist」，对**最终上行格式为 Responses** 的请求强制改写 `service_tier`：客户端未写则补写，写了则覆盖。

```json
{
  "ultrafast": ["gpt-6.2-sol", "gpt-6.2-astra"],
  "priority": ["gpt-6-astra", "gpt-6.1-sol"],
  "flex": ["gpt-6-luna"]
}
```

- 键固定三档（`ultrafast` / `priority` / `flex`）；值为**精确模型名**（区分大小写、不 trim、不支持通配），跨档位唯一、总数 ≤ 1000。
- 空列表档位与全空对象 = 无配置（不落库）；某档为 `null` 与缺省同义（视为空列表）。
- 严格解码：未知档位键/别名、非数组值、含空白或控制字节的模型名、模型名超 128 字节、跨档位或档内重复 → `400`。

**生效范围**（仅当最终上游请求体为 Responses 时注入）：

| 车道 | 强制 |
|---|---|
| responses 直连 typed / custom 模板（HTTP） | ✅ |
| responses 直连 codex 账号（HTTP / WS） | ✅（强制档同时进入 codex 握手的 routing hint） |
| responses 经 BPS 账号（HTTP / WS） | ✅ 网关注入；bps-sdk 出网前重建请求体会丢弃 `service_tier`，上游实际按默认档 —— **强制组不应绑定 BPS 账号** |
| chat → `chat_to_resp`、anthropic → `mess_to_resp` 转换回退成功 | ✅（作用于转换后的 Responses 请求体） |
| chat 直连 / anthropic 直连 / responses 经 `resp_to_chat`、`resp_to_mess` 转换 / images / search | ❌ |

**优先级**：命中 allowlist 的请求，强制值覆盖客户端 `service_tier`（客户端缺失也补写），并**优先于**全局 `service_tier_policy_priority` / `service_tier_policy_ultrafast` / `service_tier_policy_flex` 的 `strip` / `reject` —— 最终上行 Responses 的命中请求不执行 strip/reject；最终非 responses 时按客户端档位延迟执行（随后端路由决定）。未命中的请求照旧走全局策略。

**计费口径**：`BillingTier` 与选价档位取强制后的档位（价格变体按该档匹配）；该档价格变体缺失时回落基础价（不阻断、不 `402`）。allowlist 按**客户端请求模型名**匹配，计价按模板映射后的模型。

**限制**：

- 不支持 `fast`（Anthropic 档）强制；images / search / chat 直连上行不强制。
- 顶层重复 `service_tier` 键只改写第一个：typed 静态字节车道上游按 last-wins 解析可绕过；codex SDK 取首值、BPS SDK 丢弃（不绕过）。
- 不检测账号 plan 能力：模型/档位组合不被上游支持时由上游 `4xx` 暴露，需运维保证强制组内账号具备对应 plan（`ultrafast` 档价格明显更高，启用前确认价格变体已同步）。
- `request_patch`（custom 模板）或 WS bodyPatch 若也写 `service_tier`，属可信配置面、在强制值之后执行，可覆盖强制值（codex / BPS 车道不消费 patch，实际作用面有限）。
- 组配置变更对在途请求不生效（请求进入时的快照）；新请求经既有密钥快照失效链路在 ≤200ms 内全实例生效。

**审计**：强制后的档位写入 `usage_logs` / `err_logs` 的 `BillingTier`（已决议档口径）——例如强制命中后响应续接失败返回 `410`，错误行的 `BillingTier` 仍记强制档。

---

## 用户 Users

用户是鉴权与计费的顶层实体（标识 = 邮箱）。**余额字段在 API 边界统一换算 USD float64**——内部存储恒为「单位」（1 USD = 1,000,000,000 单位 = **1e-9 USD 精度**，扣费零换算零取整误差）；输入 `math.Round(usd × 1e9)`、展示 `单位 ÷ 1e9`（如 `1.5` = $1.50 = 1,500,000,000 单位）。

### 创建用户

`POST /api/admin/users`（platform_admin 专属）

```json
{
  "email": "alice@example.com",
  "password": "s3cret-pass",
  "max_concurrency": 4,
  "balance": 10
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `email` | string | ✅ | 邮箱（唯一/格式校验） |
| `password` | string | ✅ | bcrypt 散列存储；≤ 72 字节 |
| `role` | `platform_admin` / `user` | 否 | 缺省 `user` |
| `status` | `active` / `disabled` | 否 | 缺省 `active` |
| `max_concurrency` | int | 否 | 用户级在途上限；0 = 不限 |
| `balance` | number（USD） | 否 | 余额 USD float64（≥ 0；`10` = $10 = 10,000,000,000 单位） |

> **价格倍率按组**：用户本体无倍率字段——专属倍率挂在该用户与组的授予关系上（`PUT /api/admin/groups/{id}/assignments` 的 `multipliers`），用户在不同组可有不同倍率。

### 用户列表

`GET /api/admin/users?limit=20&offset=0&email=alice&sort=id&order=desc`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `limit` / `offset` | int | 20 / 0 | 分页 |
| `email` | string | — | 邮箱模糊匹配 |
| `sort` / `order` | string | `id` / `desc` | 白名单排序；非法 → `400` |

响应 `200`：`{"total": N, "rows": [用户对象...]}`。**`PasswordHash` 永不下发**；`Balance` 为 USD float64；用户对象无倍率字段（倍率按组经 assignments 管理）。

### 更新用户

`PUT /api/admin/users/{id}`

```json
{ "balance": 5.25 }
```

| 字段 | 说明 |
|---|---|
| `role` / `status` / `max_concurrency` | 同创建；缺省 = 不变 |
| `balance` | USD float64（≥ 0）；缺省 = 不变 |

变更即时生效（鉴权/余额快照刷新，计费预检读内存快照）。错误映射：email 重复 → `409`；非法输入（格式/负余额）→ `400`；用户不存在 → `404`。

### 用户的余额变动记录

`GET /api/admin/users/{id}/balance-logs?limit=20&offset=0`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `limit` / `offset` | int | 20 / 0 | 分页（`limit` 上限 200，超限裁剪） |

响应 `200`：`{"total": N, "rows": [...]}`。每行 = 一笔**永久余额**（`users.balance`）的**非用量**变动，与余额变更**同事务**落库：`ID`/`UserID`（int64）、`Amount`（USD，**有符号**：正=增加 / 负=减少）、`BalanceAfter`（USD，变更后余额快照）、`Source`（`signup_default` / `admin_create` / `admin_adjust` / `redemption`）、`OperatorID`（0 = 系统/用户自助；>0 = platform_admin 用户 id）、`Note`（可空；兑换 → 兑换码文本）、`CreatedAt`。

**范围**：仅记录**非用量消耗**的余额变动（注册默认余额、管理面建用户初始余额、管理面改余额、兑换码 `balance` 型）；**按次消费不计入**（在 `/usage_logs`）。临时额度在 `/temp-balances`。无变更不记（余额 0 初值、新值==旧值）；不回溯既有用户。用户不存在 → `404`。

### 用户面

- `POST /user/auth/register` / `POST /user/auth/login`：注册（受 `signup_enabled` 设置；开启注册邮箱验证后还需先经 `/user/auth/register-code` 获取并携带 `code` 字段）与登录，返回 JWT + 用户对象（`Balance` 同样 USD float64）。
- `GET /user/auth/me`：当前用户信息。
- `GET /user/features`：功能开关 `{"supplier": bool, "payment": bool}`。`supplier` 是启动配置投影（改动需重启；关闭时前端不展示供应商入口）；`payment` 是运行时设置 `payment.enabled`（读设置快照，改动即时生效；关闭时前端不展示支付账户、支付订单与钱包，回调/查单/关单照常）。
- `POST /user/auth/change-password`：修改密码（旧密码校验复用登录语义——失败 `401` 同登录文案防枚举；新密码非空且 ≤72 字节，非法 `400`；**不撤销既有 JWT**，新密码下次登录生效），见下方「用户面：修改密码」。
- `POST /user/auth/register-code`：发送注册验证码（受 `mail.register_verification` + `signup_enabled` 双闸；未开验证 → `400` 哨兵文案；同邮箱 `60s` 限频 → `429`；已注册邮箱静默抑制发送仍返回 `{sent:true}`——防枚举）。响应恒 `{"sent":true}`。
- `POST /user/auth/forgot-password`：忘记密码发码。**恒 `200 {"sent":true}` 同形响应（防枚举）**——无论账号是否存在、邮件是否启用；实际发送条件 = `mail.enabled` 且账号存在且未限频。
- `POST /user/auth/reset-password {email, code, new_password}`：凭邮件验证码重置密码（码一次性、10 分钟有效、5 次尝试上限后须重新请求；新密码校验前置）；**不撤销既有 JWT**（同修改密码语义），新密码下次登录生效。
- `GET /user/stats`：我的用量统计（强制 `user_id` = 当前用户，防越权；返回 `StatTrendPoint[]`，与 `/api/admin/stats/trend` 同契约，见「查询用量统计」章节）。另有 `GET /user/stats/ttft`（我的 TTFT 摘要）。
- `GET|POST|PUT|DELETE /api/user/keys*`：我的密钥（列表/创建/更新/删除/轮换），含 `quota` 额度语义，见「密钥 Keys」章节。
- `GET /user/temp-balances`：我的临时额度（仅有效额度：未过期且正余额，`expires_at` 升序 FEFO 同序、永久最后；`total_usd` 合计 USD），见「临时额度 Temp Balances」章节。
- `GET|PUT /api/user/balance-warning-threshold`：读取或设置我的永久余额预警阈值，body/响应为 `{"balance_warning_threshold": 5}`，单位 USD；`0` 关闭，负值、非有限值和正值换算后为 `0` 均为 `400`。
- 兑换码（`/user/redemptions`）：`balance` / `temp_balance` 类型向单位余额/临时额度充值，见「兑换码 Redemption Codes」章节。

### 用户面：修改密码

`POST /user/auth/change-password`（JWT 鉴权）

请求体：

```json
{
  "old_password": "current-pass",
  "new_password": "new-pass"
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `old_password` | string | ✅ | 旧密码；校验复用登录语义（bcrypt + 用户状态 `active`），失败 `401` 且文案与登录一致（防枚举探测） |
| `new_password` | string | ✅ | 新密码：非空且 ≤72 字节（bcrypt 截断限制，注册/建用户同款校验）；非法 → `400`（新密码校验前置，不触达旧密码判定） |

响应 `200`：`{"updated": true}`（bcrypt 重哈希落库）。

| 状态码 | 场景 |
|---|---|
| `200` | 修改成功 |
| `400` | 请求体非法 / 新密码为空或超 72 字节 |
| `401` | 无 / 非法 JWT（中间件拦截）；旧密码错误或用户非 `active`（**与登录同文案**，防枚举） |
| `404` | 用户不存在 |

> **不撤销既有 JWT**：无状态 token 无撤销机制——修改成功后已签发的 token 仍有效，新密码**下次登录**生效。

### 用户面：邮箱验证与密码重置（邮件服务）

邮件功能由运行时设置 `mail.*` 驱动（管理台「设置 → 邮件」页签配置：SMTP 主机/端口/账号/密码/发件人/TLS 策略），**`mail.enabled=false` 时零行为**——注册直通、忘记密码空转。

- **注册验证码**：开启 `mail.register_verification` 后，注册须先调 `/user/auth/register-code` 获取 6 位码（10 分钟有效、5 次尝试上限、同邮箱 60s 限频），注册请求携带 `code` 字段；验证通过方建号。首个完成验证的注册者成为 `platform_admin`。
- **密码重置**：忘记密码 → `/user/auth/forgot-password` 发码 → `/user/auth/reset-password` 凭码改密。码消费原子（防双花），重置后旧 JWT 存活至自然过期（≤24h）。
- **模板系统**：三套内置英文默认模板（注册验证码、重置密码验证码、余额预警）。验证码模板使用 `{{code}}` / `{{ttl_minutes}}` / `{{app_name}}`，`balance_warning` 使用 `{{balance}}` / `{{threshold}}`；管理台可编辑覆盖、清空正文即还原默认。
- **余额预警**：当前用户设置永久余额阈值后，永久余额在结算后恰由高于阈值变为不高于阈值时，若 `balance_warning.enabled=true` 则尽力发送邮件（best-effort，不影响结算且不保证送达）。临时额度不参与判断；同一用户和阈值 24h 冷却期内仅投递一轮（单轮最多 3 次 SMTP 重试），最终投递失败会释放占位以便后续事件重试，并非“24h 内仅试一次”。

### 邮件模板管理（platform_admin）

- `GET /api/admin/mail/templates`：列出全部用途模板（缺行自动合成内置默认，恒返回 `register_code`、`reset_code`、`balance_warning` 三条）。
- `PUT /api/admin/mail/templates/{purpose}`：body `{subject, body_text}`；`body_text` 置空 = 删行还原内置默认。非法 purpose → 非 200。
- `POST /api/admin/mail/channel-test`：body `{"email":"to@example.com"}`，用当前 SMTP 配置向指定地址发送通用测试邮件；不触发余额预警事件，不读取或改动预警阈值及冷却状态。

SMTP 连接参数（host/port/username/password/from/tls）同为运行时设置键 `mail.*`，经通用 `GET|PUT /api/admin/settings` 读写（`smtp_password` 明文回读，沿用 `upstream_key` 先例；前端以密码框呈现）。

| key | 默认 | 说明 |
|---|---|---|
| `balance_warning.enabled` | `false` | 余额预警全局开关；`false` 时不发送预警邮件 |

### 价格倍率语义（计费生效）

计费倍率作用在**整单计费成本**上（含 fast 倍率之后）：`cost = round(cost × mult / 10000)`（round-half-up），取数顺序为**用户-组专属覆盖组**（专属倍率按组挂载）：

1. `group_assignments.price_multiplier` 已设置（非 null，该用户在该组）→ 用户-组专属倍率；
2. 否则 `groups.price_multiplier`（组默认 `10000` = ×1）；
3. 两者均未设置 → ×1 原价。

`0` = **免费**（cost = 0 不扣费；请求仍须有价格，否则 402）；上限 `100000` = ×10。**最小值**：非零倍率最小 `0.0001`（= 1bp = 存储 `1`）——`0 < 倍率 < 0.0001` 无法用 basis point 表示，七个倍率写面（创建/更新组、PATCH 账号、价格变体、组价格覆盖、两条 codex 批量导入、`multipliers` map）一律返回 `400`，**不**四舍五入成 0（0 的语义是「免费」，把 `0.00004` 变成免费是资损）。倍率预检：免费用户/组余额为 0 不 402。

---

## 密钥 Keys

key 是 AI 请求（`/v1/*`）的鉴权凭证，归属一个用户与一个分组，前缀 `ck-`。**两个面分明**：用户面（`/api/user/keys`，本人可看明文、可轮换）与管理面（`/api/admin/keys`，**永不下发明文**，仅供审计/排障）。

### 额度模型（quota）

| 字段 | 类型 | 说明 |
|---|---|---|
| `Quota` | int64 | **累计最终计费金额上限，单位**（1 USD = 1,000,000,000 单位）；`0` = **不限**（且此时 `QuotaUsed` 恒 `0`） |
| `QuotaUsed` | int64 | **已消耗计费金额，单位**（后扣：请求完成后由 Recorder 周期增量回写，DB 滞后 ≤ `quota_flush_interval`） |

- **上限**：`quota` ∈ `[0, 9007199254740991]`（= JavaScript `Number.MAX_SAFE_INTEGER`，2^53−1）——上限按 UI 承载能力裁定，负数或超上限 → `400`。
- **`quota = 0` 会同时清零 `quota_used`**：显式把额度设为 `0`（= 不限）时，服务端在同一个 UPDATE 里把累计消耗一并归零。两条理由：① 不限额度下"已用"没有意义，留着只会让 UI 显示"已用 $X / 不限"；② 它是**累计**上限，不清零则历史消耗会带进下一次设额（用户刚设好额度就被旧消耗挡住）。
- **`quota_used` 的唯一服务端写点是额度更新路径**；与 Recorder 增量回写的交错是安全的——增量回写 SQL 带 `WHERE "quota" > 0` 守卫（无额度 key 恒不累计），行锁串行化下"回写先 / 清零先"两种提交顺序都收敛到 `0`，迟到的回写不会把已用量带回来。
- 额度是**软门禁**：请求热路径读内存预算快照，耗尽才回 DB 复核（见「计费 Billing」）。

### 管理面：密钥列表

`GET /api/admin/keys`（platform_admin 专属）

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `name` | string | — | 名称模糊搜索（`ILIKE '%name%'`） |
| `user_id` | int64 | — | 按归属用户收窄；缺省 = 全部用户 |
| `group_id` | int64 | — | 按归属分组收窄；缺省 = 全部分组 |
| `limit` / `offset` | int | 20 / 0 | 分页（`limit` 上限 200，超限裁剪到 200） |
| `sort` | string | `id` | 白名单：`id` / `name` / `created_at`；非法值 → `400` |
| `order` | string | `desc` | `asc` / `desc`；其他值 → `400` |

响应 `200`：`{"total": N, "rows": [AdminKey...]}`。**脱敏——响应不含 key 明文**（密钥明文绝不下发管理端）。

`AdminKey` 字段：`ID` / `UserID` / `GroupID` / `Name` / `Status`（`active` / `disabled`）/ `MaxConcurrency` / `Quota`（单位）/ `QuotaUsed`（单位）/ `CreatedAt` / `UpdatedAt` / `DeletedAt`（软删除时间戳，`null` = 存活）。

### 用户面：我的密钥

| 方法/路径 | 说明 |
|---|---|
| `GET /api/user/keys` | 我的 key 列表（`limit` 上限 200 / `offset` / `name` / `sort` / `order`）；**key 明文长期可查看/复制** |
| `POST /api/user/keys` | 创建 key（body：`name`✅ / `group_id`✅ / `max_concurrency`（`0` = 不限）/ `quota`（单位，`0` = 不限））；组须为 `public` 或已授予本人的 `private`，否则 `400` |
| `GET /api/user/keys/{id}` | key 详情（仅本人；他人 key → `404`） |
| `PUT /api/user/keys/{id}` | 更新（`name` / `status` / `max_concurrency` / `quota`；**字段缺省 = 不变**，`nil` 不落值）；仅本人 |
| `DELETE /api/user/keys/{id}` | 删除（软删除；Auth 快照增量移除——**立即失效**） |
| `POST /api/user/keys/{id}/rotate` | 轮换明文（新明文生效，旧 key 立即失效）；仅本人 |

> 用户面 `Key` 比管理面 `AdminKey` 多一个 `key` 字段（明文）。`PUT /api/user/keys/{id}` 传 `"quota": 0` 时按上文语义**同时清零 `quota_used`**。

---

## 临时额度 Temp Balances

临时额度（`temp_balances` 表）是与 `users.balance` 分离的**限时消费额度**：扣费先扣临时额度（FEFO——最早到期先扣，永久最后），剩余再扣余额（见「计费 Billing」章节）。来源两路：注册赠金（`signup bonus`，受 `default_user_temp_balance` / `default_user_temp_balance_ttl_days` 设置）与兑换码（`redemption code`，`type=temp_balance`）。金额内部恒为**整数单位**存储（1 单位 = 1e-9 USD），API 边界统一换算 USD float64（`单位 ÷ 1e9`）——与 `users.balance` 同构。两个视角分明：**管理面全量**（含过期/用尽/负扣减行），**用户面仅有效额度**。

### 管理面：临时额度列表

`GET /api/admin/temp-balances`（platform_admin 专属）

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `page` | int | 1 | 页码，**1-based**；缺省或 `< 1` 按 1（不报错） |
| `page_size` | int | 20 | 每页行数；越界（`< 1` 或 `> 1000`）→ `400` |
| `user_id` | int | — | 按用户筛选；缺省 = 全部用户 |
| `sort` | string | `expires_at` | 白名单：`expires_at` / `amount` / `created_at`；非法 → `400` |
| `order` | string | `asc` | `asc` / `desc`；其他值 → `400` |

默认排序 `expires_at asc`（**FEFO 同序**——与扣费顺序一致；管理列表惯例默认 `desc`，本端点显式归一为 `asc`）。**全量视角**：无有效过滤——含过期 / 用尽 / 负扣减行（与用户侧"仅有效额度"分明，管理需要历史与状态全量视角）。

响应 `200`：

```json
{
  "total": 2,
  "rows": [
    { "id": 1, "user_id": 7, "amount_usd": 1.5, "expires_at": "2026-09-14T10:00:00Z", "note": "signup bonus", "created_at": "2026-08-15T10:00:00Z" },
    { "id": 2, "user_id": 7, "amount_usd": 5, "expires_at": null, "note": "redemption code", "created_at": "2026-08-15T11:00:00Z" }
  ]
}
```

`amount_usd` 为 USD float64（内部单位 ÷1e9）；`expires_at` 为 `null` = **永久额度**；`note` 为固定系统备注（`signup bonus` / `redemption code`），无敏感信息。

| 状态码 | 场景 |
|---|---|
| `200` | 分页列表（增强分页范式，与兑换码/模型价格同款） |
| `400` | 非法 `sort` / `order` / `page_size` 越界 |
| `401` | admin 凭据（platform_admin JWT 或 platform_admin 管理 key）缺失或错误；普通 `user` 角色 JWT 访问 |

### 用户面：我的临时额度

`GET /user/temp-balances`（JWT 鉴权）

**强制只返回当前 JWT 用户本人的额度**——无 `user_id` 参数（对齐 `/user/stats` 模式防越权）。仅**有效额度**：`amount > 0` 且未过期（`expires_at` 为 `null` 的永久额度恒有效）；过期 / 用尽（0 元）/ 负扣减行一律隐藏。排序 `expires_at` 升序（FEFO 同序）、永久额度最后。

响应 `200`：

```json
{
  "total_usd": 6.5,
  "rows": [
    { "id": 2, "amount_usd": 1.5, "expires_at": "2026-09-14T10:00:00Z", "note": "redemption code" },
    { "id": 1, "amount_usd": 5, "expires_at": null, "note": "signup bonus" }
  ]
}
```

`total_usd` 为有效额度合计（**单位 Σ 后一次性 ÷1e9**——避免逐行浮点累加误差；无有效额度 = `0`）。

| 状态码 | 场景 |
|---|---|
| `200` | 有效临时额度列表（`rows` 空数组 = 无有效额度） |
| `401` | 无 / 非法 JWT |

---

## 日志与统计

### 查询用量日志

`GET /api/admin/usage_logs?limit=20&cursor=1234&group_id=1&account_id=2&model=gpt-4o&error_type=none&from=2026-08-06T00:00:00Z&to=2026-08-06T23:59:59Z`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `limit` | int | 20 | 每页行数（上限 200，超限裁剪到 200） |
| `cursor` | int | — | keyset 游标（上一页 `next_cursor` = 上页最后一条 id；缺失或 ≤0 = 首页） |
| `group_id` | int | — | 按分组过滤 |
| `account_id` | int | — | 按账号过滤 |
| `model` | string | — | 按模型名过滤 |
| `error_type` | string | — | 按错误类型过滤（值域收敛 `none` / `abort`——usage_logs 仅放行路径行） |
| `from` / `to` | RFC3339 | 必填 | 时间范围过滤（缺失 → 400；防无范围全分区扫描） |

> **分表设计**：`usage_logs` 只承载**放行路径明细**——成功（`error_type=none`，含免费分组/0 token 成功行，cost 不限）+ abort 半异常计费行；4xx/5xx/拒绝等失败行**不入 usage_logs**（错误审计面见 `/err_logs`，下节）。

响应 `200`：

```json
{
  "rows": [
    {
      "ID": 1,
      "RequestID": "uuid",
      "GroupID": 1,
      "AccountID": 2,
      "TemplateID": 1,
      "Model": "gpt-4o",
      "MappedModel": "gpt-4o-2024-11-20",
      "Format": "openai-chat",
      "ErrorType": "none",
      "LatencyMS": 125,
      "InputTokens": 10,
      "OutputTokens": 20,
      "TotalTokens": 30,
      "CallCount": 0,
      "PricePerCallMillis": null,
      "Cost": 500,
      "BillingTier": "auto",
      "AboveHit": false,
      "Overdraft": false,
      "CreatedAt": "2026-08-06T10:00:00Z"
    }
  ],
  "next_cursor": 1234
}
```

> **游标分页语义**：行按 id 严格降序（id 全局单调，跨分区天然有序）；`next_cursor` = 本页最后一条 id，非 null 表示还有下一页（服务端 limit+1 探测多取 1 行）；下一页请求把 `next_cursor` 原样作为 `cursor` 参数（`WHERE id < cursor`），翻至 `next_cursor` 为 null（末页）。`total` 已从契约移除（游标语义下无全量计数）。

**计费字段**：

| 字段 | 类型 | 说明 |
|---|---|---|
| `TotalTokens` | int64 | **gross 输入 + 输出** = `InputTokens` + `CacheReadTokens` + `CacheCreationTokens` + `OutputTokens`（`InputTokens` 是净额）；2026-12-07 之前的历史行按旧口径（部分格式为净输入+输出），**不回填** |
| `Cost` | int64 | 计费成本（**单位**，1 USD = 1e9 单位 = 1e-9 USD）；放行路径行可为 0（免费分组/0 token，或真值不足 1 单位） |
| `RawCost` | int64 | 原始成本（**单位**，乘倍率前——免费组 `Cost`=0 但 `RawCost` 有值，"实际消耗"口径）；bill 未装配/无价防御路径恒 0 |
| `CallCount` | int64 | 按次分量计数：图片生成 = 张数、search = 1；**不入** `TotalTokens`；0 = 无按次分量 |
| `PricePerCallMillis` | int64 (null) | 按单元价快照（**单位/单元**——search 每次 / 图片每张，**不按**每 M token 口径除 1e6）；null = 无按单元分量 |
| `BillingTier` | string | 请求 `service_tier` 归一化值：`priority` / `flex` / `fast` / `ultrafast` / `auto`（未知/空值归一 auto）；空 = 未计费路径（billing 关闭或未鉴权） |
| `AboveHit` | bool | 任一分量超 `above_threshold` 命中分段计价 |
| `Overdraft` | bool | 本次扣费透支（余额不足扣为负余额；`[billing]` 开启且允许透支时可能为 true） |

> **WebSocket 多轮：一轮一行（`request_id` 的 `#rK` 后缀）**。入站 WebSocket（`/v1/responses` 长连接）一次连接可承载多轮上游调用。记账按**轮**：每轮一条 `usage_logs`——
>
> - `request_id`：第 1 轮 = 连接级原值；第 K（≥2）轮 = 原值 + `#rK`。同一连接的多轮共享前缀，`#rK` 为第 K 轮；同一轮的 `usage_logs` 与 `err_logs` 用**同一个**派生 `request_id`，两表可直接按它关联。
> - `created_at`：取**轮起点**（不是落库时刻）；**WS 单轮（第 1 轮）的 `created_at` = 连接开始时刻**，多轮车道每一轮也各用其轮起点。副作用是它不再是「写入 DB 的时刻」，但在轮内与 `LatencyMS` 同源。由此有三个可观测影响：
>   - **分区路由**：偏移在分钟级（≤ 连接寿命），行仍落在同一日分区，无风险；跨午夜的连接，其行落在**开始日**分区。
>   - **`UnbilledLag`**：队头 `created_at` 只是近似值，偏差上界从「秒级」（flush 缓冲 + 时钟偏移）变为「连接寿命」（分钟级）——仍远小于天级护栏阈值（保留期 80%），并随游标推进收敛。
>   - **按小时桶统计**：一轮落在**开始时刻**所在的小时桶，不是结束时刻。
>   - **为什么必须这样**：`(request_id, created_at)` 是轮幂等的键（复用 `usage_logs` 既有唯一索引 `usagelog_request_id_created_at`）——同一轮两次结算必须得到同一个 `created_at`；若取落库时刻，两次结算时刻不同 ⇒ 唯一索引失效，重复行无法被 `ON CONFLICT DO NOTHING` 吸收。
> - `LatencyMS`：多轮车道 = **本轮到结算**的耗时（`settle_at − 轮起点`），**不是连接总时长**；单轮车道（SSE/非流式）语义不变。
> - 完成帧是吸收态：一轮一旦观测到 `response.completed`，之后连接抖动不会回头改这一轮的类别；未观测到完成帧就断开的轮落一条失败行（`error_type != none`），允许携带已采的部分用量。
> - 统计口径：`request_count` 因此等于**上游轮次**（含失败轮），不是连接数。前端展示请按此文案解释。

### 查询错误日志

`GET /api/admin/err_logs?limit=20&cursor=1234&group_id=1&account_id=2&model=gpt-4o&status_code=429&error_type=billing&from=2026-08-06T00:00:00Z&to=2026-08-06T23:59:59Z`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `limit` | int | 20 | 每页行数（上限 200，超限裁剪到 200） |
| `cursor` | int | — | keyset 游标（上一页 `next_cursor` = 上页最后一条 id；缺失或 ≤0 = 首页） |
| `group_id` / `account_id` / `user_id` | int | — | 按归属过滤（`user_id`：admin 看全部） |
| `model` | string | — | 按模型名过滤 |
| `status_code` | int | — | 按状态码过滤（401/429/402/4xx/5xx…全值） |
| `error_type` | string | — | 按错误类型过滤（`auth`/`429`/`billing`/`4xx`/`5xx`/`network`/`abort`…） |
| `from` / `to` | RFC3339 | 必填 | 时间范围过滤（缺失 → 400；防无范围全分区扫描） |

> **错误明细面**：`err_logs` 承载**全部错误行**——本地拒绝（401 鉴权失败/429 限流/402 余额/tier 拒绝/缺价/no_account）+ 上游失败（4xx 透传/5xx 耗尽/network）+ abort 双轨行（与 usage_logs 关联，`request_id` 关联）。错误文本落 `error_message`（域内截断 500）。

响应 `200` 行结构与上节同构（`rows` + `next_cursor`，游标语义相同——`next_cursor` 非 null 表示还有下一页），但含完整错误面字段：`StatusCode`、`ErrorType`、`ErrorMessage`、`BillingTier`（tier 拒绝审计）。

> **存储（三表分区 + 独立保留期）**：`usage_logs` / `err_logs` / `usage_stats` 均为 PostgreSQL **按日分区表**（`PARTITION BY RANGE`，分区名 `{表名}_YYYYMMDD`；usage_logs/err_logs 分区键 `created_at`，usage_stats 分区键 `bucket_time`——小时桶聚合 24 桶/日分区）。保留期独立：`usage.log_retention_days`（默认 30 天）/ `usage.errlog_retention_days`（默认 7 天短保留——错误审计）/ `usage.stats_retention_days`（默认 180 天——聚合统计长保留）；retention worker 每小时 `DROP` 过期分区（O(1)，PG DELETE 不释放空间——清理必须分区 DROP）并预建未来分区。跨分区查询按时间范围走分区剪枝。

### 查询用量统计

统计面**已按查询形状拆成四个端点**（tag `stats`；路径写在 `paths:` 里不带 `/admin`，但挂 `/api/admin` 组，故实际为 `/api/admin/stats/*`）。用户面另有 `user` tag 的两个等价端点，强制 `user_id` = 当前用户（防越权）。

| 端点 | 形状 | 响应 |
|---|---|---|
| `GET /api/admin/stats/trend` | 时间桶趋势（cube 或原始行——按 `timezone` 路由） | `StatTrendPoint[]` |
| `GET /api/admin/stats/entity-trend` | 单实体时间桶趋势（强制 `entity` + `id`） | `StatTrendPoint[]` |
| `GET /api/admin/stats/top` | 实体排行（无时间桶，恒走 cube 绝对区间） | `StatTopEntry[]` |
| `GET /api/admin/stats/ttft` | TTFT 聚合（`entity` 空 = 平台级 sketch 分支；非空 = 实体级 exact 分支） | `StatTTFTSummary` |
| `GET /api/admin/stats/capabilities` | 本部署能查多久（只读、无参数；per-deployment 常量） | `StatsCapabilities` |
| `GET /api/user/stats` | 我的趋势（= `/stats/trend`，强制 `user_id` = 当前用户） | `StatTrendPoint[]` |
| `GET /api/user/stats/ttft` | 我的 TTFT（= `/stats/ttft`，强制 `user_id` = 当前用户） | `StatTTFTSummary` |
| `GET /api/user/stats/capabilities` | 同一份能力投影（用户面变体；`/api/admin/*` 只接受 platform_admin 凭据） | `StatsCapabilities` |

**`/stats/trend`（与 `/api/user/stats` 同形）**

| 查询参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `from` / `to` | RFC3339 | 与 `window` 恰择一 | 绝对窗口（显式值为绝对时刻，不受时区改写）。与 `window` 同给、只给一端、或两者都不给 → `400` `reason=window_ambiguous`；`from` 不早于 `to` → `400` `reason=window_invalid` |
| `window` | string | 与 `from`/`to` 恰择一 | 相对窗口，**只收** Go `time.ParseDuration` 时长串（`24h` / `168h` / `2160h`）。服务端自持时钟：`to` = 当前时刻向上取整到 UTC 整点、`from` = `to` − `window`，故两端恒整点、零对齐位移。`7d` 这类日历天不是时长单位 → `400` `reason=window_invalid`（`24h` 在 DST 切换日 ≠ 一个日历天，不另立一套长度语义） |
| `granularity` | `hour` / `day` | 否（缺省 `day`） | 桶粒度 |
| `group_id` | int64 | 否 | 维度过滤（仅管理面有） |
| `model` | string | 否 | 模型过滤 |
| `timezone` | string | 否 | IANA 名（通常 = 浏览器时区；空 = UTC；非法 → `400`）决定桶界所在时区——显式 `from`/`to` 恒为绝对时刻，不受时区影响。它不再推出任何缺省窗口 |

**`timezone` 是路由键，不只是展示**：

- 时区偏移恒整点、窗内无 DST 跳变、且窗口界对齐 → 读卷积表（`usage_stats`/`usage_entity_stats`，预聚合）。界不齐时服务端把两端**向后取整到整点**换取卷积表（窗口微移 <1h，不丢服务可查的起点），生效窗口用响应头 `X-Stats-Effective-From` / `X-Stats-Effective-To` 回显。
- 无法走卷积表（`:30`/`:45` 偏移，或窗内跨 DST 跳变）→ 只能扫 `usage_logs` + `err_logs` **原始明细**分组。
- **上限不是一个固定天数**：成本上限（cost）是**保留期无关的纯常量**——分组原始行 8 天、卷积表 90 天；覆盖面另有 per-table 保留期闸门（起点早于该表保留截止 → `400`）。两者互相独立，且**真实数值随部署而变**（`usage.log_retention_days` / `usage.errlog_retention_days` / `usage.stats_retention_days`）——`GET /api/admin/stats/capabilities` 报的就是本部署的这两个量（`cost_cap_seconds` 与 `coverage_days`，`0` = 无上限）。超限一律 `400`（宁可报错，不静默残缺）。

**`/stats/entity-trend`**：窗口与 `trend` 同形（`from`+`to` 或 `window` 恰择一）。额外必填 `entity`（`account` / `user` / `key`）+ `id`（实体 id），`granularity` 必填，可选 `model`；时区路由同 `trend`。

**`/stats/top`**：必填 `from` / `to` / `entity`（`account` / `user` / `key`）/ `by`（`cost` / `requests` / `tokens`），可选 `limit`（缺省 20，`1`–`200`，超限裁剪不报错）。**不接受 `window`**——排行无预设、无对齐分支，`from` / `to` 保持必填。排行按实体聚合、**无时间桶**，数值与时区无关——`timezone` 仅接受并校验（客户端统一带浏览器时区，非法名照旧 `400`），不进查询。窗口仍过同一套判定（cost + 覆盖面），**本部署的实际上限见 `/stats/capabilities` 的 `top`**。

**`/stats/ttft`（与 `/api/user/stats/ttft` 同形）**：窗口与 `trend` 同形（`from`+`to` 或 `window` 恰择一），可选 `entity`（`account` / `user` / `key`）+ `id`（**成对使用**），可选 `model`。分位数与计数是绝对区间数值——`timezone` 仅接受并校验（非法 `400`），不进查询、不进缓存键。两个分支的窗口上限不同，**取值见 `/stats/capabilities` 的 `ttft_sketch` / `ttft_exact`**（不改常量的前提下：`entity` 空 = 平台级 sketch 分支（cube 直方图服务端合并）90 天；`entity` 非空 = 实体级 exact 分支（打 `usage_logs` 原始行 `percentile_cont`）168h）。

**`/stats/capabilities`（`/api/user/stats/capabilities` 为用户面同一投影）**：只读、无参数、可按部署缓存。返回每个读形状（`kinds` 键）的候选存储 `storages`、成本上限秒数 `cost_cap_seconds` 与覆盖天数 `coverage_days`：

- `cost_cap_seconds = 0` = 无上限（`usage_list`/`errlog_list` 是 keyset 分页，成本由分页与索引决定，与跨度无关）；`coverage_days = 0` = 该表未启用分区保留（覆盖闸门关闭）。
- 两个量**互相独立**：成本上限是保留期无关的纯常量（扫 10 天日志的成本与保留了多少天日志无关），覆盖天数取自该读路径实际要读的表（读多张表取最保守者——统计面 raw 读 `usage_logs` + `err_logs`，故为 `min(两表保留期)`；`errlog_list` 只读 `err_logs`，故就等于 `errlog_retention_days`）。
- 它只报**按部署恒定**的事实，**不报"这个时区能否用卷积表"**：后者是逐请求判定（依赖窗口位置），由下面的回显头与 400 机读字段承担。前端按它裁剪选择器与窗口上限（不再有客户端硬编码）。

**成功响应回显头**（`/stats/trend`、`/stats/entity-trend`、`/api/user/stats`——这三个端点 200 体是**裸数组**，加字段即破坏契约，故回显走头）：`X-Stats-Effective-From` / `X-Stats-Effective-To`（RFC3339，UTC，本次读取**真正使用**的半开窗口）/ `X-Stats-Storage`（`cube` / `raw`）。`/overview` **没有**回显头——它的窗口由服务端按 `days` 自算、恒为本地日界（整点），从不发生位移。

**拒绝时的机读字段**（`400` 响应体，全部**可选**，故既有客户端零影响）：`reason`、`storage`、`limit_seconds`、`effective_from`、`effective_to`、`retention_days`。`reason` 取值：`window_invalid`（必填/倒序/`window` 时长串不可解析——此时**只有** `reason`，没有可报的存储与上限）、`window_ambiguous`（`from`/`to`/`window` 未恰择一：两态都给、只给一端、或纳入端点上两者都不给——同样**只有** `reason`）、`window_too_long`（请求跨度超过该形状的成本上限，携 `limit_seconds`）、`raw_horizon` / `cube_horizon`（起点早于所要读表的保留截止，携 `retention_days`）。`error` 的人读文案形态不变。

`StatTrendPoint` 字段：`BucketTime` / `RequestCount` / `ErrorCount` / `CallCount` / `InputTokens` / `OutputTokens` / `TotalTokens` / `CacheReadTokens` / `CacheCreationTokens` / `Cost` / `RawCost` / `TTFTAvgMS` / `TTFTMaxMS`。

- `Cost` / `RawCost`（float64 **USD**）= 内部单位 ÷1e9，与价格 API、`/api/admin/overview` 口径一致（破坏性变更：旧版为毫分 int64）。`RawCost` 是乘倍率前的"实际消耗"口径（免费组 `Cost` 为 0 但 `RawCost` 有值）。
- `CallCount` = 按次调用计数（图片生成张数 / search 次数；**不入** `TotalTokens`）。
- `TotalTokens` = **gross 输入 + 输出** = `InputTokens` + `CacheReadTokens` + `CacheCreationTokens` + `OutputTokens`（`InputTokens` 是**净额**，不是总输入）；2026-12-07 之前的历史行按旧口径（部分格式为净输入+输出），**不回填**，故本序列存在跨期跳变。
- 缓存命中率 = `CacheReadTokens / (InputTokens + CacheReadTokens + CacheCreationTokens)`（分母是**总输入**，不是 `InputTokens`；前端派生量，契约无此字段）。
- `TTFTAvgMS` = `TTFTTotalMS / TTFTCount`（无样本 0）；`TTFTMaxMS` 最大值。

`StatTopEntry` 字段：`EntityType` / `EntityID` + 与 trend 同名的计数与 `Cost` / `RawCost`（USD）+ `TTFTAvgMS` / `TTFTMaxMS`。

`StatTTFTSummary` 字段：`Count` / `AvgMS` / `P50MS` / `P95MS` / `P99MS` / `MaxMS` / `Source`（`exact` = 实体级原始行分位；`sketch` = 平台级 cube 直方图合并）。

> `TTFT*` 统计**仅含首 token 流式请求**（非流式 / 失败 / 无首 token 行不计）。前端跨行合并语义：avg 加权（`Σ(avg×count)/Σcount`）、max 取最大、**pN 取请求量最大维度行的近似值**（分位数不可跨行合并）。

> 统计由**离线聚合 worker** 每 5 分钟从 `usage_logs` / `err_logs` 重算落盘（watermark + 覆盖语义），查询结果可能有 ≤5 分钟延迟；错误桶 = abort 行（usage_logs 全字段）+ 纯错误行（err_logs count 语义，tokens/cost/TTFT 恒 0）；拒绝行（限流）随 err_logs 采样——风暴时错误计数可能低估。

---

## 管理端总览

### 总览聚合

`GET /api/admin/overview?days=7&group_id=1`——dashboard 主数据一站式聚合

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `days` | int | 7 | 趋势天数（含今日；上限 30） |
| `group_id` | int | — | 按组过滤聚合（summary/trend；缺省全局） |

响应 `200`（`OverviewResponse`）：

```json
{
  "summary": {
    "requests": 12345, "errors": 234, "err_rate": 0.019,
    "cost_usd": 1.23456, "call_count": 12,
    "input_tokens": 0, "output_tokens": 0, "total_tokens": 0,
    "cache_read_tokens": 0, "cache_creation_tokens": 0,
    "ttft_avg_ms": 620.5, "ttft_max_ms": 3800,
    "ttft_p50_ms": 500, "ttft_p90_ms": 1500, "ttft_p95_ms": 2100, "ttft_p99_ms": 3400
  },
  "trend": [
    { "date": "2026-08-14", "requests": 2345, "errors": 45, "cost_usd": 0.23456,
      "tokens": 99999, "call_count": 3,
      "ttft_avg_ms": 610.2, "ttft_max_ms": 3500,
      "ttft_p50_ms": 490, "ttft_p90_ms": 1400, "ttft_p95_ms": 2000, "ttft_p99_ms": 3200 }
  ],
  "accounts": { "active": 12, "failed": 1, "disabled": 2,
                "inflight_status": "complete", "concurrency": 3, "max_concurrency": 40 },
  "resources": { "templates": 8, "groups": 4, "users": 15 },
  "err_top": [ { "name": "account-01", "err_rate": 0.05, "err_count": 12 } ],
  "alerts": { "billing_lag_ms": 12345, "billing_unbilled_rows": 123, "billing_quarantined_rows": 0 }
}
```

- `summary`：今日汇总（请求 `timezone` 时区日界，缺省 = UTC），`cost_usd` 为 USD（单位 ÷1e9），`ttft_*` 口径同 `/api/admin/stats/ttft`
- `trend`：近 N 天日桶（SQL 侧按请求时区日界聚合；`tokens` = input+output+cache 合并；DST/半小时偏移时区扫原始明细，超上限 = 400——上限见 `/api/admin/stats/capabilities` 的 `summary`/`days`）
- `accounts`：账号健康分布和 `max_concurrency` 上限合计来自调度器快照，不按组筛选。`active` 表示启用且未失效，不保证当前能派发；`failed` 表示已启用但运行时失效；`disabled` 表示停用，含重新接入后待核实的账号。
- `accounts.concurrency`：集群在途租约合计。即使已删账号的凭据绑定暂时没有新账号接手，旧请求或连接仍占用的名额也计入合计；不乘副本数，也不按当前上限截断。`accounts.inflight_status` 与账号列表同义，`partial` 只含有效样本，`unavailable` 时 `0` 仅作占位。
- `err_top`：账号维度错误率 Top5（调度器 EWMA，`name` = 账号名）
- `alerts`：billing 游标积压观测（lag 族——`billing_lag_ms` 时滞毫秒 / `billing_unbilled_rows` 未扣费行数 / `billing_quarantined_rows` 隔离行数累计）
- 慢聚合结果内部 TTL 30s 缓存（键含 `days`/`group_id`、请求 `timezone` 与该时区日界）；统计本身为离线聚合产物（≤5 分钟陈旧）。账号在途数与观测状态不走这份缓存，使用上述 2 秒集群观测。

### 实时并发排行

`GET /api/admin/users-top?top=20`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `top` | int | 20 | TopN（上限 100） |

响应 `200`：

```json
{
  "users": [ { "user_id": 3, "email": "alice@x.com", "concurrency": 12 } ],
  "other_concurrency": 45,
  "inflight_status": "complete"
}
```

- 按用户汇总集群门禁在途数，正值降序、同分按 `user_id` 升序取 TopN；`other_concurrency` 为其余在途用户合计。
- 与账号在途数共享 2 秒集群观测，但用户门禁与账号租约计数不必相等。`inflight_status` 为 `partial` 时排行与其余合计仅基于有效样本；`unavailable` 时空榜与 `0` 仅作占位。

### 运维观测

`GET /ops/workers`——worker 运行状态（billing / invalidate / notify / pricing / retention / usage / **stats-agg** / **quality-sync** 等，各 worker `Stats()` 原样输出；路由计划编译器不是独立 worker——它是 scheduler 内的串行编译道，成功/失败新鲜度经 scheduler Stats 上报）。`stats-agg`（离线聚合 worker）四字段：

| 字段 | 说明 |
|---|---|
| `watermark_unix_ms` | 聚合水位（毫秒；0 = 未初始化/首轮未完成） |
| `last_buckets` | 上轮写入桶数（失败轮保留上轮值） |
| `last_rows` | 上轮消费明细行数（三查询合计） |
| `last_duration_ms` | 上轮耗时（毫秒） |

`retention`（分区保留 worker）除巡检时刻与逐表 DROP 计数外，另有一组**保留期兜底观测**——路由事实表的有界性完全依赖该 worker 在跑，worker 停摆或 DROP 持续失败时分区会**静默无界增长**，这组字段是该失效的唯一观测面。聚合值是告警，分表值是诊断（一表 DROP 失败而另一表健康时，聚合只显示漂移，分表值才指出故障表）：

| 字段 | 说明 |
|---|---|
| `oldest_partition_unix_ms` | `routing_quality_fact` / `routing_flow_fact` 两张表的最老分区下界（毫秒；0 = 无分区）。**早于观测保留 cutoff（`routing.observation_retention_days`）即 Warn**——正常巡检下不可能出现 |
| `partition_count` | 上述两张表的分区总数 |
| `quality_partition_count` / `quality_oldest_partition_unix_ms` | `routing_quality_fact` 单表分区数 / 最老分区下界（毫秒；0 = 该表无可解析分区） |
| `flow_partition_count` / `flow_oldest_partition_unix_ms` | `routing_flow_fact` 单表分区数 / 最老分区下界（口径同上） |
| `last_dropped_routing_quality_partitions` / `last_dropped_routing_flow_partitions` | 最近成功轮两张事实表各自 DROP 分区数（失败轮保留上轮值；0 也可能 = 无过期分区，是否失败看 Warn 日志） |
| `snapshot_state_rows` | `routing_flow_snapshot_state` 当前总行数（普通表，无分区可 DROP，DELETE 失败即无界增长） |
| `undated_partition_count` | 名解析失败的分区数（既不计数也不 DROP，只能人工介入） |
| `partition_stats_stale` | `true` = 分区统计查询失败，当前呈现的是上轮过期值（`last_patrol_unix_ms` 仍推进） |
| `routing_observation_retention_days` | 路由观测保留天数（`oldest_partition_unix_ms` 的 cutoff 解释口径：`cutoff = now - 本值`） |

---

## 规则 Rules

规则引擎是路由健康政策的唯一升级通道：上游 attempt 结果事件按 `priority` 升序逐规则首中匹配，命中即执行 `then` typed 动作（`throttle` 瞬时限流 / `fail_account` 终态判死 / 响应塑形）。规则变更（增删改）即时生效（自动触发引擎重载 + NOTIFY 全实例同步）。

### 规则模型

| 字段 | 类型 | 说明 |
|---|---|---|
| `name` | string | 规则名（唯一） |
| `priority` | int | 优先级（唯一，升序匹配、首中即停） |
| `enabled` | bool | 缺省 `true`；`false` = 停用（不参与匹配） |
| `when` | object | 匹配条件（字段白名单，未知字段拒绝 400） |
| `then` | object | 动作集（`throttle` / `fail_account` / `response_code` / `custom_message`，见下） |

`when` 字段（全部可选，nil = 不限）：

| 字段 | 类型 | 说明 |
|---|---|---|
| `kind` | string | `ok` / `429` / `4xx` / `5xx` / `network`（nil = 任意事件） |
| `http_status` | int | 上游状态码等值匹配 |
| `error_message_contains` | string | 错误消息子串匹配 |
| `account_id` / `template_id` / `group_id` | int | 维度等值匹配（nil = 不限） |
| `model` | string | 模型等值匹配（最终请求模型，映射后 sel.Model / MappedModel；无映射时退化为请求模型；空串非法，validate 拒绝） |
| `window_seconds` | int | 统计窗口（≥1，缺省 60；固定粒度近似，误差 ≤ 一个粒度） |
| `count_429_ge` / `count_failure_ge` / `count_ok_ge` / `count_total_ge` | int | 窗口内计数阈值（≥0）；`count_failure_ge` 语义 = 失败事件桶（4xx/5xx/network 并入） |
| `ratio_429_ge` / `ratio_failure_ge` | float | 窗口内比例阈值（[0,1]，**必须配 `count_total_ge`**）；`ratio_failure_ge` 分母为失败事件桶 |

`then` 动作：全空 `{}` 合法，命中后不惩罚、不覆写状态码或文案。只有原状态非零、非账号级终止且有可公开内容的拒绝才按协议透传。网关不把内部诊断当作公开文案。

| 字段 | 类型 | 说明 |
|---|---|---|
| `throttle` | object | typed 瞬时限流：`{scope: account\|account_route, mode: retry_after\|open, duration_ms?, use_reset}`。`scope=account` 作用该账号全部 RouteClass；`account_route` 只作用命中的单 RouteClass（并**有意传播**到同账号映射同质量类的其它 RouteClass）。`mode=retry_after` 要求 `use_reset=true`（上游 Reset 头优先，`duration_ms` 可选回退）；`mode=open` 要求 `use_reset=false` 且 `duration_ms > 0`（固定摘除窗口）。普通冷却到期由 Sync 核实，不等同于强制额度复核 |
| `fail_account` | bool | `true` = 命中即判死（终态失效：`failed_at` + `failure_source=rule`，CAS fenced；恢复唯一入口 `POST /accounts/{id}/recover`） |
| `response_code` | int | 缺省/null = 沿用上游状态码，无状态码时用 502；设置 = 覆写为指定码（400-599） |
| `custom_message` | string | 缺省/null = 按协议使用可公开的拒绝内容，否则无状态码时返回 `Upstream request failed`，有状态码时返回 `upstream rejected request`；设置 = 覆写为固定文案（禁止空串） |

`throttle` 与 `fail_account` 互斥（一条规则只出一个健康动作）。原始 429/5xx 事件本身**不直接**改变健康——只有命中规则的 `then` 才产生 `throttle`/`fail_account`（种子规则是无窗口条件的单 kind 匹配，单事件即命中；自定义规则可叠加窗口阈值）；质量统计即时吸收每次 attempt 结果，两者互不重复记账。

种子规则（规则表为空时引擎重载自动写入，共 7 条）：`kind=429` → retry_after 瞬时节流（上游 Reset 头优先，缺失回落 30s；**配额族里的耗尽族**——`QuotaExhaustionCodes()` 的 4 个码——另带 10m 的相对冷却下限，即 `max(30s, 10m)`）+ 文案 "rate limited"（码透传 429，priority 10）、`kind=4xx + http_status=400` → 不覆写、不惩罚（priority 15）、`kind=5xx + error_message_contains="overload"` → 不覆写、不惩罚（priority 16；种子只在规则表为空时写入，**已有部署里的这条规则不会自动更新**——要让它对已提交的流内失败生效，需在规则管理页去掉它的 `http_status=503` 条件）、`kind=network + error_message_contains="overload"` → 502/"Upstream request failed" 不冷却（priority 17；无 `throttle`/`fail_account`，覆盖所有 `kind=network` 且文案含 overload 的未提交 in-band 失败；**已有部署的规则表非空时不会自动写入这条种子**——播种只在规则表为空时发生：需管理员在规则页新增一条 `kind=network + error_message_contains="overload"` 规则，按种子设 `response_code=502` + `custom_message="Upstream request failed"`、不设 `throttle`/`fail_account`，且 `priority` 选空闲值并 < 25（如 17；≥ 26 会被 `seed-network`（p25）抢先命中、5s 冷却照旧），或清空规则表待引擎重载重播种子）、`kind=timeout` → 10m 摘除 + 502/"Upstream request failed"（priority 18；`error_type=timeout` = 网关等不到上游产出——SDK WS 读空闲 / 网关 `UpstreamStreamTimeout`；**不带** `http_status` 条件：已提交的流内失败恒无状态码，带条件即永不命中。冷却条件：仅在**本轮零业务帧**时投递该健康事件，已发帧的 timeout 只记日志不冷却）、`kind=5xx` → 10m 摘除 + 502/"Upstream request failed"（priority 20）、`kind=network` → 5s 摘除 + 502/"Upstream request failed"（连接级独立冷却，priority 25）。**无 ok 恢复种子**：普通冷却由 RuntimeHealth 处理——OPEN/RETRY_AFTER 窗口内不探测（跑满 TTL，到期按 Sync 保留规则回归：多数直接回 READY 交还真实流量，保留转换才进 PROBING）；人工恢复尽力清除记录，不写 PROBING，也不主动探测。探针只服务当前运行期的 PROBING 条目，单 permit、两次成功 READY。api_key 族无合成探测面（/v1/models 与流量无关，已删除——PROBING 视为通过，恢复由时间窗+真实流量判定），codex 族走 SDK usage 快照。成功事件不驱动状态机。删除全部规则后，下次引擎重载（任意规则 CRUD 或重启）会自动重新播种；播种仅看规则表**为空**——全部禁用（行仍在）不触发播种，引擎以零规则运行。

### 事件模型与匹配语义

- **事件来源**：上游 dispatch attempt 结束时通常产生一个事件 `{kind, http_status, error_message, account_id, template_id, group_id, model, occurred_at, reset_at, candidate_fingerprint}`，经有界队列投递规则 worker 匹配（队列满时丢弃并计数告警，不阻塞请求路径——**整链 best-effort 是有意契约**：风暴下允许丢事件，不丢请求）。
- **Codex 后端 Responses 容量拒绝例外**：若网关核实首跳为容量拒绝（429），首条匹配规则与默认 `seed-429` 完全一致，且决定等待后用原输入重试同一账号，则该跳仍记为 429 失败并计入质量统计，但不投递健康事件、不触发默认节流。即使等待未获准、中途取消或同号预留失败，也不补投。自定义惩罚规则不适用此例外，后续尝试（同号或换号）均按当时的规则处理。
- **条件投递**：仅当规则集中存在 `when.kind` 为 `nil`（任意）或 `ok` 的规则时，`ok` 事件才进入匹配；否则 ok 事件直接被跳过（性能优化）。ok 事件只服务于自定义观测/恢复类规则（种子规则不含 ok 规则——普通冷却由 RuntimeHealth 处理，见上节）。
- **首中即停**：规则 worker 对收到的事件按 `priority` 升序逐规则匹配，首个命中即执行其 `then` 全部动作，不再继续。
- **命中不清零窗口**：计数窗口为滑动窗口，命中不重置计数（自然衰减）；统计窗口固定粒度近似，误差 ≤ 一个粒度。
- **throttle 语义**：命中 `then.throttle` 时，RuntimeHealth 按账号或路由记录 `RETRY_AFTER` 或 `OPEN`，各实例通过 Redis 同步。普通冷却经 Sync 核实过期后可直接回 `READY`；重启后保留的记录才可能转入 `PROBING`。强制额度暂停到期仍须单次真实请求复核。
- **fail_account 语义**：命中即走统一 FailureHandler：进程本地 fail-closed latch 先生效（本实例立即禁选，同代际静态重载不清除），PG CAS 成功才落 `failed_at` + C +1（K 不变——失效写入不是身份写入）+ 组级 NOTIFY（其它实例收敛；PG 写失败不重试——latch 兜底本实例，远端由其它路径收敛）。
- **动作生效即时性**：规则增删改自动触发引擎重载（全实例同步，重载清窗口计数）；命中动作本地即时应用，持久化/跨实例同步走有界队列尽力投递（可丢，无 outbox——四类丢弃指标 ops 可见）。

### 创建规则

`POST /api/admin/rules`

```json
{
  "name": "escalate-on-5xx",
  "priority": 40,
  "enabled": true,
  "when": { "kind": "5xx", "count_failure_ge": 5, "window_seconds": 60 },
  "then": { "throttle": { "scope": "account", "mode": "open", "duration_ms": 30000, "use_reset": false } }
}
```

响应 `201`：创建后的规则（含 `id`/`created_at`/`updated_at`，`when`/`then` 原样返回）。


> **复合多值 IN（fresh setup）**：
> - `when.http_status_in` / `when.model_in` / `when.error_message_contains_in` 为可选数组，与同名单值字段**互斥**（同时提供 → `400`）
> - 同字段**OR**语义（`model_in: [a,b]` 任一命中即过），跨字段**AND**，按 `priority` 首条命中
> - `model`/`model_in` 匹配**最终请求模型**（sel.Model/mapped），响应/状态/日志三面一致
> - 元素校验：`http_status_in` 400-599且去重，`model_in`/`error_message_contains_in` 非空去重；`kind=ok` 拒 `error_message_contains_in` 
> - Upgrade: `DisallowUnknownFields` 下旧部署发 `_in` 判 `400`，新库 **fresh setup 空库重建**（无迁移）
> - 性能：复合 IN 预编译集合，Classify 零分配（与 strip_scan 热路径纪律对齐）

### 规则列表

`GET /api/admin/rules?enabled=true`（`enabled` 可选，缺省返回全部；priority 升序，无分页）

响应 `200`：`{"total": N, "rows": [...]}`。

### 更新规则

`PUT /api/admin/rules/{id}`——部分更新：未提供的字段保持原值（`when`/`then` 提供即整体替换）。

响应 `200`：更新后的规则；`404` 含缺失 id。

### 删除规则

`DELETE /api/admin/rules/{id}`——响应 `204`；`404` 含缺失 id。

`POST /api/admin/rules/batch-delete`——请求体 `{"ids": [...]}`（1-100 条，自动去重）；事务全成或全败；响应 `200` `{"deleted": N}`；`404` 消息含缺失 id。注意：批量删除后触发规则引擎重载，若规则表删空则下次重载自动重建种子规则。

### 错误语义

| 状态码 | 场景 |
|---|---|
| `400` | `when`/`then` 含未知字段、`kind` 非法、计数为负、`window_seconds` < 1、比例越界或缺 `count_total_ge`、`throttle` 组合非法（scope/mode/duration/use_reset 真值表不满足、与 `fail_account` 并现）、`custom_message` 空串 |
| `409` | `priority` 或 `name` 唯一冲突 |

> 配置变更：`scheduler.cooldown_429` / `scheduler.backoff_base` / `scheduler.backoff_max` **已移除**（不向后兼容）——配置含这些键将启动失败（未知键报错）。429 节流、错误摘除与恢复节奏统一由规则引擎的种子规则与自定义 typed 动作（`throttle`/`fail_account`）接管。

---

## 探测规则 Probe Rules

探测规则是**只读的观测面**：账号 × 规则一格一测，写状态格与账号级条件投影，**不影响路由、不影响调度、不摘账号**。规则本身是普通配置（拥有者作用域内可读写），供应商面路径前缀为 `/api/user/supplier`，语义一致。

| 方法/路径 | 语义 |
|---|---|
| `GET/POST /api/admin/probe-rules` | 列表 / 创建 |
| `PUT/DELETE /api/admin/probe-rules/{id}` | 全量更新（revision 因此推进，旧状态格随之作废）/ 删除（状态格级联） |
| `POST /api/admin/probe-rules/{id}/run` | **人工试跑**：不落库、不推进状态机，回执带上游原文（`test`）与事实旁注（`verdict`）；`test.output_preview` 就是 `verdict` 判定（`expect_regex`）消费的那份正文，`test.preview_truncated` 与 `verdict.preview_truncated` 是同一字段的两次投影；无可探账号时 `skipped=true` 且两者为 `null` |
| `GET /api/admin/probe-rules/states` | 账号 × 规则状态格（分页）；参数 `rule_id` / `account_id` / `label` / `limit` / `offset`；`label=key=value`（非法文法 ⇒ 400） |
| `GET /api/admin/accounts/{id}/conditions` | 账号级条件投影（`items` = 批末快照，`labels` = 现算派生标签） |

**规则字段**（`ProbeRule` / `ProbeRuleInput`）：

| 字段 | 类型 | 语义 |
|---|---|---|
| `targets` | object | 三维选择器 `{groups[], templates[], accounts[]}`：维度内 OR、维度间 AND、空维度 = 不约束、三维全空 = 拥有者作用域内全部账号。单维 ≤200、合计 ≤500；引用不命中者 fail-closed（不探测），并在读面 `target_summary.unmatched` 里报出 |
| `format` | enum | 四种文本格式（`openai-images` / `openai-search` 不进规则面） |
| `kind` | enum | `answer` / `reachability` / `latency`；`kind != answer` 时 `expect_regex` 必须为空 |
| `latency_budget_ms` | integer | `kind=latency` 必填 ≥1；其它 kind 必须为 0（DB CHECK 双向等价） |
| **`labels`** | object | **规则声明的 label**（`key → {value, when}`）：key 形如 `probe.quality`（至少一段命名空间），value `[a-z][a-z0-9_-]{0,31}`，每条规则 ≤8 条。`when` 是 1..3 条**事实**的 AND，词表**封闭**：`min_consecutive_failures`（连续失败 ≥N）、`min_consecutive_answer_failures`（**`kind=answer` 且**连续答错 ≥N）、`min_latency_ms`（时延 ≥N）；阈值必须 ≥1。缺省 `{}` = 这条规则不打任何 label（**服务端不种子**：新建 answer 规则默认带 `probe.quality=degraded` 是控制台的表单初值）。非法 key/value/事实/阈值/条数 ⇒ 400 且文案点名哪条 label 哪个字段。库内无法解析时读面返回 `{}` + `labels_corrupt=true` |
| `expect_regex` | string | 空串 = 只要求 probe 成功；非空须为可编译的 RE2 |

**状态格**（`ProbeRuleState`）只装**观测事实**，不装结论：`availability_status` / `assertion_status` / `latency_ms` / `status_code` / `error_class` / `preview_truncated` / `probed_at`（可空：本版本之前的行没有真观测时刻）+ 两个计数（`consecutive_failures` / `consecutive_answer_failures`）+ 服务端派生的 `labels`（key → value）。**`outcome` / `reason` 已删除**（迁移 `0011_probe_legacy_contract`），`labels` 从不落库：它是「该行事实 + 该行所属规则**声明的** label」的求值结果（判据词表同上，`min_consecutive_answer_failures` 带 `kind=answer` 前置项）。

- `pass` 会把两个计数清零 ⇒ `consecutive_answer_failures > 0` 已隐含「当前结论不是 pass」，派生谓词不再看断言列。
- 答错（probe 成功、断言不成立）只推进两个计数、`error_class` 为空；凭据过期/超时/上游错误等**永久性条件**只推进 `consecutive_failures`，不计入 `consecutive_answer_failures`（因此不会命中 `min_consecutive_answer_failures` 这类 label）。
- 预览被截断 ⇒ `preview_truncated=true`、`assertion_status=unknown`（不可判定，不当作答错）。
- 账号级 `labels` 只认 **fresh** 行（`probed_at` 非空 + 双向 fencing），与 `items` 同一份判据；同一 key 多值时取**最小 `rule_id`** 的声明（确定性 tie-break）。


## 路由观测 Routing

智能路由数据链：热路径每次 attempt 终态进 quality recorder（内存归并），`quality-sync` worker 串行 loop 定期把质量行**逐行绝对量 UPSERT 进质量事实表**（`routing_quality_fact`——唯一质量存储，无实例分钟表、无重算车道、无脏位/水位），flow 快照则**直写**（`routing_flow_fact`，按 `instance_src` 分片、整分片替换——无下游重算）。观测保留深度由 `[routing] observation_retention_days` 决定（默认 7 天，独立于 `usage.stats_retention_days`）；同一保留巡检对两张事实表按 cutoff DROP 日分区，并清理 `routing_flow_snapshot_state`。选号面为 **plan-only**：无计划外车道，AI 派生身份一律由编译计划背书；冷启动窗口（编译决策视图未发布）与编译滞后窗口（静态已装载、该路由桶尚未编出 → `ErrPlanNotReady`）AI 流量一律 `503` + `Retry-After: 1`（管理面/用户面/healthz 不经此门，空库照常发布空决策）；仅真正不可路由（模型未映射/格式无候选/组不存在）fail-closed `404`（不再以占位身份转发）。

三只读观测端点（数据源钉死两张事实表 routing_quality_fact / routing_flow_fact 与当前发布 RoutingView——不查 raw logs、不按历史 generation 查询）：

| 方法/路径 | 说明 |
|---|---|
| `GET /api/admin/routing/plan` | 当前发布路由计划解释：generation + 全路由 primary/explore/degraded 候选发布序 + explore 权重/累积表 + 候选静态身份。空视图 = generation 0 空计划（`routes: []`），不是错误。稳态探索份额 ExploreBP（无 Primary=10000bp；否则 100+min(400, ⌈400×unknown/eligible⌉)bp，上限 500bp）编入计划，请求侧按 canonical 哈希 + 该份额每请求定车道。每路由附带事故状态 `incident`（`active/kind{domain|model|both}/comparable/degraded/domains/evaluated_minute`，detect+surface——不改车道、不节流、不探针；ops `scheduler` 卡 `active_incidents` 计数）。**查询参数**：`search`（标签模糊匹配，大小写不敏感；匹配 `model` / `format` / `operation_tag` / `group_id` 十进制串）、`route`（64-hex；给定则**优先于 `search`**，只返回该路由；非法 hex → `400`，未知 → `404`）、`offset`/`limit`（路由分页，缺省 0/20，上限 200）、`candidates_offset`/`candidates_limit`（**每个返回路由各自**的候选分页，缺省 0/20，上限 200；**显式 `0` = 不返回候选**）。**响应新增** `total_routes`（`search` 过滤后总数）与每路由 `candidates_total`（切片前总数） |
| `GET /api/admin/routing/frontier?route=<64hex>&from&to&offset&limit` | 质量-成本前沿（窗口 rollup × 当前计划候选连接）：Wilson95 成功区间 + TTFT 区间 + 输入侧单位采购价，Pareto 前沿标记；窗口 ≤90 天，`offset`/`limit` 缺省 0/20、上限 200（超出钳制）。**排序与前沿标记在切片之前**，故分页不改变前沿判定；响应含 `total_candidates`（完整候选数，不受分页影响）。TTFT 区间仅由流式首 token 样本贡献（非流式/失败不计入 `ttft_n`）。**`input_unit_cost` 的单位是「单位/1M 输入侧 token」**（1 USD = 1e9 单位，与 compiler 同式；属明细/计数面，API 边界不做 USD 换算，`cost_known=false` 时无意义） |
| `GET /api/admin/routing/flow?route=<64hex>&from&to&offset&limit&accounts` | 路由 flow 聚合（Sankey 数据）：RouteClass → (ordinal, lane) → Account → Outcome 完整链边，按 terminal_at 归属；窗口 ≤90 天。`offset`/`limit`（缺省 0/20，上限 200）**只作用于边表分页**；`accounts`（缺省 20，上限 200）**只作用于桑基每层保留账号数**（其余折叠为 `folded=true` 的占位节点）。**`lanes` 只是完整边集的一页**；守恒计数、`total_edges`、`stale_generation_present` 与 `sankey` 恒在**完整边集**上算，与当前页无关。响应：`total_edges`（完整边**行**数，驱动前端翻页器）、`stale_generation_present`（布尔：完整边集内是否存在 `min_generation != plan_generation` 的边行）、`sankey`（服务端折叠后的 `RoutingFlowGraph`：`edges`/`account_limit`/`folded_accounts`/`folded`）。`folded_accounts` 是**各 `(ordinal,lane)` 层被折叠账号数之和**（同账号两层都折叠则计两次），故**不是**去重账号数 |

**缓存亲和（请求级软亲和，非硬钉位）**：请求携带 `prompt_cache_key` / `conversation_id` / `session_id`（按此优先级取首个非空字符串；REST 面单遍提体扫描、responses-ws 从首帧提取，search 不参与）时，键值经 FNV-1a 哈希在一致性哈希环（每域 32 虚拟节点）上定位属主缓存域，计划内属主域候选整体前置、其余候选按原相对顺序顺延——候选集合与 1–8 次尝试上界不变。账号 `cache_domain` 相同 = 共享域（互相亲和命中），`null` = 账号私有域（仅自身可被亲和命中）。无亲和键 = 严格按计划编译原序执行。跨轮次硬续聊钉位（continuation pinning）见对应 continuation 接口与行为约束。

flow 守恒与丢失口径（三者独立，不得混为上游失败）：`incomplete_chain_dropped` = 本进程已观察 cleanup 缺 terminal；`flow_overflow_dropped_chains` = 故障预算淘汰链；`process_crash_loss_unobservable` 恒 `true`（硬崩缺口不可量化）。

旧代际徽标口径：服务端只输出**精确布尔** `stale_generation_present`（完整边集内存在 `min_generation != plan_generation` 的边行），前端据此显示/隐藏徽标，**不再计算占比**——`stale_chains` / `total_chains` 两字段已退役。退役理由：合并层把多代际的链折叠进一行（`chain_count` 求和、`min_generation` 取最小），链次加权谓词只能给出**上界**（一行只要含任一旧代际链就整行计入；例：一行折叠 `{gen5:10, gen6:7, gen7:5}` 存为 `chain_count=22`、`min_generation=5`，`plan_generation=7` 时 22 全算陈旧而实际只有 17），而精确的逐代际链数不可存（"当前代际"是移动靶）。布尔是**行级谓词**，无归属误差：`min_generation` 恰为该行链的最老代际，故谓词为真 ⟺ 窗口内存在非当前计划代际的链。**精确性前提**：`generation` 随发布单调不减，故存量行恒有 `min_generation ≤ plan_generation`；未来代际竞态（行内含更新代际但 `min_generation == plan_generation`）不在目标场景内。布尔基于**完整边集**，翻页不变。

---

## 兑换码 Redemption Codes

兑换码是资源发放的通用载体（计费前基础设施）：生成一批码 → 分发给用户 → 用户在 `/user/redemptions` 兑换 → 资源按码类型即时生效。管理面 5 个端点 + 用户面 2 个端点。

### 生成兑换码

`POST /api/admin/redemption-codes`

请求体：

```json
{
  "type": "balance",
  "value": 100,
  "remark": "618 活动",
  "expires_at": "2026-12-31T23:59:59+08:00",
  "resource_expires_at": "2027-01-15T00:00:00+08:00",
  "max_uses": 1,
  "count": 5
}
```

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `type` | string | ✅ | 枚举：`balance` / `concurrency` / `temp_balance`；非法 → `400` |
| `value` | double | ✅ | 面值：`balance`/`temp_balance` = **USD**（如 `10` = $10；`concurrency` = 并发数，必须整数否则 `400`）；`> 0`，否则 `400`（存储单位，API 边界换算） |
| `remark` | string | 否 | 备注 |
| `expires_at` | datetime | 否 | 码**未兑换即过期**；缺省 = 永久；必须晚于当前时间（过去时间 → `400`） |
| `resource_expires_at` | datetime | 否 | 兑换后**资源到期**；`temp_balance` 必填且必须晚于当前时间，其余类型恒为 `null` |
| `max_uses` | int | 否 | 可兑换次数：`1` = 单次码（缺省）；`>1` = 多人码；`< 0` → `400` |
| `count` | int | 否 | 一次生成个数 `1–1000`（缺省 `1`）；`0` 或缺省 = 1；越界 → `400` |

响应 `200`：生成的完整码列表（`count` 个，码格式 `XXXX-XXXX-XXXX-XXXX`（16 字符，熵 ~80bit），字符集去易混淆的 `I/O/0/1`）。

```json
{
  "codes": [
    {
      "ID": 1,
      "Code": "JQVF2X-LD7SJQ",
      "Type": "balance",
      "Value": 100,
      "Remark": "618 活动",
      "ExpiresAt": "2026-12-31T23:59:59+08:00",
      "ResourceExpiresAt": null,
      "MaxUses": 1,
      "UsedCount": 0,
      "Status": "active",
      "CreatedBy": 0,
      "CreatedAt": "2026-08-08T10:00:00Z",
      "UpdatedAt": "2026-08-08T10:00:00Z"
    }
  ]
}
```

### 兑换码列表

`GET /api/admin/redemption-codes`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `page` | int | 1 | 页码，**1-based**；缺省或 `< 1` 按 1（不报错） |
| `page_size` | int | 20 | 每页行数；越界（`< 1` 或 `> 1000`）→ `400` |
| `type` | string | — | 筛选枚举：`balance` / `concurrency` / `temp_balance`；非法 → `400` |
| `status` | string | — | 筛选枚举：`active` / `disabled`；非法 → `400` |
| `sort` | string | `id` | 白名单：`id` / `code` / `type` / `value` / `max_uses` / `used_count` / `status` / `created_by` / `created_at` / `updated_at`；非法 → `400` |
| `order` | string | `desc` | `asc` / `desc`；其他值 → `400` |

响应 `200`：`{"total": N, "rows": [兑换码对象]}`（增强分页范式，与 templates 等旧 `limit`/`offset` 端点不同）。

### 批量失效

`POST /api/admin/redemption-codes/batch-deactivate`

请求体：`{"ids": [1, 2, 3]}`（`1–100` 条，去重；空或超 100 → `400`）。

| 响应 | 说明 |
|---|---|
| `200` | `{"deactivated": N}`——N 为**新失效数**（已 `disabled` 的 id 为 no-op 不计入） |
| `404` | 任一 id 不存在：`{"error": "...id=999 missing..."}`（先查后失效，事务全成或全败） |

批量失效为单事务；重复提交（全部已失效）返回 `{"deactivated": 0}`（幂等重放友好）。

### 单码失效

`POST /api/admin/redemption-codes/{id}/deactivate`

无请求体。已失效再次调用为 no-op 成功（响应仍为 `{"deactivated": true}`，表示操作成功而非"本次新失效"）；`404`：id 不存在（消息含缺失 id）。

### 兑换记录（审计）

`GET /api/admin/redemption-codes/{id}/uses`

响应 `200`：

```json
{
  "total": 1,
  "rows": [
    { "ID": 1, "CodeID": 1, "UserID": 7, "Value": 100, "ResourceExpiresAt": null, "CreatedAt": "2026-08-08T10:05:00Z" }
  ]
}
```

`Value` 为兑换时的值快照（USD；`concurrency` 类型 = 并发数整数。码后续失效不影响历史记录）；`404`：码不存在。

### 用户面：兑换

`POST /user/redemptions`（JWT 鉴权，非 admin 面——见下方"鉴权与 created_by 约定"）

请求体：`{"code": "JQVF2X-LD7SJQ"}`。

响应 `200`：

```json
{
  "applied": {
    "type": "balance",
    "value": 100,
    "resource_expires_at": null
  }
}
```

`applied` 为实际生效的资源（事务内应用）：`balance` 加余额、`concurrency` 加并发数、`temp_balance` 加临时余额（`resource_expires_at` 非空）；`value` 单位与生成时一致（`balance`/`temp_balance` = USD）。任一步失败（含并发用尽/重复兑换）整体回滚，资源不变。

| 状态码 | 场景 |
|---|---|
| `200` | 兑换成功 |
| `400` | `invalid code`：码不存在 / 已失效 / 已过期 / 用尽——**统一不泄露具体原因**（防枚举探测） |
| `409` | `already redeemed`：本用户已兑换过该码（重复请求稳定 409，即使码随后失效也用尽，也与"已兑换"事实一致） |
| `401` | 无 / 非法 JWT |

### 用户面：我的兑换记录

`GET /user/redemptions`（JWT 鉴权）

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `page` | int | 1 | 1-based；缺省或 `< 1` 按 1 |
| `page_size` | int | 20 | 越界（`< 1` 或 `> 100`）→ `400` |
| `sort` | string | `id` | 白名单：`id` / `code_id` / `user_id` / `value` / `created_at`；非法 → `400` |
| `order` | string | `desc` | `asc` / `desc`；其他值 → `400` |

响应 `200`：`{"total": N, "rows": [兑换记录]}`——记录含码的 `Code` / `CodeType` / `Remark` 联查快照。**强制只返回当前 JWT 用户本人的记录**（`user_id` 取自 JWT，无法通过参数指定他人——用户 A 永远看不到用户 B 的兑换记录）。

### 鉴权与 created_by 约定

| 路径 | 鉴权方式 | `created_by` 语义 |
|---|---|---|
| platform_admin JWT（`Authorization: Bearer <jwt>`） | 与 /user 面同签发的 JWT，且 `role == platform_admin` | 生成码时 `created_by = 该用户 id`（>`0`） |
| platform_admin 管理 key（`Authorization: Bearer mk-...`） | owner 快照 `role == platform_admin` 的管理 key | 生成码时 `created_by = owner 用户 id`（>`0`） |

`/api/admin/*` 认平台管理员身份（JWT 或该身份的管理 key）；普通 `user` 角色的 JWT 访问 `/api/admin/*` → `401`。`created_by` 用于审计"哪个管理员创建了这批发码"。

---

## 模型价格 Model Pricing

模型计费价格表（`price_entries` + `price_variants` 双表）：`price_entries` 每模型一行，`mode` 声明主计费方式（`token`/`call`/`image`），但价格分量跨模式可选配——token 行可携带 image/call 分量治 resp 图片旁路归零盲区；`price_variants` 条件变体首中即停（seq 升序，条件 AND 组合，效果为万分数整单倍率或绝对覆盖）。价格内部以**整数单位**存储（1 单位 = 1e-9 USD），**API 边界一律以 USD 正常值（float64）收发**——与 balance 同构：token 价内部 `math.Round(usd*1e6*MoneyUnitsPerUSD)` = `math.Round(usd*1e15)`（USD/token ×1e6 token ×1e9 单位）/ 展示 `单位 ÷1e9` per 1M tokens，image 每张/次价 `math.Round(usd*1e9)`；**`×1e15` 只属于「价/1M」的存储精度，与金额单位的 `×1e9` 和倍率的 `×1e4` 是三套比例，禁混用**；入参 `≥0`（负数 → 400），`nil` = 无该分量（回退）。

价格来源分两路，**行级互斥**：

- `litellm`：从 litellm 官方价格表拉取（`price_source_url` 配置的 JSON，默认 GitHub raw `model_prices_and_context_window.json`）。启动时异步拉取一次 + `price_sync_cron` 定时（默认 `0 3 * * *`）。批量 upsert，**永不覆盖已存在的手动价**（`ON CONFLICT (model) DO UPDATE ... WHERE source != 'manual'`）；**变体同步会整体替换该模型变体（含手工变体），仅管理端手动 `POST /pricing/sync` 对 manual 定价模型跳过其 litellm 变体**。
- `manual`：管理端手动设价（PUT），**优先级最高**——upsert 强制 `source=manual`，可直接接管已存在的 litellm 行；手动变体由管理端全量替换（PUT variants）。

**mode 与分量校验（PUT /prices/entry）**：`mode=token` ⇒ `input_per_m` + `output_per_m` 必填；`mode=call` ⇒ `price_per_call` 必填；`mode=image` ⇒ image 三分量至少其一；其余分量可选配。`max_input_tokens` / `max_output_tokens` / `supports_prompt_caching` 为 litellm 元数据（仅 litellm 行携带，manual 行 `nil`；查询与计费无关，信息保留在 `raw` JSONB）。

**变体语义**：条件全可空=通配，多条件 AND；首条命中即停（按 seq 升序）。效果至少其一非空：`multiplier` 倍数（0..10，0=免费档，上限 10=×10；API 边界倍数小数——存储 `mult_bp` 万分：存储 15000 ↔ 显示 1.5）或 8 个绝对覆盖分量：`set_input_per_m`/`set_output_per_m`/`set_cache_read_per_m`/`set_cache_creation_per_m`（token 模式）/`set_price_per_call`（call 模式）/`set_img_in_tok_per_m`/`set_img_out_tok_per_m`/`set_price_per_image`（image 模式）；倍率作用于全分量，覆盖可指任一分量。DB 侧 `CHECK(mult_bp IS NOT NULL OR set_input_per_m IS NOT NULL OR set_output_per_m IS NOT NULL OR set_cache_read_per_m IS NOT NULL OR set_cache_creation_per_m IS NOT NULL OR set_price_per_call IS NOT NULL OR set_img_in_tok_per_m IS NOT NULL OR set_img_out_tok_per_m IS NOT NULL OR set_price_per_image IS NOT NULL)`（约束名 `price_variants_effect_at_least_one_v2`，幂等升级）防御空效果行。前端按条目 `mode` 渲染对应覆盖组。

**解析与计费**：`ResolveEntryPrices` 按 entry 基底 → 首中变体 → multiplier 倍率（0..10，存储换算万分钳制 [0,100000] 溢出防御）全体乘 → set_* 绝对覆盖；`billing.CostFromResolvedCacheTTL` 纯算术对解析后单价组计算（5m/1h 缓存写分价；零分配零锁；价格快照读零 DB）。

### 价格列表

`GET /api/admin/prices`

| 查询参数 | 类型 | 默认 | 说明 |
|---|---|---|---|
| `page` | int | 1 | 页码，**1-based**；缺省或 `<1` 按 1 |
| `page_size` | int | 20 | 每页行数；越界（`<1` 或 `>1000`）→ 400 |
| `mode` | string | — | 筛选：`token` / `call` / `image`；非法 → 400 |
| `source` | string | — | 筛选：`litellm` / `manual`；非法 → 400 |
| `provider` | string | — | 筛选：厂商等值匹配（如 `openai` / `anthropic` 等）；`NULL` 行在过滤时排除（标准语义——provider 列 nullable） |
| `model` | string | — | 模型名模糊搜索（大小写不敏感） |
| `sort` | string | `id` | 白名单：`model` / `updated_at` / `relevance`；非法 → 400。缺省 `id` = 插入序倒序（`id` 不可显式指定）；`relevance` = 按 `model` 搜索词的匹配度排序（精确 > 前缀 > 段边界 > 其它子串，同档按长度再按名字），**要求 `model` 非空**（否则 400），且**忽略 `order`**（相关性自带方向） |
| `order` | string | `desc` | `asc` / `desc`；其他值 → 400 |

响应 `200`：`{"total": N, "rows": [PriceEntry...]}`（PriceEntry 含 mode 分量、provider/raw/source/时间；价格字段为 USD 正常值，`null` = 无该分量）。

### 价格条目 Entry

`GET /api/admin/prices/entry?model={model}` — 单行查询；`404` 模型不存在。

`PUT /api/admin/prices/entry?model={model}` — 手动设价（全量替换，body 含 `mode` + 各分量 USD 正常值；`model` 走 query 参数——模型名可含 `/`，路径参数单段匹配会拆段 404）。校验见上；upsert 强制 `source=manual`。响应 `200` 为更新后的 PriceEntry。

`DELETE /api/admin/prices/entry?model={model}` — 仅 `source=manual` 行可删（`200 {"deleted": true}`；litellm 行 `409`；不存在 `404`）。**删除同事务级联清除全部组对该模型的覆盖**（否则基底消失后补丁型覆盖残留 ⇒ 该组该模型 402 且写面无法清理）；级联删除的覆盖父行数记入服务端日志 `group_overrides_deleted`。删除 litellm 行触发 409 时整体回滚，覆盖零损伤。

### 分组价格覆盖 Group Price Overrides

在**分组**上对**单个模型**配置的稀疏、可条件化价格补丁层（`group_price_overrides` 父行 + `group_price_override_rules` 有序规则子行；migration `0008`，RequiredVersion 8）。与全局价表/变体解耦：规则效果语言与 `price_variants` 逐字段同构（`multiplier` 万分 + 8 个 `set_*` 绝对覆盖），不造第二套语义。

**层序与公式**（计费/预检同源，`ResolvePricesForGroup`）：

```text
有效价 = applyEffect(组规则首中, applyEffect(全局变体首中, 全局基底))
       → 再乘「用户-组专属倍率 ?? 组倍率 ?? ×1」（倍率语义与现状完全一致，不因覆盖改变）
```

- 全局变体**先**应用，组规则层**后**叠加（组说了算）；同层内 `seq` 升序、首中即停；未提及字段逐层继承。
- 组规则 `multiplier` 作用于**当时已定价的全部字段**（含全局变体 set 后的值），随后本规则 `set_*` 覆盖。
- 组规则可引用任意模型（工具按次键、`codex-search`、images 模型皆可，按次键 `mode=call` 由既有判据消费）。
- 覆盖写只重载定价快照并发布既有 `Pricing` NOTIFY：**不触发路由编译**（`RequestCompile` 次数 = 0），不新增 NOTIFY 位；成本面（编译道/frontier/`ResolvePrices`）对覆盖完全无感。未启用（无任何覆盖行）时热路径成本 = 1 次 nil-map 读 + 分支短路（0 分配/0 DB/0 锁）。

**基底存在性（mode 时间轴）**：`mode`（`token`/`call`/`image`）只在**全局 `price_entries` 无该模型**时用于合成自立价基底；全局基底存在时**一律忽略**——解析/展示走基底分支、读面 `Mode` 投影为 `null`、下次 PUT 写库把 `mode` 归一为 `NULL`。反向：基底被删时 `DELETE /prices/entry` 同事务级联删覆盖（§上）。注意「基底事后出现」的自动降级：旧自立价覆盖变为补丁层，未配分量继承全局价（不 400、不静默错价）。

**API（4 端点，tag=pricing；响应 PascalCase / 请求 snake_case）**：

| 方法 | URL | 语义 |
|---|---|---|
| GET | `/api/admin/groups/{id}/prices` | 该组全部覆盖（稀疏集合 `{"Rows":[...]}`，**无分页**；空数组 = 无覆盖） |
| GET | `/api/admin/groups/{id}/prices/entry?model=` | 单模型覆盖；无覆盖 → `200 {"Model":m,"Mode":null,"Rules":[]}`（**不是 404**） |
| PUT | `/api/admin/groups/{id}/prices/entry?model=` | 整体替换；`rules: []` = 删除覆盖（200 空结构）；响应为替换后覆盖 |
| DELETE | `/api/admin/groups/{id}/prices/entry?model=` | 清除覆盖（幂等；不存在也 `200 {"deleted":true}`） |

组不存在/已软删 → 404（4 端点一致）；`model` 为空 → 400。`rules` 为**三态**：字段缺失或 `null` → 400；`[]` → 删除覆盖；非空 → 整体替换。`seq` 组规则**必须显式 ≥1 且唯一**（与 `/prices/variants` 的「缺省 0」不同——组规则有序语义）；缺失/重复 → 400（不依赖 DB 唯一约束报 500）。

**写面校验**（service 唯一权威；判定顺序固定）：

1. ① 组存在/软删（404）、`model` 非空（400）；
2. ② `rules == []` → 直接删父行并返回 200（**短路：不读基底、不做 ③④⑤**——基底缺失模型的删除同样 200）；
3. ③ 通用规则校验（与全局变体共用同一效果校验）：任一规则至少一个效果；`multiplier ∈ [0,10]`；`seq ≥ 1` 且唯一；
4. ④ 基底相关校验（一次 `GetPriceEntry`）——④a 基底存在且带 `mode`：写库前归一 `NULL`（不报错）；④b–④h 基底缺失时：必须给合法 `mode`、**恰好一条**无条件规则（条件全空）、该规则**排最后**（seq 最大）、按 mode 完整（token: input+output；call: price_per_call；image: 任一图像分量）、**不得带 `multiplier`**（对空基底乘倍率静默无效必须拒绝）、条件规则稀疏允许；
5. ⑤ 上限：**⑤b** 每模型 `≤ 16` 条规则（**纯内存，先于写事务**，在规则校验阶段拒绝）；**⑤a** 单组覆盖模型数 `≤ 500`、规则总数 `≤ 2000`（**事务内、advisory 锁后**按 after 公式 `models + (cur==nil ? 1 : 0)` / `rules - curRules + len(newRules)` 判定，超限 → 400 事务回滚）。

**级联与组删除**：`DELETE /groups/{id}`（及批量）顺序 = 校验空组 → 删组内 key → **删该组覆盖行** → 软删组 → 重载定价快照 → 倍率/Keys NOTIFY。任一步失败即返回、重试收敛（覆盖删除失败时 key 已删、组未删——Auth 已移除 key，不提供服务，不会出现「组仍在线但覆盖已丢」）。并发写与组删除的窄竞态可能残留不可达孤儿行（无键可达、永不命中，无害）。上限硬约束的事务化保证：同组写串行于 `pg_advisory_xact_lock(namespace^groupID)`；`lock_timeout=5s` 下并发写等待超时报 500 而非无限排队。跨组基底删除与写覆盖存在良性竞态：后果是该组该模型 402，不是错价。

> 管理面列表/编辑是**冷路径**，DB 查询可接受（稀疏 ≤500 行）；读面 `Mode` 投影：单查用 DB 权威、列表用单次定价快照（零 N+1，允许 ≤reload 窗口的展示陈旧）。

### 价格变体 Variants

`GET /api/admin/prices/variants?model={model}` — 该模型变体集（seq 升序）。

`PUT /api/admin/prices/variants?model={model}` — 批量整体替换该模型变体集（请求体 `{"variants": [...]}`；空数组 = 清空）。每条 `seq` 唯一、效果至少其一（`multiplier` ∈ [0,10] 且 `set_*` ≥0，存储换算万分）；非法 → 400。响应 `200` 为替换后变体集。

`DELETE /api/admin/prices/variants?model={model}` — 清空该模型变体集（等价 PUT 空数组；`200 {"deleted": true}`）。

### 手动触发同步

`POST /api/admin/pricing/sync` — 手动触发一次价格拉取（与定时 worker 同路径：fetch → 批量 upsert → 快照重载，不等 cron）。响应 `200`：`{"rows": N, "skipped": M, "updated": K, "variants": V}`（`rows` 有效模型行数，`skipped` 非法行数，`updated` 入库数（manual 行不计），`variants` 变体数）。错误：`400` price_source_url 未配置；`502` 拉取上游失败（保留旧价格）；`500` 落库失败。

`POST /api/admin/pricing/sync/preview` — 预览拉取（零写库）：内存拉取+解析+与当前快照 diff → `{"to_add": N, "to_update": M, "skipped": K, "variants_changed": V, "entries": [...]}`（advisory，apply 重拉最新数据）。

### 相关 settings（PUT /api/admin/settings）

| key | 默认 | 说明 |
|---|---|---|
| `price_source_url` | litellm 官方价格表 JSON raw URL | 拉取源；空 → sync 拒绝（400） |
| `price_sync_cron` | `0 3 * * *` | 拉取 cron 表达式；变更下次循环生效 |
| `service_tier_policy_priority` | `passthrough` | 请求 `service_tier=priority` 的**转发策略**：`passthrough` / `strip` / `reject` |
| `service_tier_policy_flex` | `passthrough` | 同上，作用于 `service_tier=flex` 请求 |
| `service_tier_policy_fast` | `passthrough` | 同上，作用于 `service_tier=fast` 请求（Anthropic Fast Mode） |
| `service_tier_policy_ultrafast` | `passthrough` | 同上，作用于 `service_tier=ultrafast` 请求（OpenAI Ultrafast） |

> 策略仅影响**转发体**；计费读取不受影响（剥离/拒绝路径照常按 priority/flex/fast/ultrafast 档计价）。`auto`/空/未知 tier 恒透传。非法值（非 passthrough/strip/reject）→ `400`。分组级强制 service tier 命中的请求不执行本策略（强制值覆盖客户端值、优先于 strip/reject，见「强制 service tier（组级）」）。


---

## 计费 Billing

计费链路：请求前**预检**（价格快照缺价 / 余额快照 <0 → `402`；余额 0 放行——临时额度由 FEFO 扣费消化）→ 请求完成聚合计费（`internal/billing` 纯函数：tier 选价 + above 分段 + fast 倍率 + 价格倍率）→ 内存聚合、周期批量**条件扣费**（单位直接扣减，零换算）→ 明细落 `usage_logs`（cost/tier/above_hit/overdraft 列）。

### 启用顺序（config.toml）

```toml
[billing]
enabled = true
flush_interval = "250ms"
balance_refresh_interval = "10s"
```

| 配置 | 默认 | 说明 |
|---|---|---|
| `billing.enabled` | `true` | **默认开启**。首次提供流量前必须同步价格（`POST /api/admin/pricing/sync` 或等待定时拉取）——空价格表 = 全模型 402（契约语义：缺价不按 0 计价） |
| `billing.flush_interval` | `250ms` | 账本游标轮询周期：三车道语句化结算消费 `usage_logs` 中的未结算行；停机排空受 shutdown 预算约束，超时 Warn 截断、不阻塞退出 |
| `billing.balance_refresh_interval` | `10s` | 余额快照全量刷新周期（预检读快照；扣费后定向即时刷新该 user） |

关联配置：`proxy.usage_capture`（日志开关；billing 路由判定包含它）、`usage.log_retention_days` / `usage.errlog_retention_days` / `usage.stats_retention_days`（三表分区保留天数，见「日志与统计」）。

### 402 语义（计费拒绝）

| 场景 | 行为 |
|---|---|
| 模型无价格（价格表缺行 / 快照缺失） | 请求前预检 `402`，错误类型 `billing`，不计费不转发 |
| 余额快照缺失或 **< 0**（非免费用户/组） | 请求前预检 `402`（错误类型 `billing`）。**余额恰为 0 放行**——临时额度由 FEFO 扣费消化，预检不拦 |
| 余额不足（快照滞后导致预检通过） | 条件扣费允许**透支**（`balance` 可为负），日志 `overdraft = true` |
| 免费（用户/组倍率 0） | 预检放行且不扣费（请求仍须有价格） |
| 价格在请求处理中被删（竞态） | 运行时防御：`Warn` + 该请求计费 0（`billing_tier = "no_price"` 审计） |

### 扣费与明细

- **临时额度 FEFO**：未过期 `temp_balances` 按 `expires_at` 升序逐行扣至 0（最早到期先扣，永久额度最后），剩余扣 `users.balance`（数据面端点见「临时额度 Temp Balances」章节）。
- **key 额度后扣**：`keys.quota` / `quota_used` 同为整数单位；请求热路径读内存预算快照，耗尽才回 DB 复核认领，实际累计由 Recorder 周期增量回写（内存权威，DB 滞后 ≤ `quota_flush_interval`）。无额度 key（`quota = 0`）恒不累计——回写 SQL 带 `WHERE "quota" > 0` 守卫。详见「密钥 Keys」。
- **全单位直接扣减**：1 USD = 1e9 单位（1e-9 USD），cost/balance/temp_balance/兑换码 Value 同单位，无换算无取整。
- **优雅停机**：SIGTERM → 2s 优雅窗口 → 强断长连接（在途流式按已累积 token 计费）→ 等在途归零 → 排空扣费（计费 flusher 最先排空，日志 cost 不丢）。崩溃丢 ≤ 1 flush 窗口（接受）。
- 管理面余额 API 均以 USD float64 输入/展示（换算见「用户 Users」章节）。

---

## 认证失败与错误码

| 状态码 | 场景 |
|---|---|
| `400` | 请求体非法 / 修改密码新密码为空或超 72 字节 / 路径 ID 非法 / 非法 `sort` 或 `order` / 非法 `status` 枚举 / 批量 `ids` 为空或超 100 条 / 批量 `fields` 为空 / 规则 `when`/`then` 校验失败 / 兑换码生成参数非法（`type` 非法、`value ≤ 0`、`temp_balance` 缺 `resource_expires_at`、`expires_at` 过去、`count` 越界）/ 兑换码无效（`invalid code`：不存在/失效/过期/用尽，统一不泄露细节）/ 价格负数或非负校验失败 / `fast_multiplier` 越界 / 倍率（组/用户-组专属 `price_multiplier`，正常值 `0`~`10`）越界 / `service_tier_policy_*` 非法值 / `service_tier_force` 非法（未知档位键、非数组值、空白或控制字节的模型名、跨档重复、总数超 1000）/ `source` 筛选非法 / `price_source_url` 未配置触发 sync |
| `401` | admin 凭据（platform_admin JWT 或 platform_admin 管理 key）缺失或错误；普通 `user` 角色 JWT 访问 `/api/admin/*` |
| `402` | **计费拒绝**（`error_type=billing`）：模型缺价 / 余额快照缺失或 ≤ 0（AI 请求面，非管理面） |
| `404` | 资源不存在（单资源与批量均返回，消息含缺失 id，如 `service: not found: id=999 missing`） |
| `409` | 规则 `priority`/`name` 唯一冲突 / 兑换码重复兑换（`already redeemed`）/ 删除 litellm 价格行 |
| `500` | 服务端错误（DB 等） |
| `502` | 价格同步拉取上游失败（保留旧价格） |

错误响应体统一为 `{"error": "<消息>"}`。
