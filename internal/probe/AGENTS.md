# internal/probe — 单账号单模型探测执行

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲探测包的
> 契约与不变量（spec `account-model-test` / `account-probe-content` §4/§5/§6；
> 控制面收敛见 `probe-control-plane`）。

## 职责

`Prober.Probe(ctx, domain.ProbeSpec)` **纯执行**一次已准入、带期限的探测：用 service
组装好的账号/模板事实发一条最小上游请求，返回 `domain.ProbeResult`（success /
latency_ms / status_code / 回显 model / 固定分类 error + 有限错误码 detail，均按
1024/2048 字节截断；文本四格式另有 `output_preview`，图片格式另有 `image_previews`）。
准入（4 执行 + 16 等待）与 120s 总期限由 service 拥有；本包不 `context.WithTimeout`、
不持有 sem/waiters，也不写日志。

- 静态 key 族（`api_key` / `responses-special` / `custom`）：`pkg/aiclient.Factory` 的
  `ChatCompletionRaw` / `ResponseRaw` / `AnthMessageRaw` / `ImagesRaw` / `SearchRaw`，
  路径来自 `domain.ResolveUpstreamPath`（与 proxy 热路径同一份键表/默认端点），
  `RelayHeaders(nil)`。**gemini 例外且是唯一例外**：`RawPost`（复用 authHeader 形参面，
  不新增导出方法）+ 路径 `domain.ExpandUpstreamPath`（`v1beta/models/{model}:{action}`
  模板，生成式动作因此固定 `generateContent`）+ 鉴权头 `x-goog-api-key`（URL **不含**
  `?key=`）；它仍走 `probeStatic` 这一个出口函数（成功判定的两个常量不许长到新函数里，
  见不变量 15 的 AST 允许名单门）。
- codex 族（`codex-pat` / 未过期 `codex-oauth` / `siwc`）：`internal/sdkbridge.StreamBodyOnce`
  （文本四格式）、`sdkbridge.GenerateImageOnce`（images）、`sdkbridge.SearchOnce`
  （search）；只搬运 SDK 机制。请求体、200 body 读取、SSE 终态、成功判定与预览
  全部在本包。**不走**生产 `sdkbridge.Codex` 条目/Auth/失败回调/轮转。
  **"面"由凭据类型决定**（`siwc` = OpenAI 平台面 `api.openai.com/v1`，其余 codex 后端面
  `chatgpt.com/backend-api/codex`）：origin 经 `codexProbeOrigin(spec.CredentialType)`
  派生，鉴权入口经 `StreamBodyOnce` 的 credential-type 入参派生（`SIWCToken` 不发
  `Chatgpt-Account-Id`）。两处必须同源（同一次 spec），不允许各自写死 host。
- custom 模板的静态 key 族同时消费模板 `request_patch`（spec `custom-request-patch` §7.3/§7.4）：`ProbeSpec.Upstream` 由 service 与逐格式路径同一处装填；6 个 factory 调用（`probe.go` 的 `ChatCompletionRaw`/`ResponseRaw`/`AnthMessageRaw`/`RawPost`(gemini) + `content.go` 的 `ImagesRaw`/`SearchRaw`）的头装饰器由 `domain.RequestPatchHeaderDecorator` 构造（`probeHeaderDecorator` 零逻辑投影，apiKey 固定取 `spec.Credential` **原始裸 key**），body 经 `(*Prober).applyBodyPatch` → `domain.ApplyRequestPatch` 在既有合成体之后、出站之前应用——层选择/逐层判据/执行器全部与 proxy 共用**唯一实现**，本包只做零逻辑委托，不复制判据。格式键与上游路径同键（`openai-responses-ws` 探测实际走 HTTP responses 语义但键与 path 一致）；images 按 `ProbeSpec.ImageMode` 取 `openai-images.generations` / `.edits`，edits multipart **只注入头**（非 JSON 结构性跳过、不触告警）；无配置 ⇒ nil 装饰器 / 原 slice（0 alloc，注入回调的生产形态下同样硬断言）。
- **残余失败可观测性（P5 fix1，spec §7.4/§8）**：JSON body 但 sjson 残余失败（保存期已拦，只可能是手工改库的脏值）⇒ 原 body 裸透传、探测不中止、不分类为 probe 失败，并调用构造期注入的 `Options.PatchWarn(templateID, format)` **恰好一次**（nil = 静默）。该回调由组合根（`cmd/server/wiring_billing.go`）注入 `proxy.PatchWarnFunc(log)`——HTTP/WS 面同一份固定文案 + 同一张 `template_id+format` 1min 限频表的**单一实现**（见 `internal/proxy/request_patch.go` 的 `emitBodyPatchWarn`/`bodyPatchWarnGate`）。**probe 包自身仍不写日志、不 import logx、不新增架构边**，只把「残余失败发生了」这一事实交给注入的 func；成功/结构性跳过/无配置路径都不触回调。
- 不落库、不计费、不改账号状态、不进调度/规则/失败统计。

