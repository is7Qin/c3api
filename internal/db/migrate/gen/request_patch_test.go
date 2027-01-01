// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package gen

// request_patch_test.go 是 custom request_patch 的「0004 迁移 ↔ PostBaselineColumns」
// 互锁里**不连 PG** 的两向（spec 2026-11-26-custom-request-patch §4.2 / §9）：
//
//	(a) 0004 up/down 文本逐字钉死：迁移一经发布即不可变（账本 checksum 漂移 ⇒
//	    启动门 NotReady），改错只能新增迁移；这条锚让「改了一个字节」在评审期就红，
//	    而不是等某个已应用 0004 的库升级时才发现；
//	(b) 0004 up 的 ADD COLUMN 集 ↔ repository.PostBaselineColumns() 双向相等：
//	    多 = 0001 生成器会裁掉一列却没人补（运行期 42703）；少 = 列进了冻结的 0001
//	    （已发布库 checksum 漂移）。多/少都必须红，不能只断言「清单 ⊆ 迁移」。
//
// 文本锚的代价是「改注释也要改这里」——这是刻意的：迁移文件不是文档。

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/is7qin/c3api/internal/repository"
)

const (
	customRequestPatchUpFile   = "0004_custom_request_patch.up.sql"
	customRequestPatchDownFile = "0004_custom_request_patch.down.sql"
)

// 0005 同样逐字冻结（同 0004 的理由：已发布迁移不可变，改错只能新增迁移）。
const (
	failureEpochUpFile   = "0005_failure_epoch.up.sql"
	failureEpochDownFile = "0005_failure_epoch.down.sql"
)

// groupServiceTierForceUpFile 同样逐字冻结（同 0004 的理由：已发布迁移不可变，
// 改错只能新增迁移）。
const (
	groupServiceTierForceUpFile   = "0006_group_service_tier_force.up.sql"
	groupServiceTierForceDownFile = "0006_group_service_tier_force.down.sql"
)

// priceCacheTTLUpFile 是 0014（price_entries.cache_write_1h_per_m）的 up 文件名：
// 它给 **baseline 表**加列 ⇒ 列必须登记进 repository.PostBaselineColumns()，故进
// postBaselineUpFiles 互锁清单。（本功能原编号 0012，与远端已发布的
// 0012_probe_rule_labels 撞车 ⇒ 合并时重编号为 0014，内容不变。）
const priceCacheTTLUpFile = "0014_price_cache_ttl.up.sql"

const failureEpochUpSQL = `-- 0005_failure_epoch.up.sql — 手写迁移（**非生成物**）。
--
-- 为什么手写、为什么不重生成 0001：accounts.failure_epoch 是失效判决的新鲜度围栏
-- （spec 2026-11-28-failure-epoch-fence §4.1）。0001_baseline 一旦发布即不可变
-- （checksum 漂移 ⇒ 启动门 NotReady），所以 ent schema 新增的列**不重生成 0001**，
-- 而是登记到 repository.PostBaselineColumns()（baseline 生成器据此裁列），物理列
-- 由本迁移 ADD COLUMN 建立。
--
-- 为什么 NOT NULL DEFAULT 1 而不是可空：E 是"判决环境第几代"，0 不是合法值——
-- 事件侧 0 表示"来源未知"（fail-closed 拒绝），库里的 0 会让 guard 恒假。默认 1 同时
-- 定义"旧行的语义 = 带外代际"（本列引入之前的判决），不得解读为"从未有过判决"。
-- PG 11+ 的 ADD COLUMN 带常量默认是元数据操作，不重写表。
--
-- 为什么是 expand：只加带默认的非空列，旧二进制不读新列（回退无需 down）；回滚走
-- CLI 的 -allow-destructive（DROP COLUMN 是破坏性动作）。
SET search_path = public;

ALTER TABLE public.accounts ADD COLUMN failure_epoch bigint NOT NULL DEFAULT 1;
`

