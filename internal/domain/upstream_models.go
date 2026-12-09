// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package domain

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/is7qin/c3api/pkg/egressapi"
)

// 上游模型目录（模板模型字段的候选来源）的共享数据形状、硬上限与唯一文案词表。
//
// 只解析 OpenAI 形状 `{"data":[{"id":"…"}]}`。其它形状（Anthropic 的 /v1/models
// 需要 x-api-key + anthropic-version，仓库里没有该头名的单一来源）以固定分类显式
// 失败，不做形状嗅探——猜测形状会把「上游换了协议」变成静默的空目录。
//
// 本文件是**纯值 + 纯函数**：网络执行在 internal/probe，URL 组装与存储读取在
// internal/service。文案常量放在这里是因为 internal/probe 不写固定文案字面量
// （词表单一来源，与 ProbeError* 同一纪律）。
const (
	// UpstreamModelsPathTail 上游模型目录的端点尾段（**唯一声明**）：网关自身
	// 入站的 /v1/models 是另一面（internal/proxy），不复用其 DTO。
	//
	// 与 upstream_paths.go 的默认尾段同风格（不含 /v1 前缀的拼接语义见
	// ResolveUpstreamPath）；这里是完整尾段，因为模型目录没有逐格式车道。
	UpstreamModelsPathTail = "/v1/models"
	// UpstreamModelsMax 单次响应保留的模型数目上限：超出即截断并置 truncated
	// （上游目录可达成千上万条，管理面候选列表不需要全量）。
	UpstreamModelsMax = 2000
	// UpstreamModelsTimeout 一次模型目录拉取的总期限（常量，不开配置键）。
	// 只由 service 在入口创建；执行面不自行包一层。
	UpstreamModelsTimeout = 10 * time.Second
	// UpstreamModelsMaxKeyLen 现填 api_key 的 UTF-8 字节上限（已存账号的密钥
	// 不经过这条校验：它是存储事实，不是入参）。
	UpstreamModelsMaxKeyLen = 8192
	// UpstreamModelsMaxBaseURLLen 拼好的模型目录 URL 长度上限：base_url 来自
	// 管理面表单，超长串没有任何合法用途。
	UpstreamModelsMaxBaseURLLen = 2048
	// UpstreamModelsMaxConcurrency / UpstreamModelsMaxWaiters 模型目录拉取的
	// 进程内准入（service 拥有）：2 执行槽 + 8 等待位。它比探测闸更窄——拉取是
	// 人工触发的低频操作，且每次都要等一整个上游往返。
	UpstreamModelsMaxConcurrency = 2
	UpstreamModelsMaxWaiters     = 8
)

// 模型目录执行面的固定文案（唯一词表）：internal/probe 只引用这些常量，
// 不重复字面量；service 把它们拼进 502 的固定前缀。
const (
	// UpstreamModelsFetchFailed 任何上游侧失败的固定前缀。
	UpstreamModelsFetchFailed = "upstream models request failed"
	// UpstreamModelsReasonBodyTooLarge 响应体超过 ProbeMaxBodyBytes。
	UpstreamModelsReasonBodyTooLarge = "response body too large"
	// UpstreamModelsReasonNotJSON 响应体不是合法 JSON（先于形状判断，两类失败
	// 必须可区分：语法坏 vs 形状不对）。
	UpstreamModelsReasonNotJSON = "response is not valid JSON"
	// UpstreamModelsReasonNotModelList 语法合法但不是 OpenAI 模型目录形状。
	UpstreamModelsReasonNotModelList = "response is not a model list"
)

// UpstreamModels 是一次模型目录拉取的结论。Endpoint 是**实际请求的完整 URL**
// （由 service 拼好，回显给管理面便于确认打到哪个上游）。
type UpstreamModels struct {
	Models    []string
	Endpoint  string
	Truncated bool
}

// UpstreamModelsRequest 是执行面的输入：Endpoint 已是完整 URL，Egress 是账号
// 出口规格（零值 = 直连）。APIKey 只在出站 Authorization 头里出现——不进日志、
// 不进错误文本、不回显。
type UpstreamModelsRequest struct {
	Endpoint string
	APIKey   string
	Egress   egressapi.Spec
}

