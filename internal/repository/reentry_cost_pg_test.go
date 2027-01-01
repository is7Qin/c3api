//go:build reentrycost

// SPDX-License-Identifier: AGPL-3.0-or-later

package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/credential"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/repository"
	"github.com/is7qin/c3api/internal/service"
)

// Capture the complete production reads (including ent eager loads), not a
// second, hand-written approximation. Only instrument the untimed pass.
type costQuery struct {
	query string
	args  []any
	rows  int64
}

type costRows struct {
	entsql.ColumnScanner
	q *costQuery
}

func (r costRows) Next() bool {
	if !r.ColumnScanner.Next() {
		return false
	}
	r.q.rows++
	return true
}

type costDriver struct {
	dialect.Driver
	reads []*costQuery
}
type costTx struct {
	dialect.Tx
	d *costDriver
}

func (d *costDriver) Tx(ctx context.Context) (dialect.Tx, error) {
	tx, err := d.Driver.Tx(ctx)
	if err != nil {
		return nil, err
	}
	return &costTx{tx, d}, nil
}
func (d *costDriver) Query(ctx context.Context, q string, args, v any) error {
	return d.capture(q, args, v, d.Driver.Query(ctx, q, args, v))
}
func (tx *costTx) Query(ctx context.Context, q string, args, v any) error {
	return tx.d.capture(q, args, v, tx.Tx.Query(ctx, q, args, v))
}
func (d *costDriver) capture(q string, args, v any, err error) error {
	if err != nil {
		return err
	}
	read := &costQuery{query: q, args: slices.Clone(args.([]any))}
	d.reads = append(d.reads, read)
	rows := v.(*entsql.Rows)
	rows.ColumnScanner = costRows{rows.ColumnScanner, read}
	return nil
}

// A positive allow-list keeps conditions, expressions, parameter values and
// raw PG results out of the evidence even when the planner inlines constants.
type costNode struct {
	Node        string     `json:"Node Type"`
	Relation    string     `json:"Relation Name"`
	Index       string     `json:"Index Name"`
	Rows        float64    `json:"Actual Rows"`
	Loops       int64      `json:"Actual Loops"`
	MS          float64    `json:"Actual Total Time"`
	Hits        int64      `json:"Shared Hit Blocks"`
	Reads       int64      `json:"Shared Read Blocks"`
	TempRead    int64      `json:"Temp Read Blocks"`
	TempWritten int64      `json:"Temp Written Blocks"`
	Plans       []costNode `json:"Plans"`
}

func (n costNode) summary() string {
	if n.Index != "" {
		n.Relation += " index=" + n.Index
	}
	s := fmt.Sprintf("%s(%s rows=%g loops=%d ms=%.3f hit/read=%d/%d temp=%d/%d)", n.Node, n.Relation, n.Rows, n.Loops, n.MS, n.Hits, n.Reads, n.TempRead, n.TempWritten)
	for _, child := range n.Plans {
		s += " [" + child.summary() + "]"
	}
	return s
}
func (q *costQuery) explain(t *testing.T, pool *pgxpool.Pool, stage string) {
	t.Helper()
	require.True(t, strings.HasPrefix(strings.TrimSpace(q.query), "SELECT"))
	var raw []byte
	require.NoError(t, pool.QueryRow(t.Context(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+q.query, q.args...).Scan(&raw))
	var plans []struct {
		Plan      costNode
		Planning  float64 `json:"Planning Time"`
		Execution float64 `json:"Execution Time"`
	}
	require.NoError(t, json.Unmarshal(raw, &plans))
	require.Len(t, plans, 1)
	p := plans[0]
	require.Equal(t, float64(q.rows), p.Plan.Rows)
	t.Logf("%s rows=%d planning_ms=%.3f execution_ms=%.3f %s", stage, q.rows, p.Planning, p.Execution, p.Plan.summary())
}

func reentryRSS(t *testing.T) uint64 {
	t.Helper()
	var s string
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/self/statm")
		require.NoError(t, err)
		n, err := strconv.ParseUint(strings.Fields(string(b))[1], 10, 64)
		require.NoError(t, err)
		return n * uint64(os.Getpagesize())
	}
	cmd := []string{"ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())}
	if runtime.GOOS == "windows" {
		cmd = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", fmt.Sprintf("(Get-Process -Id %d).WorkingSet64", os.Getpid())}
	}
	b, err := exec.CommandContext(t.Context(), cmd[0], cmd[1:]...).Output()
	require.NoError(t, err)
	s = strings.TrimSpace(string(b))
	n, err := strconv.ParseUint(s, 10, 64)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		n *= 1024
	}
	return n
}

