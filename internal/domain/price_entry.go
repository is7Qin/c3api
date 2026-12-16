// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
	"time"
)

// PricingSource 价格行来源：litellm = 自动拉取；manual = 管理端手动设置。
type PricingSource string

const (
	PricingSourceLitellm PricingSource = "litellm"
	PricingSourceManual  PricingSource = "manual"
)

func (s PricingSource) Valid() bool {
	switch s {
	case PricingSourceLitellm, PricingSourceManual:
		return true
	}
	return false
}

// PriceMode 统一价格条目主计费方式。
type PriceMode string

const (
	PriceModeToken PriceMode = "token"
	PriceModeCall  PriceMode = "call"
	PriceModeImage PriceMode = "image"
)

func (m PriceMode) Valid() bool {
	switch m {
	case PriceModeToken, PriceModeCall, PriceModeImage:
		return true
	}
	return false
}

// PriceEntry 统一价格条目：每模型一行，mode 声明主计费方式但分量跨模式可选配。
type PriceEntry struct {
	ID             int64
	Model          string
	Mode           PriceMode
	InputPerM      *int64 // 单位/1M tokens；mode=token 必填
	OutputPerM     *int64
	CacheReadPerM  *int64
	CacheWritePerM *int64
	// CacheWrite1hPerM Anthropic 缓存写入 **1h TTL** 单价（单位/1M tokens，未打折）；
	// 5m 写入用 CacheWritePerM（spec 2026-12-01-cache-ttl-billing R2.1）。
	// NULL = 价表未发布 1h 价（成本按 5m 价回退）；0 = 手工价显式免费（不触发回退）。
	// **不参与** PriceVariant/分组覆盖的效果字段表（N4：变体只作用于 8 个分量）。
	CacheWrite1hPerM      *int64
	PricePerCall          *int64 // 单位/次；mode=call 必填
	ImgInTokPerM          *int64 // 单位/1M image tokens
	ImgOutTokPerM         *int64
	PricePerImage         *int64 // 单位/张
	Provider              *string
	MaxInputTokens        *int64
	MaxOutputTokens       *int64
	SupportsPromptCaching *bool
	Raw                   json.RawMessage
	Source                PricingSource
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

// PriceVariant 条件变体：模型+seq 唯一，条件全可空=通配 AND 组合。
type PriceVariant struct {
	ID                   int64
	Model                string
	Seq                  int
	ServiceTier          *string // equality
	CtxMin               *int64  // promptTokens >= min (inclusive lower bound)
	CtxMax               *int64  // promptTokens < max (exclusive upper bound)
	TimeStart            *string // HH:MM本地时间
	TimeEnd              *string
	DowMask              *int
	MultBP               *int // 万分数
	SetInputPerM         *int64
	SetOutputPerM        *int64
	SetCacheReadPerM     *int64
	SetCacheCreationPerM *int64
	SetPricePerCall      *int64
	SetImgInTokPerM      *int64
	SetImgOutTokPerM     *int64
	SetPricePerImage     *int64
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// ResolvedPrices 解析后生效单价组。解析失败（ok=false）时只有 Overflow 有意义：
// true 表示倍率后单价无法表示，不能按缺价回退默认值。
type ResolvedPrices struct {
	Overflow       bool
	Mode           PriceMode
	InputPerM      *int64
	OutputPerM     *int64
	CacheReadPerM  *int64
	CacheWritePerM *int64
	// CacheWrite1hPerM 1h 缓存写价：**恒等于 entry 基底值**，不被变体/组覆盖的
	// mult/set 表触碰（N4）。nil 语义见 PriceEntry.CacheWrite1hPerM。
	CacheWrite1hPerM *int64
	PricePerCall     *int64
	ImgInTokPerM     *int64
	ImgOutTokPerM    *int64
	PricePerImage    *int64
	VariantSeq       *int // 命中变体 seq，无命中 nil
	Provider         *string
}

const CodexSearchModel = "codex-search"

// DefaultCodexSearchPricePerCall codex-search 的**内联兜底**按次价（单位/次：
// 10,000,000 单位 = $0.01/次）。空库首启走 repository 的 manual 种子行，价表行被
// 管理员删除时才落到这里——两处必须是同一个值，否则同一模型出现两种单位。
const DefaultCodexSearchPricePerCall int64 = 10_000_000

// --- 宿主（hosted）工具调用按次价键与内置默认价（spec 2026-11-29
// hosted-tool-call-billing §1.1） ---
//
// 三个键是 `price_entries.model` 的**保留键**（与 codex-search 同款：不是真实
// 模型名、不参与模型路由），mode='call' 时 price_per_call 即每次调用的**单位**价
// （1 单位 = 1e-9 USD，见 domain.MoneyUnitsPerUSD）。
// 三个默认值只作启动期幂等种子 DDL 的取值来源（repository.price_bootstrap 的
// EnsureToolCallPriceSeeds）——运行期计价一律读价表，解析失败不回退到常量
// （R3.1 无运行时兜底，与 codex-search 的内联兜底刻意不同）。
const (
	// ToolPriceKeyWebSearch OpenAI/Anthropic 网页搜索（$10/1K 次）。
	ToolPriceKeyWebSearch = "web_search"
	// ToolPriceKeyFileSearch OpenAI 文件检索（$2.50/1K 次）。
	ToolPriceKeyFileSearch = "file_search"
	// ToolPriceKeyWebFetch Anthropic 网页抓取（无额外费用，但仍计数）。
	ToolPriceKeyWebFetch = "web_fetch"

	// DefaultWebSearchToolCallPriceMillis web_search 内置按次价（**单位**/次：
	// 10,000,000 单位 = $0.01/次 = $10/1K；单位 = 1e-9 USD，见
	// domain.MoneyUnitsPerUSD）。常量名里的 Millis 是历史命名，语义是新单位。
	DefaultWebSearchToolCallPriceMillis int64 = 10_000_000
	// DefaultFileSearchToolCallPriceMillis file_search 内置按次价（单位/次：
	// 2,500,000 单位 = $0.0025/次 = $2.50/1K）。
	DefaultFileSearchToolCallPriceMillis int64 = 2_500_000
	// DefaultWebFetchToolCallPriceMillis web_fetch 内置按次价（单位/次 = 0：计次不收费）。
	DefaultWebFetchToolCallPriceMillis int64 = 0
)

// MaxToolCallCountPerAttempt 每个 attempt **每类**宿主工具计数的上限（R2.4）：
// 恶意/异常上游可刷天文数字的 item 数，钳制在唯一汇聚点 buildLog 的
// clampToolCounts（三类合计可达 3×10000）。这是计数策略，不替代金额溢出检查。
const MaxToolCallCountPerAttempt int64 = 10_000
