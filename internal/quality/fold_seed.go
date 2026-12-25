// SPDX-License-Identifier: AGPL-3.0-or-later
package quality

import (
	"errors"

	"github.com/is7qin/c3api/internal/domain"
)

// foldSeed carries one edge from the FoldChain request walk to makeFact.
type foldSeed struct {
	route       domain.RouteClassIDVal
	accountID   int64
	prevAccount int64
	generation  int64
	ordinal     uint8
	lane        string
	outcome     string
	prevOutcome string
	transition  string
	terminal    bool
	hasPrev     bool
}

// makeFact packs a seed using the codebooks in fold_fact.go. FoldChain leaves
// transition empty to derive initial, retry or failover from the ordinal and
// previous account. Test rows supply an explicit transition, validated against
// the same codebook.
func makeFact(seed foldSeed, bucket int64) (attemptFact, error) {
	laneCode, ok := foldLaneCode(seed.lane)
	if !ok {
		return attemptFact{}, errors.New("fold: unknown lane")
	}
	outcomeCode, ok := foldOutcomeCode(seed.outcome)
	if !ok {
		return attemptFact{}, errors.New("fold: unknown outcome")
	}
	var prevCode uint8
	hasPrevOutcome := seed.prevOutcome != ""
	if hasPrevOutcome {
		var ok bool
		prevCode, ok = foldOutcomeCode(seed.prevOutcome)
		if !ok {
			return attemptFact{}, errors.New("fold: unknown previous outcome")
		}
	}
	var transition uint8
	if seed.transition == "" {
		if seed.ordinal == 1 {
			transition = foldTransitionInit
		} else if seed.hasPrev && seed.prevAccount == seed.accountID {
			transition = foldTransitionRetry
		} else {
			transition = foldTransitionFailover
		}
	} else {
		var ok bool
		transition, ok = foldTransitionCode(seed.transition)
		if !ok {
			return attemptFact{}, errors.New("fold: unknown transition")
		}
	}
	if seed.ordinal == 0 || seed.ordinal > foldMaxOrdinal {
		return attemptFact{}, errors.New("fold: ordinal out of bounds")
	}
	return canonicalFact(attemptFact{
		route:           seed.route,
		accountID:       seed.accountID,
		prevAccount:     seed.prevAccount,
		generation:      seed.generation,
		minuteBucket:    bucket,
		ordinal:         seed.ordinal,
		lane:            laneCode,
		outcome:         outcomeCode,
		prevOutcome:     prevCode,
		transition:      transition,
		identityVersion: domain.RoutingIdentityVersion,
		isTerminal:      seed.terminal,
		hasPrev:         seed.hasPrev,
		hasPrevOutcome:  hasPrevOutcome,
	}), nil
}
