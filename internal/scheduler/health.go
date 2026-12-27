// SPDX-License-Identifier: AGPL-3.0-or-later
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

// HealthState enumerates runtime health projection states.
// Severity order: OPEN > RETRY_AFTER > PROBING > READY.
type HealthState int

const (
	StateOPEN HealthState = iota
	StateRetryAfter
	StateProbing
	StateReady
)

func (s HealthState) String() string {
	switch s {
	case StateOPEN:
		return "OPEN"
	case StateRetryAfter:
		return "RETRY_AFTER"
	case StateProbing:
		return "PROBING"
	case StateReady:
		return "READY"
	default:
		return "UNKNOWN"
	}
}

// severity returns numeric severity for EffectiveState comparison.
// Higher value = more severe, consistent with OPEN>RETRY_AFTER>PROBING>READY.
func (s HealthState) severity() int {
	switch s {
	case StateOPEN:
		return 4
	case StateRetryAfter:
		return 3
	case StateProbing:
		return 2
	case StateReady:
		return 1
	default:
		return 0
	}
}

// HealthKey is the immutable composite key account+quality+identity+revision.
// quality is either a QualityClassID hex or "*" for wildcard (account scope).
//
// Identity 是**候选身份指纹 I**（CandidateFingerprint 的 hex）。
// 为什么 I 必须进键：模板侧改动（例如 strip_image_tools 翻转）会改变 I，却
// **既不改变 K**（K 是账号的 identity_revision，模板写入不推进任何账号的 K），
// **也不改变质量类**——只按 (account, quality, K) 落键的话，身份已经变了，旧
// 判决却仍会被查询到并继续生效。把 I 放进键之后，旧记录对新 I 天然不可达，
// 等价于"无记录"（即 READY），这正是"模板侧身份变化必须作废在途工件"的落点。
//
// IdentityRevision 是**身份代际 K**（identity_revision），不是客户端 CAS 令牌
// C（lifecycle_revision）。健康记录按 K 隔离：K 推进 ⇒ 旧记录不再被查询。
// 命名承重——泛化的 Revision 会让调用点把 C 静默传进来（历史上曾如此，导致
// 写下的记录在 EffectiveState 的 K 查询下永不命中）。
type HealthKey struct {
	AccountID        int64
	Quality          string // hex or "*"
	Identity         string // 候选身份指纹 hex
	IdentityRevision int64
}

func (k HealthKey) String() string {
	return fmt.Sprintf("%d:%s:%s:%d", k.AccountID, k.Quality, k.Identity, k.IdentityRevision)
}

func parseHealthKey(s string) (HealthKey, bool) {
	id, rest, _ := strings.Cut(s, ":")
	quality, rest, _ := strings.Cut(rest, ":")
	identity, version, _ := strings.Cut(rest, ":")
	account, err := parseGenStrict(id)
	if err != nil || identity == "" || identity == "*" || quality == "" {
		return HealthKey{}, false
	}
	rev, err := parseGenStrict(version)
	return HealthKey{AccountID: account, Quality: quality, Identity: identity, IdentityRevision: rev}, err == nil
}

// healthEntry is the immutable per-key record stored in Redis HASH and view.
type healthEntry struct {
	Key        HealthKey   `json:"key"`
	State      HealthState `json:"state"`
	Generation int64       `json:"gen"`
	Revision   int64       `json:"rev"`
	UpdatedAt  int64       `json:"updated_at"` // unix milli
	TTLms      int64       `json:"ttl_ms"`
	ExpiresAt  int64       `json:"expires_at"` // HASH 的绝对 until（unix milli，跨进程稳定）
}

const (
	healthGenKey          = "c3api:health:generation"
	healthActiveZSet      = "c3api:health:active"
	healthTombstoneHash   = "c3api:health:tombstone"
	healthTombstonePrefix = "c3api:health:tombstone:"
	healthRecordPrefix    = "c3api:health:record:"
	healthSyncInterval    = 500 * time.Millisecond
	healthProbeInterval   = 1 * time.Second
	healthCleanupBound    = 100

	// healthMaxTTL 冷却记录的硬上界（31d）。Lua 里同一数值以字面量
	// 2678400000 出现（脚本看不到 Go 常量），TestThrottleUntilHardCap31d
	// 用「PTTL 精确等于 healthMaxTTL」行为上钉死两者相等——改一边不改另一边
	// 必须判红。
	healthMaxTTL = 31 * 24 * time.Hour
)

