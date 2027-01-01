// SPDX-License-Identifier: AGPL-3.0-or-later
package sdkbridge

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	bpssdk "github.com/is7Qin/bps-sdk"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/pkg/egress"
)

// Controlled scheduler end of the table protocol. The composition tests use
// the actual private lease; here we can also observe each independent hold.
type drainMember struct {
	closed atomic.Bool
	refs   atomic.Int64
}

func (m *drainMember) Closed() bool { return m.closed.Load() }
func (m *drainMember) Retain()      { m.refs.Add(1) }
func (m *drainMember) Release()     { m.refs.Add(-1) }

func managedBPS(cred domain.AccountCredential, exits ...*egress.Client) (domain.AccountResourceDirective, *drainMember) {
	d := bpsRetain(cred, exits...)
	m := new(drainMember)
	d.Member = m
	return d, m
}

type drainLoan struct {
	m     *drainMember
	match func() bool
}

func (l drainLoan) BPSReservation() (domain.BPSMemberView, uint64, bool)     { return l.m, 1, true }
func (l drainLoan) MatchesBPS(domain.AccountCredential, *egress.Client) bool { return l.match() }

func TestReentryBPSInstallExits(t *testing.T) {
	pool, x, y := bpsTestPool()
	z := pool.For(egress.Spec{Scheme: "http", Host: "127.0.0.1", Port: 8003})
	_, _, foreign := bpsTestPool() // same backup spec, not the registered object
	direct := pool.Direct()
	cred := bpsCredential(t)
	good, _ := managedBPS(cred, x, y)
	peer := cred
	peer.AccountID++
	first := bpsRetain(peer, direct)
	rdb := bpsRedisClient(t)
	for _, tc := range []struct {
		name    string
		clients []*egress.Client
		keep    []domain.RetainedEgress
	}{
		{"wrong_backup", []*egress.Client{x, z}, good.Keep},
		{"missing_backup", good.BPSClients[:1], good.Keep},
		{"missing_key", good.BPSClients, good.Keep[:1]},
		{"reissued_wrong_key", good.BPSClients, bpsRetain(cred, x, z).Keep},
		{"foreign_backup", []*egress.Client{x, foreign}, good.Keep},
		{"auxiliary_direct", []*egress.Client{x, direct}, bpsRetain(cred, x).Keep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := configuredBPS(t, rdb, pool, nil, first, good)
			old := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
			bad := good
			bad.BPSClients, bad.Keep = tc.clients, tc.keep
			batch := domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{
				{AccountID: peer.AccountID, Action: domain.ResourceDelete}, bad,
			}}
			require.Equal(t, domain.ResourceFailed, a.table.ApplyBatch(batch))
			require.Same(t, direct, a.ProbeEgress(peer.AccountID, direct.Spec), "earlier removal must not take effect")
			require.Same(t, old.client, prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses).client)
			batch.Directives[1] = good
			require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(batch), "retry the rejected generation")
			require.Nil(t, a.ProbeEgress(peer.AccountID, direct.Spec))
			require.Same(t, x, a.ProbeEgress(cred.AccountID, x.Spec))
			require.Same(t, old.client, prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses).client)
			_, err := a.Prepare(t.Context(), BPSRequestSource{Credential: cred, Egress: direct, Format: domain.FormatOpenAIResponses})
			require.ErrorIs(t, err, ErrBPSEgressRequired)
		})
	}
}

