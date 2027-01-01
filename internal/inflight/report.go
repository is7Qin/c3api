// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inflight

import (
	"encoding/binary"
	"math"
)

const (
	maxReportBytes = 4 << 20
	accountTag     = 1
	bindingTag     = 2
)

func reportKey(src string) string { return "c3api:inflight:v2:" + src }

// Sources synchronously emit one positive count per local ID in each
// namespace. False means not ready, never an empty sample.
type Source func(emit func(id, n int64)) bool
type AccountSource func(account, binding func(id, n int64)) bool

// v2 keeps the untagged user pairs, then prefixes each resource pair with
// its namespace. Both sections end with a single zero byte.
func encode(users Source, accounts AccountSource) ([]byte, bool) {
	raw := make([]byte, 0, 512)
	valid := true
	emit := func(tag byte, id, n int64) {
		if !valid || id <= 0 || n <= 0 {
			valid = false
			return
		}
		var pair [1 + 2*binary.MaxVarintLen64]byte
		size := 0
		if tag != 0 {
			pair[0], size = tag, 1
		}
		size += binary.PutUvarint(pair[size:], uint64(id))
		size += binary.PutUvarint(pair[size:], uint64(n))
		if len(raw)+size >= maxReportBytes { // reserve the terminator
			valid = false
			return
		}
		raw = append(raw, pair[:size]...)
	}
	if !users(func(id, n int64) { emit(0, id, n) }) || !valid {
		return nil, false
	}
	raw = append(raw, 0)
	if !accounts(func(id, n int64) { emit(accountTag, id, n) }, func(id, n int64) { emit(bindingTag, id, n) }) || !valid || len(raw) >= maxReportBytes {
		return nil, false
	}
	return append(raw, 0), true
}

// decode publishes no maps until the last terminator is verified.
func decode(raw string) (users, accounts, bindings map[int64]int64, ok bool) {
	if len(raw) > maxReportBytes {
		return nil, nil, nil, false
	}
	buf := []byte(raw)
	positive := func() int64 {
		v, size := binary.Uvarint(buf)
		if size <= 0 || v > math.MaxInt64 || buf[size-1] == 0 {
			return 0 // truncated, overflow, zero or overlong
		}
		buf = buf[size:]
		return int64(v)
	}
	users, accounts, bindings = make(map[int64]int64), make(map[int64]int64), make(map[int64]int64)
	for section := range 2 {
		for len(buf) > 0 && buf[0] != 0 {
			dst := users
			if section == 1 {
				switch buf[0] {
				case accountTag:
					dst = accounts
				case bindingTag:
					dst = bindings
				default:
					return nil, nil, nil, false
				}
				buf = buf[1:]
			}
			id, n := positive(), positive()
			if id == 0 || n == 0 || dst[id] != 0 {
				return nil, nil, nil, false
			}
			dst[id] = n
		}
		if len(buf) == 0 {
			return nil, nil, nil, false
		}
		buf = buf[1:]
	}
	if len(buf) != 0 {
		return nil, nil, nil, false
	}
	return users, accounts, bindings, true
}
