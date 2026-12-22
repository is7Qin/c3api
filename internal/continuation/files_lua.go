// SPDX-License-Identifier: AGPL-3.0-or-later
package continuation

// Only timestamps pass through Lua numbers. Owner IDs are part of the key;
// account, template, revision and file metadata stay in the opaque wire value.
const fileIndexLua = `
local index, prefix = KEYS[1], '` + filePrefix + `'
local clock = redis.call('TIME')
local now = tonumber(clock[1])
local millis = now * 1000 + math.ceil(tonumber(clock[2]) / 1000)
local maxAge = 86400
local ceiling = now + maxAge
local indexTTL = redis.call('PTTL', index)
if indexTTL == -1 or indexTTL > maxAge * 1000 or redis.call('ZCARD', index) > 100 then error('invalid file index') end
`

const publishFileLua = fileIndexLua + `
local id, wire = ARGV[1], ARGV[2]
local expiry = math.min(tonumber(ARGV[4]), ceiling)
if tonumber(ARGV[3]) > now or expiry * 1000 <= millis then return 'invalid' end
if redis.call('EXISTS', prefix .. id) == 1 then return 'conflict' end
redis.call('ZREMRANGEBYSCORE', index, '-inf', now)
if redis.call('ZSCORE', index, id) then return 'conflict' end
-- A lost record must not block an owner at capacity until a list runs.
if redis.call('ZCARD', index) == 100 then
  for _, member in ipairs(redis.call('ZRANGE', index, 0, 99)) do
    if #member > 64 then return 'invalid' end
    if redis.call('EXISTS', prefix .. member) == 0 then redis.call('ZREM', index, member) end
  end
  if redis.call('ZCARD', index) == 100 then return 'limit' end
end
local latest = redis.call('ZREVRANGE', index, 0, 0, 'WITHSCORES')
local deadline = math.max(expiry, tonumber(latest[2]) or 0)
if deadline > ceiling or deadline % 1 ~= 0 then return 'invalid' end
-- Lua errors do not roll back ZADD. Check the undo permission before
-- creating a possibly new index, then undo just our member on write failure.
if redis.acl_check_cmd and not redis.acl_check_cmd('ZREM', index, id) then error('file rollback denied') end
redis.call('ZADD', index, expiry, id)
if redis.pcall('EXPIREAT', index, deadline) ~= 1 or
   redis.pcall('SET', prefix .. id, wire, 'EXAT', expiry).err then
  redis.call('ZREM', index, id)
  error('file publish failed')
end
return expiry * 1000 - millis
`

// Compare absolute Redis deadlines, not a relative TTL sampled at another
// instant. A short score must never shorten a longer global ID fence.
const fileRowLua = fileIndexLua + `
local function row(id)
  if #id > 64 then error('invalid file member') end
  local expiry = tonumber(redis.call('ZSCORE', index, id))
  if not expiry or expiry * 1000 <= millis or indexTTL <= 0 then return nil end
  local key = prefix .. id
  local deadline = redis.call('PEXPIRETIME', key)
  if deadline == -2 then return nil end
  if deadline == -1 or deadline > expiry * 1000 or expiry > ceiling or expiry % 1 ~= 0 then error('invalid file expiry') end
  return {id, redis.call('GETRANGE', key, 0, 4095), expiry, math.min(indexTTL, expiry * 1000 - millis)}, deadline < expiry * 1000
end
`

const readFilesLua = fileRowLua + `
local list = #ARGV == 0
local ids = list and redis.call('ZRANGE', index, 0, 99) or ARGV
local rows = {}
for _, id in ipairs(ids) do
  local entry, shortened = row(id)
  if shortened then return 'invalid' end
  if entry then
    table.insert(rows, entry)
  elseif list then
    redis.call('ZREM', index, id)
  else
    return {}
  end
end
return rows
`

const revokeFileLua = fileRowLua + `
local id = ARGV[1]
local entry, shortened = row(id)
if not entry then return 'missing' end
if entry[2] ~= ARGV[2] then return 'conflict' end
if entry[3] <= tonumber(ARGV[3]) or entry[3] > tonumber(ARGV[4]) then return 'invalid' end
-- Never carry a shortened TTL into the fence or authorize a remote DELETE on drift.
redis.call('SET', prefix .. id, '', 'EXAT', entry[3])
redis.call('ZREM', index, id)
if shortened then return 'invalid' end
return entry[4]
`
