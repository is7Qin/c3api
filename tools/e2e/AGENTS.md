# tools/e2e — e2e harness（build tag e2e）

**定位**：端到端测试只测「真实二进制 + 真实 PG/Redis」。所有外部资源与进程生命周期归
共享 harness（`harness_*.go`），场景文件只写配置、请求与断言。新增 e2e 前先读
`.omo/plans/2026-11-27-e2e-harness-refactor-spec.md`（本地，不入 git）。

## 场景边界（boundary gate 机械守门）

场景 `*_test.go`（非 harness 白名单文件）禁止：

- exec 外部进程 / `go build` 被测二进制（server/fakeupstream 由 harness 起）；
- `CREATE/DROP DATABASE`、字面量 `-migrate`（建库与迁移唯一入口是 harness）；
- docker 调用 / 固定容器名 / 固定回环端口字面量（只允许 `127.0.0.1:0` 与 httptest）、
  固定 e2e 库名、计算型固定端口、场景自建监听（httptest 除外）；
- `cmd.Env = ...` / `os.Setenv`（子进程 env 由 harness deny-list 独占）；
- `t.Parallel`（e2e 串行）。

场景允许：`run.pg` / `run.redisClient` / `run.flushRedis`、in-process httptest 上游、
业务断言。需要 stop/start 基础设施的场景用 `e2eRunOptions{DedicatedServices:true}` +
`run.services.StopService/StartService`（不得出现 docker CLI 调用或 base 容器名）。

## 运行

```bash
# 前置：base PG/Redis（shared 模式）或 docker compose v2+（dedicated 模式）
docker compose -p deploy -f deploy/test-compose.yml up -d --wait
export TEST_DATABASE_URL="postgres://postgres:c3api@localhost:15432/postgres?sslmode=disable"
export C3API_REDIS_ADDR="127.0.0.1:16379"
export E2E_LOG_DIR=/tmp/e2e-logs   # 失败 artifact：gateway/fakeupstream/compose 日志

# 全套（单套件 × host；~5 分钟）。CI 同款命令：go test -tags e2e -count=1 -timeout 20m ./tools/e2e
go test -tags e2e -count=1 -timeout 20m ./tools/e2e

# 单场景（-run 过滤单 Test 也持套件锁；同一 host 同一时间只能有一个 e2e 套件）
go test -tags e2e -run '^TestBillingE2E$' ./tools/e2e -count=1 -v -timeout 900s
```

普通 test job（不带 `-tags e2e`）跑 assertion/boundary gate + 平台/registry 单测：
`go test ./tools/e2e` —— 修改 tools/e2e 任何文件后必须绿。该形态**没有** TestMain/套件锁，
可与正在运行的 e2e 套件并发（不同资源，见下节并发口径）。

## 并发口径与 host 级套件锁（spec §16，P1 fix3）

**口径（收窄后；取代早期「所有 e2e 可以并发」表述）**：

- **单套件 × host**：同一 host 同一时间只允许一个 e2e 套件（一个 `-tags e2e` test 二进制 =
  一个套件；`-run` 过滤单 Test 也持锁）。第二个套件**立即 fast-fail**，不等待/不重试/
  不静默 skip；退出码口径：**test 二进制 exit 2**（TestMain `os.Exit(2)`）/ **`go test` 对外
  报 FAIL、exit 1**（go test 归一失败码，脚本/CI 不得按 exit 2 断言）；同一 host 的多个
  worktree 共享同一把锁（锁在 OS temp）。
- e2e 与全量单测可并发（不同资源：单测 pgtest 克隆 + miniredis，不共享 e2e 唯一库/Redis
  逻辑库/端口）；单套件内场景仍串行（`t.Parallel` 禁令不变）；资源层仍按每 run 唯一 PG 库/
  Redis 逻辑库/动态端口隔离（见下节）。
- 该锁是 **spec §16 的资源边界裁定**，不是并发缺陷修复：两个全量套件进程级并发的卡死根因
  未完全定位（momus P1 review Important-1：双套件 >18min、registry 停在 resources_ready、
  CPU idle）；若日后要恢复全套件并发，需单独诊断并更新 spec，**不得只删锁**。

