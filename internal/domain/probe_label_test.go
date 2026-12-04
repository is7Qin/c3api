// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// probe_label_test.go 是 **A4** 的锚点：`ParseLabels` 的 fail-closed 全表。
//
// 为什么这一层必须是 fail-closed（spec §4.2/§5）：`labels` 是**规则声明的数据**，
// 写面 400 与读面 `labels_corrupt` 都靠解析器的判据。解析器一旦「宽容」——
// 未知事实键静默忽略、阈值 0 放行、非 object 折成 `{}`——脏值就会变成一条**看起来
// 合法**的 label 声明，而它既不命中也无法被运维发现。
//
// 每一条用例都对应一个具体的错误形态，不是覆盖率装饰：
//   - 未知事实键被忽略 ⇒ 那条 label 变成「无条件命中」或「永不命中」，两者都是谎报；
//   - 阈值 0 放行 ⇒ `x >= 0` 恒真，label 在**每一行**上命中；
//   - 非 object 折成 `{}` ⇒ 展示面看不出脏值（与 targets_corrupt 同款处置）；
//   - `when` 空对象放行 ⇒ 同上「恒真」。

// TestParseLabels 是 A4 的表驱动门禁。
func TestParseLabels(t *testing.T) {
	t.Run("合法形态", func(t *testing.T) {
		cases := map[string]struct {
			raw  string
			want ProbeLabels
		}{
			"种子 label（0012 的回填形状）": {
				raw: `{"probe.quality": {"value": "degraded",
				        "when": {"min_consecutive_answer_failures": 3}}}`,
				want: ProbeLabels{"probe.quality": {Value: "degraded",
					When: ProbeLabelWhen{ProbeLabelFactMinConsecutiveAnswerFailures: 3}}},
			},
			"三条事实都在词表内": {
				raw: `{"a.b": {"value": "x1", "when": {
				        "min_consecutive_failures": 1,
				        "min_consecutive_answer_failures": 2,
				        "min_latency_ms": 1500}}}`,
				want: ProbeLabels{"a.b": {Value: "x1", When: ProbeLabelWhen{
					ProbeLabelFactMinConsecutiveFailures:       1,
					ProbeLabelFactMinConsecutiveAnswerFailures: 2,
					ProbeLabelFactMinLatencyMS:                 1500}}},
			},
			"空对象 = 不声明任何 label（合法状态）":       {raw: `{}`, want: ProbeLabels{}},
			"空字节等价于空对象（与 ParseTargets 同口径）": {raw: ``, want: ProbeLabels{}},
			"value 允许连字符与下划线": {
				raw:  `{"probe.quality": {"value": "a_b-c", "when": {"min_consecutive_failures": 1}}}`,
				want: ProbeLabels{"probe.quality": {Value: "a_b-c", When: ProbeLabelWhen{ProbeLabelFactMinConsecutiveFailures: 1}}},
			},
			"多段命名空间": {
				raw:  `{"probe.cost.tier": {"value": "cheap", "when": {"min_latency_ms": 1}}}`,
				want: ProbeLabels{"probe.cost.tier": {Value: "cheap", When: ProbeLabelWhen{ProbeLabelFactMinLatencyMS: 1}}},
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				got, err := ParseLabels([]byte(tc.raw))
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			})
		}
	})

	t.Run("fail-closed 全表", func(t *testing.T) {
		cases := map[string]struct{ raw, wantErr string }{
			"顶层 null":             {raw: `null`, wantErr: "must be a JSON object"},
			"顶层数组":                {raw: `[{"probe.quality": {}}]`, wantErr: "must be a JSON object"},
			"顶层标量":                {raw: `"probe.quality"`, wantErr: "must be a JSON object"},
			"顶层数字":                {raw: `3`, wantErr: "must be a JSON object"},
			"未知事实键":               {raw: `{"probe.quality": {"value": "degraded", "when": {"min_something": 1}}}`, wantErr: `unknown fact "min_something"`},
			"阈值 0":                {raw: `{"probe.quality": {"value": "degraded", "when": {"min_consecutive_failures": 0}}}`, wantErr: "must be an integer >= 1"},
			"阈值为负":                {raw: `{"probe.quality": {"value": "degraded", "when": {"min_consecutive_failures": -1}}}`, wantErr: "must be an integer >= 1"},
			"阈值为小数":               {raw: `{"probe.quality": {"value": "degraded", "when": {"min_consecutive_failures": 1.5}}}`, wantErr: "must be an integer >= 1"},
			"阈值为字符串":              {raw: `{"probe.quality": {"value": "degraded", "when": {"min_consecutive_failures": "3"}}}`, wantErr: "must be an integer >= 1"},
			"阈值为 null":            {raw: `{"probe.quality": {"value": "degraded", "when": {"min_consecutive_failures": null}}}`, wantErr: "must be an integer >= 1"},
			"非法 key（无命名空间）":       {raw: `{"quality": {"value": "degraded", "when": {"min_consecutive_failures": 1}}}`, wantErr: "illegal label key"},
			"非法 key（大写）":          {raw: `{"Probe.Quality": {"value": "degraded", "when": {"min_consecutive_failures": 1}}}`, wantErr: "illegal label key"},
			"非法 key（尾点）":          {raw: `{"probe.": {"value": "degraded", "when": {"min_consecutive_failures": 1}}}`, wantErr: "illegal label key"},
			"非法 value（大写）":        {raw: `{"probe.quality": {"value": "Degraded", "when": {"min_consecutive_failures": 1}}}`, wantErr: "illegal value"},
			"非法 value（空串）":        {raw: `{"probe.quality": {"value": "", "when": {"min_consecutive_failures": 1}}}`, wantErr: "illegal value"},
			"非法 value（超长 33）":     {raw: `{"probe.quality": {"value": "` + strings.Repeat("a", 33) + `", "when": {"min_consecutive_failures": 1}}}`, wantErr: "illegal value"},
			"when 为空对象":           {raw: `{"probe.quality": {"value": "degraded", "when": {}}}`, wantErr: "must declare 1..3 facts"},
			"when 非 object（字符串）":  {raw: `{"probe.quality": {"value": "degraded", "when": "oops"}}`, wantErr: "when must be an object"},
			"when 非 object（数组）":   {raw: `{"probe.quality": {"value": "degraded", "when": [1]}}`, wantErr: "when must be an object"},
			"when 为 null":         {raw: `{"probe.quality": {"value": "degraded", "when": null}}`, wantErr: "when must be an object"},
			"when 缺省":             {raw: `{"probe.quality": {"value": "degraded"}}`, wantErr: "when is required"},
			"when 超 3 条事实":        {raw: `{"probe.quality": {"value": "degraded", "when": {"min_consecutive_failures": 1, "min_consecutive_answer_failures": 1, "min_latency_ms": 1, "min_consecutive_failures2": 1}}}`, wantErr: "at most 3 allowed"},
			"spec 非 object（null）": {raw: `{"probe.quality": null}`, wantErr: "spec must be an object"},
			"spec 非 object（数字）":   {raw: `{"probe.quality": 3}`, wantErr: "spec must be an object"},
			"spec 非 object（数组）":   {raw: `{"probe.quality": []}`, wantErr: "spec must be an object"},
			"spec 未知字段":           {raw: `{"probe.quality": {"value": "degraded", "when": {"min_consecutive_failures": 1}, "note": "x"}}`, wantErr: `unknown field "note"`},
			"value 缺省":            {raw: `{"probe.quality": {"when": {"min_consecutive_failures": 1}}}`, wantErr: "value is required"},
			"value 非字符串":          {raw: `{"probe.quality": {"value": 3, "when": {"min_consecutive_failures": 1}}}`, wantErr: "value must be a string"},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				got, err := ParseLabels([]byte(tc.raw))
				require.Error(t, err, "脏值必须报错，不得折成空 labels")
				require.Contains(t, err.Error(), tc.wantErr)
				require.Empty(t, got, "解析失败时不得返回半填结果（空声明会静默变成「无 label」）")
			})
		}
	})

	t.Run("超过 8 条 label", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("{")
		for i := 0; i < ProbeMaxLabelsPerRule; i++ {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`"probe.l`)
			b.WriteString(string(rune('a' + i)))
			b.WriteString(`": {"value": "v", "when": {"min_consecutive_failures": 1}}`)
		}
		b.WriteString("}")
		_, err := ParseLabels([]byte(b.String()))
		require.NoError(t, err, "恰好 8 条合法")

		// 第 9 条 ⇒ 400 的判据在这里。
		over := strings.Replace(b.String(), `"probe.la"`, `"probe.lextra"`, 1) + ","
		over = strings.TrimSuffix(over, ",")
		extra := strings.TrimSuffix(over, "}") + `, "probe.lz": {"value": "v", "when": {"min_consecutive_failures": 1}}}`
		_, err = ParseLabels([]byte(extra))
		require.Error(t, err)
		require.Contains(t, err.Error(), "at most 8 allowed")
	})
}

