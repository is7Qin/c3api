// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/inputmodel"
	"github.com/is7qin/c3api/pkg/logx"
)

// UpstreamModelLister 是上游模型目录读取的执行面（`*probe.Prober` 实现；接口
// 定义在 service 侧，组合根构造注入）。nil = 未装配 → 两个入口返回装配错误，
// handler 按默认 500 映射（与 Prober 同一纪律：装配错误必须显形）。
type UpstreamModelLister interface {
	ListModels(ctx context.Context, req domain.UpstreamModelsRequest) (domain.UpstreamModels, error)
}

// UpstreamModelsPreviewInput 是预览端点的已解码输入：现填的 base_url 与 key。
// key 只在一次请求内存在（不落库、不进日志、不进错误文本、不回显）。
type UpstreamModelsPreviewInput struct {
	BaseURL string
	APIKey  string
}

// upstreamModelsPageSize 账号扫描的分页大小（模板下的启用账号通常个位数；
// 这里只保证「第一个有密钥的账号」不会因为首页全都空密钥而漏掉）。
const upstreamModelsPageSize = 100

// upstreamModelsBusyText 是并发闸满的固定文案（429 body 逐字包含它）。
const upstreamModelsBusyText = "upstream models fetch busy"

// upstreamModelsEndpoint 组装模型目录的完整 URL——**两个入口共用这一份**：
// base_url 判据复用 validateBaseURL（可解析 + scheme/host + 拒 /v1 结尾，唯一
// 实现），再剥尾斜杠拼 domain.UpstreamModelsPathTail。
//
// 为什么不判 scheme 白名单：validateBaseURL 今天没有 http/https 白名单，收紧它
// 会改变既有模板/账号 base_url 的接受集（公共契约），属另一个任务；非 http(s)
// 在这里通过校验、在传输层以固定 502 显式失败（不会发出任何出站请求）。
func upstreamModelsEndpoint(base string) (string, error) {
	if strings.TrimSpace(base) == "" {
		return "", ErrInvalidInput
	}
	if err := validateBaseURL(base); err != nil {
		return "", err
	}
	endpoint := strings.TrimSuffix(base, "/") + domain.UpstreamModelsPathTail
	if len(endpoint) > domain.UpstreamModelsMaxBaseURLLen {
		return "", ErrInvalidInput
	}
	return endpoint, nil
}

// FetchTemplateUpstreamModels 用**模板下已保存的账号密钥**拉取上游模型目录。
//
// 判定顺序是契约（全部在发请求之前；顺序不得调整——例如静态密钥判据必须早于
// 生效 base_url，否则非静态类型会先拿到 BPS 固定端点并对它发 /v1/models）：
//  1. 模板存在（缺失 → 404）；
//  2. 凭据类型走静态密钥（BPS / codex 族 → 400：它们的密钥不是「一个可透传的
//     Bearer」）；
//  3. 该模板下**启用**且有 upstream_key 的账号，按 id 升序取第一个；
//  4. 生效 base_url（domain.EffectiveBaseURL，唯一优先级实现）非空 → 拼地址；
//  5. 出口 fail-closed（绑定存在但不可用 → 400，且不调用执行面）。
func (s *Service) FetchTemplateUpstreamModels(ctx context.Context, id int64) (domain.UpstreamModels, error) {
	return s.fetchUpstreamModels(ctx, id, func(ctx context.Context) (domain.UpstreamModelsRequest, error) {
		return s.templateUpstreamModelsRequest(ctx, id)
	})
}

// FetchUpstreamModelsPreview 用**现填的 base_url + key** 预览上游模型目录：
// 不落库、不需要模板、不需要账号，出口为零值（直连）。
//
// 输入校验（空 base_url/key、key 超长、base_url 非法/超长）全部先于出口与执行面，
// 与已存路径共用同一个 upstreamModelsEndpoint 与同一个并发闸。
func (s *Service) FetchUpstreamModelsPreview(ctx context.Context, in UpstreamModelsPreviewInput) (domain.UpstreamModels, error) {
	return s.fetchUpstreamModels(ctx, 0, func(context.Context) (domain.UpstreamModelsRequest, error) {
		return previewUpstreamModelsRequest(in)
	})
}

