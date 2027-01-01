// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"math"
	"time"
)

type InflightStatus string

const (
	InflightComplete    InflightStatus = "complete"
	InflightPartial     InflightStatus = "partial"
	InflightUnavailable InflightStatus = "unavailable"
)

// InflightSnapshot 是一次集群观测的只读结果；零值表示不可用。
type InflightSnapshot struct {
	generation                uint64
	until                     time.Time
	status                    InflightStatus
	users, accounts, bindings map[int64]int64
	accountTotal              int64
}

// NewInflightSnapshot 接管三份稀疏计数表，调用方不得再写。用户总数和两类容量之和须分别可表示。
func NewInflightSnapshot(generation uint64, until time.Time, status InflightStatus, users, accounts, bindings map[int64]int64) InflightSnapshot {
	s := InflightSnapshot{generation: generation, until: until}
	if status == InflightComplete || status == InflightPartial {
		_, usersOK := inflightTotal(users)
		plain, accountsOK := inflightTotal(accounts)
		bound, bindingsOK := inflightTotal(bindings)
		if usersOK && accountsOK && bindingsOK && plain <= math.MaxInt64-bound {
			s.status, s.accountTotal = status, plain+bound
			s.users, s.accounts, s.bindings = users, accounts, bindings
		}
	}
	return s
}

// FreshAt 判断本轮是否还在共享窗口内，降级结果与完整结果同样到期。
func (s InflightSnapshot) FreshAt(now time.Time) bool { return now.Before(s.until) }

func inflightTotal(counts map[int64]int64) (int64, bool) {
	var total int64
	for id, n := range counts {
		if id <= 0 || n <= 0 || n > math.MaxInt64-total {
			return 0, false
		}
		total += n
	}
	return total, true
}

func (s InflightSnapshot) Status() InflightStatus {
	if s.status == "" {
		return InflightUnavailable
	}
	return s.status
}

func (s InflightSnapshot) Generation() uint64  { return s.generation }
func (s InflightSnapshot) AccountTotal() int64 { return s.accountTotal }

// AccountCount 仅查询普通账号。两种资源都只有完整观测才可将缺项判为零。
func (s InflightSnapshot) AccountCount(id int64) (int64, bool) {
	n, ok := s.accounts[id]
	return n, ok || s.status == InflightComplete
}

func (s InflightSnapshot) BindingCount(id int64) (int64, bool) {
	n, ok := s.bindings[id]
	return n, ok || s.status == InflightComplete
}

func (s InflightSnapshot) HasBindings() bool { return len(s.bindings) != 0 }

func (s InflightSnapshot) RangeUsers(yield func(id, n int64) bool) {
	for id, n := range s.users {
		if !yield(id, n) {
			return
		}
	}
}
