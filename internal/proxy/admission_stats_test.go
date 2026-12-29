// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"encoding/json"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAdmissionStatsDurationSaturation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := admissionGateProxy(t, 1, 1)
		// About 39 hours at 65,536 occupied positions. Two short waits must
		// still contribute a millisecond without wrapping the cumulative sum.
		const baseMS = math.MaxInt64 / int64(time.Millisecond)
		p.admission.durationUS.Store(baseMS * time.Millisecond.Microseconds())
		for range 2 {
			w := p.startWait(&reqMeta{})
			w.parked = true
			<-time.After(600 * time.Microsecond)
			w.finish()
		}
		stats := NewAdmissionStats(p).Stats().(map[string]int64)
		require.Equal(t, baseMS+1, stats["admission_wait_duration_ms_total"])
	})
}

func TestAdmissionStats(t *testing.T) {
	p := admissionGateProxy(t, 1, 1)
	s := NewAdmissionStats(p)
	require.Equal(t, "admission", s.Name())
	// 每个源放不同的数，避免映射串位或把微秒当成毫秒。
	p.admission.user.Store(2)
	p.admission.key.Store(3)
	p.admission.account.Store(4)
	p.admission.admitted.Store(5)
	p.admission.timeout.Store(6)
	p.admission.full.Store(7)
	p.admission.cancelled.Store(8)
	p.admission.durationUS.Store(9500)
	p.admission.affinityHit.Store(10)
	p.admission.affinitySpill.Store(11)
	ticket := p.waiting.Begin(101, 202, 1, 1, 127)
	require.NotNil(t, ticket)
	read := func(s *AdmissionStats) map[string]int64 {
		t.Helper()
		b, err := json.Marshal(s.Stats())
		require.NoError(t, err)
		var stats map[string]int64
		require.NoError(t, json.Unmarshal(b, &stats))
		return stats
	}
	require.Equal(t, map[string]int64{
		"admission_waiting": 1, "admission_wait_bytes": 127,
		"user_wait_total": 2, "key_wait_total": 3, "account_wait_total": 4,
		"admission_wait_admitted_total": 5, "admission_wait_timeout_total": 6,
		"admission_queue_full_total": 7, "admission_wait_cancelled_total": 8,
		"admission_wait_duration_ms_total": 9, "affinity_wait_hit_total": 10, "affinity_spill_total": 11,
		"no_account_empty_total": 0, "no_account_stale_total": 0, "no_account_health_total": 0,
		"no_account_supplier_total": 0, "no_account_busy_total": 0, "no_account_mixed_total": 0,
		"ws_first_message_timeout_total": 0, "ws_first_message_context_done_total": 0, "ws_first_message_read_error_total": 0,
	}, read(s))
	ticket.Close()
	after := read(s)
	require.Zero(t, after["admission_waiting"])
	require.Zero(t, after["admission_wait_bytes"])
	disabled := read(NewAdmissionStats(&Proxy{}))
	require.Len(t, disabled, len(after))
	for _, v := range disabled {
		require.Zero(t, v)
	}
}
