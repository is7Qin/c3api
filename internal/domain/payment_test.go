// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPaymentDeadline(t *testing.T) {
	local := time.Date(2026, 8, 1, 12, 30, 0, 0, time.UTC)
	earlier, later := local.Add(-time.Minute), local.Add(time.Minute)
	o := Order{ExpiresAt: local}
	require.Equal(t, local, o.PaymentDeadline())
	o.CheckoutExpiresAt = &earlier
	require.Equal(t, earlier, o.PaymentDeadline())
	require.Equal(t, local, o.ExpiresAt, "收银台截止时间不能缩短订单的原始寿命")
	o.CheckoutExpiresAt = &later
	require.Equal(t, local, o.PaymentDeadline())
}

func TestParsePayMinor(t *testing.T) {
	for in, want := range map[string]int64{
		"1.15": 115, "0.01": 1, "10": 1000, "010.00": 1000, "0.00": 0,
		"7.2": 720, "7.20": 720, "92233720368547758.07": math.MaxInt64,
	} {
		got, err := ParsePayMinor(in)
		require.NoError(t, err, in)
		require.Equal(t, want, got, in)
	}
	for _, in := range []string{
		"", "1e2", "-0.00", "-7.20", "+7.20", "7.201", "10.000", "10.000000001", "1.2.3", ".5", "1.", "abc",
		"92233720368547758.08", "92233720368547759", "9223372036854775808",
	} {
		_, err := ParsePayMinor(in)
		require.Error(t, err, in)
	}
}