`Prober.ListModels(ctx, domain.UpstreamModelsRequest)` 是本包**唯一**的管理面只读
出站面：用调用方拼好的完整 URL 与出口发一条 `GET {base_url}/v1/models`，返回
`domain.UpstreamModels`（解析后的模型名 + 实际 endpoint + 截断位）。它与探测车道
的边界：

- **不写日志**（本包不 import logx）；日志面在 service（`upstream_models` 一条）。
- **不组请求体、不走 `pkg/aiclient.Factory`、不消费 `request_patch`**：模型目录是
  只读目录查询，没有请求格式；custom 模板若要求该 GET 带 patch 头，本包不会失败在
  patch 上，而是由上游返回 4xx ⇒ 固定 502（显式失败，不静默失效，也不为此手写第二
  份头装饰）。头只有 `Authorization: Bearer <key>` 与 `Accept: application/json`。
- **守卫三件事全部来自 `guardedClient`**（origin 锁定 / 不跟随重定向 / 2 MiB 上限），
  不复制任何一份；本函数自己判出口未装配（pool/client 为 nil）而不让调用方先 `For`。
- 失败只有一种类型 `*domain.UpstreamModelsStatusError`：`Status` 只装上游状态码，
  `Reason` 只装本地固定原因（体超限 / 非 JSON / 非模型目录），文本由 `domain` 常量
  拼出；底层传输错误文本、上游响应体、URL 与 APIKey 都不进入错误文本（管理面 502
  body 直接取 `err.Error()`）。ctx 取消原样透传，其余传输失败一律状态 0 的固定文案。
  **合法空目录（`{"data":[]}`）不是失败**：返回成功 + 非 nil 空切片（`[]` 而非
  `null`），`Reason` 只在形状不对时出现——空目录 ≠ 形状不对，把它当失败会让管理面
  把一个合法的空目录报成上游 502。
- 并发准入与期限**不在本包**：service 用独立的 `modelsLimiter`（2 执行 + 8 等待，
  与探测闸容量独立）在存储读取之前准入，并给一次 `context.WithTimeout`
  （`domain.UpstreamModelsTimeout`）。

## 格式与输入（account-probe-content）

- `format` 七值：`openai-chat` / `openai-responses` / `openai-responses-ws` /
  `anthropic` / `openai-images` / `openai-search` / `gemini`。`openai-images` 由
  `ProbeSpec.ImageMode`（`generations`/`edits`）选端点；`openai-search` 走
  `/v1/alpha/search`；`gemini` 走 `/v1beta/models/{model}:generateContent`（模型名**只在
  路径里**，请求体无 `model`/`stream`；custom 模板可用 `upstream_paths` 第 8 键覆盖模板）。