// TestMarshalLabels 钉住落库字节的**规范形**：空声明写 `{}`（绝不写 `null`——
// 0012 的 shape CHECK 会判 false，把本该正常的行变成 500），且序列化幂等。
func TestMarshalLabels(t *testing.T) {
	body, err := MarshalLabels(nil)
	require.NoError(t, err)
	require.Equal(t, `{}`, string(body), "空声明必须写 {}，绝不写 null（shape CHECK 会判 false）")

	labels := qualityLabels(3)
	body, err = MarshalLabels(labels)
	require.NoError(t, err)
	require.JSONEq(t, `{"probe.quality": {"value": "degraded",
		"when": {"min_consecutive_answer_failures": 3}}}`, string(body))

	// 往返：Marshal → Parse 必须逐字段相等（写面 NormalizeLabels 就是这条路径）。
	back, err := ParseLabels(body)
	require.NoError(t, err)
	require.Equal(t, labels, back)

	// 确定性：同一个声明再序列化一次得到同一份字节（map 键有序）。
	again, err := MarshalLabels(back)
	require.NoError(t, err)
	require.Equal(t, string(body), string(again))

	// 两个独立实例的字节相等（写面与测试可以逐字节比较）。
	require.Equal(t, mustMarshalLabels(t, qualityLabels(3)), string(body))
}

