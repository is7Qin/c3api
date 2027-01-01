// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
)

// Clone this binding for both admissions. Even the OAuth expiry and installation
// must be identical: changing the PAT or workspace would mask a missing account ID.
func bookOwnerExt(oauth bool) *domain.AccountExt {
	e := codexPATExt(10, convPAT(10))
	if oauth {
		e = codexOAuthExt(10, "fixture", "refresh")
	}
	e.BindingID, e.CodexEmail, e.CodexAccountID = 99, new("owner@example.invalid"), new("workspace")
	e.CodexIdentity = &domain.CodexIdentity{InstallationID: convInstallation(10)}
	return e
}

func bookOwnerAccount(ext *domain.AccountExt, shared bool) *domain.Account {
	tpl := &domain.Template{ID: 1, CredentialType: ext.CredentialType, Models: []string{"gpt-4o"},
		SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses, domain.FormatOpenAIResponsesWS}}
	a := &domain.Account{ID: ext.AccountID, TemplateID: tpl.ID, Template: tpl, Enabled: true,
		MaxConcurrency: 1, LifecycleRevision: 1, IdentityRevision: 1, Ext: ext}
	if shared {
		a.CacheDomain = new("team")
	}
	return a
}

func bookOwnerProxy(t *testing.T, upstream string, book *sdkbridge.Book, a *domain.Account) *Proxy {
	t.Helper()
	pool := testEgressPool(newProxyOfficialRewriteTransportWithAssert(t, upstream))
	clients := sdkbridge.NewClientTable()
	return newEgressAccountProxy(t, map[int64][]*domain.Account{10: {a}},
		scheduler.Config{Egress: pool, ClientResources: clients, RetireThread: clients.RetireThread},
		Deps{Codex: sdkbridge.NewCodex(nil, pool, clients, sdkbridge.RotationDeps{}), Conversations: book})
}

// Each call must make just one dispatch. Observe WS handshake and the actual
// first frame separately; a missing frame or a fallback POST is not a cache miss.
func bookOwnerDispatch(t *testing.T, p *Proxy, u *convUpstream, body string, ws bool) convIdentity {
	t.Helper()
	n := u.n()
	if ws {
		frame, err := sjson.SetBytes([]byte(body), "type", "response.create")
		require.True(t, err == nil)
		frame, err = sjson.DeleteBytes(frame, "stream")
		require.True(t, err == nil)
		wsConvSession(t, p, http.Header{"Session-Id": {t.Name()}}, string(frame))
	} else {
		status, _ := postConv(t, p, "ck-1", body, convHdr(t.Name()))
		require.Equal(t, http.StatusOK, status)
	}
	require.Equal(t, n+1, u.n())
	w := u.wire(t, n)
	require.Equal(t, ws, w.ws)
	id := w.identity(0)
	if ws {
		require.Equal(t, 1, len(w.frames))
		require.True(t, !isPrewarmFrame(w.frames[0]) && gjson.GetBytes(w.frames[0], "type").Str == "response.create")
		require.True(t, gjson.Get(id.turnMeta, "turn_id").Str == id.metaTurn && gjson.Get(id.turnMeta, "thread_id").Str == id.metaThread)
	}
	ext := p.sched.Loader().(noopLoader).accs[10][0].Ext
	token := ext.CodexPATKey
	if token == nil {
		token = ext.CodexOAuthToken
	}
	require.True(t, id.auth == "Bearer "+*token && w.header.Get("Chatgpt-Account-Id") == *ext.CodexAccountID)
	require.True(t, id.metaInstallation == ext.CodexIdentity.InstallationID)
	require.True(t, isUUIDv7(id.threadHdr) && id.threadHdr == id.metaThread && id.metaTurn != "")
	return id
}

