// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	bpssdk "github.com/is7Qin/bps-sdk"
	bpsredis "github.com/is7Qin/bps-sdk/redisstore"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

// BPSClientTable accepts membership only from the scheduler. Auth and data
// clients are lazy; preparing a request never authorizes or replaces a route.
type BPSClientTable struct {
	pool       *egress.Pool
	mu         sync.Mutex
	appliedGen uint64
	accounts   map[int64]*bpsAccount                // nil after shutdown
	draining   map[domain.BPSMemberView]*bpsAccount // not in Accounts or probe authority
	owners     map[bpsredis.Owner]*bpsOwner
}

type bpsVersion struct{ revision, failureEpoch, authEpoch int64 }

func (v bpsVersion) ownerRevision() int64 {
	if v.authEpoch == 0 {
		return v.revision
	}
	return v.authEpoch
}

type bpsAccount struct {
	id      int64
	gen     uint64 // batch.Gen that installed this member; unchanged on reissue
	member  domain.BPSMember
	version bpsVersion
	exits   []*egress.Client
	slots   []bpsSlot // parallel to exits; only an uninterrupted exit shares buckets
	one     [1]bpsSlot
	*bpsBinding
	activated *uint64 // shared by overlapping declarations of one persistent Owner, under table.mu

	// A lone registration needs no separate allocations. Move these values
	// off the account before sharing, never pass an interior pointer on.
	localBinding   bpsBinding
	localActivated uint64
}

// Continuity is decided at install, even if neither member has borrowed yet.
// The actual SDK handles and buckets remain lazy.
type bpsBinding struct {
	start   uint64 // installation of the first member sharing this Auth
	refs    int
	refresh *egress.Client
	owner   *bpsOwner
	entry   *bpsEntry
}

// Keep unshared exits together. On the first overlap move just that exit's
// buckets to an independent cell; a successor must not pin its predecessor.
type bpsSlot struct {
	local  bpsExit
	shared *bpsSharedExit
}

type bpsExit struct{ clients map[bpsClientKey]*bpsBucket }

type bpsSharedExit struct {
	bpsExit
	refs int
}

func (s *bpsSlot) buckets() *bpsExit {
	if s.shared != nil {
		return &s.shared.bpsExit
	}
	return &s.local
}

func (s *bpsSlot) share() *bpsSharedExit {
	if s.shared == nil {
		s.shared = &bpsSharedExit{bpsExit: s.local, refs: 1}
		s.local = bpsExit{}
	}
	s.shared.refs++
	return s.shared
}

// One coordinator per persistent Owner, including across removal/re-addition
// while an old client still has an outstanding refresh.
type bpsOwner struct {
	key     bpsredis.Owner
	refresh bpssdk.RefreshOwner
	refs    int // binding + each non-drained bucket, under table.mu
}

type bpsEntry struct {
	auth                           *bpssdk.TokenAuth
	upstream, initialAT, initialRT string
	primary                        atomic.Pointer[egress.Client]
}

type bpsClientKey struct {
	profile   string
	transport BPSTransport
}

type bpsBucket struct {
	client *bpssdk.Client
	owner  *bpsOwner
	refs   atomic.Int64 // table membership + prepared handles
}

func NewBPSClientTable(pool *egress.Pool) *BPSClientTable {
	return &BPSClientTable{pool: pool, accounts: make(map[int64]*bpsAccount), owners: make(map[bpsredis.Owner]*bpsOwner)}
}

func (t *BPSClientTable) Accounts() []int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make([]int64, 0, len(t.accounts))
	for id := range t.accounts {
		ids = append(ids, id)
	}
	return ids
}

func (c *bpsAccount) slot(eg *egress.Client) *bpsSlot {
	// The refresh primary is required even for requests using a backup.
	if c == nil || c.exits[0].Detached() || eg.Detached() {
		return nil
	}
	if i := slices.Index(c.exits, eg); i >= 0 {
		return &c.slots[i]
	}
	return nil
}

func (c *bpsAccount) exit(eg *egress.Client) *bpsExit {
	if s := c.slot(eg); s != nil {
		return s.buckets()
	}
	return nil
}

