// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/logx"
)

const FetchTimeout = 30 * time.Second
const maxPriceTableBytes = 64 << 20

type Fetcher interface {
	Fetch(ctx context.Context, sourceURL string) (*FetchResult, error)
}

type FetchResult struct {
	PriceEntries []*domain.PriceEntry
	Variants     []*domain.PriceVariant
	Skipped      int
}

func NewFetcher(client *http.Client, log *logx.Logger) Fetcher {
	if client == nil {
		client = http.DefaultClient
	}
	return &httpFetcher{client: client, log: log}
}

type httpFetcher struct {
	client *http.Client
	log    *logx.Logger
}

func (f *httpFetcher) Fetch(ctx context.Context, sourceURL string) (*FetchResult, error) {
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return nil, fmt.Errorf("pricing: fetch %s: %w", sourceURL, err)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pricing: fetch %s: %w", sourceURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pricing: fetch %s: status %d", sourceURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPriceTableBytes))
	if err != nil {
		return nil, fmt.Errorf("pricing: fetch %s: read body: %w", sourceURL, err)
	}
	return Parse(data, f.log)
}

type litellmEntry struct {
	InputCostPerToken                    *float64 `json:"input_cost_per_token"`
	OutputCostPerToken                   *float64 `json:"output_cost_per_token"`
	CacheReadInputTokenCost              *float64 `json:"cache_read_input_token_cost"`
	CacheCreationInputTokenCost          *float64 `json:"cache_creation_input_token_cost"`
	InputCostPerTokenPriority            *float64 `json:"input_cost_per_token_priority"`
	OutputCostPerTokenPriority           *float64 `json:"output_cost_per_token_priority"`
	CacheReadInputTokenCostPriority      *float64 `json:"cache_read_input_token_cost_priority"`
	CacheCreationInputTokenCostPriority  *float64 `json:"cache_creation_input_token_cost_priority"`
	InputCostPerTokenFlex                *float64 `json:"input_cost_per_token_flex"`
	OutputCostPerTokenFlex               *float64 `json:"output_cost_per_token_flex"`
	CacheReadInputTokenCostFlex          *float64 `json:"cache_read_input_token_cost_flex"`
	CacheCreationInputTokenCostFlex      *float64 `json:"cache_creation_input_token_cost_flex"`
	InputCostPerTokenUltrafast           *float64 `json:"input_cost_per_token_ultrafast"`
	OutputCostPerTokenUltrafast          *float64 `json:"output_cost_per_token_ultrafast"`
	CacheReadInputTokenCostUltrafast     *float64 `json:"cache_read_input_token_cost_ultrafast"`
	CacheCreationInputTokenCostUltrafast *float64 `json:"cache_creation_input_token_cost_ultrafast"`
	// CacheCreationInputTokenCostAbove1hr 是 LiteLLM 的 **1h TTL** 缓存写价键
	// （spec 2026-12-01-cache-ttl-billing R2.1；LiteLLM PR #14620）。只落
	// PriceEntry.CacheWrite1hPerM 基底，**不**映射进任何 tier/above/fast 变体
	// （N4：变体效果表只有 8 个分量，1h 价由基底独有）。
	CacheCreationInputTokenCostAbove1hr *float64               `json:"cache_creation_input_token_cost_above_1hr"`
	ProviderSpecificEntry               *providerSpecificEntry `json:"provider_specific_entry"`
	MaxInputTokens                      *float64               `json:"max_input_tokens"`
	MaxOutputTokens                     *float64               `json:"max_output_tokens"`
	Provider                            *string                `json:"litellm_provider"`
	Mode                                *string                `json:"mode"`
	SupportsPromptCaching               *bool                  `json:"supports_prompt_caching"`
	InputCostPerImageToken              *float64               `json:"input_cost_per_image_token"`
	OutputCostPerImageToken             *float64               `json:"output_cost_per_image_token"`
	OutputCostPerImage                  *float64               `json:"output_cost_per_image"`
	InputCostPerQuery                   *float64               `json:"input_cost_per_query"`
}

