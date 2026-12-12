# internal/auth — 认证体系（密码 / JWT / RBAC 中间件 / 身份上下文）

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。本文件只讲认证边界。

## 职责 / 入口

| 文件 | 导出面 |
|---|---|
| `password.go` | `HashPassword` / `VerifyPassword` / `ValidatePasswordLen`（bcrypt，与 sub2api 同参数） |
| `jwt.go` | `Issuer` / `NewIssuer` / `Claims`（HS256，TTL 24h） |
| `middleware.go` | `RequireJWT` / `RequireRole` / `ClaimsFrom` / `UserStatusProvider` |
| `identity.go` | `RequireIdentity` / `SnapshotProvider` / `ManagementKeyProvider` |
| `ctx_user.go` | `WithUserID` / `UserIDFromContext`（管理面已鉴权 uid 的 ctx 访问器） |

## 不变量

- **快照 role 覆盖 claims.Role**：JWT 的 `claims.Role` **不是**角色信任源；每个受保护请求都查
  `UserStatusProvider.UserSnapshot`，降权（`platform_admin → user`）后旧 JWT 立即失效（快照刷新
  ≤ Reload 周期）。claims 24h 长时效不作角色依据。
- **快照缺失 ⇒ fail-closed 拒绝**（启动首刷失败 / Reload 失败保留旧快照 / NOTIFY 丢失同纪律）。
- **`opts.Auth == nil` ⇒ JWT/mk- 路径整体拒绝**（fail-closed）。
- **管理 key 分支不得回落 JWT**：Bearer `mk-` 前缀先判，失败/非 `platform_admin` 直接 401。
- **ctx key 一律私有**（`ctxClaimsKey` / `ctxAdminUserIDKey`）：写入只经 `With*`，读取只经
  `*From`，外部无法自造 key 伪造身份。
- **本包是叶子级**：只依赖 `internal/domain` + `internal/httpface`。不 import service/repository/
  server/scheduler。`internal/handler` 已允许 import 本包（allow 矩阵显式白名单）。

## 为什么 `UserIDFromContext` 在这里

它原住在 `internal/server`（传输壳），而唯一生产消费者是 `internal/handler`（兑换码 `created_by`）。
一个纯 context 读取让 API 层反向依赖装配层是没有道理的（P4-c-1）。搬到与本包既有的
`ClaimsFrom` 同构的位置后，`handler → server` 那条债消失。`server` 侧改调 `auth.WithUserID`。

## 验证

```bash
go test ./internal/auth/ -count=1
```

## 组织授权面（P4，spec 2026-12-12-org-shared-balance §3 K9/K10）

`org.go` 是 owner-only 授权面的**唯一实现**，与 `domain.UserSnapshot` 严格分开：

- **专用 membership 快照**：`MembershipSnapshot` 是独立 `atomic.Pointer` 整表换（user →
  org + role），由 `proxy.Auth.Reload` 随既有用户快照一起装载（auth-sync 60s 兜底 +
  invalidate Users 触发）。**不要**把成员资格塞进 `domain.UserSnapshot`——它会被
  `service/user.go` 与 `proxy/auth.go` 的既有 reload 整包替换，组织授权会静默丢失。
  装载失败保留旧视图（fail-closed 的旧值，绝不清空成「没有组织」）。
- **`OrgScope` 零值 = 拒绝**（不抄 `AccountScope` 的「零值=全平台」）：字段未导出、
  `ok` 只能由 `orgScopeFor` 置位；`Valid()/OrgID()/UserID()` 全部走同一判据。
  AST 门禁 `TestOrgScopeOnlyConstructedInAuth` 拦外部包写 `OrgScope{}` 字面量。
- **`RequireOrgOwner` 是整组中间件**（`/api/user/org/*`）：路径前缀即授权，零逐路由
  白名单（K10）；越域/非 owner/快照未装载/provider 缺失一律 **404**（不 403——存在性
  Oracle）。它必须挂在 `RequireIdentity` 之后（claim 由后者注入）。
- **写命令还要事务内二次校验**（service 的 `tx.LockOrgOwner`）：快照最多 200ms 陈旧，
  授权不能只靠快照（K9）。
