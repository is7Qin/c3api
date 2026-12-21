// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import "github.com/is7qin/c3api/internal/credential"

// Transport is a set of delivery capabilities within an already matched route.
type Transport uint8

const (
	TransportDynamicAction Transport = 1 << iota
	TransportConvertedResponses
)

// Supports requires every bit; zero demand imposes no restriction.
func (t Transport) Supports(required Transport) bool { return t&required == required }

// TransportFor projects the static supply, not format or model eligibility.
func TransportFor(ct credential.Type, up *TemplateUpstream) Transport {
	var t Transport
	if UpstreamPathExpandsAction(ct, up) {
		t |= TransportDynamicAction
	}
	if ct.SupportsConvertedResponses() {
		t |= TransportConvertedResponses
	}
	return t
}