// Validate all declared exits before changing any membership. Lookup must not
// recreate a missing pool entry or substitute a new client with the same key.
func (t *BPSClientTable) validExits(d *domain.AccountResourceDirective) bool {
	n := len(d.BPSClients)
	if d.Member != nil && (n == 0 || d.Member.Closed()) {
		return false
	}
	if d.Action != domain.ResourceRetain {
		return d.Action == domain.ResourceDelete && n == 0
	}
	if n == 0 {
		return true // Keep alone grants no BPS membership.
	}
	if !d.PrimaryOK || t.pool == nil || len(d.Keep) < n || d.Keep[0].Key != d.Primary {
		return false
	}
	// Only an auxiliary direct key may follow the ordered business exits.
	var direct domain.EgressResourceKey
	if len(d.Keep) != n && (len(d.Keep) != n+1 || d.Keep[n].Key != direct || d.Primary == direct) {
		return false
	}
	for i, eg := range d.BPSClients {
		key := d.Keep[i].Key
		if n > 1 && key == direct || eg == nil || eg.HTTP() == nil || eg.HTTP().Transport == nil {
			return false
		}
		if current, ok := t.pool.Lookup(key); !ok || current != eg || eg.Detached() {
			return false
		}
	}
	return true
}

func (t *BPSClientTable) ApplyBatch(batch domain.ResourceBatch) domain.ResourceApplyStatus {
	if t == nil {
		return domain.ResourceClosed
	}
	t.mu.Lock()
	if t.accounts == nil {
		t.mu.Unlock()
		return domain.ResourceClosed
	}
	if batch.Gen <= t.appliedGen {
		t.mu.Unlock()
		return domain.ResourceSuperseded
	}
	members := 0
	for i := range batch.Directives {
		d := &batch.Directives[i]
		if !t.validExits(d) {
			t.mu.Unlock()
			return domain.ResourceFailed
		}
		if len(d.BPSClients) > 0 {
			members++
		}
	}
	for _, m := range batch.RetireMembers {
		if m == nil || !m.Closed() {
			t.mu.Unlock()
			return domain.ResourceFailed
		}
	}
	if len(t.accounts) == 0 && members > 0 {
		t.accounts = make(map[int64]*bpsAccount, members)
	}
	var dropped bpsReclaim
	for i := range batch.Directives {
		d := &batch.Directives[i]
		old := t.accounts[d.AccountID]
		v := bpsVersion{d.IdentityRevision, d.FailureEpoch, d.BPSAuthEpoch}
		if old != nil && old.member == d.Member && old.version == v && slices.Equal(old.exits, d.BPSClients) {
			continue
		}
		if len(d.BPSClients) != 0 {
			c := &bpsAccount{id: d.AccountID, gen: batch.Gen, member: d.Member, version: v,
				exits: d.BPSClients}
			c.activated = &c.localActivated
			c.bind(old, d, t.appliedGen)
			t.accounts[d.AccountID] = c
		} else if old != nil {
			delete(t.accounts, d.AccountID)
		}
		if old == nil {
			continue
		}
		if old.member == nil {
			t.dropAccountLocked(old, &dropped)
		} else {
			if t.draining == nil {
				t.draining = make(map[domain.BPSMemberView]*bpsAccount)
			}
			t.draining[old.member] = old
		}
	}
	t.appliedGen = batch.Gen
	for _, m := range batch.RetireMembers {
		if c := t.draining[m]; c != nil {
			delete(t.draining, m)
			t.dropAccountLocked(c, &dropped)
		}
	}
	// Without a current member, the newest surviving member sets the shared
	// Auth's refresh route. RoundTrip reads without mu, so publish only winners.
	latest := make(map[*bpsBinding]*bpsAccount)
	for _, c := range t.draining {
		cur := t.accounts[c.id]
		// All surviving declarations with this Owner already share the same
		// watermark. Attach a new one before it can construct an SDK Auth.
		if cur != nil && cur.version.ownerRevision() == c.version.ownerRevision() {
			if c.activated == &c.localActivated {
				activated := c.localActivated
				c.activated = &activated
			}
			cur.activated = c.activated
		}
		if cur != nil && cur.bpsBinding == c.bpsBinding {
			continue
		}
		if prev := latest[c.bpsBinding]; prev == nil || prev.gen < c.gen {
			latest[c.bpsBinding] = c
		}
	}
	for b, c := range latest {
		b.setPrimary(c.exits[0])
	}
	t.mu.Unlock()
	_ = t.releaseAll(dropped)
	return domain.ResourceInstalled
}

// Since fences an intervening removal even when its apply was skipped and an
// outstanding borrower kept the physical client alive. Direct is auxiliary in
// Keep: two distinct managed members cannot share a continuous direct exit.
func (c *bpsAccount) bind(old *bpsAccount, d *domain.AccountResourceDirective, applied uint64) {
	if c.slots != nil {
		clear(c.slots) // rebuilding after a fatal
	} else if len(c.exits) == 1 {
		c.slots = c.one[:]
	} else {
		c.slots = make([]bpsSlot, len(c.exits))
	}
	continuous := false
	if old != nil && c.version == old.version {
		for i, eg := range c.exits {
			kept := d.Keep[i]
			if c.member != nil && (kept.Since > applied || kept.Key == (domain.EgressResourceKey{})) {
				continue
			}
			if prev := old.slot(eg); prev != nil {
				c.slots[i].shared = prev.share()
				continuous = true
			}
		}
	}
	if continuous {
		if old.bpsBinding == &old.localBinding {
			binding := old.localBinding
			old.localBinding = bpsBinding{}
			old.bpsBinding = &binding
		}
		c.bpsBinding = old.bpsBinding
	} else {
		c.localBinding = bpsBinding{start: c.gen}
		c.bpsBinding = &c.localBinding
	}
	c.bpsBinding.refs++
	c.setPrimary(c.exits[0])
}

