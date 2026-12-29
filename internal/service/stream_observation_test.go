// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
)

func TestStreamObservationFilters(t *testing.T) {
	cutoff := time.Date(2026, 8, 21, 0, 0, 0, 0, time.UTC)
	svc, _ := newStatsAdmitSvc(t, newFakeStore(), domain.Retention{Log: 7, ErrLog: 3, Stats: 180}, cutoff.Add(72*time.Hour))
	q := inputmodel.ErrLogQuery{From: &cutoff, To: new(cutoff.Add(time.Hour)), ErrorType: "abort"}
	_, err := svc.QueryErrLogs(t.Context(), q)
	require.NoError(t, err)
	q.ExcludeAborts = true
	_, err = svc.QueryErrLogs(t.Context(), q)
	require.ErrorIs(t, err, ErrInvalidInput)
	q.ErrorType = "5xx"
	_, err = svc.QueryErrLogs(t.Context(), q)
	require.NoError(t, err)
	q.From = new(cutoff.Add(-time.Second))
	_, err = svc.QueryErrLogs(t.Context(), q)
	assertStatWindowReject(t, err, domain.StatsRejectRawHorizon)
}
