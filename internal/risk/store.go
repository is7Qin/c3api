// SPDX-License-Identifier: AGPL-3.0-or-later

package risk

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json/v2"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	indexKey   = "c3api:risk:v1:expiry"
	detailsKey = "c3api:risk:v1:details"
	changesKey = "c3api:risk:v1:changes"
	deletedKey = "c3api:risk:v1:deleted"
	metaKey    = "c3api:risk:v1:meta"
	batchSize  = 256
	rowArgs    = 6
)

var keys = []string{indexKey, detailsKey, changesKey, deletedKey, metaKey}

func opaque(id sessionID) string { return base64.RawURLEncoding.EncodeToString(id[:]) }

func parseID(s string) (id sessionID, ok bool) {
	if len(s) != base64.RawURLEncoding.EncodedLen(len(id)) {
		return id, false
	}
	n, err := base64.RawURLEncoding.Strict().Decode(id[:], []byte(s))
	return id, err == nil && n == len(id)
}

// The revision index stores just the latest change per digest, not every hit.
// At most 8192 deleted digests retain a release/expiry cutoff. On eviction the
// revision floor forces lagging replicas to rebuild; only manual releases
// advance the time and causal floors for triggers with no individual fence.
const common = `
local idx,details,changes,deleted,meta = unpack(KEYS)
local now = tonumber(ARGV[1])
local function decimal(n) return string.format('%.0f',n) end
local function change(id)
  local rev = redis.call('HINCRBY',meta,'rev',1)
  redis.call('ZADD',changes,rev,id)
  return rev
end
local function cutoff(id)
  return math.max(tonumber(redis.call('HGET',meta,id) or 0),tonumber(redis.call('HGET',meta,'before') or 0))
end
local function remove(id,expiry)
  -- Only a manual release fences triggers. Keep just the interval and
  -- count for a renewal observed before expiry but flushed after purge.
  if expiry then
    local row = redis.call('HGET',details,id)
    if row then
      local first,count = string.match(row,'^(%d+):%d+:(%d+):')
      redis.call('HSET',meta,'expired:'..id,first..':'..count..':'..decimal(expiry))
    end
  else
    redis.call('HDEL',meta,'expired:'..id)
  end
  redis.call('ZREM',idx,id)
  redis.call('HDEL',details,id)
  local rev = change(id)
  redis.call('ZADD',deleted,rev,id)
  if not expiry then
    redis.call('HSET',meta,id,decimal(math.max(now,cutoff(id))),'released:'..id,decimal(rev))
  end
end
local function trim()
  local extra = redis.call('ZCARD',deleted)-8192
  if extra <= 0 then return end
  local old = redis.call('ZRANGE',deleted,0,extra-1,'WITHSCORES')
  local before = tonumber(redis.call('HGET',meta,'before') or 0)
  local released = tonumber(redis.call('HGET',meta,'release_floor') or 0)
  for i=1,#old,2 do
    local id = old[i]
    before = math.max(before,tonumber(redis.call('HGET',meta,id) or 0))
    released = math.max(released,tonumber(redis.call('HGET',meta,'released:'..id) or 0))
    redis.call('HDEL',meta,id,'expired:'..id,'released:'..id)
    if not redis.call('ZSCORE',idx,id) then redis.call('ZREM',changes,id) end
  end
  redis.call('ZREMRANGEBYRANK',deleted,0,extra-1)
  redis.call('HSET',meta,'floor',old[#old],'before',decimal(before),'release_floor',decimal(released))
end
local function purge()
  local expired = redis.call('ZRANGEBYSCORE',idx,'-inf',ARGV[1],'WITHSCORES','LIMIT',0,256)
  for i=1,#expired,2 do remove(expired[i],tonumber(expired[i+1])) end
end
`

