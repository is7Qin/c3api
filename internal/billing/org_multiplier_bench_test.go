// SPDX-License-Identifier: AGPL-3.0-or-later

package billing

// 组织路径有效倍率的基准（X8+X17 的 A/B 口径）：热路径 = 一次政策域 map 读 +
// 值内短切片扫描。绝对 ns 不作门禁（§11：绝对 ns 一律进 B 层用比值），这里只
// 提供同进程 A/B 的读数；org 路径的 tripwire 在 `-tags perf` 的
// org_multiplier_perf_test.go。

import (
	"context"
	"testing"

	"github.com/is7qin/c3api/internal/domain"
)

// 下面两个 helper 把「一格组织命中」装成 loader 的装载结果（X8 改形状时只改这里，
// 基准主体不动，保证 A/B 测的是同一段热路径）。
func domainOrgMemberships1(userID, orgID int64, active bool) map[int64][]domain.OrgMembership {
	return map[int64][]domain.OrgMembership{userID: {{OrgID: orgID, OrgActive: active}}}
}

func orgGrants1(orgID, groupID int64, mult int) []domain.OrgGroupGrant {
	return []domain.OrgGroupGrant{{OrgID: orgID, GroupID: groupID, Mult: mult}}
}

// BenchmarkEffectiveMultiplierOrgHit 组织成员命中组织授予（V1 单组织 + 1 条授予）。
func BenchmarkEffectiveMultiplierOrgHit(b *testing.B) {
	const userID, groupID = int64(1), int64(1)
	loader := fakeBalLoader{
		m:   map[int64]int64{userID: 100},
		gm:  map[int64]int{groupID: 15000},
		om:  domainOrgMemberships1(userID, 7, true),
		oam: orgGrants1(7, groupID, 5000),
	}
	bal := NewBalances(loader, nil)
	if err := bal.ReloadMultipliers(context.Background()); err != nil {
		b.Fatal(err)
	}
	if got := bal.EffectiveMultiplier(userID, groupID); got != 5000 {
		b.Fatalf("setup: got %d", got)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := bal.EffectiveMultiplier(userID, groupID); got != 5000 {
			b.Fatalf("unexpected multiplier %d", got)
		}
	}
}

// BenchmarkEffectiveMultiplierNoOrgs 无组织部署（hasOrgPolicy=false 闸门）：与命中
// assignment 的路径同级。
func BenchmarkEffectiveMultiplierNoOrgs(b *testing.B) {
	const userID, groupID = int64(1), int64(1)
	bal := NewBalances(fakeBalLoader{
		m:  map[int64]int64{userID: 100},
		gm: map[int64]int{groupID: 15000},
	}, nil)
	if err := bal.ReloadMultipliers(context.Background()); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := bal.EffectiveMultiplier(userID, groupID); got != 15000 {
			b.Fatalf("unexpected multiplier %d", got)
		}
	}
}

// BenchmarkEffectiveMultiplierHit 命中路径（assignment 命中即早退）：X5 同进程
// A/B 口径的被调用函数成本——变体 B/C 是否把 cost 压回内联预算由 `-m=2` 的
// "inlining call to (*Balances).EffectiveMultiplier" 与这里的 ns/op 共同判定。
func BenchmarkEffectiveMultiplierHit(b *testing.B) {
	const userID, groupID = int64(1), int64(1)
	bal := NewBalances(fakeBalLoader{
		m:  map[int64]int64{userID: 100},
		gm: map[int64]int{groupID: 15000},
		am: map[AssignmentKey]int{{UserID: userID, GroupID: groupID}: 3000},
	}, nil)
	if err := bal.Reload(context.Background()); err != nil {
		b.Fatal(err)
	}
	if got := bal.EffectiveMultiplier(userID, groupID); got != 3000 {
		b.Fatalf("setup: got %d", got)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if got := bal.EffectiveMultiplier(userID, groupID); got != 3000 {
			b.Fatalf("unexpected multiplier %d", got)
		}
	}
}
