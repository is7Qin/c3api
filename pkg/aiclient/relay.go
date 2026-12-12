// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 本文件承载全仓唯一一份上游请求头剔除清单与透传规则（spec v7，含 §10 增补裁决）。
//
// 根规则：网关不做「客户端头 → 上游头」的翻译或映射；它只删除那些会因为自己的
// 存在而撒谎的头——连接级（描述这条入站连接，不是出站连接）、实体级（描述这个
// body，而 body 可能被我们改写）、寻址与凭据级（描述这个网关，不是这个账号）。
// 其余头对网关不透明，原样送达（default-allow，无白名单、无语义级判断）。
//
// 清单是数据不是重复字面量：raw / typed / WS 三个面都消费 relayDeny，任何扩容
// 都必须过同级评审，且不得被配置穿透。
package aiclient

import (
	"net/http"

	"github.com/is7qin/c3api/pkg/headervalid"
)

// relayDeny 是全仓唯一的剔除清单（33 键，7 类：连接级 13 + 实体级 4 + 寻址 1
// + 凭据/多租户 4 + 传输协商 1 + 入站足迹 9 + 网关自身写入 1）。
//
// 键必须是 http.CanonicalHeaderKey 的规范形：本表是普通 map 查表（不像
// Header.Get/Del 会规范化实参），含缩写的键写错大小写能编译、但静默永不命中。
// R1（relay_test.go）遍历断言每一项都是规范形，是这条的唯一机器防线。
//
// 有意不进本表（客户端值允许覆盖网关/SDK 默认）：Anthropic-Version、
// OpenAI-Beta、User-Agent、Originator 及一切自定义头。Accept-Encoding 必须进
// 表：透传后上游回 gzip 裸流，setModel/usage 抽取/model 重写会静默拿到压缩
// 字节 = 漏计费。
//
// ⚠ 两条不同的边界，别读成同一份清单（spec custom-request-patch §8）：
//   - **入站**客户端头的 Accept-Encoding 由本 deny 表剔除（上面这条）；
//   - **模板配置面**（custom 模板 request_patch）的出站 Accept-Encoding 由保存期
//     400（domain.ParseRequestPatch 规范形比较）+ 运行期兜底（proxy 装饰器跳过、
//     rawPostCT 装饰后 Del）保证。patch 是可信配置面、执行在 relayDeny **之后**，
//     它不受本表约束，但响应编码不变量独立成立——不变量本体是「上游响应必须是
//     明文」，不是「这份清单必须覆盖它」。
//
// 入站足迹类（spec §10，2026-09-16 增补）：这些头描述**入站**这条链——对端是谁、
// 原始 host/scheme 是什么、沿途经过哪些节点——而出站的对端是网关自己、URL 还被
// 重写。判据与 Host 同源，属结构判据而非语义级例外。关键事实：网关**不像正常
// 反向代理那样追加自己的观测**（nginx 写 $proxy_add_x_forwarded_for；RFC 9110
// §7.6.3 要求中间节点在 Via 里追加自身条目），所以透传出去的是一份「客户端完全
// 可控、却长得像代理生成」的足迹 ⇒ 上游若据此做地理/风控/审计，等于网关替客户端
// 洗了个身份。
//
// ⚠ 这一类**不是安全边界**：default-allow 仍在，客户端把同样的信息塞进 X-Client-Ip
// 或任意自定义头照样到达上游；本类只挡掉「最常见、且在上游眼里长得最像可信元数据」
// 的那批，文档与宣传不得写成「防 IP 泄漏」。另：网关自身审计不受影响 ——
// internal/proxy/clientip.go 的 clientIP() 读的是**入站** r.Header，而 RelayHeaders
// 产新 map、从不回写入站。
//
// 网关自身写入类（spec §11，2026-09-16 第二轮裁决）：`X-Request-Id` —— **网关自己写
// 过它**（`internal/server/middleware.go` 的最外层 accessLog：客户端带了就沿用原值，
// 没带就生成 uuid 再 Set），因此递上游要么把网关内部关联 id 泄漏给第三方，要么让
// 客户端往上游注入一个网关不校验的值。注意它与落库用的
// `internal/proxy/caller.go` `newReqID()` **不是同一个 id**（后者不写回 r.Header）。
//
// `Expect` 进连接级（spec §11）：它是**这条入站连接上的协商**（客户端在问「你会不会先
// 回 100」），对上游无语义价值；且实测在本仓 Transport（`pkg/httpx` 显式
// `ExpectContinueTimeout = 1s`）下，**不发 100 Continue 的上游会让每个带此头的请求
// 多付 ~1.001s**（合规上游带/不带均 ~1ms）⇒ 客户端可注入的延迟放大器。RFC 9110
// §7.6.1 的 hop-by-hop 名单未列它，归入本类用的是同一把尺子：描述这条入站连接。
var relayDeny = map[string]struct{}{
	// 连接级（RFC 9110 §7.6.1 hop-by-hop）
	"Connection":               {},
	"Upgrade":                  {},
	"Te":                       {},
	"Trailer":                  {},
	"Keep-Alive":               {},
	"Proxy-Connection":         {},
	"Proxy-Authorization":      {},
	"Proxy-Authenticate":       {},
	"Sec-Websocket-Key":        {},
	"Sec-Websocket-Version":    {},
	"Sec-Websocket-Protocol":   {},
	"Sec-Websocket-Extensions": {},
	// 连接级补充（spec §11）：Expect —— 入站连接上的 100-continue 协商；透传后本仓
	// Transport 会对不发 interim 的上游等满 ExpectContinueTimeout（1s，实测 +1.001s）。
	"Expect": {},
	// 实体级（body 可能被网关就地重写：setModel / 协议转换 / images 双协议）
	"Content-Length":    {},
	"Content-Type":      {},
	"Content-Encoding":  {},
	"Transfer-Encoding": {},
	// 寻址（上游是另一个 host；Host 实测被 Go 提升为 r.Host 不在 map 里，列出为文档性防御）
	"Host": {},
	// 凭据/多租户（网关 key 绝不达上游；Cookie = 跨租户态泄漏）
	//
	// 凭据组是「同一事实的四种写法」，漏一个就是漏一条真实泄漏路径：
	// `Authorization`（openai/anthropic 族）、`X-Api-Key`（anthropic 原生头）、
	// `X-Goog-Api-Key`（google 原生头）、`Cookie`（跨租户态）。
	// `X-Goog-Api-Key`（spec backlog-behavior-fixes F1）此前不在表里，靠
	// `internal/proxy` 的 `normalizeGeminiAuth` 无条件 Del 兜住 gemini 路由——
	// 而**非 gemini 路由**（如 `/v1/chat/completions`）根本不跑那个归一，客户端
	// 塞的 google 凭据头会原样递到任何上游。证伪「只在 gemini 面删一次就够」。
	"Authorization":  {},
	"X-Api-Key":      {},
	"X-Goog-Api-Key": {},
	"Cookie":         {},
	// 传输协商
	"Accept-Encoding": {},
	// 入站足迹（spec §10）：客户端 IP / 转发路径 —— 描述的是入站连接，别再说它「对网关不透明」。
	// ⚠ 后三个键的规范形与常见写法不同（不是 X-Real-IP / CF-Connecting-IP / True-Client-IP）：
	// 写常见写法能编译但永不命中；R1 的规范形遍历与 R7 的「清单不得收录常见写法」互为夹逼。
	"X-Forwarded-For":   {},
	"X-Real-Ip":         {},
	"Cf-Connecting-Ip":  {},
	"True-Client-Ip":    {},
	"Forwarded":         {},
	"X-Forwarded-Host":  {},
	"X-Forwarded-Proto": {},
	"X-Forwarded-Port":  {},
	"Via":               {},
	// 网关自身写入（spec §11）：X-Request-Id —— 最外层中间件写过它（客户端值或
	// 网关生成的 uuid），递上游 = 泄漏网关内部关联 id / 让客户端注入未校验值。
	"X-Request-Id": {},
}

