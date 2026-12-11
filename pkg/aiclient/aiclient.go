// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// Package aiclient 负责上游 HTTP 出栈：URL 派生、懒缓存、凭据头注入与客户端头
// 中转。所有协议面（流式/非流式/图片/search/ws）统一走网关自己构造的原始请求，
// 不再经由 openai-go / anthropic-sdk-go 客户端——SDK 只作为测试依赖，用于验证
// 真实客户端能正确消费本网关产出的字节。
package aiclient

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

// errNilEgressClient 出栈 client 缺失（跨包契约违例）。
//
// 每个出栈入口的末参 `hc *http.Client` 是**本次出口**（调度器快照上已解析好的
// `Selection.Egress.HTTP()`，直连也走同一条抽象）：本包不认识"代理"，只认识
// client。`hc == nil` 意味着调用方漏了接线——那是装配错误，必须变成可诊断的
// network 失败而不是 nil 指针 panic。
//
// 这条判断**不是**"要不要用代理"的分支：直连同样过这里（spec §4.4 的 G5
// 零判断指"不为代理与否分支"，与出口是否装配无关）。
var errNilEgressClient = errors.New("aiclient: nil egress client")

// Config 保留构造期参数（既有调用点仍按此形状传值），但**两个超时字段已不再被
// Factory 读取**：非流式改原始出栈后，deadline 由调用方 ctx 施加
// （internal/proxy/forward.go 的 rawJSON），流式 backstop 一直由调用方 ctx 传入。
// 保形不改签名是为了不在一次改动里动 30+ 处构造调用；清理时连同参数一起删。
// defaultAnthropicVersion anthropic-sdk-go v1.76.0 的 DefaultVersion：SDK 在
// 客户端未显式提供时写入 `Anthropic-Version: 2023-06-01`，原始出栈必须补回。
const defaultAnthropicVersion = "2023-06-01"

type Config struct {
	// Deprecated: 由调用方 ctx 控制（非流 deadline 在 proxy 层）。
	UpstreamTimeout time.Duration
	// Deprecated: 由调用方 ctx 控制（流式 backstop）。
	UpstreamStreamTimeout time.Duration
}

type Factory struct {
	hc  *http.Client
	cfg Config
	// 客户端与 URL 缓存：单原子快照 copy-modify-Store（同 scheduler 惯例），
	// 读路径零锁零共享计数——原全局互斥锁每请求一次，万级并发下
	// 单字缓存行弹跳。写路径（懒构建/失效）CAS 重试。
	cc atomic.Pointer[clientCache]
}

// clientCache 不可变快照。gen 为失效代号：构建者捕获 gen 后在锁外构建，CAS
// 存回时 gen 已变（InvalidateAll 发生）即弃件重建——等价于旧互斥锁的全序
// 语义。byT 的客户端把 base_url 烤进构造参数而键只有模板 ID，无 gen 校验会
// 产生"失效后陈旧客户端复活"；urls 是键的纯函数本无此害，统一用 gen 省一套
// 心智模型。
type clientCache struct {
	gen  int64
	urls map[urlKey]*url.URL
}

// urlKey 完整 URL 缓存键：模板 ID + base_url 快照 + 格式路径。
type urlKey struct {
	templateID int64
	baseURL    string
	path       string
}

// 流式原始请求的预解析完整 URL 懒缓存（GC 削减 rawPost 每请求免
// url.Parse+JoinPath）。键含 baseURL：绕过管理 API 的直接 DB
// 改 base_url 后，周期同步刷新 Selection.BaseURL 即命中新键收敛到新上游——
// 旧键残留由 InvalidateAll（管理 API 变更）整体清空。管理 API 变更链路
// （invalidate 成对失效）不受影响。
//
// **条目数有上限**（spec chat-to-gemini §5.6）：键里含 path，而 gemini 的 path
// 按**模型名**分桶（`v1beta/models/{model}:generateContent`），模型名是客户端
// 可控的（wildcard 模板）⇒ 「每格式至多一条」不再成立。上限在 `fullURLOf` 的
// CAS-COW 循环内按模板执行：该模板条目数达 `urlCacheMaxPerTemplate` 时重建
// （丢掉该模板的全部键）再插入，于是每条路径至多付一次全表筛选。并发未命中
// 允许 ≤在途数的短期溢出（不引独立计数器、不加锁）。

func NewFactory(hc *http.Client, cfg Config) *Factory {
	f := &Factory{hc: hc, cfg: cfg}
	f.cc.Store(&clientCache{
		gen:  0,
		urls: make(map[urlKey]*url.URL),
	})
	return f
}

