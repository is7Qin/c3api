// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// supplier_view_reload_test.go 验证账号归属/启用写面在成功后触发财务视图本地
// Reload（spec 2026-10-09 §4.6.3 发布屏障）——名称类补丁不触发（不换代）。

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/notify"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/supplier"
)

type blockedViewStore chan struct{}

func (s blockedViewStore) LoadSupplierView(ctx context.Context) (map[int64]int64, map[int64]int, error) {
	s <- struct{}{}
	<-ctx.Done()
	return nil, nil, ctx.Err()
}

type blockedAccountPublisher struct {
	pubRecorder
	started time.Time
	err     error
}

func (p *blockedAccountPublisher) Publish(ctx context.Context, ch notify.Change) error {
	p.started = time.Now()
	_ = p.pubRecorder.Publish(ctx, ch)
	select {
	case <-ctx.Done():
		p.err = ctx.Err()
	case <-time.After(2 * time.Second): // 虚拟时钟看门狗，未设期限时不能挂死用例。
	}
	return p.err
}

func TestPublishDeadlineScope(t *testing.T) {
	t.Run("account recovery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			fs, pub := newFakeStore(), &blockedAccountPublisher{}
			acc := seedLifecycleAccount(t, fs)
			fs.accGroups[acc.ID] = []int64{7}
			svc := &Service{store: fs, inv: &invRecorder{}, pub: pub}
			svc.invalidateAccountLifecycle(t.Context(), acc.ID)
			require.Equal(t, &notify.Change{Groups: []int64{7}}, pub.last())
			require.ErrorIs(t, pub.err, context.DeadlineExceeded)
			require.Equal(t, time.Second, time.Since(pub.started))
		})
	})
	for name, change := range map[string]notify.Change{
		"rules":   {Rules: true},
		"pricing": {Pricing: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pub := &blockedAccountPublisher{}
				svc := &Service{pub: pub}
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				svc.publish(ctx, change)
				require.Equal(t, &change, pub.last())
				require.False(t, pub.cancelled)
				require.NoError(t, pub.err, "non-account notification should survive pool pressure")
				require.Equal(t, 2*time.Second, time.Since(pub.started))
			})
		})
	}
}

func TestSupplierViewReloadFailureStillPublishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := newFakeStore()
		acc := seedLifecycleAccount(t, fs)
		fs.accGroups[acc.ID] = []int64{7}
		inv, pub := &invRecorder{}, &blockedAccountPublisher{}
		queries := make(blockedViewStore, 1)
		loader := supplier.NewViewLoader(supplier.ViewConfig{}, queries, supplier.NewSupplierSnapshot(time.Minute), nil)
		first, release := context.WithCancel(t.Context())
		defer release()
		go loader.LoadOnce(first)
		<-queries // 周期读占用串行入口，写后刷新只能排队。
		svc := &Service{store: fs, inv: inv, pub: pub, supplierViewReload: loader}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			_, err := svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{SupplierUserID: new(int64(42)), UpstreamKey: new("new")}, nil)
			done <- err
		}()
		synctest.Wait()
		require.Zero(t, inv.total(), "finance must run before route invalidation")
		require.Zero(t, pub.total())
		require.NoError(t, <-done)
		require.Equal(t, 3*time.Second, pub.started.Sub(start))
		require.ErrorIs(t, pub.err, context.DeadlineExceeded, "blocked publisher must see its own deadline")
		require.Equal(t, time.Second, time.Since(pub.started), "notification budget starts after finance times out")
		require.Empty(t, queries, "timed-out waiter issued a second query")
		require.Equal(t, supplier.ViewLoadStats{Attempts: 2}, loader.Stats())
		require.Equal(t, []int64{7}, inv.last().gids)
		require.True(t, inv.last().key)
		require.Equal(t, 1, pub.total())
		require.False(t, pub.cancelled)
		require.Equal(t, &notify.Change{Groups: []int64{7}, Clients: true, SupplierView: true}, pub.last())
	})
}

func TestSupplierViewUnrelatedWrites(t *testing.T) {
	fs := newFakeStore()
	tpl := staticProbeTemplate()
	acc := probeAccountFor(tpl)
	acc.SupplierUserID = 42
	fs.tpls[tpl.ID], fs.accs[acc.ID], fs.groups[7] = tpl, acc, &domain.Group{ID: 7}
	pub, reload := &notifyRecorder{}, &fakeSupplierViewReloader{}
	svc := New(Deps{Store: fs, Invalidate: NopInvalidator{}, Publisher: pub, SupplierViewReload: reload, Prober: &fakeAccountProber{}, EmailCodeStore: testEmailCodes})
	_, err := svc.ProbeAccount(t.Context(), acc.ID, AccountProbeRequest{Model: "m1", Format: domain.FormatOpenAIChat})
	require.NoError(t, err)
	require.Empty(t, pub.changes)
	for _, p := range []repository.AccountPatch{{GroupIDs: &[]int64{7}}, {SupplierUserID: new(int64(42))}, {UpstreamKey: new("replacement")}} {
		_, err := svc.PatchAccount(t.Context(), acc.ID, p, nil)
		require.NoError(t, err)
	}
	require.Zero(t, reload.calls)
	_, err = svc.UpdateAccountsBatch(t.Context(), []int64{acc.ID}, repository.AccountPatch{Enabled: new(false)})
	require.NoError(t, err)
	require.Equal(t, 1, reload.calls, "retain the local enable/disable barrier")
	require.Len(t, pub.changes, 4)
	for _, ch := range pub.changes {
		require.False(t, ch.SupplierView)
	}
}

