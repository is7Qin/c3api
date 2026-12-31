// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// G1 + V0：数据面 → 契约（internal/api）的消费面门禁（spec 2026-11-23 P3b §2.5）。
//
// 单钉「scheduler.Selection 引用 == 0」是最危险的绿：扫描面一旦静默缩小（改目录、
// 改后缀、把文件挪进子包），零引用不证明任何事。所以本门禁同时钉三个锚点：
//
//	① 扫描文件数（精确相等，只许同提交调整）；
//	② 契约形参位点（api.Selection 出现次数）——V0 的下限 >= 84 防「契约定义了没人用」；
//	③ Release 调用点（V0 下限 >= 33）——防句柄定义了没人调。
//
// 判据与自测同住一个文件：只有一个 checkDatapathContract，自测矩阵与实仓扫描都调它，
// 不另写一套「看起来等价」的规则。

const (
	// 实仓基线（P3b 提交 2，da139cc9 + 契约改写）。数字必须与扫描面同源：
	// 迁移后改动调用面 ⇒ 同提交更新这里，diff 里看得见。
	//
	// 为什么是精确相等而不是下限：spec 写「文件数 >=55、契约位点 ==84」，实测
	// 非测试源 **54** 个文件、**86** 个契约位点（brief 的 55/84 各差一个）。
	// 精确相等是更紧的钉子：扫描面缩小、文件增删、符号改名都会红。
	// P3（request_patch HTTP 数据面）新增非测试源 request_patch.go（helper +
	// 限频 WARN + 脱敏）；同时新增 6 个 api.Selection 位点（patchOf / formatPatchFor /
	// headerDecorator / bodyPatch / upstreamKeyOf / warnBodyPatchFailure）。
	// P4（request_patch WS 数据面）未新增源文件，request_patch.go 追加 2 个
	// api.Selection 位点（wsHeaderDecorator / wsClientFrameHook）⇒ 92 → 94。
	// P5（probe 数据面）把 request_patch 的头/体执行核心抽到 internal/domain
	// （RequestPatchHeaderDecorator / ApplyRequestPatch 等，proxy/probe 共用），
	// request_patch.go 的 patchOf / formatPatchFor 两个纯投影 helper 随之删除、
	// 换成 1 个 upstreamOf（Selection → *domain.TemplateUpstream）⇒ 94 → 93。
	// 文件数不变（probe 的新 helper 在 internal/probe，不属本包扫描面）。
	// 分组级 service_tier 强制覆盖（数据面）：新增非测试源 service_tier_force.go
	// （唯一决议函数 + 延迟判据）⇒ 文件 55 → 56；首帧唯一预处理点
	// prepareWSFirstFrame 新增 1 个 api.Selection 形参位点（93 → 94）；延迟 policy
	// 的 reject 落点新增 1 处 HandleOrDetached().Release()（句柄调用 50 → 51、
	// Release 38 → 39）。
	// 宿主工具计费性能精化（spec 2026-11-29 §4.10）：新增非测试源
	// responses_frame.go（帧分类器唯一实现，纯字节判据、不碰 api.Selection/句柄）
	// ⇒ 文件 56 → 57；契约/句柄位点不变。
	// gemini 客户端面（spec gemini-client-chat §4.4/§4.2）：新增非测试源
	// gemini.go（鉴权归一 + body 预处理 + 帧编码）与 errors_envelope.go（格式感知
	// 信封的唯一写出层）⇒ 文件 57 → 59；两者都不碰 api.Selection/句柄，契约/句柄
	// 位点不变。
	// gemini 原生直通（spec gemini-native-passthrough §5.1 S1）：新增非测试源
	// caller_gemini.go（原生直通调用器 + 唯一记录点）⇒ 文件 59 → 60；它带 3 个
	// `*api.Selection` 形参位点（Call / geminiNativeBaseOutcome / reportGeminiOutcome）
	// ⇒ 契约位点 94 → 97。租约释放仍走 pipeline 既有的 finish（caller 不直接持有
	// 句柄）⇒ Release/句柄位点不变。
	// gemini S2（spec gemini-native-passthrough §5.4）：新增非测试源
	// gemini_models.go（models.list / models.get）⇒ 文件 60 → 61。它只读调度器快照
	// （与 /v1/models 共用 models.go 的 lookupGroupModels），**不碰 api.Selection /
	// 句柄** ⇒ 契约/Release/句柄位点不变；`:countTokens`（S2 第一半）落在既有
	// caller_gemini.go 内，用 `defer leaseGuard(sel)`（既有函数，不新增形参位点）。
	// P6 修复轮（B-I3）：`reportGeminiOutcome` 与 `reportChatOutcome` 的逐行同构体抽成
	// 共用 `reportFormatOutcome`（caller_chat_outcome.go，带 `format` 形参）⇒ 新增 1 个
	// `*api.Selection` 形参位点（97 → 98）；两个薄包装各自仍带 1 个位点，故净增 1。
	// 不新增文件（共用体落在既有的 caller_chat_outcome.go）⇒ 扫描文件数仍 61；
	// 租约/句柄调用面零变化。
	// backlog-cleanup-2 S1（`:countTokens` 走 failover 骨架）：新增
	// `geminiCountTokensAttempt.call`（`caller_gemini.go`，`upstreamAttempt` 的
	// `call` 单方法）⇒ 再 +1 个 `*api.Selection` 形参位点（98 → 99）。attempt 只读
	// `sel`（凭据/模板/租约都由骨架持有），不新增 `...HandleOrDetached()` 调用、
	// 也不持有句柄 ⇒ Release/句柄位点不变；首个 sel 的释放仍是入口的
	// `defer leaseGuard(sel)`，每跳由骨架自己 Release（既有两个位点不变）。
	// 不新增文件（attempt/sink 都在既有的 caller_gemini.go）⇒ 扫描文件数仍 61。
	// A/B 修复轮（阻塞 2）：`geminiCountTokensAttempt.call` 的三个终态出口各补一次
	// `sel.HandleOrDetached().Release()`（并发槽归还；首跳仍由入口的 `defer
	// leaseGuard(sel)` 兜底，`Release` 幂等 ⇒ 重复是 no-op）⇒ Release 位点 39 → 42、
	// 句柄调用 51 → 54。形参位点不变（attempt 本来就是唯一读点）⇒ 契约位点仍 99；
	// 无新文件 ⇒ 扫描文件数仍 61。
	// sse-predelivery-failover（切片 2）：新增非测试源 stream_delivery.go（已提交
	// wire 的交付视图 responseDelivery + 本跳写会话 dispatchWrite + 已提交
	// 错误面写出助手）。它**不碰 api.Selection /
	// 句柄** ⇒ 契约/Release/句柄位点不变；仅扫描文件数 61 → 62。
	// sse-predelivery-failover P6 修复轮（B1）：交付事实经窄可选接口传入 Responses
	// 车道——新增 `deliveryAwareCaller.CallWithDelivery`（接口方法）、dispatch 助手
	// `callUpstream`、`responsesCaller.CallWithDelivery` 与内部实现 `callWithDelivery`
	// 各带 1 个 `*api.Selection` 形参位点 ⇒ 契约位点 99 → 103；它们不新增
	// `HandleOrDetached()` 调用（sel 仅透传）⇒ Release/句柄位点不变。
	// siwc-platform-input-normalization（切片「通用上游拒绝观测」）：新增非测试源
	// upstream_reject_observe.go（上游 4xx 的限频 WARN + 请求形状指纹）。helper
	// **只接标量**（reqID/format/routeFormat/account/template/upstreamKey/lane/code/
	// body/respBody，无 `*api.Selection` 形参；upstreamKey 由调用点
	// `upstreamKeyOf(sel)` 读好再传）、不碰句柄/租约 ⇒ 契约/Release/句柄
	// 位点不变；仅扫描文件数 62 → 63。
	// 首次派发前等待：admission.go（预算与票据）和 admission_gate.go（门禁重验），不碰账号租约。
	// admission_route.go：firstDispatch 持有当前租约，替换 REST 选号/续接两个旧助手，
	// 首次/换号共用 validatedReservation；REST 转换失败、panic、tier 拒绝、续接
	// 失败均走同一动态 release（5 处 → 1 处）。
	// admission_ws.go 接管等待时的客户端 Reader。WS 复用 firstDispatch，删去
	// 旧 contPin 的两个 Selection 位点及两处释放、入口续接失败的一处释放。
	// selectWithPlan 移到测试夹具，非测试源少一个 *api.Selection 返回位点（99 → 98）。
	// ws_rounds.go（文件 67 → 68）：observeWSFrame、resolveRaced 和 abortWSRound
	// 各接收一处 *api.Selection（98 → 101），不新增句柄调用或租约释放。
	// media.go 仅检查入站请求结构，不触碰 Selection 或租约。
	// files_admission.go、files.go 和 files_upload.go 复用 firstDispatch 和现有租约释放点。
	// retry_delay.go 只借用请求、计划和等待额度，租约释放仍在 dispatch 骨架。
	// finalizeEgress 增加一个契约位点；reserveRetry 定型失败时归还本次租约。
	// requestEgressHint 供普通定型和 429 同线复核共用，增加一个 Selection 形参。
	// risk.go consumes scalar identity and rejection evidence, never a lease.
	// codex_ws_fallback.go 只接收派发观测和标量，不接触 Selection 或租约。
	// 失败收尾：lastSel 显式声明和 failoverRule 形参各 +1；仅当前 sel 持有租约，
	// 删去 panic 再释上跳与不可能执行的零次循环兜底（Release / 句柄各 -2）。
	// 更正输入：attemptState.acceptsInputCorrection 只读本跳 *api.Selection（106 → 107）。
	// codex_quota.go：reportQuota 与 canceledCodexCall 只借用来源租约，不改句柄或释放点。
	// responses_exit.go: shared direct stream exit and dispatch receipt.
	// responses_prelude.go: frame-local disclosure and opening checks, no lease.
	// stream_observation.go: scalar HTTP error details, no lease.
	// codexCapacityRefusal 只读本跳 *api.Selection 的凭据面与传输方式，不涉及句柄或租约释放。
	// finishDeliveryStop 借用本跳 *api.Selection 记录交付中止，沿用 finish 释放租约。
	datapathScanFiles = 79
	// abandonReservation 统一无效预留的归还与回卷（Selection +1，Release / 句柄各 -1）。
	datapathContractSites = 112
	datapathReleaseSites  = 33
	datapathHandleCalls   = 45
	datapathContractFloor = 84 // V0 下限
	datapathReleaseFloor  = 33 // V0 下限
)