// InvalidateAll 模板变更后丢弃所有客户端与 URL 缓存（base_url 变化生效）。
// gen 自增使在途构建者 CAS 失败弃件重建，等价旧互斥锁全序语义。
func (f *Factory) InvalidateAll() {
	for {
		cur := f.cc.Load()
		if f.cc.CompareAndSwap(cur, &clientCache{
			gen:  cur.gen + 1,
			urls: make(map[urlKey]*url.URL),
		}) {
			return
		}
	}
}

// RawPost 通用原始 POST：非流式与流式共用同一出栈（路径、鉴权头名由调用方
// 按格式显式选定；status 检查与 body 关闭由调用方负责）。
// hc 为本条出栈的出口 client（必填：直连 = 调度器池的 Direct()）。
//
// decorate 是模板 request_patch 的**唯一出站装饰缝**（spec custom-request-patch
// §7.1）：在网关自己的全部头之后调用（后写覆盖赢），签名只收 *http.Request、
// 不收 key——凭据展开由调用方闭包完成（{api_key} 永不经本包参数流转）。nil =
// 快路径（无配置零成本）。装饰后本函数强制剔除 Accept-Encoding：出站响应编码
// 不变量（保存期已 400，运行期兜底脏库值）。
func (f *Factory) RawPost(ctx context.Context, templateID int64, baseURL, path, authHeader, auth string, body []byte, in http.Header, hc *http.Client, decorate func(*http.Request)) (*http.Response, error) {
	return f.rawPost(hc, ctx, templateID, baseURL, path, authHeader, auth, body, in, decorate)
}

// --- 流式原始请求（SSE relay 用） ---
// SDK 的请求层在 internal/requestconfig（不可 import），故基于共享 http.Client
// 构造原始请求：注入鉴权头、使用 SDK 客户端同款连接池与超时。
// 返回完整 *http.Response，status 检查与 body 关闭由调用方负责。
// 签名收 (templateID, baseURL) 而非 *domain.Template（GC 削减 调用方免
// tplOf 每请求模板对象分配；URL 在 Factory.urls 懒缓存，键含 base_url 快照）。

func (f *Factory) ChatCompletionRaw(ctx context.Context, templateID int64, baseURL, path, key string, body []byte, in http.Header, hc *http.Client, decorate func(*http.Request)) (*http.Response, error) {
	return f.rawPost(hc, ctx, templateID, baseURL, path, "Authorization", "Bearer "+key, body, in, decorate)
}

func (f *Factory) ResponseRaw(ctx context.Context, templateID int64, baseURL, path, key string, body []byte, in http.Header, hc *http.Client, decorate func(*http.Request)) (*http.Response, error) {
	return f.rawPost(hc, ctx, templateID, baseURL, path, "Authorization", "Bearer "+key, body, in, decorate)
}

// SearchRaw codex search 端点直连透传（spec 2026-08-13：api_key/responses-
// special 静态路径——Bearer upstream key 直连上游，复用既有静态 key 通道零新
// 机制）。URL 派生 = base_url + 调用方给的完整尾段（内置端点传
// "/v1/alpha/search"，custom 路径原样透传，见 parseFullURL）。
func (f *Factory) SearchRaw(ctx context.Context, templateID int64, baseURL, path, key string, body []byte, in http.Header, hc *http.Client, decorate func(*http.Request)) (*http.Response, error) {
	return f.rawPost(hc, ctx, templateID, baseURL, path, "Authorization", "Bearer "+key, body, in, decorate)
}

func (f *Factory) AnthMessageRaw(ctx context.Context, templateID int64, baseURL, path, key string, body []byte, in http.Header, hc *http.Client, decorate func(*http.Request)) (*http.Response, error) {
	return f.rawPost(hc, ctx, templateID, baseURL, path, "x-api-key", key, body, in, decorate)
}

// --- openai images（直连面） ---
// images 端点直连透传（JSON + multipart 双协议）：multipart 的 Content-Type
// 含 boundary（图片文件原样透传），JSON 传空串由 rawPostCT 补
// application/json。无 SDK 参数路径——直连语义 = 原始请求原样转发（响应
// 零改写零损失；上游路径 /v1/images/generations|edits 由调用方传 path）。

