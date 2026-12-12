// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

//go:build e2e

// 本文件是 P0 拥有的「场景 HTTP 句柄 + 管理面 helper」共享层（oracle P0 review I2）：
// 这些符号原先定义在尚未迁移的 billing_e2e_test.go 里，导致 harness（harness_test.go 的
// e2eRun.env）与 P0 已迁移场景（request_patch/supplier/harness selftest）反向依赖 legacy
// 文件——P1 迁移 billing 时若按 spec §3.1 删旧 e2eEnv/helper，会被迫回头改 P0 代码。
// 因此把跨文件共用的最小面（e2eEnv + req/admin/aiURL 等 helper + 轮询/json 助手）上移
// 到本文件；legacy billing/routing/routing_multi 继续引用同一符号，迁移时只删自己文件内
// 的 boot/断言 helper，不再触碰 P0 代码。
//
// 边界：本文件只有场景侧 HTTP/SQL 断言 helper（无进程/端口/库建删/env 设置/监听），
// boundary gate 对非白名单文件直接扫描通过；进程与资源生命周期归 harness 独占。
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// jwtSecret e2e 网关配置的固定 JWT secret（场景只把它渲染进配置，不参与鉴权实现）。
const jwtSecret = "e2e-jwt-secret-change-me"

// adminURL / aiURL 端点基址（按 env.addr——主实例或 harness 动态分配的网关地址）。
func (e *e2eEnv) adminURL(p string) string { return "http://" + e.addr + "/api/admin" + p }
func (e *e2eEnv) aiURL(p string) string    { return "http://" + e.addr + p }

// pricesFixture 本地 litellm 价格表（fakeupstream 之外的独立 httptest 服务；
// 矩阵字段与 fetcher 精确 key 对齐，换算 ×1e15 单位/1M tokens（1e-9 USD 单位）。
const pricesFixture = `{
  "e2e-litellm-model": {
    "litellm_provider": "anthropic",
    "mode": "chat",
    "input_cost_per_token": 2.5e-6,
    "output_cost_per_token": 1e-5,
    "cache_read_input_token_cost": 2.5e-7,
    "cache_creation_input_token_cost": 1.25e-6,
    "cache_creation_input_token_cost_above_1hr": 5e-6,
    "input_cost_per_token_priority": 5e-6,
    "output_cost_per_token_priority": 2e-5,
    "cache_read_input_token_cost_priority": 5e-7,
    "cache_creation_input_token_cost_priority": 2.5e-6,
    "input_cost_per_token_flex": 2e-6,
    "output_cost_per_token_flex": 8e-6,
    "cache_read_input_token_cost_flex": 2e-7,
    "cache_creation_input_token_cost_flex": 1e-6,
    "input_cost_per_token_above_256k_tokens": 1.5e-6,
    "output_cost_per_token_above_256k_tokens": 7.5e-6,
    "cache_read_input_token_cost_above_256k_tokens": 1.5e-7,
    "cache_creation_input_token_cost_above_256k_tokens": 7.5e-7,
    "input_cost_per_token_above_256k_tokens_priority": 3e-6,
    "output_cost_per_token_above_256k_tokens_priority": 1.5e-5,
    "cache_read_input_token_cost_above_256k_tokens_priority": 3e-7,
    "cache_creation_input_token_cost_above_256k_tokens_priority": 1.5e-6,
    "input_cost_per_token_above_256k_tokens_flex": 1.2e-6,
    "output_cost_per_token_above_256k_tokens_flex": 6e-6,
    "cache_read_input_token_cost_above_256k_tokens_flex": 1.2e-7,
    "cache_creation_input_token_cost_above_256k_tokens_flex": 6e-7,
    "provider_specific_entry": { "fast": 6.0 },
    "max_input_tokens": 1000000,
    "max_output_tokens": 64000,
    "supports_prompt_caching": true
  },
  "e2e-manual-model": {
    "litellm_provider": "openai",
    "mode": "chat",
    "input_cost_per_token": 1e-6,
    "output_cost_per_token": 4e-6
  }
}`

