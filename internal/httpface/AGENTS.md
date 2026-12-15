# internal/httpface — HTTP 书写与请求参数叶子包

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲
> 管理面/用户面/传输壳共用的 HTTP 边界原语。

## 职责 / 入口

- `WriteJSON` / `WriteErr` / `WriteServiceErr`：响应书写与 service 哨兵→HTTP
  状态的 **唯一映射表**（404/400/409/412/403/401/429/500/503/502/500）。400 额外携带
  统计窗口的机读字段（`errors.As`，禁止字符串嗅探）。captcha 的两个哨兵各占一条：
  `ErrCaptchaRejected` → 400（普通信封，无 `reason` 等机读字段）、
  `ErrCaptchaUnavailable` → 503。
- `Decode(r, v)`：严格 JSON 解码（`DisallowUnknownFields` + trailing-data 检查），
  **1 MiB** 请求体上限。
- `DecodeLimit(r, v, limit)`：同一实现的**可配置上限**版本；探测端点用
  `domain.ProbeMaxRequestBytes`（8 MiB）。语义（未知字段、尾随数据、字节上限）
  与 `Decode` 逐字节一致。
- `HasJSONKey` / `DecodeRaw`：需要「键存在性（含显式 null）」判据的端点先读原始
  JSON 再走严格结构校验（`DecodeRaw` 仍 1 MiB）。`HasJSONKey` 的用途是「出现即拒」
  （如供应商导入体的 `supplier_user_id`）。
- `HasNonNullJSONKey`：键**出现且值不是显式 `null`**。这是「required 标量必须有真值」的
  判据——`json.Unmarshal(null, &bool/number)` 是静默 no-op，键缺席与显式 `null` 解码到结构体
  后同形，只有看原始键值才拒得掉（`false`/`0` 仍是合法零值）。两者**语义不同、不许混用**：
  拿 `HasJSONKey` 做必填标量校验会放行 `{"enabled":null}`。整体 `null` body ⇒ 键不出现
  （false）；顶层数组/标量 ⇒ 解析错误。
- `DecodeRequiredScalar[T](w, r, keys...)` / `DecodeRequiredKeys[T](w, r, nonNull, nullable)`：
  **required 键的唯一判据**（前者是后者 `nullable=nil` 的薄包装，实现只有一份）——先在原始
  JSON 对象顶层判每个键「在场」（`DecodeRaw` + `HasNonNullJSONKey`/`HasJSONKey`，不满足 ⇒
  400 `<key> is required`），再走严格 `Decode`。两级语义：
  - `nonNull`：键必须在场，且值不是显式 `null`（`false`/`0`/`""` 合法；键缺席 / 显式 `null` /
    整体 `null` 同罪）；
  - `nullable`：键必须在场，但显式 `null` **合法**——契约里 `required` + `nullable: true` 的
    字段（如 `PatchSubscriptionRequest.group_id`，"不授予组"只能用 null 表达）。

  两级共用同一条 400 文案；`nonNull` 先求值 ⇒ 多键同时缺失时报它的第一个键。管理面与用户面
  共用这一份（订阅面每张 request 的清单是同包具名变量，并由
  `TestSubscriptionRequiredKeysMatchOpenAPI` 与 `openapi.yaml` 的 `required` 机械比对）；
  **不要再在 handler 包里写第二份本地副本**（两份判据必然分叉）。
- `Deref` / `Ptr` / `ClampLimit` / `LogLimit` / `ClipLogPage`：分页与指针小工具。
- `convert.go`：**API 边界的单位换算唯一入口**（spec money-unit-scale）。
  - 金额：`UnitsToUSD` / `UnitsToUSDPtr` / `USDToUnits` —— 1 USD =
    `domain.MoneyUnitsPerUSD`（1e9，即旧「毫分」的 1/10000）。`*_millis`/`*_milli`
    标识符与列名沿用历史命名，语义按新单位解读；**任何包都不许再写 `1e5`/`100_000`
    做金额换算**。
  - 倍率：`MultBPToNormal` / `MultBPToNormalValue`（bp → 正常值）、
    `NormalToMultBPChecked`（正常值 → bp，**唯一写面入口**）。
    ⚠ 无 error 通道的旧 `NormalToMultBP` **已删除**（零生产调用点，只剩它自己当测试
    oracle——那正好会让「合法域内两者相等」自证成立）：判据只能有一份，别再把它加回来，
    也别在别处复制 `int(math.Round(v*10000))`。
    `NormalToMultBPChecked` 的判据只有一条：`v == 0` 或 `v >= MinMultiplierStep`
    （0.0001 = 1bp）合法，`0 < v < 0.0001` 返回 `ErrMultiplierUnrepresentable` ——
    它**按值判、不按 bp 判**（`0.00009` 四舍五入是 1bp，但比最小步长小 ⇒ 拒），
    且**不得**静默舍成 0（0 的语义是「免费」，把 0.00004 变免费是资损错误）。
    上界（>10）与文案是各写面自己的前置检查，不在这里判。

## 不变量

- 只依赖 `internal/domain` 与 `internal/service/errors` 叶子包；不反向依赖
  handler/service/auth/server（依赖图无环）。**这是职责护栏，不是巧合**：本包是
  三方共用的收敛点，一旦引入业务语义就会变成第二个 `service`。
- 依赖边在 `internal/architecture` 的 allow 矩阵里是显式白名单（`internal/httpface`
  → `{domain, service/errors}`；handler/server/auth 各有一条到本包的边），新增
  依赖会直接红门禁，须先过评审才能改矩阵与指纹。
- `Decode`/`DecodeLimit` 必须保留未知字段与 trailing-data 拒绝；不得改成宽松
  解码。上限是**字节**（`http.MaxBytesReader`）。
- 未命中哨兵的 service 错误一律 500 `internal error`，不泄露内部细节。
- 新增共享边界原语前先确认没有第二份本地副本。

## 验证

```bash
go test ./internal/httpface/ -count=1
go test ./internal/httpface/ -run TestDecodeLimit -count=1
go test ./internal/httpface/ -run TestNormalToMultBPChecked -count=1   # 倍率可表示性判据
```
