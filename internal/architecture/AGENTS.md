# internal/architecture — 依赖图门禁（本仓库最重要的结构性约束）

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件讲**门禁机制本身**：
> 它钉什么、怎么加债、为什么你必须先读它再动 import。

## 一句话

`importgraph_test.go` 把「哪个包可以 import 哪个包」写成**显式 allow 矩阵 + 债务账本 + 指纹**，
在 CI 里机械执行。它**不是**碍事的测试，是这个仓库保持分层不腐化的唯一手段。

## 两本硬规则（零豁免）

1. **`pkg/*` 不得 import 任何 `internal/*`**。连 legacy 账本都登记不进去
   （`checkEdges` 的 `isHardRuleEdge` 分支直接判 `kindHardViolation`；`TestImportGraphProduction`
   还有 `require.Falsef(t, isHardRuleEdge(e), "pkg/* -> internal/* 不允许登记 legacy")`）。
   理由：`pkg/` 是可复用层，反向依赖 `internal/` 就失去了可抽出的意义。
2. **未知包默认拒绝**。新包不会因为"没写规则"而放行——它落到 `leafRule`
   （只允许 `internal/domain` / `internal/credential` / `internal/worker` / `pkg/`）。
   新包**必须显式声明**层级。

## `judge()` 的精确语义（改矩阵前必读）

位置：`importgraph_test.go:153-184`。

| 机制 | 行为 | 易踩的坑 |
|---|---|---|
| `ruleFor(pkg)` | 取 **`from` 前缀最长命中**的那条规则（`:146`） | `internal/ent` 与 `internal/ent/schema` 是**两条独立**规则；顺手改前者不影响后者 |
| 未命中 | 才用 `p.fallback`（= `leafRule`，`:232`） | — |
| 命中后 | **fallback 完全不生效**（`:168-173`） | 裸规则（无 `to`）会让该包**所有边被拒**。零内部依赖的包能"碰巧"工作，但那是运气，不是声明 |
| `matchesAnyPrefix` | 遍历 `r.to`（`:217-224`） | **`to: []string{}` 使所有边被拒**（空切片零次迭代）——这正是"叶子包"的正确写法 |
| `matchesPrefix` 两副面孔 | 无尾斜杠：`pkg == prefix \|\| HasPrefix(pkg, prefix+"/")`；**有尾斜杠：纯 `HasPrefix`** | ⚠ 带尾斜杠的前缀**不命中自身**。`"internal/ent/schema/"` 命中零个包（叶包无子包）⇒ `TestImportGraphPrefixHygiene` 红 |
| allow vs legacy | **allow 优先**：`judge` 通过就 `continue`，legacy 根本不被看到（`:1145-1148`） | 见下节 |

## 加债的四步（缺一不可）

```go
// productionLedger / testLedger / externalTestLedger 的 debt 区
{"internal/from", "internal/to", "为什么要欠这条债 + 什么时候还", phaseP4},
```
1. **单独提交**（不要混在功能 PR 里）
2. 登记 `legacy{reason, phase}`。`reason` 必须写清**为什么**、`phase` 只能是 `P2/P3/P4/P6`
   （`validNarrow()`，`:824-830`）
3. **同步调大 `debtMax`**：`len(l.debt) != l.debtMax` ⇒ 精确相等，`:808-814`
4. 在评审里说明理由

⚠ **不要**顺手把 legacy 边同时写进 allow 的 `to`：`checkEdges:1166` / `:1229` 会在"legacy 边变成
allowed"时报 `kindRedundantLegacy` **变红**（"该边已符合目标方向，删除该条并把上限减 1"）。
清债时要**同时**删账本行并把 `debtMax` 减 1。

## 三本账，别搞混

| 账 | 口径（`go list` 的哪个字段） | 谁消费 |
|---|---|---|
| `productionLedger` | `Imports`（生产） | `TestImportGraphProduction` |
| `testLedger` | 同包测试 `TestImports` | `TestImportGraphTestWidening` |
| `externalTestLedger` | 外部测试包 `XTestImports` | `TestImportGraphExternalTestWidening` |

