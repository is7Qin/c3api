// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 账号探测候选纯逻辑：与 domain.Template.FormatSupports/Serves 的资格口径一致。
import type { components } from './api/schema.d.ts'

export type ProbeTemplate = Pick<components['schemas']['Template'], 'SupportedFormats' | 'Models' | 'FormatModels' | 'ModelMapping'>
export type ProbeFormat = components['schemas']['AccountTestRequest']['format']
export type ProbeImageMode = NonNullable<components['schemas']['AccountTestRequest']['image_mode']>

// UI 目标 ≠ wire format：images 的两个 mode 在界面上是两个独立目标，但都必须
// 映射为 `{format:"openai-images", image_mode:"generations"|"edits"}`。
export type ProbeTarget =
  | 'openai-chat'
  | 'openai-responses'
  | 'openai-responses-ws'
  | 'anthropic'
  | 'openai-images.generations'
  | 'openai-images.edits'
  | 'openai-search'
  | 'gemini'

const PROBE_TARGETS = [
  { target: 'openai-chat', format: 'openai-chat' },
  { target: 'openai-responses', format: 'openai-responses' },
  { target: 'openai-responses-ws', format: 'openai-responses-ws' },
  { target: 'anthropic', format: 'anthropic' },
  { target: 'openai-images.generations', format: 'openai-images' },
  { target: 'openai-images.edits', format: 'openai-images' },
  { target: 'openai-search', format: 'openai-search' },
  // gemini 是**上游**格式（路径带 {model}/{action}，鉴权头 x-goog-api-key）；
  // 探测面与后端 service.probeFormats 同源（七值）。
  { target: 'gemini', format: 'gemini' },
] as const satisfies readonly { target: ProbeTarget; format: ProbeFormat }[]

export function probeTargetFormat(target: ProbeTarget): ProbeFormat {
  switch (target) {
    case 'openai-images.generations':
    case 'openai-images.edits':
      return 'openai-images'
    default:
      return target
  }
}

export function probeTargetImageMode(target: ProbeTarget): ProbeImageMode | undefined {
  switch (target) {
    case 'openai-images.generations':
      return 'generations'
    case 'openai-images.edits':
      return 'edits'
    default:
      return undefined
  }
}

// 与后端 domain.ProbeMaxInputLen / ProbeMaxImageSourceBytes 同值。前端只做
// 提示与提交前拦截；最终判定仍在 service（UTF-8 字节，不是 JS 字符数）。
export const PROBE_MAX_INPUT_BYTES = 8192
export const PROBE_MAX_IMAGE_URL_BYTES = 6 * 1024 * 1024

export function probeUTF8Bytes(value: string): number {
  return new TextEncoder().encode(value).length
}

export function probeInputByteLength(raw: string): number {
  return probeUTF8Bytes(raw.trim())
}

export function probeImageURLByteLength(raw: string): number {
  return probeUTF8Bytes(raw.trim())
}

// 缺省/显式空串都表示“不发送 input”，由后端按格式取默认提示词。非空值
// 先 trim（与 service 同口径）。
export function probeInputValue(raw: string): string | undefined {
  const value = raw.trim()
  return value === '' ? undefined : value
}

// 与 service.validProbeImageURL 的 wire 形态一致：http(s) 绝对 URL，或
// data:image/<mime>;base64,<data>。字节上限由 probeImageURLByteLength 单独判定。
export function probeImageURLShapeValid(raw: string): boolean {
  const value = raw.trim()
  if (value === '') return false
  const lower = value.toLowerCase()
  if (lower.startsWith('data:')) {
    if (!lower.startsWith('data:image/')) return false
    const comma = value.indexOf(',')
    if (comma < 0) return false
    const meta = value.slice(0, comma).slice('data:'.length).toLowerCase()
    if (/[\u0000-\u001f\u007f]/.test(meta)) return false
    return meta.endsWith(';base64') && meta.length - ';base64'.length > 'image/'.length
  }
  try {
    const url = new URL(value)
    // 与 service 同口径：拒绝 URL userinfo，避免 net/http 自动生成 Basic 头。
    return (url.protocol === 'http:' || url.protocol === 'https:') && url.host !== '' && url.username === '' && url.password === ''
  } catch {
    return false
  }
}

