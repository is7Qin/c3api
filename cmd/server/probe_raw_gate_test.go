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

// rawCallRe 匹配**调用点**而不是裸符号名。
//
// 为什么必须是调用点：`func (p *Prober) ProbeWithRaw` 是定义，它本身就含裸符号。
// 按裸符号匹配的话 internal/probe 与 internal/service 永远命中自己的定义行，
// 只能被 continue 掉——那正是本门上一版半空转的原因（真正被检查的包所剩无几）。
//
// 判据取「.)ProbeWithRaw(」与「.)ProbeAccountRaw(」：接收者可以是任意表达式，
// 这样 p.ProbeWithRaw(...)、s.rawProber.ProbeWithRaw(...)、getProber().ProbeWithRaw(...)
// 都命中，而方法定义（`func (p *Prober) ProbeWithRaw(`）里符号后紧跟的是参数表、
// 前面不是 `.`，不命中。
var rawCallRe = regexp.MustCompile(`\.(ProbeWithRaw|ProbeAccountRaw)\s*\(`)

// TestRulesPathNeverCallsProbeWithRaw 门禁：规则 / 巡检 / 批量路径的**调用点**
// 绝不出现原文通道。
func TestRulesPathNeverCallsProbeWithRaw(t *testing.T) {
	root := repoRootForGate(t)

	// 允许出现调用点的文件：唯一的人工入口及其绑定点。
	allowed := map[string]bool{
		// ProbeAccountRaw 绑定 s.rawProber.ProbeWithRaw（原文通道的唯一绑定点）。
		filepath.Join("internal", "service", "probe.go"): true,
		// /test 端点调 service.ProbeAccountRaw。
		filepath.Join("internal", "handler", "account_probe.go"): true,
	}

	var offenders []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "node_modules", "web", "vendor", ".tmpwork", ".omo":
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
		if !rawCallRe.Match(data) {
			return nil
		}
		if !allowed[rel] {
			offenders = append(offenders, rel)
		}
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, offenders,
		"原文通道的调用点只允许出现在唯一人工入口及其绑定点；以下文件越界：%v", offenders)

	// 规则/巡检/批量包**逐个**检查，缺目录即失败（不再静默 continue）。
	// 这些包里连调用点都不许有——它们是 2/8 MiB 常驻的真正风险面。
	for _, pkg := range rulesCallers {
		dir := filepath.Join(root, pkg)
		entries, derr := os.ReadDir(dir)
		require.NoError(t, derr, "规则/批量包目录必须存在：%s（本门不得因路径不存在而空转）", pkg)

		checked := 0
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			data, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
			require.NoError(t, rerr)
			checked++
			require.NotRegexp(t, rawCallRe, string(data),
				"%s/%s 属规则/批量路径，不得调用原文通道（2/8 MiB 不进批量循环）", pkg, e.Name())
		}
		require.NotZero(t, checked, "%s 未检查到任何非测试 Go 文件：本门在该包上空转", pkg)
	}
}

// TestRawProberWiringSingleInstance 装配点必须让 Prober、RawProber 与 ModelLister
// 指向**同一个**实例：两次 accountprobe.New(...) 会造出两个 *Probe，各自的 aiclient
// URL 缓存与出口 client 都不共享（两套连接池 + 两套缓存失效链路）。
//
// 为什么三个面都要钉：三者共用同一个执行器 = 共用同一套连接池与 URL 缓存。
// 分叉的代价不是「多一个对象」，而是管理面拉模型目录时另开一套出站连接、并且与
// 探测看到不同的出口快照——这类分叉在运行期只表现为「偶发多一条连接」，没有任何
// 断言会红，所以只能在装配期用标识符相等来钉。
//
// 机械判据：wiring_billing.go 里指向 service.Deps 的 Prober / RawProber /
// ModelLister 必须是同一个标识符，且该标识符只被赋值一次 accountprobe.New(...)。
func TestRawProberWiringSingleInstance(t *testing.T) {
	data, err := os.ReadFile("wiring_billing.go")
	require.NoError(t, err)
	src := string(data)

	proberRe := regexp.MustCompile(`(?m)^\s*Prober:\s*(\w+),`)
	rawRe := regexp.MustCompile(`(?m)^\s*RawProber:\s*(\w+),`)
	modelRe := regexp.MustCompile(`(?m)^\s*ModelLister:\s*(\w+),`)
	proberMatch := proberRe.FindStringSubmatch(src)
	rawMatch := rawRe.FindStringSubmatch(src)
	modelMatch := modelRe.FindStringSubmatch(src)
	require.NotNil(t, proberMatch, "wiring_billing.go 必须显式装配 Deps.Prober")
	require.NotNil(t, rawMatch, "wiring_billing.go 必须显式装配 Deps.RawProber（否则 /test 恒 500）")
	require.NotNil(t, modelMatch, "wiring_billing.go 必须显式装配 Deps.ModelLister（否则两个 upstream-models 端点恒 500）")
	require.Equal(t, proberMatch[1], rawMatch[1],
		"Prober 与 RawProber 必须指向同一个执行器实例（%q vs %q）——两个实例＝两套连接池与两套缓存", proberMatch[1], rawMatch[1])
	require.Equal(t, proberMatch[1], modelMatch[1],
		"Prober 与 ModelLister 必须指向同一个执行器实例（%q vs %q）——三个出站面共用一个执行器＝共用连接池与 URL 缓存", proberMatch[1], modelMatch[1])

	// 该标识符在本文件里只准出现一次 accountprobe.New(...) 构造。
	ctorRe := regexp.MustCompile(`\b` + regexp.QuoteMeta(proberMatch[1]) + `\s*:?=\s*accountprobe\.New\(`)
	require.Equal(t, 1, len(ctorRe.FindAllString(src, -1)),
		"执行器标识符 %q 必须恰好构造一次（accountprobe.New）", proberMatch[1])

	// 编译期孪生断言：同一个 *probe.Prober 同时满足三个并列接口。
	var p *accountprobe.Prober
	var _ service.AccountProber = p
	var _ service.RawAccountProber = p
	var _ service.UpstreamModelLister = p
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
