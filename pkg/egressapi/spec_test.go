// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package egressapi

import (
	"crypto/sha256"
	"encoding/binary"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// Independent wire image of the original key: field count and byte lengths,
// decimal port and both credential fields. No allocation on a retry comparison.
func TestSpecKeyWireAndAlloc(t *testing.T) {
	var peak float64
	for _, s := range []Spec{
		{}, New("http", "127.0.0.1", 80, "", ""), New("https", "[::1]", 443, "u", "p"),
		New("socks5h", "proxy.test", 65535, "a:b", "测试\x00value"),
		{Port: -1}, {Port: int(^uint(0) >> 1)},
	} {
		wire := []byte{0, 0, 0, 0, 0, 0, 0, 5}
		for _, field := range []string{s.Scheme, s.Host, strconv.Itoa(s.Port), s.Username, s.Password} {
			var n [8]byte
			binary.BigEndian.PutUint64(n[:], uint64(len(field)))
			wire = append(wire, n[:]...)
			wire = append(wire, field...)
		}
		sum := sha256.Sum256(wire)
		var got [16]byte
		allocs := testing.AllocsPerRun(1000, func() { got = s.Key() })
		require.Equal(t, [16]byte(sum[:16]), got)
		peak = max(peak, allocs)
	}
	require.Zero(t, peak)
}

// BenchmarkNew 钉 New 的分配预算：它是热路径上**唯一**的规格构造点（每次调度派生
// 出口规格都会走它），allocs/op 只允许 0——Spec 是 [5]string + int 的值类型，
// 任何一次堆分配都说明有人在里面偷偷建了 map/切片/错误。
func BenchmarkNew(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		spec := New("socks5", "[::1]", 1080, "u", "p")
		if spec.Host != "::1" || spec.Scheme != "socks5" {
			b.Fatal("normalization lost")
		}
	}
}

// TestNewNormalizes：New 是 Spec 字段的**唯一**规范化入口（scheme 小写、host 去
// IPv6 方括号），任何"自己拼 Spec"的调用点都会产出不同摘要 ⇒ 静态键抖动。
func TestNewNormalizes(t *testing.T) {
	spec := New("SOCKS5", "[::1]", 1080, "u", "p")
	require.Equal(t, "socks5", spec.Scheme)
	require.Equal(t, "::1", spec.Host, "方括号必须去掉：裸地址才是规范形态")
	require.Equal(t, 1080, spec.Port)
	require.Equal(t, "u", spec.Username)
	require.Equal(t, "p", spec.Password)
	require.Equal(t, "[::1]:1080", spec.Addr(), "Addr 负责把方括号补回来")

	bare := New("SOCKS5", "::1", 1080, "u", "p")
	require.Equal(t, bare.Key(), spec.Key(), "[::1] 与 ::1 是同一条线")
}
