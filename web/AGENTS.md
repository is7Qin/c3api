# web/ — React 控制台

> 技术栈：React 19 + TS + Vite 8 + Tailwind v4(CSS-first 无 config) + shadcn 风格组件(@base-ui/react 底座，非 Radix) + react-query v5 + react-router v7。oxlint 非 ESLint。无组件测试设施（不引入 jsdom/RTL）：纯函数与源码形状断言走 `node --test`（`src/lib/*.test.ts`）；门禁 = `pnpm run check && tsc -b && vite build`。

## 结构

```
src/
├── App.tsx          # 唯一路由文件：/app(管理台12路由,RequireAdmin) + /user(用户台6路由)，无文件路由
├── components/      # 45 文件（既有计数已过期，勿据此判断）：顶层共享件含 model-list-input(模型字段候选输入)/upstream-models-dialog(上游模型目录批量填入) + ui/(24 shadcn基元) + codex-import/(4)
├── lib/             # 42 文件：auth/i18n/format/use-debounced/use-pricing-list/pricing-sort(价格表排序判据)/model-list(模型字段候选/回填的唯一文本判据) + api/(client.ts+schema.d.ts) + codex-import/(纯解析)
├── locales/         # en.json zh.json (i18next)
└── pages/           # 管理台平铺 pages/*.tsx；用户台 pages/user/*.tsx（目录镜像 URL）
```

## 命令

```bash
pnpm install --config.node-linker=hoisted   # 本机必须 hoisted（24H2 junction 失效）
pnpm run dev        # :5173，代理 /api 和 /v1 → localhost:18080
pnpm run check      # i18n key 漂移门禁（i18next-cli extract --dry-run --ci，只读；配置在 i18next.config.ts）
pnpm run build      # check && tsc -b && vite build → dist/ → go:embed
pnpm gen:api        # openapi/openapi.yaml 变更后必跑，重生成 src/lib/api/schema.d.ts
```

## 关键约定