**实现**（`harness_suitelock.go` 判定逻辑 + `suite_lock_test.go` 的 `TestMain`）：

- 锁路径固定：`os.TempDir()/e2e-suite.lock/`（目录）；内容 `owner.json` =
  `pid/hostname/start/creation_time/exe/args`。
- **锁域 = OS 用户 × TEMP 根**（host 级字面保证的实际边界）：锁路径随 `os.TempDir()`
  （Windows `%TEMP%`、Unix `$TMPDIR`/`/tmp`），只有**同一 OS 用户且同一 TEMP/TMPDIR 根**才是
  「同一 host 同时只允许一个 e2e 套件」；不同用户或显式不同 TEMP/TMPDIR 的 shell 属不同锁域
  （各自 `e2e-suite.lock`），可绕过该保证。CI（单 runner 用户 + 默认 TEMP）与单用户本机满足
  契约；需要严格 host 级时改用 host-wide 目录（如 `%ProgramData%`/`/var/run`），当前不实现。
- 抢锁：`Mkdir` 原子独占。抢不到读 owner 判定——owner 活/状态不确定（含异 host）=> 打印
  「已有 e2e 套件在运行」+ 占用者明细并 `os.Exit(2)`（test 二进制退出码；`go test` 对外归一为
  FAIL/exit 1，同口径见上节）；owner 同 host 且**确定死亡**
  （`procAlive` + `procCreationTime` 优先，PID 复用安全）=> 保守接管（`Mkdir` `.claim`
  CAS 单赢家；陈旧接管标记 >2min 才允许删后单次重抢）；坏记录（缺 owner.json/JSON 损坏/
  字段缺失）一律**不接管**，报错要求人工确认。
- 释放：`m.Run` 结束后（panic 也经 defer）只删「仍属于本进程」的锁；进程被强杀时锁留在
  磁盘，下一个套件按上述死亡判定接管。普通 test job 不带 e2e tag => 无 TestMain/无锁。
- **强杀后 <2min 的旧 run 残留 = 期望语义（不是泄漏）**：owner 被强杀后，旧 run 的 registry
  记录/temp/PG 库/Redis 锁/专用栈会被「宁可泄漏不可误删」的 sweep 保守处理——age<2min 时
  一律**保留**，由**下一套件**启动期 sweep（age 超过 2min 后）回收；starting/services_up/
  spawning 状态更是一律保留（>24h 人工清，见下节「基础设施所有权」registry 保守策略）。
  强杀后立刻看到残留不要按泄漏上报或手工删，复跑一套即可验证归零。
- 手工清理（仅在确认无 e2e 进程运行时）：删 `%TEMP%\e2e-suite.lock`（Windows）/
  `$TMPDIR/e2e-suite.lock`（Unix）后重试；fast-fail 错误信息里带锁目录绝对路径与占用者。
- 注意：`go test -tags e2e -run '^$' ./tools/e2e`（编译/空跑检查）也会短暂持锁；纯编译检查
  用 `go build -tags e2e ./tools/e2e` 或 `go vet -tags e2e ./tools/e2e`。

## 资源隔离（每 run）

- **PG**：`newE2ERun` 在 `TEST_DATABASE_URL` 上新建唯一库 `c3api_e2e_<hosthash>_<pid>_<nano>_<rand>`，
  cleanup `DROP DATABASE ... WITH (FORCE)`；绝不 drop 非 `c3api_e2e_` 前缀库。
- **Redis**：逻辑库 `1..15` 预留文件（`os.TempDir()/e2e-redis-db-<n>.lock`）整个 run 持有；
  **禁止设置 `E2E_REDIS_DB`**——它只用于手动单 run 调试（1..15、写 registry
  `manual_override`），CI 与并发验收禁止。
- **端口**：server/fakeupstream/专用栈全部动态；场景不允许端口字面量。
- **构建/迁移**：每 run 只 build 一次（server+fakeupstream），run 级 lazy migrate 只执行一次
  （首个常驻 gateway 前）；`ExpectExit` 不能作为首个 gateway。