type providerSpecificEntry struct {
	Fast *float64 `json:"fast"`
}

func Parse(data []byte, log *logx.Logger) (*FetchResult, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("pricing: parse price table: %w", err)
	}
	res := &FetchResult{
		PriceEntries: make([]*domain.PriceEntry, 0, len(raw)),
		Variants:     make([]*domain.PriceVariant, 0),
	}
	for model, entry := range raw {
		pe, vars, ok := parsePriceEntry(model, entry, log)
		if ok {
			res.PriceEntries = append(res.PriceEntries, pe)
			res.Variants = append(res.Variants, vars...)
			continue
		}
		if pe2, ok2 := parseImagePriceEntry(model, entry); ok2 {
			res.PriceEntries = append(res.PriceEntries, pe2)
			continue
		}
		if pe3, ok3 := parseFunctionPriceEntry(model, entry); ok3 {
			res.PriceEntries = append(res.PriceEntries, pe3)
			continue
		}
		res.Skipped++
	}
	return res, nil
}

// tierVariant 构造一档 tier 变体（priority/flex/ultrafast 共用唯一实现）：
// 各分量取有效值（validCost：非 NaN/Inf 且 > 0）换算单位/1M；允许分量缺省
// （cache-only / input-only 变体合法）；四分量均无效 → nil（不生成变体，
// 请求回落基础/above 价，与 litellm 分量级回落语义一致）。
func tierVariant(model string, seq int, tier string, in, out, cacheRead, cacheCreation *float64) *domain.PriceVariant {
	set := func(v *float64) *int64 {
		if !validCost(v) {
			return nil
		}
		m := toMilliCentsPerMillion(*v)
		return &m
	}
	setIn, setOut := set(in), set(out)
	setCacheRead, setCacheCreation := set(cacheRead), set(cacheCreation)
	if setIn == nil && setOut == nil && setCacheRead == nil && setCacheCreation == nil {
		return nil
	}
	st := tier
	return &domain.PriceVariant{
		Model: model, Seq: seq, ServiceTier: &st,
		SetInputPerM: setIn, SetOutputPerM: setOut,
		SetCacheReadPerM: setCacheRead, SetCacheCreationPerM: setCacheCreation,
	}
}

