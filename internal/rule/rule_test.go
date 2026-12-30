// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package rule

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/storeerr"
	"github.com/is7qin/c3api/pkg/logx"
)

// —— 内存 fake RuleStore（值语义副本，参照 internal/service/fakestore_test.go 风格） ——

type fakeRuleStore struct {
	mu    sync.Mutex
	rules map[int64]domain.Rule
	next  int64
}

func newFakeRuleStore() *fakeRuleStore {
	return &fakeRuleStore{rules: map[int64]domain.Rule{}, next: 1}
}

func (f *fakeRuleStore) ListRules(ctx context.Context, enabled *bool) ([]domain.Rule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]domain.Rule, 0, len(f.rules))
	for _, r := range f.rules {
		if enabled != nil && r.Enabled != *enabled {
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b domain.Rule) int { return a.Priority - b.Priority })
	return out, nil
}

func (f *fakeRuleStore) CreateRule(ctx context.Context, r domain.Rule) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r.ID = f.next
	f.next++
	f.rules[r.ID] = r
	return r.ID, nil
}

func (f *fakeRuleStore) UpdateRule(ctx context.Context, r domain.Rule) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rules[r.ID]; !ok {
		return fmt.Errorf("%w: id=%d missing", storeerr.ErrNotFound, r.ID)
	}
	f.rules[r.ID] = r
	return nil
}

func (f *fakeRuleStore) DeleteRule(ctx context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rules[id]; !ok {
		return fmt.Errorf("%w: id=%d missing", storeerr.ErrNotFound, id)
	}
	delete(f.rules, id)
	return nil
}

func (f *fakeRuleStore) DeleteRulesBatch(ctx context.Context, ids []int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		if _, ok := f.rules[id]; !ok {
			return fmt.Errorf("%w: id=%d missing", storeerr.ErrNotFound, id)
		}
	}
	for _, id := range ids {
		delete(f.rules, id)
	}
	return nil
}

func (f *fakeRuleStore) CountRules(ctx context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return int64(len(f.rules)), nil
}

// openThrottle 测试用 typed throttle 动作（account/open/1s）。
func openThrottle() *domain.ThrottleAction {
	return openThrottleMs(1000)
}

func openThrottleMs(ms int64) *domain.ThrottleAction {
	d := ms
	return &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeOpen, DurationMs: &d}
}

// —— 测试基座 ——

var testBase = time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)

func at(sec int) time.Time { return testBase.Add(time.Duration(sec) * time.Second) }

func evAt(kind Kind, sec int) Event {
	return Event{AccountID: 1, Kind: kind, OccurredAt: at(sec)}
}

func newTestEngine(t *testing.T, rules ...domain.Rule) (*RuleEngine, *fakeRuleStore) {
	t.Helper()
	return newTestEngineWithSink(t, nil, nil, rules...)
}

// newTestEngineWithSink 同 newTestEngine，sink/persist 经构造一次性注入
// （无 Set* 回填——构造后不可变）。
func newTestEngineWithSink(t *testing.T, sink HealthSink, persist PersistFunc, rules ...domain.Rule) (*RuleEngine, *fakeRuleStore) {
	t.Helper()
	st := newFakeRuleStore()
	for _, r := range rules {
		_, err := st.CreateRule(context.Background(), r)
		require.NoError(t, err)
	}
	e := New(Config{}, st, nil, sink, persist)
	require.NoError(t, e.Reload(context.Background()))
	return e, st
}

// —— 校验 ——