func BenchmarkReentryBPSInstall(b *testing.B) {
	pool, x, _ := bpsTestPool()
	for _, width := range []int{1, 3, 16} {
		exits := make([]*egress.Client, width)
		for i := range exits {
			exits[i] = pool.For(egress.Spec{Scheme: "http", Host: "127.0.0.1", Port: 8000 + i})
			exits[i].HTTP().Transport = x.HTTP().Transport
		}
		batch := domain.ResourceBatch{Gen: 1, Directives: make([]domain.AccountResourceDirective, 1000)}
		for i := range batch.Directives {
			batch.Directives[i], _ = managedBPS(domain.AccountCredential{
				AccountID: int64(i + 1), CredentialType: credential.TypeBPS, IdentityRevision: 1,
			}, exits...)
		}
		for _, cold := range []bool{true, false} {
			b.Run(fmt.Sprintf("exits=%d/cold=%t", width, cold), func(b *testing.B) {
				table := NewBPSClientTable(pool)
				require.Equal(b, domain.ResourceInstalled, table.ApplyBatch(batch))
				require.Len(b, table.Accounts(), len(batch.Directives))
				for b.Loop() {
					if cold {
						table = NewBPSClientTable(pool)
					}
					batch.Gen++
					if table.ApplyBatch(batch) != domain.ResourceInstalled {
						b.Fatal("batch not installed")
					}
				}
				require.Len(b, table.Accounts(), len(batch.Directives))
				require.Equal(b, batch.Gen, table.appliedGen)
			})
		}
	}
}

func TestReentryBPSLoan(t *testing.T) {
	for _, state := range []string{"current", "draining"} {
		t.Run(state, func(t *testing.T) {
			pool, x, y := bpsTestPool()
			var dials atomic.Int32
			rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
				dials.Add(1)
				return nil, context.Canceled
			})
			x.HTTP().Transport, y.HTTP().Transport = rt, rt
			cred := bpsCredential(t)
			cred.ResourceGeneration = 1
			d, m := managedBPS(cred, x, y)
			m.Retain()
			a := configuredBPS(t, bpsRedisClient(t), pool, func(CredentialFailure) { t.Error("loan mismatch reported as fatal") }, d)
			c := a.table.accounts[cred.AccountID]
			if state == "draining" {
				m.closed.Store(true)
				drop := domain.AccountResourceDirective{Action: domain.ResourceDelete, AccountID: cred.AccountID}
				require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{drop}}))
				require.Empty(t, a.table.Accounts())
			}
			source := BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponsesWS, Egress: y}
			check := func(release bool) {
				t.Helper()
				source.Loan = drainLoan{m, func() bool {
					require.EqualValues(t, 2, m.refs.Load(), "must acquire before checking the original loan")
					if release {
						m.Release()
					}
					return false
				}}
				_, err := a.Prepare(t.Context(), source)
				require.ErrorIs(t, err, ErrBPSLoanMismatch)
				require.Nil(t, c.entry)
				require.Len(t, c.exits, 2)
				require.Same(t, x, c.exits[0])
				require.Same(t, y, c.exits[1])
				require.Len(t, c.slots, 2)
				require.NotNil(t, c.exit(x))
				require.NotNil(t, c.exit(y))
				require.NotSame(t, c.exit(x), c.exit(y))
				require.Empty(t, c.exit(x).clients)
				require.Empty(t, c.exit(y).clients)
				require.Empty(t, a.table.owners)
				require.Zero(t, dials.Load())
			}
			check(false)
			require.EqualValues(t, 1, m.refs.Load())
			p := &BPSPrepared{accountID: cred.AccountID, identityRevision: cred.IdentityRevision, failureEpoch: cred.FailureEpoch, egress: y}
			require.ErrorIs(t, a.borrow(p, cred, domain.BPSProfileHash(cred.BPSProfile), source.Loan), ErrBPSLoanMismatch)
			require.EqualValues(t, 1, m.refs.Load(), "borrow must refund a failed recheck before returning")
			check(true)
			require.Zero(t, m.refs.Load())
		})
	}
}

