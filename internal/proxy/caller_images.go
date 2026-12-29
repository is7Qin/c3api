// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package proxy

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/is7qin/c3api/internal/api"
	"github.com/is7qin/c3api/internal/billing"
	"github.com/is7qin/c3api/internal/domain"
	"github.com/is7qin/c3api/internal/rule"
	"github.com/is7qin/c3api/pkg/sserelay"
)

// upstreamPath 图片端点路径：generations 与 edits 各有一键（同一格式两个端点，
// 不能共用），未配置回落 imagesCaller 自带默认。
func (c *imagesCaller) upstreamPath(sel *api.Selection) string {
	if c.op == domain.OpImagesEdits {
		return targetPath(sel, pathKeyImagesEdits, c.path)
	}
	return targetPath(sel, pathKeyImagesGen, c.path)
}

// patchKey 图片端点的 request_patch 格式键：与 upstreamPath 同源按 op 取
// generations/edits 两键（同一格式两个端点，不能共用一个键；spec §7.1 评审 M2）。
func (c *imagesCaller) patchKey() domain.UpstreamPathKey {
	if c.op == domain.OpImagesEdits {
		return patchKeyImagesEdits
	}
	return patchKeyImagesGen
}

// imagesCaller 是 openai-images 格式的 UpstreamCaller：
// 内置端点转发模板 base_url + /v1/images/<path>（generations|edits）；custom 模板
// 配了该键则原样透传（targetPath）。api_key / responses-special 两类型直连；
// images 直连不经 strip_image_tools。codex 类型分流到 codexImagesCaller。双协议：
//   - JSON：model 顶层提取 + setModel 模型映射改写 + stream 探测（SSE 透传）
//   - multipart：body 原样透传（含图片文件字节与 boundary，Content-Type 保留）；
//     不做 JSON 重写，form model 原样透传
type imagesCaller struct {
	p    *Proxy
	path string // 上游路径（"images/generations" | "images/edits"）
	op   domain.OperationTag
}

func (c *imagesCaller) operationTag() domain.OperationTag { return c.op }