- `ProbeSpec.Input` 已由 service 按格式填好缺省值并 trim/按 UTF-8 字节校验；本包
  **不提供第二份默认值**，只把它写入对应 wire 字段（chat `messages[].content`、
  responses `input[].content[].text`、anthropic `messages[].content`、images
  `prompt`、search `queries[]`、gemini `contents[0].parts[0].text` + `generationConfig.maxOutputTokens`）。
- images generations（静态族）：JSON `{model,prompt}`；`response_format` 仅
  `dall-e-*` 携带（dall-e 默认返回 url、探测需要 b64；gpt-image 系不接受该参数，
  部分上游返回 400）。
- images edits（静态族）：先取 `ProbeSpec.ImageURL` 图片字节，再组 multipart
  `model/prompt/[response_format]/image`（`response_format` 仅 `dall-e-*` 携带）+
  图片 Content-Type；不内置任何测试图片。codex 族 edits 不提前取图，URL/data URL
  直接交给 SDK。
- search 请求体固定字段形状：`{id,model,input:[{type:"web_search_call",
  request:{queries:[input]}}],commands:[],settings:{},max_output_tokens:256}`；
  `id` 恒为 `probe_<16 hex>`：进程启动时生成一次 64-bit seed（crypto/rand；失败
  回退纳秒时间戳），每次请求 `seed XOR atomic.Uint64.Add(1)`——同进程并发/重复
  探测不会共用 correlation id。

## 不可破坏的不变量

1. **出站目标只来自存储配置**：请求体/query 无 URL/host/路径字段；`BaseURL` +
   路径由 service 传入。
2. **origin 锁定**：`originGuard` 只放行 scheme + hostname + 规范化端口完全一致的
   请求（codex 通道按凭据类型派生：codex 面固定 `https://chatgpt.com`，`siwc` 面固定
   `https://api.openai.com`，见 `codexProbeOrigin`）；内部 reject 文案
   `probe blocked request to …` 不作为结果。
3. **不跟随重定向**：静态族 `CheckRedirect = http.ErrUseLastResponse`；codex SDK
   `StreamBody` 自带 no-redirect client。3xx 原样作为失败结论（status_code=3xx）；
   malformed Location / redirect 解析错误归一为 `probe blocked cross-origin redirect`
   （status 0），不回显 Location/URL。
4. **响应体硬上限：文本/SSE/search 2 MiB，images 8 MiB**：静态族文本用
   `guardedClient(..., ProbeMaxBodyBytes, ProbeMaxBodyBytes, false)` 对非 2xx 与
   2xx 都截断到 2 MiB（2xx 允许读到 2 MiB+1，多出的那一个字节是溢出证据）；images
   静态族用 `newCappedTransportLimit(..., ProbeMaxImageResponseBytes,
   ProbeMaxBodyBytes, true)`（**只有 200** 允许 8 MiB+1；非 200 恰好 2 MiB）。
   search 用 `newCappedTransportLimit(..., ProbeMaxBodyBytes, ProbeMaxBodyBytes,
   true)`（只有 200 允许 2 MiB+1）。codex 文本/search 2 MiB，codex images
   8 MiB（非 200 仍 2 MiB），均由 `probeResponseLimits` 选择。调用方读到第
   max+1 字节即判 `response exceeds 2 MiB`（images 为 `response exceeds 8 MiB`）。
   codex 200 体由**唯一**的 `scanCodexBody` 增量扫描：
   只在**真正空行**（`\n` / `\r\n`）事件边界（或 EOF）判定 `response.completed` /
   `response.failed` / `error` 终态并停止读取——仅含空白的行属于事件内容，不是
   边界；不得按未收齐的前缀提前停止（会截断多行事件并产生二次解析放大），上游
   不关流不得拖到超时。终态检测与 data 字段解析共用同一规则（行首空白先去掉，
   ` data:` 同样是 data 行）；事件名 `error`/`response.failed` 是失败信号并优先于
   data.type 的 `response.completed`。**扫描器只装事实**（terminal/declared/
   terminalName/noOutput/success/preview/data），分类在 `codexScanOutcome`
   （见不变量 15）——它拿不到 status/header，所以不在扫描器里建 decl。读取保留独立扫描游标，只扫
   新增字节（2 MiB 单行分 1 KiB 到达不会 O(n²) 重扫）；停在终态空行时只返回
   `[:lineEnd]`，不带同一次 read 的预读尾巴。单行 data 直接引用 body 切片，只有
   多行 data 才写复用缓冲，2 MiB 的 `data:0\n\n` 微事件洪泛分配为 O(body)。
   **三件守卫（origin 锁定 + no-redirect + 体积上限）的唯一构造器是
   `guardedClient`**：`guardedHTTPClient`（文本族）/ `guardedHTTPClient200Only`
   （images/search）二者是它的薄包装，`ListModels` 也直接走它。`guardedCodexTransport`
   因 origin 固定（`codexOrigin*`，不是调用方给的 base_url）而**自建** `originGuard`
   + cap（底座是出口的 `eg.NoCompression().Transport`，关闭自动压缩，与生产
   sdkbridge 同源）：判据与 `guardedClient` 同源（同一个 `originGuard`/`capTransport`
   类型、同一份上限判据），但它**不是** `guardedClient` 的包装，别把三个探测适配器
   的「薄包装」清单扩大到四个。`eg.NoCompression() == nil` 只有测试字面量，回退
   `eg.HTTP.Transport`。
