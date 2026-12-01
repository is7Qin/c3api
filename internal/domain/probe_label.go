// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// probe_label.go 是**规则声明的 label** 的共享类型与**唯一**判据实现
// （spec probe-labels-picker §4.2/§4.3）。
//
// label 在 probe-conditions 里是**代码常量**（`probe.quality=degraded` 硬编码在
// service/repository 两处），本规格把它改成**数据**：每条规则用 `probe_rules.labels`
// 声明自己要在账号级条件投影上打哪些标签、以及每个标签的判据。`probe.quality=degraded`
// 因此只是**种子之一**（0012 从 `degraded_threshold` 回填），加一个 label 不需要改代码。
//
// 数据形状（`labels` 是以 label key 为键的对象——对象天然保证 key 唯一）：
//
//	{"probe.quality": {"value": "degraded",
//	                   "when": {"min_consecutive_answer_failures": 3}}}
//
// 判据词表**封闭**（§2 非目标：不做 label 的表达式 DSL）：
//
//	min_consecutive_failures           consecutive_failures >= N          （任何 kind 都自增）
//	min_consecutive_answer_failures    kind='answer' AND consecutive_answer_failures >= N
//	min_latency_ms                     latency_ms >= N                    （所有 kind 都记时延）
//
// 两个「唯一实现」：
//   - **校验/解析**只有 `ParseLabels`（fail-closed：未知事实键、非 object、阈值 <1、非法
//     key/value、>8 条、`when` 空或非 object 一律报错，**绝不**折成 `{}`）；
//   - **判定**只有 `Match`（SQL 侧另有一段表达，按 spec §4.3 的三面分工，等价性由
//     `TestLabelsSQLMatchesDomain` 的真库对撞锚定）。
//
// **本函数的 import 面仍然只有 stdlib**（bytes/encoding/json/fmt/regexp）：domain 不做
// IO、不认识仓储。SQL 侧的表达在 repository，service 只做搬运。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
)

// label 的判据词表（封闭，三值）。
//
// 新增一条事实 = 改这里 + 改 §4.3 的两段 SQL 表达 + 改 openapi 的 `ProbeLabelWhen`
// 描述 + 前端的事实下拉。**不是**配置项。
const (
	// ProbeLabelFactMinConsecutiveFailures：`consecutive_failures >= N`。
	// 任何 kind 的 fail 都会推进这个计数（domain.Observe），因此它**没有** kind 前置项。
	ProbeLabelFactMinConsecutiveFailures = "min_consecutive_failures"
	// ProbeLabelFactMinConsecutiveAnswerFailures：`kind = 'answer' AND
	// consecutive_answer_failures >= N`。
	//
	// ⚠ **kind 前置项是硬要求，删掉它就是回归**（spec §4.2 / 评审 C3 的真库证伪）：
	// `Observe` 的初值取 `prev.ConsecutiveAnswerFailures`，只有 assertion=true 才清零、
	// 只有 `kind=answer && assertion=false` 才自增——所以一条 answer 规则改成
	// reachability 之后，状态行里的**旧计数会继续存在**，直到下一次探测重写它；而
	// states 列表**不判新鲜度**（§4.3(b)/U5）。没有这个前置项，`reachability + caf=3`
	// 会命中一条它根本不该命中的 label（真库实测：加前置项 t → f）。
	//
	// 这也正是上一单 `degraded_threshold > 0`（由 0010 的双向 CHECK 派生自 kind）在做
	// 的事——本规格只是把它显式写成谓词，不是「等价重构」。
	ProbeLabelFactMinConsecutiveAnswerFailures = "min_consecutive_answer_failures"
	// ProbeLabelFactMinLatencyMS：`latency_ms >= N`。所有 kind 都记时延（status_code=0
	// 的本地失败也记实测值），因此它**没有** kind 前置项。
	ProbeLabelFactMinLatencyMS = "min_latency_ms"

	// ProbeMaxLabelsPerRule 是单条规则声明的 label 上限。
	//
	// 上限不是成本机制（label 是读面求值），而是**读面可读性**与「一条规则用 label
	// 表达策略」这条边界：8 条已经足够表达「质量/成本/渠道」三族，再多就说明有人把
	// label 当成了自由文本备注。超过 ⇒ 400。
	ProbeMaxLabelsPerRule = 8
	// ProbeLabelMaxWhenFacts 是单个 label 的 `when` 事实数上限（1..3，AND 关系）。
	ProbeLabelMaxWhenFacts = 3
)

