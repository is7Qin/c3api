# internal/proxy — /v1 网关热路径

> 根 `AGENTS.md` 覆盖项目级约定（CODE MAP 列了本包核心符号）；`internal/AGENTS.md` 是
> 分层地图。本文件只讲 proxy 的入口、热路径红线、续接与 Codex 分流。

## 职责 / 入口

- `router.go` `AIRouter(p)` 挂 `/v1/*`；`forward_*.go` 是各格式 HTTP 面（`HandleChat` /
  `HandleResponses` / `HandleAnthropic` / `HandleImages*` / `HandleSearch` / `HandleModels`），
  `caller_responses_ws.go` `HandleResponsesWS` 是 WS 面；两个模型列表端点共用
  `models.go` 的 `lookupGroupModels`（鉴权快照 → **组资格 403** → `scheduler.GroupModels`，
  **零 DB 零上游**，不写错误信封 ⇒ 各自按自己的格式写出），`gemini_models.go` 是 google 形状的
  `HandleGeminiModels`（`GET /v1beta/models`）/ `HandleGeminiModel`（`GET
  /v1beta/models/{model}`）。
- **Gemini 原生协议客户端面**（spec `gemini-client-chat` T1）：`router.go` 只注册带
  `:action` 后缀的具体路径——`/v1beta/models/{model}:generateContent`、
  `:streamGenerateContent`（T1）与 `:countTokens`（spec `gemini-native-passthrough` §5.3 S2）
  三条（**不注册**裸 `/v1beta/models/{model}`——chi v5.3.1 会把 `:countTokens` 吞进
  `{model}`），
  `internal/server` 把 `/v1beta/*` 挂进**同一个** `inflightLimiter` 组。两个生成动作进
  `gemini.go handleGemini` → `normalizeGeminiAuth`（凭据归一，**无条件**删
  `X-Goog-Api-Key`——网关卡就在这里被读成 `Authorization: Bearer`，`Del` 是让它
  只剩一种写法的**第一道**；`relayDeny` 已收编该键（spec `backlog-behavior-fixes`
  F1：二道防线，且是**非 gemini 路由**上唯一的那道）→
  `handleFormatWith(format, formatParams{Model, Stream})`（`caller.go`，**唯一编排**；
  四格式恒传零值 `formatParams{}`）。三个动作共用 `readGeminiBody` 校验 URL 模型、JSON 和顶层重复键。
  生成请求校验通过后，`readAndParseFormatBody` 从显式会话头提取路由亲和（直通与转换共用）；
  `:countTokens` 和发现面不参与亲和。
  原生车道用 URL 模型记账，`sel.Model` 生成上游路径，`bodyPatch` 后只剥离存在的顶层
  `model`/`stream`。仅回退转换时在 `convertRequest` 前注入 URL 模型。
  响应编码唯一在 `geminiFrameWriter`：普通与 Codex 转换共用 `convertedStreamMapper`，
  逐帧和 `FinishOnce` 产物都先回填 `modelVersion`，再按客户端编码；直通不回填。
  `?alt=sse` → `data:` 行，缺省 → 官方 **JSON 数组**（`application/json` + `[`/`,`/`]`，
  保活必须关）。直通、普通转换与 Codex 转换都在上游 200 后由 `newClientStreamOutput`
  按**客户端**编码选择定时保活：仅 Gemini SSE 写空分隔符 `\n\n`，不造 `data:` 帧；
  其它 SSE 客户端（含 Chat → Gemini）仍写 `: keepalive\n`。心跳不计 TTFT 或用量，
  不覆盖等待上游响应头的时间；不保证旧版 Gemini JS SDK 能解析空分隔符。
  **流内错误帧也走同一个写出器**（`geminiFrameWriter.errFrame` +
  `geminiWriteStreamError`，由 `caller_converted.go` 的调用点分派）：`?alt=sse` → data-only
  google 信封；数组模式 → `,{…}]`，**`]` 必须在这一步闭合**（`sserelay.Terminal` 在
  `err != nil` 时不会被调用）。普通和 Codex 转换都用 `gw.close(frame)` 把数组的 `]`
  和目标终态一起编码、一起刷新。干净 EOF 的 `Terminal` 仍经 `close` 补尾，`closed` 防重复；
  读错后不再补数组分隔符。`closeArrayIfNeeded` 只供未装 `Terminal` 的原生流使用。
  错误 `code` 由 `geminiErrorStatus` 归一
  （上游给过 4xx/5xx 原样用；`statusOf=0` 的传输层中断 → 超时 504 / 其余 502，
  **禁止 code:0**）。三个 gemini **客户端**方向（`gemini_to_chat` / `gemini_to_resp` /
  `gemini_to_mess`）共用这一个写出器与三条闭合路径，**新增方向只加 `convertedCaller`
  注册**（「上游帧是不是 chat chunk」只由 `dir.Target() == FormatOpenAIChat` 决定——
  `StreamMapper.Map` 的 chat 源自解析分支用同一判据，误判会让 gemini 帧被当 chat chunk
  解析；`converted_callers_test.go` 的 `TestConvertedTargetProtocols` 用集合断言钉住），
  不写第二套帧编码（`internal/proxy/gemini_mess_test.go`
  是"零 proxy 改动"的证据：两种编码 + 三条收尾路径 + net/gross 双口径）。
  **`/v1beta` 面的 404 = google 信封，且「整个面」含方法不符**（spec
  `backlog-behavior-fixes` F4；方法面是 B 裁 I1 的裁决）：`AIRouter` 末尾的
  `/v1beta/*` 通配是**唯一**承载点，未匹配的路径**与任意方法**都走
  `writeGeminiEnvelope(404, "unsupported gemini action or path")`。非 gemini 前缀
  不注册 `NotFound` ⇒ chi 默认 `http.NotFound`（openai/anthropic 契约不变）。
  **为什么不能只靠 `r.NotFound`**：`GET /v1beta/models/{model}` 的 `{model}` 是单段
  通配、会吞掉 `:predict` 这类动作段 ⇒ chi 认为「路径匹配/方法不符」，本来走
  `MethodNotAllowedHandler`（405 + **空体**），`NotFound` 轮不到。所以动作面/方法
  面的 404 只能由那条通配接（具体路由优先，实测
  `TestGeminiV1BetaUnknownPathIsGoogleEnvelope`：未注册动作 × 双段 × 动作面 GET ×
  **方法不符** `PUT/PUT/DELETE` 共八形态 + `/v1/nope` 对照）。
  **`r.NotFound` 里不再有 gemini 分支**（B 裁删的死代码：被通配完全遮蔽；别再加回来
  ——「两层冗余」是错的，那份分支只会在 mux 直挂的测试里伪装成「契约的第二个承载
  点」）。**方法不符也是 404，不是 405**：`PUT …:generateContent` /
  `PUT /v1beta/models/{model}` / `DELETE /v1beta/models` 在 BASE 是 405 + 空体，
  现在是 404 + google 信封——**这是已声明的行为变更**（与「动作面只注册两条具体
  路径、其余交给 404」同一裁决）。理由：动作面的路径存在性本来就由方法决定（同路径
  的 `PUT` 没有任何 google 契约），而 405 既不在 google 的错误码词汇里、空体又要
  客户端先按 wire 判状态码再放弃解析；统一给它一个能解析的信封是可诊断的那一边。
  若将来收窄/删除那条通配，**必须同批复核**本契约与 A8（上层 405 + 空体会重新暴露）。
  gemini 作为**上游**的三个方向（`chat_to_gemini` / `resp_to_gemini` / `mess_to_gemini`，
  后两条见 `resp_gemini_test.go` / `mess_gemini_test.go`）同样**零新增传输代码**：注册只加
  `convCallers` 两行，wire 面（`x-goog-api-key` / 仅流式 `alt=sse` / 出网前剥离 `model`+`stream`
  / `stripGeminiEnvelope`）由既有 `convertedCaller` 的 gemini 分支统一处理。**流末终止帧
  没有安装规则**（spec `backlog-behavior-fixes` S1，`needsTerminal`/`isChatSource` 已删）：
  转换车道**恒装** `sserelay.Config.Terminal`，「这个方向有没有终态」只由
  `protoconv.StreamMapper.FinishOnce()` 的返回值回答（本就无所产的方向返回 nil ⇒ 零字节，
  `TestConvertedCleanEOFNoTerminalDirectionAppendsNothing`）；新增方向不再需要来这里裁决
  （十二方向产/不产的真值表在 `internal/protoconv/finish_once_test.go`）。
  **转换状态不等于交付**：`FinishOnce` 和 `AbortOnce` 共用 protoconv 的幂等门，禁止按
  `mapper.Done()` 跳过干净 EOF 的收尾。普通和 Codex 转换在 `ProcessFrame` 中映射一次，
  `mappedTerminal` 只为本帧由未结束变为 `Done()` 且非丢弃、非空的目标字节选择 `WriteThrough`。
  仅 `RelayResult.Through` 证明该终态已刷新，允许忽略后续读错或网关超时；真实写败、入口取消
  或入口期限到期仍优先。干净 EOF 的补帧不提供这份凭据，转换也不按直连规则判截断。
  普通与 managed 转换流都由调用方在已刷新终态或干净 EOF 后、关闭上游前调用 `Finish`
  汇合 watcher；仍可补写错误的流保留写权。归池和预算取消仍由原 owner 负责。Responses 源在 Chat/Messages
  已产出终态后不得再透传 `[DONE]`，仍按原帧采样（包括丢弃帧、残帧；静态取末次、Codex 取首次）。
  Codex 只有成功、取得用量且有交付凭据才在 `Body.Close` 后推进身份。额度复核还要求首个完整
  源终态经 SDK 确认 completed 且正是这次目标终态；早先 delta、迟到的 completed 或 EOF 补尾都不能
  替代。见 `TestResponsesTerminalDelivery` / `TestTerminalDeliveryRefused` / `TestTerminalDeliveryConverted*`。
  HTTP 面错误信封唯一在 `errors_envelope.go`（6 个格式感知 helper：
  非 gemini 原样走今天的写出函数、gemini 走 `{"error":{code,message,status}}`）。
- **Gemini 原生直通车道**（spec `gemini-native-passthrough` §5.1 S1，`caller_gemini.go`
  的 `geminiNativeCaller`）：`p.callers[domain.FormatGemini]` 已注册 ⇒ 「客户端 gemini +
  组里有可用 gemini 模板」时**零转换直通**（不经 `internal/protoconv`）。车道优先级
  **沿用既有语义**：`caller.go` 先试直连计划，只有选号失败
  （`ErrFormatUnavailable`/`ErrNoAvailable`/`ErrAttemptsExhausted`）才由 `convertedRoute`
  兜底转成目标协议 ⇒ 「有 gemini 模板 ⇒ 直通胜出；只有方向、无 gemini 模板 ⇒ 转换」。
  **禁止**另写「有方向就走转换」的分支（`TestGeminiLanePrecedence` 两个场景钉住）。
  Gemini → Responses 与其它转换到 Responses 的车道共用 `TransportConvertedResponses`：
  无论有无会话头，首次预留、重扫和换号都跳过只支持直连的 BPS，不为它等待。无直通路由且
  回退候选全为 BPS 时返回 Gemini 格式 404，不计入 `countTokens`；直通满载且回退目标缺失或
  不兼容时仍可等直通，关闭等待则返回 429。
  直通调用器只做「出网 + 原样写出 + 记录」，**禁止**复制以下唯一实现：
  `readGeminiFormatBody`（读后）、`geminiUpstreamPath`/`stripGeminiEnvelope`/
  `x-goog-api-key`（wire 面，与 T3 的三个 gemini 上游方向同源）、`geminiUsage`（用量）、
  `geminiFrameWriter`（两种编码 + 帧外框）、`geminiWriteStreamError`（错误帧）、
  `p.rawJSON`（唯一非流出栈）/`p.clients.RawPost`（唯一流式出栈）。流式**不传**
  `sserelay.Config.Terminal`（终态 = 上游 EOF，不合成终态帧）——与上面 S1 那条
  「转换车道**恒装** `Terminal`」是**两条并列不变量、互不覆盖**：直通车道零转换 ⇒
  上游帧本身就是客户端 wire，合成终态等于造上游没发过的字节；转换车道必须恒装，
  因为终态字节归 `FinishOnce()` 裁决。**别把一条推广到另一条**（历史上就是因为
  只有一条含糊的「要不要终态」规则，`needsTerminal` 才被当成通用判据）。
  数组模式的收尾 `]` 是
  **帧外框**，由调用器在干净 EOF 后经 `closeArrayIfNeeded` 补一次（零帧流不产孤立括号）；
  `Mapper` 恒等（payload 字节原样，不改写 `modelVersion`）。
  **车道可观测**：debug 日志字段 `gemini_lane`，值域 `native`/`converted`
  （格式化唯一在 `gemini.go` 的 `geminiLane(native bool)`，两个调用器各调用一次；
  `caller_converted.go` 的调用点只在 gemini 客户端时写）。**不加新 `CallerCategory`**：
  编译期身份（`formatSpecs` 的 `converted`+`gemini_generate`）不动，直通车道记录同一类；
  `TestGeminiLaneIdentityUnchanged` 用 12 方向 ×（RouteClassID/QualityClassID/
  CallerCategory）冻结表钉住零漂移。日志字段值域汇总：`gemini_action ∈
  {generate, stream, countTokens}`（第三值只由 `handleGeminiCountTokens` 写，常量
  `geminiActionCountTokens`；`geminiAction(stream bool)` 仍只映射前两值）+ `gemini_alt_sse`
  + `gemini_lane` + `gemini_drop`（`gemini_drop ∈ {count_tokens_unsupported}`——值域单值、
  固定字面（常量 `geminiCountTokensDropValue`），**两条 fail-closed 入口各写一次**：
  唯一出口 `geminiCountTokensFailClosed`（计数 + 一行日志 + 404 信封同处），
  spec §14-E11 裁决）。**禁止**新增 `geminiCaller`/`geminiSink`/第二份
  字段映射或用例计算（历史禁令保留：唯一实现只在上面这几处；`geminiNativeCaller`
  是**传输车道**，不是第二份映射层）。
- **Gemini `:countTokens`**（spec `gemini-native-passthrough` §5.3 S2 +
  `backlog-cleanup-2` §4 S1，`caller_gemini.go` 的 `handleGeminiCountTokens`）：
  **不走** `handleFormatWith`（countTokens 不做转换兜底），但**走
  `failoverLoopWithPlan` 共享骨架**——与其它格式同级的换号重试（早前
  「不走 handleFormatWith ⇒ 也不 failover」的裁决已被 `backlog-cleanup-2` §9 裁决 1
  反转：429/5xx 不重试会让一次上游抖动直接变成客户端失败）。固定顺序：
  `normalizeGeminiAuth` → `guardPipeline`（**准入面与转发请求完全一致**：鉴权/组资格/配额/余额/
  两级并发/限流——它打真上游，不许成为免费滥用面）→ 读体 → **只做** JSON 合法性与重复
  顶层键硬门（`readGeminiBody`，**不注入 model**：`CountTokensRequest` 无该字段）
  → `admitFirst`（`FormatGemini` + `TransportDynamicAction`） → `failoverLoopWithPlan(..., attemptState{format:
  domain.FormatGemini}, &geminiCountTokensAttempt{p}, &geminiCountTokensSink{}, false)`。
  **`attemptState.format` 必须带**（gemini 信封完全靠它分派，零值 = chat 形状；search 的
  `attemptState{}` 先例不可照搬）；**`precheck=false`**（零用量 ⇒ 不做价格预检）。
  跳内（`geminiCountTokensAttempt.call`）：
  `credentialFor` + `p.rawJSON(...,
  "x-goog-api-key", ...)`（凭据与 `{api_key}` 装饰**每跳重算**）→ 200 直接写出
  （`application/json`，字节原样）。
  **三个与其它格式不同的例外**（都只在这两处）：① 上游 4xx **原样透传**——由
  `geminiCountTokensSink` 覆盖 `writeUpstreamRejection`（`WriteHeader(code)+Write(body)`，
  不套信封），因为 `httpSink` 默认走 `writePassthrough` 会把 gemini 体换成固定文案、直接
  违反 §5.3.4；② **零 usage**（见下）；③ 传输层中断与 `credentialFor` 失败保持**终态**
  （`geminiTransportStatus` 的 504/502 与专用 502 文案逐字节不变；交给骨架会被归成
  network ⇒ 客户端丢 504、健康账号被误冷却）。**429/5xx 可重试**，耗尽面走
  `writeUpstreamMessage` / `writeExhaustedBody` ⇒ google 信封 +
  规则表裁定后的状态码（seed-5xx 归一 502、seed-429 透 429，与 chat 同一套规则）。
  每次交骨架分类的失败落一行 `attempt_logs`（`format=gemini`），终止或耗尽落 `err_logs`。
  **零 usage、零计费、零 `usage_logs`**（响应无 usageMetadata，任何
  一行都只能是造数）；准入拒绝仍按既有 `recordRejected` 落 `err_logs`（§5.5 的唯一例外，
  非本端点新行为）。
  **fail-closed 有两条入口、一条出口**（固定 404 gemini 信封
  `countTokens is not supported for this protocol conversion` + 计数键
  `GeminiCountTokensUnsupported()`（键名常量 `geminiCountTokensUnsupportedKey` =
  **`cap_count_tokens_unsupported`**——`/ops/workers` 的统计键，`cap_` 是「端点能力
  边界拒绝」前缀，与 `conv_`/`shape_` 并列；固定字面、客户端字节不入键、**恰计一次**）
  + **零上游调用**，
  且**不落 err_logs / attempt_logs**——没有上游参与，端点能力边界不是上游故障）：
  ① 组里配了 `gemini_to_*` 方向但完全选不出 gemini 模板（`api.ErrFormatUnavailable`）；
  ② **首次选号时所有候选都不能展开 `{action}`**（`api.ErrTransportUnsupported`，包装
  `api.ErrFormatUnavailable`）。本入口要求 `domain.TransportDynamicAction`；供给根据
  `domain.UpstreamPathExpandsAction` 在建快照时定型，预留前由调度层统一过滤。等待后不重验转换/
  档位决议由非推理操作本身决定（`firstRoute.nonInference`），不能从传输能力反推。
  custom 模板写死动作时，计数不能误发成生成；
  普通生成仍可选这些模板。不另建路由桶，不改质量键、search 独立桶或失败分类。
  不支持的候选**不是尝试**：不占槽、预算、ordinal，不进入 dispatch、健康、flow 或失败日志，
  不记逐跳日志。混装组 `attempts=1` 仍能派发给有能力的账号，首个真实尝试序号为 1；
  真实 429/5xx 的重试、耗尽归因（账号/序号/状态/文案）只取决于真实尝试。
  `TestGeminiCountTokensStaticFirstKeepsAttemptBudget`、`TestGeminiCountTokensMixedKeepsUpstreamFailure`
  与 `TestGeminiCountTokensTemporarilyUnavailable` 覆盖这些边界。
  无路由且无转换方向仍为普通选号 404，不计数。转换车道无法忠实计数，禁止本地估算。
  有动作能力但当下无可用账号/计划未就绪
  仍走 `handleSelectError`（429/503 是可重试事实，伪装成「协议不支持」会让客户端放弃
  正确请求）；`credentialFor` 失败也**不**复用 `handleSelectError`（那个分类器的
  default 分支会给 429 + 「group not found」：状态与文案双错），保持专用 502 +
  `upstream credential unavailable`。
  **体原样出网（§14-E9）**：不注入 `model`（`CountTokensRequest` 无该字段），也**不剥离**
  客户端多给的 `model`/`stream` 键——与 generateContent 出网前的 `stripGeminiEnvelope`
  不同（那条车道把模型与动作都放进 URL）；剥离要靠解析+重写，与「字节直通」相悖，且没有
  「google 会因此 400」的证据。`TestGeminiCountTokensKeepsClientModelAndStreamKeys` 钉住。
  **传输层归一唯一表**：`geminiTransportStatus(timeout bool)`（`gemini.go`）= 超时 504 /
  其余 502，与流内错误 `geminiErrorStatus` 共用（两个调用点一份表；countTokens 的非流出栈
  是上述「例外③」的终态写出点）。
  **观测与读面（B-I4）**：计数键的导出读口 `GeminiCountTokensUnsupported()`（进程级、
  无标签、不回零），经 `sdkbridge.ConversationWorkerConfig.CountTokensUnsupported`
  （组合根 `cmd/server/wiring_codex.go` 注入）进 `/ops/workers` 的
  `stats.cap_count_tokens_unsupported`——与 `conv_local_rejects` 同一条接线，四处同步
  （sdkbridge / 组合根 / `openapi.yaml` 注释 / web locales）。fail-closed 的 debug
  日志用既有 gemini 字段 + 固定 drop 值
  `gemini_drop=count_tokens_unsupported`（**统计键名与日志值故意不同名**：日志面是既有
  排障口径、告警按它检索，统计键名要服从 `ops.stats.*` 的前缀分区）——计数、**一行**
  日志与 404 信封同处**唯一出口** `geminiCountTokensFailClosed`，**两条入口各写一次**
  （均在首次选号失败时调用，混装组的过滤不算失败）。
  **准入/并发面（§14 复核）**：本端点**不新增**任何并发闸——`guardPipeline` 的既有两级
  并发门（key 级 + 用户级）与 `internal/server` 把 `/v1beta/*` 挂进同一个
  `inflightLimiter` 组就是全部；零 usage ⇒ **配额/余额不被消耗**（不扣费、不写
  `usage_logs`），但配额耗尽/余额不足的准入判定照旧先行（429）。
  **禁止**复制 `readGeminiFormatBody`/`geminiUpstreamPath`/`geminiUsage`/
  `geminiFrameWriter`；`count_tokens_unsupported` 也**不得**改写成 protoconv 的
  `<方向>|<面>|<字段>` 丢弃键（本切片禁止动 `internal/protoconv/**`）。
