// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// Anthropic usage 单遍扫描的**永久 benchmark**（spec 2026-12-03-cache-ttl-perf
// §6.2 / R6）。7 个口径固定：start / startNoDetail / delta / deltaMinimal /
// nonStream / startLarge / response。payload 来自 zz_payloads_test.go（该文件
// 与 BASE 对照树逐字节相同）。
//
// 判据（配对比值中位数，spec §6.2）：start/startNoDetail ≤0.85×BASE、
// delta/deltaMinimal ≤1.00×BASE、start+delta 合计 ≤0.85×BASE、非流式 ≤0.70×BASE
// 且 0 B/0 alloc、startLarge ≤1.00×BASE、response 端到端 ≤0.85×BASE；
// scan/merge-only 6 bench 全部 0 B/0 alloc。response 的 1 alloc/8B 是 v7
// 混合 1h 快照债务（记录，不设上限）。
//
// 每个 bench 都是**完整帧工作**（定位 + 扫描 + merge + finalize），不允许只测
// 扫描器片段的窄口径数字。

import (
	"testing"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
)

// zzRPHead HEAD 侧价格字面量（含 CacheWrite1hPerM；BASE 9df84c83 无该字段）。
var zzRPHead = domain.ResolvedPrices{InputPerM: zzp(3000000), OutputPerM: zzp(15000000),
	CacheReadPerM: zzp(300000), CacheWritePerM: zzp(3750000), CacheWrite1hPerM: zzp(6000000)}

func BenchmarkAnthropicUsageFrameStart(b *testing.B) {
	for b.Loop() {
		f, ok := scanAnthropicUsageFrame(zzStart, true)
		if !ok {
			b.Fatal("locate")
		}
		var st anthropicCacheState
		var tools domain.ToolCallCounts
		f.mergeCacheState(&st)
		f.mergeToolUse(&tools)
		cc, cc1h := st.finalize()
		zzSink += f.it + f.cr + f.cc + cc + cc1h + tools.WebSearch + tools.WebFetch
	}
}

func BenchmarkAnthropicUsageFrameStartNoDetail(b *testing.B) {
	for b.Loop() {
		f, ok := scanAnthropicUsageFrame(zzStartNoDetail, true)
		if !ok {
			b.Fatal("locate")
		}
		var st anthropicCacheState
		var tools domain.ToolCallCounts
		f.mergeCacheState(&st)
		f.mergeToolUse(&tools)
		cc, cc1h := st.finalize()
		zzSink += f.it + f.cr + f.cc + cc + cc1h + tools.WebSearch + tools.WebFetch
	}
}

func BenchmarkAnthropicUsageFrameDelta(b *testing.B) {
	for b.Loop() {
		f, ok := scanAnthropicUsageFrame(zzDelta, false)
		if !ok {
			b.Fatal("locate")
		}
		var st anthropicCacheState
		var tools domain.ToolCallCounts
		f.mergeCacheState(&st)
		f.mergeToolUse(&tools)
		cc, cc1h := st.finalize()
		zzSink += f.ot + f.cc + cc + cc1h + tools.WebSearch + tools.WebFetch
	}
}

func BenchmarkAnthropicUsageFrameDeltaMinimal(b *testing.B) {
	for b.Loop() {
		f, ok := scanAnthropicUsageFrame(zzDeltaMinimal, false)
		if !ok {
			b.Fatal("locate")
		}
		var st anthropicCacheState
		var tools domain.ToolCallCounts
		f.mergeCacheState(&st)
		f.mergeToolUse(&tools)
		cc, cc1h := st.finalize()
		zzSink += f.ot + f.cc + cc + cc1h + tools.WebSearch + tools.WebFetch
	}
}

func BenchmarkAnthropicUsageFrameNonStream(b *testing.B) {
	for b.Loop() {
		u := anthropicUsageFromResponse(zzNonStream)
		zzSink += u.it + u.ot + u.cr + u.cc + u.cc1h + u.tools.WebSearch + u.tools.WebFetch
	}
}

func BenchmarkAnthropicUsageFrameStartLarge(b *testing.B) {
	for b.Loop() {
		f, ok := scanAnthropicUsageFrame(zzStartLarge, true)
		if !ok {
			b.Fatal("locate")
		}
		var st anthropicCacheState
		var tools domain.ToolCallCounts
		f.mergeCacheState(&st)
		f.mergeToolUse(&tools)
		cc, cc1h := st.finalize()
		zzSink += f.it + f.cr + f.cc + cc + cc1h + tools.WebSearch + tools.WebFetch
	}
}

func BenchmarkAnthropicUsageFrameResponse(b *testing.B) {
	for b.Loop() {
		var st anthropicCacheState
		var tools domain.ToolCallCounts
		f1, _ := scanAnthropicUsageFrame(zzStart, true)
		f1.mergeCacheState(&st)
		f1.mergeToolUse(&tools)
		f2, _ := scanAnthropicUsageFrame(zzDelta, false)
		f2.mergeCacheState(&st)
		f2.mergeToolUse(&tools)
		cc, cc1h := st.finalize()
		cost, ok := billing.CostFromResolvedCacheTTL(zzRPHead, 1203, 421, 2048, cc-cc1h, cc1h)
		if !ok {
			b.Fatal("billing cost overflow")
		}
		p5, p1 := snapshotCacheWritePrices(zzRPHead, cc, cc1h)
		zzSink += cost + cc + cc1h + tools.WebSearch + f1.it + f1.cr + f2.ot
		if p5 != nil {
			zzSink += *p5
		}
		if p1 != nil {
			zzSink += *p1
		}
	}
}