// previewUpstreamModelsRequest 是预览路径的输入校验 + 请求组装（纯函数，不读库）。
func previewUpstreamModelsRequest(in UpstreamModelsPreviewInput) (domain.UpstreamModelsRequest, error) {
	if strings.TrimSpace(in.BaseURL) == "" || strings.TrimSpace(in.APIKey) == "" {
		return domain.UpstreamModelsRequest{}, ErrInvalidInput
	}
	if len(in.APIKey) > domain.UpstreamModelsMaxKeyLen {
		return domain.UpstreamModelsRequest{}, ErrInvalidInput
	}
	endpoint, err := upstreamModelsEndpoint(in.BaseURL)
	if err != nil {
		return domain.UpstreamModelsRequest{}, err
	}
	// 出口零值 = 直连（预览没有账号，也就没有代理绑定）。
	return domain.UpstreamModelsRequest{Endpoint: endpoint, APIKey: in.APIKey}, nil
}

// templateUpstreamModelsRequest 是已存模板路径的解析面（步骤 1..5）。
func (s *Service) templateUpstreamModelsRequest(ctx context.Context, id int64) (domain.UpstreamModelsRequest, error) {
	tpl, err := s.store.GetTemplate(ctx, id)
	if err != nil {
		return domain.UpstreamModelsRequest{}, mapRepoErr(err)
	}
	if tpl == nil {
		return domain.UpstreamModelsRequest{}, fmt.Errorf("%w: id=%d missing", ErrNotFound, id)
	}
	// 静态通道判据是**唯一**来源（credential.Type.UsesStaticKey）：BPS 的端点由
	// provider 拥有、codex 族用 SDK 自带鉴权，两者都没有「可透传的 Bearer key」。
	if !tpl.CredentialType.UsesStaticKey() {
		return domain.UpstreamModelsRequest{}, fmt.Errorf("%w: 该凭据类型不走静态密钥，不支持拉取上游模型目录", ErrInvalidInput)
	}
	acc, err := s.templateUpstreamModelsAccount(ctx, id)
	if err != nil {
		return domain.UpstreamModelsRequest{}, err
	}
	base := domain.EffectiveBaseURL(tpl, acc)
	if strings.TrimSpace(base) == "" {
		return domain.UpstreamModelsRequest{}, fmt.Errorf("%w: 模板未配置 base_url", ErrInvalidInput)
	}
	endpoint, err := upstreamModelsEndpoint(base)
	if err != nil {
		return domain.UpstreamModelsRequest{}, err
	}
	// 出口 fail-closed（与探测同一判据与文案）：绑定存在但行缺失/不可见/禁用 ⇒
	// 400 且不发任何上游请求，绝不回落直连。
	req := domain.UpstreamModelsRequest{Endpoint: endpoint, APIKey: acc.UpstreamKey}
	if acc.ProxyID != nil {
		if acc.Proxy == nil || !acc.Proxy.Enabled {
			return domain.UpstreamModelsRequest{}, fmt.Errorf("%w: 账号出口绑定不可用", ErrInvalidInput)
		}
		req.Egress = acc.Proxy.EgressSpec()
	}
	return req, nil
}