func TestValidateWhen(t *testing.T) {
	intPtr := func(v int) *int { return &v }
	f64Ptr := func(v float64) *float64 { return &v }
	strPtr := func(s string) *string { return &s }
	cases := []struct {
		name string
		w    domain.RuleWhen
		ok   bool
	}{
		{"empty when matches everything", domain.RuleWhen{}, true},
		{"kind 429", domain.RuleWhen{Kind: strPtr("429")}, true},
		{"kind 4xx", domain.RuleWhen{Kind: strPtr("4xx")}, true},
		{"kind 5xx", domain.RuleWhen{Kind: strPtr("5xx")}, true},
		{"kind network", domain.RuleWhen{Kind: strPtr("network")}, true},
		{"kind error rejected", domain.RuleWhen{Kind: strPtr("error")}, false},
		{"bad kind", domain.RuleWhen{Kind: strPtr("banana")}, false},
		{"kind ok with error_message_contains dead", domain.RuleWhen{Kind: strPtr("ok"), ErrorMessageContains: strPtr("boom")}, false},
		{"kind ok observer count_429", domain.RuleWhen{Kind: strPtr("ok"), Count429GE: intPtr(3)}, true},
		{"window zero", domain.RuleWhen{WindowSeconds: intPtr(0)}, false},
		{"negative count", domain.RuleWhen{Count429GE: intPtr(-1)}, false},
		{"negative count total", domain.RuleWhen{CountTotalGE: intPtr(-2)}, false},
		{"ratio over 1", domain.RuleWhen{Ratio429GE: f64Ptr(1.5), CountTotalGE: intPtr(4)}, false},
		{"ratio without total", domain.RuleWhen{Ratio429GE: f64Ptr(0.5)}, false},
		{"ratio error without total", domain.RuleWhen{RatioFailureGE: f64Ptr(0.5)}, false},
		{"ratio with total", domain.RuleWhen{Ratio429GE: f64Ptr(0.5), CountTotalGE: intPtr(4)}, true},
		{"full valid", domain.RuleWhen{
			Kind: strPtr("5xx"), CountFailureGE: intPtr(2), WindowSeconds: intPtr(30),
		}, true},
		{"model empty rejected", domain.RuleWhen{Model: strPtr("")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWhen(tc.w)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestValidateThen(t *testing.T) {
	cases := []struct {
		name string
		t    domain.RuleThen
		ok   bool
	}{
		{"no action pure-passthrough", domain.RuleThen{}, true},
		{"custom_message only", domain.RuleThen{CustomMessage: new("rate limited")}, true},
		{"response_code only 502", domain.RuleThen{ResponseCode: new(502)}, true},
		{"response_code 400 ok", domain.RuleThen{ResponseCode: new(400)}, true},
		{"response_code 599 ok", domain.RuleThen{ResponseCode: new(599)}, true},
		{"response_code 200 rejected", domain.RuleThen{ResponseCode: new(200)}, false},
		{"response_code 399 rejected", domain.RuleThen{ResponseCode: new(399)}, false},
		{"response_code 600 rejected", domain.RuleThen{ResponseCode: new(600)}, false},
		{"response_code -1 rejected", domain.RuleThen{ResponseCode: new(-1)}, false},
		{"custom_message empty rejected", domain.RuleThen{CustomMessage: new("")}, false},
		{"typed throttle open valid", domain.RuleThen{Throttle: openThrottle()}, true},
		{"typed throttle + shaping valid", domain.RuleThen{Throttle: openThrottle(), ResponseCode: new(502)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateThen(tc.t)
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

// intPtr 由 engine.go 提供（同包）。
//
//go:fix inline
func f64Ptr(v float64) *float64 { return new(v) }

//go:fix inline
func i64Ptr(v int64) *int64 { return new(v) }

// —— 窗口 ——

func TestWindowAdvanceAndMerge(t *testing.T) {
	var wm windowMap
	wm.reset(60*time.Second, true)                                // 10s × 6 完整桶 + 1 当前桶
	wm.Add(evAt(Kind5xx, 0))                                      // 桶 [0,10)
	wm.Add(evAt(Kind5xx, 5))                                      // 桶 [0,10)
	wm.Add(evAt(Kind5xx, 15))                                     // 桶 [10,20)，推进环
	wm.Add(Event{AccountID: 2, Kind: Kind429, OccurredAt: at(2)}) // 桶 [0,10)

	// 跨窗合并：20s 窗口含 [0,20) 两桶
	require.Equal(t, windowSnapshot{failure: 3}, wm.Snapshot(1, 20, at(15)))
	// 请求秒数 < 桶内偏移 → 只统计当前桶（t=0/5 在 [0,10)，不在 5s 窗口）
	require.Equal(t, windowSnapshot{failure: 1}, wm.Snapshot(1, 5, at(15)))
	// 请求秒数超覆盖 → 钳制全环
	require.Equal(t, windowSnapshot{failure: 3}, wm.Snapshot(1, 600, at(15)))
	// 账号隔离
	require.Equal(t, windowSnapshot{t429: 1}, wm.Snapshot(2, 60, at(15)))

	// 推进到 25s：三事件仍全在 60s 窗口内
	require.Equal(t, windowSnapshot{failure: 3}, wm.Snapshot(1, 60, at(25)))

	// 推进到 70s：t=0/5（65s/70s 前）滑出 60s 窗口，t=15（55s 前）仍在
	require.Equal(t, windowSnapshot{failure: 1}, wm.Snapshot(1, 60, at(70)))

	// 推进到 81s：t=15（66s 前）滑出
	require.Equal(t, windowSnapshot{}, wm.Snapshot(1, 60, at(81)))
}

// TestWindowDecay 固定粒度近似边界：窗口 [6,36] 不含 [0,5) 桶的早期事件；
// 桶内偏移 < 窗口秒数时，部分重叠桶全计（近似误差 ≤ 一个粒度）。
func TestWindowDecay(t *testing.T) {
	var wm windowMap
	wm.reset(30*time.Second, true) // 5s × 6 完整桶 + 1 当前桶
	wm.Add(evAt(Kind5xx, 0))
	wm.Add(evAt(Kind5xx, 1))
	wm.Add(evAt(Kind5xx, 2))
	wm.Add(evAt(Kind5xx, 31))

	// 窗口 [1,31]：桶 [0,5) 与窗口部分重叠 → 全计（近似），t=0/1/2 仍未衰减
	require.Equal(t, windowSnapshot{failure: 4}, wm.Snapshot(1, 30, at(31)))
	// 窗口 [6,36]：桶 [0,5) 完全滑出 → 只剩 t=31
	require.Equal(t, windowSnapshot{failure: 1}, wm.Snapshot(1, 30, at(36)))
}

func TestWindowTrackOK(t *testing.T) {
	var wm windowMap
	wm.reset(60*time.Second, true) // needsOK=true：维护 ok 计数
	wm.Add(evAt(KindOK, 0))
	wm.Add(evAt(Kind429, 1))
	require.Equal(t, windowSnapshot{ok: 1, t429: 1}, wm.Snapshot(1, 60, at(2)))

	wm.reset(60*time.Second, false) // needsOK=false：ok 不计数
	wm.Add(evAt(KindOK, 0))
	wm.Add(evAt(Kind429, 1))
	require.Equal(t, windowSnapshot{t429: 1}, wm.Snapshot(1, 60, at(2)))
}

func TestWindowCleanup(t *testing.T) {
	var wm windowMap
	wm.reset(60*time.Second, true) // retention = 2 × 70s = 140s
	wm.Add(evAt(Kind5xx, 0))       // aid1 @0
	wm.Add(Event{AccountID: 2, Kind: Kind5xx, OccurredAt: at(100)})

	wm.cleanup(at(141)) // cutoff = 1s：aid1 过期、aid2 新鲜（时间序扫描即停）
	require.Len(t, wm.lastSeen, 1)
	require.Equal(t, windowSnapshot{}, wm.Snapshot(1, 60, at(141)))
	require.Equal(t, windowSnapshot{failure: 1}, wm.Snapshot(2, 60, at(141)))
}

// —— 评估 ——

func TestMatch(t *testing.T) {
	okEv := func(kind Kind) Event { return Event{AccountID: 1, TemplateID: 2, Model: "m1", Kind: kind} }
	gid := new(int64(7))
	http500 := 500
	http429 := 429
	cases := []struct {
		name string
		w    domain.RuleWhen
		ev   Event
		wc   windowSnapshot
		want bool
	}{
		{"empty when matches everything", domain.RuleWhen{}, okEv(KindOK), windowSnapshot{}, true},
		{"kind match", domain.RuleWhen{Kind: new("5xx")}, okEv(Kind5xx), windowSnapshot{}, true},
		{"kind mismatch", domain.RuleWhen{Kind: new("5xx")}, okEv(KindOK), windowSnapshot{}, false},
		{"http status nil event", domain.RuleWhen{HTTPStatus: &http500}, okEv(Kind5xx), windowSnapshot{}, false},
		{"http status equal", domain.RuleWhen{HTTPStatus: &http429}, Event{HTTPStatus: &http429}, windowSnapshot{}, true},
		{"message contains", domain.RuleWhen{ErrorMessageContains: new("rate limit")},
			Event{ErrorMessage: "upstream 429 rate limited"}, windowSnapshot{}, true},
		{"message not contains", domain.RuleWhen{ErrorMessageContains: new("timeout")},
			Event{ErrorMessage: "upstream 429 rate limited"}, windowSnapshot{}, false},
		{"account id", domain.RuleWhen{AccountID: new(int64(1))}, okEv(KindOK), windowSnapshot{}, true},
		{"account id mismatch", domain.RuleWhen{AccountID: new(int64(9))}, okEv(KindOK), windowSnapshot{}, false},
		{"template id", domain.RuleWhen{TemplateID: new(int64(2))}, okEv(KindOK), windowSnapshot{}, true},
		{"model", domain.RuleWhen{Model: new("m1")}, okEv(KindOK), windowSnapshot{}, true},
		{"model mismatch", domain.RuleWhen{Model: new("m2")}, okEv(KindOK), windowSnapshot{}, false},
		{"group id ev nil", domain.RuleWhen{GroupID: gid}, okEv(KindOK), windowSnapshot{}, false},
		{"count 429 below", domain.RuleWhen{Count429GE: new(2)}, okEv(Kind429), windowSnapshot{t429: 1}, false},
		{"count 429 ok", domain.RuleWhen{Count429GE: new(2)}, okEv(Kind429), windowSnapshot{t429: 2}, true},
		{"count failure ok", domain.RuleWhen{CountFailureGE: new(2)}, okEv(Kind5xx), windowSnapshot{failure: 3}, true},
		{"count ok below", domain.RuleWhen{CountOKGE: new(2)}, okEv(KindOK), windowSnapshot{ok: 1}, false},
		{"count total below", domain.RuleWhen{CountTotalGE: new(4)}, okEv(KindOK), windowSnapshot{ok: 2, failure: 1}, false},
		{"ratio below threshold", domain.RuleWhen{Ratio429GE: new(0.5), CountTotalGE: new(4)},
			okEv(Kind429), windowSnapshot{t429: 1, ok: 3}, false},
		{"ratio at threshold", domain.RuleWhen{Ratio429GE: new(0.5), CountTotalGE: new(4)},
			okEv(Kind429), windowSnapshot{t429: 2, ok: 2}, true},
		{"ratio total below floor", domain.RuleWhen{Ratio429GE: new(0.5), CountTotalGE: new(4)},
			okEv(Kind429), windowSnapshot{t429: 1, ok: 1}, false},
		{"ratio failure ok", domain.RuleWhen{RatioFailureGE: new(0.75), CountTotalGE: new(4)},
			okEv(Kind5xx), windowSnapshot{failure: 3, ok: 1}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, Match(tc.w, tc.ev, tc.wc))
		})
	}
}

// —— 引擎 ——

func TestReloadNeedsOKEvents(t *testing.T) {
	cases := []struct {
		name  string
		when  domain.RuleWhen
		needs bool
	}{
		{"kind nil", domain.RuleWhen{}, true},
		{"kind ok", domain.RuleWhen{Kind: new("ok")}, true},
		{"kind 5xx", domain.RuleWhen{Kind: new("5xx")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := newTestEngine(t, domain.Rule{
				Name: "r", Enabled: true, Priority: 10,
				When: tc.when, Then: domain.RuleThen{},
			})
			require.Equal(t, tc.needs, e.NeedsOKEvents())
		})
	}
}

func TestSeedRules(t *testing.T) {
	st := newFakeRuleStore()
	e := New(Config{}, st, nil, nil, nil)
	require.NoError(t, e.Reload(context.Background()))

	// 种子 7 条（fresh setup 哲学，指针即意图）：429/throttle(retry_after,use_reset)+文不透、
	// 4xx+400 全透、5xx+overload 全透（不要求状态码）、network+overload 归一不罚、
	// timeout/throttle(open,10m)+502/generic、5xx/throttle(open,10m)+502/generic、
	// network/throttle(open,5s)+502/generic，priority 10/15/16/17/18/20/25。
	// 恢复无种子规则——RuntimeHealth 探针是唯一恢复路径。
	require.Equal(t, int64(7), mustCountAny(t, st))
	require.False(t, e.NeedsOKEvents()) // 无 kind=ok 种子（成功事件不驱动状态机）

	rules, err := st.ListRules(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, rules, 7)
	require.Equal(t, []int{10, 15, 16, 17, 18, 20, 25}, []int{
		rules[0].Priority, rules[1].Priority, rules[2].Priority, rules[3].Priority,
		rules[4].Priority, rules[5].Priority, rules[6].Priority,
	})
	require.Equal(t, "429", *rules[0].When.Kind)
	require.NotNil(t, rules[0].Then.Throttle)
	require.Equal(t, domain.ThrottleScopeAccount, rules[0].Then.Throttle.Scope)
	require.Equal(t, domain.ThrottleModeRetryAfter, rules[0].Then.Throttle.Mode)
	require.True(t, rules[0].Then.Throttle.UseReset)
	require.Nil(t, rules[0].Then.ResponseCode, "seed-429 码透传 nil")
	require.NotNil(t, rules[0].Then.CustomMessage)
	require.Equal(t, "rate limited", *rules[0].Then.CustomMessage, "seed-429 文不透 rate limited")
	require.Equal(t, "4xx", *rules[1].When.Kind)
	require.Equal(t, 400, *rules[1].When.HTTPStatus)
	require.Nil(t, rules[1].Then.ResponseCode, "seed-4xx-400 码透传 nil")
	require.Nil(t, rules[1].Then.CustomMessage, "seed-4xx-400 文透传 nil（全透，种子特例）")
	require.Nil(t, rules[1].Then.Throttle)
	require.False(t, rules[1].Then.FailAccount)
	require.Equal(t, "5xx", *rules[2].When.Kind)
	require.Nil(t, rules[2].When.HTTPStatus, "过载种子不要求状态码：已提交的流内失败恒无状态码")
	require.Equal(t, "overload", *rules[2].When.ErrorMessageContains)
	require.Nil(t, rules[2].Then.ResponseCode, "seed-5xx-503-overload 码透传 nil")
	require.Nil(t, rules[2].Then.CustomMessage, "seed-5xx-503-overload 文透传 nil（overload 全透）")
	require.Nil(t, rules[2].Then.Throttle)
	require.Equal(t, "network", *rules[3].When.Kind, "seed-network-overload（p17）")
	require.NotNil(t, rules[3].When.ErrorMessageContains)
	require.Equal(t, "overload", *rules[3].When.ErrorMessageContains, "network 侧 overload 匹配词（小写敏感）")
	require.Nil(t, rules[3].When.HTTPStatus, "seed-network-overload 不带状态码条件")
	require.Nil(t, rules[3].Then.Throttle, "network+overload 不惩罚（无 throttle）")
	require.False(t, rules[3].Then.FailAccount, "network+overload 不惩罚（无 fail_account）")
	require.NotNil(t, rules[3].Then.ResponseCode)
	require.Equal(t, 502, *rules[3].Then.ResponseCode, "network+overload 归一 502（客户端面不变）")
	require.Equal(t, "Upstream request failed", *rules[3].Then.CustomMessage, "network+overload 归一文案（客户端面不变）")
	require.Equal(t, "timeout", *rules[4].When.Kind, "seed-timeout（p18）")
	require.Nil(t, rules[4].When.HTTPStatus, "seed-timeout 不带状态码条件（已提交流恒 0）")
	require.NotNil(t, rules[4].Then.Throttle)
	require.Equal(t, domain.ThrottleModeOpen, rules[4].Then.Throttle.Mode)
	require.Equal(t, int64(10*60*1000), *rules[4].Then.Throttle.DurationMs, "seed-timeout open 10m")
	require.NotNil(t, rules[4].Then.ResponseCode)
	require.Equal(t, 502, *rules[4].Then.ResponseCode)
	require.Equal(t, "Upstream request failed", *rules[4].Then.CustomMessage)
	require.Equal(t, "5xx", *rules[5].When.Kind)
	require.NotNil(t, rules[5].Then.Throttle)
	require.Equal(t, domain.ThrottleModeOpen, rules[5].Then.Throttle.Mode)
	require.Equal(t, int64(10*60*1000), *rules[5].Then.Throttle.DurationMs, "seed-5xx open 10m")
	require.NotNil(t, rules[5].Then.ResponseCode)
	require.Equal(t, 502, *rules[5].Then.ResponseCode)
	require.Equal(t, "Upstream request failed", *rules[5].Then.CustomMessage)
	require.Equal(t, "network", *rules[6].When.Kind)
	require.NotNil(t, rules[6].Then.Throttle)
	require.Equal(t, domain.ThrottleModeOpen, rules[6].Then.Throttle.Mode)
	require.Equal(t, int64(5000), *rules[6].Then.Throttle.DurationMs, "seed-network open 5s（连接级独立，不吃 10m）")
	require.NotNil(t, rules[6].Then.ResponseCode)
	require.Equal(t, 502, *rules[6].Then.ResponseCode)
	require.Equal(t, "Upstream request failed", *rules[6].Then.CustomMessage)

	// 非空表不重复写种子
	require.NoError(t, e.Reload(context.Background()))
	require.Equal(t, int64(7), mustCountAny(t, st))
}

func TestCapacitySeed429(t *testing.T) {
	ctx := t.Context()
	e, st := newTestEngine(t)
	ev := Event{AccountID: 1, Kind: Kind429, HTTPStatus: new(429), Model: "m"}
	seed := domain.Rule{
		Name: "seed-429", Enabled: true, Priority: 10, CreatedAt: at(0), UpdatedAt: at(1),
		When: domain.RuleWhen{Kind: new("429")},
		Then: domain.RuleThen{
			Throttle:      &domain.ThrottleAction{Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeRetryAfter, UseReset: true},
			CustomMessage: new("rate limited"),
		},
	}
	check := func(t *testing.T, want domain.RuleThen, wantPunish, wantDefault bool) {
		t.Helper()
		then, punish, default429 := e.ClassifyWithDefault429(ev)
		require.Equal(t, want, then)
		require.Equal(t, wantPunish, punish)
		require.Equal(t, wantDefault, default429)
		then, punish = e.Classify(ev)
		require.Equal(t, want, then)
		require.Equal(t, wantPunish, punish)
	}
	t.Run("seeded", func(t *testing.T) { check(t, seed.Then, true, true) })

	// Recreate the rule with new pointers, ID and timestamps.
	rows, err := st.ListRules(ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	require.NoError(t, st.DeleteRule(ctx, rows[0].ID))
	seed.ID, err = st.CreateRule(ctx, seed)
	require.NoError(t, err)
	require.NoError(t, e.Reload(ctx))
	t.Run("recreated", func(t *testing.T) { check(t, seed.Then, true, true) })

	for _, tc := range []struct {
		name   string
		edit   func(*domain.Rule)
		punish bool
	}{
		{"renamed", func(r *domain.Rule) { r.Name = "custom" }, true},
		{"priority", func(r *domain.Rule) { r.Priority++ }, true},
		{"any kind", func(r *domain.Rule) { r.When.Kind = nil }, true},
		{"scoped", func(r *domain.Rule) { r.When.AccountID = new(int64(1)) }, true},
		{"model set", func(r *domain.Rule) { r.When.ModelIn = []string{"m"} }, true},
		{"window", func(r *domain.Rule) { r.When.Count429GE = new(3) }, true},
		{"response code", func(r *domain.Rule) { r.Then.ResponseCode = new(429) }, true},
		{"message", func(r *domain.Rule) { r.Then.CustomMessage = new("busy") }, true},
		{"duration", func(r *domain.Rule) { r.Then.Throttle.DurationMs = new(int64(30000)) }, true},
		{"throttle", func(r *domain.Rule) { r.Then.Throttle = openThrottle() }, true},
		{"fail", func(r *domain.Rule) { r.Then = domain.RuleThen{FailAccount: true} }, true},
		{"pass", func(r *domain.Rule) { r.Then = domain.RuleThen{} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := seed
			r.Then.Throttle = new(*seed.Then.Throttle)
			tc.edit(&r)
			require.NoError(t, st.UpdateRule(ctx, r))
			require.NoError(t, e.Reload(ctx))
			check(t, r.Then, tc.punish, false)
		})
	}

	t.Run("deleted", func(t *testing.T) {
		// Unlike the database, the in-memory store can hand Reload a deleted row.
		r := seed
		r.DeletedAt = new(at(2))
		require.NoError(t, st.UpdateRule(ctx, r))
		require.NoError(t, e.Reload(ctx))
		_, _, default429 := e.ClassifyWithDefault429(ev)
		require.False(t, default429)
	})

	t.Run("first match across reloads", func(t *testing.T) {
		require.NoError(t, st.UpdateRule(ctx, seed))
		first := domain.Rule{
			Name: "first", Enabled: true, Priority: 5,
			When: domain.RuleWhen{Kind: new("429"), Count429GE: new(3)},
			Then: domain.RuleThen{FailAccount: true},
		}
		first.ID, err = st.CreateRule(ctx, first)
		require.NoError(t, err)
		require.NoError(t, e.Reload(ctx))
		check(t, first.Then, true, false)
		first.Enabled = false
		require.NoError(t, st.UpdateRule(ctx, first))
		check(t, first.Then, true, false) // only a reload replaces the snapshot
		require.NoError(t, e.Reload(ctx))
		check(t, seed.Then, true, true)
		seed.Enabled = false
		require.NoError(t, st.UpdateRule(ctx, seed))
		require.NoError(t, e.Reload(ctx))
		check(t, domain.RuleThen{ResponseCode: new(502), CustomMessage: new("upstream rejected request")}, false, false)
	})
}

// mustCountAny 表内规则数（接受唯一约束包装 store；种子幂等测试用）。
// 形参收窄到本包的 ruleStore：本包测试不再需要 import 存储实现层。
func mustCountAny(t *testing.T, st ruleStore) int64 {
	t.Helper()
	n, err := st.CountRules(context.Background())
	require.NoError(t, err)
	return n
}

func TestPriorityHitOrder(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil,
		domain.Rule{Name: "low", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("5xx")},
			Then: domain.RuleThen{Throttle: openThrottleMs(5000)}},
		domain.Rule{Name: "high", Enabled: true, Priority: 20,
			When: domain.RuleWhen{Kind: new("5xx")},
			Then: domain.RuleThen{Throttle: openThrottleMs(30000)}},
	)

	// 两规则都命中：priority 低者首中，只执行一次
	e.HandleEvent(context.Background(), evAt(Kind5xx, 0))
	require.Equal(t, 1, sink.countThrottle())
	require.Equal(t, int64(5000), *sink.lastThrottle().DurationMs)

	// ok 事件两规则都不命中
	e.HandleEvent(context.Background(), evAt(KindOK, 1))
	require.Equal(t, 1, sink.countThrottle())
}

func TestDisabledRuleNotLoaded(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil, domain.Rule{
		Name: "off", Enabled: false, Priority: 10,
		When: domain.RuleWhen{Kind: new("5xx")},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})
	require.False(t, e.NeedsOKEvents())
	e.HandleEvent(context.Background(), evAt(Kind5xx, 0))
	require.Equal(t, 0, sink.countThrottle())
}

// TestHitKeepsCountsThenDecays 命中不清零窗口计数：阈值 2 连续命中两次；
// 滑动衰减后（[0,5) 桶整体滑出 30s 窗口）阈值重新可达。
func TestHitKeepsCountsThenDecays(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil, domain.Rule{
		Name: "escalate", Enabled: true, Priority: 10,
		When: domain.RuleWhen{Kind: new("5xx"), CountFailureGE: new(2), WindowSeconds: new(30)},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})

	e.HandleEvent(context.Background(), evAt(Kind5xx, 0)) // err=1，未命中
	require.Equal(t, 0, sink.countThrottle())
	e.HandleEvent(context.Background(), evAt(Kind5xx, 1)) // err=2，命中
	require.Equal(t, 1, sink.countThrottle())
	e.HandleEvent(context.Background(), evAt(Kind5xx, 2)) // err=3（不清零），再命中
	require.Equal(t, 2, sink.countThrottle())

	e.HandleEvent(context.Background(), evAt(Kind5xx, 36)) // 窗口 [6,36]：仅 +36，err=1 未命中
	require.Equal(t, 2, sink.countThrottle())
}

func TestRatioMatchWithTotalFloor(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil, domain.Rule{
		Name: "hot-account", Enabled: true, Priority: 10,
		When: domain.RuleWhen{
			Kind: nil, Ratio429GE: new(0.5), CountTotalGE: new(4), WindowSeconds: new(30),
		},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})

	// 429×2 + ok×2 → total=4、ratio=0.5 → 命中（needsOK：kind=nil → ok 计数维护）
	e.HandleEvent(context.Background(), evAt(Kind429, 0))
	e.HandleEvent(context.Background(), evAt(Kind429, 1))
	e.HandleEvent(context.Background(), evAt(KindOK, 2))
	e.HandleEvent(context.Background(), evAt(KindOK, 3))
	require.Equal(t, 1, sink.countThrottle())

	// 样本不足：total=2 < 4 → 比例不参与
	sink2 := newFakeSink(10)
	e2, _ := newTestEngineWithSink(t, sink2, nil, domain.Rule{
		Name: "hot2", Enabled: true, Priority: 10,
		When: domain.RuleWhen{Ratio429GE: new(0.5), CountTotalGE: new(4), WindowSeconds: new(30)},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})
	e2.HandleEvent(context.Background(), evAt(Kind429, 0))
	e2.HandleEvent(context.Background(), evAt(Kind429, 1))
	require.Equal(t, 0, sink2.countThrottle())
}

// —— worker ——

func TestName(t *testing.T) {
	e := New(Config{}, newFakeRuleStore(), nil, nil, nil)
	require.Equal(t, "rule-engine", e.Name())
}

func TestEnqueueFullDrops(t *testing.T) {
	e := New(Config{EventQueueSize: 1}, newFakeRuleStore(), nil, nil, nil)
	e.Enqueue(evAt(Kind5xx, 0)) // 占满
	require.Equal(t, uint64(0), e.dropped.Load())
	e.Enqueue(evAt(Kind5xx, 1)) // 满 → 丢弃
	e.Enqueue(evAt(Kind5xx, 2))
	require.Equal(t, uint64(2), e.dropped.Load())
	require.Len(t, e.ch, 1)
}

func TestStartTwice(t *testing.T) {
	e := New(Config{}, newFakeRuleStore(), nil, nil, nil)
	require.NoError(t, e.Start(context.Background()))
	require.Error(t, e.Start(context.Background()))
}

func TestCloseDrainsQueue(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil, domain.Rule{
		Name: "fail", Enabled: true, Priority: 10,
		When: domain.RuleWhen{Kind: new("5xx")},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})
	// 未 Start：Close 直接排空
	e.Enqueue(evAt(Kind5xx, 5))
	require.NoError(t, e.Close(context.Background()))
	require.Equal(t, 1, sink.countThrottle())

	// Close 幂等
	require.NoError(t, e.Close(context.Background()))
}

func TestStartConsumesThenCloseDrains(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil, domain.Rule{
		Name: "fail", Enabled: true, Priority: 10,
		When: domain.RuleWhen{Kind: new("5xx")},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, e.Start(ctx))
	e.Enqueue(evAt(Kind5xx, 0))
	waitSignals(t, sink.ch, 1)

	// 取消后：loop 退出，Close 排空剩余
	cancel()
	e.Enqueue(evAt(Kind5xx, 1))
	closeCtx, closeCancel := context.WithTimeout(context.Background(), time.Second)
	defer closeCancel()
	require.NoError(t, e.Close(closeCtx))
	require.Equal(t, 2, sink.countThrottle())
}

// uniqueRuleStore 在 fakeRuleStore 之上施加 name/priority 唯一约束（模拟真实
// repo 的 ent 唯一索引——种子幂等测试的冲突源，设计文档 R2）。
type uniqueRuleStore struct {
	*fakeRuleStore
}

func (u *uniqueRuleStore) CreateRule(ctx context.Context, r domain.Rule) (int64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, existing := range u.rules {
		if existing.Name == r.Name || existing.Priority == r.Priority {
			return 0, fmt.Errorf("%w: priority=%d or name=%q", storeerr.ErrConflict, r.Priority, r.Name)
		}
	}
	r.ID = u.next
	u.next++
	u.rules[r.ID] = r
	return r.ID, nil
}

// TestSeedRulesIdempotentConcurrent 多实例启动种子竞态（设计文档 R2 / 必改 10）：
// 两引擎并发 Reload 空表 → 一方唯一约束冲突被容忍（跳过继续），双双成功，
// 最终种子并集恰 7 条。
func TestSeedRulesIdempotentConcurrent(t *testing.T) {
	st := &uniqueRuleStore{newFakeRuleStore()}
	e1 := New(Config{}, st, nil, nil, nil)
	e2 := New(Config{}, st, nil, nil, nil)
	var wg sync.WaitGroup
	var err1, err2 error
	wg.Add(2)
	go func() { defer wg.Done(); err1 = e1.Reload(context.Background()) }()
	go func() { defer wg.Done(); err2 = e2.Reload(context.Background()) }()
	wg.Wait()
	require.NoError(t, err1)
	require.NoError(t, err2, "冲突方不得失败（唯一约束 → 跳过继续，并集收敛）")
	require.Equal(t, int64(7), mustCountAny(t, st), "种子并集恰 7 条（不双写）")
}

// TestSeedRulesIdempotentRepeat 已种子表重复 Reload 不重写（幂等回归）。
func TestSeedRulesIdempotentRepeat(t *testing.T) {
	st := &uniqueRuleStore{newFakeRuleStore()}
	e := New(Config{}, st, nil, nil, nil)
	require.NoError(t, e.Reload(context.Background()))
	require.Equal(t, int64(7), mustCountAny(t, st))
	require.NoError(t, e.Reload(context.Background()))
	require.Equal(t, int64(7), mustCountAny(t, st), "重复 Reload 不重写种子")
}

// TestReloadRulesAdapter ReloadRules 与 Reload 同实现（invalidate.RulesReloader
// 适配）：空表可种子、非空表加载。
func TestReloadRulesAdapter(t *testing.T) {
	st := newFakeRuleStore()
	e := New(Config{}, st, nil, nil, nil)
	require.NoError(t, e.ReloadRules(context.Background()))
	require.Equal(t, int64(7), mustCountAny(t, st), "ReloadRules 空表同样写种子")
}

// —— 热点修复 B：Enqueue 丢弃阈值告警（errlog 模式对齐） ——

// TestEnqueueDropWarnEdge（errlog_test TestErrLogWorkerDropWarnEdge 同款结构）：
// 丢弃累计 ≥ 阈值 → Warn 恰好一次（带累计数）；队列排空（Flush）边沿回落 →
// 再次风暴再次 Warn（每风暴一次，不刷屏——风暴期 12k 条刷屏不复现）。
func TestEnqueueDropWarnEdge(t *testing.T) {
	e := New(Config{EventQueueSize: 8}, newFakeRuleStore(), nil, nil, nil)
	e.dropWarnThreshold = 50
	logger, out := newTestRuleLogger(t)
	e.log = logger

	// 第一轮风暴（无消费方，队列满 → 92 丢弃 ≥ 50 阈值）→ 恰好一次 Warn
	for range 100 {
		e.Enqueue(evAt(Kind5xx, 0))
	}
	require.Equal(t, uint64(92), e.dropped.Load(), "丢弃计数 = 到达 - 队列容量")
	e.Flush(context.Background()) // 排空队列 → 告警边沿回落
	// 第二轮风暴 → 再次 Warn
	for range 100 {
		e.Enqueue(evAt(Kind5xx, 0))
	}
	require.Equal(t, uint64(184), e.dropped.Load(), "丢弃计数跨风暴累计（只回落边沿，不清计数）")
	e.Flush(context.Background())
	require.NoError(t, logger.Sync())
	b, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(b), "rule-engine event queue full, dropping events"),
		"每风暴一次 Warn（边沿回落）")
	require.Contains(t, string(b), `"dropped":50`, "首风暴在阈值跨越点（50）恰好告警一次")
	require.Contains(t, string(b), `"dropped":93`, "次风暴边沿回落后在首个丢弃点（92+1）再告警")
	require.Contains(t, string(b), `"threshold":50`, "Warn 带阈值")
}

