// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package httpface

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/is7qin/c3api/internal/domain"
)

// Decode 管理面/用户面共享的严格 JSON 解码：未知字段 → 错误（拼错字段名从
// 200 静默不生效变 400 显式）；二次 Decode 拒尾随数据（io.EOF 才算完）。
// 请求体上限 1 MiB；需要更大上限的端点（探测 8 MiB）走 DecodeLimit。
//
// 实现从 handler/user 两份逐字节相同的本地副本下沉到本包（两面包共享的请求
// 参数边界，与 ClampLimit 同款先例）——不再两处各留一份。
func Decode(r *http.Request, v any) error {
	return DecodeLimit(r, v, 1<<20)
}

// DecodeLimit 是 Decode 的可配置上限版本：语义逐字节一致
// （DisallowUnknownFields + trailing-data 检查），仅请求体上限由调用方给定
// （如探测端点 domain.ProbeMaxRequestBytes=8 MiB）。上限是**字节**；超过时
// json.Decoder 返回 http.MaxBytesError。
func DecodeLimit(r *http.Request, v any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing data after JSON body")
		}
		return err
	}
	return nil
}

// HasJSONKey 报告原始 JSON **对象顶层**是否出现该键（**含显式 null**）。
// 与「解码到 &T」的区别：普通指针字段把「键缺席」与「键为 null」都归零值，而
// 部分契约要求「出现即拒」（如供应商面导入体出现 supplier_user_id ⇒ 400，
// 见 spec 2026-10-09 §2.5）——那种判据只能看原始键存在性。
//
// body 为已读入内存的原始请求体。整体 `null` ⇒ 无错误、键不出现（false）；顶层
// 数组/标量或非法 JSON ⇒ 解析错误（本函数不做结构校验，Decode 到结构体的路径自会
// 拒绝——但"不是对象"必须先报出来，否则会被误读成"键缺席"）。
func HasJSONKey(body []byte, key string) (bool, error) {
	raw, err := rawJSONObject(body)
	if err != nil {
		return false, err
	}
	_, ok := raw[key]
	return ok, nil
}

// HasNonNullJSONKey 报告原始 JSON **对象顶层**是否出现该键，且其值**不是显式 null**。
//
// 与 HasJSONKey 的唯一差别：`{"k":null}` 在这里是 false。这是「required 标量必须有
// 真值」的判据——`json.Unmarshal(null, &bool)` 与 `json.Unmarshal(null, &number)` 都是
// 静默 no-op（置零值），键缺席与显式 null 解码到结构体后**无法区分**，只有看原始键值
// 才拒得掉。写面契约里 `null` 不是"给零值"的意思，是"没给"；`false`/`0` 才是零值。
//
// 边界与 HasJSONKey 一致：**整体 `null`** ⇒ 无错误、键不出现 ⇒ false（对"必填标量"
// 而言与键缺席同罪）；顶层数组/标量或非法 JSON ⇒ 解析错误（调用方回 400 invalid
// json，而不是 400 xxx is required）。重复键按 encoding/json 的「后者胜」语义
// （与 Decode 一致）。
func HasNonNullJSONKey(body []byte, key string) (bool, error) {
	raw, err := rawJSONObject(body)
	if err != nil {
		return false, err
	}
	v, ok := raw[key]
	if !ok {
		return false, nil
	}
	return !isJSONNull(v), nil
}

// rawJSONObject 把原始 JSON 对象解析成「键 → 原始值」；两个键存在性判据
// （HasJSONKey / HasNonNullJSONKey）共用这一份解析。顶层是 `null` ⇒ nil map 且
// 无错误（键自然不出现）；数组/标量 ⇒ 解析错误。
func rawJSONObject(body []byte) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// isJSONNull 判原始 JSON 值是否为显式 null（与 encoding/json 的 null 身份同义；
// 容忍值前后的空白）。
func isJSONNull(v json.RawMessage) bool {
	return string(bytes.TrimSpace(v)) == "null"
}

// DecodeRaw 读入原始请求体（有界）并恢复 r.Body，供需要「键存在性」判据的
// 端点先看原始 JSON、再走 Decode 的严格结构校验。
func DecodeRaw(r *http.Request) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

