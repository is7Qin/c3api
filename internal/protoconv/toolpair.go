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
// 现在只有一处：`toolPairIndex`（**每请求至多一次**扫 `messages` 建索引，且只在
// 真遇到工具结果时才建）+ `pairToolResult`（**唯一裁决点**：未声明 ⇒ 计
// `tool_result_orphan` 且丢弃，三面口径一致）。
//
// 性能口径（spec §4 S4 的验收）：配对扫描从「每条 tool 消息一遍」降到「每请求至多
// 一遍」，与工具结果条数无关。索引是一个**值**（内联 8 条，`toolPairInlineCap`），
// 与持有它的遍历闭包同一次分配 ⇒ 常见请求**零额外分配**（`TestHotPathAllocs` +
// `TestToolPairAllocsNotAboveBase` 钉住，两者都拿 BASE 实测数字对照）。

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

// toolPairInlineCap 索引的内联容量：常见请求的并行调用数远小于此；超出才退化成
// 「查不到就回退整表重扫」（`overflow`）。改这个值不影响语义，只影响扫描/分配面。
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
// **惰性**（`built`）+ **零额外分配**：索引是一个**值**，声明在持有消息遍历闭包的
// 那个函数里——闭包逃逸时它跟着进闭包环境（同一次分配），不像"传指针"那样必须给
// 结构体单独上一次堆。没有工具结果的请求连 `build` 都不会跑（热路径的绝大多数）。
//
// 为什么不是两张 map：调用数是个位数到几十，线性扫一个小数组比建 map 更快也更省
// （map 每请求都要一次分配 + 扩容）。
//
// 结构体里**不许有切片字段、也不许把 `inline` 取切片**：那会让整个索引被判「内容
// 逃逸」→ 单独上一次堆 → 热路径 +1 分配（本次修复踩过，`TestHotPathAllocs` 拦住）。
type toolPairIndex struct {
	built    bool // build 已经跑过（= 本次请求确实有工具结果需要回配）
	n        int  // 已内联的声明数
	overflow bool // 声明数超过内联容量（罕见）：查不到时回退整表重扫
	inline   [toolPairInlineCap]toolPairRef
}

// add 登记一条已声明的调用（满了只置 `overflow`，不搬数据）。
func (ix *toolPairIndex) add(ref toolPairRef) {
	if ix.n < toolPairInlineCap {
		ix.inline[ix.n] = ref
		ix.n++
		return
	}
	ix.overflow = true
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

// walkToolDecls 遍历 `messages[]` 里**所有已声明**的工具调用（`build` 与溢出回退
// 共用这一份抽取：声明形状只在这里读一次）。`fn` 返回 false 提前停。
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

// refByID 按 call id 找已声明的调用（id 未加引号）。
func (ix *toolPairIndex) refByID(id string) (toolPairRef, bool) {
	for i := 0; i < ix.n; i++ {
		if ref := ix.inline[i]; ref.id == id {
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
	return toolPairRef{}, false
}

// pairToolResult 工具结果的**唯一裁决点**（三条 chat→X 路径共用）：
//
//   - `idRef` 非空（`tool_call_id`）⇒ 按 call id 配对；
//   - 否则 `nameRef` 非空（legacy `role:"function"` 的 `name`）⇒ 按函数名配对，
//     命中后写**声明里的 call id**（legacy 消息没有 id，目标面要的却是 id）；
//   - 都空 / 都查不到 ⇒ 计 `tool_result_orphan` 并返回 false（调用方丢弃）。
//
// 返回的 `toolPairRef` 带声明里的原字面 `idRaw` 与函数名（gemini 面写
// `functionResponse.name`）。`msgs` 只用于**首次**建索引（`built == false` 时一次
// 全扫）与溢出回退：没有工具结果的请求因此一次都不额外扫、也不额外分配。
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
		if ix.overflow {
			// 声明数超过内联容量的罕见请求：回退成整表重扫（不缓存，O(n)/次——
			// 与 BASE 的每条结果一遍同量级，语义与内联路径完全一致）。
			if ref, ok := scanToolDecls(msgs, idRef, nameRef); ok {
				return ref, true
			}
		}
	}
	noteReqDrop(dir, toolResultOrphanKey)
	return toolPairRef{}, false
}

// scanToolDecls 溢出回退：直接扫一遍 messages 找匹配（`idRef` 优先）。
func scanToolDecls(msgs gjson.Result, idRef, nameRef string) (toolPairRef, bool) {
	var hit toolPairRef
	found := false
	walkToolDecls(msgs, func(ref toolPairRef) bool {
		if idRef != "" {
			if ref.id != idRef {
				return true
			}
		} else if ref.name != nameRef {
			return true
		}
		hit, found = ref, true
		return false
	})
	return hit, found
}