func checkBookOwnerMatrix(t *testing.T, c *redis.Client, hook *reentryWrites) {
	for _, tc := range []struct {
		name                 string
		oauth, other, at, rt bool
	}{
		{name: "pat_same"}, {name: "pat_other", other: true},
		{name: "oauth_same", oauth: true}, {name: "oauth_other", oauth: true, other: true},
		{name: "oauth_at_other", oauth: true, at: true, other: true},
		{name: "oauth_at_same", oauth: true, at: true}, {name: "oauth_rt_same", oauth: true, rt: true},
	} {
		ext := bookOwnerExt(tc.oauth)
		next := *ext
		if tc.other {
			next.AccountID ^= 1 << 62 // Keep the low bits identical through the whole request path.
		}
		if tc.at {
			next.CodexOAuthToken = new("rotated")
		}
		if tc.rt {
			next.CodexOAuthRefreshToken = new("renewed")
		}
		for _, scope := range []string{"shared", "private"} {
			for _, lane := range []struct {
				name     string
				ws, cold bool
			}{{"http/hot", false, false}, {"http/cold", false, true}, {"ws/hot", true, false}, {"ws/cold", true, true}} {
				t.Run(tc.name+"/"+scope+"/"+lane.name, func(t *testing.T) {
					shared := scope == "shared"
					up, u := newConvUpstream(t)
					p := bookOwnerProxy(t, up.URL, sdkbridge.NewBook(c), bookOwnerAccount(ext, shared))
					first := bookOwnerDispatch(t, p, u, convNewTurn1, lane.ws)
					require.True(t, first.turnState == "" && first.metaTurnState == "")
					flushBook(t, p.conversations)

					a := bookOwnerAccount(&next, shared)
					if lane.cold {
						p = bookOwnerProxy(t, up.URL, sdkbridge.NewBook(c), a)
					} else {
						p.sched.Loader().(noopLoader).accs[10] = []*domain.Account{a}
						require.True(t, p.sched.InvalidateAllSync() == nil)
						publishTestRoutes(t, p.sched)
					}
					before := hook.n.Load()
					follow := bookOwnerDispatch(t, p, u, convFollowUp1, lane.ws)
					sameKey := shared || !tc.other
					require.Equal(t, sameKey, first.threadHdr == follow.threadHdr)
					require.Equal(t, sameKey, first.metaTurn == follow.metaTurn)
					require.Equal(t, !lane.cold && sameKey, hook.n.Load() == before)
					switch {
					case tc.other:
						require.True(t, follow.turnState == "" && follow.metaTurnState == "")
					case lane.ws:
						require.True(t, follow.turnState == "" && follow.metaTurnState == "ts-0")
					default:
						require.True(t, follow.turnState == "ts-0" && follow.metaTurnState == "")
					}
				})
			}
		}
	}
}

func checkBookOwnerUpgrade(t *testing.T, c *redis.Client) {
	// Cold Prepared.Owner() from 18c83eac for bookOwnerExt(false/true).
	for _, legacy := range []struct {
		name  string
		oauth bool
		tag   [16]byte
	}{
		{"pat", false, [16]byte{0x77, 0x0f, 0xff, 0x80, 0xe6, 0x19, 0xed, 0x75, 0x92, 0x21, 0x87, 0x6e, 0x89, 0xe2, 0x14, 0x9c}},
		{"oauth", true, [16]byte{0x1c, 0x80, 0x44, 0x8f, 0x0f, 0xfa, 0x9b, 0xa6, 0xc0, 0x11, 0xd5, 0xd2, 0x08, 0xfc, 0xf7, 0x73}},
	} {
		for _, scope := range []string{"private", "shared"} {
			t.Run("upgrade/"+legacy.name+"/"+scope, func(t *testing.T) {
				up, u := newConvUpstream(t)
				a := bookOwnerAccount(bookOwnerExt(legacy.oauth), scope == "shared")
				fresh := func(old bool) *Proxy {
					p := bookOwnerProxy(t, up.URL, sdkbridge.NewBook(c), a)
					if old {
						p.callers[domain.FormatOpenAIResponses] = legacyBookCaller{p, t, legacy.tag}
					}
					return p
				}
				old := fresh(true)
				first := bookOwnerDispatch(t, old, u, convNewTurn1, false)
				flushBook(t, old.conversations)
				proof := bookOwnerDispatch(t, fresh(true), u, convFollowUp1, false)
				require.True(t, proof.turnState == "ts-0")

				current := fresh(false)
				next := bookOwnerDispatch(t, current, u, convFollowUp1, false)
				require.True(t, first.threadHdr == next.threadHdr && first.metaTurn == next.metaTurn)
				require.True(t, next.turnState == "" && next.metaTurnState == "")
				flushBook(t, current.conversations)
				hit := bookOwnerDispatch(t, fresh(false), u, convFollowUp1, false)
				require.True(t, hit.turnState == "ts-2" && hit.metaTurn == first.metaTurn)
			})
		}
	}
}

