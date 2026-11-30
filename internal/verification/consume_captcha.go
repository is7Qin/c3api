// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package verification

import (
	"context"
	"fmt"
	"time"
)

// captchaKey 人机验证 token 的一次性消费键（spec captcha-provider §2.6）。
// sha256 只为不把**可用凭据**原样放进 Redis key；键不含 purpose——跨面复用已由
// 上层 action 校验拦住。
func captchaKey(tokenSHA256 string) string {
	return "c3api:captcha:" + tokenSHA256
}

// ConsumeCaptchaToken 一次性消费：**单条 SET NX EX**，返回 true = 首次。
//
// 为什么必须是单命令（评审 AC-5b 的 AST 门禁钉它）：GET/EXISTS 后再 SET 在并发下
// 全部通过——两个请求都读到"不存在"，然后两次 SET 都成功，同一 token 用两次。
// Turnstile 自身的重放检测是**最终一致**的（5s 窗口内同一 token 可多次成功），
// 所以这道一次性消费是重放的唯一确定性防线。
//
// SetNX 的 (false, nil) **不是错误**：那是"别人先消费了"的正常语义（上层 400）。
func (s *Store) ConsumeCaptchaToken(ctx context.Context, tokenSHA256 string, ttl time.Duration) (bool, error) {
	if ttl <= 0 {
		// go-redis 的 0/负 TTL 语义是**永不过期**：某个 provider 若声明 0 有效期，
		// 这里就会留下永久键（同一 token 永不可能被再消费，且键永不回收）。显式拒绝。
		return false, fmt.Errorf("verification: captcha token ttl must be positive, got %s", ttl)
	}
	first, err := s.client.SetNX(ctx, captchaKey(tokenSHA256), "1", ttl).Result()
	if err != nil {
		return false, fmt.Errorf("verification: setnx captcha token: %w", err)
	}
	return first, nil
}