- **Gemini 发现面**（spec `gemini-native-passthrough` §5.4 S2，`gemini_models.go`）：
  `GET /v1beta/models`（models.list）与 `GET /v1beta/models/{model}`（models.get）。
  数据源与 `/v1/models` **同一份**（`lookupGroupModels`：组快照 routes 去重排序，
  A8 要求集合相同），**不按客户端格式过滤**（gemini 客户端能通过 `:generateContent`
  到达组里的全部模型，过滤只会让 SDK 看不见它们）；**零上游、零 DB、零 usage**。
  wire 是 google 形状：`{"models":[{name:"models/<id>",displayName:"<id>",
  supportedGenerationMethods:["generateContent","streamGenerateContent","countTokens"]}]}`；
  单查命中回 Model **单对象**（不包 `models`），未命中 404 google 信封
  `model not found`；`pageSize`/`pageToken` **忽略**（内存集合有界，不回 nextPageToken）；
  空组 200 + `models: []`；**组资格不通过 403 `group not entitled`**（与转发热路径同一个
  `KeyMeta.GroupEntitled`；未授予私有组 / 软删组键）；已授权但快照未加载 404
  （对齐 `errGroupNotFound`——「组不存在」不再是 404 的来源）。
  `name` 恒带 `models/` 前缀（google 资源名），入站 `{model}` 是**单段** id——
  `/v1beta/models/models/x` 双段形态由路由层 404（不另开歧义入口）。两个端点都先过
  `normalizeGeminiAuth`（`x-goog-api-key` / `?key=` 归一）。**禁止**改 `/v1/models`
  的响应字节：共享内核抽取必须零行为变化（`gemini_models_test.go` 逐字节钉住）。
- `pipeline.go`：`guardPipeline`（鉴权→组资格→quota→可花预检→两级并发门→限流）与
  `failoverLoopWithPlan`（共享 failover 骨架，`attemptState` 按值传入）。
  REST、WS、search、countTokens、Files 共用 `guardPipeline`：鉴权前一次绑定 `reqMeta`，
  返回入口 ctx 和同一个元数据指针，不改写或复制原请求。入口与唤醒重验各用当次完整 `KeyMeta` 校验，
  `reqMeta.meta` 只保留 `projectKey` 投影（归属、有效并发上限、转换方向和强制档位匹配器）。
  强制档位只存归一化值；`TierAuto` 表示未命中，不写入上行。准入、续接、重试检查和失败日志用入口 ctx；
  派发观测、SDK 和各层预算从它向下派生。`r.Context()` 仅保留传输状态，不能从中取日志归属；
  唯一例外是 `wsAttempt.call` 按跳用 `r.WithContext(ctx)` 适配 WS 拨号和中继。
  `stream_delivery.go` 定义直连 Responses 本跳的写会话和最终错误写权；`responseDelivery`
  只借本跳 `dispatchScope` 和前跳信封提交快照。`responses_exit.go` 用本跳真实交付事实选择
  caller 本地收尾、未提交交接、仅心跳交接或绑定终止（见下「Responses 直连流」）。
- `caller.go`：`handleFormat`（四种 REST 格式共享入口）→ `handleFormatWith`（+ `formatParams`，
  唯一编排）→ `readAndParseFormatBody`（含 gemini 的 URL 模型与动作读取）→ 选号 →
  `admitContinuation` → `promoteFirst` → failover 循环；`caller_*.go` 一格式一 `UpstreamCaller`。
- Codex 分流（按当轮 `credential.ChannelOf(sel.CredentialType) == credential.ChannelCodex`）：
  `callCodexResponses`
  （`codex_responses_http.go`，直连流式/非流式）、`callConvertedCodexResponses`
  （`caller_converted.go`，协议转换车道）、`codex_responses_ws.go`（WS）、
  `caller_images_codex.go`；SDK 适配在 `internal/sdkbridge`。
  **分发只许经 `credential.ChannelOf`**：proxy 内直接调 `IsCodex`/`IsBPS`/`IsResponsesProvider`
  （含方法值形式）、按凭据类型字符串分支、或引用凭据类型常量都由
  `credential_channel_gate_test.go` 的 AST 门禁禁止（**无白名单函数**——原
  `respImageDetectOn` 豁免窗口已删除，写回凭据分支即红）。
- Codex 会话路径：`codexRequestPrep` / `conversationRequest`（HTTP）与 `dialCodexWS`（WS）；
  会话簿 `proxy.Deps.Conversations`（`*codexsdk.ConversationBook`，main 恒构造）。
- SDK 本地拒绝：`codex_local_reject.go`（`isCodexInvalidBody`、`finishCodexInvalidBody`、
  进程级计数 `convLocalRejects`）。
- 续接：`continuation.go`（`contResolve` / `contEnqueue` / `contBind`）、`admission_route.go`（`admitContinuation` 精确钉选）、
  `continuation_bind.go`（`ContBindWorker` 异步批量绑定）、`ws_relay.go`（WS 同步 ACK 闸门）。
- 出站请求修饰（custom 模板 `request_patch`）：`request_patch.go` 只剩 `api.Selection` 形态薄适配与 proxy 独有 WARN/脱敏——`upstreamOf` / `headerDecorator`（一行投影 `domain.RequestPatchHeaderDecorator`）/ `wsHeaderDecorator`（复用 `domain.RequestPatchHeaderLayers` + `ApplyRequestPatchHeaderLayers`，Host 落 `DialOptions.Host`）/ `bodyPatch`（`domain.ApplyRequestPatch`）/ `wsClientFrameHook` / `isResponseCreateFrame`；头两层判据与 body 执行核心都在 `internal/domain/request_patch_headers.go`，与 probe 共用唯一实现。
- 常驻 worker：`ContBindWorker`（`cont-bind`）、`ConversationWorker`
  （`codex_conversation_worker.go`，`codex-conversation`）。

## Managed Files and media

- `media.go` recognizes structured references and audio/video requirements. Only native Responses REST/WS requires `domain.MediaTransport`; block lossy conversion before reservation. The static supply and WS followups both use `credential.Type.MediaCapabilities`. Keep ordinary text allocation-neutral.
- `admitFirst` compiles template scope once from the configured ID, ingress and headers. Only native Responses without project/organization overrides can use the safe named template; managed references and Files operations require it. Every conversion excludes it, including repins and retries. `ErrTemplateExcluded` from a header-blocked direct lane gives 400 unless the fallback actually wins or has a capacity miss. Files operations and countTokens set `nonInference` explicitly for gate resumption.
- `files_admission.go` enforces issuing user/group/key, candidate fingerprint, template, account and identity revision. Direct references are independent of response continuation; recheck after a wait and on later WS frames. No managed lookups on ordinary requests.
- `files.go` and `files_upload.go` implement a separate resource, not a new inference format. Every operation uses the Responses guard. `admitFileResource` already returns a promoted lease; release once, with no retry, billing or quality event. List and metadata are local. Check the pin and revoke before DELETE. Never restore an uncertain deletion or compensate any failed publication: even a confirmed owner-cap refusal leaves no ID fence. Rely on upstream expiry. Bound JSON writes at `WriteHeader`, after admission and upstream work. Leave deadlines in place through net/http's final buffered flush; the server resets them before connection reuse.
- Keep the four-spool limit and cap the entire envelope, including chunked epilogues. Never forward the original multipart body, client headers, a caller path or provider error. The three fixed `Files*` calls have their own inventory in `egress_call_sites_gate_test.go`.

## 首次派发前的有界等待

- `guardPipeline` 在读体或 WS 升级**前**取得用户/Key 两级门禁；`admitFirst` 在请求体或首帧校验
  **后**尝试账号。所有 REST 转发、Images、Gemini（含 countTokens）、独立 search 和 Responses WS
  共用此路径。只为确实满载的资源等待，不为资格、能力、健康、价格或上游错误排队。已有可用直连或
  允许的转换优先于普通排队；显式会话的首选缓存域可在跨域前等一次短宽限，不独占身份槽。发现面、
  管理面、普通重试和已建立 WS 的后续轮次不排队。Codex Responses 退避只借用队列容量，见下节。服务端 `max_inflight` 仍直接拒绝；等待者占在途名额。
- `scanFirst` 每次按实际车道构造 `scheduler.Eligibility`。只有转换到 Responses 的车道（Chat、
  Messages、Gemini）要求 `TransportConvertedResponses`，直连不要求；重钉沿用转换，唤醒重扫
  直连不继承转换要求。首次非空直连耗尽（`ErrAttemptsExhausted`）不能被缺失/静态不合格的
  转换覆盖，关闭等待也保留 429；编译空计划（`ErrNoAvailable`）遇缺失转换目标仍为 404。
- 带 `previous_response_id` 且当前计划 `ContinuationIncompatible()` 时，保守地跳过**仅为亲和**的
  宽限（含纯 SIWC/BPS 绕过组），不重扫候选判断是否必须查绑定。普通容量等待仍可用；实际续接解析
  看选中账号的能力，精确钉选优先于亲和。
- `[proxy]` 默认 `concurrency_wait_timeout="2s"`、`affinity_wait_timeout="150ms"`、`max_waiting=512`。
  总时限为 0 关闭等待；宽限为 0 只关闭首选等待；直接构造的零值 `Config` 仍立即返回。两段共用
  一个总预算，读体/等首帧不计时，换队列不重置，时限不传给拨号或流。普通排队满/超时返回 429
  （用户/Key：`concurrency limit exceeded`；账号：`no available account`），停机 503，断连仅记 499。
- 名额限本进程（不超过有效 `max_inflight`），每请求同时计用户和 Key，按执行上限一半向上取整、
  最少 1，用户/Key/账号分别至多 16/8/16；不限用户/Key 取最大值，账号上限 0 不等。多账号只占一个
  有空位的队列，同时订阅合格的忙账号。等待中的输入按底层缓冲容量计，每实例共 64 MiB；单票最多
  8192 个订阅，每实例最多 65536。无空位或超界直接拒绝等待，不截断订阅。快速成功不建票、不加锁、不计时。
- 真正休眠时不持有用户/Key 许可、账号租约或身份槽；唤醒后重验本地鉴权、组和配额及已解析策略，
  不重算付款/余额；从当前视图建新计划。并发释放与跨副本同步发布的余量改善只提供重试机会，
  不是严格 FIFO。`conc-sync` 沿用 500ms 单 pipeline，按上轮成功的正值为已归零/消失的用户和 Key
  补一次 0，失败下轮重试。成功发布后只用前后两轮的 ID 并集定位资源，按当前上限、实例数、
  新视图和本地在途数限量唤醒（含首轮、同值轮、归零条目消失及 N=1）。同一用户的不同 Key
  可有不同用户上限：按票据的 KeyID 取当前值，再叠加冻结的钱包钳制，不重读钱包；所有 Key 共用
  一份用户余量。发布时扣除本地在途数及尚未完成重试的提示（含释放提示）。`Ticket.Close` 只退
  队列名额，拿到的提示由 `admissionWait` 持有：同一资源已重试（含仍满）立即结清，不依赖再次
  入队；未消费则转交，不另加位。混合版本的远端归零可能仍需等字段过期；视图变旧本身不发信号，故同步故障时即使
  新请求可以放行，老请求仍可能超时。
- WS 升级后首个 `client.Read` 返回错误，表示未收到完整首条消息，不代表对端没发过字节。只记本实例自启动累计的
  `admission` 计数，不受 `UsageCapture` 影响，不造请求、用量、错误或尝试记录。主动取消前采样一次 `Cause`：
  首读专属 60 秒期限已到 → `ws_first_message_timeout_total`，父上下文结束 → `ws_first_message_context_done_total`，
  否则 → `ws_first_message_read_error_total`（含读限、关闭）。读成功永不计，空消息和坏 JSON 仍按原校验拒绝。
- WS 升级后拒绝写错误事件帧，不再写 HTTP。只有真正排队才由 `admission_ws.go` 启动**一个**受监督的
  `client.Reader(ctx)`（入口 ctx，不带等待期限）：空闲断连唤醒取消；遇下一条数据只取消息头，载荷留到 `relayWS` 的
  client-loop 按原类型和 `responsesWSClientReadLimit`（`MaxBodySize` 限于 16–64 MiB）消费，再走原有帧 hook。背压期间不探测排在数据之后的关闭。
  交接时不取消读、不并发 `Read`、不使用 `CloseRead`。已启动 Reader 时，准入拒绝或 relay 前失败
  （含拨号、缺价、SDK 本地拒绝）发错误帧后 `CloseNow` 再等待读者退出，不做会读完载荷的关闭握手；
  未启动 Reader 和既有 relay 的关闭策略不变。
  停机时 `StopAdmission()` 先唤醒等待者；HTTP 排空后 `CloseAllWS(ctx)` 立即强断普通连接，对真正
  停泊过、尚未交接给 dispatch 的连接等到拒绝写出并清理，超出总关停预算则强断。进入 dispatch 后
  仍按连接持有门禁与账号租约，不在单轮结束时归还。
- `/ops/workers` 的准入统计只读进程计数，不启动循环：`admission_waiting`、`admission_wait_bytes`
  是当前占用；`user_wait_total`、`key_wait_total`、`account_wait_total` 按资源计实际停泊次数；
  `admission_wait_admitted_total` 按获准阶段计（读体前、首派前），`admission_wait_duration_ms_total`
  按微秒累加后换算为毫秒；`admission_wait_timeout_total`、`admission_queue_full_total`、`admission_wait_cancelled_total`
  分别记录超时、拒排（含放弃宽限）与取消；`affinity_wait_hit_total`、`affinity_spill_total` 只计实际延迟过
  且最终交接的亲和选择，以最后选中的账号和车道为准，不计被丢弃的临时租约。

## 逻辑首派归因

- `dispatch-observer` 的 `route_first_*_total` 是本实例自启动累计。`failoverLoopWithPlan` 在适用的价格预检后、
  `beginDispatch` 成功且有计划、序号为 1 时只加一个计数；不依赖质量记录器，也不代表上游收到、成功或计费。
  含 search、`:countTokens`，不含临时预留、派发前拒绝、重试、WS 后续轮、无计划调用和 Files 资源操作。
- `hardContinuation` 优先（已匹配的续接或受管文件也算 `pinned`）；混合供给只按实际解析的绑定定责，
  SIWC/BPS 跳过解析本身不构成绑定。其余只读 `AttemptPlan.FirstRouteReason()`，不重算样本、域或即时门。
  冷启动探索、主动试选、主档耗尽后溢出分计；跨域首派不要求发生过等待。半开复核拒绝后只认改选赢家，
  不回写终态或逐帧计数。键名同步 `WorkerStatus.stats` 注释和两种语言的 `ops.stats`，见 `TestRouteFirst*`。

## 共享失败收尾与 Codex Responses 退避

- `failoverLoopWithPlan` 是换号与失败收尾的唯一执行者。`handled=true` 由 caller 收尾；否则先量耗时、解包本跳证据、观测真实拒绝，再由 `classifyFailoverAttempt` 只读规则给出 `attemptDisposition`（不写响应、日志、健康或释放租约）。`decideRecovery` 只用本跳事实、原规则处置和剩余预算决定下一步；本地折算的 400 不能授权重派。
- 决议后按原处置投递一次健康事件（下述容量首跳例外），结束观测并记录一行 `attempt_logs`，再写最终错误。观测只投影原始 `AttemptOutcome`：BPS 否决不把 0/429/503 变成已交付；未能再次派发时由 `foldOwner` 封最后一条真实边。预检、等待、预留失败不是新尝试。骨架先归还本跳租约，再等待、预留或按原 `attemptDisposition` 收尾。499 不写客户端，确定性拒绝走 `recordAttemptLog` 和 `writeRejection`，不重复分类或释放。账号判死单独审计、不额外投递健康。`writeFailoverExhausted` 仅用最后一次真实派发收尾；普通 429 复用原 `Classify`，其它耗尽规则查找只控制响应。
- 真实 WS 业务帧进入底层 Write 后报错，或写后因传输、读取、渲染或聚合失败而没有明确结果，
  **禁止重放**，即使下游只有心跳或完全未交付。静态首帧写错、Codex 首帧写成功后预读失败由调用点否决；
  Codex 首帧 `Send` 失败保留 SDK 建议。REST 流在截断归一前冻结读裁决（通常为 `ResponsesReadAdvice`，明确容量读拒绝见下），合并载荷否决；
  非流式转换的本地输出失败按 `ConvertedWSResponse` 判实际传输。拨号、SDK 自动预热、写前失败、
  明确业务拒绝（含首帧判死）、尺寸回退和实际 HTTP 请求仍走原策略。已建立的原生 WS 只走既有中继。
