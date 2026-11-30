// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package verification

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/service"
)

// 编译期锚：*Store 必须持续满足 service.CaptchaTokenStore（一次性消费面）。
var _ service.CaptchaTokenStore = (*Store)(nil)

const (
	testCaptchaSHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	testCaptchaTTL = 5 * time.Minute
)

// TestConsumeCaptchaTokenReplay 首次 true、同 token 第二次 false（K5 的重放防线；
// (false, nil) 不是错误）。
func TestConsumeCaptchaTokenReplay(t *testing.T) {
	st, mr := newTestStore(t)
	ctx := context.Background()

	first, err := st.ConsumeCaptchaToken(ctx, testCaptchaSHA, testCaptchaTTL)
	require.NoError(t, err)
	require.True(t, first, "首次消费必须放行")

	second, err := st.ConsumeCaptchaToken(ctx, testCaptchaSHA, testCaptchaTTL)
	require.NoError(t, err, "SetNX 返 false 不是错误")
	require.False(t, second, "同一 token 第二次必须拒绝（重放）")

	// wire 形状（spec §2.6）：键 c3api:captcha:<sha256hex>、value "1"、TTL = validity。
	k := "c3api:captcha:" + testCaptchaSHA
	require.True(t, mr.Exists(k), "键名必须是 c3api:captcha:<sha256hex>")
	val, err := mr.Get(k)
	require.NoError(t, err)
	require.Equal(t, "1", val, "value 恒 \"1\"")
	require.Equal(t, testCaptchaTTL, mr.TTL(k), "TTL 必须取 provider 的 TokenValidity()")
}

// TestConsumeCaptchaTokenDistinctTokens 不同 token 互不影响（键是 sha，不是常量）。
func TestConsumeCaptchaTokenDistinctTokens(t *testing.T) {
	st, _ := newTestStore(t)
	ctx := context.Background()

	a, err := st.ConsumeCaptchaToken(ctx, "aaa", testCaptchaTTL)
	require.NoError(t, err)
	require.True(t, a)
	b, err := st.ConsumeCaptchaToken(ctx, "bbb", testCaptchaTTL)
	require.NoError(t, err)
	require.True(t, b, "不同 token 各自首次")
}

// TestConsumeCaptchaTokenExpires token 过期后键消失 ⇒ 同一 token 再次成为"首次"
// （TTL 是消费窗口的唯一边界；miniredis 虚拟时钟推进，无 sleep）。
func TestConsumeCaptchaTokenExpires(t *testing.T) {
	st, mr := newTestStore(t)
	ctx := context.Background()

	first, err := st.ConsumeCaptchaToken(ctx, testCaptchaSHA, testCaptchaTTL)
	require.NoError(t, err)
	require.True(t, first)

	mr.FastForward(testCaptchaTTL)
	again, err := st.ConsumeCaptchaToken(ctx, testCaptchaSHA, testCaptchaTTL)
	require.NoError(t, err)
	require.True(t, again, "过期键已被 Redis 删除：消费窗口只由 TTL 界定")
}

// 这里**刻意没有**"8 路并发恰好 1 路成功"的测试。
//
// 曾经有一个：8 goroutine + channel 屏障同时调 ConsumeCaptchaToken。但对抗性评审把它
// 改成了实现里最该被禁止的形态（Exists 后再 Set）——**`-count=20` 仍然 20/20 全绿**，
// 只有 AST 门禁变红。原因：miniredis 把每次往返串行化，屏障只在"起跑"有效，真正决定
// 交错的是 Redis 往返次序，而那就是 1 条命令 vs 2 条命令的区别。
//
// 结论：那条测试判别力为零，留着只会给出假信心（与 pnpm 用错 shim 报绿同类）。K5 的
// 唯一确定性守卫是**单条 SET NX 这个结构**，由 TestConsumeCaptchaTokenSingleCommandGate
// 逐条数命令名来强制。要真跑并发竞态，得用真实 Redis（`TEST_REDIS`）+ 多进程，那属于
// 另一个测试层级，不在单测里假装。

// TestConsumeCaptchaTokenStoreError Redis 故障是**错误**（不是"已消费"）：上层据此
// 503 而不是 400，且不推进任何状态。
func TestConsumeCaptchaTokenStoreError(t *testing.T) {
	st, mr := newTestStore(t)
	mr.SetError("redis down")

	first, err := st.ConsumeCaptchaToken(context.Background(), testCaptchaSHA, testCaptchaTTL)
	require.Error(t, err)
	require.False(t, first)
	require.Contains(t, err.Error(), "verification: setnx captcha token")
}

// TestConsumeCaptchaTokenRejectsNonPositiveTTL ttl<=0 必须是错误而不是"永久键"：
// go-redis 把 0/负 TTL 解释为**永不过期**，某个 provider 声明 0 有效期就会在这里留下
// 永不回收的键（且同一 token 永不可能被再消费）。删掉守卫这条会红。
func TestConsumeCaptchaTokenRejectsNonPositiveTTL(t *testing.T) {
	st, _ := newTestStore(t)
	for _, ttl := range []time.Duration{0, -time.Second} {
		first, err := st.ConsumeCaptchaToken(context.Background(), testCaptchaSHA, ttl)
		require.Error(t, err, "ttl=%s 必须被拒绝（go-redis 的 0 = 永不过期）", ttl)
		require.False(t, first)
		require.Contains(t, err.Error(), "must be positive")
	}
}