var (
	ErrProbeStaleRevision = errors.New("health probe: stale revision")

	// throttleLua latch 面（Throttle / ThrottleUntil）：原子写健康记录——generation /
	// revision / 记录 HASH / 活动 ZSET / tombstone / TTL，**可建、可改**。补拉面见
	// extendCooldownLua：两脚本的共享核心**逐字相同**（KEYS/ARGV 绑定、31d 双夹、
	// until 规范化、只延长、六步写入、回执），分叉即安全不变量被破；唯一的
	// 代码差异是对方多出的补拉三闸。
	//
	// ARGV 逐位同义契约见脚本 ARGV 注释（ARGV[1]=field … ARGV[7]=nowMs）；Go 侧只有
	// healthMutation 一处构造实参，两脚本共用同一份 KEYS/ARGV 顺序。
	//
	// 不变量（由哪一行保证）：
	//   - untilMs 是正数（过去/零抬到 now+1s）：由 untilMs 的两行夹取保证；读路径
	//     把非正 until 当坏记录，故过去的 ResetAt 也必须落成合法记录。
	//   - eff ≥ untilMs-nowMs > 0：保留有效截止，两条路径都不缩短。
	//   - TTL 也只延长：跨实例时钟有偏差时，PTTL 可能大于按本地时钟算的剩余时长。
	//   - 硬上界 31d 双夹：本次 until 与历史 until/PTTL 都夹，旧坏值不得把新记录
	//     带过 31d；与 Go 侧 healthMaxTTL 对齐（见该常量注释）。
	//
	// 为什么不用 Redis TIME：本仓的 ResetAt / ExpiresAt 记账全用调用方本地时钟
	// （currentMs），Lua 里另起一套时钟会让同一事件有两个基准，机器间偏差直接
	// 变成提前/延后过期。now_ms 由调用方传入。
	//
	// 四个既有不变量保持原顺序：gen 递增 → 记录 HASH → 活动 ZSET → tombstone 清理。
	cooldownStartLua = healthRecordLua + `
-- ARGV[1]=field ARGV[2]=state ARGV[3]=rev ARGV[4]=untilMs ARGV[5]=epochSeed ARGV[6]=testRun ARGV[7]=nowMs
local state = ARGV[2]
local rev = ARGV[3]
local untilMs = tonumber(ARGV[4])
local nowMs = tonumber(ARGV[7])
local minTTL = 1000
local maxTTL = 2678400000
local nowPlusMax = nowMs + maxTTL
-- 业务截止必须是**正数**：读路径把非正 until 当坏记录（冻结视图），所以过去/零值
-- 统一抬到 now+1s（与旧实现「过去 ResetAt ⇒ 1s」等价）。正的亚秒截止是合法输入，
-- 不做下夹——调用方/测试用它模拟快速到期，抬到 1s 会改变既有语义。
if untilMs <= nowMs then untilMs = nowMs + minTTL end
if untilMs > nowPlusMax then untilMs = nowPlusMax end    -- 超长按 31d 上界截
local oldTTL = cleared and 0 or redis.call('PTTL', recKey)
if oldTTL > maxTTL then oldTTL = maxTTL end              -- 旧坏值不得突破硬上界
local raw = not cleared and prior[2]
local oldUntil
-- 与读面一致：只接受正的规范十进制 int64，先判界再转 Lua number。
if raw and not less('9223372036854775807', raw) and string.match(raw, '^[1-9]%d*$') then
  oldUntil = math.min(tonumber(raw), nowPlusMax)
end
`
	cooldownFinishLua = `if oldUntil and oldUntil > untilMs then untilMs = oldUntil end
local eff = untilMs - nowMs
if oldTTL > eff then eff = oldTTL end                   -- 跨实例时钟偏差也不得缩短 PTTL
` + healthAdvanceLua + `redis.call('HSET', recKey, 'state', state, 'gen', gen, 'rev', rev, 'ttl', eff, 'until', untilMs)
redis.call('PEXPIRE', recKey, eff)
redis.call('ZADD', activeKey, gen, field)
redis.call('HDEL', tombHash, field)
redis.call('DEL', tombPrefix .. field)
return {gen, run, epoch, state, untilMs, eff}
`
	throttleLua = cooldownStartLua + healthPrepareLua + cooldownFinishLua

	// extendCooldownLua 补拉面（ExtendCooldown）：只延长一条**仍然存在、状态相同、
	// 未过截止**的记录；拒绝（返回 0）不 INCR、不写任何键。latch 面见 throttleLua：
	// 共享核心**逐字相同**，本脚本只多下面三道闸——那是两脚本唯一的代码差异。
	//
	// 三闸是「一条冷却只能被它自己那条判决延长」的唯一边界：迟到的补拉不得新建
	// 运维已清除的冷却、改写 5xx 的 OPEN、或复活自然到期的记录。
	extendCooldownLua = cooldownStartLua + `-- 补拉三闸（相对 throttleLua 唯一的代码差异）：必须放在 INCR 之前——拒绝路径
-- （返回 0）不得产生任何写副作用。只看「是否存在 + 状态是否相同 + 截止是否有效且未过」，
-- 正是补拉与运维恢复/其他失败类别/自然到期之间的边界；latch 面不做此检查（可建、可改）。
-- EXISTS 与下一行的 state 闸门对「记录不存在」等价（HGET 返回 false）；保留它是把「不存在」显式化。
if redis.call('EXISTS', recKey) == 0 then return 0 end
if redis.call('HGET', recKey, 'state') ~= state then return 0 end
if not oldUntil or oldUntil <= nowMs then return 0 end
` + healthPrepareLua + cooldownFinishLua

	// A zero-count clear must still resolve old-run keys absent from the index.
	clearAccountLua = healthWriteLua + `
local accId = ARGV[1]
local ttl = ARGV[4]
local quota = '` + healthQuotaHash + `'
redis.call('HGET', quota, '@' .. accId) -- check type before INCR
` + healthPrepareLua + healthAdvanceLua + `
local marker = run .. ':' .. epoch .. ':' .. gen
redis.call('SET', tombPrefix .. 'account:' .. accId, marker, 'PX', ttl)
-- Quota evidence can arrive long after the ordinary tomb expires. Mask every
-- old field atomically; Sync reclaims the physical rows in bounded chunks.
redis.call('HSET', quota, '@' .. accId, marker)
local prefix = accId .. ':'
local plen = string.len(prefix)
local cleared = 0
local members = redis.call('ZRANGE', activeKey, 0, -1)
for i = 1, #members do
  local field = members[i]
  if string.sub(field, 1, plen) == prefix then
    redis.call('DEL', recPrefix .. field)
    redis.call('ZREM', activeKey, field)
    redis.call('HSET', tombHash, field, gen)
    redis.call('SET', tombPrefix .. field, run .. ':' .. epoch .. ':' .. gen, 'PX', ttl)
    cleared = cleared + 1
  end
end
return {gen, run, epoch, cleared}
`
	// Public MarkReady accepts any live state. Probes additionally require
	// their original epoch and PROBING, for both deletion and reopen.
	readyStartLua = healthRecordLua + `
local ttl = ARGV[4]
`
	recordGuardLua = `
if cleared or prior[1] ~= expectedGen or redis.call('HGET', recKey, 'rev') ~= ARGV[3] then return 0 end
`
	readyFinishLua = healthAdvanceLua + `redis.call('DEL', recKey)
redis.call('ZREM', activeKey, field)
redis.call('HSET', tombHash, field, gen)
redis.call('SET', tombPrefix .. field, run .. ':' .. epoch .. ':' .. gen, 'PX', ttl)
return {gen, run, epoch}
`
	readyLua = readyStartLua + `local expectedGen = ARGV[2]` + recordGuardLua + `
if less(global, expectedGen) then return 0 end
` + healthPrepareLua + readyFinishLua

	// ARGV[5] replaces the epoch seed with the observed record gen. A newer
	// global counter is fine; a rewind may reuse this gen and must not write.
	probeGuardLua = `
local expectedGen = ARGV[5]
if epoch ~= ARGV[8] or run ~= ARGV[9] or less(global, ARGV[10]) then return 0 end
if redis.call('HGET', recKey, 'state') ~= 'PROBING' then return 0 end
` + recordGuardLua
	probeReadyLua = readyStartLua + probeGuardLua + readyFinishLua
	probeOpenLua  = cooldownStartLua + probeGuardLua + cooldownFinishLua
)

