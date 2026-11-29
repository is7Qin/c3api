// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCaptchaWiring 钉住人机验证在组合根的**唯一**装配点（spec captcha-provider §2.9）：
//   - provider 构造恰 1 次（turnstile.New）——复制构造会造出两个 HTTP 客户端；
//   - 验证码存储构造恰 1 次（verification.New）——同一实例喂两个窄接口
//     （EmailCodeStore + CaptchaTokens），拆成两个 Store 等于两份构造；
//   - Deps 字面量里 CaptchaProviders / CaptchaTokens 各恰 1 次——漏一个就是
//     静默 fail-closed（captcha 面 100% 503 或 token 永不被消费）。
//
// 为什么是源码门禁而不是运行期断言：漏接不会有编译错误，只会让"开了 captcha
// 就用不了"在部署后才被发现；这四条必须在 CI 里先红。
func TestCaptchaWiring(t *testing.T) {
	counts := map[string]int{}
	for _, name := range pkgFileNames(t) {
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		text := string(src)
		for _, needle := range []string{"turnstile.New(", "verification.New(", "CaptchaProviders:", "CaptchaTokens:", "CaptchaProviders: nil", "CaptchaTokens: nil"} {
			counts[needle] += strings.Count(text, needle)
		}
	}

	require.Equal(t, 1, counts["turnstile.New("], "Turnstile provider 只允许在组合根构造一次")
	require.Equal(t, 1, counts["verification.New("], "验证码存储只允许构造一次（两个窄接口同一实例）")
	require.Equal(t, 1, counts["CaptchaProviders:"], "Deps.CaptchaProviders 必须恰装配一次")
	require.Equal(t, 1, counts["CaptchaTokens:"], "Deps.CaptchaTokens 必须恰装配一次")
	// 只数出现次数抓不住 `CaptchaTokens: nil`（行在、装配没做）：那个形态在运行期
	// 表现为"开了 captcha 的面永久 503"，而上面的计数照旧绿灯。
	require.Zero(t, counts["CaptchaProviders: nil"], "CaptchaProviders 不得装配 nil（运行期会 fail-closed 成 503）")
	require.Zero(t, counts["CaptchaTokens: nil"], "CaptchaTokens 不得装配 nil（运行期会 fail-closed 成 503）")
}