// e2eEnv 场景侧网关句柄（管理面 helper 的兼容视图；资源/进程生命周期归 harness）：
//   - pg 本 run 唯一库 pool（SQL 断言）；
//   - tmp 本 run temp 目录（场景落配置/夹具）；
//   - addr 目标 gateway 地址（同 run 多 gateway 时场景各自持有一个句柄）；
//   - adminJWT bootstrap 后的 platform_admin JWT（env.admin 鉴权用）。
type e2eEnv struct {
	t        *testing.T
	pg       *pgxpool.Pool
	tmp      string
	addr     string
	adminJWT string
}

// lastAdminWriteNanos 最后一次管理面写（非 GET 且 2xx）的时刻（wall clock，ns）。
// waitSnapshot 用它把「发布计划静止」的静默起点钉在变更之后：去抖窗口会合并同窗口
// 的多次写，以最后一笔为门槛；若以调用时刻为门槛，写与等待之间的空档会去等一次
// 可能不会到来的重载。
var lastAdminWriteNanos atomic.Int64

// admin 管理面请求：body nil = 无请求体；返回状态码 + 响应体。
func (e *e2eEnv) admin(method, path string, body any) (int, string) {
	e.t.Helper()
	c, rb := e.req(method, e.adminURL(path), "Bearer "+e.adminJWT, body)
	if method != http.MethodGet && c >= 200 && c < 300 {
		lastAdminWriteNanos.Store(time.Now().UnixNano())
	}
	return c, rb
}

// req 用户面请求（JWT）；key 为 AI 请求（/v1）鉴权 key 时走 ai。
func (e *e2eEnv) req(method, url, auth string, body any) (int, string) {
	e.t.Helper()
	var rd *bytes.Reader
	if body == nil {
		rd = bytes.NewReader(nil)
	} else {
		b, err := json.Marshal(body)
		require.NoError(e.t, err)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rd)
	require.NoError(e.t, err)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(e.t, err)
	defer resp.Body.Close()
	buf := new(bytes.Buffer)
	_, _ = buf.ReadFrom(resp.Body)
	return resp.StatusCode, buf.String()
}

// aiReq AI 请求（/v1，Bearer <key> 鉴权）。
func (e *e2eEnv) aiReq(method, path, key string, body any) (int, string) {
	e.t.Helper()
	return e.req(method, e.aiURL(path), "Bearer "+key, body)
}

// dbVal 单值查询。
func (e *e2eEnv) dbVal(query string, args ...any) (string, error) {
	e.t.Helper()
	var v string
	err := e.pg.QueryRow(context.Background(), query, args...).Scan(&v)
	return v, err
}

// dbInt 单值 int64 查询。
func (e *e2eEnv) dbInt(query string, args ...any) (int64, error) {
	e.t.Helper()
	var v int64
	err := e.pg.QueryRow(context.Background(), query, args...).Scan(&v)
	return v, err
}

// balance 用户余额（单位 = 1e-9 USD，1 USD = 1e9 单位）。
func (e *e2eEnv) balance(userID int64) int64 {
	e.t.Helper()
	v, err := e.dbInt(`SELECT balance FROM users WHERE id=$1`, userID)
	require.NoError(e.t, err)
	return v
}

// ---- 轮询收敛助手（spec-f2-ledger-cursor）----
// 扣费两跳异步：usage flusher 落库（flush_interval=300ms）→ billing 扫游标
// 扣费（flush_interval=300ms），最坏 ≈750ms；固定 sleep 余量不足，负载下必
// flake。断言一律有界轮询：条件成立即返回，超时 FailNow 并附最后观测值。

const (
	pollTick    = 100 * time.Millisecond
	pollTimeout = 10 * time.Second
)

// pollUntil 有界轮询直到 observe 报告收敛；超时 FailNow（what 标注等待目标，
// last 为最后一次观测描述）。observe 须容忍行未落库（pgx.ErrNoRows 等）返回
// false 重试。
func pollUntil(t *testing.T, what string, observe func() (done bool, last string)) {
	t.Helper()
	tick := time.NewTicker(pollTick)
	defer tick.Stop()
	deadline := time.Now().Add(pollTimeout)
	for {
		done, last := observe()
		if done {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("轮询超时(%s) %s：%s", pollTimeout, what, last)
		}
		<-tick.C
	}
}

