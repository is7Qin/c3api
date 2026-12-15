// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package scheduler

// 槽位会话续期 worker（spec platform-session-sticky-slots §2.2）。
//
// 槽位会话在共享存储里是**闲置过期**的（SDK 的 `StoreSlotSessionTTL` = 24h）：活跃池
// 必须周期性续期，否则一个稳定运行的池会在 24h 后丢掉键，下次构建拿到新 session ⇒
// codex 面 `prompt_cache_key` 变、上游 prompt 缓存冷启动一次（R4）。续期只能由**后台**
// 做——请求路径零 Redis 是不可动摇的不变量（`scheduler/AGENTS.md`）。
//
// 形态与 `concsync.go` 的 `AccConcSyncWorker` 一致：`Name/Start/Close/Stats` +
// 自持 ticker + `tick(ctx)` 可直调（测试直接调 tick，不用 sleep）。
//
// 边界：
//   - **只收集 `installationID != ""` 的池**。退化账号（ext 里没有安装号）的槽位键在
//     SDK 侧恒为 `ErrSlotKeyEmpty`，把它们塞进来会让每个 tick 都产生一批必然失败的
//     调用 + 每小时一条 warn——对"这个账号本来就没有跨实例会话"这个已知事实毫无信息量。
//   - 每批 ≤`slotSessionTouchBatch` 键；**整个 tick 只有一个 `slotSessionTouchTimeout`
//     预算**（spec r9 §2.2：批次之间共享同一个 `context.WithTimeout(workerCtx, 2s)`，
//     不是每批各派生一个——否则批数越多锁外的总耗时越无界）。
//   - **失败不重试本批**：`Touch` 幂等（只续期、不创建、不改值），下一 tick 重投安全。
//   - `missing` 非空 ⇒ 按账号 1/min WARN。缺键意味着"键在本实例之外消失"（池曾被
//     重建、`installation` 变化、或 24h 无人续期）——本 worker 只报告，**不重建**
//     （重建会与本实例正在用的 session 分叉，R8）。
//   - **空 tick（没有可续期的池）也算一次成功 tick**：它同样推进 `lastTickA` 并把计数
//     清零。否则"这台实例上没有任何 codex 池"的部署会让 `/ops/workers` 的
//     `last_tick_ok` 永远为 false —— 那是**永久红灯**，而红灯该表示"续期坏了"，
//     不是"这里没有可续期的东西"（与 concsync「空 tick 也记 ok」同款）。

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/is7qin/c3api/internal/identitypool"
	"github.com/is7qin/c3api/internal/worker"
	"github.com/is7qin/c3api/pkg/logx"
)

const (
	// slotSessionTouchInterval 续期周期：1 小时。相对 24h 过期有 24 次余量，单次 tick
	// 失败/慢都不会让活跃池的键过期；更密只是白烧 Redis 往返。**不是配置项**（与
	// 过期口径同源，做成旋钮只会制造"续期慢于过期"的静默配置）。
	slotSessionTouchInterval = time.Hour
	// slotSessionTouchBatch 单批 Touch 键上限。**取值只有一个来源**：
	// `identitypool.SlotSessionBatch`（池构建的 `GetOrCreateBatch` 用的是同一条分片
	// 纪律，两个 1000 就是两个会各自漂移的数字，F6）。
	slotSessionTouchBatch = identitypool.SlotSessionBatch
	// slotSessionTouchTimeout **整个 tick** 的预算（`context.WithTimeout(workerCtx, 2s)`，
	// 全部批次共享；spec r9 §2.2）。不是每批一个。
	slotSessionTouchTimeout = 2 * time.Second
	// slotSessionTouchWarnInterval 缺键/失败提示的按账号限频。
	slotSessionTouchWarnInterval = time.Minute
)