5. **期限/准入边界在 service**：本包只读 `ctx.Err()` 并映射状态 0 的固定文案；
   任何超时/取消（含响应头已到但 body 未读完、SDK 吞掉非 200/401 预读 body
   错误、以及图片取图阶段）必须优先于真实 HTTP 状态、响应体上限溢出与状态分类。
   codex 非 200（含 201/204/3xx）保留真实状态码并按 HTTP 响应分类。service 在
   进入执行器前拒绝软删账号（404）与超过 `domain.ProbeMaxModelLen`（256 字节）的模型。
6. **JSON 深度守卫（≤128）**：任何上游可控 body / SSE 事件在交给递归的 `gjson`
   之前必须先过 `domain.ShallowJSON`（线性、零分配，正确跳过字符串与转义）。超深
   数据按「不可用/非终态」处理：静态判定成功 = false、`errorCodeDetail` = 空、
   依赖 data.type 的 SSE 事件被忽略且不是终态；禁止把 2 MiB 的 `[` 交给
   `gjson.ValidBytes`。**例外**：失败事件名 `response.failed` / `error` 是无条件
   终态，不解析 data、也不受深度守卫影响。

   **守卫必须长在「调 gjson 的那个函数」里，不在调用方**。校验面折叠进抽取面
   （成功 ⇔ 抽到非空可展示输出）之后，`validateStatic`/`validateSearch` 都只是
   一行包装，守卫若留在调用方一侧会随折叠蒸发。当前各入口的守卫位置：
   `extractStaticPreview`（覆盖 chat/responses/anthropic/gemini 四格式）与
   `extractSearchPreview`（search）各自在首行守卫；`errorCodeDetail`、`validateCodexSSE`
   在切片前自行守卫。
   ⚠ 这条曾经漏过：`validateSearch` 被折成一行后守卫没跟着搬进
   `extractSearchPreview`，超深 search body 直接进了 `gjson`（实测分配 2 MiB）。
   现在由 `TestProbeDeepJSON` 用**分配字节数**钉住两条 lane——只断言「返回空」
   抓不到它，因为 gjson 对非法/超深输入同样返回空。
7. **固定文案单一来源**：`domain.ProbeError*` 常量是唯一词表；本包不重复字面量。
   结果字段只有分类白名单 + 有限错误码，没有动态上游文本；不做逐 secret 替换。