**测试侧的跨层依赖不在债务账里**，走 `testFixtureAllow`（`:513` 附近）——它是**夹具白名单**，
通过 `policy.widened(testFixtureAllow)` 同时加宽 TestImports 与 XTestImports 口径。
条目形如 `"internal/server"`，**上方必须写一段注释**说明"测试要真实装配什么、为什么生产不需要"。
既有先例：`internal/testsupport/`、`internal/ent/`、`internal/db/migrate`、`internal/repository`、
`internal/rulepersist`、`internal/sdkbridge`、`internal/server`、`internal/billing`、`pkg/`。

⚠ **`testOnly = 测试 import − 生产 import`**（`TestImportGraphTestWidening`）。所以一条
"生产与测试共用"的边，若生产侧登记在 `productionLedger`，删掉那行的**瞬间**测试侧就暴露出来 ⇒
必须同时确认测试侧该走 `testFixtureAllow` 还是 `testLedger`。

## 指纹

`allowMatrixFingerprint`（`:658` 附近的 const）是整张策略（`allowRules` + `leafRule`）
规范化后的 sha256。`policyFingerprint`（`:683-700`）**只哈希矩阵，不哈希账本**。

⇒ 判据只有一句：**矩阵动了指纹就变，删债不动矩阵则不变**。
- 只删一条债 → 指纹**不该**变
- 加/改任何 `to`/`deny`/`all` → 指纹**必变**，必须更新常量并在提交信息里说明理由
- **不要预写指纹值**：落地后跑测试拿报错里的 `actual` 再填

另有 `allMax = 5`（`:665`）：`all: true` 的规则条数精确相等、只许改小。
`all: true` 是最危险的放宽方向，新增必须说明为什么不能用 `to:` 白名单。

## 中立叶子包（本轮确立的范式，R2-a / P4-c-2）

当**值类型层**需要一个类型、而另一个实现层也还需要时，把它下沉成**只依赖 stdlib 的叶子包**：

```go
// allowRules 里
{from: "internal/modelmap", to: []string{}},      // 显式空切片
{from: "internal/identityenv", to: []string{}},
```
- 写**显式 `to: []string{}` 而不是裸规则**：语义相同（叶包不依赖任何内部包），但将来有人往
  里加 import 时得到的是这条规则**明确的拒绝**，而不是被 `leafRule` 顺手放行 domain/credential/pkg
- `domain` 侧留**类型别名** `type X = pkg.X`（不是新类型、不是包装），消费方零改动
- 已有先例：`internal/modelmap`、`internal/identityenv`、`pkg/egressapi`、`internal/storeerr`、
  `internal/paymenterr`、`internal/qualitymodel`、`internal/loadport`、`internal/identityfence`、
  `pkg/headervalid`、`internal/pricingresult`、`internal/codexproto`
- 最新一例（request_patch）：头 wire 判据从 `pkg/httpx` 下沉为 `pkg/headervalid`——`internal/domain` 想调两个纯函数，
  不能为此 import 整个 `net/http` 传输装配；矩阵只给 `internal/domain` 的 `to` 加 `pkg/headervalid`（替换原 `pkg/httpx` 边），
  并登记一条显式空 `to` 的 `pkg/headervalid` 规则（`pkg/*` 由硬规则短路，这条是声明式意图）。指纹随矩阵变更，见 archfix 报告。
- 最新一例（P6-1）：`internal/pricingresult` 装价格手动同步/预览的**结果值**与 `FetchError` 错误**类型**，
  让 handler 驱动价格同步而不必认识 pricing 的 fetcher/repo/settings/cron/worker 实现面；消费方用
  `errors.As` 认类型而非认实现方的哨兵变量名。
- P6-2 一例：`internal/codexproto` 装 codex 协议的**纯解析**（`DeriveAccountID`，JWT claims →
  `chatgpt_account_id`）与用量查询失败的**分类类型**（`Error{Kind, Err}`），让 handler 解 account id、
  认用量错误而不必 import `sdkbridge`（该包实测 305 个传递依赖）。
  ⚠ **禁止** `internal/codexproto` import 任何 `internal/*` 或 `pkg/*`——尤其禁止"薄包 sdkbridge"：
  实测 `go list -deps codex-sdk` = 218 个包，一旦薄包，`to: []string{}` 不再成立、中立叶子失效。
  ⚠ JWT 解析在此是**两份实现**（本包 + 第三方 `codexsdk.AccountIDFromToken`）；
  「两份必须语义一致」由 `internal/codexproto/codexproto_test.go` 的 `TestDeriveAccountIDMatchesSDK`
  逐用例对照钉住。这条对照测试是**承重结构**：删掉它，两份实现就可以静默分叉。

