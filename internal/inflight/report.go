// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inflight

import (
	"encoding/binary"
	"math"
)

const maxReportBytes = 4 << 20

func reportKey(src string) string { return "c3api:inflight:v1:" + src }

// Source 同步遍历一份本机视图，每个 ID 至多发一个正计数；false 表示尚未就绪。
type Source func(emit func(id, n int64)) bool

// v1 先用户后账号，每段为 Uvarint (ID, 计数) 对，以单字节 0 结束。
func encode(users, accounts Source) ([]byte, bool) {
	raw := make([]byte, 0, 512)
	valid := true
	emit := func(id, n int64) {
		if !valid || id <= 0 || n <= 0 {
			valid = false
			return
		}
		var pair [2 * binary.MaxVarintLen64]byte
		size := binary.PutUvarint(pair[:], uint64(id))
		size += binary.PutUvarint(pair[size:], uint64(n))
		if len(raw)+size >= maxReportBytes { // 至少还需一个结束符。
			valid = false
			return
		}
		raw = append(raw, pair[:size]...)
	}
	for _, src := range [...]Source{users, accounts} {
		if !src(emit) || !valid || len(raw) >= maxReportBytes {
			return nil, false
		}
		raw = append(raw, 0)
	}
	return raw, true
}

// decode 两段都完整且无尾随字节才交出私有 map，避免坏尾污染汇总。
func decode(raw string) (users, accounts map[int64]int64, ok bool) {
	if len(raw) > maxReportBytes {
		return nil, nil, false
	}
	buf := []byte(raw)
	next := func() (int64, bool) {
		v, size := binary.Uvarint(buf)
		if size <= 0 || v > math.MaxInt64 || (size > 1 && buf[size-1] == 0) {
			return 0, false // 截断、溢出或非最短编码（含多字节的 0）。
		}
		buf = buf[size:]
		return int64(v), true
	}
	users, accounts = make(map[int64]int64), make(map[int64]int64)
	for _, dst := range [...]map[int64]int64{users, accounts} {
		for {
			id, ok := next()
			if !ok {
				return nil, nil, false
			}
			if id == 0 {
				break
			}
			n, ok := next()
			if !ok || n == 0 || dst[id] != 0 {
				return nil, nil, false
			}
			dst[id] = n
		}
	}
	if len(buf) != 0 {
		return nil, nil, false
	}
	return users, accounts, true
}