8. **失败文案受控（根 AGENTS.md 反模式 7）**：**`ProbeResult` 与日志**不得包含
   上游自由文本、原始 JSON/SSE/envelope、URL、内部 ID 或其他凭据。`detail` 只允许
   `probeErrorCodes` 内置有限公开错误码表内的值（以 `code=<value>` 给出）；表外值
   一律为空。绝不返回 `error.message`，也绝不把原始 body 放进 `ProbeResult`。
   **唯一的 `ProbeRawBody` 通道**（`Prober.ProbeWithRaw`）原样返回响应体，只供人工
   测试回执：不进入 `ProbeResult`、不写日志、不落库、不被规则引擎消费。
   该通道必须在 `AGENTS.md` 与本条同时可见——删任一处即失去约束。
   门禁：`cmd/server` 的 `TestRulesPathNeverCallsProbeWithRaw`。
9. **codex one-shot seam**：`sdkbridge.StreamBodyOnce` / `GenerateImageOnce` /
   `SearchOnce` 只构造临时静态凭据 client（PAT 或 SIWC 平台令牌）并搬运 HTTP 状态/raw；
   body 由 seam 恰好关闭一次。生成图片 typed success 的真实状态由 status-capture transport 取回，严禁
   把 201/204/206 冒充 200；200 读出 >上限（StreamBodyOnce/SearchOnce 2 MiB、
   GenerateImageOnce 8 MiB）→ `sdkbridge.ErrBodyTooLarge` → 固定
   `response exceeds 2 MiB` / images `response exceeds 8 MiB`。
10. **新 images/search 成功 = HTTP 200 + 可解析可用输出**：status != 200（含
    201/204/206）保留真实 `status_code`、`error=extractDecl(...).ProbeError()`（见
    不变量 15：分类只有一张表）、`detail` 只从该 body 提取白名单 code，预览为空；
    status 200 但不可用 → 先看声明（有声明走表），否则
    `upstream response missing usable output`。
11. **文本四格式：成功 ⇔ 抽到了非空可展示输出**（唯一判据，没有第二份字段判据）：
    静态族 **2xx 一律同一套抽取**（200-only 门槛已删），codex 走 200 + SSE 终态。
    `validateStatic` 就是 `extractStaticPreview(...) != ""`，`validateSearch` 就是
    `extractSearchPreview(...) != ""`：校验面与抽取面是同一个元素，因此**静态族**
    不存在「`Success=true` 而 `output_preview` 为空」（唯一例外是 `sanitizePreview`
    把内容清空——实测它永远留占位符）。**codex 族按 lane 区分**：成功 ⇔ 收到
    `response.completed` 且 `response.output` 是数组、`output[0]` 是对象，此时
    preview **允许为空**（上游给了空消息块就是「成功但无可读文本」，不能因为抽不到
    文本就把它降级成 missing usable output）。**已删除的成功语义**：仅 `finish_reason` 非空、
    仅 `output[].type` 非空、仅 `status:"completed"`、`results` 非空但
    title/content 皆空——它们都不携带可展示内容，此后判
    `upstream response missing usable output`。chat 的
    `message.tool_calls[].function.arguments`（非空才计）与
    `message.reasoning_content`（正文为空时）都进入 preview。
12. **codex `response.incomplete` 是终态**：被 `max_output_tokens` 截断是「有输出但
    不完整」，分类为失败但 `error=ProbeErrorNoUsableOutput`（**不是**
    `ProbeErrorStreamFailed`——那会把健康账号误判成故障账号）。`event:` 名与
    `data.type` 两个入口都认；`detail` 仍只取白名单 code。
