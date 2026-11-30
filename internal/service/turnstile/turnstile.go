// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package turnstile 是 CAPTCHA provider 的 Turnstile 实现（spec captcha-provider §2.3）：
// 一次 siteverify POST 换取 (action, err) 二元结论，其余判定全部在上层。
//
// 为什么是这个形状（三条都不可省）：
//   - **一次入站换一次出站，1:1**：没有熔断/预算/准入槽/限流（需求里没有；放大系数=1）。
//     唯一需要的护栏是 5s context 超时——慢上游只占住一个 goroutine，客户端 RST 即
//     撤回到站请求（上游 socket 随之关闭，与攻击者 1:1）。
//   - **不发 remoteip / idempotency_key / 不重试**：remoteip 在默认配置下由请求头
//     决定、可伪造（传它是主动喂假信号），后两者对"1 次入站"没有意义。
//   - **success:false 按「谁的错」二分**（唯一规则）：Cloudflare 说这个 token 不行 ⇒
//     domain.ErrCaptchaTokenRejected（用户侧、上层 400 且不记日志）；我方不可信
//     （密钥/请求格式/内部错误/未知码）⇒ transport 错误（上层 503 + Warn）。
//     `bad-request` 归后者：它的原文是 "Check request format and parameters"——
//     那是我方的表单问题，归 400 会让一次字段改名表现为「全量 400 + 我方零日志」。
//   - 生产与测试**共用同一个 Verify**：不存在任何测试密钥/联调豁免分支（X6）。
//     测试要造"action 不符"，让假服务回显错误 action 即可。
package turnstile

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/is7qin/c3api/internal/domain"
)

const (
	// officialURL 官方 siteverify 端点（endpoint 字段默认值）。
	officialURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"
	// timeout 单次校验的硬上限（§0.3：不可放宽——它是"1:1 不退化"的前提之一）。
	timeout = 5 * time.Second
	// maxBody 响应体上限：正常响应 <1 KiB，4 KiB 已远超；超限按传输故障处理
	//（不解析被截断的 JSON）。
	maxBody = 4 << 10
	// providerName 选路键（settings captcha.provider 的值）。
	providerName = "turnstile"
	// tokenValidity Turnstile token 有效期（R-4：300s）——一次性消费的 TTL 取它。
	tokenValidity = 5 * time.Minute
)

// rejectedCodes 归「Cloudflare 判定该 token 不行」的错误码（用户侧 ⇒ 400）。
// 其余一切（含 bad-request / invalid-input-secret / internal-error / 未知码）
// 都归我方故障（⇒ 503 + Warn）。
var rejectedCodes = map[string]bool{
	"invalid-input-response": true,
	"timeout-or-duplicate":   true,
	"missing-input-response": true,
}

// Provider Turnstile 实现。endpoint 未导出：生产恒 officialURL，测试在同包内
// 构造 &Provider{hc: srv.Client(), endpoint: srv.URL}（不导出第二个构造器——
// 那就等于给生产开了一条"改端点"的后门）。
type Provider struct {
	hc       *http.Client
	endpoint string
}

// New 构造（hc 由组合根注入：超时/不跟随重定向/不走 HTTP_PROXY 都在那里定）。
func New(hc *http.Client) *Provider {
	return &Provider{hc: hc, endpoint: officialURL}
}

// Name provider 名（settings captcha.provider 的匹配键）。
func (p *Provider) Name() string { return providerName }

// TokenValidity 本 provider 签发的 token 有效期（300s）：Redis 一次性消费的
// TTL 取它——换 provider 不改 service（K4 的边界在这里）。
func (p *Provider) TokenValidity() time.Duration { return tokenValidity }

// Verify 调一次 siteverify，返回签发方绑定的 action。
//
//   - err == nil ⇒ 响应 success:true（action 无该字段即空串）
//   - domain.ErrCaptchaTokenRejected ⇒ token 无效/过期/重复（用户侧）
//   - 其他 error ⇒ 传输/协议/我方配置或请求格式故障
//
// **不比对 purpose**（purpose 的生命周期属于编排层）；**不记日志**（本包不 import
// logx）；**不回显 secret/token**（错误串里只有状态码/原因分类）。
func (p *Provider) Verify(ctx context.Context, secret string, token domain.CaptchaToken) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 只发两个字段：remoteip（X2）与 idempotency_key（X7）刻意不发。
	form := url.Values{"secret": {secret}, "response": {string(token)}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("turnstile: build siteverify request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := p.hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("turnstile: siteverify: %w", err)
	}
	// defer 必须挂在读 body 之前：否则解析失败路径会漏关连接。
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		// 非 2xx 一律传输错误，**不解析 body**（错误页不是 siteverify 响应）。
		return "", fmt.Errorf("turnstile: siteverify status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return "", fmt.Errorf("turnstile: read siteverify body: %w", err)
	}
	if len(body) > maxBody {
		return "", fmt.Errorf("turnstile: siteverify body exceeds %d bytes", maxBody)
	}

	var out siteVerifyResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("turnstile: decode siteverify body: %w", err)
	}
	if out.Success {
		return out.Action, nil
	}
	// success:false：按「谁的错」二分。空 error-codes 也走这里 ⇒ 我方不可信。
	for _, code := range out.ErrorCodes {
		if rejectedCodes[code] {
			return "", domain.ErrCaptchaTokenRejected
		}
	}
	return "", fmt.Errorf("turnstile: siteverify rejected: error-codes=[%s]", strings.Join(out.ErrorCodes, ","))
}

// siteVerifyResponse siteverify 响应（只取本包需要的三个字段）。
type siteVerifyResponse struct {
	Success    bool     `json:"success"`
	Action     string   `json:"action"`
	ErrorCodes []string `json:"error-codes"`
}