- 只有 `sdkbridge` 读取 SDK 的 Responses 提交事实和最早重试时间。原输入同号仅考虑 SDK 明确未发出业务轮的升级/预热拒绝，或下述完整容量拒绝。已合入的 veto 永不撤销；打开响应体后的读错和 SSE 载荷不能获得调用期许可，原始 HTTP 流返回的历史错误不能贡献等待提示。已建立的原生 WS 只走既有中继。未提交的 HTTP 429 用最后一跳有效提示的剩余整秒向上取整，规则覆写状态时仍不透头。
- `CanRetry` 只判基础资格；`failover_attempts` 包含首跳。容量特例之外，已识别的业务轮拒绝若无法证明未提交或提示无效，禁止重放。明确未提交时，正提示先等再选，没有正提示先试普通候选。即使首次拒绝后未等就换号，再次收到同类拒绝也立即收尾，保留本跳提示。普通 429 的提示仅用于最终 HTTP 响应，只有普通遍历耗尽、本跳 429 的原 `Classify` 不惩罚且未提交 wire 时才考虑 `ReservePrevious`；默认 `seed-429` 仍会冷却。
- **Codex 后端 Responses 调用期容量**：本次直接错误在投影前交 SDK 核准。只有完整 429、严格信封和精确文案的直接 POST、升级或有 `Unsent` 的预热可入选；POST 不是 `Unsent`。选 WS 收到 POST 拒绝还须本跳同步 `wsFallback` 证明写前回退（426、本地超长或预热 1009），业务 1009、缺证和冷却旁路不算。原输入首跳、机会未用、尚有预算、规则不惩罚或首个匹配精确等于默认 `seed-429` 才能选等待后同号。选择即消耗原受限机会且只免本跳默认冷却；取消或预留失败不补投。后继按当时规则正常处置。
- **严格顺序仅限 REST 流式（含转换）选 WS 的 Codex 后端**。`ResponsesCapacityCall` 区分普通、目标否决、有序 429 和明确升级拒绝。普通码同文案但缺 `Unsent` 的预热、冲突或禁止提示、已更正输入、半开、额度、背压、无有效 owner、已提交（含心跳）、撤权、真实用量等均不得借目标走普通 Next。首跳只查一次 `ResponsesInputPortable(route.body)`，按原计划只准 A→A→B，不能跳过 A2，也不能从普通换号中途重开。A2 只有再次合格或本次直接、完整 `{}` 的可重试 Upgrade 5xx 才能去不同的 B；其它失败（含无独立许可的读错）以及 B 任意失败均停，绝不更正或追加 C。预留后核实相邻序号和两个前驱，A2 还核实 K、指纹、模型和出口；新派发清上跳未提交的传输头。此入口经 `StreamBodyCallOrdered` 保留预热的转义错误及 failed/rejected 容量声明，不能忽略或重拨。升级、预热、写前改道和实际 WS 读中若同一 429 同时判死，只追加容量否决，保留原判死错误和一次上报（即使判死类型不带状态）。A2/B 的 Codex 流均由 `dispatchHandoff.singleSubmit` 单独限制业务发送（有序入口传给 `StreamBodyCallOrdered`，其余如 B 选 HTTP 用 `StreamBodyCallOnce`），允许写前改道，不允许业务写后 1009 再 POST 或 401 再发；不承诺上游只执行一次。
- **唯一业务读例外**：仅上述有序入口的实际受管 WS。`freezeRead` 在标记错误和关闭前，把原体及本跳直接 429 `ReadErr` 交 `ResponsesCapacityRead` 核实；仅 SDK 明确授权时用专用裁决替代通用 turn 否决，不声称未发送。`FailureEvent` / 直连 `PayloadError` 的目标声明在映射或早退前经 `ResponsesCapacityTarget` 只能追加否决。必须持有可用写端、`routeUncommitted` 且 `DeliveryNone`；遮蔽、撤权、提示冲突、最终背压等均停止，不能把已消费的拒绝改判成压力。直连用本跳回执，转换用 `withCodexRecovery`，只交回原调度循环。
- **展示安全不等于可重试**：容量读只容许空前缀、无响应 ID 的协议元数据/计时，随后可有一条非 queued 的 created 和紧邻同 ID 的 progress。须完整具名、符合 `preludeFields` 分层白名单，无指令、用量、工具、结果或终态，按源帧 `FitsPrelude` 计入 64 帧 / 256 KiB，映射丢弃也检查。复用直连展示投影，不改变 `Hold/Defer/Publish`；仅本次有证读拒绝可保留暂存前导的真实 TTFT 并重派。
- **等待与溢出**：首等默认 5 秒，有未来指令按其下限；每次加 `[0,1s)` 抖动且单次合计 ≤10 秒，共用首跳绝对期限。有序 A2 仅有未来指令才再等，记录期间过期直接重验。两等均先归还账号，以最后拒绝的目标领一张票，只计当前输入和最后拒绝；无票、关闭、忙或失效均停止，立即换 B 也要 `refreshRetry`。其余入口（选 HTTP、非流式、原生 WS 拨号）保留 `ResponsesCapacityRefusal`、最多一等与旧的非严格策略：无正提示且默认等待未开始，或等待后 `ReservePrevious` 仅因 `RejectBusy` 失败，才允许直接 A→B；后继遇不同错误按旧矩阵。WS 只有实际退避才不交接首次准入已读的后继帧。见 `TestCapacity*`。
- **一次更正输入，不重放 400**：仅 REST → Codex Responses（含转换）可使用 SDK 的不透明更正能力。直连已开流时只认当跳 `streamReturn.correction`；调用期和其它路径只认最外层 `*attemptRetryFailure`，不沿错误链寻找。首个业务声明明确拒绝、未提交客户端、无用量/工具/输出、无硬钉或惩罚且预算足够时，`decideRecovery` 才可选 `recoveryRevised`。仅在此后由 SDK 对转换、策略之后的 `route.body` 生成副本，省略唯一命中历史 reasoning 项的 `encrypted_content`；不记录选择器、不改原体、身份或认证。`RevisedInput` 只标记已更正的原始 400（`upstream_responded`，非判死）；普通 `CanRetry` 不放行。
- 流式未提交出口只在读后 `sdkbridge.ManagedWSBody(resp.Body)` 为真时信任 SDK 对此前消息的判定：本跳明确给出更正能力，才允许已核实的 `codex.response.metadata` 头前导。HTTP（含 426 和惰性 1009 回退）此前有任何数据仍否决更正，包括暂存或映射丢弃的帧。不能按配置的传输、TTFT 或 `Content` 推断资格；心跳、暂存溢出等已提交情形仍不更正。
- 更正成功后释放原租约，经 `retryReady` 和一次 `refreshGate` 重验授权、配额与冻结策略，不重取并发许可或重算付款人。只用原计划 `ReservePrevious`，不等待、不改选；无变化、超期或预留失败保留原拒绝，断连、停止或本地拒绝优先。每跳重新预检、映射和 `Prepare`；后续普通换号只有 Codex Responses 仍用副本。更正与未提交 429 各限一次，共用尝试上限及最早绝对期限；若再退避，原体和副本均按容量计入。见 `TestReasoningRecovery*`。
- 两种同号预留都以释放前的 `scheduler.DispatchedEgress` 为准。每次重选都清本跳 `bookKey`，从入口 ctx 派生出口提示；普通换号走 `finalizeEgress`，同号走 `SamePreviousEgress`。出口不符时释放并撤销预留，不拨号、不改选，保留原拒绝和序号。仅命中本跳出口的代理故障隔离到该出口，不惩罚账号。
- `BeginDelay` 占等待人数、缓冲容量和用户、Key、账号名额，保留已有用户和 Key 执行许可，不订阅并发释放。唤醒后用 `refreshGate` 重验，重用原计划和每跳价格预检。退避和后续派发共用失败派发开始时的预算，WS 预算只覆盖拨号。WS 停泊期间沿用唯一的 `wsAdmissionRead`，出现后继帧头即放弃重派，观察到断连或停机按 499 或 503 收尾。真实同号派发在 flow 中记 `retry`，跨号记 `failover`，放弃等待或预留不产生 attempt。

## Codex Responses WS → HTTP 回退观测

- `codex-conversation` 的 `ws_fallback_*` 是 SDK 进程级决策计数，不是实际 POST 或成功次数。`local_oversize` 是本地写前超限；`peer_1009` 是本条消息首个文本帧前对端以 1009 关闭（不能据此推断限制来源）；`upgrade_426` 是后端握手被拒；`cooldown_bypass` 只计数，不告警。选择的传输仍是 WS。
- 缓存客户端经 `CaptureCodexWSFallback` 同步写入当前 `dispatchScope`，包括流式读体时才决定的回退；无 owner 不补造归属。`failoverLoopWithPlan` 在本跳完成后按 `(template_id, 客户端 format, reason)` 独立领取每进程一分钟的非滑动窗口，只保留命中的标量。表不逐出，按历史模板 ID × 有限格式 × 三种原因增长。正常退出在清理和 `flow.settle` 后按跳序写 `codex websocket fallback to http`；时间戳不是决策时刻，后续重试可能延迟写出，panic 不写。
- 按 `request_id` 和 `attempt_ordinal` 关联。握手不带长度和复用字段；消息的 `frame_bytes` 是最终 WS JSON 字节数，`advertised_limit_bytes=0` 表示未知，`ws_reused` 表示本次取用缓存连接。告警只读 SDK 事实，不扫描正文、不记录模型或身份材料，不改变重试、健康、计费；容量拒绝只用采样前的当跳事实。回退 HTTP 若又触发既有 4xx 指纹或 403 证据，各自独立观测。

## 关键不变量

- **金额单位（spec money-unit-scale）：最小金额单位 = 1e-9 USD**（旧「毫分」1e-5 的
  1/10000；常量唯一在 `domain.MoneyUnitsPerUSD`）。本包内的计费算术只经
  `billing.go` 的纯函数，**禁止**在 proxy 里再写 `1e5`/`100_000` 做金额换算。
  - `applyMultiplier(cost int64, m int)`：`cost` 是**单位**（不是毫分），`m` 是
    basis points（10000 = ×1，`m == 10000` 恒等短路），语义 round-half-up。
    新单位下 `{600,400} → 24`（= $0.000000024，旧单位下会被舍成 0）、`{12,400} → 0`
    （真值不足半个单位，是**必然结果不是 bug**）。
  - 单价倍率、token 成本、图片/工具按次合计、均价快照与整单倍率共用 `domain.PriceSum`
    的非负宽乘加、最终一次 half-up；各倍率阶段仍独立取整。不得按中间乘积预算截断计数或价。
    预检 `PrecheckPricesForGroup` 用结算同源的组、档位和首中规则，普通请求不把未知长度当 0；
    **确定**单价溢出则派发前 402，审计记录 `billing price overflow`。search 以固定
    `codex-search`、空档位、已知 0 token 检查；仅缺价回退按次默认值，仍不做个人余额预检。
    已交付时单价或账单溢出保留用量与可表示的乘前成本，`Cost=0`、`BillingTier=price_overflow`
    并 WARN；不改交付状态、不走 search 缺价默认值。
  - **测试期望值不写金额字面量**：凡是「从内置种子取值」的断言（模板库启动期种下的
    `web_search`/`file_search`/`web_fetch` 三行 + `codex-search` 一行，`source=manual`）
    一律引 `domain.DefaultWebSearchToolCallPriceMillis` / `DefaultCodexSearchPricePerCall`
    等常量（先例：`pg_group_price_override_test.go`、`pg_search_endpoint_test.go`）。
    原因有两层：① 单位若再动，字面量必然漂成假绿/假红；② 用例自己
    `UpsertPriceEntriesFromLiteLLM` 的同名行**写不进去**（litellm 同步守卫
    `WHERE source != 'manual'` 跳过既有 manual 行），实际读数来自种子——写死旧种子值
    的断言看似「用例自己插的价」，实则绑定了别人。用例自己插入的行
    （700/500/10800/5400 等非保留键、或组覆盖）仍是字面量。
    **数值本身钉在 `internal/domain`**（`price_entry_test.go` 的
    `TestToolPriceDefaultsPinUSD`：数值 + 用 `MoneyUnitsPerUSD` 换算的 USD 语义）；
    引常量不替代那条钉——种子 DDL 与断言同源，只改常量全仓不会红。
    **保留键的守卫有机械证据**：`pg_group_price_override_test.go` 故意用旧单位的
    1000 尝试覆盖种子，并断言 `UpsertPriceEntriesFromLiteLLM` 只落地 2/4 行
    （`WHERE source != 'manual'` 整行跳过）；删守卫即红，别把这两行当空转数据删掉。
- **组资格在鉴权后、quota 前硬生效**（spec group-entitlement；`KeyMeta.GroupEntitled`，
  零值 = 拒绝 fail-closed）：`guardPipeline` 的分支必须夹在 `rm.meta = projectKey(meta)` **之后**
  （err_logs 的 user_id/key_id 取自 rm.meta，提前则归属 0/0）与 quota 块 **之前**（未授权
  key 无论额度是否耗尽、可花是否为 0 都是 403，不漏成 429/402）。请求期只有一次 bool 读 +
  一个分支（零 DB/零分配/零锁）；判据（公开 || 直接授予 || active 组织授予；组软删 ⇒ false）
  由 `repository.KeyRepo.LoadKeys` 在装载期算好，本实例写路径由
  `service.upsertKeyMetaInMemory` 算好（远端由既有 `publish{Keys:true}` 覆盖）。
  `!meta.GroupEntitled` → `writeGatewayTypeError(errGroupNotEntitled)`：OpenAI wire
  `{"error":{"message":"group not entitled","type":"gateway_error"}}`、gemini
  `{"error":{"code":403,"message":"group not entitled","status":"PERMISSION_DENIED"}}`；
  `recordRejected(..., http.StatusForbidden, domain.ErrAuth, ...)`——403 与 401 同属
  「凭据/授权」失败（**不**新增 `ErrorType` 枚举），文案不泄露组名/成员/可见性。
  `/v1/models` 与 gemini 发现面（`/v1beta/models*`）在 `lookupGroupModels` 里用**同一个**
  bool 同判 403（在 `sched.GroupModels` 之前——否则私有组模型清单会泄露），且 403 **不落**
  err_logs（既有行为）。**403 / 404 分工**：未授予私有组 / 软删组键 → 403
  `group not entitled`；「已授权但调度器快照缺失/未加载」→ 404 `group not found`
  （`errGroupNotFound` 只剩这一义）。导致 403 的两条行为变化（未授予私有组 key；软删组
  key 由 404 变 403）记在 `CHANGELOG.md` Breaking 与 `internal/repository/AGENTS.md` 的审计 const。
- 热路径零 DB、零每请求锁、**零新增分配**（`pipeline.go` `guardPipeline` 注释；不用
  release 闭包，两条 defer 展开）。入口取对话标识也不例外（`TestFormatEntryConversationNoNewAllocs`）。
- **热路径的 debug 日志必须先判 `DebugEnabled()`**（spec `backlog-behavior-fixes` F2）：
  `p.log.Debug(...)` 的实参在 info 档下**照样求值**（`logx.String`/`logx.Bool` 的构造与
  格式化），一条未设防的 debug 就是每请求白付的分配。四个 gemini 站点
  （`gemini.go` `handleGemini`、`caller_gemini.go` 的 `Call` 与
  `handleGeminiCountTokens`、`caller_converted.go` 的 gemini 客户端分支）统一写成
  `if p.log.DebugEnabled() { p.log.Debug(...) }`；nil logger 下 `DebugEnabled()` 恒
  false（`pkg/logx` 契约）⇒ 不引入空指针风险。新增 hot-path debug 照此办理（`internal/server`
  / `internal/scheduler` 已有同款先例）。**机械面两层，缺一不可**：
  `TestGeminiDebugFieldsOffByDefault` 证**内容语义**（info 档零 `gemini_*` 行、debug 档
  四个站点各自真值，含 `gemini_lane=native`）——但它在 info 档看到的只是 zap 丢弃后的
  结果，**把守卫删掉它照旧全绿**（变异验证过：守卫是性能不变量，不是日志内容不变量）；
  守卫的**存在性**由 `TestHotPathDebugLogsAreGuarded` 用 AST 钉住（每个
  `p.log.Debug(...)` 必须落在某个 `if … DebugEnabled() { … }` 体内；白名单只有
  `caller_gemini.go` 的 `gemini countTokens unsupported` 这一条 fail-closed 罕见路径，
  新增/删除站点必须同步该表）。
- **入口字段投影**：REST JSON 与 WS 首帧都在 `json.Valid` 后由 `scanRequestFields` 单遍按解码键名拒绝重复
  `model` / `stream`。REST 六个入口字段只读裸键首值，WS 首帧用解码键名；两种 Responses 的
  `previous_response_id` 按解码键名取值，重复（含首值为 null 或空串）时不取 ID，只标记歧义。
  不在扫描层一律拒绝：静态车道 400，SDK 车道保留原文、禁止换到未绑定的静态账号；受管文件仍由
  `inspectMedia` 独立校验歧义。仅 Chat 借用原始 `messages`，续接 ID 独立持有。
  直连文本 HTTP 的非空无转义模型可经 `directRequestModel` 复用本跳 `RequestedModel`，目标仍是
  `sel.Model`；独立调用、非规范模型和转换体按各自 wire 取值，不在改写后复用原始偏移。
- **对话标识**（入口 `reqMeta.hasConv/convHeader/convBody`）：顺序为头 `Thread-Id`、`Session-Id`、
  `X-Session-Id`（规范形键直查 `r.Header` map，不得用小写键 `Get`），然后体键
  `prompt_cache_key`、`conversation_id`、`session_id`（REST 复用 `scanRequestFields` 的裸键首值，WS 取首帧）。
  入口只记原始切片，首次构造 Codex 会话键时才物化；出口定型和 SDK 共用本跳 `bookKey`，
  重试时只清此键，不清计费所需的 `convBody`。转换车道也用入口原始头体，不额外写入报文或日志。
  **BPS 的 REST → WS 复用键独立**：头同样优先取线程；体只认解码键名 `conversation_id` 再
  `session_id`，任一逻辑键重复就放弃体来源。`bpsKey` 按请求复用，不替代粘性哈希或计费身份。
  等待时两种借用共享的原体只计一次；改写后若仅 BPS 借用，首派前留摘要释放原体。
  **唯一有界例外**：`risk.go` 的可选计费策略只取显式粘性来源（Session-Id 优先；体键按完整 JSON 解码，
  非空、无控制字符、最多 256 UTF-8 字节，排除凭据）。仅 Codex（含 SIWC）Responses 明确声明
  `cyber_policy` 输入拒绝时，每请求或已确认 WS 轮最多一次，由 `risk.Engine` 在入队前独立复制，
  原值仅在限时 Redis 管理记录中供管理员查看，不进日志、DB、指标或 Redis 键。词表与错误状态仍以 SDK 为准。
  `enforce` 仅在后续同网关 Key ID、同会话的可计费文本行把缓存读移入普通输入；不改总量、缓存写、
  上游或下行、质量观测、健康与重试。`logWithCtx` 只盖章；`applyBilling` 以 gross 选档成功后、写价格快照前，
  仅对 `logBillable` 且有缓存读的文本行同步查一次 `risk.Engine.Lookup`。关闭、观察或无标记时不解码身份；
  不做请求级 I/O，不在日志上携带策略、请求指针或标识。HTTP 和 WS 首轮都用准入前的起点；WS 后续轮只用
  已确认 create 的入站消息头时间（含停泊、分片），不用 `CreatedAt`。触发本轮、陈旧、归属或起点不明不加价。
  仅 WS 上游读者可在 `wsCreates` 中跨轮复用已验证的 Key 绑定摘要，翻轮或回滚不复制；每次结算重查策略、
  激活和过期时间，拒绝观测仍从原始有界来源提取。
  这不改变普通 HTTP 的 `RelayHeaders`，也不抹去独立的显式协议字段：Chat → Responses 与原生
  Responses 一样，静态上游可收到显式 `prompt_cache_key` 和 `prompt_cache_retention`（可信
  `request_patch` 最后生效）；SIWC 平台由 SDK 保留显式 body key、过滤 retention。两者都不根据
  头或会话补 key。OAuth/PAT 后端只按 SDK 会话发 key，匿名不发，不透传客户端 key 原值或 retention。
  这些字段不保证命中；不要放秘密，上游错误文本若自行回显，既有错误路径仍可能记录或转发。
