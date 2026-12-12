// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

// 付款主体出生冻结（spec 2026-12-12-org-shared-balance §4.3/§5，K2；P2 = 只有契约、
// 零行为差异）的 proxy 面证据：
//   - 写点唯一：`logWithCtx` 从 `reqMeta.payerID` 盖章两列（> 0 才写 'org' + id，
//     否则保持 nil ⇒ usage_logs 落 NULL）。P2 没有任何代码写 `reqMeta.payerID` ⇒ 恒 0；
//   - 配置矩阵（spec P2 验收）：billing 开/关 × 余额预检开/关 四种组合下，「凡进入
//     billing 的行都不漏盖 payer」的 P2 形态 = 两列恒 NULL 且不 panic；
//     · 预检开 = handleFormat（chat/images/responses，guardPipeline precheckBalance=true）
//     · 预检关 = HandleSearch（guardPipeline precheckBalance=false）
//   - 接线缝：payerID > 0 时盖章（P3 只改 `rm.payerID` 的赋值来源，不改本函数）。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/usage"
)

// TestLogWithCtxPayerBirthStamp 出生盖章的唯一实现（logWithCtx）逐格锁定：
// P2 的恒 0 路径两列 nil；> 0 路径写 'org' + id 拷贝（P3 接线缝）；非法负值不写。
func TestLogWithCtxPayerBirthStamp(t *testing.T) {
	baseCtx := func(rm *reqMeta) context.Context {
		if rm == nil {
			return context.Background()
		}
		return context.WithValue(context.Background(), ctxKeyReqMeta{}, rm)
	}
	for _, c := range []struct {
		name      string
		rm        *reqMeta
		wantKind  *string
		wantPayer *int64
	}{
		{"无 reqMeta（理论无，防御）", nil, nil, nil},
		{"P2 恒 0（= 个人付款）", &reqMeta{}, nil, nil},
		{"P3 接线缝：payerID>0 → org", &reqMeta{payerID: 7}, new("org"), new(int64(7))},
		{"非法负值不盖章", &reqMeta{payerID: -1}, nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := logWithCtx(baseCtx(c.rm), &domain.UsageLog{RequestID: "payer-stamp"})
			if c.wantKind == nil {
				require.Nil(t, l.PayerKind, "不许给非组织付款盖章（P2 恒 0 ⇒ 两列 NULL）")
			} else {
				require.NotNil(t, l.PayerKind)
				require.Equal(t, *c.wantKind, *l.PayerKind)
			}
			if c.wantPayer == nil {
				require.Nil(t, l.PayerID)
			} else {
				require.NotNil(t, l.PayerID)
				require.Equal(t, *c.wantPayer, *l.PayerID)
			}
			// 出生快照必须与 reqMeta 解耦（拷贝而不是别名）：rm 后续变化不得回头
			// 改写已构造的行。
			if c.rm != nil {
				c.rm.payerID = 99
				if l.PayerID != nil {
					require.Equal(t, *c.wantPayer, *l.PayerID, "payer_id 必须是出生时刻的拷贝")
				}
			}
		})
	}
}

// TestProxyPayerBirthStateMatrix spec P2 验收的配置矩阵：billing 开/关 × 余额预检
// 开/关，账单行（进入 billing 的行）两列恒 NULL 且不 panic。四格都用真实请求驱动
// guardPipeline（不是直调函数据），确保 reqMeta 在真实 ctx 传递链上被读到。
func TestProxyPayerBirthStateMatrix(t *testing.T) {
	// —— 预检开（handleFormat：chat）——
	for _, capture := range []bool{true, false} {
		t.Run(fmt.Sprintf("precheck_on_billing_%t", capture), func(t *testing.T) {
			up := fakeOpenAI(t, "")
			defer up.Close()
			store := &captureLogStore{}
			rec := usage.New(usage.UsageConfig{
				BatchSize: 100, FlushInterval: time.Hour,
				QuotaFlushInterval: time.Hour,
			}, store, nil)
			bal := billing.NewBalances(fakeBalanceLoader{m: map[int64]int64{1: 50000}}, nil)
			require.NoError(t, bal.Reload(context.Background()), "余额快照加载（预检路径可达）")
			p := newTestProxyBillingT3Logs(t, up.URL, &fakePriceLookup{
				entries:  map[string]*domain.PriceEntry{"gpt-4o": proxyPricingEntry()},
				variants: map[string][]*domain.PriceVariant{"gpt-4o": proxyPricingVariants()},
			}, bal, rec)
			p.cfg.BillingCapture = capture

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"gpt-4o","messages":[]}`))
			req.Header.Set("Authorization", "Bearer ck-1")
			recw := httptest.NewRecorder()
			p.HandleChat(recw, req)
			require.Equal(t, http.StatusOK, recw.Code, "body=%s", recw.Body.String())

			require.NoError(t, rec.Close(context.Background()))
			store.mu.Lock()
			logs := append([]*domain.UsageLog(nil), store.logs...)
			store.mu.Unlock()
			require.Len(t, logs, 1, "billable 行必须经单写点入账")
			require.Nil(t, logs[0].PayerKind, "billing=%t 的账单行 payer_kind 必须 NULL（P2 恒个人）", capture)
			require.Nil(t, logs[0].PayerID, "billing=%t 的账单行 payer_id 必须 NULL（P2 恒个人）", capture)
		})
	}

	// —— 预检关（search：guardPipeline precheckBalance=false）——
	for _, capture := range []bool{true, false} {
		t.Run(fmt.Sprintf("precheck_off_billing_%t", capture), func(t *testing.T) {
			up, _ := newCodexSearchUpstream(t, codexSearchStep{status: 200, body: searchRespRaw})
			defer up.Close()
			store := &captureLogStore{}
			p, _ := newTestSearchProxy(t, []searchTestAcct{{
				id: 10, tplID: 1, credType: credential.TypeAPIKey, key: "sk-upstream",
			}}, up.URL, searchBillingHooks(nil), store)
			p.cfg.BillingCapture = capture
			srv := httptest.NewServer(AIRouter(p))
			defer srv.Close()

			resp := postSearch(t, srv, searchReqBody, "")
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)

			require.NoError(t, p.rec.Close(context.Background()))
			store.mu.Lock()
			logs := append([]*domain.UsageLog(nil), store.logs...)
			store.mu.Unlock()
			require.Len(t, logs, 1, "billable 行必须经单写点入账")
			require.Nil(t, logs[0].PayerKind, "billing=%t 的 search 账单行 payer_kind 必须 NULL", capture)
			require.Nil(t, logs[0].PayerID, "billing=%t 的 search 账单行 payer_id 必须 NULL", capture)
		})
	}
}
