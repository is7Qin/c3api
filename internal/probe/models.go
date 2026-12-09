// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package probe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/is7qin/c3api/internal/domain"
)

// ListModels 执行一次上游模型目录读取（`GET {base_url}/v1/models`）：用调用方
// 组装好的完整 URL 与出口发一条只读 GET，返回解析后的模型名集合。
//
// 它是**管理面只读 GET**，与数据面出站面不是同一类东西：
//   - 不经 pkg/aiclient 的 Factory（没有格式、没有请求体、没有 URL 缓存），
//   - **不下发模板 `request_patch`**——patch 是「按请求格式选择的**推理**出站
//     声明」，模型目录没有格式也不是推理；custom 模板若要求该 GET 带 patch 头，
//     这里不会失败在 patch 上，而是由上游返回 4xx → 固定 502（显式失败，不静默
//     失效，也不为此手写第二份头装饰），
//   - 不写日志（本包不 import logx；日志面在 service）。
//
// 守卫三件事全部来自 guardedClient（origin 锁定 / 不跟随重定向 / 2 MiB 上限）：
// 本函数不复制任何一份。
//
// 失败只有一种类型（*domain.UpstreamModelsStatusError），Reason 只装本地原因、
// Status 只装上游状态码；底层传输错误文本、上游响应体、URL 与 APIKey 都不进入
// 错误文本——管理面的 502 body 直接取 err.Error()。
//
// 出口判空是**本函数自己**的责任：调用方不得先自行 p.pool.For（pool 为 nil 时
// 会在管理端点上 panic）。错误文本与既有探测面逐字节相同。
func (p *Prober) ListModels(ctx context.Context, req domain.UpstreamModelsRequest) (domain.UpstreamModels, error) {
	if p.pool == nil {
		return domain.UpstreamModels{}, errEgressPoolNotConfigured
	}
	eg := p.pool.For(req.Egress)
	if eg == nil || eg.HTTP() == nil {
		return domain.UpstreamModels{}, errEgressClientNotConfigured
	}
	u, err := url.Parse(req.Endpoint)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		// 纯防御：service 侧拼出来的 endpoint 必然可解析（upstreamModelsEndpoint 先过
		// validateBaseURL）。这里不写字面量文案，走与传输失败同形的固定词表（状态 0、
		// 本地原因为空 ⇒ 文案就是 domain.UpstreamModelsFetchFailed），URL/密钥不外泄。
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{}
	}
	hc, err := p.guardedClient(u, eg, domain.ProbeMaxBodyBytes, domain.ProbeMaxBodyBytes, false)
	if err != nil {
		return domain.UpstreamModels{}, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, req.Endpoint, nil)
	if err != nil {
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{}
	}
	// 头只有两项：模型目录是只读目录查询，不需要任何格式相关的头，也不携带
	// 模板 request_patch（见函数注释）。APIKey 只在这里出现一次。
	hreq.Header.Set("Authorization", "Bearer "+req.APIKey)
	hreq.Header.Set("Accept", "application/json")

	resp, err := hc.Do(hreq)
	if err != nil {
		// 客户端断连原样透传（不写 502）：service 与 handler 都不该把「请求方
		// 走了」记成上游故障。其余传输失败（含超时）一律状态 0 的固定文案，
		// 底层 err 文本不泄露。
		if ctxErr := ctx.Err(); errors.Is(ctxErr, context.Canceled) {
			return domain.UpstreamModels{}, ctxErr
		}
		if errors.Is(err, context.Canceled) {
			return domain.UpstreamModels{}, context.Canceled
		}
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{}
	}
	defer resp.Body.Close()

	// 上限判据：读 max+1 字节，多出来的那一个字节就是「溢出」的证据（transport
	// 已对 2xx 放行到 max+1，非 2xx 恰好 max ⇒ 非 2xx 不会走到这里）。
	body, err := io.ReadAll(io.LimitReader(resp.Body, domain.ProbeMaxBodyBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); errors.Is(ctxErr, context.Canceled) {
			return domain.UpstreamModels{}, ctxErr
		}
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{}
	}
	if int64(len(body)) > domain.ProbeMaxBodyBytes {
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{Reason: domain.UpstreamModelsReasonBodyTooLarge}
	}
	// 非 2xx：只带状态码（Reason 留空，否则文案会重复），不读/不回显响应体。
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{Status: resp.StatusCode}
	}
	// 语法与形状分两档：坏 JSON 与「不是模型目录」是两件不同的事，运维要能一眼
	// 区分（前者多半是网关/代理插了 HTML 错误页，后者是上游没有该端点）。
	if !json.Valid(body) {
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{
			Status: resp.StatusCode,
			Reason: domain.UpstreamModelsReasonNotJSON,
		}
	}
	models, truncated, perr := domain.ParseUpstreamModels(body, domain.UpstreamModelsMax)
	if perr != nil {
		// 只有「形状不对 / id 解不出」才是失败。**合法空目录不是错误**：上游确实可能
		// 没有模型（`{"data":[]}` ⇒ 200 + 空列表），把它当 502 会让管理面把一个合法的
		// 空目录报成上游故障。前端已有空候选路径。
		return domain.UpstreamModels{}, &domain.UpstreamModelsStatusError{
			Status: resp.StatusCode,
			Reason: domain.UpstreamModelsReasonNotModelList,
		}
	}
	// 空目录与截断都可能是零值；Models 统一给非 nil 空切片（`[]` 而非 `null`），
	// 管理面前端据 length 判空。
	if models == nil {
		models = []string{}
	}
	return domain.UpstreamModels{Models: models, Endpoint: req.Endpoint, Truncated: truncated}, nil
}
