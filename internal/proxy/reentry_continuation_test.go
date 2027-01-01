// SPDX-License-Identifier: AGPL-3.0-or-later

package proxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"

	"github.com/is7qin/c3api/internal/continuation"
	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/scheduler"
	"github.com/is7qin/c3api/internal/sdkbridge"
	"github.com/is7qin/c3api/pkg/redisx"
)

// Record only successful writes made by this test's continuation/book client.
// SDK key derivation stays entirely inside the SDK. Never scan Redis or log keys.
type reentryWrites struct {
	contHook
	keys sync.Map
}

func (h *reentryWrites) record(cmd redis.Cmder) {
	if cmd.Err() != nil {
		return
	}
	args := cmd.Args()
	var keys []any
	switch cmd.Name() {
	case "set", "setnx", "setex", "psetex", "hset":
		keys = args[1:2]
	case "eval", "evalsha":
		n, err := strconv.Atoi(fmt.Sprint(args[2]))
		if err != nil || n <= 0 || n > len(args)-3 {
			return
		}
		keys = args[3 : 3+n]
	}
	for _, arg := range keys {
		if key, ok := arg.(string); ok && (strings.HasPrefix(key, continuation.RedisPrefix) || strings.HasPrefix(key, "codex:conv:") || strings.HasPrefix(key, "codex:turn:")) {
			h.keys.Store(key, true)
		}
	}
}

func (h *reentryWrites) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return h.contHook.ProcessHook(func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if err == nil {
			h.record(cmd)
		}
		return err
	})
}

func (h *reentryWrites) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return h.contHook.ProcessPipelineHook(func(ctx context.Context, cmds []redis.Cmder) error {
		err := next(ctx, cmds)
		for _, cmd := range cmds {
			h.record(cmd)
		}
		return err
	})
}

func reentryRedis(t *testing.T) (*redis.Client, *reentryWrites) {
	t.Helper()
	addr := os.Getenv("TEST_REENTRY_REDIS_ADDR")
	if addr == "" {
		t.Skip("requires dedicated empty loopback Redis 8")
	}
	host, port, err := net.SplitHostPort(addr)
	require.True(t, err == nil && net.ParseIP(host).IsLoopback())
	p, err := strconv.ParseUint(port, 10, 16)
	require.True(t, err == nil && p > 0)
	c, err := redisx.Open(redisx.Options{Addr: addr})
	require.True(t, err == nil)
	t.Cleanup(func() { require.NoError(t, redisx.Close(c)) })
	info, err := c.Info(t.Context(), "server", "clients", "keyspace").Result()
	require.True(t, err == nil && strings.Contains(info, "\nredis_version:8.") && strings.Contains(info, "\nconnected_clients:1\r\n"))
	_, dbs, ok := strings.Cut(info, "# Keyspace\r\n")
	require.True(t, ok && strings.TrimSpace(dbs) == "")
	hook := &reentryWrites{}
	c.AddHook(hook)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var keys []string
		hook.keys.Range(func(k, v any) bool { keys = append(keys, k.(string)); return true })
		if len(keys) > 0 {
			require.NoError(t, c.Del(ctx, keys...).Err())
		}
		n, err := c.DBSize(ctx).Result()
		require.NoError(t, err)
		require.Zero(t, n)
	})
	return c, hook
}

func TestReentryBookOwner(t *testing.T) {
	c, hook := reentryRedis(t)
	checkBookOwnerMatrix(t, c, hook)
	checkBookOwnerUpgrade(t, c)
	t.Run("late_flush", func(t *testing.T) { checkBookOwnerLateFlush(t, c) })
}

