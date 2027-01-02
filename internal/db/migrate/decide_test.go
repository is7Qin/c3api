// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package migrate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDecideFourStates 钉住启动门的四态判定（spec §2.5）——它不碰数据库，所以
// 「水位怎么折成模式」这条规则有独立证据，不依赖 PG 用例是否跑得起来。
//
// 四个状态里最容易退化的两个：
//   - ③（库比二进制新）必须 serve：这是 k8s 回退部署的唯一救命路径，写成
//     readonly 等于"回退一次全站停服"；
//   - ①（库落后）必须 readonly 且**不是** fatal：进程要活着让 /readyz 说话。
func TestDecideFourStates(t *testing.T) {
	t.Run("database behind required version is readonly", func(t *testing.T) {
		d := Decide(Verdict{DBHead: RequiredVersion - 1, BinaryHead: 2, BinaryContract: 0})
		require.Equal(t, ModeReadonly, d.Mode)
		require.False(t, d.Ready())
		require.Contains(t, d.Reason, "-migrate up", "不可服务时必须给出下一步动作")
		require.Empty(t, d.Warnings)
	})

	t.Run("contract ahead of binary is readonly", func(t *testing.T) {
		d := Decide(Verdict{
			DBHead: 2, DBContract: 2, BinaryHead: 2, BinaryContract: 0,
			Problems: []string{"database contract head 2 is ahead of binary contract head 0"},
		})
		require.Equal(t, ModeReadonly, d.Mode)
		require.Contains(t, d.Reason, "contract head")
	})

	t.Run("checksum drift is readonly", func(t *testing.T) {
		d := Decide(Verdict{
			DBHead: RequiredVersion, BinaryHead: RequiredVersion,
			Problems: []string{"checksum mismatch for 0001_baseline: recorded=aa current=bb"},
		})
		require.Equal(t, ModeReadonly, d.Mode)
		require.Contains(t, d.Reason, "checksum mismatch")
	})

	t.Run("database ahead of binary serves with a warning", func(t *testing.T) {
		// 库比二进制新：DBHead 必须仍 ≥ RequiredVersion（否则先被「库落后」判 readonly，
		// 这条用例就不再证明「回退可服务」）。用 RequiredVersion 推导，提高水位时自动跟随。
		aheadHead := RequiredVersion + 1
		d := Decide(Verdict{DBHead: aheadHead, DBContract: 0, BinaryHead: RequiredVersion, BinaryContract: 0, Ahead: []int64{aheadHead}})
		require.Equal(t, ModeServe, d.Mode)
		require.True(t, d.Ready())
		require.Empty(t, d.Reason)
		require.Len(t, d.Warnings, 1)
		require.Contains(t, d.Warnings[0], "ahead")
	})

	t.Run("equal watermarks serve silently", func(t *testing.T) {
		// 相等 = 「库就是本二进制要求的那一版」：直接拿 RequiredVersion，不再写死
		// 字面量（写死会在提高水位时把这条用例变成「落后也放行」的反向证据）。
		d := Decide(Verdict{DBHead: RequiredVersion, DBContract: 0, BinaryHead: RequiredVersion, BinaryContract: 0})
		require.Equal(t, ModeServe, d.Mode)
		require.Empty(t, d.Warnings)
		require.True(t, strings.TrimSpace(d.Reason) == "")
	})
}

// TestDecideFreshAtRequiredVersionWithoutSchemaPresenceGate 启动门**只**看水位与
// Problems：一次「刚跑完 -migrate up、表/列都在」的库，Verifier 只吐版本号、不吐
// 任何 Problems ⇒ 必须 Ready。这条钉住「不得偷偷在 Decide 里加 presence 探测」：
// 任何「再查一下表在不在」的第二次真相，都会让一个合法库因为探测自身的失败
// （超时/权限/连接池）变成 NotReady。
func TestDecideFreshAtRequiredVersionWithoutSchemaPresenceGate(t *testing.T) {
	d := Decide(Verdict{DBHead: RequiredVersion, DBContract: 0, BinaryHead: RequiredVersion, BinaryContract: 0})
	require.True(t, d.Ready(), "水位达标且无 Problems ⇒ 必须可服务（reason=%q）", d.Reason)
	require.Empty(t, d.Warnings)
}