- **base-ui 只在 `components/ui/` 层**：`@base-ui/react/*` 只允许在 `components/ui/**` 里 import（现存 importer 全部在该层），页面与业务组件只能消费 `components/ui/*` 的封装（如 `combobox.tsx` 的 `Combobox*`、`select.tsx` 的 `Select*`）。需要新交互形态时先用既有封装的**受控 API**（`value`/`onValueChange`、`open`/`onOpenChange`）组合；给公共组件增导出（如 `multiple`/chips 家族）等于变更组件层，须先过 spec 评审，不在页面里就地补一个
- **schema.d.ts 是生成物**：改 API 后不跑 gen:api = 类型静默漂移；导入带显式扩展名 `from './schema.d.ts'`
- **响应字段保持 Go PascalCase**（ID/Name），查询参数 snake_case（template_id/next_cursor）——client.ts 有意不做 camelCase 转换，别"修"
- **单登录态**：platform_admin JWT 同时通吃两台控制台；`lib/auth.ts` 单一 userAuth store 支撑 api(/api/admin) 与 userApi(/api/user) 两个 ApiClient 实例
- **AppShell 不重挂载**：/app ↔ /user 切换只换 Outlet，sidebar/topbar 常驻（App.tsx:45 注释）
- **401 全局拦截**：QueryCache/MutationCache onError 统一清 token 跳登录页，页面级不写 401 处理
- **供应商功能开关**：供应商相关 UI 一律经 `useFeatures()`（`GET /api/user/features`，唯一 query key，会话内只请求一次）+ `lib/supplier-visibility.ts` 判定，页面不自行探测供应商端点；内容面 fail-closed（加载中 / 失败按关闭渲染）；供应商路由经 `SupplierFeatureGate`（未登录跳登录 → 加载中空 → 关闭 404 → 角色门控）。不得新增 `['user']` 整前缀的 `invalidateQueries`（会命中开关的缓存键）
- **支付网关开关**：同一 `useFeatures()` 的 `payment`（运行时设置 `payment.enabled`）+ `lib/payment-visibility.ts` 判定支付订单/支付账户/钱包三页的菜单与面包屑；三页路由同在 `PaymentFeatureGate` 支内（分支序同供应商闸门，管理面两页再过 `RequireAdmin`）。开关可运行时改动：设置页保存该键后按 `FEATURES_QUERY_KEY` 定向失效，其余会话刷新后生效
- **Select label 契约**：`SelectItem label` 只描述弹出列表；闭合态 `SelectValue` 由根节点 `Select items={value→label}` 解析。共享 wrapper 已在类型层强制 `Select.items` 与 `SelectItem.label` 必填，并禁止 `SelectValue` children；翻译 label 与动态名称都放在 `items` 映射中，Item 的 `label`/children 与其保持一致。空值使用显式 sentinel（如 `__any`/`__none`）并同时存在于 `items` 与 `SelectItem value`，不要依赖 `''` 或 placeholder 代替已选 label；业务代码只从 `@/components/ui/select` 导入
- **BPS 账号与模板**：BPS 的凭据由共享设备码登录维护。账号编辑弹窗对 `bps` 隐藏 Upstream Key/Base URL，凭据区只给提示；保存判据只对静态 key 类型（api_key/responses-special/custom）要求 `upstream_key`，且 `draftToPatch` 的 `tpl: 'bps'` 强制 `base_url: null`、不发 `upstream_key`。单条/批量换模板不得跨 BPS 边界（跨边界会留下与模板矛盾的 ext 行）。模板页「扩展配置」按钮与主表单链式 ext 写按「有 ext 行」（`ct !== 'api_key'`）判定，BPS 模板据此可配置出站传输 `http/ws`；BPS 弹窗不渲染 `strip_image_tools`（codex/responses-special 专用）。
- **账号探测入口**：行尾三点菜单只放「测试」与 codex 专属的「扩展配置」；测试弹窗按模板格式/模型空间生成候选，通配模板允许自由输入，受控 Combobox 的 `value` 跟随输入本身（不得用“是否在候选内”决定，否则关闭/清空会把已输入模型抹掉），失败结论留在弹窗内且不刷新账号列表。目标列表是 **7 个 UI 目标**（文本四格式 + `openai-images.generations`/`openai-images.edits` + `openai-search`）；两个 images 目标必须映射为 wire `{format:"openai-images", image_mode:"generations"|"edits"}`，edits 才携带 `image_url`。可选 `input` 留空时不得发送；edits 支持 URL/data URL 与本地文件转 data URL（6 MiB），结果区分**两个区**：**正文**（`output_preview`，判定面，完整展示不裁剪、可滚动 + 复制）在前，**原始响应**（原生 `<details>`，**默认收起/隐藏**——原生 `<details>` **不惰性挂载**：React 子节点始终挂载，折叠只由 UA 样式隐藏、**不减少 DOM**，所以折叠态仍带着完整原文；被隐藏的是既有图片/文本两条原文分支 + 复制/下载 + `rawBodyNotice`）在后。正文**只有一个来源**——`result.output_preview`（≤64 KiB，已脱敏），**绝不用 `response.body` 兜底**；空判据与实际渲染的那串都由 `lib/account-test.ts` 的 `probeEchoPreview(result)` 的 `empty`/`text` 产出（**单一判据**：渲染表达式消费它，不直接读回执字段）；`preview_truncated` 是 64 KiB 截断位，与 `response.truncated`（body 上限 2/8 MiB）不是同一个位。展示判据唯一在 `lib/account-test.ts` 的 `probeEchoPreview`（组件不自己写分支）。**回滚窗口**（旧后端回执里没有 `output_preview`）会显示「（空：本次没有可读正文）」——这是**已知的可接受降级**：不崩、不报错，不要把它当错误处理（`?? ''` 是刻意的缺省，不要改成回退 `response.body`）。HTTP 错误不回显服务端响应体。
- **探测规则页（/app/probe-rules，spec probe-conditions + spec probe-facts-only）**：目标 = **三维选择器**（分组/模板/账号，维度内 OR、维度间 AND，三维皆空 = 该属主全部账号——UI 必须显式说明「空 = 全部账号」）。写面形状唯一在 `lib/probe-rule-grid.ts` 的 `targetsToBody`：**空维度省略键、不写 null**（`{"groups":null}` 会被 DB 的 shape CHECK 判 false ⇒ 500 而不是 400）。列表作用域只读 `target_summary`：`resolved_accounts` 可为 `null`（需后端专用聚合，显示说明而不是 0），`unmatched` 三维必须**可见**（fail-closed：匹配 0 个不会退化成「全部账号」，不显示就等于把「规则实际少探了」藏起来）。`targets_corrupt=true` 的行先判脏值再判空（它同样返回 `targets: {}`）：显示「目标不可读，请重新保存」并禁用「测试」（行为面 400）。`kind` 决定两个字段：budget 只在 `latency` 启用且 ≥1、`expect_regex` 只在 `answer` 可用。**`labels` 是规则声明的数据**（`key → {value, when}`，`when` 是 1..3 条封闭事实的 AND）：表单增删行，新建 `kind=answer` 时**前端**给种子初值 `probe.quality=degraded` + `min_consecutive_answer_failures: 3`，其它 kind 初值 `{}`；`min_consecutive_answer_failures` 在非 answer kind 下置灰并提示「只对 answer 规则生效」（**仅 UI 引导**，服务端不禁止）。阈值输入 `min=1` 直接写在表单里（服务端权威校验在 `domain.ParseLabels`，⇒ 400 且文案点名哪条 label）——**不再有跨语言的数字契约**，前端不复制任何阈值常量。**状态格里没有 `outcome`/`reason`**（0011 已删列）：`cellTone` 只看事实——`assertion_status` 成立 → 绿、不成立 → 红、`preview_truncated` → 灰、未测出来 → 琥珀（**判据只有 `assertion_status` + `preview_truncated` 两个事实位**；契约里没有 `degraded` 影子布尔，**label 不参与取色**）。**有意变更**：一条「断言未测出来」的格子即使命中某条 label，颜色仍是琥珀（改前是红）——label 用高亮 chip 表达，不改颜色档位。`labels` 是**服务端派生**的徽标（key → value，不落库；判据 = 该行事实 + 该行所属规则声明的 label），前端不得比较 `consecutive_answer_failures`、也不得认识任何 label key/value：**label 一律 `key=value` 渲染，命中只体现为高亮边框**（`Badge variant="outline"` + `border-foreground/40`），没有 label 独占颜色/统计卡/措辞；规则列表的**声明态**用同样的 `key=value` chip 但默认边框；**例外**：`verdict` 区（测试结果行）的 label 保持**纯文本** `key=value`，不引入 Badge（紧凑事实行）；`truncationShare` 的分子 = `preview_truncated`、分母 = 载入的全部格（定义写在 i18n 的 `summary.truncatedHint`）。`probed_at` 可空（null = 从未真探过，与「被跳过」不同）。`cellTone` 与旧 `outcome`/`reason` 口径的差异必须按**两条事实**说（P6 评审 B-2，别再写「逐格等价」）：(a) **有意变更**——`assertion_status='false'` 且 `error_class` 非空（= `kind=reachability` 的确定性失败）由旧琥珀变**红**，因为可达性规则的断言就是可用性、确定性失败不该混进「没测出来」；(b) **记录项**——「既截断又带 `error_class`」在现实现**不可达**（`OutputPreview` 只在成功路径赋值、`ErrorClass` 只在失败时写）。**`labels` 的形状/词表只有后端一份定义**（`domain.ParseLabels`）：前端只做表单装配，不落任何 key/value/阈值常量，也不复制「计数 ≥ 阈值」的判据——读面给什么就渲染什么。`labels_corrupt=true` 的行先判脏值（显示「标签不可读，请重新保存」并禁用「测试」），与 `targets_corrupt` 是两个**独立**位。⚠ **web 的测试不得读 `web/` 之外的文件**：`Dockerfile` 的 web stage 只 `COPY web/ .` 后跑 `pnpm build`（内含 `node --test`），读仓库根会让 web-only 树 `ENOENT` 把 `docker build` 直接搞挂（P6 复审 B-N1 的回归点）；跨目录的锚一律放 Go 侧。**目标选择器是「搜索即添加」**（spec probe-labels-picker §4.5）：每维一个 `useDebounced`(300ms) 搜索框 + 候选列表（`name` 参数 + `limit: 20` + `keepPreviousData` + `staleTime: 60s` + `enabled: dialogOpen`），已选项是 chips（`Badge variant="outline"`，点按移除）；**空搜索词不发请求**，也没有「全量拉 100/200 条」的列表查询。**名字回显走 `id → name` 缓存（`useState` 惰性初值持有的 `Map`，每维一张；**不用 `useRef`**——`.current` 不得在渲染期读，oxlint `react(refs)`）+ `#id` 回退**：候选与 `useQueries` 单查（`client.ts` 的 `getAccount`/`getGroup`/`getTemplate`，每维上限 20、`staleTime ≥ 60s`、`enabled: dialogOpen`）都写同一张表，chip 渲染 `cache.get(id) ?? '#'+id`。**未知名字不是错误**：404 只回退 `#id` + 中性 tooltip，禁止写「已删除/不存在」（`target_summary` 不区分不存在/他人/已软删，`unmatched` 才是唯一可见的 fail-closed 信号）；因此**没有**「不在候选列表里 = stale」这条判据（搜索结果不是存在性白名单）。裸 id + 回车直接添加（`lib` 的 `parseTargetId`/`targetPickerItems` 纯函数 + `autoHighlight` 让合成项置顶）。选择器用**单选** `ui/combobox.tsx` 组合出来（选中即 append + 清空输入），**不新增 `ui/` 组件、不在页面 import `@base-ui/react/*`**。源码形状由 `lib/probe-rule-targets.test.ts` + `lib/probe-rule-grid.test.ts` 钉住。**规则测试面板的测试回执同样是两区**：`正文：`（`probeRules.verdict.outputPreview`）渲染 `probeEchoPreview(result.test)` 给出的 `text`——与 `verdict` 的判定输入**同源**（同一次探测），且空判据与实际渲染的那串出自同一个函数（**单一判据**，渲染表达式不直接读回执字段），完整展示、可滚动、不裁剪，`<pre>` 的 `break-words` 保证长行不撑破紧凑事实列；`原始响应：` 沿用既有键 `probeRules.verdict.body`（值 = 原始响应）+ 原生 `<details>` **默认收起/隐藏**（同上：不惰性挂载，折叠不减少 DOM），展开后是解码前缀 + 二进制标注。**原文先解码再展示前 800 字符**：判据在 `lib/account-test.ts`——`decodedRawBody` 由账号测试弹窗与规则面板**共用**（承载还原），`probeBodyPreview`（解码 → 判二进制 → 截前 800）**只服务规则面板**（弹窗展示完整原文），base64 承载的文本（如无 Content-Type 的 SSE/JSON）解码后才可读；解不成 UTF-8 的二进制原文退回承载串并显式标注「Base64（二进制）」，**禁止把 base64 承载串当上游原文呈现**（spec probe-decl-classify D6）。
- **统计页「读缓存命中率」单点**：`pages/stats.tsx` 与 `pages/user/stats.tsx` 的 `hitRate` 共用 `lib/stats-cache.ts` 的 `cacheHitRate(input, cacheRead, cacheCreation)`——分母 = **输入 + 缓存读 + 缓存写**（`InputTokens` 落库是**净额**，gross 总输入必须补回缓存读/写；只写 `input + cacheRead` 会把缓存写凭空丢掉、命中率虚高），脏入参（负 / `NaN` / `Infinity`）**整体**归零而不是逐参钳制（逐参 `max(0,·)` 会让 `(-10,5,0)` 报 100% 满命中）。**禁止页面内联公式**：源码形状由 `lib/stats-cache.test.ts` 的 tripwire 钉住（剥注释后两页各恰 1 处 `cacheHitRate(`；`hitRate:` 的右值必须是裸 `cacheHitRate(...)` 调用、**与 `hitRate:` 同行**（多行调用即红）、**实参顺序为 `(input, cacheRead, cacheCreation)`**，括号外不得出现算术/三目算子，实参里的 `??` 不算；`chartConfig` 的 `hitRate: { … }` 作为判别器各恰 1 处），数值由同文件单测钉住（`node --test src/lib/stats-cache.test.ts`）。`pages/logs.tsx` 的「总计」**仍用自算式**（`input + output + cr + cc`，不读 `TotalTokens`）：新行与后端 `total_tokens` 相等，历史行则是 gross 求和（≠ 库内旧值）——这是**已知且接受的跨页差异**，别为对齐而改回读字段。
- **账号条件徽标**：账号用量弹窗的「探测条件」区块读 `GET /accounts/{id}/conditions`——`items` 是 `account_conditions` 的**批末快照**、`labels` 由 `probe_rule_state` **现算**（两者判据同源：同一 fresh 片段 = `probed_at` 非空 + 规则/身份代际双向 fencing），差异只来自时间窗：允许 ≤1 个探测 interval 不一致，且方向恒为 **labels 不旧于 items**（只并列展示 + 说明，不做前端对账、不当错误）。供应商面无该端点 ⇒ `enabled` 必须带 `!isSupplierScope`。label 一律 `key=value` 渲染，命中只体现为高亮边框（没有 label 独占颜色或措辞）；这里的 label 只由 fresh 状态格产生（规则停用/编辑后自动消失），阈值只在后端。