- **写→生效等待**：`waitSnapshot(t, env)` 以「发布计划 generation 静止」为判据
  （`GET /routing/plan` 的 `generation` 静止 `snapshotQuietWindow`，期间 `/ops/workers`
  任一快照 `last_error` 非空立即失败），**禁止**改回固定 sleep。`/ops/workers` 的
  `snapshots[].last_reload` **不随管理面写前进**（模块 Reload 由 invalidate 去抖器直调、
  不经过 snapshot.Registry），别拿它当收敛信号；等待对象必须是**紧随其后发请求的实例**
  （主 gateway 停机后仍对 `env` 等待 = 连接拒绝，见 billing 场景 11/12）。
- **temp/log**：`os.TempDir()/e2e-run-*`、`E2E_LOG_DIR`（或 `os.TempDir()/e2e-logs`，
  不随测试进程结束删除，失败 artifact 可收）。

## 基础设施所有权

- shared（默认）：只读 base PG/Redis，隔离靠唯一库/逻辑库；`StopService` 必须返回错误。
- dedicated（`DedicatedServices:true`）：`testdata/dedicated-compose.yml` 渲染成本 run 的
  自包含 compose 副本（唯一 project `e2e-<uuid8>`、预分配显式宿主端口、healthcheck）。
  `docker compose stop/start` **保端口**（空 HostPort 每次 start 会重新分配，故 harness 渲染
  显式端口并在 start 后校验映射）；cleanup 用 `down -v`。共享 base 永不被 mutate。
- registry：`os.TempDir()/e2e-registry/run-<uuid>.json` 先写、state 机 与 child_pids 原子更新；
  kill -9 后下一次 run 的启动期 stale sweep 会强杀孤儿（Windows Job Object
  KILL_ON_JOB_CLOSE / Unix 进程组）再回收库/锁/专用栈；保守策略：活 PID/不确定/异 host/
  坏记录/starting|services_up|spawning 状态一律不回收（宁可泄漏不可误删，>24h 人工清）。

## CI job（.github/workflows/ci.yml 的 e2e）

- `fetch-depth: 0`（assertion/boundary gate 依赖 BASE commit，strict 模式不允许 skip）；
- `docker compose -p deploy -f deploy/test-compose.yml up -d --wait` 起 base；
- env：`TEST_DATABASE_URL=...:15432/postgres?sslmode=disable`、`C3API_REDIS_ADDR=127.0.0.1:16379`、
  `E2E_LOG_DIR=$RUNNER_TEMP/e2e-logs`；
- `go test -tags e2e -count=1 -timeout 20m ./tools/e2e`，job `timeout-minutes: 35`；
- 失败：base compose logs + `E2E_LOG_DIR` upload-artifact；`always` 执行 compose down -v。
- dependabot 分支拿不到 secrets → ci.yml 的 test/e2e job 跳过，dependabot-ci.yml
  （`pull_request_target`）负责其 test（checkout 同样 `fetch-depth: 0`）。

## 单进程全套（CI 形态）与分钟边界竞态（P1 fix2）

- **CI 形态 = 单命令单进程全套**：`go test -tags e2e -count=1 -timeout 20m ./tools/e2e`
  （7 个业务 e2e 同进程串行）。**不改为逐 Test 独立进程**——独立进程只降低分钟边界
  竞态的触发概率，不消除 Test 内/产品视图内的竞态，还会掩盖真实缺口（诊断报告结论）。
- P1 fix2 只做**测试侧结构性修复**（不弱化/不删断言、不用 sleep/重试掩盖）：
  `TestIntelligentRoutingE2E` 的 4a→4b 收敛链把两个质量镜像分开等待与断言
  （见 `routing_e2e_test.go` 文件头「双镜像读/等待原语」）：
  - 镜像 A（durable）= `routing_quality_fact` 全时段、5s 级落库 → 只断言累计样本量；
    等待原语 `rtWaitQualityPredicate`。
  - 镜像 B（plan/窗口）= `[M-5m, M)` settled 分钟 + live 分钟、PG 半部每分钟才刷新、
    primary 还叠加 TTFT/区间带 → 只断言当前决策面；等待原语 `rtPlanPrimarySettledTry` /
    `rtPlanPrimarySettled`（连续两次非空且相同才算稳定）。
  - 4a 收敛门改为「durable ≥2 候选 n>=30」+ plan primary 稳定；4b(i) 轮询前有界等待
    primary 稳定，且**绝不在 leaders=[] 时进入 leader 交叉确认轮询**（该条件数学恒假，
    P1 全套 #1 的 300s 必超时就是此形）；leaders 为空时按编译语义「无 primary ⇒
    bp=10000 100% explore」分派到免交叉确认注活路径。
  - 4b(ii) 恢复后「全员协同」轮询每轮发 10 个 keepalive（与其它阶段同节奏）触发
    quality influx → PG flush → `RequestCompile`，预算 180s（≥3 个分钟边界），失败消息
    带 candidates/degraded/durable/window5m 计数。