func BenchmarkReentryBPSLoan(b *testing.B) {
	profile, err := NewBPSLogin(nil).GenerateProfile()
	require.NoError(b, err)
	cred := domain.AccountCredential{AccountID: 42, CredentialType: credential.TypeBPS, IdentityRevision: 9,
		CodexAccountID: "test", OAuthToken: bpsJWT("test"), OAuthRefreshToken: "test", BPSProfile: profile, ResourceGeneration: 1}
	rdb := redis.NewClient(&redis.Options{Addr: miniredis.RunT(b).Addr(), ContextTimeoutEnabled: true})
	b.Cleanup(func() { _ = rdb.Close() })
	for _, format := range []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS} {
		pool, x, y := bpsTestPool()
		initial, m := managedBPS(cred, x, y)
		table := NewBPSClientTable(pool)
		a := NewBPSWithTable(rdb, table, nil)
		b.Cleanup(func() { _ = a.Close() })
		require.Equal(b, domain.ResourceInstalled, table.ApplyBatch(domain.ResourceBatch{Gen: 1, Directives: []domain.AccountResourceDirective{initial}}))
		m.Retain()
		source := BPSRequestSource{Credential: cred, Format: format, Egress: y}
		for _, stage := range []string{"Unleased", "Reuse", "Draining"} {
			if stage == "Reuse" {
				// Scheduler measures projection and real frozen comparisons separately.
				source.Loan = drainLoan{m, func() bool { return true }}
			}
			if stage == "Draining" {
				m.closed.Store(true)
				drop := domain.AccountResourceDirective{Action: domain.ResourceDelete, AccountID: cred.AccountID}
				require.Equal(b, domain.ResourceInstalled, table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{drop}}))
			}
			b.Run(string(format)+"/PrepareClose/"+stage, func(b *testing.B) {
				ctx := b.Context()
				warm, err := a.Prepare(ctx, source)
				require.NoError(b, err)
				require.NoError(b, warm.Close())
				for b.Loop() {
					p, err := a.Prepare(ctx, source)
					if err != nil || p.client != warm.client || p.Close() != nil {
						b.Fatal("prepared bucket was not reused")
					}
				}
			})
		}
		m.Release()
		require.Zero(b, m.refs.Load())
	}
}

func TestReentryBPSClosedPrepared(t *testing.T) {
	pool, x, _ := bpsTestPool()
	cred := bpsCredential(t)
	d, m := managedBPS(cred, x)
	a := configuredBPS(t, bpsRedisClient(t), pool, nil, d)
	p := prepareBPS(t, a, cred, x, domain.FormatOpenAIResponses)
	require.NoError(t, p.Close())
	require.Zero(t, m.refs.Load())
	body := []byte(`{"model":"gpt-6-astra","input":"hi"}`)
	_, err := p.Responses(t.Context(), body)
	require.Error(t, err, "returned handle used the still-cached bucket")
}

func TestReentryBPSIsolatedReplacements(t *testing.T) {
	for _, change := range []string{"ABA", "K", "E", "auth", "account", "disjoint"} {
		t.Run(change, func(t *testing.T) {
			pool, x, y := bpsTestPool()
			cred := bpsCredential(t)
			cred.BPSAuthEpoch = 6
			first, m := managedBPS(cred, x)
			a := configuredBPS(t, bpsRedisClient(t), pool, func(CredentialFailure) { t.Error("stale account report") }, first)
			old := prepareBPS(t, a, cred, x, domain.FormatOpenAIResponses)
			var directives []domain.AccountResourceDirective
			exit := x
			switch change {
			case "K":
				cred.IdentityRevision++
			case "E":
				cred.FailureEpoch++
			case "auth":
				cred.BPSAuthEpoch++
			case "account":
				directives = append(directives, domain.AccountResourceDirective{AccountID: cred.AccountID, Action: domain.ResourceDelete})
				cred.AccountID++
			case "disjoint":
				exit = y
			}
			second, _ := managedBPS(cred, exit)
			if change == "ABA" {
				second.Keep[0].Since = 3 // batch 2 withdrew x but was overtaken
			}
			m.closed.Store(true)
			require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 3, Directives: append(directives, second)}))
			current := prepareBPS(t, a, cred, exit, domain.FormatOpenAIResponses)
			require.NotSame(t, old.entry.auth, current.entry.auth)
			require.NotSame(t, old.client, current.client)
			require.Equal(t, change == "auth" || change == "account", old.bucket.owner != current.bucket.owner)
			old.report(bpssdk.ErrAuthFatal)
			require.Same(t, current.entry, a.table.accounts[cred.AccountID].entry)
			require.Same(t, x, old.entry.primary.Load())
			require.NoError(t, old.Close())
			require.Equal(t, domain.ResourceSuperseded, a.table.ApplyBatch(domain.ResourceBatch{Gen: 2, RetireMembers: []domain.BPSMember{m}}))
			require.Len(t, a.table.draining, 1)
			require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 4, RetireMembers: []domain.BPSMember{m}}))
			require.Empty(t, a.table.draining)
			require.Nil(t, old.entry.primary.Load())
			require.Same(t, current.client, prepareBPS(t, a, cred, exit, domain.FormatOpenAIResponses).client)
		})
	}
}

