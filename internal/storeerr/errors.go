// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package storeerr 定义**存储实现层**的错误哨兵（单一真相）。
//
// 为什么单独成包（R1-a）：哨兵是**调用方用来分类的控制流**，不是实现细节。
// internal/rule 与 internal/sdkbridge 需要 errors.Is 判定，却不该为此 import 整个
// 存储实现层（会把 ent、pgx、事务门面全部拉进依赖闭包）。方向固定：实现 → 契约。
//
// 为什么叫 storeerr 而不并进 internal/loadport：loadport 的 charter 是"控制面向存储
// 索要**账号快照**的装载端口"（见其包注释），错误分类与仓储接口与"装载"无语义关系。
// 本仓已有同形先例 internal/service/errors（serviceerr）：错误按**轴**单独成叶子包。
// k8s 亦然：apimachinery/pkg/api/errors 与 client-go 的存储接口不在同一个包。
//
// 与 serviceerr 的关系：两者是**不同的错误轴**。serviceerr 的 "service: " 前缀面向
// API 结果语义；本包的 "repository: " 前缀面向存储 CAS 语义。**不要合并。**
//
// 边界：只依赖 stdlib。**不**依赖 repository（否则环回来）。
package storeerr

import (
	"errors"
	"fmt"
)

// 哨兵文案是日志/用户面契约，**一个字节都不能改**（实测基线文案见 spec §1.4）。
var (
	ErrNotFound = errors.New("repository: not found")
	ErrConflict = errors.New("repository: conflict")

	// 下面两枚是 ErrConflict 的 %w 派生 ⇒ errors.Is(stale, ErrConflict) 成立。
	// 搬动时必须与 ErrConflict 同包，否则语义链断裂。
	ErrStaleRevision         = fmt.Errorf("%w: stale lifecycle_revision", ErrConflict)
	ErrStaleIdentityRevision = fmt.Errorf("%w: stale identity_revision", ErrConflict)
	// ErrStaleCredential 与上面两枚同族（%w 派生自 ErrConflict）：身份代际 K 没变，
	// 但**这一版凭据**已经被换掉了。SDK 轮转回写以旧 AT 作 CAS 谓词（spec
	// credential-rotation-propagation §N3）：命中 0 行且 K 仍相同 ⇒ 另一个实例已经
	// 轮转出新的 AT。
	//
	// 与 ErrStaleIdentityRevision **刻意不合并**：两者行为分支一致（丢弃陈旧事件、
	// 不判死、不改账号状态），但语义不同——前者说"身份被管理面替换"，后者说"同一身份
	// 下凭据被别的实例换代"。合并会让日志/审计把两类完全不同的运维事实混成一条，
	// 也会改掉既有哨兵的契约（已有外部测试与仓储别名指向它）。
	ErrStaleCredential = fmt.Errorf("%w: stale oauth credential", ErrConflict)
)
