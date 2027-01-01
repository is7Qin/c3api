// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package inflight

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

// socket 到期可能先于 ctx.Done()；期限按 context 的时钟判断，不能用观测采样时钟。
func readExpired(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && time.Until(deadline) <= 0
}

// Read 按采集开始时间共享一轮结果（含降级）；冷读由请求自身执行，没有后台补读。
func (o *Observer) Read(parent context.Context) domain.InflightSnapshot {
	if readExpired(parent) {
		return domain.InflightSnapshot{}
	}
	if last := o.latest.Load(); last != nil && last.FreshAt(o.now()) {
		return *last
	}

	// 排队、查成员和全部批次共用一个预算。持有后重验，前一位可能已换代。
	ctx, cancel := context.WithTimeout(parent, redisBudget)
	defer cancel()
	select {
	case o.readGate <- struct{}{}:
		defer func() { <-o.readGate }()
	case <-ctx.Done():
		return domain.InflightSnapshot{}
	}
	if readExpired(ctx) {
		return domain.InflightSnapshot{}
	}
	start := o.now()
	generation := uint64(1)
	if last := o.latest.Load(); last != nil {
		if last.FreshAt(start) {
			return *last
		}
		generation += last.Generation()
	}
	until := start.Add(reportInterval)
	snapshot := o.collect(ctx, start, until, generation)
	if !snapshot.FreshAt(o.now()) {
		return domain.InflightSnapshot{}
	}
	if readExpired(ctx) { // 观测自身超时也共享，避免故障时一请求一轮。
		snapshot = domain.NewInflightSnapshot(generation, until, domain.InflightUnavailable, nil, nil, nil)
	}
	if readExpired(parent) { // 请求取消或自身期限已到，不占用代号。
		return domain.InflightSnapshot{}
	}
	o.latest.Store(&snapshot)
	return snapshot
}

func (o *Observer) collect(ctx context.Context, start, until time.Time, generation uint64) domain.InflightSnapshot {
	unavailable := domain.NewInflightSnapshot(generation, until, domain.InflightUnavailable, nil, nil, nil)
	ids, err := o.members(ctx, o.rdb, start)
	if err != nil || len(ids) == 0 || readExpired(ctx) {
		return unavailable
	}
	seen := make(map[string]struct{}, len(ids))
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; !ok {
			seen[id] = struct{}{}
			keys = append(keys, reportKey(id))
		}
	}

	var users, accounts, bindings map[int64]int64
	valid := 0
	for batch := range slices.Chunk(keys, 4) { // 每批至多 4 × 4 MiB。
		if readExpired(ctx) {
			return unavailable
		}
		values, err := o.rdb.MGet(ctx, batch...).Result()
		if err != nil || len(values) != len(batch) {
			return unavailable
		}
		for _, value := range values {
			if readExpired(ctx) {
				return unavailable
			}
			raw, ok := value.(string)
			if !ok {
				continue
			}
			u, a, b, ok := decode(raw)
			if !ok {
				continue
			}
			if valid == 0 {
				users, accounts, bindings = u, a, b // 首份已是本轮私有表，不再复制。
			} else if !addCounts(users, u) || !addCounts(accounts, a) || !addCounts(bindings, b) {
				return unavailable
			}
			valid++
		}
	}
	if valid == 0 || readExpired(ctx) {
		return unavailable
	}
	status := domain.InflightPartial
	if _, self := seen[o.src]; self && valid == len(keys) {
		status = domain.InflightComplete
	}
	return domain.NewInflightSnapshot(generation, until, status, users, accounts, bindings)
}

func addCounts(dst, src map[int64]int64) bool {
	for id, n := range src {
		prev := dst[id]
		if n > math.MaxInt64-prev {
			return false
		}
		dst[id] = prev + n
	}
	return true
}