func costDistribution(t *testing.T, label string, us []int64) {
	t.Helper()
	if len(us) == 0 {
		t.Logf("%s n=0 (none observed)", label)
		return
	}
	slices.Sort(us)
	pct := func(p int) int64 { return us[(p*len(us)+99)/100-1] }
	t.Logf("%s n=%d us min/p50/p95/p99/max=%d/%d/%d/%d/%d", label, len(us), us[0], pct(50), pct(95), pct(99), us[len(us)-1])
}

const costLive = 5000
const costLegacy = 250

func TestReentryHistoryCostPG(t *testing.T) {
	for _, history := range []int{0, 5000, 50000} {
		t.Run(strconv.Itoa(history), func(t *testing.T) {
			ctx := t.Context()
			repos, pool := newPGReposShared(t), pgSharedPool(t)
			var version int
			require.NoError(t, pool.QueryRow(ctx, "SELECT current_setting('server_version_num')::integer").Scan(&version))
			require.Equal(t, 18, version/10000)
			tpl := seedPGTemplateOfType(t, repos, "pat", credential.TypeCodexPAT)
			var groups, proxies []int64
			for i := range 10 {
				groups = append(groups, seedPGGroup(t, repos, fmt.Sprintf("g%d", i)).ID)
			}
			for i := range 4 {
				id, err := repos.CreateProxy(ctx, repository.ProxyCreate{ProxyFields: repository.ProxyFields{Name: fmt.Sprintf("p%d", i), Scheme: domain.ProxySchemeHTTP, Host: "127.0.0.1", Port: 3100 + i, Enabled: true}})
				require.NoError(t, err)
				proxies = append(proxies, id)
			}
			execSQL := func(q string, args ...any) { t.Helper(); _, err := pool.Exec(ctx, q, args...); require.NoError(t, err) }
			// Two edges per live account and per legacy tombstone. Later
			// generations retain only the required historical account row.
			execSQL(`INSERT INTO accounts(name,template_id,upstream_key,enabled,proxy_id,additional_proxy_ids,created_at,updated_at,deleted_at)
			SELECT 'scale-'||n,$1,'',true,CASE WHEN n <= $3 AND n%5<>0 THEN ($2::bigint[])[n%5] END,'[]',now(),now(),CASE WHEN n>$3 THEN now() END
			FROM generate_series(1,$4::int) AS n`, tpl.ID, proxies, costLive, costLive+costLegacy+history)
			execSQL(`WITH seed AS (SELECT id FROM accounts ORDER BY id LIMIT $1)
			INSERT INTO account_exts(account_id,credential_type,codex_identity,codex_pat_key,codex_email,codex_account_id)
			SELECT id,$2,jsonb_build_object('installation_id','inst-'||id),'fixture','scale-'||id||'@example.invalid','sub-'||id FROM seed`, costLive+costLegacy, string(credential.TypeCodexPAT))
			execSQL(`INSERT INTO account_groups(account_id,group_id) SELECT account_id,($1::bigint[])[1+(account_id+j)%10] FROM account_exts CROSS JOIN generate_series(0,1) AS j`, groups)
			for _, table := range []string{"accounts", "account_exts", "account_groups"} {
				execSQL("ANALYZE " + table)
			}
			var physical, liveExt, tombstones int64
			require.NoError(t, pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM account_groups),(SELECT count(*) FROM account_exts e JOIN accounts a ON a.id=e.account_id WHERE a.deleted_at IS NULL),(SELECT count(*) FROM accounts WHERE deleted_at IS NOT NULL)`).Scan(&physical, &liveExt, &tombstones))
			require.EqualValues(t, 2*(costLive+costLegacy), physical)
			require.EqualValues(t, costLive, liveExt)
			require.EqualValues(t, costLegacy+history, tombstones)
			var probeUS, loadUS []int64
			for range 7 {
				start := time.Now()
				_, err := repos.Groups.CompileStalenessSnapshot(ctx)
				probeUS = append(probeUS, time.Since(start).Microseconds())
				require.NoError(t, err)
				start = time.Now()
				m, all, err := repos.Groups.LoadGroupsAccountsFull(ctx)
				loadUS = append(loadUS, time.Since(start).Microseconds())
				require.NoError(t, err)
				require.Len(t, all, costLive)
				require.Len(t, m, len(groups))
				for _, g := range groups {
					require.Len(t, m[g], 1000)
				}
			}
			costDistribution(t, "probe", probeUS)
			costDistribution(t, "load", loadUS)
			require.Less(t, loadUS[len(loadUS)-1], (10 * time.Second).Microseconds())
			db := stdlib.OpenDBFromPool(pool)
			t.Cleanup(func() { _ = db.Close() })
			d := &costDriver{Driver: entsql.OpenDB(dialect.Postgres, db)}
			measured, err := repository.NewWithoutMigrate(ctx, d, pool)
			require.NoError(t, err)
			d.reads = nil
			_, err = measured.Groups.CompileStalenessSnapshot(ctx)
			require.NoError(t, err)
			require.Len(t, d.reads, 1)
			d.reads[0].explain(t, pool, "probe")
			d.reads = nil
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			rss := reentryRSS(t)
			m, all, err := measured.Groups.LoadGroupsAccountsFull(ctx)
			require.NoError(t, err)
			runtime.GC()
			runtime.ReadMemStats(&after)
			t.Logf("snapshot bytes RSS=%d->%d heap=%d->%d", rss, reentryRSS(t), before.HeapAlloc, after.HeapAlloc)
			runtime.KeepAlive(m)
			runtime.KeepAlive(all)
			var edges, exts int64
			for i, q := range d.reads {
				q.explain(t, pool, fmt.Sprintf("load[%d]", i))
				switch {
				case strings.Contains(q.query, "FROM account_groups"):
					edges += q.rows
				case strings.Contains(q.query, "FROM account_exts"):
					exts += q.rows
				}
			}
			t.Logf("live=%d history=%d legacy=%d physical=%d returned_edges=%d returned_exts=%d", len(all), history, costLegacy, physical, edges, exts)
			ended, unchanged := costReentryWaves(t, repos, pool, groups)
			require.EqualValues(t, 2*costLive, edges)
			require.Equal(t, liveExt, exts)
			require.Zero(t, ended)
			require.Zero(t, unchanged)
		})
	}
}

// Use a dedicated observer pool. Each distinct (backend,waitstart) contributes
// its longest observed tuple/transaction-ID lock wait. Samples are lower bounds;
// short waits may be missed. End-to-end command latency is reported separately.
func costReentryWaves(t *testing.T, r *repository.Repository, pool *pgxpool.Pool, groups []int64) (ended, unchanged int) {
	t.Helper()
	ctx := t.Context()
	svc := service.New(service.Deps{Store: r, Invalidate: service.NopInvalidator{}, EmailCodeStore: struct{ service.EmailCodeStore }{}})
	const clients = 4
	// No shared template advisory lock, account, owner, proxy or group row
	// ahead of the common watermark. One distinct template per writer.
	var templates [clients]int64
	for i := range clients {
		templates[i] = seedPGTemplateOfType(t, r, fmt.Sprintf("writer-%d", i), credential.TypeCodexPAT).ID
	}
	var hasWatermark bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT to_regclass('public.account_set_watermark') IS NOT NULL`).Scan(&hasWatermark))
	type outcome struct {
		elapsed int64
		err     error
	}
	type waitID struct {
		pid   int
		start time.Time
	}
	type samples struct {
		waits   map[string]map[waitID]int64
		elapsed []int64
		gaps    []int64
	}
	var ids, bindings [clients]int64
	var failures int
	wave := func(s *samples, gate string, run func(int) error) {
		t.Helper()
		if s.waits == nil {
			s.waits = map[string]map[waitID]int64{"parent": {}, "watermark": {}, "other": {}}
		}
		// A positive control releases the lock only after a direct waiter
		// on the expected statement is visible. No fixed hold duration.
		var unlock func() error
		var blocker int
		if gate != "natural" {
			tx, err := pool.Begin(ctx)
			require.NoError(t, err)
			defer tx.Rollback(ctx)
			require.NoError(t, tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&blocker))
			if gate == "parent" {
				locked, err := tx.Exec(ctx, `SELECT id FROM accounts WHERE id=ANY($1) ORDER BY id FOR UPDATE`, ids[:])
				require.NoError(t, err)
				require.EqualValues(t, clients, locked.RowsAffected())
			} else {
				locked, err := tx.Exec(ctx, `SELECT id FROM account_set_watermark WHERE id=1 FOR UPDATE`)
				require.NoError(t, err)
				require.EqualValues(t, 1, locked.RowsAffected())
			}
			unlock = func() error { return tx.Commit(ctx) }
		}
		goNow, done := make(chan struct{}), make(chan outcome, clients)
		for i := range clients {
			go func() {
				<-goNow
				start := time.Now()
				err := run(i)
				done <- outcome{time.Since(start).Microseconds(), err}
			}()
		}
		close(goNow)
		left := clients
		defer func() {
			if unlock != nil {
				_ = unlock()
			}
			for range left {
				<-done
			}
		}()
		deadline := time.Now().Add(2 * time.Second)
		var lastSample int64
		for left > 0 {
			select {
			case result := <-done:
				left--
				s.elapsed = append(s.elapsed, result.elapsed)
				if result.err != nil {
					failures++
				}
			default:
				// Report the actual interval between successive observations in
				// each wave, not just query execution or nominal clock precision.
				now := time.Now().UnixMicro()
				if lastSample != 0 {
					s.gaps = append(s.gaps, now-lastSample)
				}
				lastSample = now
				rows, err := pool.Query(ctx, `SELECT l.pid,l.waitstart,(extract(epoch FROM clock_timestamp()-l.waitstart)*1000000)::bigint,
				CASE WHEN a.query ILIKE '%UPDATE account_set_watermark SET revision%' THEN 'watermark'
				     WHEN replace(a.query,'"','') ~* '(from|update) (public\.)?accounts\M' THEN 'parent'
				     ELSE 'other' END
				FROM pg_locks l JOIN pg_stat_activity a ON l.pid=a.pid WHERE a.datname=current_database() AND NOT l.granted AND l.waitstart IS NOT NULL AND l.locktype IN ('transactionid','tuple')
				AND a.wait_event_type='Lock' AND a.query_start<=l.waitstart
				AND ($1::int=0 OR $1=ANY(pg_blocking_pids(l.pid)))`, blocker)
				require.NoError(t, err)
				seen := false
				for rows.Next() {
					var id waitID
					var us int64
					var kind string
					require.NoError(t, rows.Scan(&id.pid, &id.start, &us, &kind))
					seen = seen || kind == gate
					s.waits[kind][id] = max(s.waits[kind][id], us)
				}
				require.NoError(t, rows.Err())
				rows.Close()
				if unlock != nil {
					require.True(t, time.Now().Before(deadline), "no direct %s statement wait observed within the watchdog", gate)
					if seen {
						require.NoError(t, unlock())
						unlock = nil
					}
				}
			}
		}
		require.True(t, unlock == nil, "%s lock was not observed", gate)
		require.Zero(t, failures, "failed commands including timeouts")
	}
	lookup := func() {
		for i := range clients {
			prev, b := ids[i], bindings[i]
			require.NoError(t, pool.QueryRow(ctx, `SELECT a.id,e.id FROM accounts a JOIN account_exts e ON a.id=e.account_id WHERE e.codex_account_id=$1 AND a.deleted_at IS NULL`, fmt.Sprintf("wave-%d", i)).Scan(&ids[i], &bindings[i]))
			if prev > 0 {
				require.Equal(t, b, bindings[i])
				if prev == ids[i] {
					unchanged++
				}
			}
		}
	}
	add := func(i int) error {
		name := fmt.Sprintf("wave-%d", i)
		var group *int64
		if i%2 != 0 {
			group = &groups[2*i]
		}
		result, err := svc.ImportCodexPATAccounts(ctx, []domain.CodexPATImportItem{{CodexEmail: name + "@example.invalid", CodexAccountID: name, CodexPATKey: "fixture"}}, &templates[i], group, domain.CodexImportConfig{})
		if err != nil {
			return err
		}
		if len(result.Failed) > 0 {
			return errors.New("import rejected")
		}
		return nil
	}
	for i := range clients {
		require.NoError(t, add(i))
	}
	lookup()
	gates := []string{"natural", "parent"}
	if hasWatermark {
		gates = append(gates, "watermark")
	} // No such row in the original schema.
	for _, gate := range gates {
		var deletes, transfers samples
		for range 20 {
			for i, id := range ids {
				if i%2 == 1 {
					require.NoError(t, r.SetAccountGroups(ctx, id, groups[i*2:i*2+2]))
				}
			}
			var n int
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM account_groups WHERE account_id=ANY($1)", ids[:]).Scan(&n))
			require.Equal(t, clients, n)
			wave(&deletes, gate, func(i int) error { return svc.DeleteAccount(ctx, ids[i]) })
			require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM account_groups WHERE account_id=ANY($1)", ids[:]).Scan(&n))
			ended += n
			wave(&transfers, gate, add)
			lookup()
		}
		for label, stats := range map[string]samples{"delete": deletes, "transfer": transfers} {
			if gate != "natural" {
				label += " controlled " + gate
				require.GreaterOrEqual(t, len(stats.waits[gate]), 20)
			}
			require.Len(t, stats.elapsed, clients*20)
			costDistribution(t, label+" command", stats.elapsed)
			for _, kind := range []string{"parent", "watermark", "other"} {
				var waits []int64
				for _, us := range stats.waits[kind] {
					waits = append(waits, us)
				}
				costDistribution(t, label+" sampled row waits "+kind, waits)
			}
			costDistribution(t, label+" observer", stats.gaps)
		}
	}
	var dead, live int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE a.deleted_at IS NOT NULL),count(*) FILTER(WHERE a.deleted_at IS NULL) FROM account_groups g JOIN accounts a ON a.id=g.account_id`).Scan(&dead, &live))
	t.Logf("failed commands including timeouts=%d final_dead_edges=%d final_live_edges=%d", failures, dead, live)
	t.Logf("command cohort: sum of edges right after deletion=%d unchanged IDs=%d", ended, unchanged)
	require.EqualValues(t, 2*costLegacy, dead)
	require.EqualValues(t, 2*costLive+clients/2, live)
	return
}