// Metadata stays opaque to Lua (in particular, int64 IDs never go through
// cjson doubles). Every script writes at most 256 rows plus a bounded purge.
const mutateLua = common + `
local cap,release = tonumber(ARGV[3]),ARGV[4]
if release ~= '' then
  local row = redis.call('HGET',details,release)
  if row and tonumber(string.match(row,'^%d+:(%d+):')) > now then return {'conflict','0'} end
end
redis.call('HSETNX',meta,'epoch',ARGV[2])
local epoch = redis.call('HGET',meta,'epoch')
purge()
if release ~= '' then
  remove(release)
  trim()
  return {epoch,redis.call('HGET',meta,'rev')}
end
local active = redis.call('ZCOUNT',idx,'('..ARGV[1],'+inf')
local floor = tonumber(redis.call('HGET',meta,'release_floor') or 0)
local full,stale = 0,0
for i=5,#ARGV,6 do
  local id,expires,metadata = ARGV[i],tonumber(ARGV[i+1]),ARGV[i+2]
  local score = tonumber(redis.call('ZSCORE',idx,id) or 0)
  if score > 0 and score <= now then remove(id,score); score=0 end
  local fence = cutoff(id)
  local released = math.max(floor,tonumber(redis.call('HGET',meta,'released:'..id) or 0))
  local uncertain = released > 0 and (ARGV[i+4] ~= epoch or tonumber(ARGV[i+5]) < released)
  local first,last,count = math.huge,0,0
  for t in string.gmatch(ARGV[i+3],'%d+') do
    local at = tonumber(t)
    if uncertain or at <= fence or expires <= now then stale=stale+1
    else first=math.min(first,at); last=math.max(last,at); count=count+1 end
  end
  if count > 0 then
    if score == 0 and active >= cap then full=full+count
    else
      -- A peer may have already started a new row at or after expiry.
      -- Only a trigger bridging the old interval consumes its count.
      local expired = redis.call('HGET',meta,'expired:'..id)
      if expired then
        local f,n,untilAt = string.match(expired,'^(%d+):(%d+):(%d+)$')
        if first < tonumber(untilAt) then
          first=math.min(first,tonumber(f)); count=count+tonumber(n)
          redis.call('HDEL',meta,'expired:'..id)
        end
      end
      if score == 0 then
        active=active+1
      else
        local old = redis.call('HGET',details,id)
        local f,l,n,data = string.match(old,'^(%d+):(%d+):(%d+):(.*)$')
        first=math.min(first,tonumber(f)); count=count+tonumber(n)
        if tonumber(l) > last then last=tonumber(l); expires=score; metadata=data end
      end
      redis.call('HSET',details,id,decimal(first)..':'..decimal(last)..':'..decimal(count)..':'..metadata)
      redis.call('HEXPIRE',details,math.ceil((expires-now)/1000000)+1,'FIELDS',1,id)
      redis.call('ZADD',idx,decimal(expires),id)
      change(id)
    end
  end
end
trim()
return {full,stale}
`

// Disable the driver's automatic retry after a lost reply, including EOF.
type onceCmd struct{ *redis.Cmd }

func (onceCmd) NoRetry() bool { return true }

func appendRow(args []any, id sessionID, r *batchRow) []any {
	metadata, _ := json.Marshal(r.Event) // bounded, validated UTF-8 strings and integers only
	times := make([]byte, 0, 17*len(r.times))
	for _, at := range r.times {
		times = strconv.AppendInt(times, at, 10)
		times = append(times, ',')
	}
	return append(args, opaque(id), r.until, metadata, times, r.seen.epoch, r.seen.rev)
}

func (e *Engine) mutate(ctx context.Context, now int64, capacity int, release string, batch []any) (*watermark, error) {
	args := []any{"eval", mutateLua, len(keys)}
	for _, k := range keys {
		args = append(args, k)
	}
	args = append(args, now, rand.Text(), capacity, release)
	cmd := onceCmd{redis.NewCmd(ctx, append(args, batch...)...)}
	if err := e.rdb.Process(ctx, cmd); err != nil {
		return nil, domain.ErrRiskUnavailable
	}
	if release != "" {
		out, err := cmd.StringSlice()
		if err != nil || len(out) != 2 || out[0] == "" {
			return nil, domain.ErrRiskUnavailable
		}
		if out[0] == "conflict" {
			return nil, domain.ErrRiskConflict
		}
		rev, err := strconv.ParseInt(out[1], 10, 64)
		if err != nil || rev < 1 {
			return nil, domain.ErrRiskUnavailable
		}
		return &watermark{out[0], rev}, nil
	}
	counts, err := cmd.Int64Slice()
	if err != nil || len(counts) != 2 {
		return nil, domain.ErrRiskUnavailable
	}
	e.capacityDropped.Add(counts[0])
	e.staleDropped.Add(counts[1])
	return nil, nil
}

