// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service_test

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// probe_rule_worker_gate_test.go 是 §3.9 的机械保证：**规则巡检不得知道凭据类型**。
//
// 为什么需要一条独立门禁：lane 分派已经在 Service.probeAccountWith 里完成一次；
// worker 再按 CredentialType 分派一次是重复实现，而且那个位置**没有任何 gate
// 覆盖**（credential_branch_gate_test.go 只钉 internal/scheduler）。
//
// 这条门禁与 predicate_budget_test.go 是互补的：预算表钉「全仓谓词调用点总数不变」
// （本单新增的文件必须**零**谓词调用才能让 55 这个数不动），这条门禁钉「具体是哪个
// 文件越界」——它给的错误信息能直接指出行号。

// probeRuleWorkerFiles 是规则巡检的实现文件（新增 worker 文件必须登记到这里，
// 否则门禁扫不到它——见 TestProbeRuleWorkerGateCoversEveryWorkerFile）。
var probeRuleWorkerFiles = []string{
	"probe_rule.go",
	"probe_rule_admission.go",
	// probe_rule_conditions.go 是账号级条件投影的服务面（唯一刷新入口 + 目标摘要 +
	// 条件读面）：worker 批末与请求路径（规则编辑/删除）都经它。登记在这里是为了
	// 让「它不得探测、不得比较凭据类型」也过门禁——它比 worker 少一层保护，而不是
	// 多一层。
	"probe_rule_conditions.go",
	"probe_rule_exec.go",
	"probe_rule_store.go",
	"probe_rule_worker.go",
}

// probeRuleScheduledFiles 是**无人值守**的规则巡检文件（worker + 它的探测入口 +
// 准入原语）。它们连原文通道的调用点都不许有。
//
// probe_rule.go（人工「规则测试」按钮的服务面）**不在**这里：它刻意走
// ProbeAccountRaw —— 管理员按测试按钮就该看到上游原文（与账号测试同一理由）。
// 把两者混一张表会让这条门禁要么放过巡检、要么误伤人工面。
var probeRuleScheduledFiles = []string{
	"probe_rule_admission.go",
	"probe_rule_exec.go",
	"probe_rule_worker.go",
}

// credentialPredicateRe 匹配三个凭据类型谓词的**调用点**（含方法值形式）。
//
// 判据取 `.IsCodex` / `.IsBPS` / `.IsResponsesProvider`（不带括号也算：方法值
// `f := tpl.CredentialType.IsBPS` 是同一处判定）。前缀是 `.` 是为了不误伤注释里
// 提到的名字——但注释里的「IsCodex」本身也是可疑的（它通常意味着有人在解释
// 「这里不判 IsCodex」），因此下面先剥注释再匹配。
var credentialPredicateRe = regexp.MustCompile(`\.(IsCodex|IsBPS|IsResponsesProvider)\b`)

// credentialTypeCompareRe 匹配对 CredentialType 的**比较**（== / switch / 字面量）。
var credentialTypeCompareRe = regexp.MustCompile(`CredentialType\s*(==|!=)|switch\s+\w+\.CredentialType\b`)

