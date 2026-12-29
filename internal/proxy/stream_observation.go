// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"context"
	"errors"
	"io"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// Only scalars survive the read boundary. The primary error may be a writer
// failure or a context check, neither of which establishes a source read.
type streamSource struct {
	terminal domain.StreamTerminal
	read     domain.StreamSignals
}

// Call after the last Read and before Close: a managed body can fall back on Read.
func sampleStreamSource(result sserelay.RelayResult, terminal domain.StreamTerminal, codexBody io.ReadCloser) streamSource {
	if result.PayloadIntercepted && terminal != domain.StreamTerminalSeen {
		terminal = domain.StreamTerminalUnknown
	}
	s := streamSource{terminal: terminal}
	if err := result.ReadErr; err != nil {
		if codexBody != nil && sdkbridge.ManagedWSReadCancellation(codexBody, err) {
			s.read = domain.StreamSDKReadCanceled
		} else if err == context.Canceled {
			s.read = domain.StreamSourceReadCanceled
		}
	}
	return s
}

func requestSignal(ingress context.Context) domain.StreamSignals {
	switch ingress.Err() {
	case context.Canceled:
		return domain.StreamRequestCanceled
	case context.DeadlineExceeded:
		return domain.StreamRequestDeadline
	}
	return 0
}

// freeze runs only on failure, after the existing exit decision and before
// writing any error. Keep the ingress independent of the self-canceling writer.
func (s streamSource) freeze(ingress, budget context.Context, state sserelay.OutputState) *domain.StreamObservation {
	signals := requestSignal(ingress) | s.read
	if state.DownstreamIOError {
		signals |= domain.StreamDownstreamIOError
	}
	if state.WriteBudgetClaimed {
		signals |= domain.StreamWriteBudgetClaimed
	}
	if errors.Is(context.Cause(budget), errGatewayUpstreamTimeout) {
		signals |= domain.StreamGatewayBudgetExpired
	}
	return &domain.StreamObservation{Signals: signals, BusinessBytes: state.BusinessBytes, BytesKnown: true, SourceTerminal: s.terminal}
}

// Ordinary uncommitted exits have no local row. Standalone callers have no
// dispatch either, so there is nothing to freeze in that case.
func (s streamSource) handoff(ingress, budget context.Context, out *sserelay.Output) {
	if d := dispatchFromContext(budget); d != nil {
		d.carryStreamObservation(s.freeze(ingress, budget, out.State()))
	}
}

func (d *dispatchScope) carryStreamObservation(observation *domain.StreamObservation) {
	if d != nil {
		d.ensureHandoff().observation = observation
	}
}