// newTestRuleLogger warn 级文件 logger（Warn 断言用；errlog_test 同款，
// Windows 句柄 best-effort）。
func newTestRuleLogger(t *testing.T) (*logx.Logger, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rule-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	out := filepath.Join(dir, "out.json")
	logger, err := logx.New("warn", out)
	require.NoError(t, err)
	return logger, out
}

// —— Classify（错误分类决策） ——

// TestClassify 分类矩阵：遍历 enabled 规则 priority 升序首中（非窗口条件
// 维度）；命中 → then = 命中规则 then（指针即意图）、punish = typed 惩罚动作
// （Throttle/FailAccount）；无命中 → 默认归一。
func TestClassify(t *testing.T) {
	http400, http401 := 400, 401
	e, _ := newTestEngine(t,
		domain.Rule{Name: "r4xx-401", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: &http401},
			Then: domain.RuleThen{Throttle: openThrottleMs(30 * 60 * 1000), ResponseCode: new(502), CustomMessage: new("Upstream request failed")}},
		domain.Rule{Name: "r4xx-400-passthrough", Enabled: true, Priority: 15,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: &http400},
			Then: domain.RuleThen{}},
		domain.Rule{Name: "r5xx", Enabled: true, Priority: 20,
			When: domain.RuleWhen{Kind: new("5xx")},
			Then: domain.RuleThen{Throttle: openThrottle(), ResponseCode: new(502), CustomMessage: new("Upstream request failed")}},
		domain.Rule{Name: "rnet", Enabled: true, Priority: 25,
			When: domain.RuleWhen{Kind: new("network")},
			Then: domain.RuleThen{Throttle: openThrottle(), ResponseCode: new(502), CustomMessage: new("Upstream request failed")}},
	)
	ev := func(kind Kind, code int, msg string) Event {
		var hp *int
		if code > 0 {
			hp = &code
		}
		return Event{AccountID: 1, Kind: kind, HTTPStatus: hp, ErrorMessage: msg}
	}

	// 无规则 4xx（其他状态码）→ 默认归一 502（engine 默认）
	then, pu := e.Classify(ev(Kind4xx, 403, "forbidden"))
	require.NotNil(t, then.ResponseCode)
	require.Equal(t, 502, *then.ResponseCode)
	require.Equal(t, "upstream rejected request", *then.CustomMessage)
	require.False(t, pu)

	// kind=4xx + http=401 → 401 (502+generic, true)（throttle open 30m——用户案例，指针归一）
	then, pu = e.Classify(ev(Kind4xx, 401, "no balance"))
	require.NotNil(t, then.ResponseCode)
	require.Equal(t, 502, *then.ResponseCode, "未透传 → 归一 502")
	require.NotNil(t, then.CustomMessage)
	require.True(t, pu, "typed 惩罚动作 → 投递")

	// kind=4xx + http=400 + passthrough → 400 (nil/nil, false)（指针 nil 即透传）
	then, pu = e.Classify(ev(Kind4xx, 400, "bad request"))
	require.Nil(t, then.ResponseCode, "透传规则 → ResponseCode nil")
	require.Nil(t, then.CustomMessage, "透传规则 → CustomMessage nil")
	require.False(t, pu, "透传-only 无惩罚动作")

	// kind=5xx → 5xx (502+generic, true)
	then, pu = e.Classify(ev(Kind5xx, 500, "boom"))
	require.NotNil(t, then.ResponseCode)
	require.Equal(t, 502, *then.ResponseCode)
	require.True(t, pu)

	// kind=network → network (502+generic, true)
	then, pu = e.Classify(ev(KindNetwork, 0, "dial tcp: refused"))
	require.NotNil(t, then.ResponseCode)
	require.True(t, pu)

	// ok 事件：无 kind=ok 规则 → 无命中
	then, pu = e.Classify(ev(KindOK, 200, ""))
	require.Nil(t, then.ResponseCode)
	require.False(t, pu)

	// 429：无 kind=429 规则（r4xx-401 的 http=401 不匹配 429）→ 默认归一 502
	then, pu = e.Classify(ev(Kind429, 429, "rate limited"))
	require.NotNil(t, then.ResponseCode)
	require.Equal(t, 502, *then.ResponseCode)
	require.Equal(t, "upstream rejected request", *then.CustomMessage)
	require.False(t, pu)
}