- **粘性键（`AffinityHash`）的顺序与对话标识故意不同**（spec
  `platform-session-sticky-slots` §2.3）：粘性是
  `Session-Id > X-Session-Id > Thread-Id > 体键 prompt_cache_key > conversation_id >
  session_id`，而对话标识是 `Thread-Id > Session-Id > X-Session-Id > 体键同序`。两套顺序
  服务于两个问题：**会话级标识比线程级稳定**（thread ⊂ session，线程随窗口轮换），拿它当
  粘性 basis 才不会让缓存域按线程碎片化；而"这次请求属于哪个对话"要的恰恰是最细的那个
  标识。合并其中任何一套都会静默改掉另一种行为——`TestAffinityPrefersSessionHeaders`
  （`conversation_entry_test.go`）逐行钉住两边的顺序差（三头同发取 `Session-Id`；只发
  `Thread-Id` 也粘）。**没有"无亲和时用对话哈希兜底"的第二套机制**（不可达且热路径分配）。
  `setEntryIdentity` 一次选定粘性来源；计费和观测只读胜出头或 `convBody` 原片，凭据排除后不回退。
  WS 粘性哈希完整解码字符串，REST 粘性及 SDK 对话标识沿用 `parseStringValue` 的转义语义。
- **Gemini 生成例外**：`setEntryIdentity` 只按上述粘性顺序取三个头的首值，
  首值为空就换下一个头。原值直接哈希，不从请求体（含 `cachedContent`）推断，不设置对话标识、
  不走会话簿，也不改变出站头策略。软亲和不保证同域或同账号；混合部署时旧实例仍忽略这些路由提示。
- **匿名 Chat → Responses 补差**：每次首派或唤醒仍先试直连。仅当补差计划构建成功，且无显式亲和、
  对话标识、钉选或续接时，从原始 `messages` 开头最多 64 KiB 取前缀提示。按请求只算一次，放弃也不重算。
  `firstRoute` 只借用原体到首次计算或 `admitFirst` 返回，排队按 `cap(body)` 计一次。提示可用于槽位；
  只有无主档的合格冷启动计划才前置一个与原样本不同的 Explore 账号，忙时立即走原样本及轮转，全部满载才按原规则排队。
  媒体拒绝时用于确认模型存在的计划不消费提示。补差始终排除 Files 模板并要求 `TransportConvertedResponses`。
  不触发显式亲和宽限，不开启会话簿或硬绑定，不把提示发给上游或写入日志、Redis。相同开场可能集中到
  同一账号，前缀相同不保证缓存命中或会话隔离。
- **粘性哈希 basis 是跨版本契约**：参与键集合 + `scheduler.CacheAffinityHash` 实现，同一个
  hash 同时喂两处——缓存域（`Execution.AffinityHash` → 首选档的环投影）与亲和槽位
  （`scheduler` 的 `Pool.ClaimAffine`）。任何参与键集合/实现的变更都是**破坏性变更**（滚动
  升级期同一对话可能落在两个缓存域/两个槽位 session，首次部署冷启动一次）。
- **会话路径 vs 槽位路径**：`scheduler.Execution.Conversation = rm.hasConv && p.conversations != nil`
  （会话簿为 nil 时回到槽位，避免匿名身份）；控制面再按凭据面收窄成
  `Selection.Conversation`（`∧ credential.SupportsConversationBook`，只有 codex 后端面能
  参与会话簿）。数据面只读 `sel.Conversation` 这一位：会话路径每次尝试按当次 `sel` 重新
  `book.Prepare`（跨缓存域故障转移时对话键随之改变）；槽位路径传入
  `sel.HandleOrDetached().Thread()`，由 sdkbridge 的 `ThreadHandle.identity` 按 `Frame` 组装身份。
  **siwc 恒为槽位路径**（平台面 + 会话簿会被 SDK 拒绝），门禁
  `TestSIWCSelectedNeverBooks` / `TestSIWCWSSelectedNeverBooks`（选中 ⇒ `Book == nil` +
  平台面照常拿到首帧）。
  WS 首帧按当次 `sel` 改写模型，同一份字节同时给拨号（`WithConversation`/`WithFirstFrame`）
  与 relay 写出——二者必须逐字节相同。
- **SIWC 的同连接前驱不是持久续接**：`store=false`、`SupportsContinuation=false`，不启用会话簿。
  仅原生 WS 可带本连接最近可续响应的 `previous_response_id`（包括返回有效 ID 的 `generate:false`
  预热和 `response.incomplete`）；失败、取消和本地拒绝不推进基点，增量可只带工具结果。
  重连或 `previous_response_not_found` 后由客户端去掉前驱、重发完整输入；网关不缓存历史、
  不替客户端重放。HTTP 和 HTTP→WS 仍由 SDK 过滤前驱。
  只有有效 `configuration_update` 的选档覆盖随匹配前驱沿用；完整输入重新计算，未更新则重置。
  `siwcClientCreate` 只对后续 create（含省略 type）校验原客户端模型，再由 `wsFirstFrameForSel`
  复用首帧映射；换模型须重连。SIWC 不能重叠 create。SDK 校验匹配活动 ID 的 `response.interrupt`
  （`discard_partial_items`）；转发不代表平台一定接受，`accepted` / `failed` 回执均不是生成终态。
- **SIWC 输入兼容仅由 SDK 整形**（HTTP、HTTP→WS、原生 WS 同源）：兼容的明文 `agent_message`
  和可配对的旧 shell 历史转为标明来源的 user 数据。密文任务只留 `content_unavailable` 标记，
  畸形消息和无法表示的旧 shell 历史剔除。标记或空输入不等于还原任务，仍可能调用工具或计费。
  合法 client `tool_search` 与配对发现历史原样保留，裸声明过滤、不补 `execution`；保留支持的
  `defer_loading` 与 `web_search.filters`，不把受限搜索降级为裸搜索。`tool_choice` 按可见工具集合检查，
  无法保真的显式限制或非法工具发现历史仍独立拒绝，不因历史损失放宽。
- 普通请求续接零 Redis（`TestContinuationOrdinaryRequestsZeroRedis`）；带 `previous_response_id`
  的首请求按计划和 `Selection.SkipContinuation` 决定是否查绑定。Codex 会话路径的 Redis 访问由 SDK
  会话簿按设计 §3 发生（本副本命中零 Redis，`TestCodexConversationLocalHitZeroRedis`），
  回写由 `ConversationWorker` 异步批量完成，不在续接代码里。
- 硬续接（API key 账号）：missing/expired/Redis 不可用一律 fail-closed（410/503/409），
  零上游拨号；钉选后 `hardContinuation=true`，绝不迁移到其他账号。
- **BPS / SIWC 选中时不查续接绑定**：REST/WS 共用 `admitContinuation`，`bpsSkipsContinuation`
  虽沿用旧名，实际只读调度器按选中账号装配的 `Selection.SkipContinuation`。跳过解析不等于
  网关删除字段；BPS 由 SDK 过滤，SIWC 见上。判据不是计划里是否存在某一类候选。
- **Codex 不写续接绑定**：没有任何 Codex 传输写续接绑定（W1/W2/W4/W5 在 Codex 分流之后、
  W6/W7 的 `contTag` 对 Codex 为空，均不可达，代码处有注释）。`resolveContinuationBinding`
  （HTTP 与 WS 共用）：`plan.ContinuationIncompatible()` 为 false（全员原生支持续接）时不做
  续接解析，不查 Redis，续接存储故障也不 503，`previous_response_id` 交给 SDK。否则由
  `contResolve` 解析；无转换回退、无绕过可能的直连计划全忙时，可在等待前按实际命中的桶查一次。
  命中只认原账号、指纹和身份代际 K；若预留不是原账号，归还后以精确约束重建计划，满载只等该账号、
  满/超时 429，身份变化 409，唤醒不重新解析，不占尝试序号。未命中且首个预留是
  Codex → 不 410、`hardContinuation=false`，id 交给 SDK；未命中且首个预留不是 Codex →
  照旧 410；Redis 不可用 → 503（无法判断是否存在 API key 绑定，放行会让 Codex 静默丢
  上下文）。混合组里 Codex 产出的 id 是否 410 取决于首个预留落在哪类账号（不确定，已认可）。
- **静态续接绑定与 hold 期**：续接入队（`contEnqueue`）在 `ProcessFrame` 的
  写出前 seam、**不受 hold 拦截**——失败尝试的 `response.created` 虽被暂存后整段丢弃
  （客户端看不到该 id），其 `response.id` 仍已异步绑定到失败账号（TTL 24h 自动过期；
  客户端不可引用 ⇒ 24h 孤儿键；若上游两跳复用同一 response id，第二跳绑定会 conflict）。
  正常 hold 窗内每流只入队一次；收紧（推迟到 id 帧真正写出）另立切片。
- **SDK 本地拒绝**：`sdkbridge.IsInvalidBody` 识别错误链，`sdkbridge.CodexLocalReject` 是专属
  `error.code` 与固定文案的唯一映射：前驱失效 `previous_response_not_found`、输入或工具不兼容
  `unsupported_request`。其它形态错误沿用无 code 的 `invalid_request_error`，禁止按文案猜重放码。
  HTTP 未提交时回 400 `{"error":{…}}`，已提交只写一组 Responses 错误帧（`TestResponsesCommittedLocalReject`）；
  WS 回 `{"type":"error","status":400,"error":{…}}`。HTTP、WS 拨号/首帧由 `finishCodexInvalidBody`
  记录 400/`Err4xx`/`not_sent`，WS 随后关闭。`sdkbridge.CodexLocalRejectDiagnostic` 只按错误链为
  这条管理错误行选择固定文案：`invalid request body: siwc_choice_conflict`、`invalid request body: siwc_search_history`
  或 `invalid request body: previous_response_not_found`。
  其它拒绝仍记 `invalid request body`，历史行不回填；个人错误日志按 4xx 规则投影，不直接显示诊断。
  **后续帧**本地拒绝只计 `conv_local_rejects`、回错误帧，不写新行、不消耗在途轮、不建失败轮，连接继续。
  各处均不冷却、不换号、不把本地拒绝当上游派发结果。
- **流内账号级终止必须上报失效链**（spec `upstream-error-attribution` §2 A1）：
  `streamCodexResponsesCore`（HTTP 入口 + Codex 通道）在 `RelayWithResult` 返回后由
  `freezeRead` 在关闭前检查真实 body + 实际消费的直接 `ReadErr`。仅 SDK 确认的读期拒绝且
  `IsFatal(ReadErr)` 成立才冻结判死证据；`upstream.close()` 后、最终归因前调用一次
  `p.codex.FatalPrepared(prep, read.fatal)`，不拿写错、旧错误链或未消费的读错判死。
  为什么只能在这里：SDK 的 WS→SSE 适配层把**读期** error 帧翻成
  `*AccountDisabledError`（无 status 的 `subscription_sharing_user_not_eligible` ⇒
  `Kind: Ineligible`；带 `status:403` 的同码走 `businessHTTPError` ⇒ 同类型），这些错误
  只经 `Body` 读出、**不**经过 `StreamBodyPrepared` 的 `translateError`，SDK 的 Auth 回调
  也不覆盖 `sseView` 读路径 ⇒ 判决静默丢失（生产实证：`SetAccountFailed` 恒 0、账号被
  反复选中）。幂等靠 `reportCredentialEvent` 的 CAS 双源去重（与 StreamBody 返回路径的
  `translateError` 不双报；降级装配无 `Latch` 时走 `SetAccountFailed` + `FailAccount`）；
  `prep` 是本次请求的 `Prepared` 句柄，空句柄时 `FatalPrepared` 自带 no-op 防御（调用点
  不再另判 nil）；每流一次 `errors.As`（冷路径），不新增 goroutine/锁。**归因不变**：A1
  只做上报，`err_logs.error_type` 维持现状（无 status 的 fatal 行仍 `network`、带 status
  仍是 `4xx`——`statusOf` 反射读 `StatusCode`）。用例锚：`stream_fatal_report_test.go` 的
  `TestStreamFatalIneligibleZeroContent`（V1 零内容）/ `...AfterContent`（V2 内容之后）/
  `...WithStatus403`（V3 SDK `errors.As` 形状 + 上报 + err_logs 4xx）/
  `TestStreamFatalQuotaFrameNotReported`（V4 明确耗尽不判死、按 429 暂停）/
  `TestStreamFatalNoReportOnClose1011Only`（V5 仅 1011：零内容 ⇒ 5xx+10m，内容之后 ⇒
  network + 无健康事件）。
- **SIWC 资格复核**：`streamCodexResponsesCore` 只在直连平台流读后用 `ManagedWSBody`
  核实真实 WS。必须是当次消费且未被遮蔽的重放否决直接包装 1011，未见源内容或终态，
  无业务交付、写败、取消、超时、拒绝、半开复核或独立 body 背压。即使没有明确 WS 拒绝，
  `ResponsesReadRejection` 仍可在关闭上独立标出 Unsafe 或额度事实，均否决复核。
  暂存和心跳允许；已公开只认真实匹配的开场，不能仅凭容量释放。仅此资格沿用整个业务前缀的
  64 帧、256 KiB 上限（含等号）：`reviewPrelude` 复用 `sserelay.FitsPrelude` 按映射后长度计数，
  配对不清零，含后续进度、待决片段和提前 `[DONE]`，不含纯注释或 mapper 丢弃 / nil。
  非 nil 的零长度映射只在复核资格中计一帧，不写出、不占暂存槽。
  源内容或终态即使未给出也否决。超限停止计数，不影响交付、恢复、健康或计费。
  `dispatchHandoff` 仅携当跳意图，绑定未封口时还借其预算的 Done。`failoverLoopWithPlan`
  在健康投递、观测和失败记录后、释放租约前复核 0 码 5xx、无压力、wire 和 `callCtx` 有效，
  才经 `scheduler.SIWCReviewFor` 签票异步提交一次。不重读已封口并主动取消的流预算，不重放客户请求。
  `siwc-eligibility` 只用合成输入，不计客户用量，确认后走原 K/E 围栏。见 `TestSIWCReview*`。
- **原生 Responses WS 一轮一结算**（`ws_relay.go` / `ws_rounds.go` / `round.go` / `ws_report.go`）：
  - `relayWS` 上游读循环单写轮状态，先 `round.observeWS` 再过续接 ACK 闸门。`wsFrameDecision`
    分开决定交付资格和透传、丢弃或安全拒绝；只有合格且实际写出的帧计入 `businessN`（包括 `response.created`，
    不含错误、中断回执、陈旧尾帧）。首轮已打开，包括 `first=nil` 的首帧已发送路径。
  - **静态 key 硬续接**：复用生命周期或首 delta 的 ID 投影；其余帧只在启用 ACK 时探测选择器。
    `response_id` 与 `response.id` 按解码值核对（含转义，null 视为缺省）；重复、冲突、非法 ID
    均拒绝。每次变更先绑定再放行；无 ID 终态立即按序放行，不替下一轮取得 ACK。首次 ACK、
    无 ID 终态与 EOF 共用 `flushWSPrefix`，失败按实际写出结算，未交付的暂存工具/图片不计费；
    成功终态即使 ACK 或下行写失败仍以观测到的用量和 output 取代规则为准。
  - 后续 create 经 `wsCreates.write` 发布可撤回意图，确认后按写序消费；本地拒绝、写失败、控制帧
    不留票。独立 `response.created` 仍可开轮；缺 created 时，新票和新 ID 足以认领直接成功终态，
    无 ID 的后续直接成功不能凭空扣费。新票后的无 ID 错误可归本轮。冲突或重复的旧终态不抢新票。
    OAuth/PAT 只有客户端 `response.interrupt` 不会被 SDK 整形成 create；静态出站票据按解码后的
    `type` 判断，不改 `request_patch` 的裸字面匹配。仅记活动和最近结算 ID，**SIWC 另保留 SDK
    仍可续的成功基点**（具名失败、取消、无票独立轮都不能覆盖它）；不查历史或新增绑定。
    缺 created 时，SDK 与网关按后续轮首 delta 或合格的内容 done 识别具名回复；冲突终态不能
    结束在途请求，推断出的 ID 本身不授权中断、路由元数据或推进前驱。
    解码后 ≤32 字节按原值和长度保存，更长的保存完整 SHA-256，标记区分缺省、原值和摘要。
    回复早于 Write 返回时，`resolveRaced` 按写结果确认或回退：替换未终结的活动轮必须有已确认
    的第二次写；待定时原绑定的终态仍可被认领。可暂留一个独立后继轮，再多则等写结果或取消；
    不持锁等 I/O、不跨帧留用缓冲。
  - Codex 首轮沿用 `scheduler.QuotaSource(sel)`，后继仅在 create 发布前由 `NextQuotaRound` 复核
    本地额度资格。暂停时只报本地无号，不出票、不打断已派发轮或拦截控制帧。普通限流不重审既有连接。
    FIFO 的时间戳继续供风险计价；只有未消费票跨来源围栏时才记边界。耗尽事实在 `reportWSOutcome`
    按实际认领轮（含 `resolveRaced` 的保留/回退轮）报告；不借用合成 K，不占普通规则队列。
    `sdkbridge.InspectResponsesFailure` 仅检查失败声明；敏感的冲突、陈旧或待定帧不透传。确认耗尽
    后停止派发，只回一帧固定的 `rate_limit_error` 后关闭；不安全的声明不作额度证据或风险标记。
  - `completed` / `incomplete` 按本轮真实 usage 结算；`error` / `response.failed` / `response.rejected`
    一经确认即 `abortWSRound`，不等关闭。仅 Codex 车道在确认有接收轮后、提取 `response.error`
    前将完整的 `error` / `response.failed` 消息交 `sdkbridge.ResponsesInputRejection(nil, f)`。
    消息以 SDK 返回的一条完整 JSON 文本为准；`Recv` 不保留原始 opcode，`sdkbridge.Stream.Read`
    统一返回 `MessageText`，无法区分以二进制帧承载的同一 JSON。该分类不授予重放权限。
    命中按 `failureFromStatus` 归因 400，健康与日志只留固定码；照常原样转发，待定写仍等裁决，
    不采失败帧用量、不重发或重拨。其余沿用 `classifyPayloadFailure`：优先 SDK 码表，**仅原生 WS**
    允许顶层整数 `status` 400..599 兜底；超过 SSE 4 KiB 解析上限的 WS 错误声明只提取有界的
    code/type，不读 message 猜状态，不改 SSE。
    非 Codex 首轮无法定性的无状态码 `error` 仍由 `ws.legacy` 留待关闭判定。已归因的流内失败
    胜过后续关闭码，关闭时客户端仍收 1000；`response.cancelled` 是轮取消，不是中断回执。
    `reportWSOutcome` 对即时和留待关闭的错误声明统一处理：先在完整解码文案中替换回显 key，
    再替换 NUL，最后按 `domain.ErrMsgMaxLen` 截断，普通错误健康事件与错误日志同源。
  - `round.roll` 更新 `#rN` 轮号，清 usage、工具计数、TTFT、交付和结算状态。TTFT 取首个合格业务
    帧到达时刻，直接成功终态也在结算前记录。`round.settle` → `routeLog` 仍是唯一轮级记录路径：
    计价和配额均由 `logBillable` 与 usage 入队同判。零交付拒绝只记 `err_logs`；已交付失败按
    `commitStateFor` 同 ID 进两表，不重复计费。ACK 失败同样排空已确认的 create，不罚账号。
    已发新 create 无回复即断也独立记录，零交付客户端断开记 499、
    不罚账号。`reportWSOutcome` 对普通失败调用 `markDispatchHealth` 一次，连接收尾只完成一次
    派发观测，不重报失败或用 OK 覆盖；租约按连接释放，后续成功轮仍按正常策略处理。
  - **分配口径**：普通已开轮 delta 不做额外扫描、同步或分配。前轮已结算且新写已确认但缺 created
    的首 delta 需要区分旧 ID，单列匿名 / 具名基准，两者同样零分配。TTFT、派生 ID 与日志构造是
    每轮成本，不能混进逐帧口径。