// label key / value 的 wire 文法（spec §4.2）。
//
// key 必须有命名空间（至少一段 `.`）：`probe.quality` 而不是 `quality`——label 会
// 出现在账号级条件投影上，`degraded` 这种裸名迟早与另一个域的词撞。
var (
	probeLabelKeyRE   = regexp.MustCompile(`^[a-z][a-z0-9]*(\.[a-z0-9]+)+$`)
	probeLabelValueRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
)

// probeLabelFacts 是封闭词表（判据侧的唯一来源）。
var probeLabelFacts = map[string]struct{}{
	ProbeLabelFactMinConsecutiveFailures:       {},
	ProbeLabelFactMinConsecutiveAnswerFailures: {},
	ProbeLabelFactMinLatencyMS:                 {},
}

// ProbeLabelWhen 是一个 label 的判据：事实键 → 阈值（**AND** 关系，1..3 条）。
//
// 阈值类型是 int64 而不是 int：`latency_ms` 是 int64（毫秒，实测值可能很大），
// 阈值与之比较时不该有 int 宽度的隐藏上限。
type ProbeLabelWhen map[string]int64

// ProbeLabelSpec 是一个 label 的声明：值 + 判据。
type ProbeLabelSpec struct {
	// Value 是 label 的值（`^[a-z][a-z0-9_-]{0,31}$`）。
	Value string
	// When 是判据（1..3 条，AND）。空 map ⇒ 非法（「无条件命中的 label」是配置错误，
	// 不是「永远显示」——后者会让整张条件表的每一行都带上它）。
	When ProbeLabelWhen
}

// ProbeLabels 是一条规则声明的全部 label（key → spec）。空 map = 该规则不声明任何
// label（**合法状态**，不是错误：§5 的降级面）。
type ProbeLabels map[string]ProbeLabelSpec

// ProbeLabelKeyValue 是 `label` 查询参数的解析结果（`key=value`）。
//
// 它是 states 列表**过滤**面的入参形状（spec §4.3(a)）：单键单值，与
// `label=probe.quality=degraded` 一一对应。多条 label 的 OR 语义不在本规格范围内
// ——一次只过滤一个 (key, value)，需要多维过滤就取多次。
type ProbeLabelKeyValue struct {
	Key   string
	Value string
}

