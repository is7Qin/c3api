// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inputmodel

import "github.com/is7qin/c3api/internal/domain"

// PriceEntryManual 手动设价入参。
type PriceEntryManual struct {
	Model          string
	Mode           domain.PriceMode
	InputPerM      *int64
	OutputPerM     *int64
	CacheReadPerM  *int64
	CacheWritePerM *int64
	// CacheWrite1hPerM 1h 缓存写价（单位/1M tokens，spec 2026-12-01-cache-ttl-billing）；
	// nil = 未发布（成本回退 5m 价），非 nil 0 = 显式免费。
	CacheWrite1hPerM *int64
	PricePerCall     *int64
	ImgInTokPerM     *int64
	ImgOutTokPerM    *int64
	PricePerImage    *int64
}
