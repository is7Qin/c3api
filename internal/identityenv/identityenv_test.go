// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package identityenv

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// 本文件锁的是 `siwc` 子树的线缆契约（spec §4.3）：写入/读取/合并保留未知键/删除。
// 这些用例是 A11 的 identityenv 半边——repository 侧（mergeIdentityForWrite 的四步
// 独立应用 + SIWC 豁免）由 internal/repository 的用例覆盖。

const (
	testInstallationID = `"install-keep"`
	testBPSSubtree     = `{"profile_id":"p-keep"}`
	// testSIWCSubtree 的键序刻意与 canonical 序不同（client_id < device_id >
	// redirect_uri …），用来证明落库值是规范化后的字节，而不是入参原样。
	testSIWCSubtree = `{"scope":"openid chatgpt.tokens.use.direct",` +
		`"client_id":"oaiapp_test","device_id":"dev-1",` +
		`"redirect_uri":"http://127.0.0.1:1455/auth/callback","subject":"sub-1"}`
)

// TestMergeIdentityEnvelopeSIWCKeepsUnknownKeysAndOtherSubtrees：写 siwc 子树时
// **不得**动 installation_id / bps / 任何未知键——这是 merge-on-write 的全部意义
// （旧写入者不能抹掉新版本的数据）。
func TestMergeIdentityEnvelopeSIWCKeepsUnknownKeysAndOtherSubtrees(t *testing.T) {
	env := IdentityEnvelope{
		"installation_id": json.RawMessage(testInstallationID),
		"bps":             json.RawMessage(testBPSSubtree),
		"future_key":      json.RawMessage(`{"keep":true}`),
	}

	merged, err := env.ReplaceSIWCProfile(json.RawMessage(testSIWCSubtree))
	require.NoError(t, err)

	require.Equal(t, testInstallationID, string(merged["installation_id"]), "installation_id 必须原样保留")
	require.Equal(t, testBPSSubtree, string(merged["bps"]), "bps 子树必须原样保留")
	require.Equal(t, `{"keep":true}`, string(merged["future_key"]), "未知键必须原样保留")

	// siwc 子树存在且可被 SIWC() 读回；值经 CanonicalJSON 规范化（键序确定）。
	require.NotEmpty(t, merged["siwc"])
	require.Equal(t, merged["siwc"], IdentityEnvelope(merged).SIWC(),
		"SIWC() 必须读出同一份字节")
	require.True(t, json.Valid(merged["siwc"]))
	canonical, err := CanonicalJSON(merged["siwc"])
	require.NoError(t, err)
	require.Equal(t, canonical, []byte(merged["siwc"]), "落库值必须是规范化 JSON")

	// 原 envelope 不得被就地修改（Replace 返回副本）。
	require.Empty(t, env.SIWC(), "原 envelope 不得被就地写入")

	// 规范化后的 siwc 里字段齐全（逐键断言，不依赖键序）。
	var got map[string]string
	require.NoError(t, json.Unmarshal(merged["siwc"], &got))
	require.Equal(t, "oaiapp_test", got["client_id"])
	require.Equal(t, "dev-1", got["device_id"])
	require.Equal(t, "sub-1", got["subject"])
}

// TestMergeIdentityEnvelopeSIWCDeleteOnNilEmptyOrNull：SetSIWC 且值为 nil / 空 /
// JSON null ⇒ **删除** `siwc` 键（其余子树照旧保留）。
func TestMergeIdentityEnvelopeSIWCDeleteOnNilEmptyOrNull(t *testing.T) {
	for _, raw := range []json.RawMessage{
		nil,
		json.RawMessage(""),
		json.RawMessage("  "),
		json.RawMessage("null"),
	} {
		env := IdentityEnvelope{
			"installation_id": json.RawMessage(testInstallationID),
			"siwc":            json.RawMessage(testSIWCSubtree),
		}
		merged, err := MergeIdentityEnvelope(env, IdentityPatch{SIWC: raw, SetSIWC: true})
		require.NoError(t, err, "raw=%q", string(raw))
		_, present := merged["siwc"]
		require.False(t, present, "raw=%q：SetSIWC 且空值必须删除 siwc 键", string(raw))
		require.Equal(t, testInstallationID, string(merged["installation_id"]),
			"raw=%q：删除 siwc 不得连带删除 installation_id", string(raw))
	}

	// 反向对照：**不**声明 SetSIWC 时，值即使是 nil 也不动已有子树（nil 写 = 保留）。
	env := IdentityEnvelope{"siwc": json.RawMessage(testSIWCSubtree)}
	untouched, err := MergeIdentityEnvelope(env, IdentityPatch{SIWC: nil})
	require.NoError(t, err)
	require.Equal(t, testSIWCSubtree, string(untouched["siwc"]), "未声明 SetSIWC ⇒ 不动子树")
}

// TestMergeIdentityEnvelopeSIWCRejectsNonObject：siwc 子树必须是 JSON 对象——
// 数组/标量/非法 JSON 一律报错（fail-closed），不得静默写进去让下游解码成零值。
func TestMergeIdentityEnvelopeSIWCRejectsNonObject(t *testing.T) {
	env := IdentityEnvelope{"installation_id": json.RawMessage(testInstallationID)}
	for _, raw := range []string{`[]`, `"str"`, `123`, `true`, `{`, `{"a":}`} {
		_, err := env.ReplaceSIWCProfile(json.RawMessage(raw))
		require.Error(t, err, "raw=%s 必须被拒绝", raw)
		require.Contains(t, err.Error(), "identityenv:", "错误前缀必须是 identityenv:")
	}
}

// TestIdentityEnvelopeSIWCProjection：SIWC() 的读契约——空缺 ⇒ nil、返回副本、
// 与 BPSProfile 互不干扰。
func TestIdentityEnvelopeSIWCProjection(t *testing.T) {
	var empty IdentityEnvelope
	require.Nil(t, empty.SIWC(), "空缺 ⇒ nil（不是空字节切片）")

	env := IdentityEnvelope{
		"siwc": json.RawMessage(testSIWCSubtree),
		"bps":  json.RawMessage(testBPSSubtree),
	}
	got := env.SIWC()
	require.Equal(t, testSIWCSubtree, string(got))

	// 副本语义：改写返回值不影响 envelope。
	got[0] = '['
	require.Equal(t, testSIWCSubtree, string(env.SIWC()), "SIWC() 必须返回副本")
	require.Equal(t, testBPSSubtree, string(env.BPSProfile()), "读 siwc 不得影响 bps")

	// 解析（SQL NULL / JSON null）后的空 envelope 同样返回 nil。
	parsed, err := ParseIdentityEnvelope([]byte("null"))
	require.NoError(t, err)
	require.Nil(t, parsed.SIWC())
}
