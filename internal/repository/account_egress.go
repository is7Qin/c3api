// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package repository

import (
	"context"
	"fmt"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/ent"
	"github.com/is7qin/c3api/internal/ent/proxy"
)

func (row AccountFieldValues) proxyIDs() []int64 {
	a := domain.Account{AdditionalProxyIDs: row.AdditionalProxyIDs}
	if row.ProxyID != 0 || row.proxyIDSet {
		a.ProxyID = &row.ProxyID
	}
	return a.ProxyIDs()
}

// 只在写事务内使用：先锁 users → accounts → templates，再一次按升序锁全批代理。
// 这里必须包括不可见旧项（不能丢掉它们，也要检查合并后是否同规格）。
func lockBindingProxies(ctx context.Context, client *ent.Client, ids []int64) (map[int64]*domain.Proxy, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := client.Proxy.Query().Where(proxy.IDIn(sortedUniqueIDs(ids)...), proxy.DeletedAtIsNil(),
		func(s *entsql.Selector) { s.ForUpdate() }).Order(ent.Asc(proxy.FieldID)).All(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*domain.Proxy, len(rows))
	for _, row := range rows {
		p := toDomainProxy(row)
		byID[p.ID] = &p
	}
	return byID, nil
}

// 仅标记锁定行证实的绑定资格丢失。普通创建和批改保留原哨兵与文案。
type lockedProxyRejection struct{ error }

func (e lockedProxyRejection) Unwrap() error { return e.error }

// resolveProxyWrite 用锁定行合并、校验，绝不把隐藏代理的 ID、归属或规格带进错误。
// requested=nil 仅用于转属复核；显式空集合是清空可管理项。
func resolveProxyWrite(scope domain.AccountScope, target int64, old, requested []int64, scalar bool, byID map[int64]*domain.Proxy) ([]int64, error) {
	for _, id := range requested {
		if p := byID[id]; p == nil || !scope.CanBindProxy(p.OwnerUID, target) {
			return nil, lockedProxyRejection{ErrNotFound}
		}
	}
	ids := old
	if requested != nil {
		visible := func(id int64) bool {
			p := byID[id]
			return !scope.Set || (p != nil && scope.CanBindProxy(p.OwnerUID, target))
		}
		if scalar {
			count := 0
			for _, id := range old {
				if visible(id) {
					count++
				}
			}
			if count > 1 {
				return nil, fmt.Errorf("%w: multiple proxies are bound; use proxy_ids", ErrConflict)
			}
		}
		ids = domain.MergeProxyIDs(old, requested, visible)
	}
	if _, err := domain.RequestedProxyIDs(nil, &ids); err != nil {
		return nil, ErrInvalidInput
	}
	seen := make(map[[16]byte]bool, len(ids))
	for _, id := range ids {
		p := byID[id]
		if p == nil {
			return nil, ErrNotFound
		}
		// 已有平台代理可以保留。私池转属不兼容时沿用 400，要求管理员显式改绑。
		if !domain.PlatformAccountScope().CanBindProxy(p.OwnerUID, target) {
			return nil, ErrInvalidInput
		}
		key := p.EgressSpec().Key()
		if seen[key] {
			return nil, lockedProxyRejection{ErrInvalidInput}
		}
		seen[key] = true
	}
	return ids, nil
}
