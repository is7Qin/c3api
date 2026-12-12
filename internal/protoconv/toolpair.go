// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

// 三条 chat→X 请求路径（`chat_to_resp` / `chat_to_mess` / `chat_to_gemini`）共用的
// **工具配对索引**（spec `backlog-behavior-fixes` S4）。
//
// 问题：chat 的 tool 消息只有**引用**（`tool_call_id`，或 legacy `role:"function"`
// 的 `name`＝函数名），函数名/id 在**前面的** assistant `tool_calls[]` 里。三条路径
// 此前各自为政（前两份实现**均已删除**，别按名字去找）：
//   - chat→gemini 维护一份 `callNames` map（声明时登记 id→name）；
//   - chat→mess 每条 tool 消息都把整个 `messages` 重扫一遍（`chatDeclaresToolCall`，
//     O(n²)），且丢了就**悄悄丢**（无计数）；
//   - chat→resp **根本不查**：孤儿结果照发 `call_id: <引用原文>`（legacy 时写的是
//     函数名，上游 400）。
//
// 现在只有三处，且都是单点：
//   - `toolPairIndex`（**每请求至多一次**扫 `messages` 建索引，且只在真遇到工具结果
//     时才建）；
//   - `toolPairRefsOf`（**引用抽取的唯一实现**：一条工具结果消息 → 它的两个引用位）；
//   - `pairToolResult`（**唯一裁决点**：未声明 ⇒ 计 `tool_result_orphan` 且丢弃，
//     三面口径一致）。
//
// 性能口径（spec §4 S4 的验收 + B 裁 I2）：配对扫描从「每条 tool 消息一遍」降到
// 「每请求至多一遍」，**与工具结果条数 k 无关**；k 放大时也不许回退成 repeated
// scan（B 裁实测过那条回退路径让 k>8 比 BASE 更慢）。索引是一个**值**（内联 8 条，
// `toolPairInlineCap`），与持有它的遍历闭包同一次分配 ⇒ 常见请求**零额外分配**；
// 声明数超过内联容量时，第 9 条起进 `spill`——**首次溢出才分配**的一次堆切片。
// `TestHotPathAllocs` + `TestToolPairAllocsNotAboveBase` 钉分配面，
// `BenchmarkToolPairDeclScale` 钉 k=8/50/100/200 的耗时（同一夹具在 BASE 上跑同一条
// 命令对照）。
//
// 口径边界（别把「每请求一遍」读成「总成本与 k 无关」）：**扫描**是每请求一遍，
// **查找**却是对内联 + spill 的线性扫 ⇒ k 条结果 × O(k) 次**短字符串比较**。这是
// 刻意的：k 是"一次请求里的并行工具调用数"，常见个位数到几十，扫一个小数组比建
// map 更快、也不多一次分配；而 BASE 在 k 放大时的成本是每条结果把 messages **重新
// gjson 解析**一遍——量级差在"解析"上，不在"比较"上（k=200 实测 mess 4.3ms → 0.36ms，
// 见包 `AGENTS.md` 的 S4 段与实现报告的基准表）。

