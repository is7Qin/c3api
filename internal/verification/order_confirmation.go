// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package verification

import (
	"context"
	"strconv"
	"time"
)

// AllowOrderConfirmation 同一操作者的全部人工订单动作共用首请求起 60 秒的固定窗。
func (s *Store) AllowOrderConfirmation(ctx context.Context, userID int64) (bool, error) {
	k := "c3api:order-confirm:" + strconv.FormatInt(userID, 10)
	pipe := s.client.TxPipeline()
	count := pipe.Incr(ctx, k)
	pipe.ExpireNX(ctx, k, time.Minute)
	if _, err := pipe.Exec(ctx); err != nil {
		return false, err
	}
	return count.Val() <= 5, nil
}