func (c *imagesCaller) Call(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, groupID int64, start time.Time, sel *api.Selection, cred string, body []byte, stream bool) (int, []byte, bool, error) {
	p := c.p
	contentType := r.Header.Get("Content-Type")
	multipart := isMultipartForm(contentType)
	reqModel := gjson.GetBytes(body, "model").String()
	if multipart {
		reqModel = imagesMultipartModel(body, contentType)
	}
	// multipart 原样透传，保留 boundary；JSON 才做模型映射改写。
	upBody := body
	if !multipart {
		nb, err := setModel(body, sel.Model)
		if err != nil {
			// 模型映射改写失败（body 非 JSON 对象等）：不得静默转发未映射 body，
			// 返回错误交 failover 循环分类（handled=false，对齐 caller_chat 的
			// setStreamAndModel 失败语义——S6 修复）。
			return 0, nil, false, err
		}
		upBody = nb
	}
	upCT := ""
	if multipart {
		upCT = contentType
	}
	opTag := OperationTag(c.op)
	// generations 与 edits 共用图像计费口径，但 operation tag 必须保持独立，避免质量数据碰撞。

	if stream {
		ctx, cancel := p.streamBudgetCtx(ctx)
		defer cancel()
		// request_patch：multipart 的 body 结构性跳过（非 JSON，只注入头）；
		// JSON body 照常 splice（spec §3 矩阵）。
		patchKey := c.patchKey()
		upBody = p.bodyPatch(sel, patchKey, upBody)
		resp, err := p.clients.ImagesRaw(ctx, sel.TemplateID, sel.BaseURL, c.upstreamPath(sel), cred, upCT, upBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKey, cred))
		if err != nil {
			return statusOf(err), upstreamBody(err), false, err
		}
		if resp.StatusCode != http.StatusOK {
			rb := readUpstreamBody(resp)
			resp.Body.Close()
			// 2xx-非-200 归一 502 再交 pipeline（attempt_outcome 拒绝 ResultFailed+2xx）。
			return streamUpstreamStatus(resp.StatusCode), rb, false, nil
		}
		writeSSEHeaders(w)
		// typed images（真上游 SSE 流）随五路传通用保活间隔（可静默 → 需通用
		// 保活）。仍经统一 Output 获得写前 seam 与出口判定。
		out := sserelay.NewOutput(w, p.cfg.StreamKeepaliveInterval, sserelay.OutputOptions{Ctx: ctx, Cancel: cancel})
		defer out.Release()
		// 首帧到达即记录 TTFT（写出前 seam）；每帧按 image 事件提取张数与 image tokens。
		var ttft *int64
		var imgCount, imgII, imgIO int64
		result := sserelay.RelayWithResult(ctx, w, resp.Body, sserelay.Config{
			Output: out,
			OnEvent: func(ev sserelay.Event) {
				if ttft == nil {
					ms := time.Since(start).Milliseconds()
					ttft = &ms
				}
				if ok, ii, io := billing.ImageStreamEvent(ev.Data); ok {
					imgCount++
					imgII, imgIO = ii, io
				}
			},
		})
		source := sampleStreamSource(result, domain.StreamTerminalUnknown, nil)
		err = result.Err
		resp.Body.Close()
		u := usageTuple{ii: imgII, io: imgIO, calls: imgCount}
		usage := AttemptUsage{InputTokens: imgII, OutputTokens: imgIO, CallCount: imgCount}
		timing := AttemptTiming{LatencyMS: time.Since(start).Milliseconds(), TTFTMS: ttft}
		if err != nil {
			// 统一出口判定（§3.7）：取消/写失败不补写；未提交交 pipeline；已提交写 SSE error。
			exit := classifyStreamExit(ctx, out, err, usage, ttft)
			if exit == streamExitUncommitted {
				source.handoff(r.Context(), ctx, out)
				// 未提交 → pipeline（handled=false，可 failover/写 JSON）；缓冲残余丢弃。
				// 网关预算到期（零帧）给错误打标记：pipeline 归类成 timeout（§3.1）。
				return upstreamStatusOf(err), nil, false, markGatewayBudget(ctx, err)
			}
			// 已提交 / 写失败：唯一归因（§3 序 0a–0c + 1–5）。
			f := streamFailureOf(ctx, exit, err, upstreamKeyOf(sel))
			// 交付事实快照（必须在补写 SSE error 帧之前）：补写失败会把 WriteFailed
			// 由 false 翻成 true，晚读会让同一次故障的取值漂移。
			state := out.State()
			framesSent, writeFailed := state.Delivery == sserelay.DeliveryBusiness, state.WriteFailed
			observation := source.freeze(r.Context(), ctx, state)
			if exit == streamExitClientCancel {
				// 图像流客户端断开不触发健康惩罚；保留已采 usage。
				outcome := mergeDispatchBase(ctx, imagesOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultClientCancel, 0, CommitResponseStarted, ttft != nil, true, false))
				p.observeDispatchOutcome(ctx, outcome, nil)
				l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIImages, logStatusForFailure(f), f.ET, u, start))
				l.TTFTMS = ttft
				l.ErrorMessage, l.Stream = f.message(), observation
				// 交付事实（唯一折算入口）：framesSent/writeFailed 取补写前快照，
				// clientCancel 由出口归因派生（0a）。
				p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
				return 0, nil, true, nil
			}
			if exit == streamExitCommitted {
				writeClientStreamError(out, domain.FormatOpenAIImages, err, false)
			}
			code := statusOf(err)
			// 类型层占位编码（Validate：failed+status 0 的 sent_ambiguous 要求
			// BusinessFrameSent=true；非 0 状态只能 upstream_responded）。真实交付
			// 事实由出口的 sserelay.Output 另算，持久化列不读本字段。
			commit := CommitUpstreamResponded
			business := false
			if code == 0 {
				commit = CommitSentAmbiguous
				business = true
			}
			outcome := mergeDispatchBase(ctx, imagesOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultFailed, AttemptStatus(code), commit, business, true, false))
			p.observeDispatchOutcome(ctx, outcome, timeoutHealth(f, framesSent))
			l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIImages, logStatusForFailure(f), f.ET, u, start))
			l.TTFTMS = ttft
			l.ErrorMessage, l.Stream = f.message(), observation
			// 交付事实（唯一折算入口）：framesSent/writeFailed 取补写前快照，
			// clientCancel 由出口归因派生（0b/0c）。
			p.finish(ctx, start, sel, withCommit(l, commitStateFor(framesSent, writeFailed, clientEnded(exit, f))))
			return 0, nil, true, nil
		}
		outcome := mergeDispatchBase(ctx, imagesOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultSuccess, 200, CommitResponseStarted, true, true, false))
		health := &AttemptHealthEvent{Kind: rule.KindOK}
		p.observeDispatchOutcome(ctx, outcome, health)
		l := logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIImages, 200, domain.ErrNone, u, start))
		l.TTFTMS = ttft
		p.finish(ctx, start, sel, withCommit(l, CommitResponseStarted))
		return 200, nil, true, nil
	}

	// request_patch：multipart body 结构性跳过；JSON body 照常（非流式分支）。
	patchKey := c.patchKey()
	upBody = p.bodyPatch(sel, patchKey, upBody)
	resp, err := p.clients.ImagesRaw(ctx, sel.TemplateID, sel.BaseURL, c.upstreamPath(sel), cred, upCT, upBody, r.Header, sel.Egress.HTTP(), headerDecorator(sel, patchKey, cred))
	if err != nil {
		return statusOf(err), upstreamBody(err), false, err
	}
	if resp.StatusCode != http.StatusOK {
		rb := readUpstreamBody(resp)
		resp.Body.Close()
		// 非流式透传：归一 502 仅用于流式站点（非流式语义属 spec 非目标）。
		return resp.StatusCode, rb, false, nil
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return 0, nil, false, err
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
	// 非流式按响应 data 长度计张数，image tokens 单独计费。
	ii, io, count := billing.ImageUsageFromResponse(data)
	usage := AttemptUsage{InputTokens: ii, OutputTokens: io, CallCount: count}
	timing := AttemptTiming{LatencyMS: time.Since(start).Milliseconds()}
	outcome := mergeDispatchBase(ctx, imagesOutcome(reqID, sel, reqModel, opTag, timing, usage, ResultSuccess, 200, CommitResponseStarted, true, true, false))
	health := &AttemptHealthEvent{Kind: rule.KindOK}
	p.observeDispatchOutcome(ctx, outcome, health)
	p.finish(ctx, start, sel, withCommit(logWithCtx(ctx, p.buildLog(reqID, groupID, sel.AccountID, reqModel, sel.LogMappedModel(reqModel), domain.FormatOpenAIImages, 200, domain.ErrNone, usageTuple{ii: ii, io: io, calls: count}, start)), CommitResponseStarted))
	return 200, nil, true, nil
}

func imagesOutcome(reqID string, sel *api.Selection, reqModel string, op OperationTag, timing AttemptTiming, usage AttemptUsage, result AttemptResult, status AttemptStatus, commit CommitState, businessSent, terminal, malformed bool) AttemptOutcome {
	return syntheticOutcome(CallerImages, reqID, sel, reqModel, op, timing, usage, result, status, commit, businessSent, terminal, malformed)
}

// isMultipartForm 判定是否为 multipart/form-data（images 双协议分支）。
func isMultipartForm(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "multipart/form-data"
}

// imagesMultipartModel 从 multipart body 提取 model 字段（form 原样透传，不做 JSON 重写）。
func imagesMultipartModel(body []byte, contentType string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			return ""
		}
		if part.FormName() == "model" {
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			return strings.TrimSpace(string(b))
		}
	}
}