// TestClassifyThrottlePunish punish 判定矩阵（typed 动作唯一惩罚面）：
// throttle-only / throttle+shaping / shaping-only（punish=false 回归）/
// fail_account / 窗口条件 throttle（保守"可能命中"语义）。
func TestClassifyThrottlePunish(t *testing.T) {
	http400, http402 := 400, 402
	e, _ := newTestEngine(t,
		domain.Rule{Name: "th-only", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("429")},
			Then: domain.RuleThen{Throttle: openThrottleMs(5 * 60 * 60 * 1000), ResponseCode: new(502), CustomMessage: new("Upstream request failed")}},
		domain.Rule{Name: "fail-429", Enabled: true, Priority: 20,
			When: domain.RuleWhen{Kind: new("429"), HTTPStatus: new(401)},
			Then: domain.RuleThen{FailAccount: true, ResponseCode: new(502), CustomMessage: new("Upstream request failed")}},
		domain.Rule{Name: "shaping-only", Enabled: true, Priority: 30,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: &http400},
			Then: domain.RuleThen{}},
		domain.Rule{Name: "th-passthrough", Enabled: true, Priority: 40,
			When: domain.RuleWhen{Kind: new("4xx"), HTTPStatus: &http402},
			Then: domain.RuleThen{Throttle: openThrottle()}},
		domain.Rule{Name: "window-th", Enabled: true, Priority: 50,
			When: domain.RuleWhen{Kind: new("5xx"), CountFailureGE: new(5), WindowSeconds: new(60)},
			Then: domain.RuleThen{Throttle: openThrottleMs(5 * 60 * 60 * 1000), ResponseCode: new(502), CustomMessage: new("Upstream request failed")}},
	)
	ev := func(kind Kind, code int) Event {
		var hp *int
		if code > 0 {
			hp = &code
		}
		return Event{AccountID: 1, Kind: kind, HTTPStatus: hp}
	}

	// throttle-only 规则 → punish=true，归一 502
	then, pu := e.Classify(ev(Kind429, 0))
	require.NotNil(t, then.ResponseCode)
	require.Equal(t, 502, *then.ResponseCode)
	require.True(t, pu, "throttle 规则 punish=true")

	// fail_account 规则 → punish=true
	then, pu = e.Classify(ev(Kind429, 401))
	require.NotNil(t, then.ResponseCode)
	require.True(t, pu, "fail_account 规则 punish=true")

	// shaping-only 规则 → punish=false（透传 nil/nil，语义不变）
	then, pu = e.Classify(ev(Kind4xx, http400))
	require.Nil(t, then.ResponseCode, "shaping-only 指针 nil 透传")
	require.Nil(t, then.CustomMessage)
	require.False(t, pu, "shaping-only 规则 punish=false 回归")

	// throttle + 透传组合 → (nil 透传码, true)
	then, pu = e.Classify(ev(Kind4xx, http402))
	require.Nil(t, then.ResponseCode, "throttle+透传 透传码")
	require.True(t, pu, "throttle+透传 组合 punish=true")

	// 窗口条件 throttle 规则 → 保守 punish=true（投递后 worker 窗口精确判）
	then, pu = e.Classify(ev(Kind5xx, 500))
	require.NotNil(t, then.ResponseCode)
	require.True(t, pu, "窗口条件 throttle 规则 punish=true（可能命中）")
}