// RelayHeaders 把入站客户端头收敛为出栈上游头：剔除 relayDeny 与脏值，其余
// 原样送达。返回值为每次新建的 map（nil 入参 → 非 nil 空 map，调用方可直接
// Set），键一律是 http.CanonicalHeaderKey 规范形。
//
// 调用方契约（不变量，改动前必读）：
//   - 干净分支 out[ck] = v 共享入站 slice、不深拷（这是「值拷贝 0」的前提）。
//     出栈侧只允许 Set/Del（走 textproto.MIMEHeader 的整槽替换语义），
//     禁止就地改 v 的元素，也禁止 Add：Add = append(dst, value) 而 dst 就是
//     入站那条 slice，cap>1 时会把值写进入站底层数组的下一个槽位（入站 len
//     不变⇒当下看不见，但数组已被污染）。多值上行只在 typed 面需要，那里用
//     SDK 的 WithHeaderAdd 作用于 SDK 自建 Header。
//   - 网关自身声明项（Content-Type、账号鉴权头）必须在 relay 之后写——后写覆盖赢。
//   - 输出键取规范形是硬要求：直接 map 赋值不经 Set，键名不会被顺手规范化，
//     手工构造的 "OpenAI-Beta" 这类字面键会既躲过 Del（只规范化实参）又与规范
//     形那份在同一请求线上写成两行。
func RelayHeaders(in http.Header) http.Header {
	out := make(http.Header, len(in))
	for k, v := range in {
		ck := http.CanonicalHeaderKey(k) // 每次迭代只算一次，匹配与输出键共用
		if _, drop := relayDeny[ck]; drop {
			continue
		}
		clean := true
		for _, s := range v {
			if !headervalid.ValidHeaderValue(s) {
				clean = false
				break
			}
		}
		if clean {
			out[ck] = v // 全净 ⇒ 直接共享入站 slice（见函数注释的调用方契约）
			continue
		}
		keep := v[:0:0] // 有脏值 ⇒ len 0 cap 0 的新 slice（绝不可写 v[:0]：会就地回写入站底层数组）
		for _, s := range v {
			if headervalid.ValidHeaderValue(s) {
				keep = append(keep, s)
			}
		}
		if len(keep) == 0 {
			continue // 整键值全脏 ⇒ 该键不出现
		}
		out[ck] = keep
	}
	return out
}

// 头值卫生判据不在本包：全仓单源是 pkg/headervalid.ValidHeaderValue（与保存期
// request_patch 校验共用同一份判据，spec request_patch §2.6）。含任一 <0x20 且
// 非 TAB 的字节、或 0x7f（DEL）即不合法（单个脏值会被整个请求 Do 掉，一个脏头
// 拖死一次调用）。入站 net/http 已自行判 400，RelayHeaders 这层是纵深防御。