// ProbeFunc is injected probe function for a single health key.
// Returns nil on success, error on failure (failure reopen).
type ProbeFunc func(context.Context, HealthKey) error

// RuntimeHealth is the atomic RuntimeHealth Redis/view/probe core; no Rule/SDK integration.
// Confirmed writes and validated sweeps merge into one immutable view by
// account+quality+identity+revision. The serving path only loads this root.
// Uses worker.GoLoop for loops; selfID/rendezvous injected at construction, probe
// injected once at Start (loop spawn 前单次交接——循环启动后只读，无回填读写竞态）.
// Two consecutive successes clear a matching live PROBING record; failure reopens it.
// OPEN/RETRY_AFTER 不探测，到期由 Sync 处理。重启丢失的记录即使转为 PROBING
// 仍属旧 epoch，不探测、不放行，直到确认新记录或明确清除。
// 同步写面（如人工恢复）不得直接创建 PROBING，避免账号可选性依赖可选的探针环。
type RuntimeHealth struct {
	client     *redis.Client
	selfID     string
	members    func() []string
	rendezvous func(key string, members []string) string
	probeFn    ProbeFunc
	retryQuota func(context.Context)
	log        *logx.Logger

	view          atomic.Pointer[healthView]
	publishMu     sync.Mutex
	syncMu        sync.Mutex
	lastQuotaWarn int64 // protected by syncMu, milliseconds

	permit       chan struct{}
	firstSuccess map[HealthKey]healthStamp // owned by the tick holding permit

	now       func() time.Time
	syncHook  func(stage string)
	runIDHook func(context.Context) (string, error)

	startOnce sync.Once
	cancel    context.CancelFunc
	// syncDone/probeDone GoLoop 完成信号（Start 存入，Close join——同
	// conc-sync/quality-sync 停机纪律：Close 返回后不再有循环在跑）。
	// lastSyncOkMs/syncErrors/lastTickOk 编译道外的健康道新鲜度观测
	//（Stats 冷路径原子读）。
	syncDone     <-chan struct{}
	probeDone    <-chan struct{}
	lastSyncOkMs atomic.Int64
	syncErrors   atomic.Int64
	// probeErrors counts failed probe-side apply writes (MarkReady after two
	// successes / reopen Throttle after a failed probe): a swallowed error here
	// used to leave no trace. Unwired client (nil) makes both writes fail, which
	// is exactly the observable seam tests exercise.
	probeErrors atomic.Int64
	lastTickOk  atomic.Bool
}