// 请求体只携带真正有值的可选字段：input 缺省/null 才是后端默认值；显式空串
// 会被 service 判 400。images 的目标必须落成 `{format, image_mode}`，edits 再
// 附加 image_url；generations 绝不发送 image_url。
export function buildProbeRequest(args: {
  target: ProbeTarget
  model: string
  input: string
  imageURL: string
}): components['schemas']['AccountTestRequest'] {
  const imageMode = probeTargetImageMode(args.target)
  const body: components['schemas']['AccountTestRequest'] = {
    model: args.model.trim(),
    format: probeTargetFormat(args.target),
  }
  const input = probeInputValue(args.input)
  if (input !== undefined) body.input = input
  if (imageMode !== undefined) {
    body.image_mode = imageMode
    if (imageMode === 'edits') {
      const imageURL = args.imageURL.trim()
      if (imageURL !== '') body.image_url = imageURL
    }
  }
  return body
}

export function probeTargets(template: ProbeTemplate | null | undefined): ProbeTarget[] {
  if (!template) return []
  return PROBE_TARGETS
    .filter(item => template.SupportedFormats.includes(item.format))
    .map(item => item.target)
}

// FormatSupports：格式不受支持时恒 false；格式模型表已配置（含空表）时仅表内模型合格。
export function formatSupports(template: ProbeTemplate, format: ProbeFormat, model: string): boolean {
  if (!template.SupportedFormats.includes(format)) return false
  const formatModels = template.FormatModels ?? {}
  if (Object.hasOwn(formatModels, format)) return formatModels[format].includes(model)
  return true
}

export function hasWildcardModelSpace(template: ProbeTemplate): boolean {
  // 与后端 domain.Template.HasModelSpace 完全一致：任一容器非空（含“只含空列表”
  // 的 FormatModels map）即已配置模型空间，不再是通配。
  return (template.Models?.length ?? 0) === 0
    && Object.keys(template.FormatModels ?? {}).length === 0
    && Object.keys(template.ModelMapping ?? {}).length === 0
}

export function probeModelsFor(template: ProbeTemplate, format: ProbeFormat): { models: string[]; wildcard: boolean } {
  const formatModels = template.FormatModels ?? {}
  let candidates: string[]
  if (Object.hasOwn(formatModels, format)) {
    candidates = [...formatModels[format]]
  } else {
    candidates = [
      ...(template.Models ?? []),
      ...Object.values(formatModels).flat(),
      ...Object.keys(template.ModelMapping ?? {}),
    ]
  }
  const models = [...new Set(candidates.filter(model => formatSupports(template, format, model)))].sort()
  return { models, wildcard: hasWildcardModelSpace(template) }
}

// 通配模板允许自由输入；受控 Combobox 的 value 必须跟随输入本身（而不是
// “输入是否在候选内”）。否则关闭弹层/清除受控值时 null 会把已输入的模型抹掉，
// 结果面板也随之失效。空串仍映射为 null（未选择）。
export function probeComboboxValue(model: string): string | null {
  return model || null
}

// —— 判定面（正文）的展示判据 ——
//
// 正文的唯一来源是 `AccountTestResult.output_preview`（= `domain.ProbeResult.OutputPreview`：
// 已脱敏、≤64 KiB），**就是**规则 `expect_regex` 唯一匹配的那份字节。`ProbeRuleRunResult.test`
// 复用同一个 schema，故两个面板共用这一份判据。
//
// 铁律：**不得**回退到 `response.body`。原始响应是另一份字节（可能被压缩、可能是二进制、
// 可能远大于 64 KiB、未脱敏），拿它当正文展示等于让操作者用错误的字节解释判定结论。
// `preview_truncated` 也只说正文被 64 KiB 上限截断，与 `response.truncated`（body 上限位，
// 文本 2 MiB / 图片 8 MiB）是**两个不同的位**，不得互相推导。
export type ProbeEchoPreview = {
  // text 正文全文（≤64 KiB），不做裁剪：判定用的就是这份字节。
  text: string
  // empty 本次没有可读文本投影：失败面（传输失败/超限/openai-images）恒为空。
  empty: boolean
  // truncated 正文被 64 KiB 上限截断 —— 那次 `answer` 判定因此是 unknown，不是 false。
  truncated: boolean
}

/** 只从 `output_preview`/`preview_truncated` 派生；缺失回执按「空正文」处理。 */
export function probeEchoPreview(
  result: Pick<components['schemas']['AccountTestResult'], 'output_preview' | 'preview_truncated'> | null | undefined,
): ProbeEchoPreview {
  const text = result?.output_preview ?? ''
  return { text, empty: text === '', truncated: result?.preview_truncated === true }
}

// —— 原文承载的解码 ——
// `decodedRawBody`/`decodeBase64Bytes`/`RawBodySource` 由账号测试弹窗与规则测试面板
// **共用**；其后的 `probeBodyPreview` 只服务规则测试面板（弹窗展示完整原文，不截前缀）。

