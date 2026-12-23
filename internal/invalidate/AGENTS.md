# internal/invalidate — 管理面变更的去抖定向失效

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。

## 职责

`invalidate.go` 的 `Debouncer` / `New` / `Kind` / `State` / `Config` + reloader 窄接口
（`AuthReloader` / `BalancesReloader` / `ClientsReloader` / `SchedReloader` / `RulesReloader` / `SupplierViewReloader`）；
`stats.go` 的 `DebouncerStats`。

## 不变量

- **脏标记路径零锁零 DB**：`Mark` 走 atomic CAS 合并 + 非阻塞唤醒，**不阻塞任何调用方**
  （消除压测实证的 33,705 goroutine `reloadMu` 串行雪崩）。
- **凭据轮转只在本机记账号**：`Rotation` 每次 CAS 只追加一个不可变链节点，与旧状态共享组集；
  只有新增组才复制组集。`Swap(nil)` 摘下批次后才去重账号，连同显式组一次交给
  `InvalidateTargets`。模板全量包含两者，轮转本身不重置客户端，不增加 NOTIFY 字段。
- **后沿语义**：定时窗口到点批量执行一次合并重载；执行完成后若又脏**立即再执行**，
  不按固定间隔 throttle——不与长 reload 重叠。
- **接线矩阵**（定稿）：用户 CRUD/余额变更 → auth + 余额快照全量；模板变更 → sched 全量 +
  clients 失效；settings → `ScopeSettings`；规则 → rule reload。
- **组织成员集合变更（成员替换 / 撤权 / 软删 / 邀请接受）→ `inv.Multipliers()` +
  `inv.Users()` + `publish(Change{Multipliers:true, Users:true})`**（service
  `invalidateOrgMembership`，spec §10 表）。**必须带 Users**：`Users` 才触发
  `Auth.Reload` 重装 owner 读面的 membership 快照（`auth.MembershipSnapshot`）；只发
  Multipliers 时该快照不重载，被撤权者要等 auth-sync 兜底周期（60s）才失去读面——
  端到端窗口以 auth reload 实际周期为准，别写成固定毫秒数（复验 F5 / N2）。
- **`Routing` 同批标记**：一条通知的 SupplierView、Groups、Clients、Templates 只做一次 CAS。`KindSupplierView` 不被模板全量吞掉；每批在路由前至多一次有界 Reload，失败继续路由，关闭态跳过。轮转和单纯分组变更不触发财务查询。
- **本包不 import 业务包**：reloader 都是窄接口，由 `main` 注入。

## 验证

```bash
go test ./internal/invalidate/ -count=1
```