13. **安全预览（唯一窄例外）**：成功判定通过后抽取（与不变量 11 同一元素）。文本四
    格式按确定性字段路径（chat choices/message.content + tool_calls.arguments +
    reasoning_content；responses output_text→output[].content[].output_text；
    anthropic content[]text；gemini candidates[].content.parts[].text（跳过
    `thought:true`）+ functionCall `name(args)`；codex SSE 终态 `response.completed` 的
    `data.response`）；search 只取 `output` 字符串，为空
    时按顺序取 `results[].web_search.title/content`（**url 永不投影**）；images
    的 `output_preview` 恒为空，`image_previews` 只取 `data[].b64_json`。先抽取、
    再脱敏（`sanitizePreview`：任意 scheme://、mailto:、data:、www.、Bearer、
    sk/pk/mk/pat/rk/ak token、req/resp/msg/chatcmpl/call/fc/toolu/run/thread/
    asst/file/img/igc ID、UUID，大小写不敏感），最后按
    `domain.ProbePreviewMaxLen`（64 KiB）UTF-8 边界截断，并把「真的截断了」写入
    `domain.ProbeResult.PreviewTruncated`（置位点只有 `finalizeResult`；BPS lane 由
    `FinalizePreview` 返回的 bool 经 service 消费）。规则引擎据此把判定降级为
    「不可判定」——截断是我们主动丢数据，不得据此判账号失败。它**不**表示上游 body
    溢出 2/8 MiB（那种情况 Success 恒为 false）。脱敏只作用于
    `output_preview`；`image_previews` 是经 base64+PNG/JPEG/WebP 魔数校验后重编码
    的 `data:image/<mime>;base64,...`（单张解码 ≤2 MiB、合计 ≤4 MiB、最多 4 张，
    不合格图片丢弃）。成功文本是 best-effort redacted model output，**不是
    formal secret boundary**；只返回给管理员/账号 owner，**绝不写日志**，不进入
    usage/err/rule，也不得用于错误分类。

   **`output_preview` 与 `ProbeRawBody` 是两条不同用途的通道**：前者是脱敏投影
   （规则引擎的输入），后者是原样诊断视图（人工测试回执）。二者都只返回给管理员/
   账号 owner，**绝不写日志**；`ProbeRawBody` 额外**绝不落库**。原始
   JSON/SSE/envelope 只在 `ProbeRawBody` 里出现，**绝不**进入 `ProbeResult`。

   **`output_preview` 就是规则判定面**（probe-echo-preview）：`internal/domain/probe_rule.go`
   的 `judgeAssertion` 只对**整段** `OutputPreview` 做 RE2（未开 `(?m)`，不按行、
   不做答案归一化），因此它既是判定输入，也是人工测试回执里 `output_preview` 的
   唯一来源——`internal/handler` 只搬运 `OutputPreview`/`PreviewTruncated`，
   **不得**从 `ProbeRawBody` 反推正文。**回显路径只有人工测试**：账号测试的
   `ProbeAccountRaw` 与规则测试的 `probeAccountForRuleRaw`（`internal/service`
   的人工测试变体）两条都落 `ProbeWithRaw`；巡检路径（`ProbeAccountForRule` →
   `Probe`）仍然只消费白名单结论，既不携带 2/8 MiB 原文，也不携带 preview 回执。这条不给
   本包新增任何执行语义：抽取/脱敏/截断都不变，只是把同一个字段多投影一次。
   **脱敏+截断只有两条落点，是分工不是第二份实现**：包内 `finalizeResult`
   （静态/codex 车道）与 service 侧 BPS 车道的 `probe.FinalizePreview`（由
   `probeAccountWith` 补跑，本包不重复）；两处都是同一对
   `sanitizePreview` + 64 KiB UTF-8 边界。

   **`ProbeRawBody` 的两个语义边界（不得混淆）**：
   - `Truncated` 是 **body 上限位**（文本 2 MiB / 图片 8 MiB），与
     `ProbeResult.PreviewTruncated`（64 KiB preview 截断）**是两个不同的位**。
     上限分支按车道不同：`readLimitedBody` 溢出时**返回前 max 字节**（保留前缀而
     不是丢弃），`probeStatic` 把该前缀带回并置 `Truncated=true`；其余车道
     （`imagesRawResult`/`searchRawResult` 与 codex 族的扫描溢出 / `ErrBodyTooLarge`）
     在溢出时丢弃原文，该位保持 false。两路都不写 `OutputPreview`（超限仍判
     `response exceeds N MiB`）。该位的存在是为了给「截断」一个不与 preview
     语义混淆的落点。
   - codex 族的「原文」是**到首个终态事件为止的 SSE 文本**，**不是完整连接字节流**：
     扫描在终态处停止读入（spec-probe-dataplane §11 已裁决不做 drain）。
     这一点必须在 UI 与契约注释里写清楚。
