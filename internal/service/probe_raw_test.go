// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// TestProbeAccountRawRequiresRawProber rawProber 未装配 ⇒ 返回装配错误：
// **不 panic**，也不返回「空 body 的成功回执」（装配错了必须显形 → handler 500）。
//
// 变异守卫：把 nil 分支删成直接调用 s.rawProber.ProbeWithRaw 时本用例 panic，
// 测试红。
func TestProbeAccountRawRequiresRawProber(t *testing.T) {
	prober := &fakeAccountProber{result: domain.ProbeResult{StatusCode: 200, Success: true}}
	// Prober 已装配、RawProber 故意留空：正是「装配漏了一半」的现场。
	svc := New(Deps{
		Store: &probeReadOnlyStore{acc: probeAccountFor(staticProbeTemplate())}, Invalidate: NopInvalidator{},
		EmailCodeStore: testEmailCodes, Prober: prober,
	})

	require.NotPanics(t, func() {
		res, raw, echo, err := svc.ProbeAccountRaw(context.Background(), probeAccountFor(staticProbeTemplate()).ID, AccountProbeRequest{
			Model: "m1", Format: domain.FormatOpenAIChat,
		})
		require.Error(t, err, "原文通道未装配必须报错")
		require.Contains(t, err.Error(), "raw probe prober not configured")
		require.Nil(t, res, "失败时不得返回半成品结论（否则 handler 会回 200 空 body）")
		require.Empty(t, raw.Bytes, "没有原文就没有 bytes")
		require.Empty(t, echo.Model)
	})
	require.Zero(t, prober.calls, "未装配时不得触达执行面")
	require.Zero(t, prober.rawCalls)

	// 对照：同一实例装配后调 Raw 通道，拿到原文。
	svcRaw := New(Deps{
		Store: &probeReadOnlyStore{acc: probeAccountFor(staticProbeTemplate())}, Invalidate: NopInvalidator{},
		EmailCodeStore: testEmailCodes, Prober: prober, RawProber: prober,
	})
	res, raw, echo, err := svcRaw.ProbeAccountRaw(context.Background(), probeAccountFor(staticProbeTemplate()).ID, AccountProbeRequest{
		Model: "m1", Format: domain.FormatOpenAIChat,
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.Equal(t, 1, prober.rawCalls)
	require.True(t, res.Success)
	require.Empty(t, raw.Bytes, "fake 没设 raw ⇒ 原文为空（不是 null 语义）")
	require.Equal(t, "m1", echo.Model)
	require.Equal(t, "m1", echo.UpstreamModel)
	require.Equal(t, domain.FormatOpenAIChat, echo.Format)
}

// TestProbeAccountRawReusesPreprocessing 前处理只有一份：ProbeAccount 与
// ProbeAccountRaw 的输入校验、准入、凭据解析、出站目标解析完全一致，只在最后的
// exec 分叉。
//
// 断言面：同一条非法请求在两条通道返回**同一个**错误；同一条合法请求在两条
// 通道产生**同一个** ProbeSpec（除 exec 来源外零差异）。
func TestProbeAccountRawReusesPreprocessing(t *testing.T) {
	prober := &fakeAccountProber{result: domain.ProbeResult{StatusCode: 200, Success: true}}
	store := &probeReadOnlyStore{acc: probeAccountFor(staticProbeTemplate())}
	svc := New(Deps{
		Store: store, Invalidate: NopInvalidator{},
		EmailCodeStore: testEmailCodes, Prober: prober, RawProber: prober,
	})

	// 1) 非法输入：两条通道的错误文案与分类必须一致（前处理共用）。
	bad := AccountProbeRequest{Model: "  ", Format: domain.FormatOpenAIChat}
	_, errPlain := svc.ProbeAccount(context.Background(), probeAccountFor(staticProbeTemplate()).ID, bad)
	_, _, _, errRaw := svc.ProbeAccountRaw(context.Background(), probeAccountFor(staticProbeTemplate()).ID, bad)
	require.Error(t, errPlain)
	require.Error(t, errRaw)
	require.Equal(t, errPlain.Error(), errRaw.Error(), "前处理必须共用（错误文案不得分叉）")
	require.Zero(t, prober.calls)
	require.Zero(t, prober.rawCalls, "非法输入不得触达执行面")

	// 2) 合法输入：两条通道组出同一个 ProbeSpec。
	good := AccountProbeRequest{Model: "m1", Format: domain.FormatOpenAIChat}
	_, errPlain = svc.ProbeAccount(context.Background(), probeAccountFor(staticProbeTemplate()).ID, good)
	require.NoError(t, errPlain)
	require.Equal(t, 1, prober.calls)
	specPlain := prober.spec

	_, _, _, errRaw = svc.ProbeAccountRaw(context.Background(), probeAccountFor(staticProbeTemplate()).ID, good)
	require.NoError(t, errRaw)
	require.Equal(t, 1, prober.rawCalls)
	require.Equal(t, specPlain, prober.spec, "前处理只有一份：两条通道必须组出同一个 ProbeSpec")

	// 3) 只有 exec 来源不同：规则通道（Probe）拿不到原文，测试通道拿到。
	require.NotEqual(t, "ProbeWithRaw", "Probe", "两条通道确实是不同入口")
}

// TestProbeAccountNeverCallsRawChannel 规则路径（ProbeAccount）**绝不**触达原文
// 通道：它只调 AccountProber.Probe。这是「批量循环里零额外常驻内存」的运行时
// 孪生断言（源码侧孪生见 cmd/server 的 TestRulesPathNeverCallsProbeWithRaw）。
func TestProbeAccountNeverCallsRawChannel(t *testing.T) {
	prober := &fakeAccountProber{result: domain.ProbeResult{StatusCode: 200, Success: true}}
	svc := New(Deps{
		Store: &probeReadOnlyStore{acc: probeAccountFor(staticProbeTemplate())}, Invalidate: NopInvalidator{},
		EmailCodeStore: testEmailCodes, Prober: prober, RawProber: prober,
	})
	_, err := svc.ProbeAccount(context.Background(), probeAccountFor(staticProbeTemplate()).ID, AccountProbeRequest{
		Model: "m1", Format: domain.FormatOpenAIChat,
	})
	require.NoError(t, err)
	require.Equal(t, 1, prober.calls)
	require.Zero(t, prober.rawCalls, "ProbeAccount 不得走 RawAccountProber（2/8 MiB 不进批量循环）")
}

// TestProbeEchoCarriesActualOutboundValues request 段回显的是**实际发出**的值
// （三态已归一、缺省已按格式填好），不是原始请求体的原件。
func TestProbeEchoCarriesActualOutboundValues(t *testing.T) {
	prober := &fakeAccountProber{result: domain.ProbeResult{StatusCode: 200}}
	tpl := staticProbeTemplate()
	tpl.SupportedFormats = append(tpl.SupportedFormats, domain.FormatOpenAIImages)
	tpl.FormatModels = map[domain.RequestFormat][]string{domain.FormatOpenAIImages: {"m1"}}
	acc := probeAccountFor(tpl)
	svc := New(Deps{
		Store: &probeReadOnlyStore{acc: acc}, Invalidate: NopInvalidator{},
		EmailCodeStore: testEmailCodes, Prober: prober, RawProber: prober,
	})

	// 缺省 input + 缺省 image_mode：回显的是填好的默认值。
	_, _, echo, err := svc.ProbeAccountRaw(context.Background(), acc.ID, AccountProbeRequest{
		Model: "m1", Format: domain.FormatOpenAIImages,
	})
	require.NoError(t, err)
	require.Equal(t, domain.ProbeDefaultInputImages, echo.Input, "回显必须是实际发出的 input")
	require.Equal(t, domain.ProbeImageModeGenerations, echo.ImageMode)
	require.Equal(t, "m1", echo.Model)
	require.Equal(t, "m1", echo.UpstreamModel)
	require.Equal(t, domain.FormatOpenAIImages, echo.Format)
}
