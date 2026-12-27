// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

func TestAbortOnce(t *testing.T) {
	t.Run("only open client blocks", func(t *testing.T) {
		m := NewStreamMapper(domain.ProtocolConvertMessToResp)
		m.Map("response.output_item.added", []byte(`{"output_index":3,"item":{"type":"reasoning"}}`))
		m.Map("response.output_text.delta", []byte(`{"output_index":1,"delta":"done"}`))
		m.Map("response.output_text.done", []byte(`{"output_index":1}`))
		m.Map("response.output_item.added", []byte(`{"output_index":2,"item":{"type":"function_call","name":"f","call_id":"c"}}`))
		m.Map("response.output_text.delta", []byte(`{"output_index":0,"delta":"open"}`))

		frames := parseSSEFrames(t, m.AbortOnce())
		require.Len(t, frames, 3)
		for i, index := range []float64{0, 2, 3} {
			require.Equal(t, "content_block_stop", frames[i].event)
			require.Equal(t, "content_block_stop", frameType(frames[i]))
			require.Equal(t, index, frameIndexOf(t, frames[i]))
		}
		require.True(t, m.Done())
		require.Empty(t, m.AbortOnce())
		require.Empty(t, m.FinishOnce())
	})
	t.Run("after terminal", func(t *testing.T) {
		m := NewStreamMapper(domain.ProtocolConvertMessToResp)
		m.Map("response.output_text.delta", []byte(`{"delta":"hi"}`))
		frame, _ := m.Map("response.failed", []byte(`{"response":{"error":{"message":"failed"}}}`))
		require.Contains(t, string(frame), "event: error")
		require.Empty(t, m.AbortOnce())
	})
	t.Run("no client blocks", func(t *testing.T) {
		for _, dir := range domain.AllProtocolConverts() {
			m := NewStreamMapper(dir)
			if dir == domain.ProtocolConvertRespToMess {
				// 源块不是客户端块，不能给 Responses 发 Messages 的 stop。
				m.Map("content_block_start", []byte(`{"index":0,"content_block":{"type":"text","text":""}}`))
			}
			require.Empty(t, m.AbortOnce(), dir)
			require.True(t, m.Done(), dir)
			require.Empty(t, m.FinishOnce(), dir)
		}
	})
}

// TestFinishOnceTwelveDirections A1：**十二方向 × FinishOnce 产/不产字节** + 幂等。
//
// S1 之后「某方向干净 EOF 要不要补终态」**不再有第二张需求表**（代理侧的
// `needsTerminal` 已删除）：答案只由 mapper 自己的 `Finish()` 回答——本就无所产的
// 方向返回 nil，装了 `sserelay.Config.Terminal` 也只是写出零字节。因此本表是
// protoconv 面的**唯一**真值：新增方向时先在这里裁决，代理侧不需要改安装规则。
func TestFinishOnceTwelveDirections(t *testing.T) {
	// 空流唯一「不产终态」的方向：ChatToMess 至少见过一个 message_delta 才可补成功。
	noTerminal := map[domain.ProtocolConvert]bool{
		domain.ProtocolConvertChatToMess: true,
	}
	all := domain.AllProtocolConverts()
	require.Len(t, all, 12, "方向全集变了：本表必须重裁")
	require.Len(t, noTerminal, 1)

	for _, dir := range all {
		t.Run(string(dir), func(t *testing.T) {
			m := NewStreamMapper(dir)
			require.False(t, m.Done(), "新 mapper 未产过终态")
			first := m.FinishOnce()
			if noTerminal[dir] {
				require.Empty(t, first, "该方向不产终态（Finish 返回 nil）")
			} else {
				require.NotEmpty(t, first, "该方向必须产终态字节")
			}
			require.True(t, m.Done(), "FinishOnce 必须置位 done —— 幂等门的唯一状态")
			require.Empty(t, m.FinishOnce(), "同一 mapper 第二次必 nil（幂等）")
			require.Empty(t, m.FinishOnce(), "第三次同样 nil（幂等是终态而不是一次性巧合）")
		})
	}

	// 十二方向全覆盖：表外方向漏裁决会在这里红。
	for dir := range noTerminal {
		require.Contains(t, all, dir)
	}
}

// TestFinishOnceIsTheOnlyGate `Finish` 本身**不承担幂等**（S1 的契约改写）：
// ChatToResp 的分支无条件返回 `data: [DONE]`（chat 协议的终态就是它），连调两次
// 就产两帧 —— 这正是「幂等门只允许有一处」的实证，也是代理侧**禁止**再写
// `if mapper.Done()` 的原因（那种门会连"从没产过终态"的方向一起跳过）。
func TestFinishOnceIsTheOnlyGate(t *testing.T) {
	m := NewStreamMapper(domain.ProtocolConvertChatToResp)
	first := m.Finish()
	second := m.Finish()
	require.NotEmpty(t, first)
	require.Equal(t, first, second, "Finish 是纯构造：两次产出相同字节（不幂等）")
	require.False(t, m.Done(), "ChatToResp 分支不置 done（置位只发生在 FinishOnce）")

	// 同一方向走 FinishOnce：恰好一次（等幂），且置位后 Done() 为真。
	m2 := NewStreamMapper(domain.ProtocolConvertChatToResp)
	once := m2.FinishOnce()
	require.Equal(t, first, once, "首调字节与 Finish 相同（FinishOnce 只加门，不改语义）")
	require.True(t, m2.Done())
	require.Empty(t, m2.FinishOnce())
}