// datapathScan 是一次消费面扫描的结果。零值不是合法结果：调用方必须同时断言锚点。
type datapathScan struct {
	Files          int
	SchedulerSel   int // `scheduler.Selection` 选择器（必须 0）
	ContractSites  int // `api.Selection` 选择器（形参/返回/复合字面量）
	PlanSites      int // `api.AttemptPlan` 引用（计划窄消费面）
	HandleCalls    int // `...HandleOrDetached().<M>()` 全部句柄调用
	ReleaseSites   int // 其中 Release 的调用点（V0 计数对象）
	RawHandleCalls int // `X.Handle.<M>()`：绕过取值口的直接字段调用（必须 0）
	Violations     []string
}

// checkDatapathContract 是唯一判据：单遍 AST，按选择器名计数。
func checkDatapathContract(fset *token.FileSet, paths []string, files []*ast.File) datapathScan {
	out := datapathScan{Files: len(files)}
	for i, file := range files {
		path := paths[i]
		ast.Inspect(file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			// `x.Handle.<M>()`：绕过取值口的直接字段调用。
			if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "Handle" && isHandleMethod(sel.Sel.Name) {
				out.RawHandleCalls++
				out.Violations = append(out.Violations,
					fset.Position(sel.Pos()).String()+"：`."+inner.Sel.Name+"."+sel.Sel.Name+
						"()` 绕过 HandleOrDetached：nil 句柄直接 panic，且契约消费点不再集中")
			}
			// `HandleOrDetached().<M>()`：X 是 CallExpr，Fun 是 `.HandleOrDetached`。
			if call, ok := sel.X.(*ast.CallExpr); ok && isHandleMethod(sel.Sel.Name) {
				if fn, ok := call.Fun.(*ast.SelectorExpr); ok && fn.Sel.Name == "HandleOrDetached" {
					out.HandleCalls++
					if sel.Sel.Name == "Release" {
						out.ReleaseSites++
					}
				}
			}
			pkg, isPkg := sel.X.(*ast.Ident)
			if isPkg {
				if pkg.Name == "scheduler" && sel.Sel.Name == "Selection" {
					out.SchedulerSel++
					out.Violations = append(out.Violations,
						fset.Position(sel.Pos()).String()+"：数据面引用 `scheduler.Selection`（G1 要求 0）")
				}
				if pkg.Name == "api" && sel.Sel.Name == "Selection" {
					out.ContractSites++
				}
				if pkg.Name == "api" && sel.Sel.Name == "AttemptPlan" {
					out.PlanSites++
				}
			}
			_ = path
			return true
		})
	}
	sort.Strings(out.Violations)
	return out
}