- **产品侧 backlog（不在 e2e 内改生产代码）**：windowed quality provider 的 PG settled 半部
  只在 evaluated minute 前进时刷新（`internal/scheduler/quality_provider.go`），而刚 flush
  的分钟行会从 live 半部消失（`internal/quality/live_window.go`）——存在分钟级**可见性
  空洞**：该分钟在 M 内既不在 live 也不在缓存的 PG 里，编译视图瞬时少一个 bucket。
  修复方向（诊断 §4-B）：live source 增 flush watermark/epoch（watermark 前进即局部刷新
  settled），或 PG 窗读扩到 `[M-5m, M]` 并按 minute label 用 settled∩live 去重；并加
  「M 前进后 1s 内完成 bucket flush，随后编译仍看到该分钟」的回归测试 + ops 诊断面
  （SettledBoundary/live 分钟集合）。在此之前 e2e 用两镜像分离写法规避，不得把该抖动
  记成测试 flaky 或加 sleep 掩盖。

## 断言基线（防漂移）

- `testdata/assertion_baseline.json` 由 BASE/source commit **机械生成**：per-Test require 计数 +
  归一化 AST 指纹 multiset + t.Fatalf 计数；gate 用 `git show <source_commit>` 重算比对，
  同 commit 改 baseline 会红。
- 更新规则：**baseline/白名单变更必须单独 commit + 人工 review**（committed gate 的固有极限：
  同一 commit 同时改 gate 源码白名单 + 删断言可绕过）。重生成：
  `E2E_BASELINE_WRITE=1 go test ./tools/e2e -run TestAssertionBaselineGenerate`；
  `E2E_BASELINE_DUMP=1` 打印 per-Test 指纹/表达式供人工核对。
- 断言删除/改写白名单唯一事实源是 gate 源码 `assertionAllowedRemovals`（JSON 必须逐项一致），
  只允许作用于场景 `*_test.go`（harness/gate 文件不得自我豁免），每条须附 BASE evidence 且与
  被移除断言调用相关；「明显恒真/不可达补偿」会被反空断言/不可达检测拦下。
- **期望值换算 = 改写，必须登记**：金额单位切片（spec money-unit-scale）把
  `TestBillingE2E` 的 16 条期望值 ×10000（`$10` 余额 1,000,000 → 10,000,000,000 单位、
  `cost 250` → `2,500,000`），断言体与语义一字未动但字面量进 AST 指纹 ⇒ 全部登记在
  `assertionAllowedRemovals`（gate 源码注释里逐条说明）。**基线本身不重生成**
  （`source_commit` 仍是 BASE、`tests` 面逐字节不变，重生成只多出白名单段）——下次改
  单位/改价先问「这条期望值是从哪来的」，再决定「改场景」还是「登记改写」。
- 反空断言检测是「明显恒真兜底」，不宣称机械完备；新增断言请写成有期望值的 require。

## 已知残余与人工清理（不宣称完备）

- **boundary gate 停在字符串字面量层**（P0 r2 Minor-1，P1 fix3 记录 deferral）：固定端口
  字面量与「字面量直接拼接/Sprintf」已拦，但拆主机（`"127.0."+"0.1:18094"`）与
  `fmt.Sprintf("%s:%d", ...)` 的**常量折叠型**构造仍是已知 GREEN 残余（AST 常量折叠未做，
  P2 backlog）。能力面兜底：场景**自建监听**（`net.Listen*` / `*.ListenAndServe*`）已被同一
  gate 机械禁止，故残余是「常量构造的端口字面量」而非真实外部资源能力。