// ParseLabels 解析 `probe_rules.labels` 的 jsonb 值，**fail-closed**。
//
// 容错的只有一种输入：空字节（缺失/零值，等价于 `{}` —— 与 `ParseTargets` 同口径）。
// 其余一律报错，且**不得**折成 `{}`：空 labels 的语义是「这条规则不打任何 label」，
// 把脏值折成空 labels 等于把「不知道它想打什么」静默降级成「它什么都没说」——
// 与 `targets_corrupt` 的三面处置同理（行为面 400 / 展示面 `labels_corrupt` /
// worker 跳过并计数）。
//
// 校验清单（spec §4.2 的每一格，A4 逐条断言）：
//   - 顶层必须是 object（`null`/数组/标量都是错）；
//   - key 匹配 `^[a-z][a-z0-9]*(\.[a-z0-9]+)+$`（至少一段命名空间）；
//   - 每条 label ≤ ProbeMaxLabelsPerRule 条；
//   - spec 必须是 object 且**只**含 `value` / `when` 两个键（未知键是脏值，不是
//     「多出来的无害字段」——`ParseTargets` 同款立场）；
//   - `value` 必须存在并匹配 `^[a-z][a-z0-9_-]{0,31}$`；
//   - `when` 必须是 object，含 1..ProbeLabelMaxWhenFacts 个键，键来自封闭词表，
//     值是**字面整数**且 ≥1。
//
// 关于「字面整数」：`json.Number.Int64()` 只接受十进制整数字面量，`1.5` 与 `1e3` 都会被
// 拒绝。写面（`NormalizeLabels`）只会产生整数字面量，因此这条严格性只影响手改过的
// 库内值——那种情况本来就该落 `labels_corrupt`。
func ParseLabels(raw []byte) (ProbeLabels, error) {
	if len(raw) == 0 {
		return ProbeLabels{}, nil
	}
	if string(raw) == "null" {
		return ProbeLabels{}, fmt.Errorf("probe labels: must be a JSON object, got null")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ProbeLabels{}, fmt.Errorf("probe labels: must be a JSON object: %w", err)
	}
	if len(obj) > ProbeMaxLabelsPerRule {
		return ProbeLabels{}, fmt.Errorf("probe labels: %d labels declared, at most %d allowed",
			len(obj), ProbeMaxLabelsPerRule)
	}
	out := make(ProbeLabels, len(obj))
	for key, specRaw := range obj {
		if !probeLabelKeyRE.MatchString(key) {
			return ProbeLabels{}, fmt.Errorf("probe labels: illegal label key %q", key)
		}
		spec, err := parseProbeLabelSpec(key, specRaw)
		if err != nil {
			return ProbeLabels{}, err
		}
		out[key] = spec
	}
	return out, nil
}

// parseProbeLabelSpec 解析单条 label 的声明（错误文案点名 label 与字段，A5 要求
// 「文案指到具体 label」）。
func parseProbeLabelSpec(key string, raw json.RawMessage) (ProbeLabelSpec, error) {
	if string(raw) == "null" {
		return ProbeLabelSpec{}, fmt.Errorf("probe labels: %q: spec must be an object, got null", key)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ProbeLabelSpec{}, fmt.Errorf("probe labels: %q: spec must be an object: %w", key, err)
	}
	for name := range fields {
		switch name {
		case "value", "when":
		default:
			return ProbeLabelSpec{}, fmt.Errorf("probe labels: %q: unknown field %q", key, name)
		}
	}
	rawValue, ok := fields["value"]
	if !ok {
		return ProbeLabelSpec{}, fmt.Errorf("probe labels: %q: value is required", key)
	}
	var value string
	if err := json.Unmarshal(rawValue, &value); err != nil {
		return ProbeLabelSpec{}, fmt.Errorf("probe labels: %q: value must be a string", key)
	}
	if !probeLabelValueRE.MatchString(value) {
		return ProbeLabelSpec{}, fmt.Errorf("probe labels: %q: illegal value %q", key, value)
	}
	rawWhen, ok := fields["when"]
	if !ok {
		return ProbeLabelSpec{}, fmt.Errorf("probe labels: %q: when is required", key)
	}
	when, err := parseProbeLabelWhen(key, rawWhen)
	if err != nil {
		return ProbeLabelSpec{}, err
	}
	return ProbeLabelSpec{Value: value, When: when}, nil
}

// parseProbeLabelWhen 解析 `when`（1..3 条封闭词表事实，阈值 ≥1 的字面整数）。
//
// `when` 为空对象是**错**（spec §4.2：1..3 个键）：「无条件命中」的 label 会让条件表
// 的每一行都带上它，那不是「更宽的判据」而是配置事故。
func parseProbeLabelWhen(key string, raw json.RawMessage) (ProbeLabelWhen, error) {
	if string(raw) == "null" {
		return nil, fmt.Errorf("probe labels: %q: when must be an object, got null", key)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("probe labels: %q: when must be an object: %w", key, err)
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("probe labels: %q: when must declare 1..%d facts", key, ProbeLabelMaxWhenFacts)
	}
	if len(fields) > ProbeLabelMaxWhenFacts {
		return nil, fmt.Errorf("probe labels: %q: when declares %d facts, at most %d allowed",
			key, len(fields), ProbeLabelMaxWhenFacts)
	}
	out := make(ProbeLabelWhen, len(fields))
	for fact, rawThreshold := range fields {
		if _, ok := probeLabelFacts[fact]; !ok {
			return nil, fmt.Errorf("probe labels: %q: unknown fact %q", key, fact)
		}
		threshold, err := parseProbeLabelThreshold(rawThreshold)
		if err != nil {
			return nil, fmt.Errorf("probe labels: %q: when.%s: %w", key, fact, err)
		}
		out[fact] = threshold
	}
	return out, nil
}

