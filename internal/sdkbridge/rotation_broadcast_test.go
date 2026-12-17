// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// spec credential-rotation-propagation §N1/§N3/§N5、V3/V6：
//   - 轮转成功后必须走既有的组级广播链（`GetAccountGroups` → `PublishGroups`）；
//     空组静默、查询失败只 Warn、失败不回滚已落库的轮转；
//   - 回写被围栏拒（两枚陈旧哨兵）⇒ **不 panic、不判死、不广播**，只做本地失效采纳；
//   - 其余存储错误保持 fail-closed（panic 交给 SDK 的 pending/重试链）。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/storeerr"
)

// fakeGroupSource 组解析替身：记录被查询的账号，返回可注入的组集/错误。
//
// **ctx 语义与生产实现一致**（`repository.AccountRepo.GetAccountGroups` 把 ctx 交给
// PG）：ctx 已到期就返回 `ctx.Err()`，不再"假装查到了组"。V18 的慢回写用例正是靠
// 这一点区分"广播拿到了自己的预算"与"广播只拿到回写 ctx 的余量"。
type fakeGroupSource struct {
	mu         sync.Mutex
	gids       []int64
	err        error
	lookupCtx  context.Context
	accountIDs []int64
}

func (f *fakeGroupSource) GetAccountGroups(ctx context.Context, accountID int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookupCtx = ctx
	f.accountIDs = append(f.accountIDs, accountID)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]int64(nil), f.gids...), f.err
}

func (f *fakeGroupSource) snapshot() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.accountIDs...)
}

// fakeGroupPublisher 广播替身：记录每次发布的组集。
type fakeGroupPublisher struct {
	mu         sync.Mutex
	calls      [][]int64
	publishCtx context.Context
}

func (f *fakeGroupPublisher) PublishGroups(ctx context.Context, gids []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishCtx = ctx
	f.calls = append(f.calls, append([]int64(nil), gids...))
}

func (f *fakeGroupPublisher) snapshot() [][]int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]int64, len(f.calls))
	copy(out, f.calls)
	return out
}

// rotationRig 轮转回写的测试装配（替身 + 计数器）。
type rotationRig struct {
	codex     *Codex
	store     *fakeRotationStore
	groups    *fakeGroupSource
	publisher *fakeGroupPublisher
	failures  *recordingHandler
	invals    []int64
	logPath   string
	entry     *codexEntry
}

func newRotationRig(t *testing.T, storeErr error, groups []int64, groupErr error) *rotationRig {
	t.Helper()
	r := &rotationRig{
		store:     &fakeRotationStore{err: storeErr},
		groups:    &fakeGroupSource{gids: groups, err: groupErr},
		publisher: &fakeGroupPublisher{},
		failures:  &recordingHandler{},
	}
	log, logPath := newEpochTestLogger(t)
	r.logPath = logPath
	r.codex = NewCodex(r.failures.add, testEgressPool(nil), nil, RotationDeps{
		Store: r.store,
		InvalidateSnapshot: func(id int64) {
			require.Empty(t, r.groups.snapshot(), "local mark must precede remote lookup")
			r.invals = append(r.invals, id)
		},
		Log:         log,
		GroupSource: r.groups,
		Publisher:   r.publisher,
	})
	var err error
	r.entry, err = r.codex.entryFor(oauthCredWithRev(7, "at-old", "rt-old", 1))
	require.NoError(t, err)
	return r
}