// NewRuntimeHealth constructs the core. members may be nil (single instance).
// rendezvous may be nil (defaults to simple hash). probe 不在此处注入——它是
// Start 期依赖（组合根在 sched/codex 就绪后构造真 probe，Start 期一次性交接）；
// Start 前 nil probe fail-closed（doProbe 恒失败，记录停在 OPEN/PROBING，绝不 READY）。
func NewRuntimeHealth(client *redis.Client, selfID string, members func() []string, log *logx.Logger) *RuntimeHealth {
	h := &RuntimeHealth{
		client:  client,
		selfID:  selfID,
		members: members,
		log:     log,
		permit:  make(chan struct{}, 1),
		now:     time.Now,
	}
	if h.members == nil {
		h.members = func() []string { return []string{selfID} }
	}
	if h.rendezvous == nil {
		h.rendezvous = rendezvousOwner
	}
	h.view.Store(&healthView{})
	h.permit <- struct{}{}
	return h
}

func (h *RuntimeHealth) currentMs() int64 {
	if h.now != nil {
		return h.now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

// rendezvousOwner is the default rendezvous (highest FNV-1a weight) for probe
// owner election. The weight is a standard FNV-1a 64-bit hash over member||key
// using the package's single shared basis/prime (fnvOffset64/fnvPrime64), so
// every FNV site in scheduler agrees on the same hash family.
//
// Fix (behavior change): the basis here was historically the truncated 19-digit
// 1469598103934665603, which skewed the weight distribution and could elect a
// non-canonical probe owner. Unifying on fnvOffset64 normalizes probe-owner
// election only; ExploreHash/CacheAffinityHash already used the standard basis.
func rendezvousOwner(key string, members []string) string {
	if len(members) == 0 {
		return ""
	}
	var best string
	var bestScore uint64
	for i, m := range members {
		var hash uint64 = fnvOffset64
		for _, b := range []byte(m) {
			hash ^= uint64(b)
			hash *= fnvPrime64
		}
		hash *= fnvPrime64 // member/key separator (mirrors ExploreHash's per-field step)
		for _, b := range []byte(key) {
			hash ^= uint64(b)
			hash *= fnvPrime64
		}
		if i == 0 || hash > bestScore {
			bestScore = hash
			best = m
		}
	}
	return best
}

// Name satisfies worker.Worker.
func (h *RuntimeHealth) Name() string { return "runtime-health" }

// Start launches sync and probe loops via worker.GoLoop, no raw go/Sleep/Background.
// probe 是 Start 期依赖：循环 spawn 之前单次交接（h.probeFn = probe），循环
// 启动后只读——Start 后不存在回填写入，消除回填读写竞态。nil probe 保持
// fail-closed（doProbe 恒失败）。
func (h *RuntimeHealth) Start(ctx context.Context, probe ProbeFunc, retryQuota ...func(context.Context)) error {
	h.startOnce.Do(func() {
		h.probeFn = probe
		if len(retryQuota) != 0 {
			h.retryQuota = retryQuota[0]
		}
		c, cancel := context.WithCancel(ctx)
		h.cancel = cancel
		h.syncDone = worker.GoLoop(c, "runtime-health-sync", h.log, h.syncLoop)
		h.probeDone = worker.GoLoop(c, "runtime-health-probe", h.log, h.probeLoop)
	})
	return nil
}

// Close stops loops and joins their completion signals (bounded by ctx):
// orderly shutdown — a nil return guarantees no sync/probe tick can still run.
// context.CancelFunc is idempotent, so every caller (concurrent or retry)
// independently joins the same done signals: a deadline-limited Close reports
// the incomplete join as an error without permanently suppressing a later
// successful join (no stopOnce — the once would be consumed by the timeout).
func (h *RuntimeHealth) Close(ctx context.Context) error {
	if h.cancel == nil {
		return nil // 未 Start：Close 安全 no-op（worker 契约）
	}
	h.cancel()
	for _, d := range []<-chan struct{}{h.syncDone, h.probeDone} {
		select {
		case <-d:
		default:
			select {
			case <-d:
			case <-ctx.Done():
				h.log.Warn("runtime-health close timeout, loop still running", logx.Error(ctx.Err()))
				return fmt.Errorf("health: close join incomplete: %w", ctx.Err())
			}
		}
	}
	return nil
}

func (h *RuntimeHealth) syncLoop(ctx context.Context) {
	t := time.NewTicker(healthSyncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := h.Sync(ctx); err != nil {
				h.syncErrors.Add(1)
				h.lastTickOk.Store(false)
				continue
			}
			h.lastSyncOkMs.Store(h.currentMs())
			h.lastTickOk.Store(true)
			if h.retryQuota != nil {
				h.retryQuota(ctx)
			}
		}
	}
}

func (h *RuntimeHealth) probeLoop(ctx context.Context) {
	t := time.NewTicker(healthProbeInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.probeTick(ctx)
		}
	}
}