14. **输出 token 上限 = `domain.ProbeDefaultOutputTokens`（32000）**：静态文本四格式
    （chat/responses/anthropic/gemini）都请求该值（gemini 是
    `generationConfig.maxOutputTokens`）；16 会让任何需要推理的问题在推理阶段就被
    截断，健康账号因此被判失败。search 的 `max_output_tokens: 256` 是自己的 wire
    形状，不改。codex 族**无法**设该值（SDK 白名单不含 `max_output_tokens`，非白名单
    键被丢弃）：**codex 单次探测的输出成本只受 `ProbeTimeout` 约束**。
12. **图片取图（静态族 edits）**：`image_url` 由 service 校验为 http(s) 或
    `data:image/<mime>;base64,...`。data URL 本地解码（坏 base64 → `probe image
    invalid`，解码 >4 MiB → `probe image exceeds 4 MiB`）；http(s) 用账号出口但
    **不套 base_url origin guard**，必须：克隆 client 后清空 Jar、全新空请求头
    （仅 `Accept: image/*` 与 `User-Agent`，绝不携带入站头/账号 key/
    Authorization/x-api-key/ChatGPT-Account-ID/Cookie）、不跟随重定向、HTTP 200、
    Content-Type `image/*`（缺失时 `http.DetectContentType`）、原始字节 ≤4 MiB。
    失败映射唯一：非 200/重定向/连接失败 → `probe image fetch failed`；非图片/
    坏 base64 → `probe image invalid`；超 4 MiB → `probe image exceeds 4 MiB`；
    ctx 取消/到期 → `probe canceled`/`probe timed out`（优先）。失败时
    `status_code=0`、latency 含取图耗时、预览为空、上游图片端点 0 命中。
13. **codex 新格式结论顺序**：ctx 取消/到期 > `ErrBodyTooLarge` > (status != 0
    且 err != nil → 按真实 HTTP 状态分类) > 传输分类（status=0）。201/204/206
    必须报 `upstream error` 而不是 `probe request failed`。