// snapshotQuietWindow 发布计划 generation 的静止窗。推导（两段异步链都要覆盖）：
//   - invalidate 去抖：invalidate.DefaultWindow = 200ms（窗口到点才执行合并重载）；
//   - 编译道后沿：scheduler 的 compileDebounce = 200ms（重载信号到发布计划的
//     后沿合并窗）——**这是路由热路径真正读到的视图**，比快照 reload 再晚一窗；
//   - 100ms 余量给一次 reloadAll / compile 自身耗时。
//
// 为什么这不是 sleep：静止窗只在 generation 不变时累计，**一变就清零重记**。
// 编译道晚发布或写触发了多轮发布时，等待自动延长到真正的最后一次发布之后，
// 因此它是收敛判据而非固定等待。
const snapshotQuietWindow = 500 * time.Millisecond

// snapshotPollTick 轮询粒度：比 pollTick(100ms) 细——静止窗 500ms，100ms 粒度会把
// 静止时长判定放大一个 tick。
const snapshotPollTick = 50 * time.Millisecond

// waitSnapshot 等待「管理面写已对路由热路径生效」。
//
// 判据（实测依据）：路由热路径解析路由读的是**编译发布计划**（DecisionView），
// 而 /ops/workers 的 snapshots[].last_reload **不随管理面写前进**——模块 Reload
// 由 invalidate 去抖器直调，不经过 snapshot.Registry（Registry 只在启动 ReloadAll、
// 监听器重连与 Settings scope 分发时 record），所以 last_reload 恒停在上次启动时刻，
// 拿它当信号会等成超时。真正随写前进的单调信号是发布计划 generation：
// 写 → NOTIFY → 去抖重载 → 快照换新 → RequestCompile → 编译发布 → generation+1。
//
// 因此判据 = generation 静止 snapshotQuietWindow，且期间任何快照 last_error 非空
// 立即失败（reload 失败必须暴露，不能被等成超时）。
func waitSnapshot(t *testing.T, env *e2eEnv) {
	t.Helper()
	writeAtNs := lastAdminWriteNanos.Load()
	if writeAtNs == 0 {
		return // 还没有管理面写：没有待收敛的变更
	}
	writeAt := time.Unix(0, writeAtNs)
	prevGen := planGeneration(t, env)
	quietSince := time.Now()
	deadline := quietSince.Add(pollTimeout)
	tick := time.NewTicker(snapshotPollTick)
	defer tick.Stop()
	for {
		if errs := snapshotLastErrors(t, env); len(errs) > 0 {
			t.Fatalf("快照 reload 失败（不是等待超时）：%s", strings.Join(errs, "; "))
		}
		gen := planGeneration(t, env)
		now := time.Now()
		if gen != prevGen {
			prevGen = gen
			quietSince = now // 有新发布：静止计时清零，等到最后一次发布之后
		}
		if quietSince.Before(writeAt) {
			quietSince = writeAt // 静止起点不得早于最后一次写（去抖窗口合并语义）
		}
		if now.Sub(quietSince) >= snapshotQuietWindow {
			return
		}
		if !now.Before(deadline) {
			t.Fatalf("等待发布计划静止超时(%s)：generation=%d 静止=%s（阈值 %s，最后写 %s）；快照无 last_error",
				pollTimeout, gen, now.Sub(quietSince).Round(time.Millisecond),
				snapshotQuietWindow, writeAt.Format(time.RFC3339Nano))
		}
		<-tick.C
	}
}

// planGeneration GET /routing/plan 的发布计划代际（空视图 = 0，不是错误）。
func planGeneration(t *testing.T, env *e2eEnv) int64 {
	t.Helper()
	c, rb := env.admin(http.MethodGet, "/routing/plan", nil)
	if c != http.StatusOK {
		t.Fatalf("get routing plan: status=%d body=%.500s", c, rb)
	}
	var resp struct {
		Generation int64 `json:"generation"`
	}
	if err := json.Unmarshal([]byte(rb), &resp); err != nil {
		t.Fatalf("parse routing plan: %v body=%.500s", err, rb)
	}
	return resp.Generation
}