func TestReentryContinuation(t *testing.T) {
	c, hook := reentryRedis(t)
	store, err := continuation.New(c, "cont-test-secret-0123456789")
	require.NoError(t, err)
	t.Run("hard_pin", func(t *testing.T) {
		var hits atomic.Int32
		var auth atomic.Value
		up := contUpstream(t, "resp_pin", "sk-acc1", "", &hits, &auth)
		defer up.Close()
		tpl := &domain.Template{ID: 1, Name: "t", BaseURL: up.URL, CredentialType: credential.TypeAPIKey, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}, Models: []string{"gpt-4o"}}
		post := func(id int64, body string) int {
			px := contProxy(t, domain.FormatOpenAIResponses, []*domain.Account{contAcc(id, tpl, "sk-acc1", up.URL)}, store)
			w := httptest.NewRecorder()
			px.HandleResponses(w, contResponsesReq(body))
			return w.Code
		}
		require.Equal(t, 200, post(1, `{"model":"gpt-4o","input":"hi"}`))
		_, bound := contLookupBinding(t, store, contProtocolREST, "resp_pin")
		require.True(t, bound)
		require.Equal(t, 409, post(2, `{"model":"gpt-4o","input":"hi","previous_response_id":"resp_pin"}`))
		require.EqualValues(t, 1, hits.Load())
	})
	for _, typ := range []credential.Type{credential.TypeCodexOAuth, credential.TypeCodexPAT, credential.TypeSIWC, credential.TypeBPS} {
		t.Run(string(typ), func(t *testing.T) {
			bind := NewContBindWorker(store, nil, ContBindConfig{})
			var px *Proxy
			want := "resp_t6"
			up, wire := newCodexHTTPUpstream(t, codexHTTPStep{status: 200, events: []string{t6RespCreated, t6RespDone}})
			n := hook.n.Load()
			if typ == credential.TypeBPS {
				f := &egressConnections{}
				tr, lines := f.startLines(t, nil, 1, func(_ int, w http.ResponseWriter, r *http.Request) {
					up.Config.Handler.ServeHTTP(w, r)
				})
				id := "upstream-bps"
				tpl, a := preDeliveryBPSAccount(20, &domain.AccountExt{AccountID: 20, CredentialType: typ, BPSProfile: []byte(preDeliveryBPSProfileJSON), CodexAccountID: &id, CodexOAuthToken: new(preDeliveryBPSJWT(id)), CodexOAuthRefreshToken: new("refresh")})
				tpl.CodexResponsesTransport = domain.CodexResponsesTransportHTTP
				bindEgressLines(a, lines)
				pool := testEgressPool(tr)
				table := sdkbridge.NewBPSClientTable(pool)
				rdb, err := redisx.Open(redisx.Options{Addr: c.Options().Addr})
				require.True(t, err == nil)
				t.Cleanup(func() { require.NoError(t, redisx.Close(rdb)) })
				bps := sdkbridge.NewBPSWithTable(rdb, table, nil)
				t.Cleanup(func() { require.NoError(t, bps.Close()) })
				px = newEgressAccountProxy(t, map[int64][]*domain.Account{10: {a}}, scheduler.Config{Egress: pool, ClientResources: table}, Deps{BPS: bps, Continuation: store, ContBind: bind})
			} else {
				ext := codexOAuthExt(11, "fixture", "refresh")
				if typ == credential.TypeCodexPAT {
					ext = codexPATExt(11, "fixture")
				}
				if typ == credential.TypeSIWC {
					pool := testEgressPool(newFirstFrameGuardTransport(t, up.URL))
					tpl := &domain.Template{ID: 1, CredentialType: typ, Models: []string{"gpt-4o"}, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponses}}
					a := &domain.Account{ID: 11, TemplateID: tpl.ID, Template: tpl, Enabled: true, MaxConcurrency: 1, LifecycleRevision: 1, IdentityRevision: 1, Ext: siwcGuardExt(11, "fixture", "refresh")}
					px = newEgressAccountProxy(t, map[int64][]*domain.Account{10: {a}}, scheduler.Config{Egress: pool}, Deps{Codex: sdkbridge.NewCodex(nil, pool, nil, sdkbridge.RotationDeps{}), Continuation: store, ContBind: bind})
				} else {
					px = newCodexContProxy(t, typ, map[int64]*domain.AccountExt{11: ext}, up.URL, nil, store, bind)
					checkReentryNativeWS(t, ext, store, bind)
				}
			}
			// The SDK filters client predecessors on HTTP, even for OAuth/PAT.
			for i, body := range []string{`{"model":"gpt-4o","stream":true,"input":"hi"}`, `{"model":"gpt-4o","stream":true,"input":"hi","previous_response_id":"resp_old"}`} {
				status, out := postConv(t, px, "ck-1", body, nil)
				require.Equal(t, http.StatusOK, status)
				require.True(t, strings.Contains(out, want))
				require.Equal(t, i+1, wire.callsN())
				sent := gjson.ParseBytes(wire.body(i))
				require.True(t, sent.Get("input").Exists())
				require.False(t, sent.Get("previous_response_id").Exists())
			}
			require.Equal(t, n, hook.n.Load(), "no persistent continuation lookup or write")
			require.Zero(t, bind.Queued())
			require.Zero(t, bind.Dropped())
			require.Zero(t, bind.Unattributed())
			_, ok := contLookupBinding(t, store, contProtocolREST, want)
			require.False(t, ok)
		})
	}
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "private", true: "shared"}[shared], func(t *testing.T) {
			up, u := newConvUpstream(t)
			d := ""
			if shared {
				d = "team"
			}
			for i, body := range []string{convNewTurn1, convFollowUp1} {
				book := sdkbridge.NewBook(c)
				px := newConvTestProxy(t, up.URL, convTestOpts{accs: []convTestAcc{{id: int64(10 + i), installation: convInstallation(10), domain: d}}, book: book})
				status, _ := postConv(t, px, "ck-1", body, convHdr("same-conversation"))
				require.Equal(t, http.StatusOK, status)
				flushBook(t, book)
			}
			old, next := u.wire(t, 0).identity(0), u.wire(t, 1).identity(0)
			require.True(t, old.auth != next.auth && old.metaInstallation == next.metaInstallation)
			require.True(t, isUUIDv7(old.threadHdr) && isUUIDv7(next.threadHdr))
			require.Equal(t, shared, old.threadHdr == next.threadHdr)
			require.NotEmpty(t, old.metaTurn)
			require.NotEmpty(t, next.metaTurn)
			require.Equal(t, shared, old.metaTurn == next.metaTurn)
			require.True(t, next.turnState == "" && next.metaTurnState == "")
		})
	}
}