// DecodeRequiredScalar 严格解码 body，并强制给定的**标量**键在原始 JSON 对象顶层
// **出现且值不是显式 `null`**；不满足 ⇒ 400 `<key> is required` 且 ok=false。
//
// 为什么需要它：schema 的 `required` **不是运行时校验**（`Decode` 只拒未知键），而
// bool/number 的「键缺席」「显式 `null`」与「显式零值」解码到结构体后**无法区分**
// （`json.Unmarshal(null, &bool/number)` 是静默 no-op）⇒ 用零值兜底会静默改语义：
//   - `{"enabled":null}` / `{}` 建成**下架**套餐（用户面目录里看不见）；
//   - `{"granted_amount_usd":null}` 把本期授信**清零**（却回 200）；
//   - `{"enabled":null}` / `{}` 把**已开**的自动续费静默关掉（写一条 `auto_renew_off`）。
//
// 显式 `false`/`0` 仍然合法——那是真实意图（"先建后上架"/"这一期不给授信"/"不再续订"）；
// 显式 `null` 与键缺席**同罪**（写面契约里 `null` 不是"给零值"的意思，是"没给"），故
// 两者共用一条 400 文案。整体 body 为 `null`（顶层不是对象）同样落到这里——键当然不
// 存在 ⇒ 400，不会退化成"全零值入参"。
//
// 判据只能看原始键值（`HasNonNullJSONKey`），故先 `DecodeRaw` 再看键，最后才走严格
// 结构校验（`Decode` 读 `DecodeRaw` 已恢复的 body，不二次读网络流）。调用方：管理面
// `PostSubscriptionPlans`/`PutSubscriptionPlan`（`enabled`）、`PatchSubscriptionCycle`
// （`granted_amount_usd`）、用户面 `PostUserSubscriptionAutoRenew`（`enabled`）。
func DecodeRequiredScalar[T any](w http.ResponseWriter, r *http.Request, keys ...string) (T, bool) {
	var in T
	body, err := DecodeRaw(r)
	if err != nil {
		WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return in, false
	}
	for _, key := range keys {
		// 键缺席与显式 `null` 同一文案：对"必填标量"而言两者都是"没给"，
		// 分文案只会让调用方以为 `null` 有独立语义。
		ok, err := HasNonNullJSONKey(body, key)
		if err != nil {
			WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
			return in, false
		}
		if !ok {
			WriteErr(w, http.StatusBadRequest, key+" is required")
			return in, false
		}
	}
	if err := Decode(r, &in); err != nil {
		WriteErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return in, false
	}
	return in, true
}

// Deref 返回指针指向的值；nil 时返回零值。
func Deref[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// LogLimit 明细（usage_logs/err_logs）分页 limit 归一：≤0 → 缺省 20；>200 →
// 上限 200（走 ClampLimit——分页上限钳制唯一来源）。四处明细 handler 共用。
func LogLimit(limit int) int {
	if limit <= 0 {
		limit = 20
	}
	return ClampLimit(limit)
}

// ClipLogPage 明细 keyset 分页的 limit+1 探测（repo 多取 1 行）：len(page) >
// limit 时截到 limit，next_cursor = 本页最后一条 id；否则 next = nil（无下一页）。
// id 取行主键指针（调用方注入——usage/errlog 四 handler 的行类型不同；契约面
// ID 为 *int64）。
func ClipLogPage[T any](page []T, limit int, id func(T) *int64) ([]T, *int64) {
	if len(page) > limit {
		return page[:limit], id(page[limit-1])
	}
	return page, nil
}

// FormatMinor 最小单位（渠道币种分 / 余额单位）→ 两位小数定点串（`%d.%02d`）。
//
// 支付网关契约面（spec 支付网关 §7-1）**禁止**让钱经过 float：服务端全程整数
// 换算，只在响应边界格式化。管理面与用户面同款输出，故下沉到本包而不是各面
// 各留一份（三份实现必然分叉出 "1.5" vs "1.50" 这类差异）。
func FormatMinor(minor int64) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	return fmt.Sprintf("%s%d.%02d", sign, minor/100, minor%100)
}

// FormatRateMicro 汇率 ×1e6 → 六位小数定点串（`%d.%06d`，如 7200000 → "7.200000"）。
// 与 FormatMinor 同一条纪律：不经 float，不用 strconv.FormatFloat。
func FormatRateMicro(micro int64) string {
	sign := ""
	if micro < 0 {
		sign, micro = "-", -micro
	}
	return fmt.Sprintf("%s%d.%06d", sign, micro/1_000_000, micro%1_000_000)
}

// FormatUSDFromMilli 余额单位 → USD 定点串。1 USD = domain.MoneyUnitsPerUSD
// （1e9）单位 = 100 分，故先整除 `domain.MoneyUnitsPerCent`（1e7 单位/分）折成
// "分"再共用 FormatMinor（支付订单的 credit_milli 恒是 usd_cents×1e7，整除无损；
// 全程整数，绝不经 float）。
//
// **除数必须是常量而不是 1000**：单位从 1e-5 USD 抬到 1e-9 后，1 分 = 1e7 单位，
// 写死 1000 会让每个订单的 `amount_usd` 变成真值的 10000 倍（$1 单显示 "10000.00"）。
func FormatUSDFromMilli(creditMilli int64) string {
	return FormatMinor(creditMilli / domain.MoneyUnitsPerCent)
}