// TestClassifyMessageContains message_contains 参与分类（含/不含）。
func TestClassifyMessageContains(t *testing.T) {
	e, _ := newTestEngine(t,
		domain.Rule{Name: "balance", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("4xx"), ErrorMessageContains: new("balance")},
			Then: domain.RuleThen{Throttle: openThrottle()}},
	)
	ev := func(msg string) Event {
		code := 401
		return Event{AccountID: 1, Kind: Kind4xx, HTTPStatus: &code, ErrorMessage: msg}
	}
	_, pu := e.Classify(ev("no balance"))
	require.True(t, pu, "contains balance → 命中")
	_, pu = e.Classify(ev("invalid api key"))
	require.False(t, pu, "不含 balance → 不命中 → 归一")
}

// TestClassifyWindowRulePossibleHit 窗口条件规则按"可能命中"保守处理：非窗口
// 维度命中即视为命中（punish=true 保证事件投递，worker 窗口精确裁决）——
// count_failure_ge 规则不得因预判跳过导致事件不投递。
func TestClassifyWindowRulePossibleHit(t *testing.T) {
	e, _ := newTestEngine(t,
		domain.Rule{Name: "escalate", Enabled: true, Priority: 10,
			When: domain.RuleWhen{Kind: new("4xx"), CountFailureGE: new(5), WindowSeconds: new(60)},
			Then: domain.RuleThen{Throttle: openThrottle(), ResponseCode: new(502), CustomMessage: new("Upstream request failed")}},
	)
	code := 401
	then, pu := e.Classify(Event{AccountID: 1, Kind: Kind4xx, HTTPStatus: &code, ErrorMessage: "x"})
	require.NotNil(t, then.ResponseCode)
	require.Equal(t, 502, *then.ResponseCode)
	require.True(t, pu, "窗口规则可能命中 → 保守 punish（投递后 worker 精确判）")
}