func (e *Engine) Release(ctx context.Context, s string) error {
	id, ok := parseID(s)
	if !ok {
		return domain.ErrRiskInvalid
	}
	at := e.now().UnixMicro()
	seen, err := e.mutate(ctx, at, 0, s, nil)
	if err != nil {
		return err
	}
	e.publishMu.Lock()
	defer e.publishMu.Unlock()
	e.releases++ // invalidate reads that began before the delete completed
	v := e.view.Load()
	ed := viewEdit{view: *v}
	if seen.epoch != v.seen.epoch || seen.rev > v.seen.rev {
		ed.seen = seen
	}
	if m, found := v.shards[id[0]][id]; found && m.first <= at {
		ed.set(id, mark{})
	}
	e.view.Store(&ed.view)
	return nil
}

// On a gap start at zero, retaining the head at that instant as a coverage
// boundary. Mutations move IDs forward, so changes during recovery cannot be
// skipped. A later gap beyond the boundary restarts the same bounded walk.
var syncScript = redis.NewScript(common + `
if ARGV[5]=='1' then purge(); trim() end
local epoch = redis.call('HGET',meta,'epoch') or ''
local head = tonumber(redis.call('HGET',meta,'rev') or 0)
local floor = tonumber(redis.call('HGET',meta,'floor') or 0)
local cursor,boundary = tonumber(ARGV[3]),tonumber(ARGV[4])
local reset = '0'
if epoch ~= ARGV[2] or cursor > head or math.max(cursor,boundary) < floor then
  reset='1'; cursor=0; boundary=head
end
local out = {epoch,reset,decimal(boundary),decimal(cursor),decimal(head)}
if cursor < head then
  local delta = redis.call('ZRANGEBYSCORE',changes,'('..decimal(cursor),'+inf','WITHSCORES','LIMIT',0,ARGV[6])
  for i=1,#delta,2 do
    local id = delta[i]
    local score = redis.call('ZSCORE',idx,id)
    local first = '0'
    if score and tonumber(score)>now then
      first = string.match(redis.call('HGET',details,id),'^(%d+):')
      if not first then return redis.error_reply('invalid risk record') end
    else score='0' end
    out[#out+1]=id; out[#out+1]=first; out[#out+1]=decimal(tonumber(score))
  end
  out[4]=decimal(tonumber(delta[#delta]) or head)
end
return out
`)

type progress struct {
	epoch            string
	cursor, boundary int64
}

func (e *Engine) sync(ctx context.Context) error {
	e.publishMu.Lock()
	v, releases := e.view.Load(), e.releases
	e.publishMu.Unlock()
	p := e.progress
	var ed *viewEdit
	var head int64 // causal evidence does not advance the incremental cursor
	for i := range 16 {
		out, err := syncScript.Run(ctx, e.rdb, keys, e.now().UnixMicro(), p.epoch, p.cursor, p.boundary, i == 0, batchSize).StringSlice()
		if err != nil || len(out) < 5 || (len(out)-5)%3 != 0 {
			return domain.ErrRiskUnavailable
		}
		head, err = strconv.ParseInt(out[4], 10, 64)
		if err != nil || head < 0 {
			return domain.ErrRiskUnavailable
		}
		p.epoch = out[0]
		p.boundary, err = strconv.ParseInt(out[2], 10, 64)
		if err != nil {
			return domain.ErrRiskUnavailable
		}
		p.cursor, err = strconv.ParseInt(out[3], 10, 64)
		if err != nil {
			return domain.ErrRiskUnavailable
		}
		if out[1] == "1" {
			ed = new(viewEdit)
		}
		if ed == nil && (len(out) > 5 || v.seen.epoch != p.epoch || v.seen.rev != head) {
			ed = &viewEdit{view: *v}
		}
		for j := 5; j < len(out); j += 3 {
			id, ok := parseID(out[j])
			first, err1 := strconv.ParseInt(out[j+1], 10, 64)
			until, err2 := strconv.ParseInt(out[j+2], 10, 64)
			if !ok || err1 != nil || err2 != nil || (until != 0 && (first <= 0 || first >= until)) {
				return domain.ErrRiskUnavailable
			}
			ed.set(id, mark{first, until})
		}
		if len(out) < 5+batchSize*3 {
			break
		}
	}
	e.publishMu.Lock()
	defer e.publishMu.Unlock()
	if releases != e.releases {
		return nil
	}
	e.progress = p
	if ed != nil {
		current := e.view.Load()
		ed.policy, ed.activated = current.policy, current.activated
		ed.seen = &watermark{p.epoch, head}
		e.view.Store(&ed.view)
	}
	return nil
}

