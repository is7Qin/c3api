# internal/storeerr — 存储实现层的错误哨兵（单一真相）

> 根 `AGENTS.md` 覆盖项目级约定。为什么"错误按轴单独成叶子包"见 `internal/architecture/AGENTS.md`。

## 为什么有这个包（R1-a）

哨兵是**调用方用来分类的控制流**，不是实现细节。`internal/rule` 与 `internal/sdkbridge` 需要
`errors.Is` 判定，却不该为此 import 整个存储实现层（会把 `ent`、`pgx`、事务门面全部拉进依赖闭包）。
方向固定：**实现 → 契约**。

## 归属判据（最重要，别把东西塞回来）

> **只有"删掉业务语境后依然成立"的存储协议分类才进本包。**

| 哨兵 | 在这里？ | 理由 |
|---|---|---|
| `ErrNotFound` | ✅ | 任何存储都有 |
| `ErrConflict` | ✅ | 任何存储都有（唯一冲突） |
| `ErrStaleRevision` / `ErrStaleIdentityRevision` | ✅ | 任何存储都有（并发代际陈旧） |
| `ErrStaleCredential` | ✅ | 任何存储都有（**同一身份下** CAS 谓词里的令牌列已被另一个写者换代）——删掉"账号/轮转"语境后仍是纯 CAS 分类，且必须 `%w` 到 `ErrConflict` 才能让调用方按 409 族分支 |
| `ErrInvalidArgument` 类 | ✅ | 删掉业务语境仍成立 |

**`ErrStaleCredential` 的契约**（逐字固定；`storeerr_alias_gate_test.go` 钉 canonical 形状、
文案与 `errors.Is` 链）：

- canonical 文案：`repository: conflict: stale oauth credential`；
- **`%w` 派生自 `ErrConflict`** ⇒ `errors.Is(err, ErrConflict)` 成立（与两枚 stale 同族：
  `ErrStaleRevision` 生命周期、`ErrStaleIdentityRevision` 身份代际、`ErrStaleCredential`
  同身份下的凭据换代）；
- 消费方：**生产者** `internal/repository` 的 `WriteOAuthRotationCAS` 0 行分支（K 未变、
  旧 AT 谓词落空 = 同一身份下凭据已被别的实例轮转），本包同值别名
  `repository.ErrStaleCredential`；**消费者** `internal/sdkbridge` 的 `rotateWriteback`
  与 `ErrStaleIdentityRevision` 同分支处理（不 panic、不判死、不广播，只本地失效以采纳
  DB 真值）。

**不在这里的**（带业务策略含义，即使只有一个消费者也留域内包）：
- `qualitymodel.ErrRoutingSnapshotBeyondRetention` —— 编码**保留期策略**，且无 `repository:` 前缀
- `paymenterr.ErrMerchantRefImmutable` —— 被**有意映射成 400**（不是 409）⇒ 业务配置错误

判据是"**删掉业务语境后它还成立吗**"，不是"它长得像不像存储错误"。

## 不变量

- **零内部依赖**（实测只 import `errors` + `fmt`）⇒ allow 规则可以是裸的，但**仍建议显式**
  （见 `internal/architecture/AGENTS.md` 的裸规则陷阱）。
- 新增哨兵前先问：它在 `storeerr` 还是域内包？

## 验证

```bash
go test ./internal/storeerr/ -count=1
```
