// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package handler 实现 /api/admin/* 的 HTTP 处理：OpenAPI 契约层（oapi-codegen
// 生成的 ServerInterface + chi 路由），JSON in/out。
package handler

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/httpface"
	"github.com/is7qin/c3api/internal/service"
	"github.com/is7qin/c3api/pkg/logx"
)

// AdminAPI 实现生成的 ServerInterface（契约层唯一实现）。
// 注：生成代码自带包级 func Handler(...) 路由助手，故实现结构体命名
// AdminAPI 以避免与生成的 Handler 函数重名。
type AdminAPI struct {
	svc *service.Service
	ops OpsOptions // 运维观测装配（GetOpsWorkers 用；变参注入，零值 = 端点返回空）
	// usageSnap codex 额度快照数据源（service 侧回填删除后，调用方
	// （GetAccountsUsage fan-out）经构造直调适配器；nil = 未装配 → codex
	// 账号返回 null 快照，不 panic，与旧 nil 回填语义一致）。
	usageSnap CodexUsageProber
	// accountIDResolver codex account id 的在线查询面（PAT whoami）——保存/导入
	// 时的补全策略见 codex_account_id.go 的 deriveAccountID。nil = 未装配 → PAT
	// 分支留空（不 500、不 panic、不阻塞保存）。类型是本包声明的消费方接口，
	// 刻意不写成 sdkbridge 的具体类型。
	accountIDResolver AccountIDResolver
	// pricingSync 价格手动同步/预览编排面（service 侧回填删除后，
	// sync/preview 端点经构造直调 worker；nil = 未装配 → 端点 500，不 panic，
	// 与旧 nil-fetcher 降级语义一致）。类型是本包声明的消费方接口
	// （pricing_port.go），刻意不写成具体 worker 类型。
	pricingSync PricingSync
	// log fan-out 未知上游错误 Warn（nil = 静默；生产经 OpsOptions 注入）。
	log           *logx.Logger
	overviewCache *ttlCache     // 统计面 30s；键含参数、请求时区与本地日界。
	usersTopCache usersTopCache // 榜单只随在途快照换代，不另起 TTL。
	// now 可注入时钟（默认 time.Now；测试注入断言日界滚转和快照到期）。
	now func() time.Time
	// 无统计时区字段：`timezone` 每请求解析（stats_zone.go），进程零可变时区。
}

// New 构造契约处理器（路由由 HandlerWithOptions 生成）。
// ops 变参：GetOpsWorkers 的 worker 引用在组合根（cmd/server/main.go）持有，
// 由装配面注入；缺省零值 = 端点返回空（测试/无运维装配场景零改动）。
// 统计时区不是进程态：每请求 `timezone` 参数在 handler 边界解析
// （resolveStatsZone，stats_zone.go），AdminAPI 绝不持有 Location
// （request-browser-timezone-stats——无进程级可变得时区）。
func New(svc *service.Service, ops ...OpsOptions) *AdminAPI {
	var o OpsOptions
	if len(ops) > 0 {
		o = ops[0]
	}
	return &AdminAPI{
		svc:               svc,
		ops:               o,
		usageSnap:         o.UsageSnap,
		accountIDResolver: o.AccountIDResolver,
		pricingSync:       o.PricingSync,
		log:               o.Log,
		overviewCache:     newTTLCache(30 * time.Second),
		usersTopCache:     usersTopCache{items: make(map[int]cachedUsersTop)},
		now:               time.Now,
	}
}

// Router 返回带 /api/admin 前缀的 chi 路由（替代原 Routes/RoutesMux）。
// ErrorHandlerFunc 覆盖生成的默认 http.Error 纯文本 400：参数绑定失败
// （InvalidParamFormatError 等）统一输出契约 ErrorResponse（{"error": ...}）。
func (h *AdminAPI) Router() http.Handler {
	return HandlerWithOptions(h, ChiServerOptions{
		BaseURL: "/api/admin",
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			// 生成路由在进入订单 handler 前绑定 id，绑定错误也不能回显输入。
			if path := r.URL.Path; r.Method == http.MethodPost && strings.HasPrefix(path, "/api/admin/orders/") &&
				(strings.HasSuffix(path, "/close") || strings.HasSuffix(path, "/force-pay")) {
				writeOrderCommandErr(w, service.ErrInvalidInput)
				return
			}
			httpface.WriteErr(w, http.StatusBadRequest, err.Error())
		},
	})
}

// normalizeIDs 校验批量 ids 1–100 条且去重（返回去重后列表，条数按去重后计）。
func normalizeIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 || len(ids) > 100 {
		return nil, errors.New("ids must contain 1-100 entries")
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}