func parsePriceEntry(model string, raw json.RawMessage, log *logx.Logger) (*domain.PriceEntry, []*domain.PriceVariant, bool) {
	var e litellmEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, nil, false
	}
	if e.Mode == nil || (*e.Mode != "chat" && *e.Mode != "responses") {
		return nil, nil, false
	}
	if !validCost(e.InputCostPerToken) || !validCost(e.OutputCostPerToken) {
		return nil, nil, false
	}
	pe := &domain.PriceEntry{
		Model:  model,
		Mode:   domain.PriceModeToken,
		Source: domain.PricingSourceLitellm,
		Raw:    raw,
	}
	in := toMilliCentsPerMillion(*e.InputCostPerToken)
	pe.InputPerM = &in
	out := toMilliCentsPerMillion(*e.OutputCostPerToken)
	pe.OutputPerM = &out
	if v := cacheCost(e.CacheReadInputTokenCost); v != nil {
		pe.CacheReadPerM = v
	}
	if v := cacheCost(e.CacheCreationInputTokenCost); v != nil {
		pe.CacheWritePerM = v
	}
	// 1h 缓存写价：只认 above_1hr 键（LiteLLM 把 1h 写入按 ×2 基础输入价标在这个
	// 键上，不是 cache_creation_input_token_cost 的 tier 变体）。≤0/NaN/Inf → nil
	// （未发布；成本面回退 5m 价）。
	if v := cacheCost(e.CacheCreationInputTokenCostAbove1hr); v != nil {
		pe.CacheWrite1hPerM = v
	}
	if t := windowTokens(e.MaxInputTokens); t > 0 {
		pe.MaxInputTokens = &t
	}
	if t := windowTokens(e.MaxOutputTokens); t > 0 {
		pe.MaxOutputTokens = &t
	}
	pe.Provider = e.Provider
	pe.SupportsPromptCaching = e.SupportsPromptCaching
	var vars []*domain.PriceVariant
	seq := 1
	// priority/flex 的 cache 键与 above_* cache 键不映射（缓存走基础价）；
	// ultrafast 映射其基础 cache 键；两档 cache 差异为存量计费口径。
	if v := tierVariant(model, seq, "priority", e.InputCostPerTokenPriority, e.OutputCostPerTokenPriority, nil, nil); v != nil {
		vars = append(vars, v)
		seq++
	}
	if v := tierVariant(model, seq, "flex", e.InputCostPerTokenFlex, e.OutputCostPerTokenFlex, nil, nil); v != nil {
		vars = append(vars, v)
		seq++
	}
	// ultrafast 必须晚于 flex、先于通用 above_* 变体（resolver 按 seq 升序首中
	// 即停——长上下文档位不得被 above 截胡）；seq 顺延既有计数器，禁止硬编码。
	if v := tierVariant(model, seq, "ultrafast", e.InputCostPerTokenUltrafast, e.OutputCostPerTokenUltrafast, e.CacheReadInputTokenCostUltrafast, e.CacheCreationInputTokenCostUltrafast); v != nil {
		vars = append(vars, v)
		seq++
	}
	aboveMap := extractAboveAll(model, raw)
	type ab struct {
		n    int64
		vals [2]*int64
	}
	var abs []ab
	for n, v := range aboveMap {
		abs = append(abs, ab{n: n, vals: v})
	}
	for i := 0; i < len(abs); i++ {
		for j := i + 1; j < len(abs); j++ {
			if abs[j].n > abs[i].n {
				abs[i], abs[j] = abs[j], abs[i]
			}
		}
	}
	for _, a := range abs {
		nv := a.n * 1000
		vars = append(vars, &domain.PriceVariant{Model: model, Seq: seq, CtxMin: &nv, SetInputPerM: a.vals[0], SetOutputPerM: a.vals[1]})
		seq++
	}
	if e.ProviderSpecificEntry != nil && e.ProviderSpecificEntry.Fast != nil {
		v := e.ProviderSpecificEntry.Fast
		if !math.IsNaN(*v) && !math.IsInf(*v, 0) {
			f := *v * 1e4
			var m int
			if !(f >= 0 && f <= 100000) {
				m = 100000
			} else {
				m = int(math.Round(f))
			}
			st := "fast"
			vars = append(vars, &domain.PriceVariant{Model: model, Seq: seq, ServiceTier: &st, MultBP: &m})
			seq++
		}
	}
	return pe, vars, true
}

func extractAboveAll(model string, raw json.RawMessage) map[int64][2]*int64 {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	out := make(map[int64][2]*int64)
	for k, v := range m {
		var n int64
		var prefix string
		var idx int
		if strings.HasPrefix(k, "input_cost_per_token_above_") && strings.HasSuffix(k, "k_tokens") {
			prefix = "input_cost_per_token_above_"
			idx = 0
		} else if strings.HasPrefix(k, "output_cost_per_token_above_") && strings.HasSuffix(k, "k_tokens") {
			prefix = "output_cost_per_token_above_"
			idx = 1
		} else {
			continue
		}
		rest := k[len(prefix) : len(k)-len("k_tokens")]
		fmt.Sscanf(rest, "%d", &n)
		var f float64
		if json.Unmarshal(v, &f) != nil || f <= 0 {
			continue
		}
		milli := toMilliCentsPerMillion(f)
		arr := out[n]
		arr[idx] = &milli
		out[n] = arr
	}
	for n, a := range out {
		if a[0] == nil || a[1] == nil {
			delete(out, n)
		}
	}
	return out
}