func TestReentryBPSContinuousRefresh(t *testing.T) {
	pool, x, y := bpsTestPool()
	z := pool.For(egress.Spec{Scheme: "http", Host: "127.0.0.1", Port: 8003})
	var refreshes, calls []*egress.Client
	for _, eg := range []*egress.Client{x, y, z} {
		eg.HTTP().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/oauth/token") {
				refreshes = append(refreshes, eg)
				return bpsRefreshReply(), nil
			}
			calls = append(calls, eg)
			return bpsHTTPResponse(), nil
		})
	}
	cred := bpsCredential(t)
	cred.OAuthToken = bpsJWTWithExpiry(cred.CodexAccountID, 1)
	first, m := managedBPS(cred, x, y)
	a := configuredBPS(t, bpsRedisClient(t), pool, func(CredentialFailure) { t.Error("late fatal") }, first)
	old := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
	payload := []byte(`{"model":"gpt-6-astra","input":"hi"}`)
	_, err := old.Responses(t.Context(), payload)
	require.NoError(t, err)
	require.Len(t, refreshes, 1)
	require.Same(t, x, refreshes[0])
	second, n := managedBPS(cred, z, y)
	second.Keep[0].Since = 2
	m.closed.Store(true)
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{second}}))
	current := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
	require.Same(t, old.client, current.client)
	old.report(bpssdk.ErrAuthFatal)
	require.Same(t, current.entry, a.table.accounts[cred.AccountID].entry)
	old.entry.auth.Invalidate()
	_, err = old.Responses(t.Context(), payload)
	require.NoError(t, err)
	require.Len(t, refreshes, 2)
	require.Same(t, z, refreshes[1])
	require.NoError(t, current.Close())
	n.closed.Store(true)
	remove := domain.AccountResourceDirective{AccountID: cred.AccountID, Action: domain.ResourceDelete}
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 3, Directives: []domain.AccountResourceDirective{remove}, RetireMembers: []domain.BPSMember{n}}))
	egress.CloseClients(pool.Detach(map[[16]byte]struct{}{egress.ResourceKey(x): {}, egress.ResourceKey(y): {}}))
	require.True(t, z.Detached())
	old.entry.auth.Invalidate()
	_, err = old.Responses(t.Context(), payload)
	require.NoError(t, err)
	require.Len(t, refreshes, 3)
	require.Same(t, x, refreshes[2])
	require.Len(t, calls, 3)
	for _, eg := range calls {
		require.Same(t, y, eg)
	}
	require.NoError(t, old.Close())
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 4, RetireMembers: []domain.BPSMember{m}}))
	require.Empty(t, a.table.owners)
	require.Empty(t, a.table.draining)
	_, err = old.client.Responses(t.Context(), payload)
	require.ErrorIs(t, err, bpssdk.ErrClientClosed)
}