func (f *Factory) ImagesRaw(ctx context.Context, templateID int64, baseURL, path, key, contentType string, body []byte, in http.Header, hc *http.Client, decorate func(*http.Request)) (*http.Response, error) {
	return f.rawPostCT(hc, ctx, templateID, baseURL, path, "Authorization", "Bearer "+key, contentType, body, in, decorate)
}

// fullURLOf 取模板的完整请求 URL（懒缓存：键 = 模板 ID + base_url 快照 + 格式
// 路径，首访解析后复用——同一快照收敛后复用缓存，快照变化（DB 直改 base_url
// 周期同步）即新键解析新地址，逐请求等价于旧实现的按快照解析）。失败
// （base 非法）返回错误。读路径零锁：命中直返；未命中锁外解析 + CAS-COW 回
// 写（urls 是键的纯函数，并发未命中重复解析最后写入者胜出，无害）。
func (f *Factory) fullURLOf(templateID int64, baseURL, path string) (*url.URL, error) {
	k := urlKey{templateID: templateID, baseURL: baseURL, path: path}
	for {
		cur := f.cc.Load()
		if u := cur.urls[k]; u != nil {
			return u, nil
		}
		u, err := parseFullURL(baseURL, path)
		if err != nil {
			return nil, err
		}
		if f.cc.CompareAndSwap(cur, &clientCache{gen: cur.gen, urls: cacheInsert(cur.urls, k, u)}) {
			return u, nil
		}
		// 并发插入/失效：重试，命中检查会吃掉他人已缓存的同键
	}
}

// urlCacheMaxPerTemplate 单个模板在 URL 缓存里的条目上限（spec chat-to-gemini
// §5.6）。gemini 的路径按模型分桶 ⇒ 条目数由客户端模型名决定，必须有界。
const urlCacheMaxPerTemplate = 256

// cacheInsert 复制 map 快照并写入一个条目；该模板的条目数已达上限时**先丢掉该
// 模板的全部键**再写入（重建，不是 LRU：只按模板维度收敛，语义可预测、无状态）。
//
// 为什么在 COW 里做而不是维护计数器：读路径必须零锁（热路径不变量），而计数器
// 需要原子读写两处——重建的触发条件是「插入后立即数一遍该模板的键」，O(n) 只在
// 未命中时付一次；n 有界（模板数 × 每模板上限），代价可忽略。
func cacheInsert(m map[urlKey]*url.URL, k urlKey, v *url.URL) map[urlKey]*url.URL {
	if countTemplateEntries(m, k.templateID) >= urlCacheMaxPerTemplate {
		out := make(map[urlKey]*url.URL, len(m))
		for kk, vv := range m {
			if kk.templateID == k.templateID {
				continue
			}
			out[kk] = vv
		}
		out[k] = v
		return out
	}
	return cloneAdd(m, k, v)
}

// countTemplateEntries 该模板在缓存里的当前条目数（未命中时才走，读路径不碰）。
func countTemplateEntries(m map[urlKey]*url.URL, templateID int64) int {
	if len(m) <= 0 {
		return 0
	}
	n := 0
	for k := range m {
		if k.templateID == templateID {
			n++
		}
	}
	return n
}

// cloneAdd 复制 map 快照并写入一个额外条目（URL 缓存 COW 回写；规模 = 模板×
// 格式，量级数十至百，未命中仅在预热期发生，O(n) 拷贝可忽略）。
func cloneAdd[K comparable, V any](m map[K]V, k K, v V) map[K]V {
	out := make(map[K]V, len(m)+1)
	for kk, vv := range m {
		out[kk] = vv
	}
	out[k] = v
	return out
}