// TestWindowErrBucket4xx5xxNetwork 窗口计数防呆：枚举重构后
// Kind4xx/Kind5xx/KindNetwork 事件必须进 failure 桶——count_failure_ge 规则经
// 完整引擎路径命中（漏加 case 则静默失真）。
func TestWindowErrBucket4xx5xxNetwork(t *testing.T) {
	sink := newFakeSink(10)
	e, _ := newTestEngineWithSink(t, sink, nil, domain.Rule{
		Name: "escalate", Enabled: true, Priority: 10,
		When: domain.RuleWhen{CountFailureGE: new(3), WindowSeconds: new(30)},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})

	// 1×5xx + 1×4xx + 1×network → failure 桶 = 3 → count_failure_ge=3 命中
	//（kind 不限——只测 failure 桶计数；漏加 case 则三类事件不进桶，永不命中）
	e.HandleEvent(context.Background(), Event{AccountID: 1, Kind: Kind5xx, OccurredAt: at(0)})
	require.Equal(t, 0, sink.countThrottle())
	e.HandleEvent(context.Background(), Event{AccountID: 1, Kind: Kind4xx, OccurredAt: at(1)})
	require.Equal(t, 0, sink.countThrottle())
	e.HandleEvent(context.Background(), Event{AccountID: 1, Kind: KindNetwork, OccurredAt: at(2)})
	require.Equal(t, 1, sink.countThrottle(), "4xx/5xx/network 三类事件全部计入 failure 桶（防呆 a）")
}