func TestReentryBPSDrainingRefresh(t *testing.T) {
	pool, x, y := bpsTestPool()
	z := pool.For(egress.Spec{Scheme: "http", Host: "127.0.0.1", Port: 8003})
	var via []string
	for name, eg := range map[string]*egress.Client{"X": x, "Y": y, "Z": z, "W": pool.Direct()} {
		eg.HTTP().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/oauth/token" {
				via = append(via, "refresh "+name)
				return bpsRefreshReply(), nil
			}
			via = append(via, "business "+name)
			return bpsHTTPResponse(), nil
		})
	}
	cred := bpsCredential(t)
	cred.OAuthToken = bpsJWTWithExpiry(cred.CodexAccountID, 1)
	first, m := managedBPS(cred, x, y)
	a := configuredBPS(t, bpsRedisClient(t), pool, nil, first)
	p1 := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
	gen := uint64(1)
	apply := func(d domain.AccountResourceDirective, retire ...domain.BPSMember) {
		t.Helper()
		gen++
		require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{
			Gen: gen, Directives: []domain.AccountResourceDirective{d}, RetireMembers: retire,
		}))
	}
	second, n := managedBPS(cred, z, y)
	second.Keep[0].Since = 2
	m.closed.Store(true)
	apply(second)
	p2 := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
	require.Same(t, p1.client, p2.client)

	// Installing a disjoint current member and reissuing its declaration
	// must not move the two older borrowers' shared refresh route off Z.
	disjoint, w := managedBPS(cred, pool.Direct())
	n.closed.Store(true)
	apply(disjoint)
	require.Len(t, a.table.draining, 2)
	check := func(p *BPSPrepared, primary string) {
		t.Helper()
		via = nil
		_, err := p.Responses(t.Context(), []byte(`{"model":"gpt-6-astra","input":"hi"}`))
		require.NoError(t, err)
		require.Equal(t, []string{"refresh " + primary, "business Y"}, via, "batch %d", gen)
		p.entry.auth.Invalidate()
	}
	check(p2, "Z")
	for range 64 {
		apply(disjoint)
		check(p2, "Z")
	}
	require.NoError(t, p2.Close())
	apply(disjoint, n)
	check(p1, "X")
	require.NoError(t, p1.Close())
	apply(disjoint, m)
	require.Nil(t, p1.entry.primary.Load())
	require.Empty(t, a.table.draining)
	current := prepareBPS(t, a, cred, pool.Direct(), domain.FormatOpenAIResponses)
	require.NotSame(t, p2.entry, current.entry)
	require.Same(t, pool.Direct(), current.entry.primary.Load())
	require.NoError(t, current.Close())
	w.closed.Store(true)
	apply(domain.AccountResourceDirective{AccountID: cred.AccountID, Action: domain.ResourceDelete}, w)
	require.Empty(t, a.table.owners)
}

func TestReentryBPSLateOwner(t *testing.T) {
	pool, x, y := bpsTestPool()
	cred := bpsCredential(t)
	cred.ResourceGeneration = 1 // auth epoch zero: the persistent owner uses K
	first, m := managedBPS(cred, x)
	m.Retain()
	a := configuredBPS(t, bpsRedisClient(t), pool, func(CredentialFailure) { t.Error("late loan reported fatal") }, first)
	old := BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponsesWS, Egress: x, Loan: drainLoan{m, func() bool { return true }}}
	cred.BPSAuthEpoch = cred.IdentityRevision
	cred.IdentityRevision++
	second, n := managedBPS(cred, y)
	m.closed.Store(true)
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{second}}))
	c := a.table.draining[m]
	current := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
	owner := current.bucket.owner
	reject := func() {
		t.Helper()
		refs := owner.refs
		p, err := a.Prepare(t.Context(), old)
		require.ErrorIs(t, err, ErrBPSLoanMismatch)
		require.Nil(t, p)
		require.EqualValues(t, 1, m.refs.Load())
		require.Equal(t, refs, owner.refs)
		require.Nil(t, c.owner)
		require.Nil(t, c.entry)
	}
	reject()
	_, err := current.entry.auth.AccessToken(t.Context())
	require.NoError(t, err)
	require.NoError(t, current.Close())
	n.closed.Store(true)
	drop := domain.AccountResourceDirective{Action: domain.ResourceDelete, AccountID: cred.AccountID}
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 3, Directives: []domain.AccountResourceDirective{drop}, RetireMembers: []domain.BPSMember{n}}))
	reject() // even after the successor and its SDK coordinator have drained
	m.Release()
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 4, RetireMembers: []domain.BPSMember{m}}))
	require.Empty(t, a.table.draining)
	require.Empty(t, a.table.owners)
}

