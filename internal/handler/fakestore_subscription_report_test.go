// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

// fakestore_subscription_report_test.go 是订阅运营报表读面在 handler 测试替身上的
// 缺省实现（spec `subscription-reports` §4.2）。
//
// 默认返回**空事实**（让 `*fakeStore` 满足 `service.Store`）；需要控制七段事实与
// 记录窗口的用例用 `subscription_reports_test.go` 的 `subReportFakeStore` 覆盖，
// **不**在这里加可变状态（否则每个 handler 用例都要背一份报表夹具）。

import (
	"context"
	"time"

	"github.com/is7qin/c3api/internal/repository"
)

// SubscriptionReportFacts 空事实（见文件头）。
func (s *fakeStore) SubscriptionReportFacts(context.Context, time.Time, time.Time) (*repository.SubscriptionReportFacts, error) {
	return &repository.SubscriptionReportFacts{}, nil
}