- `ConversationWorker`：`worker.Loop` 驱动节拍（默认 50ms，可注入）调 `book.Flush`，Flush
  串行（`flushMu`）。节拍 Flush 用 `context.WithoutCancel`（SDK 每批自带 2s 预算；失败批
  不回队，取消即丢），循环只由 `Close` 停止、只在两次 Flush 之间检查退出（SIGTERM 后的
  排空窗口仍按节拍落盘）；`Close` 在停机预算内最后 Flush 一次，预算耗尽返回错误（不静默
  nil）；`FlushNow` 是测试屏障。`Stats()`
  扁平键：`conv_*` = `ConversationStats` 全部字段 + `conv_local_rejects`，`shape_*` =
  `ShapeStatsSnapshot()` 全部字段，`ws_fallback_*` = `WSFallbackStatsSnapshot()` 全部字段，`cap_*` = 端点能力边界拒绝；改字段须同步 `openapi.yaml` `WorkerStatus.stats` 注释与
  `web/src/locales/{en,zh}.ts` 的 `ops.stats.*`（`TestConversationWorkerStatsKeys` 对齐 SDK 字段）。
- **下游业务交付不是上游提交证据**。失败行 `not_sent` = 未交付业务内容，`upstream_responded` =
  已有响应但未交付业务内容（包括只写了心跳）。两者均不可计费，不能证明上游未收到或客户端错误未写出。
  错误通知、心跳和关闭帧不算业务帧。`commitStateFor` 按实际下行写入判定，不读观察器的类型层占位；
  `null` 和已退役历史值按未知处理，不回填。入口取消在开流前或原生 WS 拨号/首帧的零状态分支记
  499/abort；REST 已开流后走 `streamExitClientCancel` 仍记 200/abort，即使零交付。均不罚号、不重发。
- **HTTP 流失败诊断不是裁决输入**。`stream_observation.go` 仅取本跳事实：关闭前按已消费的 `ReadErr`
  确认读来源，终态看原始源完整帧，补写前按原判定点冻结入口、流预算及 `OutputState`（前导不计业务字节）。
  `handled=false` 走冷 `dispatchHandoff.observation`，随最后真实派发覆盖，不随已提交的 wire 跨跳；仅原判定
  `clientDisconnected` 可补入口信号，开流前字节和终态未知。`rejectRetry`、成功和入站 WS 不挂 HTTP 诊断。
  `recordStreamAbort` 的 `stream interrupted` WARN 只带请求 ID 和白名单信号；直接取消不打此 WARN。
- **私有诊断与公开错误分开**。保留 `callErr` 因果链，不能把它的错误文本或 `lastErrMsg` 当公开兜底。
  规则出口优先用自定义文案；否则按协议使用原状态非零、非账号级终止的真实拒绝或明确的公开协议拒绝。
  无可公开内容时零状态用 `Upstream request failed`，非零用 `upstream rejected request`。
  无匹配或调度视图缺失用 502/`upstream rejected request`。已提交的合成错误帧不从判死错误提取原文或输入码。
  获准透传的 HTTP 拒绝原体、非敏感原生 WS 帧及正常映射的业务终态不改写。
  管理日志、逐跳与管理账号保留脱敏诊断；个人错误日志只给公开文案，供应商面隐藏 `LastError`。
- Codex WS 面不喂任何客户端头（握手头只来自 SDK）。**Codex 后端面**不转发客户端会话类头与体中的对话标识、`client_metadata` 原值
  （`TestCodexClientIdentityNeverEgress`）；与平台面显式 body key 的区别见 `TestChatCacheExplicitWire`。
- **request_patch 接线顺序与零成本**（custom 模板出站修饰，spec `custom-request-patch`）：头装饰器在 aiclient 全部网关默认头之后执行，`bodyPatch` 严格在既有 body 变换（setModel / stripTier / 协议转换 / stripImageTools）之后、真正出网之前；WS 握手装饰在 Authorization / Responses-Websockets 之后，静态车道首帧只经 `relayWS` 写出、`clientFrameHook` 只 patch 客户端 `response.create` 帧（cancel 等控制帧字节不变）。头两层判据与 body 执行核心是 `internal/domain/request_patch_headers.go` 的五函数（HTTP/probe 共用 `RequestPatchHeaderDecorator`），本包只留 Selection 投影——**禁止把构造/判据复制回 proxy**。无配置 helper 一律返回 nil/原切片（零闭包、零解析、零分配）；failover 每 attempt 重算（`{api_key}` 换号换值）。**分配口径**：生产路径（闭包交给 aiclient，必然逃逸）有配置 **48 B/1 alloc**、无配置 0，`TestRequestPatchForcedEscapeOneAlloc` 硬断言；`BenchmarkRequestPatchConfiguredHeader` 的 112 B/5 比 BASE +1 alloc 是「闭包构造搬进 domain 跨包函数」的内联边界 artifact，**不作为回归口径**。**日志纪律**：成功零 patch 日志；body sjson 残余失败固定文案限频 WARN 只有一份实现——`emitBodyPatchWarn`（文案 + `template_id`/`format` 两字段，绝不打印 path/value/body）+ `bodyPatchWarnGate`（键 `template_id+format`，1min）+ 导出的 `PatchWarnFunc(log)`；HTTP/WS 走 `warnBodyPatchFailure`，probe 由组合根 `Options.PatchWarn = proxy.PatchWarnFunc(log)` 注入**同一张表**（三面不各自刷屏）；上游回显的本跳静态 key 由 `redactPatchKey` 在**首次使用或截断前**精确替换为 `[redacted]`，覆盖连接 WARN、规则与健康输入、逐跳和最终诊断，以及网关重建的 SSE/WS 错误文案。`redactStreamPayload` 仅命中时复制错误，不改原帧、状态或归因码。出站调用点由 `egress_call_sites_gate_test.go`（aiclient 方法枚举，扫描 proxy+probe：13 出站 + 6 rawJSON + probe 6、nil 白名单空集；gemini 作为上游的两个传输 case 复用 `Factory.RawPost` 的 authHeader 参数面，方法集合不变；gemini 原生直通**加两个接线点**——流式裸 `RawPost`（12 → 13）与唯一非流出栈 `p.rawJSON`（4 → 5）；gemini `:countTokens` 再给 `p.rawJSON` 加一个接线点（5 → 6），方法集合仍不变）与 `relayws_call_sites_gate_test.go`（生产 3 处）机械钉住，新增/删除调用点必须同步。
- **分组级 service_tier 强制覆盖**（`KeyMeta.ServiceTierForce`，spec `group-service-tier-force`）：三处唯一实现——决议 `resolveForcedTier`/`canReachResponses`（`service_tier_force.go`，REST/WS 共用；热路径 nil matcher 一次判空零分配）、注入原语 `forceServiceTier`（`billing.go`，sjson 单字段 splice、重复键只改首现）、WS 首帧唯一预处理点 `prepareWSFirstFrame`（`ws_relay.go`，先模型改写 → stripTier → 强制档位；三车道调用点由 `prepare_ws_first_frame_call_sites_gate_test.go` AST 门禁钉住 codex=false/BPS=true/typed=true）——**禁止在 caller/converted/codex 复制判定或自拼首帧**。REST 决议在路由定稿后（`handleFormat` 选号/转换回退之后、续接解析之前：`route.format == responses` 才注入 `route.body`，延迟 policy 在最终非 responses 时按 `{passthrough,strip,reject}` 落地）；命中优先于全局 `service_tier_policy_*`，计费 `BillingTier` 与 wire 同源；billing 关闭也注入（注入与计费解耦）。改接线必须同步 `reqMeta`/`attemptState` 字段、门禁与 `datapath_contract_gate_test.go` 锚点。
- **通用上游拒绝观测**（spec `siwc-platform-input-normalization` §3.2.2 / V7，`upstream_reject_observe.go`）：
  `pipeline.go` 的 `failoverLoopWithPlan` 是唯一落点。只观测 **4xx 上游拒绝**（含 429），
  必须有请求体（原生入站 WS 传 `body == nil`，不采样），不按 format / 凭据类型分支。
  - **`handled=false`**：仍须有非空 `respBody`。在上游耗时采样之后、`classifyFailoverAttempt`
    之前观测，既不污染 `attempt_logs.latency_ms`，也不采本地分类生成的响应体。
  - **`handled=true`**：仅 `streamFailure.handled` 在收尾后用 `code + callErr` 回传直接的
    `*sserelay.PayloadError` 或 `sdkbridge.ResponsesReadPayload` 证明的当次 WS 读错（含惰性
    HTTP 回退），`respBody=nil`。不从历史错误链、通用信封、判死或图片生成错误推断。
    只读本跳标量和值，观测后立即返回；不再分类、派发、写出、记账或释放。其它终态直接返回。
  - **`format` 取骨架形参**，`route_format` 归一（`st.routeFormat` 为空回落 `format`）：
    `routeFormat` 只在转换路由有真值，其余三条车道恒空且没有协议转换能力 ⇒ 归一后
    「`route_format != format` ⟺ 协议转换」成立。指纹取自落点的 `body`，即**协议转换后、
    SDK 整形前**的出网前体：平台面归一化（N1–N7，判据唯一在 SDK `platformBody`）在
    观测点之后执行；其中**删除类**只会让被删类型留在指纹里（包装/映射类会新增结构，
    不改变该结论），这正是观测意图（要答「哪种请求形状被拒」，
    不是「平台最后放行了什么」）。
  - **实现顺序固定**：①触发判据 ②取 `up_code`（普通 HTTP 走 `strip_scan.go` 原语，
    `PayloadError` 直接取 `Code`，SDK 守卫/聚合/WS 复用当次选定的原始对象及原码，
    不从投影后的信封反推 `param`；非输入的已提交 WS 读错仍以当次直接标记为准）
    ③查限频门 ④门放行后才取其余诊断、建直方图与 `logx.*` 字段 ⑤`Warn`。仅在 `upstreamRejectFingerprint`
    内同步只读借用请求体，避免 `gjson.ParseBytes` 整体复制。三个返回字段均持有独立字节：
    单个合法顶层键须 `strings.Clone`（`Join` 会返回原串），多键和直方图已在拼接时复制。
  - **限频键 `(template_id, format, up_code)` 1/min，包级 `sync.Map`**（照
    `bodyPatchWarnGate` 先例）；`up_code` 入键前**复制并截断 ≤64**（不得持有 `respBody`
    子串）。**该表无逐出**（同 `bodyPatchWarnGate`）：基数由「上游码集 ×
    (template, format) 组合」约束——`up_code` 只可能来自上游拒绝体，不是客户端任意
    输入；要改「无界表」这个结论必须先给出逐出策略与基数上界。固定文案
    `upstreamRejectWarnMessage` 与 15 个字段（`request_id`/`format`/
    `route_format`/`account_id`/`template_id`/`quality_lane`/`up_status`/`up_code`/
    `up_type`/`up_param`/`up_message`/`req_top_keys`/`req_type_hist`/`req_key_hist`/
    `req_shape_trunc`）是日志面契约（测试字面量断言 + 精确键集）。
  - **只写 WARN，不产状态/kind、不冷却账号、不构成第二张码表**（`internal/proxy/AGENTS.md`
    的「码表只有一份」不变量）；客户端响应字节与计费不受影响。
  - **指纹有界**：顶层键 ≤16、type 值直方图 distinct ≤12、键名直方图 distinct ≤16
    （余归 `other`）、遍历深度 ≤6（type）/≤3（成员名）、节点 ≤20000；**任一上限命中
    ⇒ `req_shape_trunc=true`**（有界截断必须显式回传）。深度上限对**对象成员与数组
    元素两条路径同判**：两者都在「落在上限处」停止下探，且**只有值仍是容器**
    （对象/数组，里面有不可观测的成员名与 `type` 值）才置 `trunc`——标量叶在深度
    上限处没有可观测内容，不虚报截断（`{"a":[[[[[1]]]]]}` 与
    `{"a":{"b":{"c":{"d":{"e":{"f":1}}}}}}` 都不置）；数组分支不得无界递归。
    `metadata`/`client_metadata`/
    `turn_metadata`（`*metadata` 后缀）、`*.properties`/`*.schema`/`*.json_schema`/
    `*.arguments`/`*.headers` 和**非根 `input`** 的整棵子树不下探——不占节点/深度预算、不置
    `trunc`、容器名不进 `req_key_hist`；顶层键名面 `req_top_keys` 仍按顶层键集合
    输出（含 `metadata` 等容器名）。Messages 的 `tool_use.input` 是工具实参，不采其中的
    `type`，也不挤掉相邻类型；Responses 根 `input` 下的内容和工具结果类型仍可见。
    **脱敏覆盖范围 = 四个上游自由文本字段**
    （`up_message`/`up_code`/`up_type`/`up_param`）：四者都是上游可控文本，进
    `logx` 前一律过 `redactPatchKey(…, upstreamKey)`（上游回显的账号 key 不得进进程
    日志，见 `AGENTS.md` 反模式 #12；空 key 零分配快路径，脱敏只在限频门放行后
    执行）。只有普通 HTTP 的 `up_message` 五源兜底到 `respBody`；流内来源不回落整帧，
    `PayloadError` 沿用 relay 逐字段回退且无 param，WS 只取同层字符串，惰性 HTTP 回退仅认
    `error.*`。文案去控制字符后 **rune 安全截断 200**；`up_code`/`up_type`/`up_param`
    三个短标量各 **≤64 rune**。四个字段一律
    **先脱敏、后截断**（`truncateRunes(redactPatchKey(<未截断原值>), <上限>)`）：顺序
    反过来时，key 恰好跨字段上限的文本截断后只剩 key 的**前缀**，`redactPatchKey` 的
    精确子串替换命中不了 ⇒ key 前缀原样落盘（三条回归用例：164 rune 的 key 整值当
    `error.code`/`error.param`、24 rune 的 key 落在 `error.param` 第 41 字符处、
    `up_message` 的 200 rune 边界）。
    **`up_code` 的限频门键用「截断后、未脱敏」的原值**：脱敏是日志面动作，不改变键的
    基数/语义（把脱敏值入键会让「不同账号 key 被回显成不同 code」塌成同一个键而少报）；
    键本身必须 ≤64 rune 且不持有 `respBody` 子串。
  - **helper 只接标量和只读入参**（`reqID/format/routeFormat/accountID/templateID/upstreamKey/
    lane/code/body/respBody/cause`），**不得**出现 `*api.Selection` 形参（`upstreamKey`
    由调用点用 `upstreamKeyOf(sel)` 读好再传，供四个自由文本字段脱敏）；新增该文件必须同提交把
    `datapath_contract_gate_test.go` 的 `datapathScanFiles` **62 → 63**（其余三个锚点
    不变）。原生 WS 入站车道**零观测输出**（不包括 HTTP→WS），靠 HTTP 车道与
    `err_logs` 覆盖；该判据由 `...Lanes` 的 WS 子用例**真派发**后钉住（拨号 → 写一帧
    合法 `response.create` → 读到上游 4xx 错误帧 → 断言零观测行）——只拨号不写首帧
    时一次 attempt 都没发生，用例会恒绿。
  - 门禁：`TestUpstreamRejectObserveLogContract` / `...GateKeyed` / `...MessageSources` /
    `...RedactsUpstreamKey`（`error.message` 回显、`respBody` 原文兜底、`error.code`
    回显、`error.param` 回显四条来源都必须只剩 `[redacted]`，`error.type` 另有一格；
    整份日志文件面不得出现原 key；另钉「限频门键是未脱敏原码」——两个不同账号 key
    被回显时是两条 WARN，误把脱敏值入键就塌成一条）/ `...UpstreamFieldBounds`
    （`up_type`/`up_param` 的 5000 字节输入截断到 64 rune + 多字节 rune 安全）/
    `...RedactBeforeTruncate`（顺序缺陷 F-A 的回归：164 rune 的 key 整值当
    `error.code`/`error.param` ⇒ 字段恰为 `[redacted]`；24 rune 的 key 落在
    `error.param` 第 41 字符处、key 跨 `up_message` 的 200 rune 边界 ⇒ 字段不含 key 的
    任一 ≥4 rune 前缀、也不含完整 key；把 `up_code` 改回「先截断后脱敏」即红）/
    `...FingerprintBounds`
    （distinct 上限、两条深度路径同判（容器在深度上限处才置 `trunc`，标量叶不置）、
    节点上限、metadata 体量、
    嵌套 `properties`、`client_metadata`/`turn_metadata` 成员名）/ `...TriggerPredicate` /
    `...Lanes`（四车道 + 两个 siwc 形状 + WS 零输出；车道 ① 另钉落点回归：零
    `usage_logs` 行 + 恰一条带 latency 的 `attempt_logs`，响应体按**整串相等**断言、
    latency 用上游 20ms 延时后断言 `>= 10`；车道 ①′ 用真实夹具账号 key
    `sk-upstream` 被上游 4xx 回显，断言日志只剩 `[redacted]` 且整份文件不含原 key
    ⇒ 钉住 `pipeline.go` 传对了 `upstreamKeyOf(sel)`）。
- 测试：只用 require；禁 `t.Parallel`、禁 `time.Sleep`（用屏障或可确定观测，例如未 Start
  的 `ContBindWorker` 的 `Queued()`、会话簿存储替身的 SaveTurns channel）。