const failureEpochDownSQL = `-- 0005_failure_epoch.down.sql — 回滚 0005。
-- ROLLBACK DROPS: accounts.failure_epoch 的全部判决代际。丢列即围栏失效（旧事件
-- 不再有 E 可比对），只允许在「新版本 pod 已全部退出」后执行。
SET search_path = public;

ALTER TABLE public.accounts DROP COLUMN IF EXISTS failure_epoch;
`

// groupServiceTierForceUpSQL / groupServiceTierForceDownSQL 是 0006 两个迁移文件的
// 逐字内容（含注释与空行）。只允许按「新增迁移」的方式演进，禁止就地改。
const groupServiceTierForceUpSQL = `-- 0006_group_service_tier_force.up.sql — 手写迁移（**非生成物**）。
--
-- 为什么手写、为什么不重生成 0001：groups.service_tier_force 是分组级
-- service_tier 强制覆盖（档位 → 精确模型名 allowlist）的持久化列。0001_baseline
-- 一旦发布即不可变（checksum 漂移 ⇒ 启动门 NotReady），所以 ent schema 新增的列
-- **不重生成 0001**，而是登记到 repository.PostBaselineColumns()（baseline 生成器
-- 据此裁列），物理列由本迁移 ADD COLUMN 建立。
--
-- 为什么是 expand：只加可空列，旧二进制不读新列（回退无需 down）；回滚走 CLI 的
-- -allow-destructive（DROP COLUMN 是破坏性动作）。
--
-- 本列上层承载的 JSON 形状与校验属控制面（domain/service），迁移只管物理列。
SET search_path = public;

ALTER TABLE public.groups ADD COLUMN service_tier_force jsonb NULL;
`

const groupServiceTierForceDownSQL = `-- 0006_group_service_tier_force.down.sql — 回滚 0006。
-- ROLLBACK DROPS: groups.service_tier_force 的全部强制档位配置。丢列即强制覆盖
-- 失效（所有组回落到客户端/全局 policy 档位），只允许在「新版本 pod 已全部退出」
-- 后执行。
SET search_path = public;

ALTER TABLE public.groups DROP COLUMN IF EXISTS service_tier_force;
`

// TestFailureEpochMigrationTextIsPinned 钉住 0005 up/down 的逐字文本 + LF-only / 无 BOM。
func TestFailureEpochMigrationTextIsPinned(t *testing.T) {
	up := readMigration(t, failureEpochUpFile)
	down := readMigration(t, failureEpochDownFile)
	require.Equal(t, failureEpochUpSQL, up,
		"0005 up 文本是冻结的：列/注释的任何改动都必须新增迁移，不能就地漂移")
	require.Equal(t, failureEpochDownSQL, down,
		"0005 down 文本是冻结的")
	for name, body := range map[string]string{failureEpochUpFile: up, failureEpochDownFile: down} {
		require.NotContains(t, body, "\r", "%s 必须是 LF-only", name)
		require.False(t, strings.HasPrefix(body, "\ufeff"), "%s 不得带 UTF-8 BOM", name)
	}
}

// TestGroupServiceTierForceMigrationTextIsPinned 钉住 0006 up/down 的逐字文本 +
// LF-only / 无 BOM。
func TestGroupServiceTierForceMigrationTextIsPinned(t *testing.T) {
	up := readMigration(t, groupServiceTierForceUpFile)
	down := readMigration(t, groupServiceTierForceDownFile)
	require.Equal(t, groupServiceTierForceUpSQL, up,
		"0006 up 文本是冻结的：列/注释的任何改动都必须新增迁移，不能就地漂移")
	require.Equal(t, groupServiceTierForceDownSQL, down,
		"0006 down 文本是冻结的")
	for name, body := range map[string]string{groupServiceTierForceUpFile: up, groupServiceTierForceDownFile: down} {
		require.NotContains(t, body, "\r", "%s 必须是 LF-only", name)
		require.False(t, strings.HasPrefix(body, "\ufeff"), "%s 不得带 UTF-8 BOM", name)
	}
}