func TestReentryBPSOwnerActivation(t *testing.T) {
	pool, x, y := bpsTestPool()
	cred := bpsCredential(t)
	cred.ResourceGeneration = 1
	first, m := managedBPS(cred, x)
	m.Retain()
	a := configuredBPS(t, bpsRedisClient(t), pool, func(CredentialFailure) { t.Error("unexpected account report") }, first)
	old := BPSRequestSource{Credential: cred, Format: domain.FormatOpenAIResponses, Egress: x, Loan: drainLoan{m, func() bool { return true }}}
	cred.FailureEpoch++
	second, _ := managedBPS(cred, y)
	m.closed.Store(true)
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{second}}))
	bad := cred
	bad.CodexAccountID = "mismatch"
	_, err := a.Prepare(t.Context(), BPSRequestSource{Credential: bad, Egress: y, Probe: true})
	require.True(t, IsBPSAccountFatal(err), "failed SDK construction is not an owner handoff")
	prior, err := a.Prepare(t.Context(), old)
	require.NoError(t, err)
	_, err = prior.entry.auth.AccessToken(t.Context())
	require.NoError(t, err)
	current := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
	require.Same(t, prior.bucket.owner, current.bucket.owner)
	_, err = prior.entry.auth.AccessToken(t.Context())
	require.ErrorIs(t, err, bpssdk.ErrClientClosed, "SDK revocation is independent of physical holds")
	old.Format = domain.FormatOpenAIResponsesWS
	_, err = a.Prepare(t.Context(), old)
	require.ErrorIs(t, err, ErrBPSLoanMismatch, "the revoked handle cannot acquire a new bucket")
	require.EqualValues(t, 2, m.refs.Load())
	prior.report(bpssdk.ErrAuthFatal)
	require.NoError(t, prior.Close())
	m.Release()
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 3, RetireMembers: []domain.BPSMember{m}}))
	_, err = current.entry.auth.AccessToken(t.Context())
	require.NoError(t, err)
	require.Same(t, current.entry, a.table.accounts[cred.AccountID].entry)
}

func TestReentryBPSLateContinuous(t *testing.T) {
	for _, order := range []string{"old_first", "current_first"} {
		t.Run(order, func(t *testing.T) {
			pool, x, y := bpsTestPool()
			z := pool.For(egress.Spec{Scheme: "http", Host: "127.0.0.1", Port: 8003})
			var via []string
			for name, eg := range map[string]*egress.Client{"X": x, "Y": y, "Z": z} {
				eg.HTTP().Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/oauth/token" {
						via = append(via, "refresh "+name)
						return bpsRefreshReply(), nil
					}
					via = append(via, "business "+name)
					return bpsHTTPResponse(), nil
				})
			}
			cred := bpsCredential(t)
			cred.ResourceGeneration = 1
			cred.OAuthToken = bpsJWTWithExpiry(cred.CodexAccountID, 1)
			first, m := managedBPS(cred, x, y)
			m.Retain()
			a := configuredBPS(t, bpsRedisClient(t), pool, func(CredentialFailure) { t.Error("late fatal") }, first)
			second, n := managedBPS(cred, z, y)
			second.Keep[0].Since = 2
			m.closed.Store(true)
			require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{second}}))
			require.Empty(t, a.table.owners)
			one := BPSRequestSource{Credential: cred, Egress: y, Format: domain.FormatOpenAIResponses, Loan: drainLoan{m, func() bool { return true }}}
			two := BPSRequestSource{Credential: cred, Egress: y, Format: domain.FormatOpenAIResponses}
			if order == "current_first" {
				one, two = two, one
			}
			p, err := a.Prepare(t.Context(), one)
			require.NoError(t, err)
			body := []byte(`{"model":"gpt-6-astra","input":"hi"}`)
			_, err = p.Responses(t.Context(), body)
			require.NoError(t, err)
			require.Equal(t, []string{"refresh Z", "business Y"}, via)
			q, err := a.Prepare(t.Context(), two)
			require.NoError(t, err)
			_, err = p.Responses(t.Context(), body)
			require.NoError(t, err)
			require.Same(t, p.entry.auth, q.entry.auth)
			require.Same(t, p.client, q.client)
			require.Equal(t, []string{"refresh Z", "business Y", "business Y"}, via)

			// Y comes back on the same physical client, but only Z stayed continuous.
			third, _ := managedBPS(cred, z, y)
			third.Keep[0].Since, third.Keep[1].Since = 2, 4
			n.closed.Store(true)
			require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 4, Directives: []domain.AccountResourceDirective{third}}))
			readded := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
			require.Same(t, p.entry.auth, readded.entry.auth)
			require.NotSame(t, p.client, readded.client)
			p.report(bpssdk.ErrAuthFatal)
			require.NoError(t, p.Close())
			require.NoError(t, q.Close())
			m.Release()
			require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 5, RetireMembers: []domain.BPSMember{m, n}}))
			_, err = p.client.Responses(t.Context(), body)
			require.ErrorIs(t, err, bpssdk.ErrClientClosed)
			_, err = readded.Responses(t.Context(), body)
			require.NoError(t, err)
			require.NoError(t, readded.Close())
			require.NoError(t, a.Close())
			require.Empty(t, a.table.owners)
		})
	}
}

func TestReentryBPSOwnerHandoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pool, x, y := bpsTestPool()
	started, resume := make(chan struct{}), make(chan struct{})
	var refreshes atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if refreshes.Add(1) == 1 {
			close(started)
			select {
			case <-resume:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return bpsRefreshReply(), nil
	})
	x.HTTP().Transport, y.HTTP().Transport = rt, rt
	cred := bpsCredential(t)
	cred.OAuthToken = bpsJWTWithExpiry(cred.CodexAccountID, 1)
	cred.BPSAuthEpoch = 7
	first, m := managedBPS(cred, x)
	a := configuredBPS(t, bpsRedisClient(t), pool, nil, first)
	old := prepareBPS(t, a, cred, x, domain.FormatOpenAIResponses)
	done := make(chan error, 2)
	go func() { _, err := old.entry.auth.AccessToken(ctx); done <- err }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("first refresh never entered")
	}
	cred.IdentityRevision++
	second, _ := managedBPS(cred, y)
	m.closed.Store(true)
	require.Equal(t, domain.ResourceInstalled, a.table.ApplyBatch(domain.ResourceBatch{Gen: 2, Directives: []domain.AccountResourceDirective{second}}))
	current := prepareBPS(t, a, cred, y, domain.FormatOpenAIResponses)
	require.Same(t, old.bucket.owner, current.bucket.owner)
	require.NotSame(t, old.entry.auth, current.entry.auth)
	barrier := newUsageWaitProbe(ctx)
	go func() { _, err := current.entry.auth.AccessToken(barrier); done <- err }()
	select {
	case <-barrier.waited:
	case <-ctx.Done():
		t.Fatal("second refresh never waited")
	}
	close(resume)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.EqualValues(t, 1, refreshes.Load())
	require.NoError(t, a.Close())
	require.NoError(t, a.Close())
	_, err := old.entry.auth.AccessToken(ctx)
	require.ErrorIs(t, err, bpssdk.ErrClientClosed)
	require.NoError(t, old.Close())
	require.NoError(t, current.Close())
	require.Empty(t, a.table.owners)
}

func TestReentryBPSRetire(t *testing.T) {
	pool, primary, backup := bpsTestPool()
	cred := bpsCredential(t)
	d, m := managedBPS(cred, primary, backup)
	a := configuredBPS(t, bpsRedisClient(t), pool, nil, d)
	require.Same(t, primary, a.ProbeEgress(cred.AccountID, primary.Spec))
	probe := BPSRequestSource{Credential: cred, Egress: primary, Probe: true}
	p, err := a.Prepare(t.Context(), probe)
	require.NoError(t, err)
	defer p.Close()
	probe.Egress = backup
	_, err = a.Prepare(t.Context(), probe)
	require.ErrorIs(t, err, ErrBPSEgressRequired)
	m.closed.Store(true) // accepted but not yet installed
	require.Nil(t, a.ProbeEgress(cred.AccountID, primary.Spec))
	probe.Egress = primary
	probe.Format = domain.FormatOpenAIResponses
	for _, isProbe := range []bool{true, false} {
		probe.Probe = isProbe
		_, err := a.Prepare(t.Context(), probe)
		require.ErrorIs(t, err, ErrBPSEgressRequired)
	}
	require.EqualValues(t, 1, m.refs.Load())
	require.NoError(t, p.Close())
	require.NoError(t, p.Close())
	require.Zero(t, m.refs.Load())
}
