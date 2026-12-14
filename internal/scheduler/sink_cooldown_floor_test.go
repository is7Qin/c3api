// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/latch"
	"github.com/is7qin/c3api/internal/rule"
)

// 相对冷却下限（`rule.Event.CooldownFloor`）在 sink 侧的**唯一生效点**：
// `Throttle` 的 `RetryAfter` 档、且只在**相对 TTL** 那一条支路上。
//
// 三条边界写在同一张表里，因为它们互相定义：
//   - 下限只**抬高**相对 TTL（规则档位比下限长时不许被压短）；
//   - `ResetAt` 已给的绝对截止**不动**（上游给了真实 reset 就以它为准，下限不得把它
//     拖到 10 分钟——这正是"下限不是新档位"的证明）；
//   - `Open` 档位**不受影响**（5xx 的 10m 是规则自己声明的，与额度窗口无关）。
//
// 断言读的是 Redis 里的真实记录字段（`ttl`/`until`/`state`），不是"再调一次 health
// 看状态"——后者在 `ttl` 被静默改成 30s 时仍然只看到 RETRY_AFTER，无法区分 30s 与
// 10m。时钟注入（`h.now`）让 `until` 与 `ttl` 都变成确定值：throttleLua 的
// `eff = untilMs - nowMs` 在固定时钟下就是我们要的时长。

// cooldownFloorFixedNow 固定注入时钟（仓库约定：不做墙钟断言）。
var cooldownFloorFixedNow = time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)

// cooldownFloorEvent 一条带完整健康键分量的事件（account_route scope 用）。
func cooldownFloorEvent(floor time.Duration) rule.Event {
	return rule.Event{
		AccountID:                1,
		ExpectedIdentityRevision: 5,
		CandidateFingerprint:     testIdentity,
		RouteClassID:             "r1",
		QualityClassID:           "q1",
		CooldownFloor:            floor,
	}
}

// cooldownFloorSink 构造带注入时钟的 sink + 查记录用的 Redis 客户端。
func cooldownFloorSink(t *testing.T) (*LatchSink, *RuntimeHealth, HealthKey) {
	t.Helper()
	h, _, _ := newTestHealthWithLatch(t)
	h.now = func() time.Time { return cooldownFloorFixedNow }
	sink := NewLatchSink(h, latch.NewLatchStore(), latch.NewHub(), nil)
	key := HealthKey{AccountID: 1, Quality: "q1", Identity: testIdentity, IdentityRevision: 5}
	return sink, h, key
}

// cooldownFloorRecord 读出唯一一条健康记录的 HASH（只读：断言写入面真正落下的字段）。
func cooldownFloorRecord(t *testing.T, h *RuntimeHealth, key HealthKey) map[string]string {
	t.Helper()
	m, err := h.client.HGetAll(context.Background(), healthRecordPrefix+key.String()).Result()
	require.NoError(t, err)
	require.NotEmpty(t, m, "健康记录必须已写入（读数失败会退化成恒真断言）")
	return m
}

// TestThrottleCooldownFloor 三条边界（抬高 / 不压短 / 两支路不受影响）。
func TestThrottleCooldownFloor(t *testing.T) {
	t.Run("下限抬高 30s 档的相对 TTL", func(t *testing.T) {
		sink, h, key := cooldownFloorSink(t)
		// 规则档位声明 5s（`seed-429` 的同款形态：Mode=RetryAfter + UseReset），
		// 事件带 10m 下限 ⇒ 落地的 ttl 必须是 10m，不是 5s、也不是 30s 兜底。
		th := domain.ThrottleAction{
			Scope: domain.ThrottleScopeAccountRoute, Mode: domain.ThrottleModeRetryAfter,
			UseReset: true, DurationMs: new(int64(5000)),
		}
		require.NoError(t, sink.Throttle(cooldownFloorEvent(10*time.Minute), th))

		rec := cooldownFloorRecord(t, h, key)
		require.Equal(t, StateRetryAfter.String(), rec["state"])
		require.Equal(t, strconv.FormatInt(int64(10*time.Minute/time.Millisecond), 10), rec["ttl"],
			"下限必须把相对 TTL 抬到 10m（30s 兜底与规则声明的 5s 都被抬）")
		require.Equal(t, strconv.FormatInt(cooldownFloorFixedNow.Add(10*time.Minute).UnixMilli(), 10), rec["until"],
			"相对 TTL 经健康面自己的时钟换算成绝对截止")
	})

	t.Run("规则档位比下限长时不被压短", func(t *testing.T) {
		sink, h, key := cooldownFloorSink(t)
		th := domain.ThrottleAction{
			Scope: domain.ThrottleScopeAccountRoute, Mode: domain.ThrottleModeRetryAfter,
			DurationMs: new(int64(15 * time.Minute.Milliseconds())),
		}
		require.NoError(t, sink.Throttle(cooldownFloorEvent(10*time.Minute), th))

		rec := cooldownFloorRecord(t, h, key)
		require.Equal(t, strconv.FormatInt(int64(15*time.Minute/time.Millisecond), 10), rec["ttl"],
			"下限是**下限**：规则给 15m 时保持 15m")
	})

	t.Run("无下限时保持规则档位（BASE 行为）", func(t *testing.T) {
		sink, h, key := cooldownFloorSink(t)
		th := domain.ThrottleAction{
			Scope: domain.ThrottleScopeAccountRoute, Mode: domain.ThrottleModeRetryAfter,
			UseReset: true, DurationMs: new(int64(5000)),
		}
		require.NoError(t, sink.Throttle(cooldownFloorEvent(0), th))

		rec := cooldownFloorRecord(t, h, key)
		require.Equal(t, "5000", rec["ttl"], "floor=0（普通限流 / 非耗尽族）⇒ 逐字沿用规则声明")
	})

	t.Run("ResetAt 已带时下限不改写绝对截止", func(t *testing.T) {
		sink, h, key := cooldownFloorSink(t)
		reset := cooldownFloorFixedNow.Add(2 * time.Minute)
		ev := cooldownFloorEvent(10 * time.Minute)
		ev.ResetAt = &reset
		th := domain.ThrottleAction{
			Scope: domain.ThrottleScopeAccountRoute, Mode: domain.ThrottleModeRetryAfter,
			UseReset: true,
		}
		require.NoError(t, sink.Throttle(ev, th))

		rec := cooldownFloorRecord(t, h, key)
		require.Equal(t, strconv.FormatInt(reset.UnixMilli(), 10), rec["until"],
			"绝对截止优先：上游给了 2 分钟后的 reset，下限不得把它拖成 10 分钟")
		require.Equal(t, strconv.FormatInt(int64(2*time.Minute/time.Millisecond), 10), rec["ttl"])
	})

	t.Run("Open 档位不受下限影响", func(t *testing.T) {
		sink, h, key := cooldownFloorSink(t)
		th := domain.ThrottleAction{
			Scope: domain.ThrottleScopeAccountRoute, Mode: domain.ThrottleModeOpen,
			DurationMs: new(int64(5000)),
		}
		ev := cooldownFloorEvent(10 * time.Minute)
		require.NoError(t, sink.Throttle(ev, th))

		rec := cooldownFloorRecord(t, h, key)
		require.Equal(t, StateOPEN.String(), rec["state"])
		require.Equal(t, "5000", rec["ttl"],
			"Open 的时长由规则声明（与额度窗口无关）：下限只服务 RetryAfter 的相对 TTL")
	})
}

