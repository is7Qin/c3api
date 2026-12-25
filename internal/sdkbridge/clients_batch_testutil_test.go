// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// 测试侧的**配置控制器**：把「账号全集 → 当前出口」翻译成资源指令再交给表执行。
//
// 生产里这段是 scheduler.accountRuntime.resourceBatch——传输资源表**不认识**账号
// 全集、"直连恒保留"这类策略（§3.3b-1），所以用例里必须自己给出策略，而不是让表
// 替它决定。这个 helper 与生产实现同形（保留键 = 当前出口 + 直连；表里持有但全集
// 没有的账号点名删除），只是没有真实账号行可取。

import (
	"testing"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

// retainFrom 显式给出首选线路和其余线路（含辅助直连）的连续起点，与应用顺序无关。
func retainFrom(cred domain.AccountCredential, primarySince, othersSince uint64, members ...*egress.Client) domain.AccountResourceDirective {
	d := domain.AccountResourceDirective{AccountID: cred.AccountID, Action: domain.ResourceRetain,
		IdentityRevision: cred.IdentityRevision, FailureEpoch: cred.FailureEpoch, BPSAuthEpoch: cred.BPSAuthEpoch,
		PrimaryOK: len(members) > 0}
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

// applyUniverse 模拟一个配置批次的全部资源指令（policy 在调用侧，表只执行）。
func applyUniverse(t *testing.T, table *ClientTable, gen uint64, universe map[int64]*egress.Client) {
	t.Helper()
	table.ApplyBatch(resourceBatch(gen, universe, table.Accounts()))
}

// resourceBatch 与 scheduler.accountRuntime.resourceBatch 同形（见其注释）。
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