func checkBookOwnerLateFlush(t *testing.T, c *redis.Client) {
	up, u := newConvUpstream(t)
	fresh := func(e *domain.AccountExt) *Proxy {
		return bookOwnerProxy(t, up.URL, sdkbridge.NewBook(c), bookOwnerAccount(e, true))
	}
	// Seed the turn with distinct material so both subsequent calls actually
	// receive a new hint. Re-reading an unchanged owner would enqueue no write.
	old := bookOwnerExt(false)
	seed := *old
	seed.CodexPATKey = new("initial")
	start := fresh(&seed)
	first := bookOwnerDispatch(t, start, u, convNewTurn1, false)
	flushBook(t, start.conversations)
	pending := fresh(old)
	prior := bookOwnerDispatch(t, pending, u, convFollowUp1, false)
	require.True(t, prior.metaTurn == first.metaTurn && prior.turnState == "")

	next := *old
	next.AccountID++
	current := fresh(&next)
	got := bookOwnerDispatch(t, current, u, convFollowUp1, false)
	require.True(t, got.metaTurn == prior.metaTurn && got.threadHdr == prior.threadHdr && got.turnState == "")
	flushBook(t, current.conversations)
	hit := bookOwnerDispatch(t, fresh(&next), u, convFollowUp1, false)
	require.True(t, hit.turnState == "ts-2")
	flushBook(t, pending.conversations)
	require.EqualValues(t, 1, pending.conversations.Stats().ConvSaveTurnsCalls)
	after := bookOwnerDispatch(t, fresh(&next), u, convFollowUp1, false)
	require.True(t, after.threadHdr == prior.threadHdr && after.metaTurn == prior.metaTurn)
	require.True(t, (after.turnState == "" || after.turnState == "ts-2") && after.metaTurnState == "")
}

// Exercise the pre-upgrade owner through the regular admission path and Book,
// not a hand-built Redis row. Only the tag differs from a current dispatch.
type legacyBookCaller struct {
	p     *Proxy
	t     *testing.T
	owner [16]byte
}

func (c legacyBookCaller) Call(ctx context.Context, _ http.ResponseWriter, _ *http.Request, _ string, _ int64,
	_ time.Time, sel *api.Selection, _ string, body []byte, _ bool) (int, []byte, bool, error) {
	cred := sel.HandleOrDetached().Credential()
	prep, err := c.p.codex.Prepare(&cred)
	require.True(c.t, err == nil)
	req, ok := c.p.bookRequest(ctx, sel, prep)
	require.True(c.t, ok)
	req.Owner = c.owner
	call := sdkbridge.CallRequest{Book: c.p.conversations.Call(req, body), Frame: body}
	resp, err := c.p.codex.StreamBodyCall(ctx, prep, sel.Egress, call, sel.CodexResponsesTransport)
	require.True(c.t, err == nil && resp.StatusCode == http.StatusOK)
	_, err = io.Copy(io.Discard, resp.Body)
	require.True(c.t, resp.Body.Close() == nil && err == nil)
	return 0, nil, true, nil
}