import (
	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// toolResultOrphanKey 工具结果回配不到已声明调用的**请求面**丢弃键。
//
// 与 `gemini_req.go` 的 `geminiReqDropToolResultOrphan` 是同一个语义、同一个字面
// （`tool_result_orphan`）：五个「上游按调用 id/名字回配工具结果」的方向
// （chat→resp / chat→mess / 以及 resp、mess→gemini）都归这一个键——同一个线上
// 症状只有一个可查的名字。这里留一个**别名**而不是新字面，是为了三条 chat 源路径
// 的调用点读起来不像是「借 gemini 的键」。
const toolResultOrphanKey = geminiReqDropToolResultOrphan

// toolPairInlineCap 索引的内联容量：常见请求的并行调用数远小于此；超出才给
// `spill` 分配第一块。改这个值不影响语义，只影响分配面。
const toolPairInlineCap = 8

// toolPairRef 一条**已声明**的调用（assistant `tool_calls[]` 的一项）。
type toolPairRef struct {
	id    string // call id（未加引号：配对键）
	name  string // 函数名（未加引号；"" = 声明里没写名字）
	idRaw string // call id 的原字面（**含引号**）：目标面写 `tool_use_id` / `call_id` 用
}

// toolPairIndex 请求级的工具配对索引：已声明调用的集合，按 id 与按函数名两种查法
// 都扫**同一份**数据（ID/名字各只有一份来源，不会两处漂移）。
//
// **惰性**（`built`）+ **常见请求零额外分配**：索引是一个**值**，声明在持有消息
// 遍历闭包的那个函数里——闭包逃逸时它跟着进闭包环境（同一次分配），不像"传指针"
// 那样必须给结构体单独上一次堆。没有工具结果的请求连 `build` 都不会跑（热路径的
// 绝大多数）。
//
// 为什么不是两张 map：调用数是个位数到几十，线性扫一个小数组比建 map 更快也更省
// （map 每请求都要一次分配 + 扩容）。
//
// `spill` 是为「声明数 > 内联容量」准备的**第二段连续存储**，只在真溢出时才分配。
// 两条禁令（每条都是踩过的坑）：
//   - **不许把 `inline` 取切片**（`inline[:n]`）：那会让整个索引被判「内容逃逸」
//     ⇒ 单独上一次堆 ⇒ 热路径 +1 分配（本次修复踩过，`TestHotPathAllocs` 拦住）。
//   - **不许在查不到时回退重扫 `messages`**（B 裁 I2）：那是「每条工具结果重扫
//     一遍声明」= BASE 的 O(n²) 形态，实测让 k>8 从 19.2µs/322µs/1.15ms/4.32ms
//     涨到 474µs/1.63ms/6.24ms+——比 BASE 更慢，而头注释还写着「与条数无关」。
//     溢出只搬数据，不搬查询方式：`refByID`/`refByName` 扫 inline + spill。
type toolPairIndex struct {
	built  bool          // build 已经跑过（= 本次请求确实有工具结果需要回配）
	n      int           // 已内联的声明数（< toolPairInlineCap）
	spill  []toolPairRef // 第 9 条起的声明（**首次溢出才分配**；nil = 没溢出）
	inline [toolPairInlineCap]toolPairRef
}

// add 登记一条已声明的调用（内联满了进 spill；不搬已有数据）。
func (ix *toolPairIndex) add(ref toolPairRef) {
	if ix.n < toolPairInlineCap {
		ix.inline[ix.n] = ref
		ix.n++
		return
	}
	if ix.spill == nil {
		// 首块按内联容量预分配：常见溢出请求（9~16 条声明）一块就够，
		// 之后 append 按倍增长。不预分配会让 8 条溢出付 4 次分配（cap 1/2/4/8）。
		ix.spill = make([]toolPairRef, 0, toolPairInlineCap)
	}
	ix.spill = append(ix.spill, ref)
}

// build **一次**扫 `messages[]` 收齐所有已声明调用（`pairToolResult` 首次用到时
// 才调）。`ForEach` 而不是 `.Array()`：后者给整数组分配一个 Result 切片。
func (ix *toolPairIndex) build(msgs gjson.Result) {
	ix.built = true
	walkToolDecls(msgs, func(ref toolPairRef) bool {
		ix.add(ref)
		return true
	})
}

// walkToolDecls 遍历 `messages[]` 里**所有已声明**的工具调用（声明的唯一抽取点）。
// `fn` 返回 false 提前停。
//
// 只认 `role:"assistant"` 的 `tool_calls[]`；**没有 call id 的声明不算**——三个目标
// 协议的引用位都是 call id（mess 的 `tool_use_id`、resp 的 `call_id`、gemini 的
// `functionResponse.name` 也靠 id→name 映射），无法被引用的声明不是配对候选。
func walkToolDecls(msgs gjson.Result, fn func(ref toolPairRef) bool) {
	if !msgs.IsArray() {
		return
	}
	more := true
	msgs.ForEach(func(_, m gjson.Result) bool {
		if !rawStrEq(m.Get("role").Raw, "assistant") {
			return true
		}
		tcs := m.Get("tool_calls")
		if !tcs.IsArray() {
			return true
		}
		tcs.ForEach(func(_, tc gjson.Result) bool {
			// `Get` 而不是 `ForEach` 逐键遍历：对象 `ForEach` 会给每个键值做一次
			// 解析（含字符串反转义 ⇒ 分配），热路径上这是白给的成本；`Get` 零分配。
			id := tc.Get("id")
			if id.Type != gjson.String || len(id.Raw) <= 2 {
				return true // 没有 call id ⇒ 不可配对
			}
			more = fn(toolPairRef{id: id.Str, name: tc.Get("function").Get("name").Str, idRaw: id.Raw})
			return more
		})
		return more
	})
}

// refByID 按 call id 找已声明的调用（id 未加引号）。inline 与 spill 是同一份声明的
// 两段存储，查法不变（先内联后溢出：常见请求一次命中）。
func (ix *toolPairIndex) refByID(id string) (toolPairRef, bool) {
	for i := 0; i < ix.n; i++ {
		if ref := ix.inline[i]; ref.id == id {
			return ref, true
		}
	}
	for i := range ix.spill {
		if ref := ix.spill[i]; ref.id == id {
			return ref, true
		}
	}
	return toolPairRef{}, false
}

// refByName 按函数名找已声明的调用（legacy `role:"function"` 的 `name` 是**函数名**，
// 不是 call id）。同名多条时取第一条（chat 协议里函数名在一次请求内唯一）。
func (ix *toolPairIndex) refByName(name string) (toolPairRef, bool) {
	for i := 0; i < ix.n; i++ {
		if ref := ix.inline[i]; ref.name == name {
			return ref, true
		}
	}
	for i := range ix.spill {
		if ref := ix.spill[i]; ref.name == name {
			return ref, true
		}
	}
	return toolPairRef{}, false
}

// toolPairRefsOf 一条工具结果消息 → 它的两个**引用位**：这是**唯一的抽取实现**
// （三条 chat→X 路径都调它，B 裁 A-Minor-1）。
//
// 引用是**字段**事实，不是角色事实：`tool_call_id` 是权威引用，`name` 是 legacy
// 兜底（函数名）。三种形状一律同解——只有 id / 只有 name / 两者都有（`pairToolResult`
// 让 id 优先且**不**回退按名查）。此前三面各判一次（gemini 无条件传两个字段、
// mess/resp 按 `role=="function"` 二选一）⇒ 混合形状（`role:"tool"` 带 name 无 id、
// `role:"function"` 带 tool_call_id 无 name）在**同一份请求**上三面行为不同。
//
// 为什么按字段而不按角色收窄：引用只在一个地方被验证——「是不是**已声明**过的
// 调用」（`pairToolResult`）。字段来自哪一行不改变这条安全属性，而按角色忽略客户端
// 明确给出的引用，会把本可配上的结果变成孤儿（计 `tool_result_orphan` 且丢弃）。
//
// **声明里的** id/函数名才是目标面的写出值（`toolPairRef.idRaw`/`.name`）；消息里的
// 引用只用于查找——legacy 消息没有 call id，目标面要的却是 id。
func toolPairRefsOf(msg gjson.Result) (idRef, nameRef string) {
	return msg.Get("tool_call_id").Str, msg.Get("name").Str
}

// pairToolResult 工具结果的**唯一裁决点**（三条 chat→X 路径共用）：
//
//   - `idRef` 非空（`tool_call_id`）⇒ 按 call id 配对；
//   - 否则 `nameRef` 非空（legacy `role:"function"` 的 `name`）⇒ 按函数名配对，
//     命中后写**声明里的 call id**（legacy 消息没有 id，目标面要的却是 id）；
//   - 都空 / 都查不到 ⇒ 计 `tool_result_orphan` 并返回 false（调用方丢弃）。
//
// 返回的 `toolPairRef` 带声明里的原字面 `idRaw` 与函数名（gemini 面写
// `functionResponse.name`）。`msgs` **只**用于首次建索引（`built == false` 时一次
// 全扫）：建好之后不再读它，没有工具结果的请求因此一次都不扫、也不额外分配。
func (ix *toolPairIndex) pairToolResult(msgs gjson.Result, dir domain.ProtocolConvert, idRef, nameRef string) (toolPairRef, bool) {
	if idRef != "" || nameRef != "" {
		if !ix.built {
			ix.build(msgs)
		}
		if idRef != "" {
			// id 优先且**不回退**按名查：`tool` 消息的 id 是权威引用，id 查不到
			// 就是孤儿（拿同名字段里的东西回退会掩盖客户端伪造的 id）。
			if ref, ok := ix.refByID(idRef); ok {
				return ref, true
			}
		} else if ref, ok := ix.refByName(nameRef); ok {
			return ref, true
		}
	}
	noteReqDrop(dir, toolResultOrphanKey)
	return toolPairRef{}, false
}