## 数据获取

- QueryClient 默认 `retry: 0`、`refetchOnWindowFocus: false`
- **日志分页不走 react-query**：自定义 `useCursorLogs`（components/use-cursor-logs.ts）键集状态机——cursor 链 + 已访页缓存 + 代际守卫防串台；仅两个消费者 pages/logs.tsx 与 pages/user/logs.tsx
- `keepPreviousData` 只用在**候选搜索**类下拉：`pages/logs.tsx` 的筛选候选（315-345 行）、`components/supplier/supplier-picker.tsx`、`pages/probe-rules.tsx` 的三维选择器、`components/model-list-input.tsx`（模板模型字段的价格候选，`sort=relevance` + 300ms 防抖）；主分页路径已弃用（旧 key 结果进旧 cache 槽，迟到响应不覆盖新键）
- **三种分页并存**（新页面先对后端确认是哪种）：limit/offset（模板/账号/组/用户）、cursor 键集（用量/错误日志，CursorPage<T>={rows,next_cursor}）、page/page_size（兑换码/价格/临时额度）
- Dashboard 轮询：overview 30s、users-top 10s

## 嵌入约束

`cmd/server/embed.go` 声明 `//go:embed all:dist`：`pnpm run build` 必须先于 `go build` 成功，否则二进制内嵌空 FS（服务可起但无 UI）。dist 目录列表被服务端刻意封禁。