### 证明"别名 vs 新类型"必须用无转换赋值

```go
var _ pkg.T = T{}          // ✅ 拦住漏 '='
var _ = pkg.T(T{})         // ❌ 假绿：defined type 与底层类型之间恒可转换
```
**实测**：named type（漏 `=`）**且**在跨包边界补一处转换后，整棵树只有这条赋值断言能拦下——
`go build` 全绿。所以这类断言文件是**承重结构**，不是装饰。

## 源码形状门登记表（AST / 文本锚，跨包不变量）

`importgraph_test.go` 只看得见**包级**依赖边。有一整类不变量在包级图上不可见——「唯一实现」
「锁序锚点」「热调用点/短路形状」——它们由**源码形状门**机械钉住（解析 AST 或文本锚，
不连库、不看行号、按函数边界定位）。本目录的 `payer_write_site_gate_test.go` /
`sentinel_single_source_gate_test.go` / `rulepersist_edge_test.go` 是跨包门；P3 之后
**必须知道的全部形状门**如下（新增写路径/热路径时先读对应那一行的「守什么」）：

| 门 | 位置 | 守的不变量 |
|---|---|---|
| `importgraph_test.go` | 本包 | 包级 allow 矩阵 + 债务账本 + 指纹（本文件主文） |
| `payer_write_site_gate_test.go` | 本包 | **`usage_logs.payer_kind/payer_id` 全仓只有一个出生落值点**（`proxy.logWithCtx`）：声明/赋值/取址三类形态精确相等；结算侧永不重解析（K2）。行为门抓不到「同值第二写点」，故用 AST 卡 |
| `sentinel_single_source_gate_test.go` | 本包 | 错误哨兵单源（同一语义只许一个哨兵定义，禁止跨包复写文案） |
| `rulepersist_edge_test.go` | 本包 | `internal/scheduler` 生产侧**不得** import `rulepersist`（`testFixtureAllow` 放宽了测试侧，矩阵看不见，必须独立读 import 块） |
| `internal/repository/settle_org_lock_order_internal_test.go` | repository | **org 结算语句锁序形状**（K7′）：`org_lock_anchor AS MATERIALIZED … FOR KEY SHARE` 必须在 `budgeted` 之前、依赖 `wallet_pre`、且被 `budgeted` 恒真依赖；桶键 `payer_id % $2 = $3` + 白名单 `payer_kind='org'`。删任一锚 = `settle × ReplaceOrgMembers` 确定性 ABBA（真库 40P01） |
| `internal/repository/org_repo_lock_order_test.go` | repository | P1 替换写（members/grants）**第一条语句**必须是 `lockOrganization`（`organizations FOR UPDATE`），且该语句只许有这一次调用 |
| `internal/service/org_fund_lock_order_test.go` | service | **资金写事务有三种锚点形态**（P4 起）：`orgFundPolicyTx`（事务首语句 `LockOrganization`）与 `orgFundWalletTx`（**不得**调 `LockOrganization`，钱包先行）与 `orgFundTransferTx`（转账；**不得**预锁 organizations，首锁由 `repository.TransferOrgFunds` 落成 `org_wallets → organizations FOR KEY SHARE`）。入口→形态是**表驱动判据**（`orgWriteEntryForms`）：每个写入口恰一次目标封装 + 零次其它形态，且「调用事务封装的 service 函数集合 ≡ 表键集合」（新增写入口必须登记）。禁止第四种锁序；`orgWalletWrite` 只是钱包分派器（不自开事务） |
| `internal/service/org_primitive_gate_test.go` | service | **primitive ↔ wrapper 配对**（P4）：每个 TxStore 组织写原语只许出现在语义对应封装的**入口闭包**里（`orgWrapperAllowedPrimitives`；转账原语进 policy 闭包 = O-first 246/500 40P01，成员写进 transfer 闭包 = M→O ABBA），封装**实现体**闭包另表（只许首锁锚）。错配在编译/单事务语义上都正常，只有并发死锁罚 |
| `internal/proxy/pipeline_shortcircuit_gate_test.go` | proxy | **`EffectiveMultiplier` 在 pipeline 恰一个调用点且必须在 `if needMult` 分支体内**（K13 短路：健康用户零额外调用；放进实参位 = 急切求值，全包行为测试仍绿） |
| `internal/billing/effective_multiplier_call_sites_test.go` | billing | `EffectiveMultiplier` 的**热调用点点集**冻结（BASE 两处：计费盖章 + 402 预检），多一处就是绕过快照的热路径 |
| `internal/billing/effective_multiplier_inline_shape_test.go` | billing | `EffectiveMultiplier` 的 inline 形状（包装可内联、慢体 `//go:noinline`；形态退化会让两个热调用点变成真实 CALL） |
| `internal/service/write_surface_gate_test.go` | service | **`Service` 全部导出方法的显式允许集**：新增/删除/改名任何导出方法都必须有意改表——它同时是"薄封装门"：禁止为透传某个仓储原语而偷偷加一个 Service 方法，新写面必须登记语义与失效义务 |
| `internal/proxy/credential_channel_gate_test.go` | proxy | 凭据分发只许 `credential.ChannelOf`（禁止 `IsCodex`/`IsBPS` 判定与类型字面量散落调用点） |
| `internal/proxy/egress_call_sites_gate_test.go` / `relayws_call_sites_gate_test.go` | proxy | 出站调用点点集（改 request_patch 接线必须同步） |
| `internal/proxy/usage_tuple_gate_test.go` | proxy | 每个 `usageTuple` 字面量必须同时带 `calls:`/`tools:`（宿主工具计数口径） |

