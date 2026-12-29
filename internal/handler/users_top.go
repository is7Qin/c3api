// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package handler

import (
	"net/http"
	"sort"
	"sync"

	"github.com/is7qin/c3api/internal/httpface"
)

type cachedUsersTop struct {
	generation uint64
	response   UsersTopResponse
}

// 每个 top 只保留一份投影，不持有整轮计数表；期限由当次读取的快照决定。
type usersTopCache struct {
	mu    sync.Mutex
	items map[int]cachedUsersTop
}

// GetAdminUsersTop 按集群合并后的正计数排名，只有榜内用户需要批量查询邮箱。
func (h *AdminAPI) GetAdminUsersTop(w http.ResponseWriter, r *http.Request, params GetAdminUsersTopParams) {
	top := httpface.Deref(params.Top)
	if top < 1 {
		top = 20
	}
	if top > 100 {
		top = 100
	}
	snap := h.inflight(r.Context())
	cache := &h.usersTopCache
	cache.mu.Lock()
	cached, ok := cache.items[top]
	cache.mu.Unlock()
	unavailable := UsersTopResponse{InflightStatus: Unavailable, Users: []UsersTopEntry{}}
	if !snap.FreshAt(h.now()) {
		httpface.WriteJSON(w, http.StatusOK, unavailable)
		return
	}
	if ok && cached.generation == snap.Generation() {
		httpface.WriteJSON(w, http.StatusOK, cached.response)
		return
	}
	type pair struct {
		uid int64
		c   int64
	}
	var users []pair
	for uid, c := range snap.RangeUsers {
		users = append(users, pair{uid: uid, c: c})
	}
	sort.Slice(users, func(i, j int) bool {
		if users[i].c != users[j].c {
			return users[i].c > users[j].c
		}
		return users[i].uid < users[j].uid
	})
	n := min(top, len(users))
	resp := UsersTopResponse{InflightStatus: InflightStatus(snap.Status()), Users: make([]UsersTopEntry, n)}
	for _, u := range users[n:] {
		resp.OtherConcurrency += u.c
	}
	if n > 0 {
		ids := make([]int64, n)
		for i := range n {
			ids[i] = users[i].uid
		}
		emails, err := h.svc.UserEmails(r.Context(), ids)
		if err != nil {
			httpface.WriteServiceErr(w, err)
			return
		}
		for i, u := range users[:n] {
			resp.Users[i] = UsersTopEntry{UserId: u.uid, Email: emails[u.uid], Concurrency: u.c}
		}
	}
	// 邮箱查询在锁外。回填时重验原截止时间，过期的榜单既不缓存，也不返回。
	cache.mu.Lock()
	if !snap.FreshAt(h.now()) {
		resp = unavailable
	} else if cache.items[top].generation < snap.Generation() {
		cache.items[top] = cachedUsersTop{generation: snap.Generation(), response: resp}
	}
	cache.mu.Unlock()
	httpface.WriteJSON(w, http.StatusOK, resp)
}
