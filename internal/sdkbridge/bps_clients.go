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
	accounts   map[int64]*bpsAccount // nil after shutdown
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
	version bpsVersion
	primary *egress.Client
	others  []*egress.Client
	owner   *bpsOwner
	entry   *bpsEntry
}

// One coordinator per persistent Owner, including across removal/re-addition
// while an old client still has an outstanding refresh.
type bpsOwner struct {
	key     bpsredis.Owner
	refresh bpssdk.RefreshOwner
	refs    int // account + each non-drained bucket, under table.mu
}

type bpsEntry struct {
	auth                           *bpssdk.TokenAuth
	upstream, initialAT, initialRT string
	primary                        atomic.Pointer[egress.Client]
	clients                        map[bpsClientKey]*bpsBucket
}

// Each pointer is the exact client resolved by the batch for one resource
// key. A pool detach and recreation of that key cannot revive the old client.
type bpsClientKey struct {
	egress    *egress.Client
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

func (c *bpsAccount) allows(eg *egress.Client) bool {
	return c.primary == eg || slices.Contains(c.others, eg)
}

func (t *BPSClientTable) ApplyBatch(batch domain.ResourceBatch) {
	t.mu.Lock()
	if t.accounts == nil || batch.Gen <= t.appliedGen {
		t.mu.Unlock()
		return
	}
	t.appliedGen = batch.Gen
	var dropped []*bpsBucket
	for _, d := range batch.Directives {
		c := t.accounts[d.AccountID]
		var primary *egress.Client
		var others []*egress.Client
		if d.Action == domain.ResourceRetain && d.PrimaryOK {
			for _, member := range d.Keep {
				key := member.Key
				if key == d.Primary {
					primary, _ = t.pool.Lookup(key)
				} else if key != (domain.EgressResourceKey{}) { // auxiliary direct is never a business route
					if eg, ok := t.pool.Lookup(key); ok {
						others = append(others, eg)
					}
				}
			}
		}
		v := bpsVersion{d.IdentityRevision, d.FailureEpoch, d.BPSAuthEpoch}
		if c != nil && (primary == nil || c.version != v) {
			dropped = c.retire(dropped)
			if c.owner != nil && (primary == nil || c.version.ownerRevision() != v.ownerRevision()) {
				t.dropOwnerLocked(c.owner)
				c.owner = nil
			}
		}
		if primary == nil {
			delete(t.accounts, d.AccountID)
			continue
		}
		if c == nil {
			c = &bpsAccount{}
			t.accounts[d.AccountID] = c
		}
		c.version, c.primary, c.others = v, primary, others
		if e := c.entry; e != nil {
			e.primary.Store(primary)
			for key, b := range e.clients {
				if !c.allows(key.egress) {
					delete(e.clients, key)
					dropped = append(dropped, b)
				}
			}
		}
	}
	t.mu.Unlock()
	_ = t.releaseAll(dropped)
}

// ProbeEgress only projects the current primary. Prepare rechecks the handle
// and the frozen versions under the same lock used to borrow the data client.
func (a *BPS) ProbeEgress(accountID int64, expected egress.Spec) *egress.Client {
	t := a.table
	t.mu.Lock()
	defer t.mu.Unlock()
	if c := t.accounts[accountID]; c != nil && c.primary.Spec == expected {
		return c.primary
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

func (a *BPS) borrow(p *BPSPrepared, cred domain.AccountCredential, profileHash string) error {
	t := a.table
	t.mu.Lock()
	defer t.mu.Unlock()
	c := t.accounts[p.accountID]
	if c == nil || !c.allows(p.egress) || (p.probe && p.egress != c.primary) {
		return ErrBPSEgressRequired
	}
	if c.version != (bpsVersion{p.identityRevision, p.failureEpoch, cred.BPSAuthEpoch}) {
		return ErrBPSIdentityMismatch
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
		e.primary.Store(c.primary)
		// Even a construction failure needs a handle for the fatal fence.
		c.entry, p.entry = e, e
		e.auth, err = bpssdk.NewTokenAuth(e.initialAT, e.initialRT, e.upstream, "", store,
			bpssdk.WithRefreshOwner(&c.owner.refresh), bpssdk.WithAuthHTTPTransport(e))
		if err != nil {
			return err
		}
		e.clients = make(map[bpsClientKey]*bpsBucket)
	} else if e.upstream != cred.CodexAccountID || e.initialAT != cred.OAuthToken || e.initialRT != cred.OAuthRefreshToken {
		// New login material requires a new runtime version, not a request-side swap.
		return ErrBPSIdentityMismatch
	}
	p.entry = e
	key := bpsClientKey{p.egress, profileHash, p.transport}
	b := e.clients[key]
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
		e.clients[key] = b
	}
	b.refs.Add(1)
	p.bucket, p.client = b, b.client
	return nil
}

// retire detaches the runtime entry while holding the table lock. Retire is
// non-blocking: the SDK lets a started refresh finish its CAS.
func (c *bpsAccount) retire(dropped []*bpsBucket) []*bpsBucket {
	if e := c.entry; e != nil {
		c.entry = nil
		if e.auth != nil {
			e.auth.Retire()
		}
		e.primary.Store(nil)
		for _, b := range e.clients {
			dropped = append(dropped, b)
		}
		e.clients = nil
	}
	return dropped
}

func (p *BPSPrepared) report(err error) {
	if p.probe || p.entry == nil || !IsBPSAccountFatal(err) {
		return
	}
	t := p.adapter.table
	t.mu.Lock()
	c := t.accounts[p.accountID]
	if c == nil || c.entry != p.entry || c.version.revision != p.identityRevision || c.version.failureEpoch != p.failureEpoch {
		t.mu.Unlock()
		return
	}
	dropped := c.retire(nil) // detaching this exact handle also deduplicates sibling reports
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

func (t *BPSClientTable) releaseAll(buckets []*bpsBucket) error {
	var first error
	for _, b := range buckets {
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
	return p.adapter.table.release(p.bucket)
}

func (a *BPS) Close() error {
	if a == nil || a.table == nil {
		return nil
	}
	t := a.table
	t.mu.Lock()
	var dropped []*bpsBucket
	for _, c := range t.accounts {
		dropped = c.retire(dropped)
		if c.owner != nil {
			t.dropOwnerLocked(c.owner)
		}
	}
	t.accounts = nil
	t.mu.Unlock()
	return t.releaseAll(dropped)
}