// SlotSessionWorker 槽位会话续期 worker（实现 `worker.Worker` + `handler.StatsProvider`）。
//
// store 为 nil（未装配 `scheduler.Config.SlotSessions`）⇒ Start 直接返回、tick 空转：
// 没有共享存储就没有可续期的键，这是**合法装配**而不是错误分支。
type SlotSessionWorker struct {
	store identitypool.SlotSessionStore
	sched *Scheduler
	log   *logx.Logger
	// now 限频表的时间源（构造期 time.Now；测试按实例推进，不用 sleep）。
	now func() time.Time

	mu   sync.Mutex
	warn map[int64]time.Time // accountID ⇒ 上次 WARN 时刻

	errs      atomic.Int64 // 连续失败 tick 数（恢复归零）
	tracked   atomic.Int64 // 最近一次**成功** tick 收集到的键数
	renewed   atomic.Int64 // 最近一次**成功** tick 续期成功的键数
	missing   atomic.Int64 // 最近一次**成功** tick 未命中的键数
	lastTickA atomic.Int64 // 最近一次成功 tick 的 unix-ms（0 = 从未成功）

	startOnce sync.Once
	stopOnce  sync.Once
	cancel    context.CancelFunc
	done      chan struct{}
}

// NewSlotSessionWorker 构造（零副作用：Start 才起 goroutine，Close 未 Start 时安全）。
//
// sched 用来读**当前**已发布视图的池注册表（每 tick 现读 —— 池会随 reload 换入，缓存
// 一份快照会让续期漏掉新池；与 concsync 的 collect 同款）。
func NewSlotSessionWorker(sched *Scheduler, store identitypool.SlotSessionStore, log *logx.Logger) *SlotSessionWorker {
	return &SlotSessionWorker{store: store, sched: sched, log: log, now: time.Now}
}

// Name worker 名（`/ops/workers` 的聚合键；与其它 worker 名互不重复）。
func (w *SlotSessionWorker) Name() string { return "slot-session-touch" }

// Start 非阻塞启动续期循环（幂等；自持 ctx，与 concsync 同款）。nil store 短路：
// 没有共享存储就没有续期义务，循环无存在意义。
func (w *SlotSessionWorker) Start(_ context.Context) error {
	if w.store == nil {
		return nil
	}
	w.startOnce.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		w.cancel, w.done = cancel, make(chan struct{})
		go func() {
			defer close(w.done)
			worker.Loop(ctx, w.Name(), w.log, func(ctx context.Context) {
				t := time.NewTicker(slotSessionTouchInterval)
				defer t.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						w.tick(ctx)
					}
				}
			})
		}()
	})
	return nil
}

// Close 幂等优雅停机：停 tick 即完事（续期是幂等的周期动作，没有排空义务——停机期
// 间少一次续期由 24 次余量覆盖）。
func (w *SlotSessionWorker) Close(ctx context.Context) error {
	w.stopOnce.Do(func() {
		if w.cancel == nil {
			return // 未 Start 过：Close 安全 no-op（worker 契约）
		}
		w.cancel()
		select {
		case <-w.done:
		case <-ctx.Done():
			w.log.Warn("slot-session-touch: loop stop timed out", logx.Error(ctx.Err()))
		}
	})
	return nil
}

// slotSessionTouchStats `/ops/workers` 观测快照（扁平数值，`handler.StatsProvider` 形态）。
type slotSessionTouchStats struct {
	LastTickOk        bool  `json:"last_tick_ok"`
	ConsecutiveErrors int64 `json:"consecutive_errors"`
	TrackedKeys       int64 `json:"tracked_keys"`
	Renewed           int64 `json:"renewed"`
	Missing           int64 `json:"missing"`
}

// Stats worker 观测：续期是**静默的后台动作**，这些计数是它唯一的可见面
// （`missing` 长期 > 0 = 键在别处消失，运维该看池构建日志）。
func (w *SlotSessionWorker) Stats() any {
	return slotSessionTouchStats{
		LastTickOk:        w.errs.Load() == 0 && w.lastTickA.Load() != 0,
		ConsecutiveErrors: w.errs.Load(),
		TrackedKeys:       w.tracked.Load(),
		Renewed:           w.renewed.Load(),
		Missing:           w.missing.Load(),
	}
}

// slotSessionKeyOwner 一个待续期的键 + 它属于哪个账号（缺键 WARN 用）。
type slotSessionKeyOwner struct {
	key     identitypool.SlotKey
	ownerID int64
}