func (b *bpsBinding) setPrimary(eg *egress.Client) {
	if b.refresh != eg {
		b.refresh = eg
		if b.entry != nil {
			b.entry.primary.Store(eg)
		}
	}
}

// ProbeEgress only projects the current primary. Prepare rechecks the handle
// and the frozen versions under the same lock used to borrow the data client.
func (a *BPS) ProbeEgress(accountID int64, expected egress.Spec) *egress.Client {
	t := a.table
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.accounts[accountID]; c != nil && (c.member == nil || !c.member.Closed()) && !c.exits[0].Detached() && c.exits[0].Spec == expected {
		return c.exits[0]
	}
	return nil
}

// RoundTrip reads the refresh route once. A concurrent switch affects only
// subsequent refreshes, never the in-flight HTTP transport.
func (e *bpsEntry) RoundTrip(req *http.Request) (*http.Response, error) {
	eg := e.primary.Load()
	if eg == nil || eg.HTTP().Transport == nil {
		return nil, ErrBPSEgressRequired
	}
	return eg.HTTP().Transport.RoundTrip(req)
}

func (a *BPS) borrow(p *BPSPrepared, cred domain.AccountCredential, profileHash string, loan domain.BPSLoan) (err error) {
	t := a.table
	t.mu.Lock()
	defer func() {
		if err != nil && p.member != nil {
			p.member.Release()
		}
		t.mu.Unlock()
	}()
	c := t.accounts[p.accountID]
	version := bpsVersion{p.identityRevision, p.failureEpoch, cred.BPSAuthEpoch}
	if loan != nil {
		m, gen, ok := loan.BPSReservation()
		if !ok || p.probe || m == nil || gen == 0 || gen != cred.ResourceGeneration {
			return ErrBPSLoanMismatch
		}
		if c == nil || c.member != m {
			c = t.draining[m]
		}
	}
	slot := c.exit(p.egress)
	if loan != nil {
		if slot == nil || c.id != p.accountID || c.version != version {
			return ErrBPSLoanMismatch
		}
	} else {
		if slot == nil || p.probe && p.egress != c.exits[0] {
			return ErrBPSEgressRequired
		}
		if c.version != version {
			return ErrBPSIdentityMismatch
		}
	}
	if c.member != nil {
		// Close takes over the provisional hold only on success.
		c.member.Retain()
		p.member = c.member
		if loan != nil {
			if !loan.MatchesBPS(cred, p.egress) {
				return ErrBPSLoanMismatch
			}
		} else if c.member.Closed() {
			return ErrBPSEgressRequired
		}
	}
	// NewTokenAuth with WithRefreshOwner revokes the previous SDK handle.
	// Installation alone does not: only a successful activation fences older,
	// independent bindings, even after the winning binding has been reclaimed.
	if c.start < *c.activated {
		return ErrBPSLoanMismatch
	}
	e := c.entry
	if e == nil || e.auth == nil {
		if c.owner == nil {
			key := bpsredis.Owner{ID: strconv.FormatInt(p.accountID, 10), Revision: c.version.ownerRevision()}
			owner := t.owners[key]
			if owner == nil {
				owner = &bpsOwner{key: key}
				t.owners[key] = owner
			}
			owner.refs++
			c.owner = owner
		}
		store, err := a.redisStore.ForOwner(c.owner.key)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBPSStoreUnavailable, err)
		}
		e = &bpsEntry{upstream: cred.CodexAccountID, initialAT: cred.OAuthToken, initialRT: cred.OAuthRefreshToken}
		e.primary.Store(c.refresh)
		// Even a construction failure needs a handle for the fatal fence.
		c.entry, p.entry = e, e
		e.auth, err = bpssdk.NewTokenAuth(e.initialAT, e.initialRT, e.upstream, "", store,
			bpssdk.WithRefreshOwner(&c.owner.refresh), bpssdk.WithAuthHTTPTransport(e))
		if err != nil {
			return err
		}
		*c.activated = c.start
	} else if e.upstream != cred.CodexAccountID || e.initialAT != cred.OAuthToken || e.initialRT != cred.OAuthRefreshToken {
		// New login material requires a new runtime version, not a request-side swap.
		return ErrBPSIdentityMismatch
	}
	p.entry = e
	key := bpsClientKey{profileHash, p.transport}
	b := slot.clients[key]
	if b == nil {
		transport, idle := bpssdk.TransportHTTP, 0
		if p.transport == BPSTransportWS {
			// The same WS bucket can be created by an unkeyed call or a probe first.
			transport, idle = bpssdk.TransportWS, 2
		}
		client, err := bpssdk.NewClient(e.auth, bpssdk.WithEndpoint(domain.BPSDefaultEndpoint),
			bpssdk.WithDeviceProfileJSON(p.profile), bpssdk.WithHTTPClient(p.egress.HTTP()),
			bpssdk.WithUnboundedConcurrency(), bpssdk.WithRequestBudget(bpssdk.Budget{MaxRequests: -1}),
			bpssdk.WithRawResponse(true), bpssdk.WithResponsesTransport(transport), bpssdk.WithWSConnCache(idle))
		if err != nil {
			return err
		}
		b = &bpsBucket{client: client, owner: c.owner}
		b.refs.Store(1)
		b.owner.refs++
		if slot.clients == nil {
			slot.clients = make(map[bpsClientKey]*bpsBucket)
		}
		slot.clients[key] = b
	}
	b.refs.Add(1)
	p.bucket, p.client = b, b.client
	return nil
}