**加新形状门的三条纪律**：① 判据按**函数/结构边界**或文本锚定位（行号门必假红）；
② 先写一条**变异验证**证明门非空转（改坏实现 → 门红 → 还原 → SHA256 一致），把变异写进
提交/报告；③ 门禁自测文件必须在「改坏就红」的意义上可执行——不要写"断言源码里存在某个
字符串"这种同义反复（除非字符串本身就是冻结契约的逐字锚）。

### P4 授权快照锚点（与上面的锁序锚点无关，别混）

owner-only 授权面（`/api/user/org/*`）的读侧事实是 `auth.MembershipSnapshot`：
**独立 `atomic.Pointer[map[int64]auth.OrgMembership]`**，语义是「零值 = 拒绝」（`RequireOrgOwner`
对未装载/非 owner 一律 404）。三个结构性约束（P4 设计评审 §1.3 / D2）：

1. **不进 `domain.UserSnapshot`**：那个快照会被 `service/user.go` 与 `proxy/auth.go` 的
   reload **整包替换**（`a.states = u` 换引用）——成员资格塞进去必然在第一次用户快照刷新时
   静默丢失（全 owner 404）。成员资格因此是**第二个原子指针**，只是与用户快照共用同一把
   `Auth.Reload` 的装载/发布时序。
2. **发布点唯一**：装载（`LoadOrgMemberships`，SQL 里 `status='active'` 过滤）→ 发布
   （`proxy/auth.go` 的 `a.orgMembers.Store(orgFacts)`）都在 `Auth.Reload` 内；装载失败
   保留上一份成功视图（fail-closed 的旧值，绝不 Store 空表）。这条生产接缝由
   `internal/proxy/auth_membership_test.go` 钉住（纯单测 + 真库：owner 200 / 非 owner 404 /
   removed 404 / nil loader fail-closed），**不要**再用 server 级夹具里手工灌的
   `auth.MembershipSnapshot` 替身证明这条链路。
3. **写命令仍要事务内二次校验**（`tx.LockOrgOwner`）：快照允许 stale 到下一次成功 reload
   （auth-sync 兜底 60s），授权不能只靠它。

`OrgScope` 的零值=拒绝是**类型层**事实（字段未导出 + `ok` 只由 `orgScopeFor` 置位，
`TestOrgScopeOnlyConstructedInAuth` 拦外部复合字面量），不依赖上面任何装载时序。

## 验证

```bash
go test -count=1 ./internal/architecture/                                  # 全套（最快 ~3s）
go test -count=1 -run TestImportGraphProduction ./internal/architecture/    # 生产侧
go test -count=1 -run TestImportGraphAllowMatrixFingerprint ./internal/architecture/
go test -count=1 -run TestImportGraphPrefixHygiene ./internal/architecture/  # 前缀拼写
```
