// SPDX-License-Identifier: AGPL-3.0-or-later

package handler

// 组织替换写的 **HTTP 层并发**门禁（Y5）：真库 + 真 service + 管理面路由，60 个并发
// PUT（成员/授予混发、两套不同集合交替）必须 **0×500**。服务层已用组织行锁结构性
// 消除 ABBA，本用例验证「错误面也闭环」：即便极端并发下走到兜底重试耗尽，也只允许
// 409，不允许 500。
//
// 为什么在 handler 跑：R4 实测 HTTP 层 22/60 落 500，而 service 层修复只能证明错误
// 类型；状态码映射（ErrConflict → 409）必须从真实路由上看到。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/service"
)

// TestAdminOrganizationsConcurrentReplaceHTTP 60 次并发替换（成员/授予混合）：
// 全部 2xx/409、0×500。
func TestAdminOrganizationsConcurrentReplaceHTTP(t *testing.T) {
	repos, _ := probePGBase(t)
	ctx := context.Background()
	svc := service.New(service.Deps{
		Store: repos, Invalidate: service.NopInvalidator{}, EmailCodeStore: testEmailCodes,
	})
	adminH := New(svc)
	r := chi.NewRouter()
	r.Mount("/", adminH.Router())
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	owner := probePGUser(t, repos, "org-http-race-owner@example.com")
	m1 := probePGUser(t, repos, "org-http-race-m1@example.com")
	m2 := probePGUser(t, repos, "org-http-race-m2@example.com")
	org, err := repos.CreateOrganization(ctx, "http-race", owner.ID)
	require.NoError(t, err)
	g1, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "http-race-g1", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)
	g2, err := repos.Groups.CreateGroup(ctx, &domain.Group{
		Name: "http-race-g2", Visibility: domain.GroupVisibilityPrivate, PriceMultiplier: 10000,
	})
	require.NoError(t, err)

	memberBodies := []string{
		fmt.Sprintf(`{"owner_user_id":%d,"user_ids":[%d,%d]}`, owner.ID, owner.ID, m1.ID),
		fmt.Sprintf(`{"owner_user_id":%d,"user_ids":[%d,%d]}`, owner.ID, owner.ID, m2.ID),
	}
	assignBodies := []string{
		fmt.Sprintf(`{"group_assignments":[{"group_id":%d,"price_multiplier":0.5}]}`, g1.ID),
		fmt.Sprintf(`{"group_assignments":[{"group_id":%d},{"group_id":%d,"price_multiplier":0}]}`, g1.ID, g2.ID),
	}
	memberPath := fmt.Sprintf("/api/admin/organizations/%d/members", org.ID)
	assignPath := fmt.Sprintf("/api/admin/organizations/%d/group-assignments", org.ID)

	const requests = 60
	codes := make([]int, 0, requests)
	var mu sync.Mutex
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < requests; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			var rec *httptest.ResponseRecorder
			if i%2 == 0 {
				rec = do(http.MethodPut, memberPath, memberBodies[(i/2)%2])
			} else {
				rec = do(http.MethodPut, assignPath, assignBodies[(i/2)%2])
			}
			mu.Lock()
			codes = append(codes, rec.Code)
			if rec.Code == http.StatusInternalServerError {
				t.Logf("request %d body=%s status=500 body=%s", i, memberPath, rec.Body.String())
			}
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	require.Len(t, codes, requests)
	for _, code := range codes {
		require.NotEqual(t, http.StatusInternalServerError, code, "并发替换不得 500（只允许 200/409）")
		require.True(t, code == http.StatusOK || code == http.StatusConflict,
			"并发替换的状态码只能是 200 或 409，实际 %d（codes=%v）", code, codes)
	}
	okCount := 0
	for _, code := range codes {
		if code == http.StatusOK {
			okCount++
		}
	}
	require.Greater(t, okCount, 0, "至少要有成功的请求")
}