// collect 收集本 tick 的续期范围：当前已发布视图里所有**有 installation** 的池的
// 全部槽位键。按账号 ID 排序（确定性顺序：日志、计数与用例断言都不依赖 map 迭代序）。
func (w *SlotSessionWorker) collect() []slotSessionKeyOwner {
	if w.sched == nil {
		return nil
	}
	v := w.sched.view.Load()
	if v == nil || v.StaticView() == nil {
		return nil
	}
	reg := v.StaticView().identityPools
	if reg == nil {
		return nil
	}
	ids := make([]int64, 0, len(reg.Pools))
	for id := range reg.Pools {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var out []slotSessionKeyOwner
	for _, id := range ids {
		pool := reg.Pools[id]
		if pool == nil {
			continue
		}
		inst := pool.InstallationID()
		if inst == "" {
			continue // 退化账号：键在 SDK 侧恒为空键错误，不参与续期
		}
		for i := range pool.Len() {
			out = append(out, slotSessionKeyOwner{
				key:     identitypool.SlotKey{InstallationID: inst, Slot: uint32(i)},
				ownerID: id,
			})
		}
	}
	return out
}

// tick 单次续期（`Start` 之外的唯一入口：用例直接调它，不用 sleep）。
//
// 空 tick（未装配 store / 视图里没有可续期的池）走 `markSuccess`：`last_tick_ok` 是
// `/ops/workers` 的红灯位，只有"续期真的坏了"才该红（见文件头边界说明）。
func (w *SlotSessionWorker) tick(ctx context.Context) {
	if w.store == nil {
		return
	}
	entries := w.collect()
	if len(entries) == 0 {
		w.markSuccess(0, 0, 0)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, slotSessionTouchTimeout)
	defer cancel()
	var renewed, missing int64
	for start := 0; start < len(entries); start += slotSessionTouchBatch {
		end := min(start+slotSessionTouchBatch, len(entries))
		batch := entries[start:end]
		keys := make([]identitypool.SlotKey, len(batch))
		for i := range batch {
			keys[i] = batch[i].key
		}
		renewedN, missed, err := w.store.Touch(ctx, keys)
		if err != nil {
			// 不重试本批：Touch 幂等，下一 tick 重投安全。
			w.onTickError(err)
			return
		}
		renewed += int64(renewedN)
		missing += int64(len(missed))
		if len(missed) > 0 {
			w.warnMissing(batch, missed)
		}
	}
	w.markSuccess(int64(len(entries)), renewed, missing)
}

// markSuccess 记一次成功 tick：清零连续失败、写三个计数与成功时刻。
//
// 空 tick 也走这里（tracked/renewed/missing 传 0）——"没有可续期的键"是**成功**，
// 不是失败（`last_tick_ok` 的语义是"最近一次 tick 没出错"）。
func (w *SlotSessionWorker) markSuccess(tracked, renewed, missing int64) {
	w.errs.Store(0)
	w.tracked.Store(tracked)
	w.renewed.Store(renewed)
	w.missing.Store(missing)
	w.lastTickA.Store(w.now().UnixMilli())
}

// warnMissing 缺键按账号限频 WARN（同一批里一个账号可能缺 K 个槽位 ⇒ 一个账号一条）。
func (w *SlotSessionWorker) warnMissing(batch []slotSessionKeyOwner, missed []identitypool.SlotKey) {
	owner := make(map[identitypool.SlotKey]int64, len(batch))
	for _, e := range batch {
		owner[e.key] = e.ownerID
	}
	for _, k := range missed {
		w.warnAccount(owner[k], "slot session key missing; keeping the local session until the next pool build",
			logx.String("installation_id", k.InstallationID), logx.Int("slot", int(k.Slot)))
	}
}

// warnAccount 按账号 1/min 限频（表挂 worker 实例；时间源可测）。
func (w *SlotSessionWorker) warnAccount(accountID int64, msg string, extra ...logx.Field) {
	now := w.now()
	w.mu.Lock()
	if last, seen := w.warn[accountID]; seen && now.Sub(last) < slotSessionTouchWarnInterval {
		w.mu.Unlock()
		return
	}
	if w.warn == nil {
		w.warn = make(map[int64]time.Time)
	}
	w.warn[accountID] = now
	w.mu.Unlock()
	w.log.Warn(msg, append([]logx.Field{logx.Int64("account_id", accountID)}, extra...)...)
}

// onTickError 记账 + 限频告警（失败没有账号归属：整批 Touch 挂了）。恢复由下一个成功
// tick 自然清零。
func (w *SlotSessionWorker) onTickError(err error) {
	w.errs.Add(1)
	w.log.Warn("slot-session-touch: touch failed; sessions expire after the store TTL if it keeps failing",
		logx.Int64("consecutive_errors", w.errs.Load()), logx.Error(err))
}