// TestRequiredVersionIsTheBaseline 钉住「代码常量 = 本二进制真正依赖的最低
// expand 版本」这条底账（spec §2.13）：每次调高它都必须同时带上一条能被
// `-migrate up` 应用的迁移，否则所有存量部署会在升级后集体 readonly。
//
// 这里刻意不写成「RequiredVersion == Head()」的等式：head 会继续前进，下一次
// 纯 expand 迁移（没人读新结构）不应被逼成一次无意义的水位提升——水位高于库时，
// 「新二进制先发、迁移后跑」这种合法发布顺序会被判成 NotReady。反方向仍然成立：
// RequiredVersion 超过 head 表示二进制要求一个自己都建不出来的版本。
func TestRequiredVersionIsTheBaseline(t *testing.T) {
	head, _ := Head()
	require.LessOrEqual(t, RequiredVersion, head,
		"RequiredVersion 不能超过本二进制的迁移 head：否则二进制要求一个它自己都建不出来的版本")
	// 理由都写在这里，是因为水位是**累积**的：升到 29 的二进制同时需要 2..29。
	require.Equal(t, int64(29), RequiredVersion,
		"0002 把导入幂等键按凭据类型收窄（Codex/BPS 同一上游账号可并存）；"+
			"0003 = attempt_logs 写路径 + err_logs.attempt_ordinal，缺了是 42P01/42703；"+
			"0004 = template_exts.request_patch（ent client 恒带该列，head<4 的库读 template_ext 会 42703）；"+
			"0005 = accounts.failure_epoch（FailAccountCAS 的 guard/自增，head<5 的库读 accounts 会 42703）；"+
			"0006 = groups.service_tier_force（ent client 恒带该列，head<6 的库读 groups 会 42703）；"+
			"0007 = probe_rules/probe_rule_state（raw SQL 面、无 ent 实体 ⇒ 启动门是唯一保证；"+
			"探测规则 HTTP 面常驻绑定，head<7 的库访问该页会 42P01）；"+
			"0008 = probe_rules.targets/format/kind/latency_budget_ms + probe_rule_state 的七个观测事实列 + account_conditions 表"+
			"（同为 raw SQL 面、无 ent 实体 ⇒ 水位是唯一保证；head<8 的库上探测规则读写会 42703、条件投影会 42P01）；"+
			"0009 = group_price_overrides/group_price_override_rules（raw SQL 面、无 ent 实体；"+
			"定价快照装载会在启动装配期无条件查询这两张表，head<9 的库 42P01 ⇒ 快照 nil ⇒ 所有需计价模型 402，必须启动门拦成 ModeReadonly）；"+
			"0010 = probe_rules.degraded_threshold（降智判定按**该行规则的阈值**派生，head<10 的库读该列 42703）；"+
			"0011 = probe_legacy_contract（SaveState 不再写 outcome，而 head=10 上该列仍是 NOT NULL 无默认"+
			"⇒ 每次探测写 23502；反向由 db_contract > binary_contract 拦，发布顺序见 deploy/helm/README.md）；"+
			"0012 = probe_rules.labels（规则 CRUD、worker 每 tick、条件投影的 labels 行源、states 列表全部读写该列，"+
			"head=11 的库上就是 42703——与 0011 同样属**请求路径**真的依赖新结构）；"+
			"0013 = probe_threshold_contract（删 degraded_threshold：CreateProbeRule/UpdateProbeRule 不再绑定它、"+
			"读面也不再投影它。它的约束方向是**反向**：新二进制在 head=12 上能跑，但 contract 不跑就让"+
			"db_contract < binary_contract —— 把 13 写进水位正是让 contract 成为**强制前置**，"+
			"发布顺序同样是「缩旧副本 → up -allow-contract → 起新副本」）；"+
			"0014 = price_entries.cache_write_1h_per_m（ent client 恒带该列，定价快照装载/手工价读写都展开全部"+
			"schema 列，head=13 的库触达 price_entries 即 42703——这是 0013 contract 之后的 expand）；"+
			"0015 = usage_logs.cache_creation_1h_tokens/price_cache_creation_1h_millis（写入面恒落两列、读面恒映射，"+
			"head=14 的库插入即 42703；分区父表的列走迁移 + bootstrap-only 幂等 ALTER，0003 判例）；"+
			"0016 = money_unit_scale（**纯数据迁移**：金额最小单位 1e-5 → 1e-9 USD，全部金额列原地 ×10000。"+
			"判据与前 15 条不同一档：它不改 schema，但改了既有数据的**语义**——本二进制按 1e-9 解读这些列，"+
			"head=15 的库上读出来的余额/价格/成本全是 1/10000，属资损级错误，必须拦在启动门而不是运行期换算兜底）。"+
			"0017 = organizations/org_members/org_group_assignments（raw SQL 面、无 ent 实体 ⇒ 水位是唯一保证；"+
			"倍率装载在启动装配期无条件读后两张表，head<17 的库 42P01 ⇒ 组织专属倍率静默失效，必须拦成 readonly）；"+
			"0018 = usage_logs.payer_kind/payer_id（ent client 恒带两列——SELECT 展开全部 schema 列，"+
			"head<18 的库 QueryUsages/任何 ent UsageLog 查询即 42703；写面 SetNillable 两列在 P2 值为 nil ⇒ 列不落库 = NULL；"+
			"该两列是 P2 的付款主体契约，组织车道属 P3；分区父表的列走迁移 + bootstrap-only 幂等 ALTER，0003/0015 判例）。"+
			"0019 = org_wallets/org_balance_logs 两表 + org_members 的付款开关/额度四列 + 组织车道部分索引"+
			"（raw SQL 面、无 ent 实体 ⇒ 水位是唯一保证；资金域装载器在启动装配期无条件读两表与四个新列，"+
			"credit/debit/write_off 与 org 结算车道写两表，head<19 的库上就是 42P01/42703；"+
			"该迁移对 usage_logs 只做 0018 的 VALIDATE + 建一个部分索引，不取 AccessExclusive）。"+
			"0020 = org_invites/org_audit_log 两表 + 三个索引"+
			"（raw SQL 面、无 ent 实体 ⇒ 水位是唯一保证；owner 面邀请生命周期读写 org_invites，"+
			"转账/软删/额度重置/组织改名在事务内写 org_audit_log，head<20 的库上就是 42P01）。"+
			"0021 = usage_org_group_hourly **分区父表**（PARTITION BY RANGE (bucket_time)，按天分区；"+
			"日分区由 EnsureAllTablePartitions 预建）+ org_balance_logs/org_audit_log 的 (org_id) 索引"+
			"（raw SQL 面、无 ent 实体 ⇒ 水位是唯一保证；组织用量报表 by-group 与 owner usage 读该表，"+
			"head<21 的库上就是 42P01；写入方是 stats-agg worker 的前向聚合，不回填）。"+
			"0022 = temp_balances 的未过期正额部分索引 tempbalance_active_grant"+
			"（纯 expand、只服务钱包「可花」装载的查询计划；缺了只是慢，不是 42P01/42703 ⇒ 不抬水位，DBHead 前进到 22）。"+
			"0023 = subscription_plans/subscriptions/subscription_cycles/subscription_events 四张 raw SQL 表"+
			"（不建 ent 实体：0001 baseline 是 ent 生成物，加表会重写 0001 ⇒ checksum 漂移）+ "+
			"orders 的 kind/subscription_id/cycle_index/segment 四列（D6 的订阅订单载体）"+
			"（D2 起请求路径真的读写它们：套餐 CRUD、订阅管理面/用户面、发放与收口、sweep worker，"+
			"head<23 的库上就是 42P01/42703；0023 是纯 DDL、无数据回填 ⇒ needsZeroInstances 不变）。"+
			"0024 = 0024_subscription_contract（**contract**：temp_balances → users 外键改 CASCADE + "+
			"orders 的两条部分唯一 + 一条同槽部分索引）**不抬水位**：它只收紧约束、不加表/列，"+
			"head=24 的二进制在 head=23 / contract=13 的库上**静默** serve：head 闸门 db_head(23) >= RequiredVersion(23) 通过"+
			"（db_head(23) < binary_head(24) 本身不判 readonly，head=22 才 readonly）；"+
			"contract 闸门只拦 db_contract > binary_contract，db_contract(13) < binary_contract(24) 不触发收缩判定；"+
			"DBContract 前进到 24，**旧**二进制（BinaryContract 停在 0013 = 13）在 24 库上重启才 readonly"+
			"（db_contract(24) > binary_contract(13)，非对称只朝一个方向）。"+
			"0025 = accounts.additional_proxy_ids 与 bps_auth_epoch（ent 读取账号即依赖两列；旧实例不识别多出口与独立凭据代际）。"+
			"0026 = err_logs 三列流式观测（ent 错误明细查询即读三列，缺列报 42703）。"+
			"0027 = orders.checkout_expires_at（ent 与订阅订单查询都依赖此列）。"+
			"0028 = accounts.quota_unblocked_at_delete 与 account_set_watermark（账号删除与全集装载依赖）。"+
			"0029 = order_admin_actions（管理订单详情和人工凭证写入依赖）。"+
			"（迁移号全局串行：同一个 version 在 ledger 里只能对应一种 schema 变更，"+
			"所以在多个分支并行加迁移时，后落地的一条必须让位到下一个号）")
}