// TestRotateWritebackPublishesGroups V3：成功回写 ⇒ 本地失效 + 组解析 + 广播，
// 且 CAS 用**旧** AT、材料槽 AT+RT 一起换代。
func TestRotateWritebackPublishesGroups(t *testing.T) {
	r := newRotationRig(t, nil, []int64{20}, nil)

	require.NotPanics(t, func() { r.codex.rotateWriteback(r.entry, "at-new", "rt-new") })

	calls := r.store.snapshot()
	require.Len(t, calls, 1, "每次轮转恰一次回写")
	require.Equal(t, int64(7), calls[0].accountID)
	require.Equal(t, int64(1), calls[0].sourceRevision, "围栏带来源身份代际 K")
	require.Equal(t, "at-old", calls[0].expectedAT,
		"CAS 谓词用**产生这次轮转的**旧 AT（不是新 AT）：写进去的新值不能当自己的期望值")
	require.Equal(t, "at-new", calls[0].at)
	require.Equal(t, "rt-new", calls[0].rt)
	require.Equal(t, []int64{7}, r.invals, "成功后标记本地快照待重载")

	require.Equal(t, []int64{7}, r.groups.snapshot(), "组解析恰一次")
	require.Equal(t, [][]int64{{20}}, r.publisher.snapshot(),
		"广播载荷 = 受影响组（走既有 Change{Groups} 链）")

	at, rt := r.entry.rotationTokens()
	require.Equal(t, "at-new", at, "成功回写必须更新轮转材料槽的 AT")
	require.Equal(t, "rt-new", rt, "RT 槽也一起换代（§N4 的已换代判定要它）")
	require.Empty(t, r.failures.snapshot(), "轮转成功不是账号级事件")
}

// TestRotateWritebackEmptyGroupsStaysSilent 空组（账号无组/不在本地快照）⇒
// 静默返回：不发布、不 Warn（`GetAccountGroups` 对不存在账号返回空集而非错误）。
func TestRotateWritebackEmptyGroupsStaysSilent(t *testing.T) {
	r := newRotationRig(t, nil, nil, nil)

	require.NotPanics(t, func() { r.codex.rotateWriteback(r.entry, "at-new", "rt-new") })

	require.Equal(t, []int64{7}, r.invals)
	require.Equal(t, []int64{7}, r.groups.snapshot(), "仍然查询了组（只是结果为空）")
	require.Empty(t, r.publisher.snapshot(), "空组不发布")
	require.Empty(t, droppedWarns(t, r.logPath), "空组不是错误，不得留丢弃 Warn")
}

// TestRotateWritebackGroupLookupFailureOnlyWarns 组查询失败只 Warn、不 panic、
// 不回滚已落库的轮转（令牌已经生效，广播只是收敛加速）。
func TestRotateWritebackGroupLookupFailureOnlyWarns(t *testing.T) {
	r := newRotationRig(t, nil, []int64{20}, errors.New("db down"))

	require.NotPanics(t, func() { r.codex.rotateWriteback(r.entry, "at-new", "rt-new") },
		"组查询失败不得把已落库的轮转升级成投递失败（那会让 SDK 重试到摘账号）")

	require.Equal(t, []int64{7}, r.invals, "本地失效仍然发生")
	require.Empty(t, r.publisher.snapshot(), "查询失败不发布")
	require.Contains(t, readEpochLog(t, r.logPath), "codex rotation group lookup failed",
		"组查询失败必须留可见痕迹")
	at, _ := r.entry.rotationTokens()
	require.Equal(t, "at-new", at, "已落库的轮转不回滚：材料槽照常更新")
}

// TestRotateWritebackWithoutGroupWiring 未装配广播面（GroupSource/Publisher 任一
// 为 nil）⇒ no-op，不 panic（旧装配/测试形态）。
func TestRotateWritebackWithoutGroupWiring(t *testing.T) {
	for name, deps := range map[string]RotationDeps{
		"both_nil":         {Store: &fakeRotationStore{}},
		"publisher_nil":    {Store: &fakeRotationStore{}, GroupSource: &fakeGroupSource{gids: []int64{20}}},
		"group_source_nil": {Store: &fakeRotationStore{}, Publisher: &fakeGroupPublisher{}},
	} {
		t.Run(name, func(t *testing.T) {
			var local []int64
			deps.InvalidateSnapshot = func(id int64) { local = append(local, id) }
			a := NewCodex(nil, testEgressPool(nil), nil, deps)
			e, err := a.entryFor(oauthCredWithRev(7, "at-old", "rt-old", 1))
			require.NoError(t, err)
			require.NotPanics(t, func() { a.rotateWriteback(e, "at-new", "rt-new") })
			require.Equal(t, []int64{7}, local)
			if deps.GroupSource != nil {
				require.Empty(t, deps.GroupSource.(*fakeGroupSource).snapshot())
			}
			if deps.Publisher != nil {
				require.Empty(t, deps.Publisher.(*fakeGroupPublisher).snapshot())
			}
		})
	}
}

