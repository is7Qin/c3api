// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

// 内容模型门禁（spec §3.6）：(a) 成员↔行↔anchor、(a2) 段不相交、(a3) 掩码完整性、
// (b) 结构等价、(b2) 语义一致、(d′) 输出词表、(e) 分配门。
//
// 这些断言的价值全部来自**期望值独立于实现手写**：(b) 的期望切片不是从
// contentmodel.go 复制的，成员清单的权威副本是 testdata/members.tsv，
// anchor 的权威副本是 testdata/spec/{anchors,excerpts}.tsv。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/stretchr/testify/require"
)

// --- TSV 读取 ---

// tsvRows 读取 TSV（首行不是表头：文件本身逐行即数据），返回非空行。
func tsvRows(t *testing.T, path string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var out [][]string
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		out = append(out, fields)
	}
	return out
}

func kindName(k kind) string {
	switch k {
	case kindPart:
		return "part"
	case kindItem:
		return "item"
	case kindField:
		return "field"
	case kindChatKey:
		return "key"
	}
	return "?"
}

func (r row) anyRoleName() string {
	if r.anyRole {
		return "true"
	}
	return "false"
}

// --- 测试专用符号（生产代码零引用，故只活在测试编译单元里）---

// dirTarget 方向 → 目标协议（(b2)/(d′) 取词表用）。
func dirTarget(d direction) target {
	switch d {
	case dirChatToResp, dirMessToResp, dirChatToRespResp:
		return tgtResp
	case dirChatToMess, dirRespToMess, dirRespToMessResp, dirChatToMessResp:
		return tgtMess
	case dirMessToChatReq, dirRespToChatReq:
		return tgtChat
	default:
		return tgtChat
	}
}

// shapeName shape → 成员名（冷路径：(a)/(b2) 断言与失败信息用；由成员常量表
// 生成）。只被测试读取，故不进生产二进制的 BSS/init。
var shapeName = func() [shapeCount]string {
	var names [shapeCount]string
	for d := direction(0); d < dirCount; d++ {
		for _, m := range membersOf(d) {
			names[m.sh] = m.name
		}
	}
	return names
}()

// --- (a) 成员 ↔ 行 ↔ anchor（双向）---

