// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package main

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"

	"github.com/is7qin/c3api/internal/config"
	"github.com/is7qin/c3api/internal/db/migrate"
	"github.com/is7qin/c3api/internal/discovery"
	"github.com/is7qin/c3api/pkg/redisx"
)

// `-migrate up` 的**混合版本 preflight**（spec money-unit-scale §4 S2.4）。
//
// 为什么 SQL 做不了、必须写在 Go 里：判据不在库里，而在「此刻有多少实例在跑」。
// Redis discovery 的 ZSET（c3api:cluster:members）是仓库里唯一的在线实例事实源——
// 没有版本注册表（main.go 的 version 不进 /healthz，心跳 member 只有
// hostname-pid-nonce），所以「旧 pod 还在写库吗」只能靠这份心跳回答。
//
// 为什么必须**拒绝**而不是警告后继续：0016 把每个金额列原地 ×10000，且混合单位窗口
// 不可事后区分——旧二进制在新库里按旧单位读（余额显示成 ×10000、报价按 1e5 记成本），
// 新二进制在旧库里按新单位读（余额 1/10000、成本归零）。两种都无声、都资损。反例就
// 写在仓库里：`deploy/helm/templates/job-migrate.yaml` 是 `pre-install,pre-upgrade`
// hook，Job 跑的时候老副本仍在服务；`internal/db/migrate/migrate.go` 的
// `db_head > binary_head ⇒ serve + WARN` 更证明旧二进制会在新库上继续跑。所以默认
// 拒绝、由运维显式承认（`-allow-live-members`）或先缩到 0。
// 0025 虽只加列，旧实例仍会忽略出口尾项、按 K 而非独立代际读 BPS 凭据，也必须停机。
// 0028 旧实例仍会原地复活已删账号，并使用不同的并发键；必须排空、停机后统一切换。
//
// 为什么可以**绕过**：滚动升级/回滚演练场景里运维可能知道那些 member 是刚被杀掉的
// pod 的残留心跳（keyTTL=20s 内）。闸门只保证「不默认放行」，不剥夺人的判断权——
// 但那一步必须留痕，所以 flag 名叫 allow-live-members 而不是 force。
//
// 不变式破例（`-migrate up` 原本「只开 DB：不连 Redis」）：见 runMigrate 的注释。
// 破例范围被压到最小——只有「确实有待应用的停机迁移」且「未显式承认」时才开 Redis
// 连接；其余全部路径（status/verify/down/adopt，以及没有待应用迁移的 up）仍然零
// Redis 依赖。

// exclusiveUpPreflight 在应用迁移**之前**检查待应用区间里有没有「需要缩到 0」的迁移。
//
// pending 的判定复用账本（migrate.Status），不重复实现「谁会被应用」：
//   - 只认同一次 up 真的会跑到的版本：`-target` 截断了就不算（运维可能只升到 15）；
//   - 已应用的不算（Status.Pending 本来就是差值）。
func exclusiveUpPreflight(ctx context.Context, cfg *config.Config, db *sql.DB, opt migrateOptions) error {
	pending, err := pendingZeroInstanceVersions(ctx, db, opt.Target)
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil // 绝大多数部署走这里：不碰 Redis，不变式照旧
	}

	// 设置项里的金额默认值可能不是整数串（迁移会原样保留它们，那两行因此仍是旧单位）。
	// 提示放这里而不是 SQL 里：迁移文本 lint 禁止 `DO $…` 块（RAISE NOTICE 的载体），
	// 见 0016 up 文件尾部的说明。
	if slices.Contains(pending, 16) {
		reportUnscalableSettings(ctx, db)
	}

	if opt.AllowLiveMembers {
		fmt.Printf("preflight: -allow-live-members passed; skipping the live-instance check for %v\n", pending)
		return nil
	}
	live, err := liveMembers(ctx, cfg)
	if err != nil {
		// 拿不到在线实例清单就不能证明可以安全迁移。
		return fmt.Errorf("read c3api:cluster:members from Redis %s: %w (refusing to apply %v blind; fix Redis or pass -allow-live-members if you know no instance is serving)", cfg.Redis.Addr, err, pending)
	}
	if len(live) > 0 {
		return fmt.Errorf("refusing to apply %v while %d instance(s) are still heartbeating: %v\n"+
			"这些迁移必须先把实例缩到 0: scale to replicas=0, wait >= 20s so the discovery key expires (keyTTL), retry `-migrate up`, then scale back up (deploy/helm/README.md)\n"+
			"if you are certain those members are dead heartbeats, pass -allow-live-members", pending, len(live), live)
	}
	fmt.Printf("preflight: no live instance in Redis discovery; proceeding with migrations %v\n", pending)
	return nil
}