// templateUpstreamModelsAccount 选「该模板下第一个有密钥的启用账号」。
//
// 为什么扫而不是 LIMIT 1：查询面没有「upstream_key 非空」的过滤（inputmodel.ListQuery
// 只有筛选/排序/分页），首行可能恰好是空密钥账号；用 LIMIT 1 会把它误判成「该模板
// 下没有已保存密钥的账号」。判定是**确定性**的（id 升序首中），不做轮询/健康打分。
func (s *Service) templateUpstreamModelsAccount(ctx context.Context, templateID int64) (*domain.Account, error) {
	enabled := true
	var found []*domain.Account
	for offset := 0; ; offset += upstreamModelsPageSize {
		accs, total, err := s.ListAccounts(ctx, inputmodel.ListQuery{
			TemplateID: templateID,
			Enabled:    &enabled,
			Sort:       "id",
			Order:      "asc",
			Limit:      upstreamModelsPageSize,
			Offset:     offset,
		})
		if err != nil {
			return nil, mapRepoErr(err)
		}
		found = append(found, accs...)
		if len(accs) < upstreamModelsPageSize || int64(offset+len(accs)) >= total {
			break
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("%w: 该模板下没有已保存密钥的账号", ErrInvalidInput)
	}
	// 排序在 service 侧再做一次：分页次序属于存储实现，这里只认「id 升序首中」。
	slices.SortFunc(found, func(a, b *domain.Account) int { return cmp.Compare(a.ID, b.ID) })
	for _, acc := range found {
		if acc != nil && acc.UpstreamKey != "" {
			return acc, nil
		}
	}
	return nil, fmt.Errorf("%w: 该模板下没有已保存密钥的账号", ErrInvalidInput)
}

// fetchUpstreamModels 是两条入口的**唯一**执行核心：准入 → 组装请求 → 能力判空
// → 唯一总期限 → 执行 → 错误映射 → 恰好一条日志。
//
// 准入在任何存储读取之前（与探测同纪律）：队列满返回 429，绝不先读库再排队。
// resolve 做该路径自己的校验/读取（模板路径读库，预览路径纯校验）。
func (s *Service) fetchUpstreamModels(ctx context.Context, templateID int64, resolve func(context.Context) (domain.UpstreamModelsRequest, error)) (domain.UpstreamModels, error) {
	start := time.Now()
	var (
		status int
		reason string
	)
	// fail 是唯一的失败出口：先取 StatusError 的状态/原因（日志字段），再写
	// 一条 warn，最后把已经映射好的错误交回调用方。
	fail := func(err error) (domain.UpstreamModels, error) {
		var statusErr *domain.UpstreamModelsStatusError
		if errors.As(err, &statusErr) && statusErr != nil {
			status, reason = statusErr.Status, statusErr.Reason
		}
		s.logUpstreamModels(templateID, domain.UpstreamModels{}, status, reason, time.Since(start), err)
		return domain.UpstreamModels{}, err
	}

	release, aerr := s.modelsLimiter.acquire(ctx)
	if aerr != nil {
		if errors.Is(aerr, errProbeBusy) {
			return fail(fmt.Errorf("%w: %s", ErrTooManyRequests, upstreamModelsBusyText))
		}
		// ctx 取消/过期：原样透传（不是上游故障，也不该写 502）。
		return fail(aerr)
	}
	defer release()

	req, rerr := resolve(ctx)
	if rerr != nil {
		return fail(rerr)
	}
	if s.modelLister == nil {
		return fail(errors.New("service: upstream model lister not configured"))
	}
	// 执行面唯一总期限（domain.UpstreamModelsTimeout = 10s）：只包上游往返。
	// resolve 的存储读取走**调用方** ctx（已在上方完成），与本期限无关——把读库
	// 算进这 10s 会让慢查询把上游往返的预算吃掉，也会把「读库超时」误报成上游超时。
	octx, cancel := context.WithTimeout(ctx, domain.UpstreamModelsTimeout)
	defer cancel()
	out, lerr := s.modelLister.ListModels(octx, req)
	if lerr != nil {
		// 客户端断连原样透传；其余一律 502 固定前缀（含上游状态码/本地原因），
		// 底层错误文本与响应体都不外泄。
		if errors.Is(lerr, context.Canceled) {
			return fail(lerr)
		}
		// 状态/原因事实在映射前取出（日志面要它们），对外文案仍由 domain 的
		// Error() 拼好再包一层 ErrUpstream——不重新解析文案、不改携带形状。
		var statusErr *domain.UpstreamModelsStatusError
		if errors.As(lerr, &statusErr) {
			status, reason = statusErr.Status, statusErr.Reason
			return fail(fmt.Errorf("%w: %s", ErrUpstream, statusErr.Error()))
		}
		return fail(fmt.Errorf("%w: %s", ErrUpstream, domain.UpstreamModelsFetchFailed))
	}
	s.logUpstreamModels(templateID, out, 0, "", time.Since(start), nil)
	return out, nil
}

// logUpstreamModels 每次调用恰好一条：成功 info、失败 warn。字段只有
// template_id / count / truncated / duration_ms（失败再加 status / reason）——
// base_url、api_key 与上游响应体一律不记（密钥边界 + 文案受控纪律）。
func (s *Service) logUpstreamModels(templateID int64, out domain.UpstreamModels, status int, reason string, dur time.Duration, err error) {
	if s.log == nil {
		return
	}
	fields := []logx.Field{
		logx.Int64("template_id", templateID),
		logx.Int("count", len(out.Models)),
		logx.Bool("truncated", out.Truncated),
		logx.Int64("duration_ms", dur.Milliseconds()),
	}
	if err != nil {
		if status > 0 {
			fields = append(fields, logx.Int("status", status))
		}
		if reason != "" {
			fields = append(fields, logx.String("reason", reason))
		}
		s.log.Warn("upstream_models", fields...)
		return
	}
	s.log.Info("upstream_models", fields...)
}