// parseProbeLabelThreshold 解析一个阈值：必须是 ≥1 的**整数字面量**。
//
// `N >= 1` 不是可选的数据卫生（spec §4.2 的两次证伪）：阈值 0 让判据恒真（`x >= 0`），
// 于是那条 label 在**每一行**上都命中——一个「看起来更宽松」的配置把标识变成了噪声。
func parseProbeLabelThreshold(raw json.RawMessage) (int64, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	// 解到 `any` 再断言 `json.Number`：直接解到 `json.Number` 会让 JSON **字符串**
	// `"3"` 也被接受（json.Number 的底层是 string）——那正是「值必须是整数」这条
	// 判据最容易漏的一格。
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return 0, fmt.Errorf("threshold must be an integer >= 1")
	}
	num, ok := decoded.(json.Number)
	if !ok {
		return 0, fmt.Errorf("threshold must be an integer >= 1")
	}
	threshold, err := num.Int64()
	if err != nil {
		return 0, fmt.Errorf("threshold must be an integer >= 1, got %s", num.String())
	}
	if threshold < 1 {
		return 0, fmt.Errorf("threshold must be an integer >= 1, got %d", threshold)
	}
	return threshold, nil
}

// MarshalLabels 把 label 声明序列化成落库用的 jsonb 字节（`{}` = 无 label）。
//
// 规范形要求：**空声明写 `{}`，绝不写 `null`**——0012 的 shape CHECK 要求
// `jsonb_typeof(labels) = 'object'`，写 null 会让本来该是 400/200 的输入变成 500
// （与 `MarshalTargets` 同款纪律）。`encoding/json` 对 map 键排序，因此同一个
// ProbeLabels 恒产生同一份字节（写面与测试可以逐字节比）。
//
// 本函数**不做校验**：它只负责形状。校验的唯一入口是 `ParseLabels`
// （`NormalizeLabels` = Marshal + Parse）。
func MarshalLabels(l ProbeLabels) ([]byte, error) {
	obj := make(map[string]wireProbeLabelSpec, len(l))
	for key, spec := range l {
		when := make(map[string]int64, len(spec.When))
		for fact, threshold := range spec.When {
			when[fact] = threshold
		}
		obj[key] = wireProbeLabelSpec{Value: spec.Value, When: when}
	}
	body, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("probe labels: %w", err)
	}
	return body, nil
}

// wireProbeLabelSpec 是落库 JSON 的形状（`value` + `when` 两个键，与 ParseLabels 对齐）。
type wireProbeLabelSpec struct {
	Value string           `json:"value"`
	When  map[string]int64 `json:"when"`
}

// NormalizeLabels 是**写面**的唯一校验入口：Marshal + Parse 的往返。
//
// 为什么是往返而不是第二份校验函数：解析（`ParseLabels`，wire 面）与校验（写面）必须
// 是同一个判据，否则「能存进去」与「能读出来」会分叉——那种分叉的表现是保存成功、
// 列表页 `labels_corrupt=true`。往返让**校验实现只有一份**，同时顺手拿到规范形。
//
// 空声明（nil / 空 map）合法，返回空 ProbeLabels。
func NormalizeLabels(l ProbeLabels) (ProbeLabels, error) {
	body, err := MarshalLabels(l)
	if err != nil {
		return nil, err
	}
	return ParseLabels(body)
}