- **宿主工具调用计数（spec `hosted-tool-call-billing`，v7）**：`usage_logs.call_count =
  图片张数 + web_search/file_search/web_fetch 调用数`（`ImageCalls + ToolCalls.Total()`），
  单价列存生效均价。提取与接线的不变量：
  - **计数与图片门解耦**：`respImageDetectOn(sel)` 只开关图片（`StripImageTools`），
    工具计数恒开（`TestToolCountsNotGatedByStripImageTools`）。`strip_scan.go` 的
    `scanTools` 语义不动，工具检测必须**按 `"type"` 键锚定**扫描（不能全文搜
    `web_search`——工具参数/引文里出现该词即虚高，`TestToolCountsExtractedWithoutImageSubstring`）。
  - **流式优先级**：`respStreamCounts` 里 done 帧累加、**终态帧取代**（仅当
    `response.output` 定位成功）。HTTP 的 `onFrame` 只从 `respFrameCompleted` 调 `observeTerminal`
    （多次取最后一次），incomplete 保留 done 累加值；末帧无空行（`ev.Raw`）不计 calls（token 照计）。
    WS 的 `round.observeWSTerminal` 对本轮首个 **completed 或 incomplete** 直接将已定位的 output
    交给共用的 `observeTerminalOutput`。`round.roll` 调 `reset()` 只清轮级计数、**保留 `imgOn`**；
    `usageSnapshot()` 只为 `AttemptUsage` 提供图片口径（不扩义），`buildRoundLog` 才把
    `tools` 合并进落库行。
  - **每个 `usageTuple` 字面量必须同时带 `calls:` 与 `tools:`**——**16 个**构造点
    由 `usage_tuple_gate_test.go` 的 AST 门禁钉死（新增构造点要同步
    `usageTupleLiteralCount` 与白名单；gemini 原生直通使 `caller_gemini.go`（2）与
    chat/gemini 共用记录体所在的 `caller_chat_outcome.go`（1）一并纳入 ⇒ 13 → 16）。
  - 提取函数与帧入口必须 `AllocsPerRun==0`（`TestOutputCountsZeroAllocs` /
    `TestStreamCountsOnFrameZeroAlloc` / `TestClassifyResponsesFrameZeroAlloc`；
    `BenchmarkRespOutputCounts` / `BenchmarkClassifyResponsesFrame` 是验收基准）。
  - **一帧只分类一次**：HTTP 与原生 WS 共用 `responses_frame.go` 的 wire 前缀快路，回退路径不同。
    HTTP 三车道（`caller_responses` / `codex_responses_http` / `caller_converted`）经 `classifyResponsesSource`
    （无需取消判据时用 `classifyResponsesFrame`）取 `info`，快路未命中时由 `scanResponsesFrameType` 单遍定位裸 type 与错误声明。
    原生 WS 的 `classifyResponsesWSData` 经 `responsesDataType` 取裸 type（快路或 `scanKeyValue`），
    按需识别转义键和值、控制和拒绝等事件，不套 SSE 空行门；`.delta` 不查生命周期表。
    **禁止**按消费者重复扫描 type；旧谓词定义在 `responses_frame_test.go`，仅用于测试对照。
    空行门作用于计数与终态，**不**作用于 usage 的 `Completed`/`Incomplete`（截断末帧
    token 照计，#35；`response.incomplete` 的 usage 是那一轮唯一用量，漏取等于计 0——
    spec gemini-to-resp §6.3）。
    **终态有两条口径，别混**（spec `backlog-behavior-fixes` S2）：
    `Terminal` = 三终态（`respFrameKind.terminal()`：completed / failed / incomplete）
    供客户端收尾与「已到终态」判定；`usageTerminal()` = **completed | incomplete**，
    **不含 failed**。`response.failed` 即使带 `response.usage` 也不采信；WS 失败轮是否另有
    usage 行只取决于真实交付，不是失败帧里的 token。**`Terminal` 永远不能当用量门**。
    HTTP 三车道将 `info.Kind` 交给 `respStreamCounts.onFrame`，仅在 `info.usageTerminal()` 命中时
    用 `responsesCompletedUsage` 取值。`ws_rounds.go` 的 `round.observeWS` 用 `kind.usageTerminal()`
    → `round.observeWSTerminal`，复用 `wsLifecycle.scan` 原位填入的
    usage / output 视图，不再分类。新增消费点必须同批复核计费口径。
    **重复终态三面口径有意不同，别统一**：WS 轮只在**首个**终态结算，第二次终态
    落 `RoundInvalidDuplicate` → 不重复结算、投递**一条** Warn、之后静默（`round.go`
    `observeWSTerminal`）；REST 原生透传**后到覆盖**（每帧命中就覆写 `it/ot/cr/cc`，
    最后一次赢，无守卫）；codex HTTP **取首个**（`usageTaken` 置位后不再读）。
    三条车道的账目点不同（轮终态 / 字节流 / 会话），统一任一口径都会造出第二份判据。
    裸 data 分类与用量对照函数分别定义在 `responses_frame_test.go` 和 `usage_extract_test.go`，
    生产复用已有的 `info` 或 `kind`。
    **边界：两套词汇、两个用途，都不许改成对方**——`responses_frame.go` 是**逐帧字节
    分类器**（零分配热路径，吃 data 字节 + event 名，服务计数/长度桶/`Content`/终态）；
    `protoconv.RespSourceTerminal` 是**源事件语义投影**（服务转换，吃 SSE event 名 + 源
    适配器解码后的语义，输出四态）。依赖方向仍是 proxy → protoconv，转换侧不 import
    帧分类器。跨包一致性（转换器的 `RespSourceTerminal` 与本节三个读者）由
    `resp_source_terminal_parity_test.go` 的真值表钉住——防词汇再次漂移（incomplete
    漏了一整个切片就是漂移的代价）。
    **边界：畸形帧（`event:` 名 ≠ `data.type`）两侧本就不同值，不作一致性断言**
    （B 裁 B-Minor-3）：分类器在空行门前对 `Completed/Incomplete/Terminal` **分别取并集**
    （`data.type` 或 event 名，任一命中即真）；
    `RespSourceTerminal` **只看事件名**（SSE 语义的源事件投影，一帧一个终态）。
    于是 `event: response.incomplete` + `data: {"type":"response.completed"}` 在
    分类器里 `Completed` 与 `Incomplete` **同真**（`Kind` = completed），在投影里
    只有一个答案；
    parity 用例因此**只喂规范帧**（event 名 == data.type）。要新增终态值仍必须两处
    同批改——**别为了让畸形帧同值而改任一侧**。
    每帧 id 去重只用栈上数组（`[16][]byte`），**禁止跨帧保留帧字节**。
  - **oracle 与性能门禁的独立性**（A-M4 / A-M1）：`responses_frame_test.go` 的
    `baseKindOf` / `baseItemDone` 用**测试文件自带的字面量**（`oracle*` 变量），
    **禁止**引用生产的 `*TypeBytes` 常量——否则生产常量一改 oracle 静默跟随，
    逐项等价断言退化成同义反复。`responses_frame_perf_gate_test.go` 的
    `baseMirrorFrameInfo` 逐字镜像 BASE（`5b235fe`：自带字面量 + wire 快路 +
    5 个长度桶 + **无条件**空行门），判据取 `min(referenceFrameInfo, baseMirrorFrameInfo)`：
    `referenceFrameInfo` 没有 wire 快路（~31–32 ns/op），只拿它当基线等于把门禁从
    「优化 ≤ BASE（~8–10 ns/op）」放宽成「≤ 3.7×BASE」，对回归没有鉴别力。
    ns/op 用 `float64(T.Nanoseconds())/float64(N)` 的**亚纳秒口径**（`benchNsPerOp`）：
    整数 `NsPerOp()` 有 1 ns 量化台阶，以 8.6 ns 为基准有效检出下限约 +16%
    （9.0–9.99 整段是盲区），改浮点后判据能看见 0.01 ns 级变化。
  - **`Content` 只描述源帧是否承载内容，不证明下游交付**。直连真实业务交付要看
    `Output.State().Delivery == sserelay.DeliveryBusiness`。`Content` 在**空行门之前**由**源 kind** 算一次：
    `kind == respFrameOther || kind == respFrameItemDone`。判据与例外：
    - **为真**：携带真实内容的帧——普通 delta / reasoning_text.delta /
      function_call_arguments.delta / `output_item.done` / `content_part.done` /
      `output_text.done`（`content_part.done`/`output_text.done` 落 `respFrameOther`；
      `output_item.done` 落 `respFrameItemDone`——两者都算内容），以及**未知字符串 type**；
    - **为假**：协议帧（`respFrameProtocol`，见下）、结构帧（`respFrameLifecycle` = `in_progress` / `queued` / `metadata` /
      `output_item.added` / `content_part.added`；只报进度、不携带内容）、终态帧
      （created / completed / failed / incomplete）、以及 `respFrameUnparsed`
      （无 type / 非字符串 type / 无闭引号 / 非 JSON（含 `[DONE]`）——**没解析出 type**
      与「未知 type」是两件事，前者不算内容、后者算内容）；
    - **fail-safe 方向（I7）**：未知的字符串 type 默认「算内容」⇒ 截断时归连接级、
      不冷却账号。代价是偶尔少一次冷却，不可接受的是错罚健康账号。
    - `respFrameProtocol` **只认** `codex.response.metadata` 和 `responsesapi.websocket_timing`（HTTP 裸 type，原生 WS 解码）。
      HTTP 空行门只改 `Kind`/`Terminal`，`Content` 与 `Protocol` 均由门前源 kind 派生。协议帧不触发 TTFT，
      不单独释放直连暂存；`response.created`、`response.metadata` 仍计时。转换照常映射、不暂存。
      原生 WS 先按原未知帧路径检查载荷错误及 SDK 拒绝；无错误才按非业务帧走既有 ACK 和透传，
      不认领 create、不计时。协议帧不证明未发送，也不授权重放或输入更正。
    - 静态/BPS 和 Codex 两个直连 `ProcessFrame` 都把 `Content` 交给 `responsesOpening.action`
      选择释放；`normalizeResponseRead` 按下游实际接受的业务字节判截断有无内容。
      `stream_failure.go` 的 `classifyTruncation(content)` 是归因表：有内容 ⇒ `ErrNetwork`/Kind 0
      不投递健康；零内容（包括仅公开进度）⇒ `Err5xx`/`Kind5xx` 10min。交回循环的 0 码
      截断经 `zeroStatusFailureClass` 仍是 `Kind5xx`，flow 的 outcome 仍是 `network`。
  - **`*streamTruncated` 是截断的唯一形态**。直连流在 relay 返回、SDK 证据冻结后由
    `normalizeResponseRead` 处理未通过终态的干净 EOF 和上游 WS 提前关闭。`truncationCause`
    是唯一关闭码提取点，只返回截断错误和可延后写出的 `truncationDiagnostic`；等上游关闭、
    归属确定后才由 `debug` 写日志。`classifyStreamFailure` 与 `zeroStatusFailureClass` 只认
    `*streamTruncated{content, code}`。未由车道包装的 SDK 关闭仍在归因入口由
    `normalizeTruncation` 保守兜底（`content = true`，不误罚账号）；先判 SDK 空闲超时和网关
    预算，以免丢失原始错误链。转换车道不必自行包装。
  - **关闭码只作事实**（同 spec §3 D3）：`sdkbridge.WSCloseBeforeTerminalSource` 同次取
    `(code, reason)` 和直接来源位；历史链只保留原归因，不触发复核。
    `closeWord(code)` 产唯一的码词（`ws close 1011` / `无关闭码`），
    `streamTruncated.Error()` 是**唯一**外壳组装点。`reason` 只落进程日志
    （`upstream ws closed before terminal` + `ws_close_code`/`ws_close_reason`），
    **永不**进 error/health message——否则 `error_message_contains: "overload"` 的
    `seed-5xx-503-overload`（p16，5xx 侧全透不惩罚，免 10m）与
    `seed-network-overload`（p17，network 侧 502/归一不惩罚，免 5s）都会把上游文案当
    策略输入、冷却静默消失。要按码加重惩罚请在控制台加规则。
    `streamTruncated.content/code` 字段名不可改：`statusOf` 有按字段名 `StatusCode`
    的反射兜底，改成 StatusCode 会让关闭码被当成 HTTP 状态。
  - **in-band 错误码 ⇒ 码表状态（两族：输入内容族 4xx / 配额族 429）**（spec
    `inband-input-error-kind` + `siwc-quota-error-semantics`）：上游在流内投递的载荷带
    **已知码**时，状态一律取自 SDK 码表，两族的结论不同——**输入内容族**（13 码，含订阅能力拒绝和
    6 个音频输入码，如 `invalid_audio_format`）⇒ 4xx/400，同一请求换任何账号都会同样失败，故不换号、
    不冷却；**配额/限流族**（8 码）⇒ 429。普通限流和非 Codex 同码只走普通规则；`seed-429`
    在没有真实 `ResetAt` 时兜底 30s，显式规则时长、绝对窗口及 `ExtendCooldown` 不变。
    只有 Codex Responses 的 SDK 确认耗尽才走独立的 `reportQuota`。首档 10min，后续按周期复核；
    未提交回 429，已提交只补安全失败，不写上游原文，不推算 `Retry-After`，不因耗尽同号重放。
    三条硬约束：
    ① **码表只有一份**，在 SDK 的 `codexsdk.UpstreamStatusForCode`；网关唯一入口是
    `sdkbridge.UpstreamStatusFrom`（仅查码时传空 `typ`）。本包**不** import SDK
    （`internal/sdkbridge/boundary_gate_test.go` 守门），**也禁止**复制码集或写第二套 switch。
    ② `sserelay.PayloadError` 带 `Code`（内层 `error.code` 优先，缺失回退顶层
    `code`）与 `Type`（`error.type`）；归类入口是 `sdkbridge.UpstreamStatusFrom(code, typ)`
    ——`code` 查两张既有表，`typ` **只查耗尽族**（`usage_limit_reached` 的实证承载就是
    `error.type`，`error.code` 为空；把 `typ` 扩成全码表会把 `rate_limit_error` 之类
    静默升格成 429）。`PayloadError.RawJSON()` 仍只含 type/message，不带 code。只有直连
    Responses 流式 HTTP 的客户端重建面可展示输入族码（见下）；归因仍用原码，诊断先脱敏再截断。
    ③ 归因与出口共用同一判据：**SSE** 的 `classifyStreamFailure` 序 1 向 `classifyPayloadFailure`
    传入状态 0（原生 WS 才传顶层状态）。命中 SDK 码表 ⇒ `failureFromStatus(码表状态)`；未命中
    ⇒ SSE 维持 `{0,5xx,5xx}`，**绝不回落 `statusOf`**。序 2–5 也走
    `failureFromStatus`（状态→档的唯一映射，别新增第二套 switch）；8 处未提交出口
    （`caller_anthropic` / `caller_chat` / `caller_converted` / `caller_gemini` /
    `caller_images` / `caller_images_stream` / `caller_responses` /
    `codex_responses_http`）一律 `upstreamStatusOf(err)`（码表状态，否则 `statusOf`；
    `caller_images_stream` 外层仍经 `streamUpstreamStatus` 归一，状态来源同为
    `upstreamStatusOf`），
    **普通错误 body 口径**（不含明确耗尽或不安全声明）：两条 Responses 流式车道（`caller_responses` 与
    `codex_responses_http`）的未提交出口都透传 `PayloadError.RawJSON`
    （`upstreamBody(err)`；原生车道 `routeUncommitted` 与 Codex 同契约）给规则与日志；
    其余 6 处未提交出口仍是既有信封/既有 body。`classifyFailoverAttempt` 的私有诊断在
    普通 4xx 有体时取原体，429/5xx 优先取上游 message，取不到则用原体；空体时用 `callErr`
    保留原因（含原生 Codex WS 握手拒绝），经 `diagnosticText` 脱敏截断，不作公开兜底。
    **SDK 事件输入拒绝在进入规则和记录前投影**（`codexResponsesError`）：实际 400 且
    `sdkbridge.UpstreamStatusFrom(code, "")` 确认输入族。调用期经 `ResponsesCallEvent`
    只取直接事件（首帧守卫沿用已选码、聚合器只取选中对象、WS 取同层字段），读期只认
    `MarkWSReadError` 证明的当次 WS 帧，不查历史链。非流式、直连与转换的未提交分支
    只把 `error.{type:invalid_request_error,code:小写原码,message:同层有界文案}` 交给
    规则、健康、`err_logs`、`attempt_logs` 与各协议写出；附加字段不再可匹配。
    自定义文案仍优先，仅改状态也不恢复原帧。非输入（含 429）不改处置与记录体。
    直连 Responses 流的 `responsesInputError` 复用投影；`PayloadError` 仍仅在写出时重建。
    未提交与前跳已提交的 sink 要求规则输出 400 且无自定义文案；当跳已提交直接用 `f.Status`，
    不二次分类。已提交只写 `event: error` 与唯一 `response.failed`，两帧同码同文案，记账用文案。
    `MarkWSReadError` 和 `ResponsesReadAdvice` 都通过 SDK 的 `ResponsesWSBody` 识别本次
    WS 读体与首 text 前 1009 回退。原生 HTTP 读体上的同名方法无法证明来源。
    除下述目标拒绝外，标准 HTTP 400 未提交原样透传；当跳心跳或前跳已提交时只取
    `error.code` 和同层 `error.message`，不从 `type` 猜来源；合成文案在截断前脱敏，
    静态 `PayloadError` 复用 relay 出口已脱敏的文案。判死及其他读错不投影，
    不含受保护失败的 `response.failed` 仍按原终态处理。
    转换、其他协议、其他错误仍用各自既有形状。见 `TestResponsesInputError*`。
    用例锚：`inband_input_code_test.go` 的 `TestInbandInputCodeNoFailover`（A10 已知码
    ⇒ 1 次尝试/4xx|400/不冷却/400+上游 message；A11 无码子用例 ⇒ 仍 5xx 且仍换号）、
    `TestInbandInputCodeCommittedPath`（**已提交面 = 线上唯一观测形态**：spec §3 的 13 条
    `err_logs` 全部 `commit_state=sent_ambiguous`——已提交 + 已知码 ⇒ `err_logs 4xx|400`、
    `commit_state=sent_ambiguous` 可计费、不冷却；无 code 对照 ⇒ `5xx|0` + 仍冷却）、
    `stream_failure_test.go` 的 `TestClassifyPayloadFailure` / `TestUpstreamStatusOf`、
    **`TestStreamFailureQuotaCode`**（遍历 `sdkbridge.QuotaCodes()`：每码 ⇒
    `rule.Kind429`+429）与 **`TestStreamFailureUncommittedQuotaStatus`**（未提交出口：真
    Proxy + 首帧配额错误 ⇒ 客户端 **429**（BASE 是 502）且换号照旧）、
    **`TestStreamFailureExhaustionFace`**（`typ` 承载的耗尽码 ⇒ 安全 429，不虚构等待提示）、
    **`TestSIWCFirstFrameGuardQuota`** / **`TestSIWCFirstFrameGuardWiring`**（首帧守卫和 relay
    对明确耗尽的 `error` 与 `response.failed` 同判；普通限流仍保留原协议行为）、
    `TestCodexQuotaNativeWS` / `TestQuotaWS*` / `TestOrdinaryQuotaIsolation`、
    `pkg/sserelay/payload_test.go` 的 `TestPayloadCode`。
    **非目标**（配额族进表后**收窄**为下列这些）：
    过载族（`overloaded_error` / `server_is_overloaded` / `service_unavailable_error`
    ——端点故障，不是账号限流）、`usage_not_included`（它是**声明面**的独立类
    `DeclNotIncluded` ⇒ `upstream plan does not include this model`，不是配额码）、
    `model_not_found`、workspace 类仍走 5xx/429 现状（依据与例外清单见
    `internal/domain/usage_face_gate_test.go`）；
    probe 面的两张码集（`domain.declRequestCodes` / `probe.probeErrorCodes`）回答的是
    「端点可用性/可回显白名单」，与本码表**不合并、不互相引用**（具体配额码**不进**
    probe `detail`：`probeErrorCodes` 是回显白名单，不是归类表）。
  - **Codex Responses REST 输入拒绝**（含转换和 WS 出站）：此车道在 `ProcessFrame` 用 `classifyResponsesSource` 分类一次，拒绝拦截和映射后采样复用标量。完整 `error` / `response.failed` 候选（含只有事件名或转义选择器）才交 `sdkbridge.ResponsesStreamRejection`；未命中和缺空行沿用原语义。命中时在消费、映射、释放暂存前停止，只用固定码和安全文案。SDK 已消费的错误由 `sdkbridge.ResponsesCallRejection` 投影；真实 POST（含回退）精确命中目标拒绝时，在通用观测、规则和日志之前同样抹去原文，即使不可更正也不例外。未提交交原 4xx 规则及写出，心跳后只补一组协议错误，已有业务交付按原失败口径结算。Messages 由 mapper 关闭未闭合的块，Gemini 数组由错误写出器闭合；不调用成功收尾。早先接受的终态优先。拒绝帧不采 usage / 工具、不推进身份、不授权重发；SDK 已接受的 turn-state 不回滚。
  - **Responses 直连流：信封、前导、业务和终态刷新是四个不同事实。** 静态/BPS
    （`caller_responses.go`）和 Codex 直连（`codex_responses_http.go`）共用 `responsesOpening.action`、
    `RelayWithResult` 和 `routeResponsesExit`。转换、非流式和客户端 WS 不走直连开场策略。
    - **判定顺序**：`ProcessFrame` 拦截拒绝与错误后映射并采样原帧（包括丢弃帧），复用同一份
      `responsesFrameInfo` 决定动作；仅 `responses_prelude.go` 审查结构、错误、工作字段与 ID。
      `Drop`、空映射、终态前的 `[DONE]`、缺空行残段不写也不占槽；前导期间纯注释只送心跳。
      可展示进度用 `Hold`，不可提前展示的用 `Defer`，后继不得越过它。真实内容用 `Write`
      顺序释放暂存；未知字符串 type 仍算内容。回调内借用原字节，暂存必须复制。
    - **唯一提前配对入口** `eligibleResponsesOpening`：`codexDirectStreamPlan` 的 `holdPrelude`、
      本跳 `delivery.scope != nil`（与 quality 开关无关）、`UpstreamFace()==FaceSIWCPlatform` 和
      读到候选后 `sdkbridge.ManagedWSBody(resp.Body)` 全部成立。读前的同名检查只决定连续写保护和是否跟踪后端容量前缀，不授权提前展示或重试。
      不按 mapper、头、模板或预热推断；实际 POST、后端握手 426 回退、写前尺寸回退和首读 1009
      回退都不提前。`codexStreamSample.canOpen` 只用一次：首个非注释事件即消费，不能重启。
    - **配对**：允许若干无响应 ID 的 `codex.response.metadata` / `responsesapi.websocket_timing`，
      随后为连续的 `response.created`、`response.in_progress`，各有相同的非空解码 ID
      （`response.id` / `response_id`，双写必须相容）。每帧须可展示且显式事件名与 `data.type`
      一致，配对不能是 queued。错序、间插、重复、缺名、丢帧或失配均放弃配对，不改变业务规则。
      只在包含触发帧仍未越界时 `Publish`：同步原序写前缀和双帧，一次显式 flush；后续合法进度
      可合并，最迟于下一次阻塞读前排出。带冲突 ID 的后继必须等业务。公开不改变模型出字时间。
    - **容量**按映射后总计 64 帧、256 KiB，等于可用。可展示前导越界也按序公开但不绑定配对 ID；
      含待决片段则丢未发部分、按本地容量失败终止，禁重派、不罚账号。仅 relay 亲自产生的
      `PreludeLimit` 可证明容量；writer/reader 的同名错误无此权限。槽总容量 >64 KiB 即清引用。
    - **终态**：第一条完整、未被拒绝、实际映射输出的直连终态用 `WriteThrough`。写完且
      flush 成功、未输给写保护才有 `RelayResult.Through`。保留早先终态优先和合法尾部
      （`[DONE]` 可单独多一次 flush），不把迟到读错或尾部预算当第二终态；真实写败、客户端
      取消仍处理。仅看见源终态不能确认成功或额度复核。`StepIdentity` 还需成功且采到用量；
      复核还需可信的 completed 和有效期限。原样通过的 `response.failed` 不采 failed.usage，
      可按原策略留一条成功零 token 行。重复终态的源用量取舍仍按各车道旧口径。
    - **所有权**：每次 `beginDispatch` 建一个 `dispatchScope`，按值保留尝试身份、出口 pin、
      观察器和独立采样；`dispatchWrite` 持有本跳 `Output` 和流预算取消函数。`CallWithDelivery`
      按值借 `responseDelivery`，不在共享 caller 上存状态。转换与无 scope 的独立调用自行清理；
      独立调用开流后已提交则自行收尾。`attemptState.wireCommitted` 只记跨跳信封提交，不能替代
      当跳的交付事实。完成观察不等于释放 writer；循环在调用前已登记兜底，panic 也汇合清理。
    - **两个冻结点**：relay 汇合心跳后、`Body.Close` 前冻结 `Output.State()`、`Through`、实际消费的
      `ReadErr`、本次回调的拒绝及原 SDK 重放限制；先保留凭据再归一化截断。关闭上游一次并报告
      判死、完成 caller 自己负责的额度动作后，先于诊断和循环收尾确定归属。实际 WS 直接拒绝只认
      当跳判死、耗尽或 400–599，不把 unsafe、HTTP 回退或帧内错误当成 WS 拒绝。原入口取消独立于
      派生预算，显式取消记 client-cancel，已提交的父期限到期走 0c；真实写败优先。开流后客户端侧
      记 200/abort。绑定后的循环额度动作和观察不重判归属，后到取消只能禁写，不能另记 499。
    - **外来读错不是账号判决**：HTTP 200（含 426 及已确认的 1009 → POST 200）读体返回旧 Codex
      或 BPS 判死时，`externalReadCause` 只留原读者可见状态和固定文案，切掉原链；未被替代的读错
      另否决重放。直连用 `streamReturn`，转换只带本跳外层建议。真正被替代的外来读错不改变普通
      超时恢复。实际消费的 1009 回退 POST 开启拒绝仍认 SDK 证据；确认耗尽且 `ReadMasked` 时保留
      原状态和额度动作但不重派、更正或等待。迟到预算不等于读错被替代。
    - **HTTP 额度复核**：原始绝对期限仅在实际写块上安装，成功刷出后归还；开流、读取、关闭上游、
      记账和预留期间不预设连接期限。入口期限更早或相等时沿用入口信号。直到下一次实际派发前，
      价格/准入拒绝和普通终写仍受活的复核期限约束。已到期的空闲期限不损坏独立终写；已公开的
      前导、压力终写和未归还的物理保护不得放宽。`GuardUnreturned` 禁止换号或裸写，不证明写败或超期；
      非空帧拒写（`FrameRefused`）也否决重放，单纯丢弃暂存不否决。
      首个业务字节之前，已生成的结果（含转换丢弃的完整完成/不完整事件）被本地拒写，只记本跳
      flow 和保留用量的未计费错误，不建失败尝试、不罚号、不推进身份。真实上游拒绝仍按原策略处理。
      SDK 确认输入拒绝后排空早先业务缓冲时，网关期限不覆盖该 400；若是 `WriteThrough` 自己先被拒，
      同一 Read 里尚未消费的拒绝不能贡献 400、规则或诊断。见 `TestReview*`。
    - **交接**：`streamReturn` 是当跳一次性回执，`dispatchHandoff` 仅冷路径创建。未提交交回原
      HTTP 分类；仅心跳提交时已知码、确认耗尽等按原 caller 本地策略，0 码仍可按原限制交接。
      无码 WS 直接拒绝在读证据点已过预算时留在 caller、不补写；已获准交接则迟到预算不改归属。
      两者都不能仅凭零业务证明可重派。当前导有正字节而尚无业务时，绑定失败交回同一骨架，
      `decideRecovery` 一律禁止换号、同号重试、更正输入和等待。实际业务后留在 caller，普通
      429 仍用本地获准文案，不额外查规则。BPS 读期否决、真实 WS 提交限制和出口隔离继续生效。
    - **最终写权**：普通交接先收 watcher、归池并取消本跳预算，再考虑复用 wire。绑定终止和心跳后
      容量停止由原 writer 持续保护到最终写，先完成分类、账号动作、观察、失败记录和归还租约。
      `forFinalSink` 只给最终副本借出 `responseEnd`；`writeResponseError` 通过 `WriteBoundedError`
      复用 managed WS 的 10s 连续写保护和更早的请求、共享、复核期限。普通 writer 只为终写设一次
      有界期限。取消、失权、写败或缺活动 writer 均不得补写或改走裸 sink；只有历史心跳且无活
      会话时才走裸写。最后一次写后立即 `Finish`，防止慢回调损坏 HTTP/1.1 最后一个 chunk。
    - **已提交错误**：有写权时保持 200，`buildErrorFrame` 只产一组 `event: error` +
      `event: response.failed`（匿名 `id:""`、`sequence_number:0`、空 output），不再发头、JSON、
      `Retry-After` 或 `[DONE]`。规则覆盖和授权的字符串走脱敏、截断后的公开投影，不回退到私有
      诊断、close reason、对象/数组或原始 JSON。已提交后的 BPS/Codex 本地拒绝也只给安全帧。
      前跳心跳已送出的 `x-c3api-upstream-transport` 不随换号更新。
    - **日志和健康**：普通绑定失败一条 attempt、一条 err，判死另记一次审计；明确耗尽只用本跳
      `QuotaSource` 报告，先于 `review.Finish(false)`，不因耗尽本身普通冷却。未提交的 HTTP 耗尽在
      报告后立即复核入口（含期限先于 Done），若已结束，保留 429 attempt、最终 499/abort，不再写出。
      网关预算打断在途写时，WS 或惰性 POST 读期拒绝按独立写超时收尾，零业务才投 timeout；判死
      只走原 `FatalPrepared`，即便 K/E 已陈旧也不另投普通规则。完整 HTTP/SSE 耗尽事件仍记 429、
      无普通冷却。无写错时迟到预算不覆盖明确拒绝。即时 400 的 err.commit 仍为 NULL；
      已提交耗尽行记 `upstream_responded`，即便 0 码 attempt 仍是 `not_sent`。无码普通载荷
      失败默认 network/5s（overload 豁免），零内容截断默认 5xx/10min，两者 flow 均是 network。
      TTFT 仍按原源帧在本跳采样，0ms 不是缺省；不从公开时刻计算，不带入失败质量或耗尽汇总行。
    - **收费**：`logBillable` 是唯一资格。成功按原用量结算；失败时只认底层接受的真实业务正字节，
      不是解析到的 usage、TTFT、`AttemptOutcome` 的类型层占位、心跳、进度或合成错误组。
      零业务失败不进 usage、计价、供应商收益或额度累加。哪怕只接受一个业务字节，后续失败也按
      `commitStateFor` 处理，保留真实采样。账务、解码、权限、压力和亲和分别见
      `TestResponsesDeliveryBilling`、`TestResponsesDeliveryBoundary`、`TestResponsesProgress*`、
      `TestRuntimeHealthAffinityVisibility` 和 `TestResponsesCommittedLocalReject`。
  - `applyBilling` 的工具分量只在模型解析成功之后查（无价早退不再查表），单类工具靠
    该行价格指针、多类取均值快照；行缺失/错 mode 一律"免费 + NULL 快照"，**不做运行时兜底**。