- **不可达补偿/反空断言同属「明显项兜底」**（P0 r2 Minor-2）：只覆盖字面 `if false` /
  `for false` / 同 block 无条件 return|panic 之后的断言；**常量折叠型恒假**（如
  `const f = false; if f {`）未覆盖，不宣称机械完备。新增断言仍须写成有期望值的 require。
- **registry Redis 锁 owner 不匹配**（P0 r2 Minor-3，本 fix3 已同步 `harness_registry.go`
  :16/:790 注释）：行为是「保留记录 + 保留锁 + 返回可重试 error（下次 sweep 重试）」，不是
  只 warn；孤儿索引不会失去追踪。
- **真 GitHub Actions e2e job 未运行**：本机 CI 形态（同 compose + 同命令）已多轮 PASS，但
  Linux runner 上的 compose 版本/--wait/fetch-depth:0 strict gate 仍待 owner push 后首跑核对。
- **P1 fix2 的 4b 安全网未自然触发**：`leaders=[]` → 100% explore 分派、4b(ii)
  keepalive+180s 两条兜底在 12 次自然样本（7 单跑 + 5 全套）中未进入；覆盖为代码审查 +
  历史失败形态映射，P2 可用确定性注入/合成 plan 让两分支至少各触发一次（不改成 skip/retry）。
- **legacy 固定库残留（人工清理，不自动 DROP）**：base PG 仍有旧 harness（P0/改造前）产物
  `c3api_e2e`、`c3api_request_patch_e2e`、`c3api_routing_e2e`、
  `c3api_routing_multi_e2e`、`c3api_supplier_e2e`。新 harness 每 run 唯一库是
  `c3api_e2e_<host>_<pid>_<nano>_<rand>` 且 registry/sweep 只回收有 run 记录的同前缀库；
  这些固定库**没有 owner/run 记录**、无法证明归属（可能含人工调试数据），且
  `DROP ... WITH (FORCE)` 会踢掉任意连接 => 按「宁可泄漏不可误删」**不自动 DROP**。
  确认无业务/调试用途后人工清理：

  ```bash
  docker exec deploy-db-1 psql -U postgres -d postgres \
    -c 'DROP DATABASE IF EXISTS c3api_e2e' \
    -c 'DROP DATABASE IF EXISTS c3api_request_patch_e2e' \
    -c 'DROP DATABASE IF EXISTS c3api_routing_e2e' \
    -c 'DROP DATABASE IF EXISTS c3api_routing_multi_e2e' \
    -c 'DROP DATABASE IF EXISTS c3api_supplier_e2e'
  ```

## 边界与取舍

- **只支持单机**：e2e PG/Redis 与测试进程必须同 host；异 host registry 记录永不自动回收
  （人工清）。Redis 逻辑库上限 15 个并发 run，但套件锁下同 host 实际是单套件串行（15 为
  历史/理论并发上限，非当前契约）。
- **性能 1.3x 仅报告验收**（对比 06e21762 的 6 e2e 中位 294.77s），不进 CI 硬时间门禁；
  CI 只做功能 PASS。每 run 构建一次、无新增 sleep。
- 不改生产代码/config schema；不新增外部 Go 依赖；testify 只用 `require`。

## 场景清单增量（gemini 原生直通）

- `gemini_native_e2e_test.go`（`TestGeminiNativePassthroughE2E`）：真实二进制 + 真实桩
  进程对上 gemini 客户端面——`alt=sse` 帧数/末帧 `finishReason`+累计 usage、
  `:countTokens` 的确定性 `totalTokens` 与**零 usage 行**、`X-Goog-Api-Key` 与
  `Authorization` 等价、桩注入 400 的 google 信封与 `:countTokens` 原文透传。
- 「零 usage 行」用**同 user 分片队列 FIFO** 证明（countTokens 之后再发一次计费调用，
  等它的行落库后总数仍等于预期 ⇒ countTokens 若曾排队也早已落库），**不加 sleep**；
  同理所有落库等待走 `pollUntil`。
