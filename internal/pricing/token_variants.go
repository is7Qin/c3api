// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package pricing

import (
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/is7qin/c3api/internal/domain"
)

var tokenTiers = [...]string{"priority", "flex", "ultrafast"}

const genericTier = len(tokenTiers) // 每个阈值的最后一格存通用报价

// 顺序为输入、输出、缓存读、缓存写；自动报价中 0 表示未发布，不含基底价。
type tokenQuote [4]int64

func tokenVariantKey(key string) (component, tier int, threshold int64, ok bool) {
	for i, prefix := range [...]string{
		"input_cost_per_token_", "output_cost_per_token_",
		"cache_read_input_token_cost_", "cache_creation_input_token_cost_",
	} {
		suffix, found := strings.CutPrefix(key, prefix)
		if !found {
			continue
		}
		if above, found := strings.CutPrefix(suffix, "above_"); found {
			digits, rest, found := strings.Cut(above, "k_tokens")
			if !found || digits == "" || digits[0] == '0' {
				break
			}
			n, err := strconv.ParseUint(digits, 10, 64)
			if err != nil || n > math.MaxInt64/1000 {
				break
			}
			threshold = int64(n) * 1000
			if rest == "" {
				return i, genericTier, threshold, true
			}
			suffix, found = strings.CutPrefix(rest, "_")
			if !found {
				break
			}
		}
		tier = slices.Index(tokenTiers[:], suffix)
		return i, tier, threshold, tier >= 0
	}
	return 0, 0, 0, false
}

func (q tokenQuote) withFallback(fallback tokenQuote) tokenQuote {
	for i := range q {
		if q[i] == 0 {
			q[i] = fallback[i]
		}
	}
	return q
}

func (q tokenQuote) variant(model, tier string, threshold int64) *domain.PriceVariant {
	set := func(i int) *int64 {
		if q[i] == 0 {
			return nil
		}
		return &q[i]
	}
	v := &domain.PriceVariant{
		Model: model, SetInputPerM: set(0), SetOutputPerM: set(1),
		SetCacheReadPerM: set(2), SetCacheCreationPerM: set(3),
	}
	if tier != "" {
		v.ServiceTier = &tier
	}
	if threshold != 0 {
		v.CtxMin = &threshold
	}
	return v
}

// tokenVariants 把稀疏报价编译为首中即停的规则。低阈值向高阈值逐分量继承，
// 通用报价只填空，不写回档位自身的报价，否则会遮住更高阈值的通用更新。
func tokenVariants(model string, raw json.RawMessage) []*domain.PriceVariant {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	cuts := make(map[int64][genericTier + 1]tokenQuote)
	for key, value := range fields {
		component, tier, threshold, ok := tokenVariantKey(key)
		if !ok {
			continue
		}
		price, err := strconv.ParseFloat(string(value), 64)
		units := roundedUnitsPerMillion(price)
		if err != nil || !(units > 0 && units < 1<<63) {
			continue
		}
		cut := cuts[threshold]
		cut[tier][component] = int64(units)
		cuts[threshold] = cut
	}

	plain := cuts[0]
	delete(cuts, 0)
	own, previous := plain, plain
	var generic tokenQuote
	var qualified [len(tokenTiers)][]*domain.PriceVariant
	var genericRows []*domain.PriceVariant
	for _, threshold := range slices.Sorted(maps.Keys(cuts)) {
		cut := cuts[threshold]
		if cut[genericTier] != (tokenQuote{}) {
			generic = cut[genericTier].withFallback(generic)
			genericRows = append(genericRows, generic.variant(model, "", threshold))
		}
		for i, tier := range tokenTiers {
			own[i] = cut[i].withFallback(own[i])
			if own[i] == (tokenQuote{}) {
				continue
			}
			effective := own[i].withFallback(generic)
			// 明确发布的组合即使同价也保留；只在继承价改变时合成额外组合。
			if cut[i] != (tokenQuote{}) || effective != previous[i] {
				qualified[i] = append(qualified[i], effective.variant(model, tier, threshold))
				previous[i] = effective
			}
		}
	}

	var vars []*domain.PriceVariant
	for _, rows := range qualified {
		slices.Reverse(rows)
		vars = append(vars, rows...)
	}
	for i, tier := range tokenTiers {
		if plain[i] != (tokenQuote{}) {
			vars = append(vars, plain[i].variant(model, tier, 0))
		}
	}
	slices.Reverse(genericRows)
	vars = append(vars, genericRows...)
	for i, v := range vars {
		v.Seq = i + 1
	}
	return vars
}
