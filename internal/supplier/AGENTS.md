# internal/supplier — 供应商收益记账链 / 解冻链的纯逻辑与 worker 契约

> 根 `AGENTS.md` 覆盖项目级约定；`internal/AGENTS.md` 是分层地图。spec 2026-10-09 §5。

## 职责

| 文件 | 内容 |
|---|---|
| `aggregate.go` | `AggregateBatch` / `AddChecked` / `BatchRow` / `DayRecon` / `UIDCredit`（聚合法定与守恒） |
| `credit.go` | `CreditWorker` / `CreditStore` / `CreditConfig` / `CreditLocker` / `NewCredit` |
| `freeze.go` / `thaw.go` | `EffectiveFreezeHours` / `BucketAvailableAt`（冻结参数与桶时刻） |
| `payout.go` / `risk.go` | 结算、重试分类、风控 |
| `snapshot.go` / `view.go` | 供应商视图快照 |

## 不变量

- **持久 SQL 由 `internal/repository` 承载**（绑定真实 PG）；本包保持**无 DB 依赖**，纯函数可单测
  （冻结参数、桶时刻、聚合法定/守恒、重试分类）。实测依赖面只有 `domain` + `worker` + `logx` +
  `pgx/pgconn`（仅错误分类）+ stdlib。
- **不 import `internal/repository`**：数据经窄接口（`CreditStore` / `CreditLocker`）注入。
- **聚合必须守恒**：`AddChecked` 检查溢出；`floor(cost × share_bp / 10000)` 的收益快照语义见
  `domain.UsageLog` 的 `SupplierEarnMillis` 字段注释。
- **归属随选中固定**（非收尾重查）：转属/删除不改在途请求归属。
- `ViewLoader` 的主动 `Reload`（本地写后/远端去抖，3s）和 `LoadOnce`（首刷/重连/周期，每次 15s）共用一个可取消的串行入口。等待也计预算与 attempts；取消不再入库，查询返回后超期不发布，失败保留旧视图并限频告警。

## 与 `internal/supplierport` 的分工

本包**只放 worker 编排**（生命周期、周期、重试编排、快照发布）。两类东西已迁出：

| 内容 | 去处 | 理由 |
|---|---|---|
| 存储契约（`CreditStore`/`ThawStore`/`ViewStore`/`CreditLocker`） | `internal/supplierport` | 契约应由双方共享的中立叶子承载，否则实现方（repository）被迫依赖编排包 |
| 纯规则与行值（`EffectiveFreezeHours`/`EvaluatePayoutGate`/风险三函数/`AggregateBatch`/`BatchRow` 等） | `internal/domain`（`supplier_rules.go`） | 无状态纯函数，持久化实现也要用；本包保留了**别名**，调用点零改动 |
| PG 事务重试分类（`IsRetryableTxErr`） | `internal/pgretry` | SQLSTATE 是基础设施事实，不是领域规则 |

`repository → supplier` 这条账本债因此已消除（`productionLedger` 现在 0 条）。

## 验证

```bash
go test ./internal/supplier/ -count=1
```