func parseImagePriceEntry(model string, raw json.RawMessage) (*domain.PriceEntry, bool) {
	var e litellmEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, false
	}
	if e.Mode == nil || (*e.Mode != "image_generation" && *e.Mode != "image_edit") {
		return nil, false
	}
	if !validCost(e.InputCostPerImageToken) && !validCost(e.OutputCostPerImageToken) && !validCost(e.OutputCostPerImage) {
		return nil, false
	}
	pe := &domain.PriceEntry{Model: model, Mode: domain.PriceModeImage, Source: domain.PricingSourceLitellm, Raw: raw, Provider: e.Provider}
	if validCost(e.InputCostPerImageToken) {
		v := toMilliCentsPerMillion(*e.InputCostPerImageToken)
		pe.ImgInTokPerM = &v
	}
	if validCost(e.OutputCostPerImageToken) {
		v := toMilliCentsPerMillion(*e.OutputCostPerImageToken)
		pe.ImgOutTokPerM = &v
	}
	if validCost(e.OutputCostPerImage) {
		v := toMilliCentsPerImage(*e.OutputCostPerImage)
		pe.PricePerImage = &v
	}
	return pe, true
}

func parseFunctionPriceEntry(model string, raw json.RawMessage) (*domain.PriceEntry, bool) {
	var e litellmEntry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, false
	}
	if e.Mode == nil || *e.Mode != "search" {
		return nil, false
	}
	if !validCost(e.InputCostPerQuery) {
		return nil, false
	}
	v := toMilliCentsPerCall(*e.InputCostPerQuery)
	return &domain.PriceEntry{Model: model, Mode: domain.PriceModeCall, PricePerCall: &v, Provider: e.Provider, Source: domain.PricingSourceLitellm, Raw: raw}, true
}

func cacheCost(v *float64) *int64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 {
		return nil
	}
	m := toMilliCentsPerMillion(*v)
	return &m
}

func validCost(v *float64) bool {
	return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v > 0
}

// 三个价格换算器的量纲各不相同，混用即 1000×/1e4× 偏差（spec
// money-unit-scale §10-5）：
//
//	toMilliCentsPerMillion(perTokenUSD)   USD/token   → 单位/1M tokens
//	toMilliCentsPerImage(perImageUSD)     USD/张       → 单位/张
//	toMilliCentsPerCall(perQueryUSD)      USD/次       → 单位/次
//
// 「单位」= domain.MoneyUnitsPerUSD（1e-9 USD）。函数名里的 milli 是**历史命名**
// （旧单位「毫分」），返回值一律是新单位。
//
// 本包在 architecture allow 矩阵里只允许 import domain/pricingresult/service-errors/
// worker/logx（`internal/architecture/importgraph_test.go:527`），**不允许**
// import internal/httpface ⇒ 两个按单元价的换算器不能调 httpface.USDToUnits，
// 而是在这里用同一个常量做同一算式（系数唯一来源仍是 domain.MoneyUnitsPerUSD，
// 不存在第二个标度常量）。
func toMilliCentsPerMillion(perTokenUSD float64) int64 {
	// 价存「单位/1M tokens」：1e6 token × MoneyUnitsPerUSD 单位/USD。
	return int64(math.Round(perTokenUSD * float64(domain.MoneyUnitsPerUSD) * 1e6))
}

func toMilliCentsPerImage(perImageUSD float64) int64 {
	return int64(math.Round(perImageUSD * float64(domain.MoneyUnitsPerUSD)))
}

func toMilliCentsPerCall(perQueryUSD float64) int64 {
	return int64(math.Round(perQueryUSD * float64(domain.MoneyUnitsPerUSD)))
}

func windowTokens(v *float64) int64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 {
		return 0
	}
	if *v > float64(math.MaxInt64) {
		return 0
	}
	return int64(math.Round(*v))
}