// TestMembersTSVInSync (a)①：testdata/members.tsv ↔ rowsXXX 逐方向一一对应。
// 更新方式：TSV_UPDATE=1 go test ./internal/protoconv -run TestMembersTSVInSync
func TestMembersTSVInSync(t *testing.T) {
	const path = "testdata/members.tsv"
	if os.Getenv("TSV_UPDATE") == "1" {
		var b strings.Builder
		for d := direction(0); d < dirCount; d++ {
			// 每个成员必须在 rowsOf(d) 里有行。原写法 `ok || !rw.anyRole` 是
			// 恒真断言（掩码外 ok=false 且 anyRole=false ⇒ 条件恒成立），等于
			// 没断言；这里改成「逐成员回读 rowsOf」的存在性判定。
			rows := rowsOf(d)
			for _, m := range membersOf(d) {
				found := false
				for _, rw := range rows {
					if rw.sh == m.sh {
						found = true
						break
					}
				}
				require.True(t, found, "每个成员必须有行：%s", m.name)
			}
			for _, rw := range rowsOf(d) {
				b.WriteString(strings.Join([]string{
					dirName[d], shapeName[rw.sh], kindName(rw.kind), rw.anyRoleName(),
					dirName[d] + "/" + shapeName[rw.sh],
				}, "\t"))
				b.WriteString("\n")
			}
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
		return
	}

	rows := tsvRows(t, path)
	byDir := map[string][][]string{}
	for _, f := range rows {
		require.Len(t, f, 5, "members.tsv 每行五列：dir/member/kind/anyRole/AnchorRef")
		byDir[f[0]] = append(byDir[f[0]], f)
	}

	seenMember := map[string]bool{}
	seenAnchor := map[string]bool{}
	for d := direction(0); d < dirCount; d++ {
		name := dirName[d]
		want := byDir[name]
		require.NotEmpty(t, want, "方向 %s 在 members.tsv 里没有行", name)

		var got [][]string
		for _, rw := range rowsOf(d) {
			member := shapeName[rw.sh]
			require.NotEmpty(t, member, "行 %d 没有对应成员名", rw.sh)
			key := name + "/" + member
			require.False(t, seenMember[key], "成员重复：%s", key)
			seenMember[key] = true
			got = append(got, []string{name, member, kindName(rw.kind), rw.anyRoleName(), key})
		}
		require.ElementsMatch(t, want, got, "方向 %s 的 members.tsv 与 rows 必须一一对应", name)
	}

	// (a)③ members.tsv 的 AnchorRef ↔ anchors.tsv 的 (dir, member) 双向 ElementsMatch
	//
	// **只对内容模型的三份规范生效**：spec §8(m) 的 contract_client_to_chat 锚点
	// 指向契约表的**物理行**（`line` 是 TSV 行号、`member` 存 rule_id），不属于
	// members.tsv 的成员全集；它由 contract_client_to_chat_test.go 的
	// TestContractAnchorsVerified 单独核验（行存在性 / excerpt ⊆ expect / rule_id
	// 是 assertRule 实参）。把两类锚点混在一起比对，会让"合同表加一行"这种
	// 无关改动把成员表门禁打红。
	var fromMembers, fromAnchors []string
	for _, f := range rows {
		fromMembers = append(fromMembers, f[4])
	}
	for _, f := range tsvRows(t, "testdata/spec/anchors.tsv") {
		require.Len(t, f, 5, "anchors.tsv 每行五列：dir/member/spec_file/line/excerpt")
		if f[2] == contractSpecFile {
			continue
		}
		key := f[0] + "/" + f[1]
		require.False(t, seenAnchor[key], "anchor 重复：%s", key)
		seenAnchor[key] = true
		fromAnchors = append(fromAnchors, key)
	}
	require.ElementsMatch(t, fromMembers, fromAnchors, "每个成员恰好一条 anchor（野 anchor / 缺 anchor 都要红）")

	// (a)④ anchors ⊆ excerpts（逐三元组）⑤ excerpts 每条至少被用一次 ⑥ 片段 ≤120B
	used := map[string]bool{}
	for _, f := range tsvRows(t, "testdata/spec/anchors.tsv") {
		require.Contains(t, []string{"resp", "mess", "chat", contractSpecFile}, f[2],
			"spec_file 只能是三份内容模型规范或契约表（§8(d) 白名单）")
		if f[2] == contractSpecFile {
			// 契约锚点的 excerpt 来自契约表 expect 列，与 excerpts.tsv 无关。
			require.LessOrEqual(t, len(f[4]), 120, "anchor 片段必须 ≤120B：%s", f[1])
			continue
		}
		triple := f[2] + "\t" + f[3] + "\t" + f[4]
		used[triple] = true
		require.LessOrEqual(t, len(f[4]), 120, "anchor 片段必须 ≤120B：%s", f[1])
		require.NotEmpty(t, f[4])
	}
	unused := 0
	for _, f := range tsvRows(t, "testdata/spec/excerpts.tsv") {
		require.Len(t, f, 3, "excerpts.tsv 每行三列：spec_file/line/excerpt")
		require.LessOrEqual(t, len(f[2]), 120, "excerpt 片段必须 ≤120B")
		if !used[f[0]+"\t"+f[1]+"\t"+f[2]] {
			unused++
		}
	}
	require.Zero(t, unused, "excerpts.tsv 每条摘录至少要被一条 anchor 使用")
}

// --- (b) 结构等价（期望切片独立手写）---

func rowRole(sh shape, roles uint8, k kind, name string, pol policy) row {
	return row{sh: sh, roles: roles, kind: k, name: name, pol: pol}
}

func rowAnn(sh shape, roles uint8, k kind, name string, pol policy) row {
	return row{sh: sh, roles: roles, kind: k, name: name, pol: pol, ann: true}
}

func rowAny(sh shape, k kind, name string, pol policy) row {
	return row{sh: sh, anyRole: true, kind: k, name: name, pol: pol}
}

// TestRowsStructuralEquality (b)：[]row 与手写期望切片逐项相等（含 ann），
// 且每行必须满足 anyRole || roles != 0（哨兵行的 roles==0 合法）。
func TestRowsStructuralEquality(t *testing.T) {
	cases := []struct {
		dir  direction
		want []row
	}{
		{dirChatToResp, []row{
			rowRole(shCSysdevText, rmSystem|rmDeveloper, kindItem, "message", polMap),
			rowRole(shCUserText, rmUser, kindItem, "message", polMap),
			rowRole(shCUserImgURL, rmUser, kindItem, "message", polMap),
			rowRole(shCUserImgData, rmUser, kindItem, "message", polMap),
			rowRole(shCUserImgBare64, rmUser, kindItem, "message", polMap),
			rowRole(shCUserAudio, rmUser, kindItem, "", polDrop),
			rowRole(shCUserFileData, rmUser, kindItem, "message", polMap),
			rowRole(shCUserFileID, rmUser, kindItem, "", polDrop),
			rowAnn(shCAsstText, rmAsst, kindItem, "message", polMap),
			rowRole(shCAsstRefusal, rmAsst, kindItem, "message", polMap),
			rowRole(shCAsstOtherParts, rmAsst, kindItem, "", polDrop),
			rowRole(shCAsstToolFunction, rmAsst, kindItem, "function_call", polMap),
			rowRole(shCAsstToolCustom, rmAsst, kindItem, "", polDrop),
			rowRole(shCToolMsg, rmTool, kindItem, "function_call_output", polMap),
			rowRole(shCFunctionMsg, rmTool, kindItem, "function_call_output", polMap),
			rowAny(shCTail, kindItem, "", polDrop),
		}},
		{dirChatToMess, []row{
			rowRole(shCMSysdevText, rmSystem|rmDeveloper, kindItem, "", polOmit),
			rowRole(shCMUserText, rmUser, kindItem, "message", polMap),
			rowRole(shCMUserImgURL, rmUser, kindItem, "message", polMap),
			rowRole(shCMUserImgData, rmUser, kindItem, "message", polMap),
			rowRole(shCMUserImgBare64, rmUser, kindItem, "", polDrop),
			rowRole(shCMUserAudio, rmUser, kindItem, "", polDrop),
			rowRole(shCMUserFileData, rmUser, kindItem, "", polDrop),
			rowRole(shCMUserFileID, rmUser, kindItem, "", polDrop),
			rowRole(shCMAsstText, rmAsst, kindItem, "message", polMap),
			rowRole(shCMAsstRefusal, rmAsst, kindItem, "message", polTextDegrade),
			rowRole(shCMAsstOtherParts, rmAsst, kindItem, "", polDrop),
			rowRole(shCMAsstToolFunction, rmAsst, kindItem, "message", polMap),
			rowRole(shCMAsstToolCustom, rmAsst, kindItem, "", polDrop),
			rowRole(shCMToolMsg, rmTool, kindItem, "message", polMap),
			rowRole(shCMFunctionMsg, rmTool, kindItem, "message", polMap),
			rowAny(shCMTail, kindItem, "", polDrop),
		}},
		{dirMessToResp, []row{
			rowRole(shMUserText, rmUser, kindItem, "message", polMap),
			rowRole(shMAsstText, rmAsst, kindItem, "message", polMap),
			rowRole(shMUserImgBase64, rmUser, kindItem, "message", polMap),
			rowRole(shMUserImgURL, rmUser, kindItem, "message", polMap),
			rowRole(shMUserImgFileID, rmUser, kindItem, "", polDrop),
			rowRole(shMAsstImgBase64, rmAsst, kindItem, "", polDrop),
			rowRole(shMAsstImgURL, rmAsst, kindItem, "", polDrop),
			rowRole(shMAsstImgFileID, rmAsst, kindItem, "", polDrop),
			rowRole(shMUserDocB64TextContent, rmUser, kindItem, "", polDrop),
			rowRole(shMUserDocFileID, rmUser, kindItem, "", polDrop),
			rowRole(shMUserDocURL, rmUser, kindItem, "message", polMap),
			rowRole(shMUserSearchResult, rmUser, kindItem, "", polDrop),
			rowRole(shMAsstSearchResult, rmAsst, kindItem, "", polDrop),
			rowRole(shMAsstToolUse, rmAsst, kindItem, "function_call", polMap),
			rowRole(shMToolResultString, rmUser, kindItem, "function_call_output", polMap),
			rowRole(shMToolResultArrayText, rmUser, kindItem, "function_call_output", polMap),
			rowRole(shMToolResultArrayNoText, rmUser, kindItem, "function_call_output", polMap),
			rowRole(shMToolResultNoContent, rmUser, kindItem, "function_call_output", polMap),
			rowRole(shMToolResultNestedMedia, rmUser, kindItem, "function_call_output", polMap),
			rowRole(shMThinking, rmAsst, kindItem, "reasoning", polMap),
			rowRole(shMRedactedThinking, rmAsst, kindItem, "reasoning", polMap),
			rowAny(shMTail, kindItem, "", polDrop),
			rowAny(shMTopSystem, kindField, "instructions", polMap),
		}},
		{dirRespToMess, []row{
			rowRole(shRMsgUserInputText, rmUser, kindItem, "message", polMap),
			rowRole(shRMsgUserOutputText, rmUser, kindItem, "message", polMap),
			rowRole(shRMsgAsstInputText, rmAsst, kindItem, "message", polMap),
			rowRole(shRMsgUserImgURL, rmUser, kindItem, "message", polMap),
			rowRole(shRMsgUserImgDataURL, rmUser, kindItem, "message", polMap),
			rowRole(shRMsgUserImgOther, rmUser, kindItem, "", polDrop),
			rowRole(shRMsgUserImgFileID, rmUser, kindItem, "", polDrop),
			rowRole(shRMsgUserFileURL, rmUser, kindItem, "message", polMap),
			rowRole(shRMsgUserFileID, rmUser, kindItem, "", polDrop),
			rowRole(shRMsgUserFileData, rmUser, kindItem, "", polDrop),
			rowRole(shRMsgUserInputAudio, rmUser, kindItem, "", polDrop),
			rowRole(shRMsgSysdevText, rmSystem|rmDeveloper, kindItem, "", polOmit),
			rowRole(shRMsgAsstOutputText, rmAsst, kindItem, "message", polMap),
			rowRole(shRMsgAsstRefusal, rmAsst, kindItem, "message", polTextDegrade),
			rowRole(shRMsgAsstMedia, rmAsst, kindItem, "", polDrop),
			rowRole(shRFunctionCall, rmAsst, kindItem, "function_call", polMap),
			rowRole(shRReasoning, rmAsst, kindItem, "reasoning", polMap),
			rowAny(shRItemReference, kindItem, "", polDrop),
			rowAny(shRTail, kindItem, "", polDrop),
			rowRole(shRFcoString, rmUser, kindPart, "tool_result", polMap),
			rowRole(shRFcoArrayText, rmUser, kindPart, "tool_result", polMap),
			rowRole(shRFcoArrayNoText, rmUser, kindPart, "tool_result", polMap),
		}},
		{dirRespToChat, []row{
			rowRole(shXMessageOutputText, rmAsst, kindChatKey, "content", polMap),
			rowRole(shXMessageRefusal, rmAsst, kindChatKey, "content", polMap),
			rowRole(shXFunctionCall, rmAsst, kindChatKey, "tool_calls", polMap),
			rowRole(shXReasoning, rmAsst, kindChatKey, "reasoning_content", polMap),
			rowRole(shXMessageMedia, rmAsst, kindChatKey, "", polDrop),
			rowAny(shXTail, kindChatKey, "", polDrop),
		}},
		{dirRespToMessResp, []row{
			rowRole(shYOutputText, rmAsst, kindPart, "text", polMap),
			rowRole(shYRefusal, rmAsst, kindPart, "text", polTextDegrade),
			rowRole(shYFunctionCall, rmAsst, kindPart, "tool_use", polMap),
			rowRole(shYReasoning, rmAsst, kindPart, "thinking", polMap),
			rowAny(shYTail, kindPart, "", polDrop),
		}},
		{dirMessToChatReq, []row{
			rowAny(shMCSysText, kindField, "messages", polMap),
			rowAny(shMCSysBlock, kindField, "messages", polMap),
			rowRole(shMCUserText, rmUser, kindChatKey, "content", polMap),
			rowRole(shMCUserImgB64, rmUser, kindChatKey, "content", polMap),
			rowRole(shMCUserImgURL, rmUser, kindChatKey, "content", polMap),
			rowRole(shMCUserDoc, rmUser, kindChatKey, "", polDrop),
			rowRole(shMCUserTR, rmUser, kindChatKey, "tool_call_id", polMap),
			rowRole(shMCUserTRErr, rmUser, kindChatKey, "tool_call_id", polMap),
			rowRole(shMCUserTRImg, rmUser, kindChatKey, "tool_call_id", polMap),
			rowRole(shMCAsstText, rmAsst, kindChatKey, "content", polMap),
			rowRole(shMCAsstToolUse, rmAsst, kindChatKey, "tool_calls", polMap),
			rowRole(shMCAsstThinking, rmAsst, kindChatKey, "reasoning_content", polMap),
			rowRole(shMCAsstRedacted, rmAsst, kindChatKey, "", polDrop),
			rowAny(shMCTools, kindField, "tools", polMap),
			rowAny(shMCToolStrict, kindField, "tools", polMap),
			rowAny(shMCToolChoiceStr, kindField, "tool_choice", polMap),
			rowAny(shMCToolChoiceTool, kindField, "tool_choice", polMap),
			rowAny(shMCToolChoiceParallel, kindField, "parallel_tool_calls", polMap),
			rowAny(shMCMaxTokens, kindField, "max_completion_tokens", polMap),
			rowAny(shMCStop, kindField, "stop", polMap),
			rowAny(shMCMetaUser, kindField, "user", polMap),
		}},
		{dirRespToChatReq, []row{
			rowAny(shRCInstructions, kindField, "messages", polMap),
			rowAny(shRCInputStr, kindField, "messages", polMap),
			rowRole(shRCMsgText, rmSystem|rmDeveloper|rmUser, kindChatKey, "content", polMap),
			rowRole(shRCMsgImg, rmUser, kindChatKey, "content", polMap),
			rowRole(shRCMsgFile, rmUser, kindChatKey, "", polDrop),
			rowRole(shRCFunctionCall, rmAsst, kindChatKey, "tool_calls", polMap),
			rowAny(shRCFunctionCallOutput, kindChatKey, "tool_call_id", polMap),
			rowRole(shRCReasoning, rmAsst, kindChatKey, "reasoning_content", polMap),
			rowRole(shRCEncrypted, rmAsst, kindChatKey, "", polDrop),
			rowAny(shRCMaxOut, kindField, "max_completion_tokens", polMap),
			rowAny(shRCTools, kindField, "tools", polMap),
			rowAny(shRCToolsStrict, kindField, "tools", polMap),
			rowAny(shRCToolChoice, kindField, "tool_choice", polMap),
			rowAny(shRCTextFormat, kindField, "response_format", polMap),
			rowAny(shRCEffort, kindField, "reasoning_effort", polMap),
			rowAny(shRCPrevID, kindField, "previous_response_id", polReject),
		}},
		{dirChatToMessResp, []row{
			rowRole(shCM2Text, rmAsst, kindPart, "text", polMap),
			rowRole(shCM2Tool, rmAsst, kindPart, "tool_use", polMap),
			rowRole(shCM2ToolBadArgs, rmAsst, kindPart, "tool_use", polMap),
			rowRole(shCM2Reasoning, rmAsst, kindPart, "thinking", polMap),
			rowAny(shCM2Finish, kindField, "", polMap),
			rowAny(shCM2UsageNet, kindUsage, "input_tokens", polMap),
			rowAny(shCM2UsageCached, kindUsage, "cache_read_input_tokens", polMap),
			rowAny(shCM2UsageWrite, kindUsage, "cache_creation_input_tokens", polMap),
			rowAny(shCM2UsageOut, kindUsage, "output_tokens", polMap),
			rowAny(shCM2DropReasoningTokens, kindUsage, "", polDrop),
			rowAny(shCM2DropLogprobs, kindUsage, "", polDrop),
		}},
		{dirChatToRespResp, []row{
			rowRole(shCCText, rmAsst, kindPart, "output_text", polMap),
			rowRole(shCCFunctionCall, rmAsst, kindItem, "function_call", polMap),
			rowRole(shCCReasoning, rmAsst, kindItem, "reasoning", polMap),
			rowAny(shCCStatus, kindField, "", polMap),
			rowAny(shCCIncomplete, kindField, "", polMap),
			rowAny(shCCUsageNet, kindUsage, "input_tokens", polMap),
			rowAny(shCCUsageCached, kindUsage, "input_tokens_details", polMap),
			rowAny(shCCUsageWrite, kindUsage, "input_tokens_details", polMap),
			rowAny(shCCUsageOut, kindUsage, "output_tokens", polMap),
			rowAny(shCCReasoningTokens, kindUsage, "output_tokens_details", polMap),
		}},
		{dirMessToChatResp, []row{
			rowRole(shZText, rmAsst, kindChatKey, "content", polMap),
			rowRole(shZThinking, rmAsst, kindChatKey, "reasoning_content", polMap),
			rowRole(shZToolUse, rmAsst, kindChatKey, "tool_calls", polMap),
			rowRole(shZMedia, rmAsst, kindChatKey, "", polDrop),
			rowAny(shZTail, kindChatKey, "", polDrop),
		}},
	}
	covered := map[direction]bool{}
	for _, c := range cases {
		covered[c.dir] = true
		got := rowsOf(c.dir)
		require.Equal(t, c.want, got, "方向 %s 的行数据与手写期望不一致", dirName[c.dir])
		for _, rw := range got {
			require.True(t, rw.anyRole || rw.roles != 0, "行 %s 既不是哨兵也没写 role 掩码", shapeName[rw.sh])
			require.NotZero(t, rw.pol, "行 %s 的策略必须是显式值（零值是 polUnknown）", shapeName[rw.sh])
		}
	}
	require.Len(t, covered, int(dirCount), "七个方向必须都有期望切片")
}

// --- (a2) 段不相交 ---

func TestShapeSegmentsDisjoint(t *testing.T) {
	segs := make([][]shape, 0, dirCount)
	for d := direction(0); d < dirCount; d++ {
		var seg []shape
		for _, m := range membersOf(d) {
			seg = append(seg, m.sh)
		}
		require.NotEmpty(t, seg, "方向 %s 没有成员", dirName[d])
		segs = append(segs, seg)
	}
	for i := 0; i < len(segs); i++ {
		for j := i + 1; j < len(segs); j++ {
			in := map[shape]bool{}
			for _, sh := range segs[i] {
				in[sh] = true
			}
			for _, sh := range segs[j] {
				require.False(t, in[sh], "方向 %s 与 %s 的 shape 段相交（shape=%d）", dirName[direction(i)], dirName[direction(j)], sh)
			}
		}
	}
	// 成员名全局唯一（同一 shape 不得两义）
	names := map[string]shape{}
	for d := direction(0); d < dirCount; d++ {
		for _, m := range membersOf(d) {
			if prev, ok := names[m.name]; ok {
				require.Equal(t, prev, m.sh, "成员名 %s 绑定了两个 shape", m.name)
			}
			names[m.name] = m.sh
		}
	}
}

// --- (a3) 掩码完整性 ---

func TestRoleMaskCoverage(t *testing.T) {
	allRoles := []role{roleSystem, roleDeveloper, roleUser, roleAssistant, roleTool}
	for d := direction(0); d < dirCount; d++ {
		expected := dirRoles[d]
		require.NotZero(t, expected, "方向 %s 必须声明期望 role 集", dirName[d])

		var union uint8
		for _, rw := range rowsOf(d) {
			if rw.anyRole {
				continue // 哨兵行不参与 role 覆盖判定
			}
			// ② 非哨兵行 roles ⊆ expectedRoles(dir)
			require.Zero(t, rw.roles&^expected, "方向 %s 的行 %s 掩码含期望集外的 role", dirName[d], shapeName[rw.sh])
			union |= rw.roles
		}
		// ① 排除哨兵行后 union(roles) ⊇ expectedRoles(dir)
		require.Zero(t, expected&^union, "方向 %s 的期望 role 未被任何行覆盖", dirName[d])

		// ③ 掩码外 polUnknown；哨兵行永不踩空
		for _, rw := range rowsOf(d) {
			for _, r := range allRoles {
				got, ok := lookup(d, rw.sh, r)
				if rw.anyRole || rw.roles&roleBit(r) != 0 {
					require.True(t, ok, "方向 %s 行 %s 对 role %s 应命中", dirName[d], shapeName[rw.sh], roleName(r))
					require.Equal(t, rw.pol, got.pol, "命中的行策略必须与表一致")
					continue
				}
				require.False(t, ok, "方向 %s 行 %s 对 role %s 不应命中", dirName[d], shapeName[rw.sh], roleName(r))
				require.Equal(t, polUnknown, got.pol, "掩码外必须是 polUnknown（不得是 polDrop）")
			}
		}
	}
	// 未知 role 与掩码外同口径
	got, ok := lookup(dirChatToResp, shCUserText, roleInvalid)
	require.False(t, ok)
	require.Equal(t, polUnknown, got.pol)
}

// --- (b2) 语义一致（按 kind 选词表）---

func TestRowNamesInVocab(t *testing.T) {
	requestDirs := map[direction]bool{
		dirChatToResp: true, dirChatToMess: true, dirMessToResp: true, dirRespToMess: true,
		dirMessToChatReq: true, dirRespToChatReq: true,
	}
	for d := direction(0); d < dirCount; d++ {
		tgt := dirTarget(d)
		for _, rw := range rowsOf(d) {
			if rw.name == "" {
				continue // ∅ 行不参与名词判定
			}
			if rw.pol == polReject {
				// polReject 行**不写出任何字段**（整请求 400），故它的 name 不在
				// 目标词表里 —— 语义由 TestRespChatRejectRowsCovered 钉住。
				continue
			}
			switch rw.kind {
			case kindPart:
				require.False(t, rw.anyRole, "部件行的 name 必须按 role 判定，不能是哨兵行：%s", shapeName[rw.sh])
				for _, r := range []role{roleSystem, roleDeveloper, roleUser, roleAssistant, roleTool} {
					if rw.roles&roleBit(r) == 0 {
						continue
					}
					require.True(t, inVocab(partVocab(tgt, r), rw.name),
						"方向 %s 行 %s 的 name=%q 不在 partVocab(%s) 内", dirName[d], shapeName[rw.sh], rw.name, roleName(r))
				}
			case kindItem:
				vocab := itemVocabOut
				if requestDirs[d] {
					vocab = itemVocabIn
				}
				require.True(t, inVocab(vocab, rw.name), "方向 %s 行 %s 的 name=%q 不在项类型词表内", dirName[d], shapeName[rw.sh], rw.name)
			case kindChatKey:
				require.True(t, inVocab(chatKeyVocab, rw.name), "方向 %s 行 %s 的 name=%q 不在 chat 键词表内", dirName[d], shapeName[rw.sh], rw.name)
			case kindField:
				vocab := fieldVocab
				if tgt == tgtChat {
					vocab = chatReqVocab
				}
				require.True(t, inVocab(vocab, rw.name), "方向 %s 行 %s 的 name=%q 不在字段词表内", dirName[d], shapeName[rw.sh], rw.name)
			case kindUsage:
				require.True(t, inVocab(usageVocab, rw.name), "方向 %s 行 %s 的 name=%q 不在用量词表内", dirName[d], shapeName[rw.sh], rw.name)
			default:
				require.Fail(t, "行的 kind 未定义", shapeName[rw.sh])
			}
		}
	}
}

// TestVocabSelfComplete §3.5 自完整性：词表逐元素硬编码比对（新增名词必须同时
// 改词表与期望）。
func TestVocabSelfComplete(t *testing.T) {
	require.ElementsMatch(t, []string{"input_text", "input_image", "input_file"}, partVocab(tgtResp, roleUser))
	require.ElementsMatch(t, []string{"input_text"}, partVocab(tgtResp, roleSystem))
	require.ElementsMatch(t, []string{"input_text"}, partVocab(tgtResp, roleDeveloper))
	require.ElementsMatch(t, []string{"output_text", "refusal"}, partVocab(tgtResp, roleAssistant))
	require.ElementsMatch(t, []string{"text", "image", "tool_result", "document"}, partVocab(tgtMess, roleUser))
	require.ElementsMatch(t, []string{"text", "thinking", "redacted_thinking", "tool_use"}, partVocab(tgtMess, roleAssistant))
	require.Nil(t, partVocab(tgtChat, roleAssistant), "chat 目标不适用 partVocab（content 是字符串）")

	require.ElementsMatch(t, []string{"message", "function_call", "function_call_output", "reasoning"}, itemVocabIn)
	require.ElementsMatch(t, []string{"message", "function_call", "reasoning"}, itemVocabOut)
	require.ElementsMatch(t, []string{"content", "tool_calls", "reasoning_content", "tool_call_id"}, chatKeyVocab)
	require.ElementsMatch(t, []string{"id", "object", "created", "model", "choices", "index", "delta", "role", "finish_reason", "usage"}, chatFrameKeys)
	require.ElementsMatch(t, []string{"instructions", "system", "messages"}, fieldVocab)
	require.ElementsMatch(t, []string{
		"messages", "tools", "tool_choice", "parallel_tool_calls",
		"max_completion_tokens", "stop", "user",
		"response_format", "reasoning_effort",
	}, chatReqVocab)
	require.ElementsMatch(t, []string{
		"input_tokens", "output_tokens", "total_tokens",
		"cache_read_input_tokens", "cache_creation_input_tokens",
		"input_tokens_details", "output_tokens_details",
	}, usageVocab)
	require.ElementsMatch(t, []string{
		"response.created", "response.output_item.added", "response.output_item.done",
		"response.output_text.delta", "response.reasoning_summary_text.delta",
		"response.function_call_arguments.delta", "response.completed", "response.failed", "error",
	}, respEventVocab)
	require.ElementsMatch(t, []string{
		"message_start", "content_block_start", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop", "error",
	}, messEventVocab)
	require.NotContains(t, itemVocabOut, "function_call_output", "function_call_output 只属请求向")
}

// --- A4：停因表与既有换算函数一致 ---

// TestStopMapMatchesLiveMapping A4 落点：换算函数现在直接查 contentmodel.go 的表，
// 故「表 vs 函数」的循环必然等价；为避免它退化成恒真断言，前半段用**独立手写**
// 的字面期望钉住表的语义（表里少一条/多一条/改错值都在这里红）。
func TestStopMapMatchesLiveMapping(t *testing.T) {
	// resp incomplete_details.reason → chat finish_reason
	for _, c := range []struct{ reason, want string }{
		{"content_filter", "content_filter"},
		{"steered", "stop"},
		{"max_output_tokens", "length"},
		{"max_messages", "length"},
		{"", "length"},               // 缺 reason
		{"unknown_reason", "length"}, // 未登记 → 默认
	} {
		require.Equal(t, c.want, chatFinishFromIncomplete(c.reason), "chat finish_reason：%q", c.reason)
	}
	// resp incomplete_details.reason → mess stop_reason
	for _, c := range []struct{ reason, want string }{
		{"content_filter", "refusal"},
		{"steered", "end_turn"},
		{"max_output_tokens", "max_tokens"},
		{"max_messages", "max_tokens"},
		{"", "max_tokens"},
		{"unknown_reason", "max_tokens"},
	} {
		require.Equal(t, c.want, messStopFromIncomplete(c.reason), "mess stop_reason：%q", c.reason)
	}
	// mess stop_reason → chat finish_reason
	for _, c := range []struct{ reason, want string }{
		{"tool_use", "tool_calls"},
		{"max_tokens", "length"},
		{"model_context_window_exceeded", "length"},
		{"refusal", "content_filter"},
		{"end_turn", "stop"},
		{"stop_sequence", "stop"},
		{"pause_turn", "stop"},
		{"compaction", "stop"},
		{"", "stop"},
	} {
		require.Equal(t, c.want, messStopToChatFinish(c.reason), "mess→chat 停因：%q", c.reason)
	}

	// 反向：表里每一行都必须真的被查表命中（行被删/被改都会与上面冲突）。
	for _, r := range stopMapIncomplete {
		require.Equal(t, r.chat, chatFinishFromIncomplete(r.incomplete), "chat finish_reason 与停因表不一致：%s", r.incomplete)
		require.Equal(t, r.mess, messStopFromIncomplete(r.incomplete), "mess stop_reason 与停因表不一致：%s", r.incomplete)
	}
	require.Equal(t, stopDefaultIncomplete.chat, chatFinishFromIncomplete("max_output_tokens"))
	require.Equal(t, stopDefaultIncomplete.mess, messStopFromIncomplete("max_output_tokens"))
	// 正向查表是**首命中**：表里 tool_use 出现两行（第二行的 chat 值是 deprecated
	// 的 function_call，只为反向查表而存在），正向必须仍取第一行。
	firstByMess := map[string]string{}
	for _, r := range messStopToChat {
		if _, ok := firstByMess[r.mess]; !ok {
			firstByMess[r.mess] = r.chat
		}
		require.Equal(t, firstByMess[r.mess], messStopToChatFinish(r.mess), "mess→chat 停因表不一致：%s", r.mess)
	}
	// 反向也是首命中：chat 侧同样不唯一（max_tokens 与
	// model_context_window_exceeded 都映到 length），故每行只需与**该 chat 值的
	// 第一个 mess 值**一致；含只为反向存在的那一行（function_call → tool_use）。
	firstByChat := map[string]string{}
	for _, r := range messStopToChat {
		if _, ok := firstByChat[r.chat]; !ok {
			firstByChat[r.chat] = r.mess
		}
	}
	for _, r := range messStopToChat {
		require.Equal(t, firstByChat[r.chat], messStopFromChat(r.chat), "chat→mess 停因表不一致：%s", r.chat)
	}
	// chat 全集的每个值都必须落在表的像集内（非单射 ⇒ 不要求 round-trip 恒等）。
	messImage := map[string]bool{}
	for _, r := range messStopToChat {
		messImage[r.mess] = true
	}
	for _, chat := range []string{"stop", "length", "tool_calls", "content_filter", "function_call"} {
		got := messStopFromChat(chat)
		require.True(t, messImage[got], "chat finish_reason %q 反查出的 stop_reason %q 不在表像集内", chat, got)
	}
	// 未命中兜底：end_turn 由表命中得到（值不变），未知值仍走 end_turn（不得空串）。
	require.Equal(t, messStopToChatDefault, messStopToChatFinish("end_turn"))
	require.Equal(t, "end_turn", messStopFromChat("no_such_finish_reason"))
	require.NotEmpty(t, messStopFromChat(""))

	// mess stop_reason → gemini finishReason（**独立手写**的期望值，钉住表的语义：
	// gemini 词表不经 chat 中转，`max_tokens` 必须是 MAX_TOKENS 而不是 OTHER）。
	for _, c := range []struct{ reason, want string }{
		{"end_turn", "STOP"},
		{"stop_sequence", "STOP"},
		{"pause_turn", "STOP"},
		{"tool_use", "STOP"},
		{"max_tokens", "MAX_TOKENS"},
		{"model_context_window_exceeded", "MAX_TOKENS"},
		{"refusal", "SAFETY"},
		{"compaction", "OTHER"}, // 未登记（新版本值）→ 默认
		{"no_such_reason", "OTHER"},
		{"", "OTHER"},
	} {
		require.Equal(t, c.want, messStopToGeminiFinish(c.reason), "mess→gemini 停因：%q", c.reason)
	}
	// 反向：表里每一行都必须真的被查表命中（行被删/被改都会与上面冲突）。
	for _, r := range messStopToGemini {
		require.Equal(t, r.gemini, messStopToGeminiFinish(r.mess), "gemini finishReason 与停因表不一致：%s", r.mess)
		// gemini 的 finishReason 词表只有 5 个值（spec §5.2），表里不得出现别的。
		require.Contains(t, []string{"STOP", "MAX_TOKENS", "SAFETY", "RECITATION", "OTHER"}, r.gemini,
			"停因表 %s 的 gemini 值不在词表内：%s", r.mess, r.gemini)
	}
	require.NotEqual(t, "STOP", messStopToGeminiDefault, "未知 stop_reason 不得冒充正常结束")
}

// --- (e) 分配门 ---

// TestHotPathAllocs (e)：主路径分配数不得超过基线（chat→resp 6 allocs/op）。
// 输入形状与 BenchmarkConvertRequestChatToResp 相同（无图片）。
func TestHotPathAllocs(t *testing.T) {
	body := []byte(benchChatReqBody)
	allocs := testing.AllocsPerRun(200, func() {
		out, err := ConvertRequest(body, domain.ProtocolConvertChatToResp)
		if err != nil {
			t.Fatal(err)
		}
		benchSink = out
	})
	require.LessOrEqual(t, allocs, float64(6), "热路径分配回归：%.1f allocs/op > 6", allocs)
}

// --- (d′) 输出词表（两套，带 role 维度）---

// roleFromName 解码后的 role 字符串 → role。
func roleFromName(s string) role {
	switch s {
	case "system":
		return roleSystem
	case "developer":
		return roleDeveloper
	case "user":
		return roleUser
	case "assistant":
		return roleAssistant
	case "tool":
		return roleTool
	}
	return roleInvalid
}

// checkPartList 校验 content/内容块数组的部件类型过词表。
func checkPartList(t *testing.T, tgt target, r role, v any) {
	t.Helper()
	list, ok := v.([]any)
	if !ok {
		return
	}
	vocab := partVocab(tgt, r)
	for _, p := range list {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := pm["type"].(string)
		require.True(t, inVocab(vocab, typ), "部件类型 %q 不在 partVocab(%s, %s) 内", typ, targetName(tgt), roleName(r))
	}
}

func targetName(tg target) string {
	switch tg {
	case tgtResp:
		return "resp"
	case tgtMess:
		return "mess"
	}
	return "chat"
}

// checkItems 校验项数组的项类型与 message 项内容部件。
func checkItems(t *testing.T, tgt target, items []any, vocab []string) {
	t.Helper()
	for _, it := range items {
		item, ok := it.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := item["type"].(string)
		require.True(t, inVocab(vocab, typ), "项类型 %q 不在词表内", typ)
		r := roleFromName(stringOf(item["role"]))
		if r == roleInvalid {
			// 无 role 的项（function_call_output）不做 role 维度的部件判定
			continue
		}
		checkPartList(t, tgt, r, item["content"])
	}
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

// checkMessages 校验 mess messages[] 的块类型与 chat message 的键。
func checkMessages(t *testing.T, msgs []any) {
	t.Helper()
	for _, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		checkPartList(t, tgtMess, roleFromName(stringOf(msg["role"])), msg["content"])
	}
}

// checkChatMessage chat 目标的 assistant message：content 必须是字符串或 null
// （chat 目标不适用 partVocab），其余键必须来自 chat 键词表。
func checkChatMessage(t *testing.T, msg map[string]any) {
	t.Helper()
	for k := range msg {
		if k == "role" {
			continue
		}
		require.True(t, inVocab(chatKeyVocab, k), "chat message 出现词表外的键 %q", k)
	}
	if v, ok := msg["content"]; ok && v != nil {
		_, isStr := v.(string)
		require.True(t, isStr, "chat 目标的 content 必须是字符串（不适用 partVocab）")
	}
}

// checkFrame 校验一帧 SSE：顶层 type ∈ 事件名域、项类型 ∈ 项词表、帧内部件按
// role 过 partVocab；chat 帧校验顶层键与 delta 键。
func checkFrame(t *testing.T, tgt target, payload []byte) {
	t.Helper()
	if !json.Valid(payload) {
		return // [DONE] 等非 JSON 载荷
	}
	var m map[string]any
	require.NoError(t, json.Unmarshal(payload, &m))
	if tgt == tgtChat {
		for k := range m {
			require.True(t, inVocab(chatFrameKeys, k), "chat 帧顶层出现词表外的键 %q", k)
		}
		if choices, ok := m["choices"].([]any); ok {
			for _, c := range choices {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				if delta, ok := cm["delta"].(map[string]any); ok {
					for k := range delta {
						// delta.role 是 chat 流式的角色前导（属帧级 role 声明，
						// 见 chatFrameKeys），不是消息体内容键。
						if k == "role" {
							continue
						}
						require.True(t, inVocab(chatKeyVocab, k), "chat delta 出现词表外的键 %q", k)
					}
				}
			}
		}
		return
	}
	vocab := eventVocabOf(tgt)
	// spec §8(b2)：目标帧**必须**带字符串 type —— 写成 `if ok` 会让"漏了 type 的
	// 帧"静默通过（等于该帧不参与任何词表校验）。
	typ, ok := m["type"].(string)
	require.True(t, ok, "目标帧必须带字符串 type 字段")
	require.True(t, inVocab(vocab, typ), "事件类型 %q 不在 %s 事件域内", typ, targetName(tgt))
	if tgt != tgtResp {
		return
	}
	if item, ok := m["item"].(map[string]any); ok {
		r := roleFromName(stringOf(item["role"]))
		if r == roleInvalid {
			r = roleAssistant // item 缺 role → 回落 assistant
		}
		require.True(t, inVocab(itemVocabOut, stringOf(item["type"])), "帧内 item 类型 %q 不在项词表内", stringOf(item["type"]))
		checkPartList(t, tgtResp, r, item["content"])
	}
	if resp, ok := m["response"].(map[string]any); ok {
		if output, ok := resp["output"].([]any); ok {
			checkItems(t, tgtResp, output, itemVocabOut)
		}
	}
}

// checkGoldenOutput (d′) 主体：按用例的目标协议选校验路径（每个用例自带
// vocab 方向与是否流式，不做形态嗅探）。
func checkGoldenOutput(t *testing.T, c goldenCase, out string) {
	t.Helper()
	tgt := dirTarget(c.vocab)
	if c.stream {
		for _, frame := range strings.Split(out, "\n---\n") {
			for _, line := range strings.Split(frame, "\n") {
				if p, ok := strings.CutPrefix(line, "data: "); ok {
					checkFrame(t, tgt, []byte(p))
				}
			}
		}
		return
	}
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &m))
	switch tgt {
	case tgtResp:
		if items, ok := m["input"].([]any); ok { // resp 请求
			checkItems(t, tgtResp, items, itemVocabIn)
			return
		}
		items, ok := m["output"].([]any) // resp 响应
		require.True(t, ok, "resp 目标必须带 input 或 output")
		checkItems(t, tgtResp, items, itemVocabOut)
	case tgtMess:
		if msgs, ok := m["messages"].([]any); ok { // mess 请求
			checkMessages(t, msgs)
			return
		}
		checkPartList(t, tgtMess, roleAssistant, m["content"]) // mess 响应
	default: // chat
		if choices, ok := m["choices"].([]any); ok { // chat 响应
			for _, c := range choices {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				if msg, ok := cm["message"].(map[string]any); ok {
					checkChatMessage(t, msg)
				}
			}
			return
		}
		// chat 请求：assistant message 的 content 必须是字符串
		if msgs, ok := m["messages"].([]any); ok {
			for _, mv := range msgs {
				if mm, ok := mv.(map[string]any); ok && stringOf(mm["role"]) == "assistant" {
					checkChatMessage(t, mm)
				}
			}
		}
	}
}