// parseFullURL 由模板 base_url 与 path 派生完整 URL。path 是**完整尾段**，本层
// 原样拼接、不做任何协议补全：是否带 /v1 完全由调用方决定——内置默认端点由
// proxy 层拼好 "/v1/…"（v1 是协议细节，只在那处出现一次），custom 自定义路径
// 则原样透传（用户写 /x 就打 /x，写 /v1/x 就打 /v1/x，与自动补全无关）。
func parseFullURL(base, path string) (*url.URL, error) {
	// query 必须先切分：url.JoinPath 会把 "?" 百分号转义成 %3F（实测），
	// 直接塞进 JoinPath 会产出错误 URL。
	pathPart, query := path, ""
	if i := strings.IndexByte(path, '?'); i >= 0 {
		pathPart, query = path[:i], path[i+1:]
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	full := u.JoinPath(pathPart)
	// JoinPath 对空路径 base（裸根）产出无前导斜杠的 Path——RequestURI 直接拼进
	// 请求行会变非法请求行。旧实现经 NewRequestWithContext 重解析字符串天然补回
	// 前导斜杠；此处显式归一。
	if full.Path != "" && full.Path[0] != '/' {
		full.Path = "/" + full.Path
	}
	if query != "" {
		full.RawQuery = query
	}
	return full, nil
}

// rawPost 构造并发出原始 POST（GC 削减 URL 预解析缓存 + 手工构造
// *http.Request，免 NewRequestWithContext 的内部分配；GetBody 保留重定向
// 语义，WithContext 保留 ctx 取消语义）。authHeader 为承载凭据的请求头名
// （openai 系 Authorization、anthropic x-api-key），auth 为其值——鉴权头名
// 由调用方按端点显式选定（此前的 path=="v1/messages" 内部分派已上移）。
func (f *Factory) rawPost(hc *http.Client, ctx context.Context, templateID int64, baseURL, path, authHeader, auth string, body []byte, in http.Header, decorate func(*http.Request)) (*http.Response, error) {
	return f.rawPostCT(hc, ctx, templateID, baseURL, path, authHeader, auth, "", body, in, decorate)
}

// rawPostCT rawPost 的 Content-Type 定制变体（images multipart 需要
// 完整 multipart/form-data Content-Type——含 boundary；contentType 空 →
// application/json，与 rawPost 逐字节等价）。
// 零**映射**为契约：出栈头 = RelayHeaders(in) − relayDeny + 网关自身声明
// （Content-Type 按端点、账号鉴权头由 authHeader 指定）。网关不把客户端头
// 翻译成上游头，也不丢弃除 relayDeny 之外的客户端头；in 为 nil 时出栈只剩
// 网关声明（与 relay 前的现状逐字节等价）。清单与根规则见 relay.go（WS 静态
// 面直接调 RelayHeaders，共用同一份）。
// hc 为本条出栈的出口 client（唯一防御点：跨包契约违例 → errNilEgressClient；
// 直连也过这里，它与是否用代理无关）。Factory.hc 不再是出栈 client，只作为底座
// 喂 `egress.NewPool`（main 装配），本函数不再读它。
func (f *Factory) rawPostCT(hc *http.Client, ctx context.Context, templateID int64, baseURL, path, authHeader, auth, contentType string, body []byte, in http.Header, decorate func(*http.Request)) (*http.Response, error) {
	if hc == nil {
		return nil, errNilEgressClient
	}
	full, err := f.fullURLOf(templateID, baseURL, path)
	if err != nil {
		return nil, err
	}
	req := &http.Request{
		Method:        http.MethodPost,
		URL:           full,
		Header:        RelayHeaders(in),
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		GetBody:       func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil },
	}
	if contentType == "" {
		contentType = "application/json"
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set(authHeader, auth)
	// 协议默认头：SDK 时代由各 SDK 客户端补，改原始出栈后必须由网关补回，否则
	//   - 缺 Anthropic-Version：anthropic 上游直接 400（转换方向客户端从不带）；
	//   - 缺 Accept：部分上游据此选响应表示。
	// 在**出栈 map 上**就地补（RelayHeaders 已产新 map），不复制、不多分配。
	// 客户端带了就沿用（SDK 同款「默认先写、客户端头覆盖」语义）。authHeader ==
	// "x-api-key" 是本仓唯一的 anthropic 判定（端点鉴权头由调用方显式选定）。
	if _, ok := req.Header["Accept"]; !ok {
		req.Header.Set("Accept", "application/json")
	}
	if authHeader == "x-api-key" && req.Header.Get("Anthropic-Version") == "" {
		req.Header.Set("Anthropic-Version", defaultAnthropicVersion)
	}
	// ⚠ 顺序是契约（spec §7.1）：request_patch 装饰器在网关自己的头**之后**执行
	// （后写覆盖赢，可覆盖 Authorization/Content-Type/Accept/User-Agent/
	// Anthropic-Version/Host），是出栈前的最后一步头逻辑；nil = 快路径。
	if decorate != nil {
		decorate(req)
		// 出站响应编码不变量兜底（spec §2.4/§8）：保存期已 400，运行期任何人都
		// 不得让上游重新协商压缩（gzip 裸流会让计费/usage/转换拿到压缩字节）。
		// 放在装饰之后，任何装饰结果都会被这一行收口。
		req.Header.Del("Accept-Encoding")
	}
	req = req.WithContext(ctx)
	return hc.Do(req)
}