// stripGoComments 去掉 // 与 /* */ 注释（保留字符串字面量里的内容不动）。
//
// 简易实现：逐字符扫描，跟踪字符串/字符字面量与注释状态。足够处理本仓库的
// 规则文件（没有反引号里的 `//` 伪装）。
func stripGoComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))
	inLine := false
	inBlock := false
	var quote byte // 0 = 不在字面量里；'"' 或 '`'
	for i := 0; i < len(src); i++ {
		c := src[i]
		if inLine {
			if c == '\n' {
				inLine = false
				out.WriteByte(c)
			}
			continue
		}
		if inBlock {
			if c == '*' && i+1 < len(src) && src[i+1] == '/' {
				inBlock = false
				i++
			}
			continue
		}
		if quote != 0 {
			out.WriteByte(c)
			if c == '\\' && quote != '`' && i+1 < len(src) {
				i++
				out.WriteByte(src[i])
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch {
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			inLine = true
			i++
		case c == '/' && i+1 < len(src) && src[i+1] == '*':
			inBlock = true
			i++
		case c == '"' || c == '`':
			quote = c
			out.WriteByte(c)
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}

// TestProbeRuleWorkerNeverBranchesOnCredentialType 是 §3.9 的门禁本体。
func TestProbeRuleWorkerNeverBranchesOnCredentialType(t *testing.T) {
	dir := probeRuleWorkerDir(t)
	for _, name := range probeRuleWorkerFiles {
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		require.NoError(t, err, "规则 worker 文件必须存在：%s（本门不得因路径不存在而空转）", name)
		code := stripGoComments(string(data))

		require.NotRegexp(t, credentialPredicateRe, code,
			"%s 不得出现凭据类型谓词：lane 分派已由 Service.probeAccountWith 完成一次，"+
				"worker 再分派一次是重复实现且没有 gate 覆盖（§3.9）", name)
		require.NotRegexp(t, credentialTypeCompareRe, code,
			"%s 不得比较 CredentialType：worker 只准调 ProbeAccountForRule", name)
	}
}

// TestProbeRuleWorkerGateCoversEveryWorkerFile 是上一条门禁的**完备性**门禁：
// internal/service 下所有 probe_rule_*.go（非测试）都必须登记进
// probeRuleWorkerFiles。
//
// 没有这条，上面那条门禁可以在新增一个文件之后安静地少扫一份源码——「漏扫」是
// 这类目录遍历门禁最常见也最隐蔽的失效方式。
func TestProbeRuleWorkerGateCoversEveryWorkerFile(t *testing.T) {
	dir := probeRuleWorkerDir(t)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	registered := make(map[string]struct{}, len(probeRuleWorkerFiles))
	for _, name := range probeRuleWorkerFiles {
		registered[name] = struct{}{}
	}

	var missing []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if !strings.HasPrefix(name, "probe_rule_") {
			continue
		}
		if _, ok := registered[name]; !ok {
			missing = append(missing, name)
		}
	}
	require.Empty(t, missing,
		"以下规则 worker 文件未登记进 probeRuleWorkerFiles，门禁扫不到它们：%v", missing)
}

// TestRulesPathUsesOnlyWhitelistProbe 是 §3.9 的第二半：规则路径只准走 ProbeResult
// 通道（不携带 2/8 MiB 原文）。
//
// 与 cmd/server/probe_raw_gate_test.go 互补：那边是**仓库级**的调用点扫描，这里是
// 规则 worker 三个文件的**逐个文件**断言（连带把「worker 调了 ProbeAccount 而不是
// ProbeAccountForRule」这种误接也钉住）。
func TestRulesPathUsesOnlyWhitelistProbe(t *testing.T) {
	dir := probeRuleWorkerDir(t)
	for _, name := range probeRuleScheduledFiles {
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		code := stripGoComments(string(data))

		require.NotRegexp(t, regexp.MustCompile(`\.(ProbeWithRaw|ProbeAccountRaw)\s*\(`), code,
			"%s 属规则路径，不得调用原文通道（2/8 MiB 不进批量循环）", name)
		require.NotRegexp(t, regexp.MustCompile(`\.ProbeAccount\s*\(`), code,
			"%s 不得调 ProbeAccount（人工测试路径，忙时返回 probe busy 结论）；"+
				"规则路径只准调 ProbeAccountForRule（忙时 skip）", name)
	}

	// 正向断言：exec 文件必须真的调 ProbeAccountForRule（否则「不调 ProbeAccount」
	// 会因为**什么都不调**而全绿）。
	exec, err := os.ReadFile(filepath.Join(dir, "probe_rule_exec.go"))
	require.NoError(t, err)
	require.Contains(t, stripGoComments(string(exec)), "ProbeAccountForRule",
		"规则路径必须有真实的探测入口（否则上面的反证是空转）")
}

// probeRuleWorkerDir 返回 internal/service 的源码目录。
func probeRuleWorkerDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Dir(file)
}