// A rank span is logarithmic plus the bounded window, even for deep pages.
// The opaque last consumed digest is also the tie-breaker for equal scores.
var pageScript = redis.NewScript(`
local total = redis.call('ZCOUNT',KEYS[1],'('..ARGV[1],'+inf')
local start = 0
if ARGV[2] ~= '' then
  local rank = redis.call('ZREVRANK',KEYS[1],ARGV[2])
  if not rank then return {'-1','0'} end
  start=rank+1
end
local result = {tostring(total),tostring(start)}
if start < total then
  local ids = redis.call('ZREVRANGE',KEYS[1],start,math.min(total,start+tonumber(ARGV[3]))-1,'WITHSCORES')
  for i=1,#ids,2 do
    local data=redis.call('HGET',KEYS[2],ids[i])
    if not data then return redis.error_reply('missing risk record') end
    result[#result+1]=ids[i]; result[#result+1]=string.format('%.0f',tonumber(ids[i+1])); result[#result+1]=data
  end
end
return result
`)

func (e *Engine) Search(ctx context.Context, f domain.RiskFilter) (domain.RiskPage, error) {
	var page domain.RiskPage
	if !validFilter(f) {
		return page, domain.ErrRiskInvalid
	}
	p, err := e.Policy(ctx)
	if err != nil {
		return page, err
	}
	limit := f.Limit
	if limit == 0 {
		limit = 20
	}
	cursor := f.Cursor
	f.Limit, f.Cursor = 0, ""
	window := batchSize
	if f == (domain.RiskFilter{}) {
		window = limit
	}
	page.Now, page.Capacity = e.now().UTC(), p.Capacity
	out, err := pageScript.Run(ctx, e.rdb, keys[:2], page.Now.UnixMicro(), cursor, window).StringSlice()
	if err != nil || len(out) < 2 || (len(out)-2)%3 != 0 {
		return domain.RiskPage{}, domain.ErrRiskUnavailable
	}
	total, err1 := strconv.Atoi(out[0])
	start, err2 := strconv.Atoi(out[1])
	if err1 != nil || err2 != nil {
		return domain.RiskPage{}, domain.ErrRiskUnavailable
	}
	if total < 0 {
		return domain.RiskPage{}, domain.ErrRiskInvalid
	}
	page.Total, page.Warning = total, total*5 >= p.Capacity*4
	page.Rows = make([]domain.RiskRecord, 0, limit)
	for j := 2; j < len(out); j += 3 {
		r, ok := record(out[j], out[j+1], out[j+2], p.Mode)
		if !ok {
			return domain.RiskPage{}, domain.ErrRiskUnavailable
		}
		start++
		if matches(f, r, page.Now) {
			page.Rows = append(page.Rows, r)
		}
		if len(page.Rows) == limit || j+3 == len(out) {
			if start < total {
				page.NextCursor = r.ID
			}
			break
		}
	}
	return page, nil
}

