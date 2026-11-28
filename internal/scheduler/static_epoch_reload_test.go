// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

// static_epoch_reload_test.go 是 BLOCKER 的回归面（spec 2026-11-28 §4.7，评审 R2 §一）：
//
//	E 必须进 planKey，否则"只改 E"的重载会复用旧静态叶，快照的 E 停在旧值 ⇒
//	事件的 ExpectedFailureEpoch 也是旧值 ⇒ 该账号此后所有**真实**判死都会被它
//	自己那张过期快照判成 stale（该失效却没失效）。
//
// 这个 bug 的形态是"键判等 ⇒ 不重建叶 ⇒ 陈旧值继续被消费"，所以唯一可靠的判据
// 是**行为**：从数据源重载后，本进程产生的事件里带的是不是新值。断言 planKey
// 的字段集（static_key_test.go）只能证明"字段在"，证明不了"字段被读"。

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
)

// epochCapturingSink 实现 rule.HealthSink，把每次 FailAccount 收到的事件原样留存。
//
// 用它而不是 LatchSink + 真 Hub：本用例要断言的是**事件载荷**（E 的值），
// 存活性短路的细节只会把断言搅浑。两方法都必须实现（HealthSink 是双方法接口）。
type epochCapturingSink struct {
	mu     sync.Mutex
	events []rule.Event
}

func (s *epochCapturingSink) FailAccount(ev rule.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

// Throttle 让本类型满足 rule.HealthSink（双方法接口）。本用例只用 fail_account
// 动作，这条不该被触达——留一条断言式的记录，被调到时 last() 会先看到空事件。
func (s *epochCapturingSink) Throttle(ev rule.Event, _ domain.ThrottleAction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

// last 返回最后一条事件（无事件时 zero value + false）。
func (s *epochCapturingSink) last() (rule.Event, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.events) == 0 {
		return rule.Event{}, false
	}
	return s.events[len(s.events)-1], true
}

// TestSnapshotFailureEpochFollowsAnEpochOnlyReload 是 BLOCKER 的直接回归。
//
// 交错（全部确定性，无 sleep / 无轮询）：
//
//	t0 reload         数据源 E=1 → 建叶，快照 E=1
//	t1 数据源只把 E 改成 7（K、C、name、分组……**所有其它字段一律不动**）
//	t2 reload         旧实现：planKey 判等 ⇒ 复用 t0 的叶 ⇒ 快照 E 仍是 1
//	t3 MarkResult     事件携带快照的 E
//
// t3 的 ExpectedFailureEpoch 必须 == 7。若 E 不在键里，这里会读到 1——而 1 对应的
// 判决环境早已不存在，CAS 的 E guard 会把该账号之后每一次真实判死都拒掉。
//
// 反向也断言（K 未变）：本用例刻意**不动** K/C，所以"E 跟随"不可能是"整套重建"
// 带来的副作用——叶子必须是因为 E 这一维才失效的。
func TestSnapshotFailureEpochFollowsAnEpochOnlyReload(t *testing.T) {
	const acctID, groupID = 1, 10
	base := acc(acctID, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)
	base.FailureEpoch = 1
	loader := newPersistLoader(map[int64][]*domain.Account{groupID: {base}})

	// 规则表：一条 5xx → fail_account 规则，让 MarkResult 真的走到 sink。
	store := &fakeRuleStore{rules: map[int64]domain.Rule{
		1: {ID: 1, Name: "fail-5xx", Enabled: true, Priority: 1,
			When: domain.RuleWhen{Kind: new("5xx")},
			Then: domain.RuleThen{FailAccount: true}},
	}, next: 2}
	sink := &epochCapturingSink{}
	re := rule.New(rule.Config{}, store, nil, sink, nil)
	require.NoError(t, re.Reload(context.Background()))

	s := New(testCfg(), loader, re, nil, nil, nil, nil)
	require.NoError(t, s.reload(context.Background()))
	wireSources(s, nil, nil)

	// t0 → t1：在数据源里**只**改 E。K 与 C 保持原值，这样"叶子换了"只可能是
	// 因为 E 进了键。
	before := s.publisher.pending.byID[acctID].static.Load()
	require.Equal(t, int64(1), before.acc.FailureEpoch, "t0：快照 E 必须等于数据源的 1")
	require.Equal(t, int64(1), before.acc.IdentityRevision, "t0：K 基线")

	loader.mu.Lock()
	loader.byGroup[groupID][0].FailureEpoch = 7
	loader.mu.Unlock()

	// t2：只改 E 后的重载。
	require.NoError(t, s.reload(context.Background()))
	wireSources(s, nil, nil)

	after := s.publisher.pending.byID[acctID].static.Load()
	require.Equal(t, int64(7), after.acc.FailureEpoch,
		"只改 E 的重载必须让快照 E 跟随：E 不参与 planKey 时这里会停在旧值 1（静态叶复用）")
	require.Equal(t, int64(1), after.acc.IdentityRevision, "前提：K 未被改动（E 是唯一变量）")
	require.Equal(t, before.acc.LifecycleRevision, after.acc.LifecycleRevision, "前提：C 未被改动")

	// t3：本进程产生的事件必须带新 E。
	s.MarkResult(acctID, rule.Kind5xx, nil, 500, "boom", "m")
	s.FlushRules()

	ev, ok := sink.last()
	require.True(t, ok, "5xx 规则必须把事件投到 sink")
	require.Equal(t, int64(7), ev.ExpectedFailureEpoch,
		"事件必须携带**重载后**的 E（7）；若为 1 说明快照生产的是陈旧判决，该账号此后所有真实判死都会被自己判成 stale")
	require.Equal(t, int64(1), ev.ExpectedIdentityRevision, "K 未变：证明 E 是被独立消费的一维，不是跟着 K 走")
}
