// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

// org_funds_store.go 组织**资金轴**的持久化面契约（Service → repository；
// spec 2026-12-12-org-shared-balance §3 K7/K8、§5，P3）。
//
// 与 org_store.go 的 OrgPolicyStore 并列声明（O4-F16：别让政策接口长成 30 方法
// God 接口）。写原语（credit/debit/write_off/成员额度）都在 `repository.TxStore`
// 面——它们必须与调用方事务同连接（改 + 插流水是一个原子单元）。锁序是 K7′ 全序
// `org_wallets → organizations(FOR KEY SHARE) → org_members → users` 的前缀，
// 两种事务形态见 org_funds.go 的 orgFundWalletTx / orgFundPolicyTx；本接口只有读面
// + 单语句读。

import (
	"context"

	"github.com/is7qin/c3api/internal/domain"
)

// OrgFundsStore 组织资金轴读面（钱包 / 台账）。
type OrgFundsStore interface {
	// GetOrgWallet 组织钱包行（缺失 → repository.ErrNotFound ⇒ 404）。钱包行
	// 恒存在（迁移回填 + 建组织同事务插入），缺失只剩数据损坏/未迁移。
	GetOrgWallet(ctx context.Context, orgID int64) (*domain.OrgWallet, error)
	// ListOrgBalanceLogs 组织资金流水（id 降序；limit 由来电钳到 [1,200]，offset 负数归零）。
	// 响应仍是数组、不带 total：「本页不满 limit」即末页信号（与 audit 同口径）。
	ListOrgBalanceLogs(ctx context.Context, orgID int64, limit, offset int) ([]*domain.OrgBalanceLog, error)
}