// fakeSupplierViewReloader 计数 Reload 调用（模拟 *supplier.ViewLoader）。
type fakeSupplierViewReloader struct{ calls int }

func (f *fakeSupplierViewReloader) Reload(ctx context.Context) bool {
	f.calls++
	return true
}

// TestPatchAccountOwnershipTriggersSupplierViewReload 转属/启用经唯一写点后须触发
// 财务视图换代；纯名称补丁不触发。
func TestPatchAccountOwnershipTriggersSupplierViewReload(t *testing.T) {
	ctx := context.Background()
	fs := newFakeStore()
	acc := seedLifecycleAccount(t, fs)
	reload := &fakeSupplierViewReloader{}
	svc := &Service{store: fs, inv: &invRecorder{}, supplierViewReload: reload}

	name := "renamed"
	_, err := svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{Name: &name}, nil)
	require.NoError(t, err)
	require.Zero(t, reload.calls, "名称补丁不触发视图换代")

	owner := int64(42)
	_, err = svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{SupplierUserID: &owner}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, reload.calls, "归属转属须触发财务视图换代")

	off := false
	_, err = svc.PatchAccount(ctx, acc.ID, repository.AccountPatch{Enabled: &off}, nil)
	require.NoError(t, err)
	require.Equal(t, 2, reload.calls, "启用/禁用须触发财务视图换代")
}

// TestCreateAccountOwnedTriggersSupplierViewReload 带归属创建须触发视图换代
// （否则调度快照已含、财务视图未含，准入门一直拒绝该账号入选）；平台自有不触发。
func TestCreateAccountOwnedTriggersSupplierViewReload(t *testing.T) {
	ctx := context.Background()
	fs := newFakeStore()
	svc := &Service{store: fs, inv: &invRecorder{}}
	_, err := svc.CreateTemplate(ctx, &domain.Template{Name: "t", BaseURL: "https://u", SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIChat}})
	require.NoError(t, err)
	reload := &fakeSupplierViewReloader{}
	svc.supplierViewReload = reload

	_, err = svc.CreateAccount(ctx, repository.AccountPatch{Name: new("ownless"), TemplateID: new(int64(1)), UpstreamKey: new("k")})
	require.NoError(t, err)
	require.Zero(t, reload.calls, "平台自有创建不触发视图换代")

	owner := int64(7)
	_, err = svc.CreateAccount(ctx, repository.AccountPatch{Name: new("owned"), TemplateID: new(int64(1)), UpstreamKey: new("k2"), SupplierUserID: &owner})
	require.NoError(t, err)
	require.Equal(t, 1, reload.calls, "带归属创建须触发视图换代")
}

// TestImportCodexOAuthSupplierScopeTriggersSupplierViewReload 批量导入入口与设备码
// 登录共用写核心：供应商作用域的导入必须在批末触发财务视图换代（屏障在核心内，
// 入口不得各自记得调用）。
func TestImportCodexOAuthSupplierScopeTriggersSupplierViewReload(t *testing.T) {
	fs := newFakeStore()
	fs.tpls[1] = &domain.Template{ID: 1, Name: "t", CredentialType: credential.TypeCodexOAuth}
	reload := &fakeSupplierViewReloader{}
	svc := New(Deps{Store: fs, Invalidate: &invRecorder{}, EmailCodeStore: testEmailCodes, SupplierViewReload: reload})
	tplID := int64(1)

	supplierCtx := domain.WithAccountScope(context.Background(), domain.SupplierAccountScope(42))
	_, err := svc.ImportCodexOAuthAccounts(supplierCtx, []domain.CodexOAuthImportItem{{
		CodexEmail: "s@example.com", CodexAccountID: "acc-s",
		CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt",
	}}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, reload.calls, "供应商面导入须触发视图换代")

	_, err = svc.ImportCodexOAuthAccounts(context.Background(), []domain.CodexOAuthImportItem{{
		CodexEmail: "p@example.com", CodexAccountID: "acc-p",
		CodexOAuthToken: "at", CodexOAuthRefreshToken: "rt",
	}}, &tplID, nil, domain.CodexImportConfig{})
	require.NoError(t, err)
	require.Equal(t, 1, reload.calls, "管理面导入不触发供应商视图换代")
}
