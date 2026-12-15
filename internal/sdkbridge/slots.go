// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package sdkbridge

// 槽位会话（slot session）的宿主端口：**跨实例、跨线程退休**不变的会话标识。
//
// 为什么端口在本包而不是直接用 SDK 类型：`internal/proxy` / `internal/scheduler` 只
// 允许经本包 import `codexsdk`（`boundary_gate_test.go` 钉住），而槽位会话的存储端口
// 是**装配面的输入**（scheduler.Config 的字段、池构建的函数参数）。别名把类型留在一
// 处命名，消费方写 `identitypool.SlotSessionStore` 时语义是"会话池的存储端口"，不是
// "某个 SDK 接口"——换实现（内存/Redis）时调用方一字不改。
//
// 值的语义全在 SDK（值不可变、24h 闲置过期、空 installation fail-closed），本包只
// 负责构造与转发——**不得**在宿主侧复制任何一条键推导或过期策略。

import (
	"github.com/redis/go-redis/v9"

	codexsdk "github.com/is7Qin/codex-sdk"
	"github.com/is7Qin/codex-sdk/redisstore"
)

// SlotKey 槽位会话键（账号级 installation + 槽位下标）：
// `SlotKey = codexsdk.SlotKey` 的别名——字段构成与构造语义仍由 SDK 拥有。
type SlotKey = codexsdk.SlotKey

// SlotSession 一个槽位的会话取值（`SessionID` + `Created`）。别名语义同 SlotKey。
type SlotSession = codexsdk.SlotSession

// SlotSessionStore 槽位会话的共享存储端口（跨实例）。
//
// 三条方法就是全部契约：`GetOrCreateBatch`（缺失的原子创建）、`GetOrCreate`（单键
// 便捷封装）、`Touch`（续期，不创建、不改值）。实现必须尊重 ctx 期限；Redis 故障由
// **调用方**决定降级（SDK 不重试），宿主侧因此把失败当"本地随机持久 session + 限频
// warn"，绝不是请求错误。
type SlotSessionStore = codexsdk.SlotSessionStore

// NewSlotSessionStore 生产装配入口：Redis 背书的槽位会话存储，过期取 SDK 的唯一
// 来源 `codexsdk.StoreSlotSessionTTL`（24h）。
//
// 为什么显式传 TTL 而不是用 redisstore 的默认值：默认值今天恰好相同，但"续期节奏
// 与过期口径"是**同一件事**（后台 Touch worker 的周期由这个常量推导），把两边都钉
// 在同一个常量上，才不会出现"续期比过期慢"或反向的静默漂移。TTL 不是配置项。
//
// rdb 是 `*redis.Client`（生产 `pkg/redisx` 产物）时必须开启
// `ContextTimeoutEnabled=true`——redisstore 构造期就会 panic，这是装配违例而不是运行
// 期故障。
func NewSlotSessionStore(rdb redis.Scripter) SlotSessionStore {
	return redisstore.NewSlotSessionStore(rdb, redisstore.WithSlotSessionTTL(codexsdk.StoreSlotSessionTTL))
}

// NewMemorySlotSessionStore 进程内实现（生产导出、**测试专用**）。
//
// 为什么是生产导出而不是 `export_test.go`：`identitypool` 的**跨包**测试要构造一个
// 与另一个实例共享的存储（V4 跨实例用例：两个池共享同一份 store），而
// `export_test.go` 的符号对跨包测试不可见。因此它作为一条显式的测试缝留在生产面，
// 不参与任何装配路径（生产装配点只有一个：`NewSlotSessionStore`）。
func NewMemorySlotSessionStore() SlotSessionStore { return codexsdk.NewMemorySlotSessionStore() }