// TestOutputStreamVocab (d′)：全部黄金用例的输出过词表（含 SSE 帧）。
// RT1（assistant 项只收 output_text/refusal）在这里才有唯一门禁。
func TestOutputStreamVocab(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			out := c.run(t)
			checkGoldenOutput(t, c, out)
		})
	}
}

// --- M1 四处缺陷修正的判别力（缺一即 FAIL）---

// TestM1AssistantTextIsOutputText §4 修正 1：chat assistant 历史文本 →
// resp output_text + annotations:[]（字节级，键序不得变）。
func TestM1AssistantTextIsOutputText(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":"hello"}]}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	require.Contains(t, string(out),
		`{"content":[{"annotations":[],"text":"hello","type":"output_text"}],"role":"assistant","type":"message"}`,
		"assistant 文本必须是 output_text 且带 annotations:[]（§1.1 的 400 根因）")
	require.NotContains(t, string(out), `"input_text"`, "assistant 历史不得写 input_text")
}

// TestM1ChatToRespAssistantMediaDropped §4 修正 2：assistant 的 image/audio/file
// 部件不得进 upstream，其余部件保留。
func TestM1ChatToRespAssistantMediaDropped(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":[
		{"type":"text","text":"kept"},
		{"type":"image_url","image_url":"https://e.com/i.png"},
		{"type":"input_audio","input_audio":{"data":"AA","format":"wav"}},
		{"type":"file","file":{"file_data":"QUJD"}}
	]}]}`), domain.ProtocolConvertChatToResp)
	require.NoError(t, err)
	s := string(out)
	require.NotContains(t, s, "input_image", "assistant 图片不得进 resp input")
	require.NotContains(t, s, "input_audio")
	require.NotContains(t, s, "input_file")
	require.Contains(t, s, `{"annotations":[],"text":"kept","type":"output_text"}`, "文本部件必须保留")
}

// TestM1ChatToMessAssistantMediaDropped §4 修正 3：assistant 消息里不得出现
// image 块；image-only → 整条消息消失。
func TestM1ChatToMessAssistantMediaDropped(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","messages":[
		{"role":"assistant","content":[{"type":"image_url","image_url":"https://e.com/i.png"}]},
		{"role":"assistant","content":[{"type":"text","text":"kept"},{"type":"image_url","image_url":"data:image/png;base64,QUJD"}]}
	]}`), domain.ProtocolConvertChatToMess)
	require.NoError(t, err)
	s := string(out)
	require.NotContains(t, s, `"type":"image"`, "assistant 消息不得出现 image 块（J2）")
	require.Contains(t, s, `{"content":[{"text":"kept","type":"text"}],"role":"assistant"}`, "文本块保留")
	require.NotContains(t, s, `"source"`, "image-only 的 assistant 消息必须整条消失")
}