// customRequestPatchUpSQL / customRequestPatchDownSQL 是 0004 两个迁移文件的逐字
// 内容（含注释与空行）。只允许按「新增迁移」的方式演进，禁止就地改。
const customRequestPatchUpSQL = `-- 0004_custom_request_patch.up.sql — 手写迁移（**非生成物**）。
--
-- 为什么手写、为什么不重生成 0001：template_exts.request_patch 是 request_patch
-- 功能（custom 模板出站请求修饰器，spec 2026-11-26-custom-request-patch §4.2）的
-- 持久化列。0001_baseline 一旦发布即不可变（checksum 漂移 ⇒ 启动门 NotReady），
-- 所以 ent schema 新增的列**不重生成 0001**，而是登记到
-- repository.PostBaselineColumns()（baseline 生成器据此裁列），物理列由本迁移
-- ADD COLUMN 建立。
--
-- 为什么是 expand：只加可空列，旧二进制不读新列（回退无需 down）；回滚走 CLI 的
-- -allow-destructive（DROP COLUMN 是破坏性动作）。
--
-- 本列上层承载的 JSON 形状与校验属控制面（domain/service），迁移只管物理列。
SET search_path = public;

ALTER TABLE public.template_exts ADD COLUMN request_patch jsonb NULL;
`

const customRequestPatchDownSQL = `-- 0004_custom_request_patch.down.sql — 回滚 0004。
-- ROLLBACK DROPS: template_exts.request_patch 的全部 custom 请求修饰器配置。
-- 只允许在「旧版本 pod 已全部退出」后执行（见 CHANGELOG 的 down 前置条件）。
SET search_path = public;

ALTER TABLE public.template_exts DROP COLUMN IF EXISTS request_patch;
`

// readMigration 读真实迁移目录里的文件（默认目录由本包源码位置解析，与 cwd 无关）。
func readMigration(t *testing.T, name string) string {
	t.Helper()
	migrationsDir, _, err := defaultDirs()
	require.NoError(t, err)
	body, err := os.ReadFile(filepath.Join(migrationsDir, name))
	require.NoError(t, err)
	return string(body)
}

// TestCustomRequestPatchMigrationTextIsPinned 钉住 0004 up/down 的逐字文本。
func TestCustomRequestPatchMigrationTextIsPinned(t *testing.T) {
	up := readMigration(t, customRequestPatchUpFile)
	down := readMigration(t, customRequestPatchDownFile)
	require.Equal(t, customRequestPatchUpSQL, up,
		"0004 up 文本是冻结的：列/注释的任何改动都必须新增迁移，不能就地漂移")
	require.Equal(t, customRequestPatchDownSQL, down,
		"0004 down 文本是冻结的")

	// LF-only / 无 BOM：snapshotHead 只在「0004 之后再来一条迁移」时才读本文件校验，
	// 这里提前钉死——Windows 编辑器把 0004 存成 CRLF 时账本 checksum 会被规范化
	// 掩盖（canonicalSQL 吃掉换行差异），但文件字节仍不符合迁移不变量的要求。
	for name, body := range map[string]string{customRequestPatchUpFile: up, customRequestPatchDownFile: down} {
		require.NotContains(t, body, "\r", "%s 必须是 LF-only", name)
		require.False(t, strings.HasPrefix(body, "\ufeff"), "%s 不得带 UTF-8 BOM", name)
	}
}

// addColumnRE 匹配 0004 up 里真正的 ADD COLUMN 语句（public. 限定 + 行首）。
// 注释先剥掉：注释里出现 ADD COLUMN 字样不得算进互锁清单。
var addColumnRE = regexp.MustCompile(`(?m)^ALTER TABLE public\.([a-z0-9_]+) ADD COLUMN ([a-z0-9_]+) `)

// sqlCommentLineRE 剥行注释（与 migrate.validateSQL 的 commentLineRE 同形；本包
// 不能 import migrate 的内部正则，故就地声明——差异由本文件的两向断言兜底）。
var sqlCommentLineRE = regexp.MustCompile(`(?m)^\s*--.*$`)