// Detach under the table lock; run SDK retirement and client closes outside it.
type bpsReclaim struct {
	auths   []*bpssdk.TokenAuth
	buckets []*bpsBucket
}

func (t *BPSClientTable) dropAccountLocked(c *bpsAccount, dropped *bpsReclaim) {
	for i := range c.slots {
		s := &c.slots[i]
		if s.shared != nil {
			s.shared.refs--
			if s.shared.refs != 0 {
				continue
			}
		}
		exit := s.buckets()
		for _, b := range exit.clients {
			dropped.buckets = append(dropped.buckets, b)
		}
		exit.clients = nil
	}
	c.bpsBinding.refs--
	if c.bpsBinding.refs != 0 {
		return
	}
	if e := c.entry; e != nil {
		if e.auth != nil {
			dropped.auths = append(dropped.auths, e.auth)
		}
		e.primary.Store(nil)
	}
	if c.owner != nil {
		t.dropOwnerLocked(c.owner)
	}
}

func (p *BPSPrepared) report(err error) {
	if p.probe || p.entry == nil || !IsBPSAccountFatal(err) {
		return
	}
	t := p.adapter.table
	t.mu.Lock()
	c := t.accounts[p.accountID]
	if c == nil || c.member != p.member || c.member != nil && c.member.Closed() || c.entry != p.entry ||
		c.version.revision != p.identityRevision || c.version.failureEpoch != p.failureEpoch {
		t.mu.Unlock()
		return
	}
	var dropped bpsReclaim
	t.dropAccountLocked(c, &dropped)
	c.bind(nil, nil, 0) // only the current member may rebuild after this fatal
	t.mu.Unlock()
	_ = t.releaseAll(dropped)
	if failure := p.adapter.failure; failure != nil {
		failure(CredentialFailure{AccountID: p.accountID, SourceRevision: p.identityRevision, SourceFailureEpoch: p.failureEpoch, Cause: err})
	}
}

func (t *BPSClientTable) dropOwnerLocked(o *bpsOwner) {
	o.refs--
	if o.refs == 0 {
		delete(t.owners, o.key)
	}
}

func (t *BPSClientTable) release(b *bpsBucket) error {
	if b.refs.Add(-1) != 0 {
		return nil
	}
	t.mu.Lock()
	t.dropOwnerLocked(b.owner)
	t.mu.Unlock()
	return b.client.Close()
}

func (t *BPSClientTable) releaseAll(dropped bpsReclaim) error {
	for _, auth := range dropped.auths {
		auth.Retire()
	}
	var first error
	for _, b := range dropped.buckets {
		if err := t.release(b); first == nil {
			first = err
		}
	}
	return first
}

func (p *BPSPrepared) Close() error {
	if p == nil || p.closed.Swap(true) {
		return nil
	}
	err := p.adapter.table.release(p.bucket)
	if p.member != nil {
		p.member.Release()
	}
	return err
}

func (a *BPS) Close() error {
	if a == nil || a.table == nil {
		return nil
	}
	t := a.table
	t.mu.Lock()
	var dropped bpsReclaim
	for _, c := range t.accounts {
		t.dropAccountLocked(c, &dropped)
	}
	for _, c := range t.draining {
		t.dropAccountLocked(c, &dropped)
	}
	t.accounts, t.draining = nil, nil
	t.mu.Unlock()
	return t.releaseAll(dropped)
}