// TestClassifyModelSemantics 最终模型三面一致：ModelMapping gpt-5->gpt-5-0611 时
// when.model=gpt-5-0611 命中、when.model=gpt-5 不命中，横跨 Classify/Match/sanitizeErrLog。
// 三面中 sanitizeErrLog 复用 Classify 同一策略引擎（user/convert.go:sanitizeErrLog → rules.Classify），
// 故覆盖 Classify 即覆盖 sanitizeErrLog；Match 为 worker 精确路径。此测试固化最终模型口径：
// 事件 Model 恒为映射后最终模型（pipeline/scheduler 侧 sel.Model），规则仅按最终模型等值匹配。
func TestClassifyModelSemantics(t *testing.T) {
	finalModel := "gpt-5-0611"
	rawModel := "gpt-5"
	// Event 使用最终模型（映射后），Kind 任意——仅测 Model 维度等值匹配（大小写敏感）。
	ev := Event{AccountID: 1, Kind: Kind5xx, Model: finalModel, OccurredAt: at(0)}
	whenFinal := domain.RuleWhen{Model: new(finalModel)}
	whenRaw := domain.RuleWhen{Model: new(rawModel)}

	// —— Match 面：精确等值，大小写敏感 ——
	require.True(t, Match(whenFinal, ev, windowSnapshot{}), "when.model=gpt-5-0611 命中最终模型事件")
	require.False(t, Match(whenRaw, ev, windowSnapshot{}), "when.model=gpt-5 不命中最终模型 gpt-5-0611")

	// 反向：raw 事件不命中 final 规则（对称性）
	evRaw := Event{AccountID: 1, Kind: Kind5xx, Model: rawModel, OccurredAt: at(0)}
	require.False(t, Match(whenFinal, evRaw, windowSnapshot{}), "final 规则不命中 raw 事件")
	require.True(t, Match(whenRaw, evRaw, windowSnapshot{}), "raw 规则命中 raw 事件")

	// —— Classify 面（预判，与 Match 同口径，不含窗口条件，透传 sanitizeErrLog）——
	// rule when.model=gpt-5-0611 的引擎：最终模型事件应 punish=true
	eFinal, _ := newTestEngine(t, domain.Rule{
		Name: "final-model", Enabled: true, Priority: 10,
		When: domain.RuleWhen{Model: new(finalModel)},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})
	_, pu := eFinal.Classify(ev)
	require.True(t, pu, "Classify: when.model=gpt-5-0611 命中最终模型 → punish")

	// 同引擎对 raw 事件不命中
	_, pu = eFinal.Classify(evRaw)
	require.False(t, pu, "Classify: when.model=gpt-5-0611 不命中 raw 模型")

	// rule when.model=gpt-5 的引擎：最终模型事件不命中
	eRaw, _ := newTestEngine(t, domain.Rule{
		Name: "raw-model", Enabled: true, Priority: 10,
		When: domain.RuleWhen{Model: new(rawModel)},
		Then: domain.RuleThen{Throttle: openThrottle()},
	})
	_, pu = eRaw.Classify(ev)
	require.False(t, pu, "Classify: when.model=gpt-5 不命中最终模型 gpt-5-0611")

	_, pu = eRaw.Classify(evRaw)
	require.True(t, pu, "Classify: when.model=gpt-5 命中 raw 模型")

	// 空 Model 事件不命中任意 model 限定规则
	evEmpty := Event{AccountID: 1, Kind: Kind5xx, OccurredAt: at(0)}
	require.False(t, Match(whenFinal, evEmpty, windowSnapshot{}), "空 Model 不命中 final 规则")
	require.False(t, Match(whenRaw, evEmpty, windowSnapshot{}), "空 Model 不命中 raw 规则")
}
