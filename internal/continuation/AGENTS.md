# internal/continuation — Responses 续接绑定

> 根 `AGENTS.md` 覆盖项目级约定；Redis 承载的可丢易失协调状态见 `pkg/redisx` 与 `internal/AGENTS.md`。

## 职责

`store.go` 的 `Store` / `New` / `Binding` / `BindRequest` / `BindResult`：把
（previous_response_id / 续接键）绑定到具体的（账号, 指纹, 代际）。Redis 键族 `codex:conv:*` /
`codex:turn:*` 属本包语义面。

## 不变量

- **绑定以 (指纹, K) 判定**：`LifecycleRevision`（C）变化会击穿在途 binding；纯配置写入只动 C 的
  语义边界见 `domain.Account` 字段注释。
- **Redis 只承载可丢的易失协调状态**，永不作为 SoR / 缓存层 / 失效总线。
- 与 `internal/latch`（单实例内存锁存）职责分离：latch 是单实例内存，**与 Redis 无关**。

## Managed Files（独立于 Responses 续接）

`files.go` / `files_lua.go` 复用 `Store`，每次操作一次 `EVAL`，取调用方期限与 2s 的较短者。只在启用 Files 且实际用到文件时调用。Redis 8 单实例上，两类键在同一脚本内读写：

- `c3api:files:v1:owner:<user>:<group>:<key>`：ZSET，成员为 `domain.ValidManagedFileID` 通过的 ID，分数为硬截止 Unix 秒。每个签发主体最多 100 条；发布剪过期项，满额时再清缺键，列表也剪失效项。索引设绝对过期时间，后写的短期限不能截短已有成员。
- `c3api:files:v1:id:<id>`：全局唯一的 STRING；前 16 字节为现有 Store 密钥对「完整 owner 索引键 + 规范 JSON」的截断 HMAC，后接 `FileRecord` JSON（`Binding.RedisAcked=true`）。不存文件内容、头或令牌；ID 本身不是授权。Lua 不解析 JSON 或将身份 ID 转浮点。`RevokeFile` 核对完整记录，撤掉成员，原键仅留空值到原截止，防止尚在途的 DELETE 误删同 ID 的新文件。

硬截止 = `min(上游 ExpiresAt, Redis TIME 秒 + 86400)`；读不续期。`PEXPIRETIME` 必须与索引分数的绝对截止一致。若记录 TTL 被缩短，精确匹配的撤销只在原截止前保留空占位，返回错误，不授权上游 DELETE。新发布的 `EXPIREAT` 或 `SET` 失败时撤回所加成员（Lua 出错不会自动回滚）。miniredis 测试应先 `SetTime(now)` 固定时刻，推进时同时 `FastForward(delta)` 和 `SetTime(now.Add(delta))`，避免模拟服务的相对 TTL 与 TIME 分离。

`LookupFiles` 一批最多 16 项，按入参顺序全有或全无；`ListFiles` 只返回本地本主体记录，排序分页由调用方负责。缺失/外属/过期为 `ErrFileNotFound`，发布碰撞或撤销版本不符为 `ErrFileConflict`，超限为 `ErrFileLimit`，其余错误一律不可用。发布碰撞或提交结果不明不得补偿删除；撤销后不得恢复。

## 验证

```bash
go test ./internal/continuation/ -count=1
# 仅限独立、可丢弃的本地 Redis 8，端口按实例调整；只清本测试生成的键。
TEST_FILES_REDIS_ADDR=127.0.0.1:45293 go test -count=1 -run '^TestFilesRedis8$' ./internal/continuation/
```