// ThrottleUntil latch 面：绝对截止，**可建可改**（use_reset 带 ResetAt）。
// 把健康记录写到截止时刻 until（只延长，不缩短）：记录不存在时创建，存在时按
// max 只延长。
//
// 入参是绝对时间而不是相对 TTL：同一账号可能被多实例、重复 429、补拉结果反复
// 写同一条记录，相对值每换算一次就漂一次；绝对值只会收敛到最晚的那个。Lua 侧
// 用 PTTL 与 HGET until 取 max，因此并发写不会把长冷却改短；上界 31d 在 Go 与
// Lua 两侧各夹一次。
//
// now 取自 h.currentMs（与 ExpiresAt 记账同一个时钟），不读 Redis TIME。
func (h *RuntimeHealth) ThrottleUntil(ctx context.Context, key HealthKey, state HealthState, until time.Time) (int64, error) {
	return h.writeCooldown(ctx, key, state, until, throttleLua, nil)
}

// ExtendCooldown 补拉面：只延长**仍存在 + 同 state + 截止有效且未过**的记录；
// 拒绝返回 (0,nil)，不推进 generation、不写任何键，调用方按拒绝计数。
//
// 这是 429 补拉与运维手动恢复（ClearAccount）、其他失败类别
// （5xx 的 OPEN 判决）以及自然到期之间的唯一边界：迟到的补拉只能延长"它自己
// 那条判决"，绝不能把已被清除/改写/过期的冷却复活。
func (h *RuntimeHealth) ExtendCooldown(ctx context.Context, key HealthKey, state HealthState, until time.Time) (int64, error) {
	return h.writeCooldown(ctx, key, state, until, extendCooldownLua, nil)
}

