// SPDX-License-Identifier: AGPL-3.0-or-later
package domain

import (
	"slices"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/pkg/egressapi"
)

// SIWCReviewTicket is a credential-free dispatch snapshot. Egress is zero
// only for direct traffic; even a single proxy must retain its ID and spec.
type SIWCReviewTicket struct {
	AccountID, TemplateID, IdentityRevision, FailureEpoch int64
	Fingerprint, Model                                    string
	Egress                                                EgressPin
}

// MatchesAccount checks the expanded database account, never its rotating
// token. The worker reads the token and its own K/E together separately.
func (t SIWCReviewTicket) MatchesAccount(a *Account) bool {
	if a == nil || !a.Enabled || a.DeletedAt != nil || a.FailedAt != nil ||
		a.ID != t.AccountID || a.IdentityRevision != t.IdentityRevision || a.FailureEpoch != t.FailureEpoch ||
		a.TemplateID != t.TemplateID || a.Template == nil || a.Template.ID != t.TemplateID || a.Template.DeletedAt != nil ||
		a.Template.CredentialType.UpstreamFace() != credential.FaceSIWCPlatform ||
		a.Ext == nil || a.Ext.AccountID != a.ID || !a.Template.CredentialType.SameUpstreamFace(a.Ext.CredentialType) ||
		!t.matchesEgress(a) {
		return false
	}
	fp, err := AccountCandidateFingerprint(a)
	return err == nil && CandidateFPHex(fp) == t.Fingerprint
}

func (t SIWCReviewTicket) matchesEgress(a *Account) bool {
	if a.ProxyID == nil {
		_, direct := a.FirstEnabledProxy()
		return direct && t.Egress == (EgressPin{})
	}
	if !validProxyIDs(*a.ProxyID, a.AdditionalProxyIDs) || len(a.AdditionalProxies) != len(a.AdditionalProxyIDs) {
		return false
	}
	p := a.Proxy
	if *a.ProxyID != t.Egress.ProxyID {
		i := slices.Index(a.AdditionalProxyIDs, t.Egress.ProxyID)
		if i < 0 {
			return false
		}
		p = a.AdditionalProxies[i]
	}
	if p == nil || p.ID != t.Egress.ProxyID || !p.Enabled {
		return false
	}
	spec := p.EgressSpec()
	return spec != (egressapi.Spec{}) && spec.Key() == t.Egress.Key
}