// cooldownFloorCapture 捕获规则命中后 typed sink 收到的**原始事件**：
// 下限是事件字段，只有在这里看才能区分"引擎收到了 10m"与"sink 自己算了 10m"。
type cooldownFloorCapture struct {
	throttled []rule.Event
}

func (c *cooldownFloorCapture) Throttle(ev rule.Event, _ domain.ThrottleAction) error {
	c.throttled = append(c.throttled, ev)
	return nil
}

func (c *cooldownFloorCapture) FailAccount(rule.Event) error { return nil }

// TestMarkResultWithCooldownFloorCarriesEvent 两条入口的事件字段：六参 `MarkResult`
// 与七参 `MarkResultWithCooldownFloor` 走**同一条**回流，差别只有 `CooldownFloor`。
//
// 这条用例的目的是钉住「薄包装不是第二条投递路径」：两条入口都必须产出同一个
// `rule.Event`（kind/status/message/model 逐字段相同），只有下限一栏不同。若有人给
// `MarkResult` 加一条独立的事件构造，这里会看到两份不一致的事件。
func TestMarkResultWithCooldownFloorCarriesEvent(t *testing.T) {
	m := newMemLoader(map[int64][]*domain.Account{10: {acc(1, tpl(1, domain.FormatOpenAIChat, []string{"m"}), 4)}})
	cap := &cooldownFloorCapture{}
	store := &fakeRuleStore{rules: map[int64]domain.Rule{
		1: {ID: 1, Name: "throttle-429", Enabled: true, Priority: 1,
			When: domain.RuleWhen{Kind: new("429")},
			Then: domain.RuleThen{Throttle: &domain.ThrottleAction{
				Scope: domain.ThrottleScopeAccount, Mode: domain.ThrottleModeRetryAfter, UseReset: true,
			}}},
	}, next: 2}
	re := rule.New(rule.Config{}, store, nil, cap, nil)
	require.NoError(t, re.Reload(context.Background()))
	s := New(testCfg(), m, re, nil, nil, nil, nil)
	require.NoError(t, s.reload(context.Background()))
	wireSources(s, nil, nil)

	status := 429
	s.MarkResult(1, rule.Kind429, nil, status, "rate limited", "m")
	s.MarkResultWithCooldownFloor(1, rule.Kind429, nil, status, "rate limited", "m", 10*time.Minute)
	s.FlushRules()

	require.Len(t, cap.throttled, 2, "两条入口各投递恰一次规则事件")
	plain, floored := cap.throttled[0], cap.throttled[1]
	require.Zero(t, plain.CooldownFloor, "六参入口不带下限（绝大多数调用点的口径）")
	require.Equal(t, 10*time.Minute, floored.CooldownFloor, "七参入口把下限原样带进事件")

	// 除下限外逐字段相同 ⇒ 同一个构造点。
	floored.CooldownFloor = plain.CooldownFloor
	plain.OccurredAt, floored.OccurredAt = time.Time{}, time.Time{}
	require.Equal(t, plain, floored, "两条入口必须产出同一个事件（只有下限一栏不同）")
}
