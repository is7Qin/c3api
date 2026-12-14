// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package billing

// org_fund_loader_test.go AX5：`RequestOrgFundReload` 必须**真**触发一次资金域
// 装载（fix-round1 的整支评审发现它是零调用者的死 API）。
//
// 判据是行为而不是调用计数：`RequestOrgFundReload` 只往单槽 channel 塞一个 token，
// 真正的写者是 OrgFundLoader 的循环——所以这里起真 loader（interval=1h，杜绝周期
// tick 干扰），用 loader 的装载次数 channel 证明 kick 之后确实又装了一次。
// 服务层「credit/debit 成功后调 kick」的接线由 service 包用例独立钉住。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
)

// countingFundLoader 计数版 BalanceLoader：只关心资金域两路（其它四路返回空）。
// loads 每完成一次 LoadOrgFunds 发一个 token（带缓冲，测试用 channel 屏障代替 sleep）；
// failErr 非 nil 时资金域两路都返回它（Stats 失败面断言）。
type countingFundLoader struct {
	mu      sync.Mutex
	funds   int
	failErr error
	loads   chan struct{}
}

func (l *countingFundLoader) setFail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failErr = err
}

func (l *countingFundLoader) LoadWallets(context.Context) (map[int64]Wallet, error) {
	return map[int64]Wallet{}, nil
}
func (l *countingFundLoader) LoadGroupMultipliers(context.Context) (map[int64]int, error) {
	return map[int64]int{}, nil
}
func (l *countingFundLoader) LoadAssignmentMultipliers(context.Context) (map[AssignmentKey]int, error) {
	return map[AssignmentKey]int{}, nil
}
func (l *countingFundLoader) LoadOrgPolicy(context.Context) (map[int64][]domain.OrgMembership, error) {
	return map[int64][]domain.OrgMembership{}, nil
}
func (l *countingFundLoader) LoadOrgGroupMultipliers(context.Context) ([]domain.OrgGroupGrant, error) {
	return nil, nil
}
func (l *countingFundLoader) LoadOrgFunds(context.Context) ([]domain.OrgFundMember, error) {
	l.mu.Lock()
	l.funds++
	fail := l.failErr
	l.mu.Unlock()
	l.loads <- struct{}{}
	if fail != nil {
		return nil, fail
	}
	return nil, nil
}
func (l *countingFundLoader) LoadOrgWallets(context.Context) (map[int64]int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failErr != nil {
		return nil, l.failErr
	}
	return map[int64]int64{}, nil
}

// awaitLoad watchdog 等待一次装载（屏障 = loader channel；超时只防死锁）。
func awaitLoad(t *testing.T, l *countingFundLoader, what string) {
	t.Helper()
	select {
	case <-l.loads:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "资金域装载未发生", what)
	}
}

// TestRequestOrgFundReloadKicksLoaderReload kick → 装载 worker 再装一次。
func TestRequestOrgFundReloadKicksLoaderReload(t *testing.T) {
	loader := &countingFundLoader{loads: make(chan struct{}, 8)}
	bal := NewBalances(loader, nil)
	l := NewOrgFundLoader(bal, time.Hour, nil)
	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, l.Start(ctx))

	// ① 启动首载（loop 体内立即执行一次，不等第一个 tick）。
	awaitLoad(t, loader, "启动首载")

	// ② kick 一次 ⇒ 必须再来一次装载（interval=1h，没有周期 tick 可冒充）。
	bal.RequestOrgFundReload()
	awaitLoad(t, loader, "RequestOrgFundReload 之后的一次装载")

	cancel()
	require.NoError(t, l.Close(context.Background()))

	loader.mu.Lock()
	defer loader.mu.Unlock()
	require.GreaterOrEqual(t, loader.funds, 2,
		"kick 必须真的驱动一次资金域装载（死 API 只会让计数停在首载）")
}

// TestOrgFundLoaderStats AX4：资金域 loader 的成功/失败/最后成功时间可观测。
// 修前只有一行 WARN——「充值了还是 402」时运营无法区分「装载一直失败」与
// 「装载成功但快照旧」。
func TestOrgFundLoaderStats(t *testing.T) {
	ctx := context.Background()
	loader := &countingFundLoader{loads: make(chan struct{}, 8)}
	l := NewOrgFundLoader(NewBalances(loader, nil), time.Hour, nil)

	require.Equal(t, OrgFundLoaderStats{}, l.Stats(), "未装载前计数全零")

	l.reload(ctx) // 成功一轮
	st := l.Stats()
	require.Equal(t, uint64(1), st.Attempts)
	require.Equal(t, uint64(1), st.Successes)
	require.Zero(t, st.ConsecutiveFailures)
	require.False(t, st.LastSuccess.IsZero(), "成功装载必须记录 LastSuccess")
	require.Empty(t, st.LastError)

	loader.setFail(errors.New("db down"))
	l.reload(ctx)
	l.reload(ctx)
	st = l.Stats()
	require.Equal(t, uint64(3), st.Attempts)
	require.Equal(t, uint64(1), st.Successes, "连续失败不增加成功计数")
	require.Equal(t, uint64(2), st.ConsecutiveFailures, "连续失败轮数必须累计")
	require.Contains(t, st.LastError, "db down", "LastError 必须携带最近一次失败原因")

	loader.setFail(nil)
	l.reload(ctx)
	st = l.Stats()
	require.Equal(t, uint64(4), st.Attempts)
	require.Equal(t, uint64(2), st.Successes)
	require.Zero(t, st.ConsecutiveFailures, "成功一轮必须清零连续失败")
	require.Contains(t, st.LastError, "db down", "成功后保留最后一次失败文本（事后排查用）")
}