// TestNeedsZeroInstances 钉住「停机清单」的两条底账：清单里的版本必须真的存在（否
// 则 preflight 在等一个永远不来的迁移，`-migrate up` 会在每次部署时白拒），且必须
// 是 expand 阶段（contract 走的是 `-allow-contract` 的显式承认，不是停机闸门；
// 混在一起会让「为什么这次升级要停」变得不可读）。
func TestNeedsZeroInstances(t *testing.T) {
	all, err := loadMigrations(migrationFS)
	require.NoError(t, err)
	byVersion := make(map[int64]Migration, len(all))
	for _, m := range all {
		byVersion[m.Version] = m
	}
	head, _ := Head()
	for _, v := range NeedsZeroInstances() {
		m, ok := byVersion[v]
		require.True(t, ok, "停机清单里的 %04d 必须是本二进制真的有的迁移", v)
		require.LessOrEqual(t, v, head, "停机清单里的版本不能超过 head")
		require.Equal(t, PhaseExpand, m.Phase,
			"%04d 是停机清单里的迁移，阶段必须是 expand（contract 的闸门是 -allow-contract）", v)
	}
	// 0016 涉及金额单位；0025 禁止旧实例只用首出口，0028 禁止旧实例原地复活。
	require.Equal(t, []int64{16, 25, 28}, NeedsZeroInstances())

	// 拷贝语义：调用方改返回值不得影响内部清单（preflight 每次部署都会读它）。
	got := NeedsZeroInstances()
	got[0] = 999
	require.Equal(t, []int64{16, 25, 28}, NeedsZeroInstances(), "NeedsZeroInstances 必须返回拷贝")
}
