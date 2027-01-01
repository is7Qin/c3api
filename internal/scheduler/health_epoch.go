// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A restart can restore the scalar from disk; FLUSH can reuse counters without
// changing run_id. Only the pair identifies a generation's namespace.
type healthEpoch struct{ runID, token string }

type healthStamp struct {
	healthEpoch
	gen int64
}

const healthEpochKey = "c3api:health:epoch"

// Only miniredis lacks this section. Never turn an ACL/IO failure or a
// malformed INFO response into an empty production run ID.
const healthEpochReadLua = `
local genKey, activeKey, tombHash, epochKey = KEYS[1], KEYS[2], KEYS[3], KEYS[4]
local recPrefix = '` + healthRecordPrefix + `'
local tombPrefix = '` + healthTombstonePrefix + `'
local epoch = redis.call('GET', epochKey)
local function serverRun(injected)
  local info = redis.pcall('INFO', 'server')
  if type(info) == 'table' and info.err == 'section (server) is not supported' then return injected end
  if type(info) ~= 'string' then error('health: INFO server failed') end
  local id = string.match(info, '\nrun_id:([%x]+)\r?\n')
  if not id or #id ~= 40 then error('health: missing Redis run_id') end
  return id
end
local function generation()
  local n = redis.call('GET', genKey) or '0'
  if (n ~= '0' and not string.match(n, '^[1-9]%d*$')) or #n > 19 or (#n == 19 and n > '9223372036854775807') then
    error('health: invalid generation')
  end
  return n
end
`

const healthEpochLua = healthEpochReadLua + `local function less(a, b)
  return #a < #b or (#a == #b and a < b)
end
local function accountMarker(field)
  return redis.call('GET', tombPrefix .. 'account:' .. string.match(field, '^(%d+):'))
end
-- Compare against the snapshot from BEFORE the call, never against the
-- order of replies. A new run may have restored this scalar at a lower gen.
local function ensureEpoch(seed, gen, run)
  local fresh, priorRun, prior, high = string.match(seed, '^([^:]+):([^:]*):([^:]*):(%d+)$')
  if not epoch or (run == priorRun and epoch == prior and less(gen, high)) then
    epoch = fresh
    redis.call('SET', epochKey, epoch)
  end
end
`

const healthWriteLua = healthEpochLua + `
local run = serverRun(ARGV[6])
local global = generation()
`

// All record mutations see the same logical predecessor. Both positive
// decimal generations are bounded by global, already validated as int64.
const healthRecordLua = healthWriteLua + `
local field = ARGV[1]
local recKey = recPrefix .. field
local prior = redis.call('HMGET', recKey, 'gen', 'until')
local function accountCleared()
  if not prior[1] or not epoch then return false end
  local marker = accountMarker(field)
  if not marker then return false end
  local r, token, gen = string.match(marker, '^([^:]*):([^:]+):([1-9]%d*)$')
  return r == run and token == epoch and string.match(prior[1], '^[1-9]%d*$')
    and less(prior[1], gen) and not less(global, gen)
end
local cleared = accountCleared()
`

// Regular writes can establish an epoch. A probe must instead validate the
// epoch it observed, without bootstrapping or rotating it on rejection.
const healthPrepareLua = `
ensureEpoch(ARGV[5], global, run)
`

// After all guards only. INCR's Lua number loses precision above 2^53.
const healthAdvanceLua = `
redis.call('INCR', genKey)
local gen = redis.call('GET', genKey)
`

const healthBoundaryLua = healthEpochLua + `
local run = serverRun(ARGV[1])
local gen = generation()
if ARGV[2] ~= '' then ensureEpoch(ARGV[2], gen, run) end
return {gen, run, epoch}
`

func (epoch healthEpoch) seed(high int64) string {
	return rand.Text() + ":" + epoch.runID + ":" + epoch.token + ":" + strconv.FormatInt(high, 10)
}

func (v *healthView) epochSeed() string { return v.epoch.seed(v.high) }

// Sweeps carry their own observed high across calls: a rollback witnessed
// only inside a failed pass must still invalidate the old scalar atomically.
// An ambiguous receipt supplies no seed; revalidation is read-only.
func (h *RuntimeHealth) healthBoundary(ctx context.Context, seed string) (healthStamp, error) {
	run, err := h.injectedRun(ctx)
	if err != nil {
		return healthStamp{}, err
	}
	res, err := h.client.Eval(ctx, healthBoundaryLua, healthKeys, run, seed).Result()
	if err != nil {
		return healthStamp{}, err
	}
	stamp, _, err := decodeHealthStamp(res, 3)
	return stamp, err
}

var healthKeys = []string{healthGenKey, healthActiveZSet, healthTombstoneHash, healthEpochKey}

func (h *RuntimeHealth) injectedRun(ctx context.Context) (string, error) {
	if h.runIDHook != nil {
		return h.runIDHook(ctx)
	}
	return "", nil
}

func (h *RuntimeHealth) healthMutation(ctx context.Context, script string, field, state string, revision, until, now int64, probe *healthStamp) (any, error) {
	// ClearAccount takes just the decimal account ID, not an index member.
	if _, ok := parseHealthKey(field); !ok && script != clearAccountLua {
		return nil, errors.New("health: invalid key")
	}
	run, err := h.injectedRun(ctx)
	if err != nil {
		return nil, err
	}
	v := h.view.Load()
	if probe != nil {
		// Only the high-water mark is refreshed after the probe. The CAS
		// identity always comes from the row that started it.
		high := probe.gen
		if v.epoch == probe.healthEpoch {
			high = max(high, v.high)
		}
		return h.client.Eval(ctx, script, healthKeys, field, state, revision, until, probe.gen, run, now, probe.token, probe.runID, high).Result()
	}
	return h.client.Eval(ctx, script, healthKeys, field, state, revision, until, v.epochSeed(), run, now).Result()
}

func parseGenStrict(s string) (int64, error) {
	if len(s) == 0 || s[0] < '0' || s[0] > '9' || (len(s) > 1 && s[0] == '0') {
		return 0, fmt.Errorf("health: invalid decimal %q", s)
	}
	return strconv.ParseInt(s, 10, 64)
}

func decodeHealthStamp(reply any, size int) (healthStamp, []any, error) {
	row, ok := reply.([]any)
	if !ok || len(row) != size {
		return healthStamp{}, nil, errors.New("health: invalid Redis response")
	}
	decimal, _ := row[0].(string)
	gen, err := parseGenStrict(decimal)
	if err != nil {
		return healthStamp{}, nil, err
	}
	runID, ok := row[1].(string)
	token, _ := row[2].(string)
	if !ok || strings.Contains(runID, ":") || token == "" || strings.Contains(token, ":") {
		return healthStamp{}, nil, errors.New("health: invalid Redis epoch")
	}
	return healthStamp{healthEpoch{runID, token}, gen}, row[3:], nil
}