// ParseLabelKeyValue 解析 `label=key=value` 查询参数（spec §4.4），非法即报错。
//
// 文法与 `label` 的落库声明**同一份正则**（key/value），因此「能过滤的值」与「能声明的
// 值」不可能分叉。错误文案不回显整串原值里的 value 之外的东西——它不是敏感数据，
// 但也没有必要把一条用户输入原样搬进错误体。
func ParseLabelKeyValue(raw string) (ProbeLabelKeyValue, error) {
	key, value, ok := cutOnce(raw, '=')
	if !ok {
		return ProbeLabelKeyValue{}, fmt.Errorf("label filter must be key=value")
	}
	if !probeLabelKeyRE.MatchString(key) {
		return ProbeLabelKeyValue{}, fmt.Errorf("label filter: illegal label key %q", key)
	}
	if !probeLabelValueRE.MatchString(value) {
		return ProbeLabelKeyValue{}, fmt.Errorf("label filter: illegal label value %q", value)
	}
	return ProbeLabelKeyValue{Key: key, Value: value}, nil
}

// cutOnce 按第一个 sep 切分（value 自身可能含 `=`，虽然本词表不允许）。
func cutOnce(s string, sep rune) (before, after string, ok bool) {
	for i, r := range s {
		if r == sep {
			return s[:i], s[i+len(string(sep)):], true
		}
	}
	return s, "", false
}

// Match 求值一条规则声明的 label 在这一个状态格上的**结果**（key → value）。
//
// 这是 Go 侧的**唯一**判据实现（SQL 侧的等价表达在 repository，由
// `TestLabelsSQLMatchesDomain` 对撞）。逐条 label：`when` 里的事实**全部**成立才产出；
// 空 ProbeLabels / 空结果都返回**空对象**（契约 required，`{}` = 无 label）。
//
// kind 前置项（`min_consecutive_answer_failures`）在这里的落法是 `state.Kind`：
// 它由 states 查询的 `r.kind` 填充（`ProbeRuleState.Kind`，导出但不进契约），观测旁注
// 则用 `rule.Kind`（service 构造状态时显式带上）。空 Kind 按 answer 解释——与
// `ProbeRule.kindOrDefault` 同口径（存量零值规则/测试夹具按 answer 解释是既有语义）。
func (l ProbeLabels) Match(state ProbeRuleState) map[string]string {
	out := make(map[string]string, len(l))
	for key, spec := range l {
		if !spec.matchState(state) {
			continue
		}
		out[key] = spec.Value
	}
	return out
}

// matchState 报告**这一条** label 的判据是否成立（全部事实 AND）。
//
// 未知事实键 ⇒ 不命中（fail-closed）：解析器已经拒绝未知键，走到这里说明有人手拼了
// 一个 ProbeLabelSpec——静默当成「无条件」会造出一批永远显示的 label，正是本规格
// 要消灭的那类 fail-open。
func (s ProbeLabelSpec) matchState(state ProbeRuleState) bool {
	if len(s.When) == 0 {
		// 无条件判据 = 每一行都命中。解析器拒绝它；这里同样 fail-closed。
		return false
	}
	for fact, threshold := range s.When {
		switch fact {
		case ProbeLabelFactMinConsecutiveFailures:
			if int64(state.ConsecutiveFailures) < threshold {
				return false
			}
		case ProbeLabelFactMinConsecutiveAnswerFailures:
			// kind 前置项：**必须**先判 kind（spec §4.2 / 评审 C3）。
			if !probeKindIsAnswer(state.Kind) {
				return false
			}
			if int64(state.ConsecutiveAnswerFailures) < threshold {
				return false
			}
		case ProbeLabelFactMinLatencyMS:
			if state.LatencyMS < threshold {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// probeKindIsAnswer 把空 kind 归一成 answer（与 ProbeRule.kindOrDefault 同口径）。
func probeKindIsAnswer(kind string) bool {
	return kind == "" || kind == ProbeKindAnswer
}
