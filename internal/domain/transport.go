// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import "github.com/is7qin/c3api/internal/credential"

// Transport is a set of delivery capabilities within an already matched route.
type Transport uint16 // keep all eight media bits, including unrecognized requirements

const (
	TransportDynamicAction Transport = 1 << iota
	TransportConvertedResponses
	mediaShift = iota // the remaining bits carry credential.Media, on both supply and demand
)

func MediaTransport(m credential.Media) Transport { return Transport(m) << mediaShift }

// Supports requires every bit; zero demand imposes no restriction.
func (t Transport) Supports(required Transport) bool { return t&required == required }

// TransportFor projects the static supply, not format or model eligibility.
func TransportFor(ct credential.Type, up *TemplateUpstream) Transport {
	t := MediaTransport(ct.MediaCapabilities())
	if UpstreamPathExpandsAction(ct, up) {
		t |= TransportDynamicAction
	}
	if ct.SupportsConvertedResponses() {
		t |= TransportConvertedResponses
	}
	return t
}

// TemplateScope selects one address space independently of transport fidelity.
// Only the named template needs the additional static safety check.
type TemplateScope struct {
	ID   int64
	Mode TemplateMode
}

type TemplateMode uint8

const (
	TemplateOff     TemplateMode = iota
	TemplateExclude              // all but the named template
	TemplateNative               // others, plus the named template if safe
	TemplateOnly                 // only the named template, if safe
)

func (s TemplateScope) Allows(id int64, safe bool) bool {
	if s.Mode == TemplateOff {
		return true
	}
	if s.ID <= 0 {
		return false
	}
	switch s.Mode {
	case TemplateExclude:
		return id != s.ID
	case TemplateNative:
		return id != s.ID || safe
	case TemplateOnly:
		return id == s.ID && safe
	default:
		return false
	}
}