func isHandleMethod(name string) bool {
	switch name {
	case "Release", "Thread", "StepIdentity", "Credential":
		return true
	}
	return false
}

// TestDatapathContractRepo 是实仓判据：0 引用 + 四个锚点。
func TestDatapathContractRepo(t *testing.T) {
	paths := proxySourceFiles(t)
	require.NotEmpty(t, paths, "internal/proxy 非测试源为 0：门禁在空转")

	fset := token.NewFileSet()
	files := make([]*ast.File, 0, len(paths))
	for _, path := range paths {
		af, err := parser.ParseFile(fset, path, nil, 0)
		require.NoError(t, err, "解析 %s", path)
		files = append(files, af)
	}
	scan := checkDatapathContract(fset, paths, files)
	require.Empty(t, scan.Violations, "契约消费面违例（共 %d 条）：\n%s",
		len(scan.Violations), strings.Join(scan.Violations, "\n"))

	// ① 扫描面锚点：文件数静默缩小时，「0 引用」是最危险的绿。
	require.Equal(t, datapathScanFiles, scan.Files,
		"扫描文件数漂移：确认 internal/proxy 没有把源文件挪进子包/改后缀（P3b 基线 %d）", datapathScanFiles)
	// ② 契约位点（V0 孤儿断言的反面）：契约必须被真实消费，不是定义完没人用。
	require.GreaterOrEqual(t, scan.ContractSites, datapathContractFloor,
		"V0：api.Selection 形参位点 < %d ⇒ 契约定义完没人用（数据面还没改写）", datapathContractFloor)
	require.Equal(t, datapathContractSites, scan.ContractSites,
		"契约位点数漂移：修改函数签名必须同提交更新锚点（P3b 基线 %d）", datapathContractSites)
	// ③ 句柄消费点（V0）：Release 必须被数据面真实调用。
	require.GreaterOrEqual(t, scan.ReleaseSites, datapathReleaseFloor,
		"V0：Release 调用点 < %d ⇒ 句柄定义了没人调", datapathReleaseFloor)
	require.Equal(t, datapathReleaseSites, scan.ReleaseSites,
		"Release 调用点数漂移：修改收尾路径必须同提交更新锚点（P3b 基线 %d）", datapathReleaseSites)
	// ④ 取值口唯一：所有句柄调用都经 HandleOrDetached（nil 安全 + 契约消费点集中）。
	require.Zero(t, scan.RawHandleCalls, "不得直接调 `X.Handle.<M>()`：绕过 HandleOrDetached 会在 nil 句柄上 panic")
	require.Zero(t, scan.SchedulerSel, "G1：数据面非测试代码零 `scheduler.Selection` 引用")

	require.GreaterOrEqual(t, scan.PlanSites, 1,
		"api.AttemptPlan 必须被数据面真实消费（否则窄接口只是装饰）")
	require.Equal(t, datapathHandleCalls, scan.HandleCalls,
		"句柄调用总数漂移：Release/Thread/StepIdentity/Credential 任一增删都要同提交更新锚点")
	t.Logf("扫描面：文件 %d，契约位点 %d，计划位点 %d，句柄调用 %d（Release %d），scheduler.Selection %d",
		scan.Files, scan.ContractSites, scan.PlanSites, scan.HandleCalls, scan.ReleaseSites, scan.SchedulerSel)
}