// TestRotateWritebackStaleAdopts V6：两枚陈旧哨兵都**不 panic、不判死、不广播**，
// 只做本地失效（采纳 DB 真值），且**不得**改写轮转材料槽（本地材料仍是旧版，
// 由快照重载后重建条目来换代）。
func TestRotateWritebackStaleAdopts(t *testing.T) {
	cases := map[string]struct {
		err    error
		reason string
	}{
		"stale_credential":        {storeerr.ErrStaleCredential, "rotation_superseded_credential"},
		"stale_identity_revision": {storeerr.ErrStaleIdentityRevision, "rotation_superseded_identity"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRotationRig(t, tc.err, []int64{20}, nil)

			require.NotPanics(t, func() { r.codex.rotateWriteback(r.entry, "at-new", "rt-new") },
				"围栏拒绝是**陈旧事件**、不是投递失败：panic 会触发 SDK 重试链直到摘账号")

			require.Empty(t, r.failures.snapshot(), "陈旧轮转不得升级为账号级失效（账号仍然可用）")
			require.Empty(t, r.groups.snapshot(), "陈旧轮转不得查询远端组")
			require.Empty(t, r.publisher.snapshot(), "陈旧轮转不得广播（其他实例不该被叫去重载旧结论）")
			require.Equal(t, []int64{7}, r.invals, "唯一动作：本地失效快照（采纳 DB 真值）")

			at, rt := r.entry.rotationTokens()
			require.Equal(t, "at-old", at, "被拒的轮转不得改写材料槽 AT")
			require.Equal(t, "rt-old", rt, "被拒的轮转不得改写材料槽 RT")

			requireDroppedWarn(t, r.logPath, 7, 1, 1, tc.reason)
		})
	}
}

// TestRotateWritebackSlowWriteStillBroadcasts V18：**慢回写不得饿死广播**。
//
// 场景：CAS 花了整个回写预算（甚至略超）才成功返回。若广播共用回写的那份 ctx，它
// 拿到的是一个**已到期**的 ctx——组解析立刻失败（fake 与生产实现都尊重 ctx），广播
// 被静默吞掉，其他实例继续拿旧 AT 出网：正是生产 2026-12-17 403 长尾的收敛失败形状。
// 独立 1s 预算下，广播照常发生。
func TestRotateWritebackSlowWriteStillBroadcasts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRotationRig(t, nil, []int64{20}, nil)
		r.store.beforeWrite = func(ctx context.Context) {
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, 2*time.Second, time.Until(deadline))
			<-ctx.Done() // 虚拟时间到期，模拟此刻才收到写入成功的确认。
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
		}
		require.NotPanics(t, func() { r.codex.rotateWriteback(r.entry, "at-new", "rt-new") })
		require.Equal(t, [][]int64{{20}}, r.publisher.snapshot())
		require.Equal(t, []int64{7}, r.groups.snapshot(), "组解析恰一次")
		require.Equal(t, []int64{7}, r.invals, "本地失效照常发生")
		require.Empty(t, droppedWarns(t, r.logPath), "慢回写不是丢弃事件，不得留 Warn")
		deadline, ok := r.groups.lookupCtx.Deadline()
		require.True(t, ok)
		require.Equal(t, time.Second, time.Until(deadline))
		require.Same(t, r.groups.lookupCtx, r.publisher.publishCtx, "查询和发布共享一份独立预算")
	})
}

// TestRotateWritebackOtherStoreErrorStillPanics 非围栏错误保持 fail-closed：
// panic 交给 SDK 的 pending/重试链（连续失败达阈值 → CallbackDeliveryError fatal）。
func TestRotateWritebackOtherStoreErrorStillPanics(t *testing.T) {
	r := newRotationRig(t, errors.New("db down"), []int64{20}, nil)
	require.Panics(t, func() { r.codex.rotateWriteback(r.entry, "at-new", "rt-new") })
	require.Empty(t, r.publisher.snapshot(), "失败路径不广播")
}
