// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

import (
	"testing"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

// retainFrom 显式给出首选线路和其余线路（含辅助直连）的连续起点，与应用顺序无关。
func retainFrom(cred domain.AccountCredential, primarySince, othersSince uint64, members ...*egress.Client) domain.AccountResourceDirective {
	d := domain.AccountResourceDirective{AccountID: cred.AccountID, Action: domain.ResourceRetain,
		IdentityRevision: cred.IdentityRevision, FailureEpoch: cred.FailureEpoch, BPSAuthEpoch: cred.BPSAuthEpoch,
		PrimaryOK: len(members) > 0}
	if cred.CredentialType == credential.TypeBPS {
		d.BPSClients = members
	}
	for _, eg := range members {
		if key := egressDigest(eg); key != (domain.EgressResourceKey{}) {
			d.Keep = append(d.Keep, domain.RetainedEgress{Key: key, Since: othersSince})
		}
	}
	d.Keep = append(d.Keep, domain.RetainedEgress{Since: othersSince})
	d.Keep[0].Since = primarySince
	d.Primary = d.Keep[0].Key
	return d
}

// applyUniverse 仅按表中已有的 Auth 条目推导删除，不跟踪上批全集。
// 撤销冷账号的授权时，用例须显式下发 ResourceDelete。
func applyUniverse(t *testing.T, table *ClientTable, gen uint64, universe map[int64]*egress.Client) {
	t.Helper()
	table.ApplyBatch(resourceBatch(gen, universe, table.Accounts()))
}

// resourceBatch 仅用于单出口用例，删除范围限于 held 中不在 universe 的账号。
func resourceBatch(gen uint64, universe map[int64]*egress.Client, held []int64) domain.ResourceBatch {
	directives := make([]domain.AccountResourceDirective, 0, len(universe)+len(held))
	for id, eg := range universe {
		// 这些单出口用例每批换首选；有代理的账号从第 1 批起连续保留辅助直连。
		directives = append(directives, retainFrom(domain.AccountCredential{AccountID: id}, gen, 1, eg))
	}
	for _, id := range held {
		if _, ok := universe[id]; ok {
			continue
		}
		directives = append(directives, domain.AccountResourceDirective{
			AccountID: id, Action: domain.ResourceDelete,
		})
	}
	return domain.ResourceBatch{Gen: gen, Directives: directives}
}
