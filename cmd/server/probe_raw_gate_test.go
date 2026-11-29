// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	accountprobe "github.com/is7qin/c3api/internal/probe"
	"github.com/is7qin/c3api/internal/service"
)

// rulesCallers 是「批量 / 规则 / 巡检」路径的 Go 包（相对仓库根）。这些包只准
// 消费不携带响应体的探测面：ProbeResult 白名单 + 零常驻 body。
//
// 原文是 2 MiB（图片 8 MiB）级：放进批量循环会把常驻内存从 64 KiB 级抬到 MiB 级，
// 而批量路径根本不需要原文（没有人在看）。人工测试是唯一需要原文的消费者。
var rulesCallers = []string{
	"internal/rule",
	"internal/scheduler",
	"internal/probe",
	"internal/sdkbridge",
	"internal/service",
}

// TestRulesPathNeverCallsProbeWithRaw 门禁：规则 / 巡检 / 批量路径的调用点是
// `Probe`（或 `AccountProber`），**绝不**是 `ProbeWithRaw`。
//
// 唯一允许出现 ProbeWithRaw 的非测试文件是两处定义/接线：
//   - internal/probe/probe.go（方法定义本身）
//   - internal/service/probe.go（ProbeAccountRaw 绑定 exec）
//   - internal/handler/account_probe.go（/test 端点经 service.ProbeAccountRaw）
//
// 任何其它非测试 Go 文件出现 ProbeWithRaw 都让本门失败。
func TestRulesPathNeverCallsProbeWithRaw(t *testing.T) {
	root := repoRootForGate(t)
	allowed := map[string]bool{
		filepath.Join("internal", "probe", "probe.go"):           true, // 定义
		filepath.Join("internal", "service", "probe.go"):         true, // ProbeAccountRaw → exec
		filepath.Join("internal", "handler", "account_probe.go"): true, // /test 端点（唯一人工入口）
		filepath.Join("internal", "service", "service.go"):       true, // Deps/字段声明
		// 只有**注释**提到符号（ProbeResult 的文档指向原文通道），没有任何调用点。
		filepath.Join("internal", "domain", "probe.go"): true,
		// 只有**注释**提到符号（ProbeResult 的文档指向原文通道），没有任何调用点。
		filepath.Join("internal", "domain", "probe.go"):     true,
		filepath.Join("cmd", "server", "wiring_billing.go"): true, // 装配点
	}
	var offenders []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			// 第三方/生成物/前端不属本门作用域。
			base := info.Name()
			if base == ".git" || base == "node_modules" || base == "web" || base == "vendor" || base == ".tmpwork" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if !strings.Contains(string(data), "ProbeWithRaw") {
			return nil
		}
		if !allowed[rel] {
			offenders = append(offenders, rel)
		}
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, offenders, "ProbeWithRaw 只允许出现在定义/接线/唯一人工入口；以下文件越界：%v", offenders)

	// 作用域内的规则/巡检包必须完全不出现这个符号（比上面的白名单更严）。
	for _, pkg := range rulesCallers {
		entries, derr := os.ReadDir(filepath.Join(root, pkg))
		if derr != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			if pkg == "internal/probe" || pkg == "internal/service" {
				continue // 定义与唯一绑定点（上面已按文件白名单钉过）
			}
			data, rerr := os.ReadFile(filepath.Join(root, pkg, e.Name()))
			require.NoError(t, rerr)
			require.NotContains(t, string(data), "ProbeWithRaw",
				"%s/%s 属规则/批量路径，不得消费原文通道（2/8 MiB 不进批量循环）", pkg, e.Name())
			require.NotContains(t, string(data), "ProbeAccountRaw",
				"%s/%s 属规则/批量路径，不得调用 ProbeAccountRaw", pkg, e.Name())
		}
	}
}

// TestRawProberWiringSingleInstance 装配点必须让 Prober 与 RawProber 指向**同一个**
// 实例：两次 accountprobe.New(...) 会造出两个 *Probe，各自的 aiclient URL 缓存与
// 出口 client 都不共享（两套连接池 + 两套缓存失效链路）。
//
// 机械判据：wiring_billing.go 里指向 service.Deps 的 Prober 与 RawProber 必须
// 是同一个标识符，且该标识符只被赋值一次 accountprobe.New(...)。
func TestRawProberWiringSingleInstance(t *testing.T) {
	data, err := os.ReadFile("wiring_billing.go")
	require.NoError(t, err)
	src := string(data)

	proberRe := regexp.MustCompile(`(?m)^\s*Prober:\s*(\w+),`)
	rawRe := regexp.MustCompile(`(?m)^\s*RawProber:\s*(\w+),`)
	proberMatch := proberRe.FindStringSubmatch(src)
	rawMatch := rawRe.FindStringSubmatch(src)
	require.NotNil(t, proberMatch, "wiring_billing.go 必须显式装配 Deps.Prober")
	require.NotNil(t, rawMatch, "wiring_billing.go 必须显式装配 Deps.RawProber（否则 /test 恒 500）")
	require.Equal(t, proberMatch[1], rawMatch[1],
		"Prober 与 RawProber 必须指向同一个探测执行器实例（%s vs %s）", proberMatch[1], rawMatch[1])

	name := proberMatch[1]
	assignRe := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(name) + `\s*:?=\s*accountprobe\.New\(`)
	require.Len(t, assignRe.FindAllString(src, -1), 1,
		"%s 必须恰好由一次 accountprobe.New(...) 赋值（两次构造 = 两个实例）", name)

	// 编译期孪生断言：同一个 *probe.Prober 同时满足两个并列接口。
	var p *accountprobe.Prober
	var _ service.AccountProber = p
	var _ service.RawAccountProber = p
}

// repoRootForGate 向上找 go.mod（cmd/server 测试的工作目录是包目录）。
func repoRootForGate(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, serr := os.Stat(filepath.Join(dir, "go.mod")); serr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("找不到仓库根（go.mod）")
		}
		dir = parent
	}
}