// 契约里 body 的两种承载：utf8=原文文本，base64=上游字节的 base64。
// 只取解码需要的三个字段，两个消费者（AccountTestResult.response 与
// ProbeRuleRunResult.test.response）同结构，故按结构而非具体类型收口。
export type RawBodySource = Pick<components['schemas']['AccountTestResponse'], 'encoding' | 'body' | 'content_type'>

// RawBodyView 是把承载解成「可展示字节」的结果：bytes 是解码后的原始字节，
// text 是按 UTF-8 解出的文本（解码失败时为空串），mime 取自 content_type
// （缺省按 text/plain 处理）。
export type RawBodyView = { bytes: Uint8Array<ArrayBuffer>; text: string; mime: string }

// decodeBase64Bytes 解 base64（atob 可容忍空白与 URL-safe 变体差异）。
export function decodeBase64Bytes(value: string): Uint8Array<ArrayBuffer> {
  if (value === '') return new Uint8Array(0)
  const normalized = value.replace(/-/g, '+').replace(/_/g, '/')
  const binary = atob(normalized)
  const out = new Uint8Array(binary.length)
  for (let i = 0; i < binary.length; i += 1) out[i] = binary.charCodeAt(i)
  return out
}

// decodedRawBody 把契约的 response 还原成原始字节。
// encoding=utf8 时 body 已是文本（TextEncoder 取回字节等价于原文）；
// encoding=base64 时先解码（服务端编码的是上游字节，解码后必须逐字节还原）。
// text 只在字节是合法 UTF-8 时有值：二进制原文按文本渲染就是一屏乱码。
export function decodedRawBody(response: RawBodySource): RawBodyView {
  const mime = response.content_type ?? 'text/plain'
  const bytes = response.encoding === 'base64'
    ? decodeBase64Bytes(response.body)
    : new TextEncoder().encode(response.body)
  let text = ''
  try {
    text = new TextDecoder('utf-8', { fatal: true }).decode(bytes)
  } catch {
    text = ''
  }
  return { bytes, text, mime }
}

// 规则测试面板只展示原文的**前 800 字符**：原文可能是 2 MiB（图片族 8 MiB），
// 整个塞进 DOM 会让页面卡死，而排障需要的只是开头那段。
export const PROBE_BODY_PREVIEW_CHARS = 800

export type ProbeBodyPreview = {
  // text 展示用文本：可解码时是解码后的前缀，二进制时退回服务端承载的 base64 前缀。
  text: string
  // binary 原始字节解不成 UTF-8（二进制原文）——调用方必须显式标注「Base64（二进制）」。
  binary: boolean
  // truncated 展示文本比上限长（DOM 里只有前缀）。
  truncated: boolean
}

// clipText 截到 limit 个 UTF-16 码元；切点落在代理对中间时丢掉孤立的半个字符
// （否则 DOM 渲染成 U+FFFD）。
function clipText(value: string, limit: number): string {
  if (value.length <= limit) return value
  const clipped = value.slice(0, limit)
  return /[\uD800-\uDBFF]$/.test(clipped) ? clipped.slice(0, -1) : clipped
}

// probeBodyPreview 是规则测试面板的展示判据（纯函数）：解码 → 判断是否二进制
// → 截前 limit 个字符。
// 不可解码时**不做伪文本化**：退回 base64 承载串（无损、可逐字核对），并由
// binary 位让面板标注「Base64（二进制）」，否则操作者会把承载串当成上游原文。
export function probeBodyPreview(
  response: RawBodySource | null | undefined,
  limit = PROBE_BODY_PREVIEW_CHARS,
): ProbeBodyPreview {
  if (!response) return { text: '', binary: false, truncated: false }
  // encoding=utf8 时 body **本来就是文本**：直接取前缀，不做
  // `TextEncoder().encode` → `TextDecoder` 的往返（2 MiB 原文每次约 1.9 ms 与
  // ~4 MiB 临时分配，而这里只展示前 800 字符）。语义不变——服务端只在字节严格是
  // 合法 UTF-8 时才标 utf8，因此这条承载不可能落进下面的 binary 分支。
  if (response.encoding !== 'base64') {
    if (response.body === '') return { text: '', binary: false, truncated: false }
    return {
      text: clipText(response.body, limit),
      binary: false,
      truncated: response.body.length > limit,
    }
  }
  const view = decodedRawBody(response)
  // 空响应体：既不是可读文本也不是二进制，由面板走「空响应体」文案。
  if (view.bytes.length === 0) return { text: '', binary: false, truncated: false }
  const binary = view.text === ''
  const full = binary ? response.body : view.text
  return { text: clipText(full, limit), binary, truncated: full.length > limit }
}