// TestDatapathContractSelfTests 自测矩阵：每条都喂唯一判据，证明门禁不是装饰。
func TestDatapathContractSelfTests(t *testing.T) {
	cases := []struct {
		name         string
		src          string
		wantViolate  int
		wantSched    int
		wantContract int
		wantRelease  int
	}{
		{
			name: "契约形参通过",
			src: `package p
import "github.com/is7qin/c3api/internal/api"
func f(sel *api.Selection) { sel.HandleOrDetached().Release() }`,
			wantContract: 1,
			wantRelease:  1,
		},
		{
			name: "scheduler.Selection 红（G1）",
			src: `package p
import "github.com/is7qin/c3api/internal/scheduler"
func f(sel *scheduler.Selection) { _ = sel }`,
			wantViolate: 1,
			wantSched:   1,
		},
		{
			name: "直接字段调用红（绕过取值口）",
			src: `package p
import "github.com/is7qin/c3api/internal/api"
func f(sel *api.Selection) { sel.Handle.Release() }`,
			wantViolate:  1,
			wantContract: 1,
		},
		{
			name: "三步链不误报",
			src: `package p
import "github.com/is7qin/c3api/internal/api"
func f(sel *api.Selection) {
	sel.HandleOrDetached().Release()
	sel.HandleOrDetached().Thread()
	sel.HandleOrDetached().StepIdentity()
	sel.HandleOrDetached().Credential()
}`,
			wantContract: 1,
			wantRelease:  1,
		},
		{
			name: "纯投影不是句柄调用",
			src: `package p
import "github.com/is7qin/c3api/internal/api"
func f(sel *api.Selection) string { return sel.LogMappedModel("m") }`,
			wantContract: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fset := token.NewFileSet()
			af, err := parser.ParseFile(fset, "synthetic.go", tc.src, 0)
			require.NoError(t, err)
			scan := checkDatapathContract(fset, []string{"synthetic.go"}, []*ast.File{af})
			require.Len(t, scan.Violations, tc.wantViolate, "违规集合不符：%v", scan.Violations)
			require.Equal(t, tc.wantSched, scan.SchedulerSel)
			require.Equal(t, tc.wantContract, scan.ContractSites)
			require.Equal(t, tc.wantRelease, scan.ReleaseSites)
		})
	}
}