// TestM1RespToMessAssistantMediaDropped §4 修正 4（`r_msg_asst_media`）：resp→mess
// 的 assistant 消息里不得出现 image 块，但同一条消息里的 `output_text` 仍要映射为
// text 块 ⇒ **该消息不得整体消失**（这点与上面 chat→mess 的 image-only 情形不同）。
//
// 负例依据（自包含：本用例不读任何外部文件）：M0（`16766e22`）的
// `appendRespMessMessages` 对 message 项里的 `input_image` **不看 role** 就写
// image 块，同一输入在 M0 上得到
//
//	{"content":[{"source":{"type":"url","url":"https://example.com/a.png"},"type":"image"}],"role":"assistant"}
//
// 即 input_image 被当图片搬运（字节存证：`.omo/reports/protoconv-golden-resp_to_mess_media-M0.txt`，
// 由 M0 代码产出）。把 `r_msg_asst_input_image` 的策略改回 polMap 时，下面的
// 「不得出现 image 块」即红；把它改成 polDrop 整块丢弃（连文本一起）时，
// 「assistant 消息必须保留」即红。
func TestM1RespToMessAssistantMediaDropped(t *testing.T) {
	out, err := ConvertRequest([]byte(`{"model":"m","input":[{"type":"message","role":"assistant","content":[
		{"type":"input_image","image_url":"https://example.com/a.png"},
		{"type":"output_text","text":"hi"}
	]}]}`), domain.ProtocolConvertRespToMess)
	require.NoError(t, err)

	// 断言用结构体反序列化（而非字节子串），才能区分「块没了」与「消息没了」。
	var doc struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(out, &doc))

	asst := -1
	for i, m := range doc.Messages {
		if m.Role == "assistant" {
			asst = i
			break
		}
	}
	require.NotEqual(t, -1, asst, "assistant 消息必须保留（丢 image 块 ≠ 整条消息消失）")
	require.NotEmpty(t, doc.Messages[asst].Content, "assistant 消息不得变成空 content")

	var types []string
	text := ""
	for _, c := range doc.Messages[asst].Content {
		types = append(types, c.Type)
		if c.Type == "text" {
			text = c.Text
		}
	}
	require.NotContains(t, types, "image", "assistant 消息不得出现 image 块（J2 / §5.1#3）")
	require.Contains(t, types, "text", "output_text 必须映射为 text 块")
	require.Equal(t, "hi", text, "文本内容不得丢")
	require.NotContains(t, string(out), `"source"`, "assistant 侧 image 块（source 信封）不得写出")

	// 负例子断言（自包含）：同一个 `input_image` 在 **user** 角色下仍必须写成 image
	// 块——这正是 M0 对**所有** role 的行为。两条合在一起才说明本用例的「无 image
	// 块」是 role 判据生效，而不是 image 类部件整体没了。
	userOut, err := ConvertRequest([]byte(`{"input":[{"type":"message","role":"user","content":[
		{"type":"input_image","image_url":"https://example.com/a.png"}
	]}]}`), domain.ProtocolConvertRespToMess)
	require.NoError(t, err)
	require.Contains(t, string(userOut),
		`{"content":[{"source":{"type":"url","url":"https://example.com/a.png"},"type":"image"}],"role":"user"}`,
		"user 角色的 input_image 仍映射为 image 块（M0 对所有 role 都这样写）")
}