// writeCooldown publishes only the values Redis chose, including both maxima.
func (h *RuntimeHealth) writeCooldown(ctx context.Context, key HealthKey, state HealthState, until time.Time, script string, probe *healthStamp) (int64, error) {
	if h.client == nil {
		return 0, fmt.Errorf("health: no redis")
	}
	if state < StateOPEN || state > StateProbing {
		return 0, errors.New("health: invalid cooldown state")
	}
	now := h.currentMs()
	res, err := h.healthMutation(ctx, script, key.String(), state.String(), key.IdentityRevision, until.UnixMilli(), now, probe)
	if err != nil {
		return 0, err
	}
	if res == int64(0) && (script == extendCooldownLua || probe != nil) {
		return 0, nil
	}
	stamp, vals, err := decodeHealthStamp(res, 6)
	if err != nil {
		return 0, err
	}
	expires, _ := vals[1].(int64)
	ttl, _ := vals[2].(int64)
	if stamp.gen == 0 || vals[0] != state.String() || expires <= now || ttl <= 0 || ttl > healthMaxTTL.Milliseconds() || ttl < expires-now {
		return 0, errors.New("health: invalid cooldown receipt")
	}
	entry := healthEntry{Key: key, State: state, Generation: stamp.gen, Revision: key.IdentityRevision, UpdatedAt: now, TTLms: ttl, ExpiresAt: expires}
	if err := h.publishReceipt(ctx, stamp, healthFact{entry: entry}, nil); err != nil {
		return 0, err
	}
	return stamp.gen, nil
}

// Throttle latch 面：相对 TTL，**可建可改**（保留既有调用点语义）。
// 换算成绝对 until 后走 ThrottleUntil，因此**同样只延长**——短冷却不会覆盖
// 已有长冷却。非正 TTL 沿用既有 30s 兜底。
func (h *RuntimeHealth) Throttle(ctx context.Context, key HealthKey, state HealthState, ttl time.Duration) (int64, error) {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return h.ThrottleUntil(ctx, key, state, time.UnixMilli(h.currentMs()+ttl.Milliseconds()))
}

// MarkReady attempts Lua READY atomic generation/revision/record HASH/active ZSET/tombstone/TTL
func (h *RuntimeHealth) MarkReady(ctx context.Context, key HealthKey, expectedGen int64, ttl time.Duration) (int64, error) {
	return h.markReady(ctx, key, expectedGen, ttl, nil)
}

func (h *RuntimeHealth) markReady(ctx context.Context, key HealthKey, expectedGen int64, ttl time.Duration, probe *healthStamp) (int64, error) {
	if h.client == nil {
		return 0, fmt.Errorf("health: no redis")
	}
	if expectedGen <= 0 {
		return 0, errors.New("health: stale generation")
	}
	ttlMs := ttl.Milliseconds()
	if ttlMs <= 0 {
		ttlMs = 30000
	}
	script := readyLua
	if probe != nil {
		script = probeReadyLua
	}
	res, err := h.healthMutation(ctx, script, key.String(), strconv.FormatInt(expectedGen, 10), key.IdentityRevision, ttlMs, 0, probe)
	if err != nil {
		return 0, err
	}
	if res == int64(0) {
		if probe != nil {
			return 0, nil
		}
		return 0, errors.New("health: stale generation")
	}
	stamp, _, err := decodeHealthStamp(res, 3)
	if err != nil || stamp.gen <= expectedGen {
		return 0, errors.New("health: invalid ready receipt")
	}
	if err := h.publishReceipt(ctx, stamp, healthFact{entry: healthEntry{Key: key}, observed: stamp.gen, tomb: stamp}, nil); err != nil {
		return 0, err
	}
	return stamp.gen, nil
}