// pendingZeroInstanceVersions 返回「本次 up 真的会应用、且要求 0 个在线实例」的版本。
func pendingZeroInstanceVersions(ctx context.Context, db *sql.DB, target int64) ([]int64, error) {
	exclusive := migrate.NeedsZeroInstances()
	if len(exclusive) == 0 {
		return nil, nil
	}
	status, err := migrate.Status(ctx, db)
	if err != nil {
		return nil, err
	}
	pendingSet := make(map[int64]bool, len(status.Pending))
	for _, m := range status.Pending {
		pendingSet[m.Version] = true
	}
	var out []int64
	for _, v := range exclusive {
		if !pendingSet[v] {
			continue
		}
		if target > 0 && v > target {
			continue // `-target` 挡在它前面：这次 up 不会应用它
		}
		out = append(out, v)
	}
	return out, nil
}

// liveMembers 读 Redis discovery 的活跃 member（口径与心跳剪除一致：见
// discovery.LiveMembers）。连接走 redisx 这个全仓唯一构造点，用完即关——preflight 是
// 一次性命令行动作，不参与常驻连接池。
func liveMembers(ctx context.Context, cfg *config.Config) ([]string, error) {
	client, err := redisx.Open(redisx.Options{Addr: cfg.Redis.Addr, Password: cfg.Redis.Password, DB: cfg.Redis.DB})
	if err != nil {
		return nil, err
	}
	defer func() { _ = redisx.Close(client) }()
	// 独立短预算：preflight 不该把迁移 Job 的时间（`deploy/helm/values.yaml` 的
	// migrations.job.activeDeadlineSeconds）耗在一个挂住的 Redis 上；5s 与 redisx 的
	// pingTimeout 同量级。
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return discovery.LiveMembers(rctx, client, time.Now())
}

// unscalableSettingKeys 是 0016 会缩放的两个 settings 键（整数串金额）。
var unscalableSettingKeys = []string{"default_user_balance", "default_user_temp_balance"}

// reportUnscalableSettings 把「迁移会原样跳过、因而仍是旧单位」的设置项逐行打出来。
//
// 为什么不是错误：0016 的语义是「非法值一个字节都不改」（不猜、不四舍五入），而那两
// 行是运维可改的默认余额——脏值不该阻断整个单位升级。但也不能静默：升级后
// `default_user_balance` 若仍是 "500000"，它在新单位下等于 $0.0005（旧单位 $5），
// 新注册用户会拿到 1/10000 的默认余额。
//
// 查询失败不影响迁移（只是少一条提示），所以只打印不返回错误。
func reportUnscalableSettings(ctx context.Context, db *sql.DB) {
	rows, err := db.QueryContext(ctx,
		`SELECT key, value FROM public.settings WHERE key = ANY($1) ORDER BY key`, unscalableSettingKeys)
	if err != nil {
		fmt.Printf("preflight: cannot inspect settings for unscalable amounts: %v\n", err)
		return
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			fmt.Printf("preflight: cannot read settings row: %v\n", err)
			return
		}
		if isIntegerString(value) {
			continue
		}
		fmt.Printf("preflight: WARN settings.%s = %q is not an integer string; 0016 leaves it untouched (still the OLD unit) — fix it manually to the new unit (1e-9 USD)\n", key, value)
	}
	if err := rows.Err(); err != nil {
		fmt.Printf("preflight: cannot read settings rows: %v\n", err)
	}
}

// isIntegerString 是 0016 里 `value ~ '^-?[0-9]+$'` 的 Go 侧同款判据（可选的负号 + 至少
// 一位数字）。两处必须一致：SQL 决定缩不缩放，这里决定提不提示。
func isIntegerString(v string) bool {
	if v == "" {
		return false
	}
	if v[0] == '-' {
		v = v[1:]
	}
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
	}
	return true
}
