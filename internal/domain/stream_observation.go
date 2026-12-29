// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

// StreamObservation records evidence at one HTTP failure exit, not its cause.
// No Output yet means unknown bytes, distinct from a measured zero.
type StreamObservation struct {
	BusinessBytes  int64
	Signals        StreamSignals
	SourceTerminal StreamTerminal
	BytesKnown     bool
}

// StreamSignals bits are persisted in err_logs. Append only; never renumber.
type StreamSignals int16

const (
	StreamRequestCanceled StreamSignals = 1 << iota
	StreamRequestDeadline
	StreamDownstreamIOError
	StreamWriteBudgetClaimed
	StreamSDKReadCanceled
	StreamSourceReadCanceled
	StreamGatewayBudgetExpired
)

const StreamSignalsKnown = StreamRequestCanceled | StreamRequestDeadline | StreamDownstreamIOError |
	StreamWriteBudgetClaimed | StreamSDKReadCanceled | StreamSourceReadCanceled | StreamGatewayBudgetExpired

type signalName struct {
	mask StreamSignals
	name string
}

var adminSignals = [...]signalName{
	{StreamRequestCanceled, "request_canceled"},
	{StreamRequestDeadline, "request_deadline"},
	{StreamDownstreamIOError, "downstream_io_error"},
	{StreamWriteBudgetClaimed, "write_budget_claimed"},
	{StreamSDKReadCanceled, "sdk_read_canceled"},
	{StreamSourceReadCanceled, "source_read_canceled"},
	{StreamGatewayBudgetExpired, "gateway_budget_expired"},
}

var publicSignals = [...]signalName{
	{StreamRequestCanceled, "request_canceled"},
	{StreamRequestDeadline, "request_deadline"},
	{StreamDownstreamIOError, "downstream_io_error"},
	{StreamWriteBudgetClaimed, "write_interrupted"},
	{StreamSDKReadCanceled | StreamSourceReadCanceled, "read_canceled"},
	{StreamGatewayBudgetExpired, "time_budget_expired"},
}

func (s StreamSignals) Names() []string       { return s.names(adminSignals[:]) }
func (s StreamSignals) PublicNames() []string { return s.names(publicSignals[:]) }

func (s StreamSignals) names(allowed []signalName) []string {
	names := make([]string, 0, len(allowed))
	for _, signal := range allowed {
		if s&signal.mask != 0 {
			names = append(names, signal.name)
		}
	}
	return names
}

// StreamTerminal describes the original source, never a synthesized client frame.
type StreamTerminal uint8

const (
	StreamTerminalUnknown StreamTerminal = iota
	StreamTerminalUnseen
	StreamTerminalSeen
)

func StreamTerminalFrom(v *bool) StreamTerminal {
	if v == nil {
		return StreamTerminalUnknown
	}
	if *v {
		return StreamTerminalSeen
	}
	return StreamTerminalUnseen
}

func (t StreamTerminal) Bool() *bool {
	switch t {
	case StreamTerminalSeen, StreamTerminalUnseen:
		return new(t == StreamTerminalSeen)
	default:
		return nil
	}
}
