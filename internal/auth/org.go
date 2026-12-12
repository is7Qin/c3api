// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package auth

// 组织授权面（spec 2026-12-12-org-shared-balance §3 K9/K10，P4）：
// 专用 membership 快照 + `OrgScope`（零值拒绝）+ 整组 owner-only 中间件。
//
// # 为什么不在 domain.UserSnapshot 里
//
// `domain.UserSnapshot` 会被 `service/user.go` / `proxy/auth.go` 的既有 reload **整包
// 替换**（K9 冻结）：把成员资格塞进去 = 每次用户快照换代会静默丢掉组织授权。因此这里
// 是**独立 atomic.Pointer 快照**，随既有 auth reload 一起刷新（60s auth-sync 兜底 +
// invalidate Users 触发），读路径零 DB、零锁。
//
// # 零值拒绝（不抄 AccountScope 的「零值=全平台」）
//
// `OrgScope` 的字段全部未导出、`ok` 只能由 resolver 置位：外部包连构造都做不到，
// 零值/伪造值一律 `Valid()==false`。授权模型 = **路径前缀**（`/api/user/org/*` 整组
// owner-only），不写逐路由白名单（K10）；越域一律 404（不 403，避免存在性 Oracle）。
// 门禁：`TestOrgScopeOnlyConstructedInAuth`（AST：除本包外不得出现 `OrgScope{` 复合
// 字面量）。

import (
	"context"
	"net/http"
	"sync/atomic"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/httpface"
)

// OrgMembershipLoader membership 快照数据源（repository.OrgRepo 实现；
// `LoadOrgMemberships` 只返回 active 成员事实）。
type OrgMembershipLoader interface {
	LoadOrgMemberships(ctx context.Context) ([]domain.OrgMembershipFact, error)
}

// OrgMembership 一条会员事实（V1 单组织：同一用户 ≤1 条）。
type OrgMembership struct {
	OrgID int64
	Role  domain.OrgRole
}

// OrgMembershipProvider 授权读面（proxy.Auth 实现；热路径零 DB）。快照未装载/用户
// 非成员都返回 false ⇒ 中间件 fail-closed 404。
type OrgMembershipProvider interface {
	OrgMembership(userID int64) (OrgMembership, bool)
}

// MembershipSnapshot 独立 membership 快照（K9）：`atomic.Pointer` 整表换。
// nil 指针 = 从未成功装载（fail-closed：全体拒绝，而不是「没有组织」放行）。
type MembershipSnapshot struct {
	ptr atomic.Pointer[map[int64]OrgMembership]
}

// NewMembershipSnapshot 构造空快照（未装载状态）。
func NewMembershipSnapshot() *MembershipSnapshot { return &MembershipSnapshot{} }

// Store 整表替换（唯一写者 = proxy.Auth.Reload；装载失败时**不调用**——保留旧视图）。
func (m *MembershipSnapshot) Store(facts []domain.OrgMembershipFact) {
	next := make(map[int64]OrgMembership, len(facts))
	for _, f := range facts {
		if f.UserID <= 0 || f.OrgID <= 0 {
			continue
		}
		next[f.UserID] = OrgMembership{OrgID: f.OrgID, Role: f.Role}
	}
	m.ptr.Store(&next)
}

// Loaded 是否已有成功装载的视图（观测/诊断用）。
func (m *MembershipSnapshot) Loaded() bool { return m.ptr.Load() != nil }

// MembershipOf 用户 → 组织成员事实（无快照/非成员 → false）。
func (m *MembershipSnapshot) MembershipOf(userID int64) (OrgMembership, bool) {
	if m == nil {
		return OrgMembership{}, false
	}
	snap := m.ptr.Load()
	if snap == nil || userID <= 0 {
		return OrgMembership{}, false
	}
	v, ok := (*snap)[userID]
	return v, ok
}

// OrgScope 组织授权作用域。**零值 = 拒绝**：字段未导出、`ok` 只能由 resolver 置位
// （K9；spec 明确禁止抄 AccountScope 的「零值=全平台」语义）。
type OrgScope struct {
	orgID  int64
	userID int64
	ok     bool
}

// Valid 作用域可用（resolve 过且两个 id 合法）。
func (s OrgScope) Valid() bool { return s.ok && s.orgID > 0 && s.userID > 0 }

// OrgID 作用域组织 id（无效作用域返回 ok=false；调用方必须处理）。
func (s OrgScope) OrgID() (int64, bool) {
	if !s.Valid() {
		return 0, false
	}
	return s.orgID, true
}

// UserID 作用域用户 id（owner；无效作用域返回 ok=false）。
func (s OrgScope) UserID() (int64, bool) {
	if !s.Valid() {
		return 0, false
	}
	return s.userID, true
}

// orgScopeFor 授权作用域的唯一构造点（未导出；非 owner/未装载 ⇒ 零值）。
func orgScopeFor(userID int64, m OrgMembership) OrgScope {
	if userID <= 0 || m.OrgID <= 0 || m.Role != domain.OrgRoleOwner {
		return OrgScope{}
	}
	return OrgScope{orgID: m.OrgID, userID: userID, ok: true}
}

type ctxOrgScopeKey struct{}

// WithOrgScope 写入已解析的作用域（只经 RequireOrgOwner；外部无法自造 key）。
func WithOrgScope(ctx context.Context, scope OrgScope) context.Context {
	return context.WithValue(ctx, ctxOrgScopeKey{}, scope)
}

// OrgScopeFrom 读取作用域（RequireOrgOwner 之后可用；零值 = 拒绝）。
func OrgScopeFrom(ctx context.Context) (OrgScope, bool) {
	s, ok := ctx.Value(ctxOrgScopeKey{}).(OrgScope)
	if !ok || !s.Valid() {
		return OrgScope{}, false
	}
	return s, true
}

// RequireOrgOwner `/api/user/org/*` 整组中间件（K10：路径前缀即授权，零逐路由白名单）：
// 必须先经 RequireIdentity（Claims 已注入）。非 owner / 无成员 / 快照未装载 ⇒ **404**
// （不是 403：越域不暴露「这个组织/邀请存在」的存在性 Oracle）。
func RequireOrgOwner(p OrgMembershipProvider) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			claims, ok := ClaimsFrom(r.Context())
			if !ok || claims.UserID <= 0 {
				writeUnauthorized(w)
				return
			}
			if p == nil {
				httpface.WriteErr(w, http.StatusNotFound, "not found")
				return
			}
			m, ok := p.OrgMembership(claims.UserID)
			scope := orgScopeFor(claims.UserID, m)
			if !ok || !scope.Valid() {
				httpface.WriteErr(w, http.StatusNotFound, "not found")
				return
			}
			next.ServeHTTP(w, r.WithContext(WithOrgScope(r.Context(), scope)))
		})
	}
}