// snapshotLastErrors GET /ops/workers 的快照 reload 失败清单（name: 错误文本）。
// 只用于「reload 失败立即暴露」，**不**用 last_reload 做收敛信号（见 waitSnapshot）。
func snapshotLastErrors(t *testing.T, env *e2eEnv) []string {
	t.Helper()
	c, rb := env.admin(http.MethodGet, "/ops/workers", nil)
	if c != http.StatusOK {
		t.Fatalf("get ops workers: status=%d body=%.500s", c, rb)
	}
	var resp struct {
		Snapshots []struct {
			Name      string `json:"name"`
			LastError string `json:"last_error"`
		} `json:"snapshots"`
	}
	if err := json.Unmarshal([]byte(rb), &resp); err != nil {
		t.Fatalf("parse ops workers: %v body=%.500s", err, rb)
	}
	var out []string
	for _, s := range resp.Snapshots {
		if s.LastError != "" {
			out = append(out, s.Name+": "+s.LastError)
		}
	}
	return out
}

// putPrice manual 设价（断言 200）。统一价格表契约：PUT /prices/entry?model=
// 查询参数形态（模型 ID 含 "/"，禁路径参数）；token 档必填 mode。
func putPrice(t *testing.T, env *e2eEnv, model string, body map[string]any) {
	t.Helper()
	full := map[string]any{"mode": "token"}
	for k, v := range body {
		full[k] = v
	}
	c, rb := env.admin(http.MethodPut, "/prices/entry?model="+url.QueryEscape(model), full)
	require.Equal(t, 200, c, "put price %s: %s", model, rb)
}

// createUser 管理面创建用户（balance USD float64），返回 userID。
func createUser(t *testing.T, env *e2eEnv, email string, balanceUSD float64) int64 {
	t.Helper()
	c, rb := env.admin(http.MethodPost, "/users", map[string]any{
		"email": email, "password": "s3cret-pass", "balance": balanceUSD,
	})
	require.Equal(t, 200, c, "create user %s: %s", email, rb)
	return int64(jsonGet(t, rb, "ID").(float64))
}

// userKey 登录拿 JWT + 在组内建 key，返回 (token, key 明文)。
func userKey(t *testing.T, env *e2eEnv, userID, groupID int64) (string, string) {
	t.Helper()
	// 登录：邮箱需还原——users 表按 id 查 email
	email, err := env.dbVal(`SELECT email FROM users WHERE id=$1`, userID)
	require.NoError(t, err)
	c, rb := env.req(http.MethodPost, env.aiURL("/api/user/auth/login"), "", map[string]any{
		"email": email, "password": "s3cret-pass",
	})
	require.Equal(t, 200, c, "login: %s", rb)
	token := jsonGet(t, rb, "token").(string)
	c, rb = env.req(http.MethodPost, env.aiURL("/api/user/keys"), "Bearer "+token, map[string]any{
		"name": "k-" + email, "group_id": groupID,
	})
	require.Equal(t, 200, c, "create key: %s", rb)
	return token, jsonGet(t, rb, "key").(string)
}

// create POST 创建资源并取回 ID（响应 map 顶层的 ID 字段）。
func (e *e2eEnv) create(path string, body map[string]any) int64 {
	e.t.Helper()
	c, rb := e.admin(http.MethodPost, path, body)
	require.Equal(e.t, 200, c, "create %s: %s", path, rb)
	return int64(jsonGet(e.t, rb, "ID").(float64))
}

// jsonGet 逐层取 JSON 值（key 为空 = 返回当前层 map；idx 用于数组层）。
func jsonGet(t *testing.T, body string, keys ...any) any {
	t.Helper()
	var v any
	require.NoError(t, json.Unmarshal([]byte(body), &v), "json parse: %s", body)
	for _, k := range keys {
		switch kk := k.(type) {
		case string:
			if kk == "" {
				continue
			}
			m, ok := v.(map[string]any)
			require.True(t, ok, "expect map at %v in %s", kk, body)
			v = m[kk]
		case int:
			arr, ok := v.([]any)
			require.True(t, ok, "expect array at %v in %s", kk, body)
			v = arr[kk]
		}
	}
	return v
}