// UpstreamModelsStatusError 是执行面唯一的失败类型：Status 是上游状态码
// （0 = 没有拿到响应：传输失败/超时/响应体超限），Reason 只装**本地**原因
// （ReasonBodyTooLarge / ReasonNotJSON / ReasonNotModelList 之一，或空）。
//
// 为什么不是哨兵错误：失败面是 (status, reason) 的笛卡尔积，用哨兵表达会造出
// 一串近似重复的变量；service 只需要一个可 errors.As 的类型来拼 502 文案。
type UpstreamModelsStatusError struct {
	Status int
	Reason string
}

// Error 拼固定文案：前缀 + 可选原因 + 可选状态码。**不含响应体**——上游错误页
// 可能是 HTML/凭据提示，转发给管理面等于把上游自由文本带回控制台。
//
// 非 2xx 时 Reason 留空（只带 Status）：把 FetchFailed 再塞进 Reason 会拼出
// "upstream models request failed: upstream models request failed" 这种重复串。
func (e *UpstreamModelsStatusError) Error() string {
	var b strings.Builder
	b.WriteString(UpstreamModelsFetchFailed)
	if e == nil {
		return b.String()
	}
	if e.Reason != "" {
		b.WriteString(": ")
		b.WriteString(e.Reason)
	}
	if e.Status > 0 {
		b.WriteString(" (status ")
		b.WriteString(strconv.Itoa(e.Status))
		b.WriteString(")")
	}
	return b.String()
}

// ParseUpstreamModels 解析 OpenAI 形状的模型目录，返回去重升序的模型名与
// 「是否被 max 截断」。max <= 0 表示不截断。
//
// 错误面（全部 → 502 固定文案；执行面不再细分）：
//   - 顶层不是 JSON 对象（含数组/null/标量）；
//   - 没有 data 字段，或 data 不是数组；
//   - data 非空但一条都解析不出（全是空 id / 非对象元素）——「有响应但没模型」
//     与「上游不提供模型目录」是同一件事，不能伪装成成功的空列表；
//   - data 元素里的 id 不是字符串（数字/对象等）。
//
// 去重是**精确去重**（大小写敏感）：上游把 gpt-4o 与 GPT-4o 列成两条时，它们是
// 两个模型名，合并会让用户填的模型名在路由侧查不到。
func ParseUpstreamModels(body []byte, max int) ([]string, bool, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(body, &top); err != nil {
		return nil, false, errors.New(UpstreamModelsReasonNotModelList)
	}
	if top == nil {
		// 字面量 null：语法合法但不是对象（json.Unmarshal 对 null 不报错）。
		return nil, false, errors.New(UpstreamModelsReasonNotModelList)
	}
	rawData, ok := top["data"]
	if !ok {
		return nil, false, errors.New(UpstreamModelsReasonNotModelList)
	}
	// data 必须是**数组**：`null` 也走这条（encoding/json 把 null 解成 nil 指针，
	// 不报错——不判 nil 就会把「data 不是数组」当成空目录）。
	var itemsPtr *[]json.RawMessage
	if err := json.Unmarshal(rawData, &itemsPtr); err != nil || itemsPtr == nil {
		return nil, false, errors.New(UpstreamModelsReasonNotModelList)
	}
	items := *itemsPtr

	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(item, &row); err != nil {
			return nil, false, errors.New(UpstreamModelsReasonNotModelList)
		}
		rawID, ok := row["id"]
		if !ok {
			continue
		}
		var id string
		if err := json.Unmarshal(rawID, &id); err != nil {
			return nil, false, errors.New(UpstreamModelsReasonNotModelList)
		}
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(items) > 0 && len(out) == 0 {
		return nil, false, errors.New(UpstreamModelsReasonNotModelList)
	}
	sort.Strings(out)
	if max > 0 && len(out) > max {
		return out[:max], true, nil
	}
	return out, false, nil
}
