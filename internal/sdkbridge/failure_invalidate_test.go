// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

// failure_invalidate_test.go 是 B1 的验收（spec §9 V9 / V10）：
//
//   - 陈旧 K（库里 identity_revision 已推进）⇒ 失效调度器快照一次 + `ErrStaleFailureRevision`，
//     **不 CAS、不落库、不摘内存**；
//   - 陈旧 E（recover 推进了 failure_epoch，K 不变）⇒ 同上（CAS 命中 0 行）；
//   - 快照失效之后（下一轮选号读到库里真值）用**新** (K, E) 上报的判决必须落库
//     ——证明前面的拒绝是围栏的结果，不是链坏了。
//
// 判据分两层（缺一层就能被"什么都不做"的实现骗过）：
//  1. 拒绝面：`Errors.Is(err, ErrStaleFailureRevision)` + `invalidations == 1` +
//     库里没有写（`failed_at` 仍为 nil / 生命周期代际未推进）+ 内存未摘除；
//  2. 收敛面：推进后的新判决 CAS 成功且**不再**失效快照（成功路径不调用 Invalidator）。

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
)

// invalidatorRecorder 记录 `InvalidateAccount` 的调用（B1 的收敛动作）。
type invalidatorRecorder struct {
	mu  sync.Mutex
	ids []int64
}

func (r *invalidatorRecorder) InvalidateAccount(accountID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, accountID)
}

func (r *invalidatorRecorder) snapshot() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.ids...)
}

// newFencedFailureAccount 构造围栏路径所需的账号（K/E 由调用方给）。
func newFencedFailureAccount(k, e int64) *domain.Account {
	return &domain.Account{
		ID: 7, TemplateID: 10, UpstreamKey: "sk",
		LifecycleRevision: 1, IdentityRevision: k, FailureEpoch: e,
		Template: &domain.Template{ID: 10, BaseURL: "https://api.openai.com", CredentialType: credential.TypeCodexOAuth},
		Ext:      &domain.AccountExt{CredentialType: credential.TypeCodexOAuth},
	}
}

// TestHandleFailureStaleRevisionInvalidatesSnapshot 是 V9：陈旧 K ⇒ 失效快照一次、
// 不写库；推进到新 K 之后同一 (来源 E) 的新判决落库。
func TestHandleFailureStaleRevisionInvalidatesSnapshot(t *testing.T) {
	// 库里已经是 K=2（管理面换过凭据），事件来自旧身份 K=1。
	store := &epochRetryStore{acct: newFencedFailureAccount(2, 1)}
	failer := &retryFakeFailer{}
	inv := &invalidatorRecorder{}
	// 每个用例一个独立门（限频不跨用例串扰；丢弃类 Warn 与本用例判据无关）。
	deps := FailureDeps{
		Store: store, Failer: failer, Latch: newRetryFakeLatch(),
		Invalidator: inv, WarnGate: NewWarnGate(credentialWarnInterval, nil),
	}

	err := HandleFailure(context.Background(), deps,
		failEvent(7, 1, errors.New("fatal")))
	require.ErrorIs(t, err, ErrStaleFailureRevision, "陈旧 K ⇒ 判决被判陈旧")
	require.Equal(t, []int64{7}, inv.snapshot(), "陈旧 K ⇒ 失效调度器快照恰一次（K 与请求级 E 收敛）")
	require.Equal(t, 0, store.casCalls, "陈旧 K ⇒ 不走到 CAS（未成功调用、无写）")
	require.Equal(t, 0, failer.calls, "陈旧 K ⇒ 内存不摘除（CAS 之前不得有账号级动作）")
	require.Nil(t, store.acct.FailedAt, "陈旧 K ⇒ 不落库")
	require.Equal(t, int64(1), store.acct.LifecycleRevision, "陈旧 K ⇒ 配置代际不推进")

	// 快照失效之后（下一轮选号读到 K=2）：新 K 事件必须落库。
	require.NoError(t, HandleFailure(context.Background(), deps,
		CredentialFailure{AccountID: 7, SourceRevision: 2, SourceFailureEpoch: 1, Cause: errors.New("fatal")}),
		"新 K 判决必须被接受")
	require.Equal(t, 1, store.casCalls, "新 K 判决走 CAS")
	require.NotNil(t, store.acct.FailedAt, "新 K 判决落库")
	require.Equal(t, 1, failer.calls, "CAS 成功之后才摘除内存")
	require.Len(t, inv.snapshot(), 1, "成功路径**不得**再失效快照（只有陈旧判决才收敛）")
}