14. **request_patch 不改变探测结论语义**：patch 只改出站头/体，探测的成功判定、固定分类词表、预览抽取与脱敏、错误不回显上游原文全部不变；`{api_key}` 值不进入结果；images edits 的 multipart 只头不改 body。残余失败只经注入回调产生日志面 WARN（probe 本身不写日志）、不改探测结论；origin 锁定、不跟随重定向、2 MiB/8 MiB 上限、期限/准入边界均不受 patch 影响。
15. **声明分类只有一个落点**（spec `probe-decl-classify` §3 D1/D2/D3）：上游响应的
   失败分类**只有一张表** `domain.UpstreamDecl`（`Class()` 16 条优先序 +
   `ProbeError()` 唯一投影 + **6** 张 exact-match 族表（共 29 键；`declNotIncludedCodes`
   是「规格不包含该模型」的独立类））。本包只做两件事：
   `extractDecl(status, name, data, hdr)` 把承载提取成事实（ShallowJSON 守卫在这
   个函数内），`codexScanOutcome(scan, status, hdr)` 是 codex 族的**唯一**出口判定
   （五段按序：成功 > 非终态 → stream failed > 声明 → 表 > noOutput > stream failed）。
   **禁止**再写「状态码 → 文案」的第二张表（旧的 `classifyUpstreamStatus` 已删）、
   禁止在 `evaluateSSEBlock`/`scanCodexBody`/`scanCodexBodyLimit`/`extractDecl`/
   `validateCodexSSE` 里出现 `ProbeErrorStreamFailed`/`ProbeErrorNoUsableOutput`
   （AST 允许名单门 `TestProbeErrorJudgmentAllowlist`：只允许出现在
   `{probeStatic, probeCodex, imagesRawResult, searchRawResult, codexFormatResult,
   codexScanOutcome}`）。
   每个失败出口必须带非空 `error`：`decl.ProbeError()` 只在 `DeclNone` 返回空串，
   那两个 lane 立刻转 `upstream response missing usable output` /
   `upstream stream failed`。`UpstreamDecl.Code/Type` 只用于分类；`detail` 仍由
   `errorCodeDetail(data)` 的有限白名单产出。`StreamFailed` 此后**只**表示
   「终态前 EOF」。
   **三处 lane 拿不到响应头**（都是 seam 限制，**不是**判定表分叉）：
   `extractDecl` 的两个 one-shot lane（`sdkbridge.GenerateImageOnce` /
   `SearchOnce` 只回 `(status, body, err)`）与 **codex 非 200 分支**
   （`sdkbridge.StreamBodyOnce` 的 `HTTPError` 分支返回 `nil` header——SDK 读尽
   非 200 body 后只留状态码与 raw）。因此这三处的**时间界判据只由 body 族字段
   参与**（`error.headers.retry-after*`）；HTTP `Retry-After` 头只在静态族与
   codex 200 分支生效。别为「补齐对称」给 seam 加头——那会改 sdkbridge 契约。
   `probe_decl_truth_test.go` 的 B18b 钉住 codex 非 200 的这条豁免。
   **分类与判定面是两件事**：本节的表只决定 `error`（失败分类）；断言正则
   （`expect_regex`）消费的是 `output_preview`（不变量 13），`PreviewTruncated`
   只把断言降级为 `unknown`，**不参与**本节分类，也不进 `error` 文案。
16. **承载法则（raw encoding）**：`rawEncodingFor` 的判定顺序固定为「声明优先、
   字节兜底」——① `Content-Encoding` 非 identity ⇒ base64；② `Content-Type` 非空
   且不属文本族 ⇒ base64；③ 否则 `utf8.Valid(body) && !hasBinaryControlBytes(body)`
   ⇒ utf8，否则 base64。缺省（没有 Content-Type）是**没有声明**，不是二进制证据；
   `hasBinaryControlBytes` 单遍拒绝 NUL 与 C0（`\t`/`\n`/`\r` 除外，零分配）。
   `content_type` 原样回显、不伪造；`ProbeRawBody.Truncated` 与
   `ProbeResult.PreviewTruncated` 仍是两个不同的位。

## 验证

```bash
go test ./internal/probe/ ./internal/sdkbridge/ ./internal/service/ -count=1
go test ./internal/probe/ -run 'TestProbeDecl|TestExtractDecl|TestProbeErrorJudgmentAllowlist' -count=1
go test ./internal/domain/ -run 'TestUpstreamDecl|TestObserveCoversProbeErrorVocabulary' -count=1
go test ./internal/probe/ -run TestProbeCodex -count=1
go test ./internal/probe/ -run 'TestProbeDeepJSON|TestProbeCodexNewlineFlood|TestProbeCodexTinyEventFlood' -count=1
go test ./internal/probe/ -run 'TestProbe.*Images|TestProbe.*Search|TestProbe.*Preview|TestSanitizePreview' -count=1
go test ./internal/probe/ -run TestProbeCodexTransportNoAutoGzip -count=1
```