- **`usage_logs.total_tokens` 只有 buildLog 一个计算点**（spec `2026-12-07-stats-cache-accounting`
  D2/D3）：`TotalTokens = (it + ii) + cr + cc + (ot + io)` = **gross 输入**（净输入 + 缓存读 +
  缓存写）+ 输出，六种格式同义。推导链：anthropic 的 `input_tokens` 语义上不含
  cache_read/cache_creation（net），chat/responses 的 `prompt_tokens`/`input_tokens` 是总额、
  cached/cache_write 是其子集（照抄先把缓存扣成净额 ⇒ 必须在 buildLog 补回）；images 车道的
  image token 分量（`ii`/`io`）已并入 in/out，随同一算式计入。因此：
  - `usageTuple` **没有 total 字段**，上游下发的 `total_tokens` 一律丢弃（同列不同义的历史
    缺陷就是「透传 vs 自算」并存）；提取函数只回 it/ot/cr/cc（`chatUsageFromResponse` /
    `responsesUsageFromResponse` 四返回值）。
  - `InputTokens` 在提取与 `buildLog` 时仍是**净额**；命中率分母是 gross。仅上述会话策略命中时，
    `applyBilling` 在计价快照前改计费行的净额与缓存读拆分，`TotalTokens` 和原协议口径不变。
  - **缓存分量的非负归一发生在 token 解析处（四读点），`buildLog` 只合成**（spec
    `2026-12-07-stats-cache-backlog` D9）：`usage_extract.go` 的 `usageFieldsFromInterval`
    （cr/cc，流式 chat/responses 共用）、`scanAnthropicUsageFrame` 的 `cache_read_input_tokens`
    （cr）、`chatUsageFromResponse` 与 `responsesUsageFromResponse`（cr/cc）读完即经
    `clampCacheCount`（名字刻意不叫 `nonNeg`：`internal/service/pricing.go` 有同名不同义的
    局部闭包）钳非负，返回值就是钳后值。归一必须留在提取侧：`AttemptOutcome.Validate()` 要求
    token 分量 ≥0，chat 车道与 WS 轮在 `buildLog` 之前就因负值返回错误、**整行 usage_logs
    不落**；只钳日志面会留下「日志=0、outcome=-3」的双份语义。`buildLog`/`usageTuple` 构造点/
    `AttemptUsage` **禁止**再加第二处钳制（与落库列同源才保住上面的恒等式）；
    `deductCacheTokens` 内部的钳制是防御性副本，不是归一入口。反向由
    `TestBuildLogPassesCacheComponentsRaw` 机械钉住：`buildLog` 必须原样透传负的 cr/cc
    （只钳 total 不钳列也会红）。
  - **历史行不回填**（读面跨期跳变，契约描述已写明）。
  - 门禁：`total_tokens_gross_test.go` 的 `TestBuildLogTotalIsComponentSum`（定点含 cc）、
    `TestAnthropicUsageTotalGross`（native 车道 cr+cc 进 total）、
    `TestUpstreamTotalIsNotPassedThrough`（上游 total 不落库）、
    `TestBuildLogAllocs`（合成点仍 1 alloc；**变异处方用 `strings.Clone` 这类真实堆分配**——
    `&UsageLog{…}` 经接口/切片装箱会被 SROA 消除、仍 1 alloc，不能当变异）、
    `TestBuildLogPassesCacheComponentsRaw`（合成侧**原样透传**负 cr/cc，挡「日志面再钳一次」
    与「只钳 total 不钳列」）、
    `TestExtractionClampsNegativeCacheTokens`（四读点：**负值证明钳制 + 正值证明内层
    `*_tokens_details` 键确实被读到**——两者不可互相替代，负值归零与键拼错在结果上同形）、
    `TestUpstreamNegativeCacheTokensAreClamped` / `TestChatLaneNegativeCacheTokensStillLogs`
    （responses / chat 车道落库行不再为负、chat 车道不再丢行）。**车道级锚只覆盖
    chat 与 responses**：WS 轮与 codex HTTP 无车道级回归用例（机制同源、风险低，
    已登记 backlog），别把这三条读成「所有车道都有用例」。
- **缓存写 TTL 采集（spec `2026-12-01-cache-ttl-billing`；采集实现见 spec
  `2026-12-03-cache-ttl-perf`）**：Anthropic 的 5m/1h 明细
  （`usage.cache_creation.ephemeral_{5m,1h}_input_tokens`）**只在 message_start** 出现，
  `message_delta` 只有扁平 `cache_creation_input_tokens`（F3）⇒
  `usage_extract.go` 的 `anthropicCacheState` 跨帧累积、**车道出口 finalize 一次**：
  `cc = max(所见扁平 total 最大值, 饱和非负明细和)`、`cc1h = clamp(oneHour,0,cc)`；
  delta 帧只按 presence 合并扁平 total（0/递减不得清零 1h——PR #32073 同型 bug），
  **禁止帧内 finalize**。每帧只经 `scanAnthropicUsageFrame` **单遍扫描一次**
  （message_start 传 `inMessage=true` 取 `message.usage`；delta/非流式取顶层
  `usage`），帧内 `mergeCacheState`/`mergeToolUse` 合并、出口 finalize 一次；
  `anthropicUsageFromResponse` 返回 `usageTuple`——it/ot/cr/cc/cc1h/tools 与流式
  同源（非流式 gjson 路径已删除，spec R4 接受域差异见 spec §4.6；同时 supersede
  功能 spec 的 R1.4/Q3——「非流式保持 gjson + 零分配仅流式」裁决已废）。`usageTuple.cc1h`
  → `AttemptUsage.CacheCreation1hTokens`；`buildLog` 只把 cc1h 钳进新列
  （`min(max(cc1h,0),max(cc,0))`，既有 `CacheCreationTokens` 落值行为不变）。门禁：
  `caller_anthropic.go` / `caller_converted.go` 的**每个** usageTuple 构造点必须带
  `cc1h:`（`usage_tuple_gate_test.go`，literal 计数不变）；`quality_adapter` 的 Tokens
  **不得**加 cc1h（cc1h ⊆ cc，加了即双计）。非 Anthropic 车道 cc1h 恒 0；
  `legacy_helpers_gate_test.go` 的 AST 门钉「每帧恰 1 次扫描 + anthropic 路径 0
  gjson + 9 个多遍 helper 已删」。

## 测试缝与 0b 竞速

**`(*Proxy).streamBudgetCtx` 是流式上游预算 ctx 的唯一构造点**（spec
`h7-budget-determinism`）。8 个流式出口（`caller_gemini` / `caller_anthropic` /
`caller_chat` / `caller_responses` / `caller_images` / `caller_images_stream` /
`caller_converted` / `codex_responses_http`）一律只写
`ctx, cancel := p.streamBudgetCtx(ctx)`；默认实现与原先逐字重复在 8 处的
`context.WithTimeoutCause(ctx, p.cfg.UpstreamStreamTimeout, errGatewayUpstreamTimeout)`
逐字等价。`p.streamBudget`（包内字段，nil = 生产默认）是**测试缝**（与
`p.pipelineFlowAppend` 同款）：测试可整体替换预算来源，把「到期」从墙钟改成事件触发。

- **注入点必须在出口自己持有的那层 ctx。** 出口把这个 ctx 同时交给
  `sserelay.NewOutput(OutputOptions{Ctx, Cancel})`，而写失败恢复路径
  （`pkg/sserelay/output.go` 的 `failLocked`）会调 `o.cancel()`。缝与出口同层时，
  这个 cancel 只能再次触发**同一次**到期（幂等 no-op），不存在「写失败的 cancel 与
  预算到期抢同一个 cause」的空间。反例（**实验壳 artifact，不是生产真因**）：把预算
  注入在比出口**高一层**（请求 ctx 层、出口再派生一层子 ctx）时，
  `context.propagateCancel` 的 goroutine 传播会让 `o.cancel()` 的纯 `CancelFunc`
  把子 ctx 的 cause 改写成 `context.Canceled` ⇒ `streamFailureOf` 读到非哨兵 ⇒
  归因 abort（序 0c `ErrAbort`）⇒ 零 outcome。**别把这条写成生产缺陷**：生产形态
  （真 timer 父 → `WithTimeoutCause` 子）父到期时子 ctx 同步取消，那条腿跑不到。
- **失败面是「墙钟与上游首帧竞速」（生产形态的唯一失败面）。** 两条 H7 codex 零帧
  用例过去用「请求 ctx = 80ms `WithTimeoutCause`」把预算建在**墙钟**上：上游首帧晚于
  预算时预算先到期、代码**从未尝试写首帧** ⇒ 不进已提交失败出口 ⇒ flow 捕获为空
  （CI 上的 `Should NOT be empty, but was []`）。现在到期由 `h7DeadlineWriter` 的
  **首帧 `Write`** 事件触发（`stream_failure_commit_state_gate_test.go` 的
  `h7BudgetCtx`：内层 `WithCancelCause(parent)` 是硬前提——否则 `dispatchFromContext`
  取不到、`context.Cause` 也读不回网关哨兵；`Done()` 走独立 channel；`trigger()`
  幂等），因此**上游首帧延迟 0 / 20ms / 150ms 三档都必须 PASS**——「与墙钟无关」是
  可执行验收（`h7UpstreamDelays` 表驱动子用例），不是口号。
- **「到期由谁触发」是断言，不是假设。** 5s 看门狗只兜「上游永不响应」（用例快速红
  而不是挂死），触发时置 `h7CodexZeroFrame.watchdogFired`；`requireH7ZeroFrameOutcome`
  在断言 outcome **之前**先断它为 false。否则把首帧 `Write` 里的 `trigger()` 删掉，
  用例只是慢 5s/子例、看门狗照旧把预算推到到期、outcome 依旧合法 ⇒ **照旧全绿**（复审
  M1 的断言缺口）。配套的注释纪律：`h7BudgetCtx` 的 `Deadline()` **不模拟到期**（返回
  父 ctx 的值；本用例父是 `Background` ⇒ 无期限，`ok=false`），而 `Err()`/`Cause()`
  在 `trigger()` 后分别是 `DeadlineExceeded`/`errGatewayUpstreamTimeout`。这个不一致是
  安全的：出口与 `sserelay` 只消费 `Done()`/`Err()`/`Cause()`（全包唯一的
  `ctx.Deadline()` 读点在 `internal/quality`，那条 ctx 不是预算 ctx）。**别为了"保真"
  合成一个假 deadline**——那会改变子 ctx 的派生行为，把只在测试里成立的时间线泄漏进
  被测出口。