// TestHandleFailureStaleFailureEpochInvalidatesSnapshot 是 V10：K 不变、E 已被 recover
// 推进（CAS 命中 0 行）⇒ 同样失效快照一次且不落库；推进后的新 E 判决落库。
func TestHandleFailureStaleFailureEpochInvalidatesSnapshot(t *testing.T) {
	// K=1 未变，E=2（recover 已推进判决环境），事件仍带旧 E=1。
	store := &epochRetryStore{acct: newFencedFailureAccount(1, 2)}
	failer := &retryFakeFailer{}
	inv := &invalidatorRecorder{}
	deps := FailureDeps{
		Store: store, Failer: failer, Latch: newRetryFakeLatch(),
		Invalidator: inv, WarnGate: NewWarnGate(credentialWarnInterval, nil),
	}

	err := HandleFailure(context.Background(), deps,
		CredentialFailure{AccountID: 7, SourceRevision: 1, SourceFailureEpoch: 1, Cause: errors.New("fatal")})
	require.ErrorIs(t, err, ErrStaleFailureRevision, "CAS 0 行 ⇒ 判决被判陈旧")
	require.Equal(t, []int64{7}, inv.snapshot(), "CAS 0 行 ⇒ 失效调度器快照恰一次")
	require.Equal(t, 1, store.casCalls, "K 相等 ⇒ 判决确实走到 CAS（不是被 K 门短路）")
	require.Equal(t, int64(1), store.gotE[0], "CAS 收到的是**来源** E，不是现读的 2")
	require.Equal(t, 0, failer.calls, "CAS 被拒 ⇒ 内存不摘除")
	require.Nil(t, store.acct.FailedAt, "CAS 0 行 ⇒ 无写")
	require.Equal(t, int64(1), store.acct.LifecycleRevision, "CAS 0 行 ⇒ 配置代际不推进")

	// recover 之后的新判决（带当前 E=2）必须落库。
	require.NoError(t, HandleFailure(context.Background(), deps,
		CredentialFailure{AccountID: 7, SourceRevision: 1, SourceFailureEpoch: 2, Cause: errors.New("fatal")}),
		"当前 E 判决必须被接受")
	require.NotNil(t, store.acct.FailedAt, "当前 E 判决落库")
	require.Equal(t, 1, failer.calls, "CAS 成功之后才摘除内存")
	require.Len(t, inv.snapshot(), 1, "成功路径不得再失效快照")
}

// TestHandleFailureStaleWithoutInvalidator 未装配 Invalidator ⇒ 旧行为：判决仍被判
// 陈旧、错误照常上抛，只是没有收敛动作（不得 panic、不得改落库语义）。
func TestHandleFailureStaleWithoutInvalidator(t *testing.T) {
	store := &epochRetryStore{acct: newFencedFailureAccount(2, 1)}
	failer := &retryFakeFailer{}
	deps := FailureDeps{Store: store, Failer: failer, Latch: newRetryFakeLatch()}

	err := HandleFailure(context.Background(), deps, failEvent(7, 1, errors.New("fatal")))
	require.ErrorIs(t, err, ErrStaleFailureRevision, "nil Invalidator 仍是同一判决口径")
	require.Equal(t, 0, store.casCalls)
	require.Nil(t, store.acct.FailedAt)
	require.Zero(t, failer.calls)
}