// 0007/0008/0009 是 raw SQL 面（只建表/索引/加列，无 baseline 表 ADD COLUMN 之外的
// 登记需求），登记进互锁清单只为让「全部 baseline 之后的 up 迁移」这句话为真
// （互锁结果不变）。
//
// 0010_probe_rule_threshold / 0011_probe_legacy_contract **刻意不登记**（spec
// probe-facts-only §4.1 评审 M2）：0010 给 probe_rules（非 baseline 表）加列，登记进来
// 会让 `probe_rules.degraded_threshold` 混进 `repository.PostBaselineColumns()` 的
// baseline 裁列语义——那是「baseline 表加列」专用的机制，而 probe_rules 是 raw SQL
// 面建的表；0011 只删列，压根没有 ADD COLUMN 可登记。
//
// 0015_usage_log_cache_ttl **同样不登记**（spec 2026-12-01-cache-ttl-billing R5.2，
// 0003 先例）：它给**分区父表** usage_logs 加列，列事实源是冻结的
// usageLogColumnDefs（0001 的生成器输入），物理列由 0015 + bootstrap-only 幂等
// ALTER 提供，**不**进 repository.PostBaselineColumns() 的裁列语义。登记进来会让
// usage_logs 两列被当成 baseline 表新列，互锁结果与裁列清单同时错位。
// （本功能原编号 0013，与远端已发布的 0013_probe_threshold_contract 撞车 ⇒ 合并时
// 重编号为 0015，内容不变。）
const (
	probeRulesUpFile          = "0007_probe_rules.up.sql"
	probeObserverUpFile       = "0008_probe_observer.up.sql"
	groupPriceOverridesUpFile = "0009_group_price_overrides.up.sql"
)

// postBaselineUpFiles 是**全部** baseline 之后的手写 up 迁移（按版本序）。互锁必须
// 覆盖整批而不是只覆盖最新一条：清单里每一列都必须有某条迁移真的 ADD COLUMN 出来，
// 反过来每条迁移加的列也必须在清单里——否则 gen 会把它们写进冻结的 0001。
var postBaselineUpFiles = []string{
	customRequestPatchUpFile,
	failureEpochUpFile,
	groupServiceTierForceUpFile,
	probeRulesUpFile,
	probeObserverUpFile,
	groupPriceOverridesUpFile,
	priceCacheTTLUpFile,
	"0025_account_egress.up.sql",
	"0027_order_checkout_expiry.up.sql",
	"0028_account_reentry.up.sql",
}

// TestPostBaselineMigrationsMatchDeclaredColumns 是反向互锁：**全部** baseline 之后
// 的 up 迁移的 ADD COLUMN 集与 repository.PostBaselineColumns() **双向**相等。
func TestPostBaselineMigrationsMatchDeclaredColumns(t *testing.T) {
	fromMigration := make(map[string]struct{})
	for _, name := range postBaselineUpFiles {
		body := sqlCommentLineRE.ReplaceAllString(readMigration(t, name), "")
		for _, match := range addColumnRE.FindAllStringSubmatch(body, -1) {
			key := match[1] + "." + match[2]
			require.NotContains(t, fromMigration, key, "%s 对同一列重复 ADD COLUMN（%s）", name, key)
			fromMigration[key] = struct{}{}
		}
	}

	declared := make(map[string]struct{})
	for _, column := range repository.PostBaselineColumns() {
		key := column.Table + "." + column.Column
		require.NotContains(t, declared, key, "PostBaselineColumns 里 %s 重复声明", key)
		declared[key] = struct{}{}
	}
	require.NotEmpty(t, declared, "空的 PostBaselineColumns 会让这条互锁变成空话")

	// 逐项点名（require.Equal 的 map diff 对「哪一列多了/少了」不够可归因）。
	for key := range fromMigration {
		require.Contains(t, declared, key,
			"baseline 之后的迁移加了 %s，但 repository.PostBaselineColumns 没声明 ⇒ gen 会把它写进冻结的 0001", key)
	}
	for key := range declared {
		require.Contains(t, fromMigration, key,
			"repository.PostBaselineColumns 声明了 %s，但 baseline 之后没有迁移 ADD COLUMN 它 ⇒ 运行期 42703", key)
	}
	require.Equal(t, declared, fromMigration,
		"baseline 之后的全部 up 迁移的 ADD COLUMN 集必须与 repository.PostBaselineColumns() 双向相等")
}