// ClearAccount 原子清掉该账号活动索引里的健康记录（所有 quality / 所有代际），
// 返回清掉的字段数。即使为零也写账号墓碑；已知但缺索引的旧 HASH 由 Sync 复核清理。
//
// client 未装配（测试/降级）时 no-op 返回 0：健康面本就不可用，无记录可清。
func (h *RuntimeHealth) ClearAccount(ctx context.Context, accountID int64) (int64, error) {
	if h.client == nil {
		return 0, nil
	}
	if accountID <= 0 {
		return 0, errors.New("health: invalid clear account")
	}
	beforeClear := h.view.Load().shards[uint8(accountID)]
	res, err := h.healthMutation(ctx, clearAccountLua, strconv.FormatInt(accountID, 10), "", 0, 30000, 0, nil)
	if err != nil {
		return 0, fmt.Errorf("health: clear account %d: %w", accountID, err)
	}
	stamp, vals, err := decodeHealthStamp(res, 4)
	if err != nil {
		return 0, err
	}
	count, ok := vals[0].(int64)
	if !ok || count < 0 || stamp.gen == 0 {
		return 0, errors.New("health: invalid clear receipt")
	}
	fact := healthFact{entry: healthEntry{Key: HealthKey{AccountID: accountID}}, clear: true, tomb: stamp}
	if err := h.publishReceipt(ctx, stamp, fact, beforeClear); err != nil {
		return 0, err
	}
	return count, nil
}

// EffectiveState returns the worse of route and account-scope health for
// this fingerprint and revision. A different identity has its own decisions.
func (h *RuntimeHealth) EffectiveState(accountID int64, quality, identity string, identityRevision int64) HealthState {
	state, _ := h.reservationHealth(HealthKey{accountID, quality, identity, identityRevision}, 0, time.Time{})
	return state
}

// Both the decision and dispatch fence come from one immutable root. The
// wildcard hit is the only place a reservation can see a quota constraint.
func (h *RuntimeHealth) reservationHealth(key HealthKey, failureEpoch int64, entered time.Time) (HealthState, *QuotaOrigin) {
	v := h.view.Load()
	if v == nil {
		return StateReady, nil
	}
	s := v.shards[uint8(key.AccountID)]
	if s == nil {
		return StateReady, v.origin
	}
	best := StateReady
	q, origin := s.loneQuota, s.loneOrigin
	if q != nil {
		key.Quality = "*"
		if key != s.loneKey {
			return StateReady, v.origin
		}
	} else {
		if entry, ok := s.entries[key]; ok {
			best = entry.State
		}
		key.Quality = "*"
		row, ok := s.entries[key]
		if !ok {
			return best, v.origin
		}
		best = min(best, row.State) // HealthState is ordered worst first
		if row.pending != nil || row.isolated {
			return min(best, StateRetryAfter), nil
		}
		q, origin = row.quota, row.origin
		if q == nil {
			return best, v.origin
		}
	}
	if origin.seen.healthEpoch != v.epoch || (failureEpoch != 0 && q.FailureEpoch != failureEpoch) {
		return min(best, StateRetryAfter), nil
	}
	if q.Stage == 0 {
		return best, origin
	}
	if !entered.IsZero() && entered.UnixMilli() >= q.NextCheckAt {
		if best == StateReady && failureEpoch == q.FailureEpoch {
			return StateProbing, origin
		}
		return min(best, StateProbing), nil
	}
	return min(best, StateRetryAfter), nil
}

// View returns a copy of current immutable view for testing.
func (h *RuntimeHealth) View() map[HealthKey]healthEntry {
	v := h.view.Load()
	if v == nil {
		return nil
	}
	out := make(map[HealthKey]healthEntry)
	now := h.currentMs()
	for k, row := range v.entries {
		if e, ok := row.projection(k, now); ok {
			out[k] = e
		}
	}
	return out
}

// ViewRunID returns current view runID for testing.
func (h *RuntimeHealth) ViewRunID() string {
	v := h.view.Load()
	if v == nil {
		return ""
	}
	// Preserve the old diagnostic when the entire view is retained.
	var run string
	for _, row := range v.entries {
		if row.epoch == v.epoch || (run != "" && run != row.epoch.runID) {
			return v.epoch.runID
		}
		run = row.epoch.runID
	}
	if run != "" {
		return run
	}
	return v.epoch.runID
}

// AccountHealth 账号级冷却聚合（spec 2026-11-14 §3.1）：该账号**所有** HealthKey
// 里最严重的一档，以及**该档**的最早到期时刻与命中键数。三字段描述同一档——
// State 是档位、Until 是这档里最早恢复的时刻、Routes 是这档里的键数（一个键 =
// 一个 账号×质量类×身份×代际 组合，即一条候选路由）。
//
// 严重度 open > retry_after > probing > ready（与 HealthState.severity 同序）。
type AccountHealth struct {
	State  string    // "open" | "retry_after" | "probing" | "ready"
	Until  time.Time // 该档最早到期时刻（UTC）；Zero = 无到期
	Routes int       // 该档命中的 HealthKey 数
}