func record(id, score, raw, mode string) (domain.RiskRecord, bool) {
	var ev Event
	parts := strings.SplitN(raw, ":", 4)
	if len(parts) != 4 || json.Unmarshal([]byte(parts[3]), &ev) != nil || ev.KeyID <= 0 || !validSession(ev.Session) ||
		!validSource(ev.Source) || (ev.Model != "" && !validSession(ev.Model)) || opaque(digest(ev.KeyID, ev.Session)) != id {
		return domain.RiskRecord{}, false
	}
	first, err1 := strconv.ParseInt(parts[0], 10, 64)
	last, err2 := strconv.ParseInt(parts[1], 10, 64)
	count, err3 := strconv.Atoi(parts[2])
	expires, err4 := strconv.ParseInt(score, 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || count < 1 || first <= 0 || first > last || last >= expires {
		return domain.RiskRecord{}, false
	}
	return domain.RiskRecord{ID: id, UserID: ev.UserID, KeyID: ev.KeyID, GroupID: ev.GroupID, AccountID: ev.AccountID,
		Session: ev.Session, Source: ev.Source, Model: ev.Model, Mode: mode, Type: "cyber_policy", Count: count,
		FirstAt: time.UnixMicro(first).UTC(), LastAt: time.UnixMicro(last).UTC(), ExpiresAt: time.UnixMicro(expires).UTC()}, true
}

func validFilter(f domain.RiskFilter) bool {
	if f.Cursor != "" {
		if _, ok := parseID(f.Cursor); !ok {
			return false
		}
	}
	return f.Limit >= 0 && f.Limit <= 100 && min(f.UserID, f.KeyID, f.GroupID, f.AccountID) >= 0 &&
		(f.Mode == "" || validMode(f.Mode)) && (f.Source == "" || validSource(f.Source)) && (f.Type == "" || f.Type == "cyber_policy") &&
		(f.Session == "" || validSession(f.Session)) && len(f.Model) <= maxSessionBytes &&
		f.MinCount >= 0 && (f.MaxCount == 0 || f.MaxCount >= f.MinCount) &&
		(f.FirstTo.IsZero() || !f.FirstTo.Before(f.FirstFrom)) && (f.LastTo.IsZero() || !f.LastTo.Before(f.LastFrom)) &&
		(f.ExpiresTo.IsZero() || !f.ExpiresTo.Before(f.ExpiresFrom)) &&
		(f.MinRemainingSeconds == nil || *f.MinRemainingSeconds >= 0) && (f.MaxRemainingSeconds == nil || *f.MaxRemainingSeconds >= 0) &&
		(f.MinRemainingSeconds == nil || f.MaxRemainingSeconds == nil || *f.MinRemainingSeconds <= *f.MaxRemainingSeconds)
}

func matches(f domain.RiskFilter, r domain.RiskRecord, now time.Time) bool {
	remaining := int64(r.ExpiresAt.Sub(now) / time.Second)
	return (f.KeyID == 0 || f.KeyID == r.KeyID) && (f.UserID == 0 || f.UserID == r.UserID) &&
		(f.GroupID == 0 || f.GroupID == r.GroupID) && (f.AccountID == 0 || f.AccountID == r.AccountID) &&
		(f.Source == "" || f.Source == r.Source) && (f.Session == "" || f.Session == r.Session) &&
		(f.Mode == "" || f.Mode == r.Mode) && strings.Contains(r.Model, f.Model) &&
		r.Count >= f.MinCount && (f.MaxCount == 0 || r.Count <= f.MaxCount) &&
		!r.FirstAt.Before(f.FirstFrom) && (f.FirstTo.IsZero() || !r.FirstAt.After(f.FirstTo)) &&
		!r.LastAt.Before(f.LastFrom) && (f.LastTo.IsZero() || !r.LastAt.After(f.LastTo)) &&
		!r.ExpiresAt.Before(f.ExpiresFrom) && (f.ExpiresTo.IsZero() || !r.ExpiresAt.After(f.ExpiresTo)) &&
		(f.MinRemainingSeconds == nil || remaining >= *f.MinRemainingSeconds) && (f.MaxRemainingSeconds == nil || remaining <= *f.MaxRemainingSeconds)
}