- **唯一实现是门禁，不是口头约定。** `stream_budget_call_sites_gate_test.go`（`go/parser`）
  钉住两条：① 裸 `context.WithTimeoutCause(_, p.cfg.UpstreamStreamTimeout, _)` 只允许
  1 处且在 `forward.go` 的 `streamBudgetCtx` 方法体内（测试文件可合法自建预算 ctx，
  不扫描）；② `p.streamBudgetCtx(` 调用点恰好 8 处、文件级 golden 一文件一处。裸写回
  一处就是「缝静默失效」——编译过、默认行为看起来一模一样，只有测试注入不进去，
  没有任何行为用例会红。自证矩阵 = **5 红 + 2 绿**：红例覆盖「另一出口裸写回（裸构造
  2 处）」「默认实现搬出 `streamBudgetCtx`」「seam 少一处」「seam 落到未登记文件」
  「零 seam」；绿例除合法形态外还钉住**近似字段名不误伤**——`p.cfg.UpstreamTimeout`
  （**非流式**上游超时）不得被当成流预算构造（判据只认 `UpstreamStreamTimeout` 这个
  字面选择器；把判据放宽成"任何 `*Timeout`"会让绿例当场红）。已知盲点（与既有 AST 门
  同类）：`d := p.cfg.UpstreamStreamTimeout; context.WithTimeoutCause(ctx, d, …)` 可绕过。
- **残余缺口（别读成已覆盖）。** 仓内仍**没有**「生产预算到期（真 timer）+ 已提交写
  失败 ⇒ 0b 出口」的确定性用例；本次只覆盖 seam 默认分支的 ctx 语义
  （`TestStreamBudgetCtxDefaultBranch`：`Err()==DeadlineExceeded` +
  `Cause()==errGatewayUpstreamTimeout`）、未提交面
  （`TestTimeoutHealthSSEZeroFrameKeepsKind`）与 0c 面（`billing_test.go`）。
- **用例红时先读诊断**：`requireH7ZeroFrameOutcome` 的失败信息带
  `outcomes=N observationRejected=N 落库行{error_type, commit_state}`（无行标
  `no-row`），「走了 0a / 0c / 未提交 / 收敛点的非法 outcome 拒收」四种可能
  一眼可辨——不必再靠 overlay 反推出口。`observationRejected` 是**正向**信号。
- **观测面收敛（spec `dispatch-observation-release`）：一个收敛点 + 分类出口两条腿。**
  handled=true 的终态一律进 `(*Proxy).observeDispatchOutcome`（`pipeline_observer.go`），
  handled=false 走 `(*Proxy).observeDispatchFailure`。合法性判据与拒收痕迹**各只有一份**：
  - **判据**：`d != nil`（有 owner 观测）时由 `AttemptObserver.Complete`/`Cancel` 判
    （**三道门**：`Validate` 一致性/取值范围 → `!IsDispatched()` → `!validHealthKind`；第三道仅 `health != nil` 时可达——收敛点与分类缝恒传 `nil`/合法 kind，故由 A1 在观察器层直接钉住）；`d == nil`（直接调
    caller、不经 loop）时**只**由 `outcome.Validate()` 判——**不新增** `IsDispatched`
    门槛，`MarkResult` 的判据集合不变。出口**禁止**自己再写
    `Validate` 早退（`emitCodexOutcome` / `emitSearchOutcome` 的历史形态已删；
    `observation_outlet_gate_test.go` 的 AST 门钉住「出口函数体内无 Validate 调用」）。
    两道门各有一个 fixture 钉住（`illegalZeroFrameOutcome` 走一致性检查，
    `nonDispatchedOutcome` 走 `!IsDispatched`——后者 `Validate` 全放行、只因为「不是派发」
    被拒）；`d == nil` 不新增门槛由 `TestObservationRejectionReleasesQualityPin` 的
    `no owner observation` 腿用「合法但非派发」的 outcome 钉住（给它加 `IsDispatched`
    门槛即红）。
  - **计数**：唯一 `if err != nil { p.noteObservationRejected(...); return }` 出口，
    `MarkResult` 严格在其后 ⇒ **非法 outcome 在所有车道都永不触发 `MarkResult`**
    （这是本切片的有意的行为变更：BASE 上 20+ 未前置校验的车道会把非法 outcome
    当健康事实冷却账号，如 `caller_anthropic.go` / `caller_images.go` /
    `caller_converted.go` 的非流式成功出口）。
  - **pin 不变量（D1）**：`quality.AttemptContext` 的 pin 在 `beginDispatch` 借出，
    **四种终态各消费恰一次**——`Complete` 成功、`Cancel` 成功、`Abandon`、**任意拒绝**。
    拒绝分支在 `return err` 前走与 `Abandon` **共用**的私有收尾 `abandonPin()`
    （`completed.CompareAndSwap` + `quality.Cancel()`），**不调** `releaseOnce`——
    `release` **当前未接线**（`observerFor` 恒传 nil，`pipeline.go` 也没有任何车道调
    它），所以拒绝路径不调它**不改变任何行为**，别把这句读成「loop/caller 已经接了
    lease 释放」；将来若接线，分工仍是「lease 归 loop/caller」。原错误原样返回，
    控制流不变。`attempt_observer.go` 的注释是唯一说明点，别在别处补第二份收尾。
    为什么这层不变量必须下沉：**本切片之前** handled=true「不泄漏」靠的是 loop 的
    deferred `abandon()` 兜底，而分类缝拒绝后 `pipeline.go` 会把 `openDispatch` 置空
    ⇒ 兜底成 no-op ⇒ 无人收尾（上游 304 可达）。
- **`observationRejected` = 观测面拒收总数（两条腿 + 一个实现）**：一律走
  `(*Proxy).noteObservationRejected`（计数 + 同一句 `dispatch observation rejected
  outcome` Warn、同一字段集），**不许**各抄一份计数/文案：① `observeDispatchOutcome`
  （handled=true 收敛点：Complete/Cancel 拒收，或 `d == nil` 的 Validate 拒收）；
  ② `observeDispatchFailure`（handled=false 分类缝的 Complete/Cancel 拒收，Complete 与
  Cancel 各一处 ⇒ 非测试源里 `p.noteObservationRejected(` 恰 **3 处**，
  `observation_outlet_gate_test.go` 用 AST 门钉住总数与函数级分布）。
  ② **今天可达、不是理论缺口**：`code` 是上游状态码原样——流式站点共 **10 处 / 8 个
  文件**调 `streamUpstreamStatus`（`caller_anthropic` / `caller_chat` / `caller_converted`
  / `caller_gemini` / `caller_images` / `caller_images_stream` / `caller_responses` 各 1 处，
  另有 `codex_responses_http` 3 处；与 `stream_budget_call_sites_gate_test.go` 打印的
  「8 个 文件|函数」同一集合，`grep -E --exclude='*_test.go'
  '(return|:=) streamUpstreamStatus\(' internal/proxy/*.go | wc -l` = **10**），它只归一
  2xx-非-200（3xx 原样透传）；images 非流式更连归一都不做（`ImagesRaw` 的
  `resp.StatusCode` 原样 return）。`AttemptOutcome.Validate()` 拒收 1xx/3xx/>599，其中
  **今天可达的只有 3xx（如 304）与 >599**：前者由上游直接回（`streamUpstreamStatus`
  原样透传）；后者只需上游发三位非标准码——net/http 服务端 `checkWriteHeaderCode`
  只要求三位数（源码注释：「In the future we might block things over 599 … But for now
  any three digits」），客户端 `Transport` 也照收，于是 `resp.StatusCode=600` 原样到
  这条缝；**1xx 不可达是判据、不是免责**——net/http 的 `Transport` 把非终态 1xx 在
  **读响应头循环里直接 `continue` 丢弃**（只剩 101
  Switching Protocols 是终态，而本缝拿到的是普通 JSON/SSE 请求的 `resp.StatusCode`，
  协议升级不在这条路上；见 `$GOROOT/src/net/http/transport.go` 的 doc 段「Responses
  with status codes in the 1xx range are either handled automatically (100
  expect-continue) or ignored」与 `is1xxNonTerminal` 分支）⇒ `Validate` 的 1xx 半边是
  **防御腿**。⇒ `_ =` 时期这条缝既不计数也不 Warn，该尝试在 flow/quality 面上直接消失
  （整支复审 Minor-1）。实测（整支 Minor 收口报告）：流式 chat + 上游 304 ⇒
  `rejected=1`、flow 零行。**非流式 chat/responses 不走这条腿**：`rawJSON` 把「非 200
  且 <400」归一到 502，那条腿的 outcome 恒合法。②的 Cancel 侧只经防御性的非法
  carried usage 触发（提取侧已钳非负）。**边界**：`reportFormatOutcome`/
  `reportChatOutcome`/`reportWSOutcome` 的 Validate 早退把错误**返回给调用方**（不是
  观测面拒收；调用点目前 **7 处 `_ =` 忽略**——`caller_chat.go` **3 处**（流式
  **中止/失败两态**共一处 `caller_chat.go:118`，`chatOutcomeForAbort` 同时覆盖
  `streamExitClientCancel` 与其余失败出口、另加流式成功/非流式成功）、`caller_gemini.go`
  1 处、`ws_relay.go` **3 处**（成功/客户端中止/上游错误），属既有的报告面契约缺口，
  **不在本计数承诺内**；要收口得先裁决「报告失败算不算观测面拒收」）。
  **拒收仍不产 flow 事实**（已知限制，本切片未动）：`Abandon`/拒绝路径只消费 pin，
  不 append outcome。

## 边界

- 选号、槽位身份、`Selection` 字段在 `internal/scheduler`；本包只读 `Selection`
  （`Conversation`/`CacheDomain`/`InstallationID`），不读未导出的槽位会话。
- 续接存储实现在 `internal/continuation`（不在本包改）；SDK 请求整形与会话簿实现在 codex-sdk。
- 计费/用量记录单写点在 usage；本包只经 `routeLog`/`recordRejected`/`finish` 出生定态。
  **付款主体出生快照**（`usage_logs.payer_kind/payer_id`，K2）：唯一写点是 `logWithCtx`
  （`forward.go`，全部日志构造的 ctx 盖章点，`routeLog` 之前）——`reqMeta.payerID > 0`
  才写 `'org'` + 拷贝 id，否则保持 nil（SQL 落 NULL）。`reqMeta.payerID` 的唯一写点是
  `guardPipeline`（每请求恰一次）。同处的 `precheckNeedsMultiplier`/`precheckError`
  决定是否拒绝（矩阵门在 `payer_decision_test.go`）：`!ok`（组织拒付或两域成员错位）
  **任何车道都判**（含 search 的 `precheckBalance=false`），个人可花不足只在
  `precheckBalance` 时判；`payerID>0` 不参与 402 判定。只有上述本应拒绝的请求才在
  准入时查倍率，零倍率放行并冻结 `rm.freeOnly`。`logWithCtx` 把它传给 `UsageLog.FreeOnly`
  （仅内存）；`applyMultiplierLog` 保留实际 `RawCost`、`Cost=0`，覆盖 WS 各轮和失败交付，
  不因在途调价转成个人扣费。其余请求仍用收尾时的倍率。
  **预检与低余额并发钳制读同一个派生值 =「可花」**（spec `wallet-spendable` §5，
  `Balances.SpendableOf` = 余额 + 未过期授信）：`guardPipeline` 每请求**至多读一次**
  `SpendableOf(meta.UserID)`（`haveWallet`/`spendable`），喂给预检（钱包缺失或 `spendable <= 0` 判倍率）
  与钳制（`capConc > 0 && haveWallet && spendable < LowBalanceConcThresholdMilli` ⇒ 上限压到
  `LowBalanceConcCap`）。**余额 0 + 授信 > 0 是可花 > 0**（不因个人余额为 0 拒绝，钳制仍看可花阈值）。
  快照加载滞后 ≤10s（授信过期最多再被算 10s）是设计口径；
  结算侧 FEFO 已排除过期行 ⇒ 落余额车道，余额不足 `forced` 透支（别在请求路径查过期或
  二次读快照）。
  结算侧**永不重解析**（K2）；用户两车道用 `payer_kind IS NULL` 正面白名单取批，org
  车道（`payer_kind='org'`）在 billing 的 drain 第三个 phase 消费。

## 验证

```bash
go test ./internal/proxy/ -count=1
# 观测面：拒收也消费 pin（四类观察器拒绝 + 出口四条腿 + 端到端 304）、唯一计数与出口单点
go test ./internal/proxy/ -run 'TestAttemptObserver|TestPipelineObserver|TestObservationRejectionReleasesQualityPin|TestObservationRejectionSkipsHealthMarking|TestRejectedDispatchDoesNotPinTheRecorder|TestObservationOutletSingleSeam' -count=1
# gemini 客户端面（A4a/A5/A6/A10–A12/A15/A16/A18）
go test ./internal/proxy/ -run 'TestGemini|TestEnvelope|TestSelectErrorGemini|TestConvertedStreamBody|TestModelVersionPathTable' -count=1
# gemini 原生直通车道（spec gemini-native-passthrough A1–A5/A11/A12：字节直通 + 两种编码 +
# 用量口径 + 无合成终态 + 身份零漂移 + 车道优先级/`gemini_lane` 字段）
go test ./internal/proxy/ -run 'TestGeminiNative|TestGeminiLane|TestGeminiRoutableWithCallerPassesThrough' -count=1
# gemini S2 新端点（A6–A10）：`:countTokens` 直通/准入/零计费/fail-closed + models 列表/单查
go test ./internal/proxy/ -run 'TestGeminiCountTokens|TestGeminiModels|TestGeminiModel' -count=1
go test ./internal/domain/ -run 'TestUpstreamPathExpandsAction|TestExpandUpstreamPathAction' -count=1   # §14-E10 判据面
go test ./internal/proxy/ -run 'TestRespToGemini|TestMessToGemini' -count=1   # gemini 作上游两方向
# 流末终态（S1：安装规则已删，恒装 FinishOnce）+ 十二方向产/不产真值表
go test ./internal/proxy/ -run 'TestConvertedCleanEOF|TestConvertedTargetProtocols' -count=1
go test ./internal/protoconv/ -run 'TestFinishOnce' -count=1
# 终态双口径（S2）：completed|incomplete 计费、failed 不计、跨包判据一致
go test ./internal/proxy/ -run 'TestResponsesRESTIncompleteFrameIsBilled|TestResponsesRESTFailedFrameUsageIsNotBilled|TestRoundIncompleteFrameSettlesWithUsage|TestRoundDuplicateIncompleteSettlesOnceWithOneWarn|TestRoundFailedFrameUsageIsNotBilled|TestConvertedRespIncompleteCloses|TestRespSourceTerminal' -count=1
go test ./internal/protoconv/ -run 'TestRespSource' -count=1
go test ./internal/proxy/ -run '^$' -bench 'BenchmarkGeminiNativeStream' -benchmem -count=1    # 直通流式车道基准（B-M4）
go test ./internal/server/ -run TestGeminiV1Beta -count=1
go test ./internal/proxy/ -run 'TestCodexSkipsContinuation|TestCodexConvertedContinuationNotEnqueued|TestContinuation' -count=1
go test ./internal/proxy/ -run 'TestCodexInvalidBodyIsClientError|TestConversationWorker|TestCodexConversation|TestCodexClientIdentityNeverEgress|TestConversationIdentifierPrecedence|TestAffinityPrefersSessionHeaders|TestFormatEntryConversationNoNewAllocs|TestCodexWSPrewarmFailureIsPreCommit' -count=1
# 热路径 debug 守卫（F2）：AST 门——每个 `p.log.Debug` 必须落在 `if … DebugEnabled()` 体内
go test ./internal/proxy/ -run 'TestHotPathDebugLogsAreGuarded' -count=1
# Responses 协议帧：分类、暂存、换号、TTFT、原生 WS 透传与混合错误优先级
go test -count=1 -run 'ProtocolPrelude|ResponsesFrameContent|TTFTOnlyOnRealPayload' ./internal/proxy/
# 直连 Responses：真实 WS 开场与晚失败、限额、交付计费、终态和亲和；单独跑冷启动，禁混入稳态
go test -count=1 -run 'ResponsesProgress|ResponsesDelivery|ResponsesTerminal|ResponsesPending|ResponsesExit|RuntimeHealthAffinityVisibility' ./internal/proxy/
go test -run '^$' -bench '^BenchmarkResponsesProgressWS$' -benchtime=500ms -benchmem ./internal/proxy/
go test -run '^$' -bench '^BenchmarkResponsesProgressWSCold$' -benchtime=1x -benchmem ./internal/proxy/
# 开场未公开时的换号、已提交错误面、本地拒绝和原容量上限
go test ./internal/proxy/ -run 'TestResponsesPreDeliveryFailover|TestResponsesPreDeliveryFailoverAfterCommit|TestResponsesSemanticDeliveredNoFailover|TestResponsesExhausted|TestResponsesCommitted4xx|TestNativeResponsesPreDeliveryFailover|TestResponsesPreludeEOFNoTerminalFailover|TestResponsesUnknownMetadataDisarmsHold|TestResponsesCommittedLocalReject|TestResponsesPreludeHoldLimitStopsFailover' -count=1
# 流预算 ctx 测试缝（spec h7-budget-determinism）：8 调用点 AST 门 + 事件触发的 0b 出口
go test ./internal/proxy/ -run 'TestStreamFailureH7|TestStreamBudget|TestTimeoutHealth|TestCommitStateForTruthTable' -count=1
go test ./internal/proxy/ -run 'TestStreamFailureH7' -count=100
# 通用上游拒绝观测（spec siwc-platform-input-normalization V7）：四车道 + 限频 + 指纹有界
go test ./internal/proxy/ -run 'TestUpstreamRejectObserve' -count=1 -v
# 平台面 generic-400 ⇒ 账号失效全链路（真实 PG；spec siwc-expired-token-refresh V5）
TEST_DATABASE_URL=... go test ./internal/proxy/ -run TestSIWCPlatformGeneric400PG -count=1 -v
# Codex 明确耗尽与普通限流隔离、首帧守卫、原生 WS 跨轮归属
go test ./internal/proxy/ -run 'TestStreamFailureQuotaCode|TestStreamFailureUncommittedQuotaStatus|TestStreamFailureExhaustionFace|TestSIWCFirstFrameGuard|TestCodexQuotaNativeWS|TestQuotaWS|TestOrdinaryQuotaIsolation' -count=1
# 流内 fatal 上报、原生 WS 轮归属/结算、排队交接与 SIWC 客户端合同
go test -count=1 -run 'TestStreamFatal|TestNativeWSInputRejection|TestWSErrorPayloadAttribution|TestWSRound|TestAdmissionWSSIWCRounds|TestSIWC(Native|Reject)' ./internal/proxy/
# 普通 delta / 完整轮次 / 省略 created 的首 delta / 静态 ACK 选择器（不含 Redis）
go test -run '^$' -bench '^BenchmarkWSRound(s|FirstDelta|ACK)$' -benchmem ./internal/proxy/
# 热路径性能门禁（构建标签 perf；判据 = 优化 ≤ min(参考实现, BASE 语义镜像)，日志贴三个 ns/op）
go test ./internal/proxy/ -tags perf -p 1 -run '^TestClassifyResponsesFrameNotSlowerThanReference$' -count=1 -v
```

**机械门证不到的那半（A4 的「不合成终态帧」，spec §14-E5）**：直通流式**不传**
`sserelay.Config.Terminal`（终态 = 上游 EOF）。但「不传 Terminal」与「显式写一个
close 字节」在**两种客户端编码下都同形**——`?alt=sse` 收尾是空的（没有终态帧就是
什么都不写），JSON 数组模式的收尾 `]` 由调用器在干净 EOF 后经 `closeArrayIfNeeded`
补一次，二者与「Terminal 恰好写出同样字节」无法区分。因此
`TestGeminiNativeStreamSSEEncoding` / `...ArrayEncoding` 的**机械判据只能证「无额外
帧」**（帧序列逐字节等于上游帧的重新编码 + 恰好一个 `]`），证不到「代码里没有
Terminal」。这半条由**代码评审**承担：`caller_gemini.go` 的原生 `sserelay.Relay`
调用点必须保持 `sserelay.Config` 不传 `Terminal`，且将来要改成合成终态
时必须单独走 spec 修订 + A/B（不是"补个断言"就完事）。