// Only native WS consumes the client predecessor. Reconnect through another
// account so the follow-up also exercises the gateway's first-frame admission.
func checkReentryNativeWS(t *testing.T, ext *domain.AccountExt, store *continuation.Store, bind *ContBindWorker) {
	t.Helper()
	up, wire := newConvUpstream(t)
	const prev = "resp_0_0" // First response issued by convUpstream.
	follow, err := sjson.SetBytes([]byte(convWSFrame1), "previous_response_id", prev)
	require.NoError(t, err)
	for i, frame := range []string{convWSFrame1, string(follow)} {
		e := *ext
		e.AccountID = int64(10 + i)
		pool := testEgressPool(newProxyOfficialRewriteTransportWithAssert(t, up.URL))
		tpl := &domain.Template{ID: 1, CredentialType: e.CredentialType, Models: []string{"gpt-4o"}, SupportedFormats: []domain.RequestFormat{domain.FormatOpenAIResponsesWS}}
		a := &domain.Account{ID: e.AccountID, TemplateID: tpl.ID, Template: tpl, Enabled: true, MaxConcurrency: 1, LifecycleRevision: 1, IdentityRevision: 1, Ext: &e}
		px := newEgressAccountProxy(t, map[int64][]*domain.Account{10: {a}}, scheduler.Config{Egress: pool}, Deps{Codex: sdkbridge.NewCodex(nil, pool, nil, sdkbridge.RotationDeps{}), Continuation: store, ContBind: bind})
		wsConvSession(t, px, nil, frame)
		require.Equal(t, i+1, wire.n())
	}
	creates := wire.wsCreates(t)
	require.Equal(t, 2, len(creates))
	require.False(t, creates[0].Get("previous_response_id").Exists())
	require.True(t, creates[1].Get("previous_response_id").Str == prev, "missing or changed native WS predecessor")
}