// accountHealthState 把内部 HealthState 投影成契约小写标识（openapi Account.health.state）。
func accountHealthState(s HealthState) string {
	switch s {
	case StateOPEN:
		return "open"
	case StateRetryAfter:
		return "retry_after"
	case StateProbing:
		return "probing"
	default:
		return "ready"
	}
}

// minExpiresAt 取两个到期时刻（unix ms）的较早者；0 表示未设置（不参与比较）。
func minExpiresAt(cur, cand int64) int64 {
	if cand <= 0 {
		return cur
	}
	if cur <= 0 || cand < cur {
		return cand
	}
	return cur
}

// AccountHealth 账号级冷却聚合：**只读**投影（不改健康状态、不触发同步）。
// 无任何该账号的 entry ⇒ ok=false（前端按「无冷却记录」处理，与 READY 区分）。
func (h *RuntimeHealth) AccountHealth(accountID int64) (AccountHealth, bool) {
	v := h.view.Load()
	if v == nil {
		return AccountHealth{}, false
	}
	var (
		found   bool
		best    HealthState
		bestSev int
		untilMs int64
		routes  int
	)
	s := v.shards[uint8(accountID)]
	if s == nil {
		return AccountHealth{}, false
	}
	now := h.currentMs()
	for k, row := range s.entries {
		if k.AccountID != accountID {
			continue
		}
		e, ok := row.projection(k, now)
		if !ok {
			continue
		}
		sev := e.State.severity()
		switch {
		case !found || sev > bestSev:
			found, best, bestSev = true, e.State, sev
			untilMs, routes = e.ExpiresAt, 1
		case sev == bestSev:
			routes++
			untilMs = minExpiresAt(untilMs, e.ExpiresAt)
		}
	}
	if !found {
		return AccountHealth{}, false
	}
	out := AccountHealth{State: accountHealthState(best), Routes: routes}
	if untilMs > 0 {
		out.Until = time.UnixMilli(untilMs).UTC()
	}
	return out, true
}

// probeTick only probes current-epoch PROBING rows. One permit protects the
// probe and its history; keeping only this tick's first successes drops orphaned keys.
func (h *RuntimeHealth) probeTick(ctx context.Context) {
	select {
	case <-h.permit:
		defer func() { h.permit <- struct{}{} }()
	default:
		return
	}
	view := h.view.Load()
	if view == nil {
		return
	}
	members := h.members()
	var next map[HealthKey]healthStamp
	for key, entry := range view.entries {
		if entry.State != StateProbing || entry.epoch != view.epoch || h.rendezvous(key.String(), members) != h.selfID {
			continue
		}
		// Sync can change the root epoch during an earlier probe yet retain this row unchanged.
		latest := h.view.Load()
		current, ok := latest.lookup(key)
		if latest.epoch != entry.epoch || !ok || current.State != StateProbing ||
			current.epoch != entry.epoch || current.Generation != entry.Generation {
			continue
		}
		stamp := healthStamp{entry.epoch, entry.Generation}
		err := h.doProbe(ctx, key)
		switch {
		case err == nil:
			if prev, ok := h.firstSuccess[key]; !ok || prev != stamp {
				if next == nil {
					next = make(map[HealthKey]healthStamp)
				}
				next[key] = stamp
				continue
			}
			_, err = h.markReady(ctx, key, stamp.gen, 30*time.Second, &stamp)
		case errors.Is(err, ErrProbeStaleRevision):
			continue
		default:
			until := time.UnixMilli(h.currentMs()).Add(30 * time.Second)
			_, err = h.writeCooldown(ctx, key, StateOPEN, until, probeOpenLua, &stamp)
		}
		if err != nil {
			h.probeErrors.Add(1)
			h.log.Warn("health probe apply failed", logx.Int64("account_id", key.AccountID), logx.Error(err))
		}
	}
	h.firstSuccess = next
}

func (h *RuntimeHealth) doProbe(ctx context.Context, key HealthKey) error {
	if h.probeFn == nil {
		return fmt.Errorf("no probe")
	}
	return h.probeFn(ctx, key)
}