// TestNormalizeLabels 钉住写面的唯一校验入口：Marshal + Parse 的往返 = 校验，且
// 非法声明（阈值 0 / 空 when / 未知事实）必须被拒——**写面与读面同一份判据**。
func TestNormalizeLabels(t *testing.T) {
	got, err := NormalizeLabels(qualityLabels(5))
	require.NoError(t, err)
	require.Equal(t, qualityLabels(5), got)

	_, err = NormalizeLabels(ProbeLabels{"probe.quality": {Value: "degraded",
		When: ProbeLabelWhen{ProbeLabelFactMinConsecutiveAnswerFailures: 0}}})
	require.Error(t, err, "阈值 0 让判据恒真，必须在写面就拒绝")
	require.Contains(t, err.Error(), "must be an integer >= 1")

	_, err = NormalizeLabels(ProbeLabels{"probe.quality": {Value: "degraded"}})
	require.Error(t, err, "空 when 会被序列化成 null ⇒ 必须拒（不是「无条件命中」）")

	_, err = NormalizeLabels(ProbeLabels{"probe.quality": {Value: "degraded",
		When: ProbeLabelWhen{"min_nope": 1}}})
	require.Error(t, err)
	require.Contains(t, err.Error(), `unknown fact "min_nope"`)

	_, err = NormalizeLabels(ProbeLabels{"quality": {Value: "degraded",
		When: ProbeLabelWhen{ProbeLabelFactMinConsecutiveFailures: 1}}})
	require.Error(t, err, "label key 必须有命名空间")
	require.Contains(t, err.Error(), "illegal label key")
}

// TestParseLabelKeyValue 钉住 `label=key=value` 查询参数（spec §4.4）：文法与声明
// 面同一份正则，非法 ⇒ 400 的判据。
func TestParseLabelKeyValue(t *testing.T) {
	good := []struct {
		raw  string
		want ProbeLabelKeyValue
	}{
		{"probe.quality=degraded", ProbeLabelKeyValue{Key: "probe.quality", Value: "degraded"}},
		{"a.b=x_1-2", ProbeLabelKeyValue{Key: "a.b", Value: "x_1-2"}},
	}
	for _, tc := range good {
		got, err := ParseLabelKeyValue(tc.raw)
		require.NoError(t, err, tc.raw)
		require.Equal(t, tc.want, got)
	}

	bad := []string{
		"",                       // 空
		"probe.quality",          // 缺 value
		"=degraded",              // 空 key
		"probe.quality=",         // 空 value
		"Quality=degraded",       // key 大写
		"quality=degraded",       // key 无命名空间
		"probe.quality=Degraded", // value 大写
		"probe.quality=degraded=extra",
	}
	for _, raw := range bad {
		_, err := ParseLabelKeyValue(raw)
		require.Error(t, err, "%q 必须被判非法（400 的判据）", raw)
	}
}

// TestLabelsRetiredSymbolsAbsent 是 domain 侧的**旧符号归零**门（spec §8 A17 的
// domain 半边）：`IsDegraded` / `DegradedThreshold` / `ProbeDefaultDegradedThreshold` /
// `ProbeMaxDegradedThreshold` 在**生产代码**（排除 `_test.go`）里 0 命中。
//
// 为什么在 domain 里也钉一次：A17 的 grep 是 shell 层的（全仓 4 个目录），而本包正是
// 「唯一判据」所在——一个被复活的 `IsDegraded` 会立刻造出第二套判据（与 `Match` 分叉），
// 且 grep 门在 CI 之外的本地改动里容易被跳过。这条门让它在 `go test ./internal/domain`
// 这一层就红。
func TestLabelsRetiredSymbolsAbsent(t *testing.T) {
	src := domainSourceWithoutTests(t)
	for _, retired := range []string{
		"IsDegraded", "HasFreshDegradedCondition", "DegradedOnly", "DegradedThreshold",
	} {
		require.NotContains(t, src, retired,
			"%s 已随 probe-labels-picker 退役：判据唯一实现在 ProbeLabels.Match", retired)
	}
}

// mustMarshalLabels 是测试内的 MarshalLabels 便捷包装。
func mustMarshalLabels(t *testing.T, labels ProbeLabels) string {
	t.Helper()
	body, err := MarshalLabels(labels)
	require.NoError(t, err)
	return string(body)
}

// domainSourceWithoutTests 拼起本包**非测试**源文件的原文（源码门的扫描面）。
//
// 与 repository 的 `repoSourceFiles` 同形（那里有更完整的剥注释版本）：本包的判据只要
// 「符号名是否还在生产代码里」，注释里提到退役符号名是**有益的**（说明历史），因此
// 这里刻意不剥注释——门禁只关心**标识符**：`IsDegraded(` 这类带括号的调用形态。
func domainSourceWithoutTests(t *testing.T) string {
	t.Helper()
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	var b strings.Builder
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(".", name))
		require.NoError(t, err)
		b.Write(body)
		b.WriteString("\n")
	}
	require.NotEmpty(t, b.String())
	return b.String()
}
