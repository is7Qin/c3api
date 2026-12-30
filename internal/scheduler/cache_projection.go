// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"math/bits"
	"sort"
)

// affinityProjection is private to one immutable lane order. The static ring
// remains shared, including its non-serving domains. At 32 vnodes/domain the
// ring cap bounds both domain numbers (32768) and word numbers (16384), not
// the number of accounts in one domain, so only positions need full ints.
type affinityProjection struct {
	first, next []int    // domain -> first rank -> next rank, one-based (0 = end)
	domains     []uint16 // indexed by Primary or, for cold samples, Explore.Ordered
	words       []uint64 // eligible bits in shared Nodes order; nil = all eligible
	after       []uint16 // next nonempty word, including wrap
}

func (d *RouteDecision) servingCandidates() []CompiledCandidate {
	if len(d.Primary) != 0 {
		return d.Primary
	}
	return d.Explore.Ordered
}

// compileAffinityProjection runs after lane validation. Iterate backwards to
// link siblings in rank order without per-domain lists or tail pointers.
func compileAffinityProjection(d *RouteDecision) (*affinityProjection, error) {
	r := d.CacheDomainRing
	candidates := d.servingCandidates()
	if len(d.Primary) == 0 && len(d.Explore.Fallback) != len(candidates) {
		return nil, &InvalidRouteDecisionError{Field: "explore.fallback"}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	p := &affinityProjection{
		first:   make([]int, len(r.Domains)),
		next:    make([]int, len(candidates)),
		domains: make([]uint16, len(candidates)),
	}
	active := 0
	for pos := len(candidates) - 1; pos >= 0; pos-- {
		idx := pos
		if len(d.Primary) == 0 {
			idx = int(d.Explore.Fallback[pos])
		}
		id := candidates[idx].AccountID
		domain := d.accountDomainIndex(id)
		if domain < 0 {
			return nil, &InvalidRouteDecisionError{Field: "cache_domain_accounts", Index: idx, AccountID: id}
		}
		if p.first[domain] == 0 {
			active++
		}
		p.domains[idx] = uint16(domain)
		p.next[pos], p.first[domain] = p.first[domain], pos+1
	}
	if active == len(r.Domains) {
		return p, nil
	}
	// Only the compiler needs a name set. Populate backwards so successor
	// starts at the first active word when we wrap past the final word.
	serving := make(map[string]bool, active)
	for i, rank := range p.first {
		if rank != 0 {
			serving[r.Domains[i]] = true
		}
	}
	p.words = make([]uint64, (len(r.Nodes)+63)/64)
	p.after = make([]uint16, len(p.words))
	var successor uint16
	for i := len(r.Nodes) - 1; i >= 0; i-- {
		if serving[r.Nodes[i].Domain] {
			p.words[i/64] |= 1 << (i % 64)
			successor = uint16(i / 64)
		}
	}
	for i := len(p.words) - 1; i >= 0; i-- {
		p.after[i] = successor
		if p.words[i] != 0 {
			successor = uint16(i)
		}
	}
	return p, nil
}

func (r CacheDomainRing) domainIndex(name string) int {
	i := sort.Search(len(r.Domains), func(i int) bool { return r.Domains[i] >= name })
	if i == len(r.Domains) || r.Domains[i] != name {
		return -1
	}
	return i
}

func (d *RouteDecision) accountDomainIndex(id int64) int {
	name, ok := cacheDomainAccountDomain(d.CacheDomainAccounts, id)
	if !ok {
		return -1
	}
	return d.CacheDomainRing.domainIndex(name)
}

// Invalidation of a copied decision also invalidates the old order's index.
func (d *RouteDecision) affinityIndex() *affinityProjection {
	if !d.validated {
		return nil
	}
	return d.affinity
}

func (d *RouteDecision) preferredDomain(hash uint64) (int, bool) {
	r := d.CacheDomainRing
	if len(r.Nodes) == 0 || len(d.servingCandidates()) == 0 {
		return -1, false
	}
	i := r.lookupIndex(hash)
	if p := d.affinityIndex(); p != nil {
		if p.words != nil {
			word := i / 64
			available := p.words[word] & (^uint64(0) << (i % 64))
			if available == 0 {
				word = int(p.after[word])
				available = p.words[word]
			}
			i = word*64 + bits.TrailingZeros64(available)
		}
		domain := r.domainIndex(r.Nodes[i].Domain)
		return domain, domain >= 0
	}
	// Unvalidated clones and hand-built decisions have no trusted projection.
	// Cold samples come from Ordered, even when a fixture omits fallback ranks.
	if len(d.CacheDomainAccounts) == 0 {
		return -1, false
	}
	candidates := d.servingCandidates()
	for range r.Nodes {
		for pos := range candidates {
			name, ok := cacheDomainAccountDomain(d.CacheDomainAccounts, candidates[pos].AccountID)
			if ok && name == r.Nodes[i].Domain {
				domain := r.domainIndex(name)
				return domain, domain >= 0
			}
		}
		i = (i + 1) % len(r.Nodes)
	}
	return -1, false
}

func (d *RouteDecision) firstInDomain(domain int) int {
	if domain < 0 || domain >= len(d.CacheDomainRing.Domains) {
		return -1
	}
	if p := d.affinityIndex(); p != nil {
		return p.first[domain] - 1
	}
	return d.scanDomain(domain, 0)
}

func (d *RouteDecision) nextInDomain(pos int) int {
	if p := d.affinityIndex(); p != nil {
		if pos < 0 || pos >= len(p.next) {
			return -1
		}
		return p.next[pos] - 1
	}
	return d.scanDomain(d.servingDomain(pos), pos+1)
}

func (d *RouteDecision) scanDomain(domain, start int) int {
	n := len(d.Primary)
	if n == 0 {
		n = len(d.Explore.Fallback)
	}
	for i := start; domain >= 0 && i < n; i++ {
		if d.servingDomain(i) == domain {
			return i
		}
	}
	return -1
}

// Serving ranks are Primary positions or, on cold routes, Fallback positions.
func (d *RouteDecision) servingDomain(pos int) int {
	if len(d.Primary) == 0 {
		if pos < 0 || pos >= len(d.Explore.Fallback) {
			return -1
		}
		return d.exploreDomain(int(d.Explore.Fallback[pos]))
	}
	if pos < 0 || pos >= len(d.Primary) {
		return -1
	}
	if p := d.affinityIndex(); p != nil {
		return int(p.domains[pos])
	}
	return d.accountDomainIndex(d.Primary[pos].AccountID)
}

func (d *RouteDecision) exploreDomain(ordered int) int {
	if len(d.Primary) != 0 || ordered < 0 || ordered >= len(d.Explore.Ordered) {
		return -1
	}
	if p := d.affinityIndex(); p != nil {
		return int(p.domains[ordered])
	}
	return d.accountDomainIndex(d.Explore.Ordered[ordered].AccountID)
}
