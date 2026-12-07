// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
)

// 自定义上游路径的键集合与默认尾段：**唯一实现已下沉到 internal/domain**
// （spec account-model-test §4.2——proxy 热路径、service 写面校验与探测执行共用
// 同一份键表/默认端点）。这里的常量只是 domain 常量的别名，调用点保持不动。
const (
	pathKeyChat        = string(domain.UpstreamPathChat)
	pathKeyResponses   = string(domain.UpstreamPathResponses)
	pathKeyResponsesWS = string(domain.UpstreamPathResponsesWS)
	pathKeyAnthropic   = string(domain.UpstreamPathAnthropic)
	pathKeySearch      = string(domain.UpstreamPathSearch)
	pathKeyImagesGen   = string(domain.UpstreamPathImagesGen)
	pathKeyImagesEdits = string(domain.UpstreamPathImagesEdits)

	defaultPathChat        = domain.UpstreamDefaultTailChat
	defaultPathResponses   = domain.UpstreamDefaultTailResponses
	defaultPathResponsesWS = domain.UpstreamDefaultTailResponsesWS
	defaultPathAnthropic   = domain.UpstreamDefaultTailAnthropic
	defaultPathSearch      = domain.UpstreamDefaultTailSearch
	defaultPathImagesGen   = domain.UpstreamDefaultTailImagesGen
	defaultPathImagesEdits = domain.UpstreamDefaultTailImagesEdits
)

// targetPath 取该格式最终拼进 URL 的路径（热路径：一次指针 + map 读 + 常量回落，
// 不查 DB、不加锁、不复制 map；配置 map 在快照内不可变，此处只读）。语义与判定
// 全部在 domain.ResolveUpstreamPath（含 custom 原样透传/非 custom 回落默认与
// nil 安全 的**唯一实现**），本函数只做 Selection → 参数的搬运：nil Selection、
// 非 custom、Upstream 为 nil/空 三种情况都走同一条默认分支，这里零判断。
func targetPath(sel *api.Selection, key, tail string) string {
	if sel == nil {
		return domain.ResolveUpstreamPath("", nil, domain.UpstreamPathKey(key), tail)
	}
	return domain.ResolveUpstreamPath(sel.CredentialType, sel.Upstream, domain.UpstreamPathKey(key), tail)
}
