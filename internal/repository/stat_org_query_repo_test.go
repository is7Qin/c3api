// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// 仅夹具持有全部输入；基准只计折叠和最终排序，不计输入构造或 PG 扫描。
func reportFoldRows(days int) []orgUsageRow {
	rows := make([]orgUsageRow, 0, days*100)
	for d := range days {
		for j := range 100 {
			rows = append(rows, orgUsageRow{
				day:   time.Date(2026, 8, 1+d, 0, 0, 0, 0, time.UTC),
				model: []byte(strconv.Itoa(j)),
				m:     domain.OrgUsageMeasures{Requests: 2, Errors: 1, InputTokens: 3, OutputTokens: 5, TotalTokens: 8, Cost: int64(j + 1)},
			})
		}
	}
	return rows
}

func runReportFold(t testing.TB, rows []orgUsageRow) ([]domain.OrgUsageDay, []domain.OrgUsageModel) {
	fold := newOrgUsageFold()
	for i := range rows {
		if err := fold.add(&rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	return fold.result()
}

func TestOrgUsageReportFold(t *testing.T) {
	for _, days := range []int{30, 365} {
		t.Run(strconv.Itoa(days), func(t *testing.T) {
			daily, models := runReportFold(t, reportFoldRows(days))
			require.Len(t, daily, days)
			require.Len(t, models, 100)
			for d, day := range daily {
				require.Equal(t, time.Date(2026, 8, 1+d, 0, 0, 0, 0, time.UTC), day.Day)
				require.Equal(t, domain.OrgUsageMeasures{Requests: 200, Errors: 100, InputTokens: 300, OutputTokens: 500, TotalTokens: 800, Cost: 5050}, day.OrgUsageMeasures)
			}
			for i, model := range models {
				if i > 0 {
					require.Less(t, models[i-1].Model, model.Model)
				}
				j, err := strconv.Atoi(model.Model)
				require.NoError(t, err)
				n := int64(days)
				require.Equal(t, domain.OrgUsageMeasures{Requests: 2 * n, Errors: n, InputTokens: 3 * n, OutputTokens: 5 * n, TotalTokens: 8 * n, Cost: int64(j+1) * n}, model.OrgUsageMeasures)
			}
			// 容许切片扩容余量，但不能把整张日×模型表的容量挂在任一输出上。
			require.LessOrEqual(t, cap(daily), 4*len(daily))
			require.LessOrEqual(t, cap(models), 4*len(models))
		})
	}
}

func BenchmarkReportFold(b *testing.B) {
	for _, days := range []int{30, 365} {
		b.Run(strconv.Itoa(days)+"d_100models", func(b *testing.B) {
			rows := reportFoldRows(days)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				daily, models := runReportFold(b, rows)
				if len(daily) != days || len(models) != 100 {
					b.Fatal("unexpected report dimensions")
				}
			}
		})
	}
}
