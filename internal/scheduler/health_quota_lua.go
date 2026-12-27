// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

// Validate a whole bounded chunk before deleting anything. The token and
// generation can survive a Redis restart; a changed proof or rewrite must win.
const healthQuotaOrphanLua = healthBatchStartLua + `
local quota = '` + healthQuotaHash + `'
local fields = {}
for i = 5, #ARGV, 3 do
  local field, prior, proof = ARGV[i], ARGV[i+1], ARGV[i+2]
  local marker = redis.call('HGET', quota, '@' .. string.match(field, '^(%d+):'))
  local token, clear = string.match(proof, '^[^:]*:([^:]+):([1-9]%d*)$')
  local version = string.match(prior, '^([1-9]%d*):')
  if marker ~= proof or token ~= epoch or less(gen, clear) or not less(version, clear) then
    error('health: quota clear changed')
  end
  local current = redis.call('HGET', quota, field)
  if current then
    if current ~= prior then error('health: quota orphan changed') end
    fields[#fields+1] = field
  end
end
if #fields > 0 then redis.call('HDEL', quota, unpack(fields)) end
return {gen, run, epoch}
`

// One field per identity, plus @account = run:token:gen for explicit recovery.
// No TTL: expiry grants the right to compete for review, not normal admission.
const healthQuotaLua = healthWriteLua + `
local quota = '` + healthQuotaHash + `'
local field, op, failure, seen, high = unpack(ARGV, 1, 5)
if epoch ~= ARGV[7] or run ~= ARGV[8] or less(global, high) then return 0 end
local version, sourceCycle, sourceRound, owner, route = unpack(ARGV, 9, 13)
local marker = redis.call('HGET', quota, '@' .. string.match(field, '^(%d+):'))
local clear
if marker then
  local t, g = string.match(marker, '^[^:]*:([^:]+):([1-9]%d*)$')
  if not g or less('9223372036854775807', g) then error('health: invalid quota clear') end
  if t == epoch then
    if less(global, g) or less(seen, g) then return 0 end
    clear = g
  end
end

local prior, cleared, cycle, round, lease = '0', '0', '0', '0', '0'
local stage, estimate, reset, retry, rule, leaseUntil, nextAt = 0, 0, 0, 0, 0, 0, 0
local raw = redis.call('HGET', quota, field)
if raw and clear then
  local priorGen = string.match(raw, '^([1-9]%d*):')
  if priorGen == clear then error('health: conflicting quota clear') end
  if priorGen and less(priorGen, clear) then raw = false end
end
if raw then
  -- Never round a generation or E through a Lua double, even on readback.
  local p = {}
  if #raw > 259 then error('health: oversized quota record') end
  for n in string.gmatch(raw .. ':', '([^:]*):') do
    if (n ~= '0' and not string.match(n, '^[1-9]%d*$')) or less('9223372036854775807', n) then
      error('health: invalid quota decimal')
    end
    p[#p+1] = n
  end
  if #p ~= 13 or p[1] == '0' or p[2] == '0' then error('health: invalid quota record') end
  if less(global, p[1]) or p[2] ~= failure then return 0 end
  prior, cleared, cycle, round, lease = p[1], p[3], p[4], p[5], p[11]
  stage, estimate, reset, retry, rule = tonumber(p[6]), tonumber(p[7]), tonumber(p[8]), tonumber(p[9]), tonumber(p[10])
  leaseUntil, nextAt = tonumber(p[12]), tonumber(p[13])
  if stage == 0 then
    if cleared ~= prior or cycle ~= '0' or round ~= '0' or lease ~= '0' or
       math.max(estimate, reset, retry, rule, leaseUntil, nextAt) ~= 0 then error('health: invalid quota fence') end
  elseif math.max(estimate, reset, retry, rule, leaseUntil, nextAt) >= 9007199254740992 or
         stage > 3 or not less(cleared, cycle) or less(round, cycle) or less(prior, round) or
         (stage == 1) ~= (cycle == round) or estimate == 0 or
         nextAt ~= math.max(reset > 0 and reset or estimate, retry, rule) or
         (lease == '0' and leaseUntil ~= 0) or
         (lease ~= '0' and (not less(round, lease) or less(prior, lease) or leaseUntil >= estimate or reset ~= 0)) then
    error('health: invalid quota state')
  end
end

local clock = redis.call('TIME')
local now = tonumber(clock[1])*1000 + math.floor(tonumber(clock[2])/1000)
local ttl, minimum, notBefore, resetAt = tonumber(ARGV[14]), tonumber(ARGV[15]), tonumber(ARGV[16]), tonumber(ARGV[17])
-- The 31d usage-window sanity check does not cap an independent retry bound.
if resetAt <= now or resetAt > now + 2678400000 then resetAt = 0 end
if notBefore <= now or notBefore >= 9007199254740992 then notBefore = 0 end
local intervals = {600000, 18000000, 604800000}
local sameRound = raw and sourceCycle == cycle and sourceRound == round
local exact = sameRound and version == prior
local confirm = false
if op == 'retire' then
  -- A peer may already have deleted the field. Attest absence only in
  -- this epoch, beyond the observed version; do not write or advance gen.
  if not raw and less(version, global) then return -1 end
  if not exact or owner ~= '0' then return 0 end
elseif op == 'claim' then
  if not exact or stage == 0 or owner ~= '0' or now < nextAt or ttl <= 0 then return 0 end
  if redis.call('EXISTS', recPrefix .. field, recPrefix .. route) ~= 0 then return 0 end
  leaseUntil = now + ttl
  estimate, reset = leaseUntil + intervals[stage], 0
elseif op == 'window' then
  -- A claim closes this round to enrichment, even if its owner disappears.
  if not sameRound or stage == 0 or owner ~= '0' or lease ~= '0' or less(version, round) or
     less(prior, version) or resetAt <= reset then return 0 end
  reset = resetAt
elseif op == 'exhausted' and owner == '0' then
  if sourceCycle ~= '0' or sourceRound ~= '0' or (version ~= '0' and version ~= cleared) or less(seen, cleared) then return 0 end
  if stage == 0 then
    confirm = true
  else
    -- Residual ordinary dispatches never start a new round or re-anchor a duration.
    if stage ~= 1 or lease ~= '0' then return 0 end
    if resetAt <= (reset > 0 and reset or estimate) then resetAt = 0 end
    if notBefore <= retry and resetAt == 0 then return 0 end
    retry, reset = math.max(retry, notBefore), math.max(reset, resetAt)
  end
else
  if not exact or owner == '0' or owner ~= lease or now >= leaseUntil then return 0 end
  if op == 'exhausted' then
    confirm = true
  elseif op == 'uncertain' then
    leaseUntil, estimate, retry = 0, now + intervals[stage], math.max(retry, notBefore)
  elseif op ~= 'completed' then
    return 0
  end
end
` + healthAdvanceLua + `
if op == 'retire' then
  redis.call('HDEL', quota, field)
  return {gen, run, epoch, ''}
elseif op == 'completed' then
  cleared, cycle, round, lease = gen, '0', '0', '0'
  stage, estimate, reset, retry, rule, leaseUntil = 0, 0, 0, 0, 0, 0
elseif op == 'claim' then
  lease = gen
elseif confirm then
  if stage == 0 then cycle = gen end
  stage, round, lease, leaseUntil = math.min(stage+1, 3), gen, '0', 0
  estimate, reset, retry = now + intervals[stage], resetAt, notBefore
  rule = minimum > 0 and now + minimum or 0
end
nextAt = math.max(reset > 0 and reset or estimate, retry, rule)
local function ms(n) return string.format('%.0f', n) end
local row = table.concat({gen, failure, cleared, cycle, round, stage, ms(estimate), ms(reset),
                          ms(retry), ms(rule), lease, ms(leaseUntil), ms(nextAt)}, ':')
redis.call('HSET', quota, field, row)
return {gen, run, epoch, row}
`
