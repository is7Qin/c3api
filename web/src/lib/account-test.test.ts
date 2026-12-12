// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import {
  buildProbeRequest,
  decodeBase64Bytes,
  decodedRawBody,
  formatSupports,
  PROBE_BODY_PREVIEW_CHARS,
  PROBE_MAX_IMAGE_URL_BYTES,
  PROBE_MAX_INPUT_BYTES,
  probeBodyPreview,
  probeComboboxValue,
  probeEchoPreview,
  probeImageURLShapeValid,
  probeInputByteLength,
  probeModelsFor,
  probeTargetFormat,
  probeTargetImageMode,
  probeTargets,
} from './account-test.ts'
import type { ProbeTemplate } from './account-test.ts'

const template = (overrides: Partial<ProbeTemplate> = {}): ProbeTemplate => ({
  SupportedFormats: ['openai-chat'],
  Models: [],
  FormatModels: {},
  ModelMapping: {},
  ...overrides,
})

const mapping = { alias: { mapped_model: 'upstream-alias', mode: 'explicit' as const } }

describe('probeTargets', () => {
  it('8 个 UI 目标按模板 wire format 过滤；images 两 mode 各一条', () => {
    const tpl = template({ SupportedFormats: ['openai-images', 'anthropic', 'openai-chat', 'openai-search'] })
    assert.deepEqual(probeTargets(tpl), [
      'openai-chat',
      'anthropic',
      'openai-images.generations',
      'openai-images.edits',
      'openai-search',
    ])
    assert.deepEqual(probeTargets(template({ SupportedFormats: ['openai-images'] })), [
      'openai-images.generations',
      'openai-images.edits',
    ])
    assert.deepEqual(probeTargets(template({ SupportedFormats: ['openai-search'] })), ['openai-search'])
    // gemini 是上游格式（api_key/custom 才有）：目标与 wire format 同名。
    assert.deepEqual(probeTargets(template({ SupportedFormats: ['gemini'] })), ['gemini'])
    // BPS 模板只有 Responses 两种格式：测试入口恢复后目标就这两个。
    assert.deepEqual(probeTargets(template({ SupportedFormats: ['openai-responses', 'openai-responses-ws'] })), [
      'openai-responses',
      'openai-responses-ws',
    ])
  })

  it('UI 目标映射到 wire format + image_mode', () => {
    assert.equal(probeTargetFormat('openai-images.generations'), 'openai-images')
    assert.equal(probeTargetFormat('openai-images.edits'), 'openai-images')
    assert.equal(probeTargetFormat('openai-search'), 'openai-search')
    assert.equal(probeTargetFormat('gemini'), 'gemini')
    assert.equal(probeTargetImageMode('openai-images.generations'), 'generations')
    assert.equal(probeTargetImageMode('openai-images.edits'), 'edits')
    assert.equal(probeTargetImageMode('openai-search'), undefined)
    assert.equal(probeTargetImageMode('openai-chat'), undefined)
  })
})

describe('probeInputByteLength / probeImageURLShapeValid', () => {
  it('input 字节数按 trim 后的 UTF-8 计算，与 service 同口径', () => {
    assert.equal(probeInputByteLength('  你好  '), 6)
    assert.equal(probeInputByteLength('   '), 0)
    assert.ok(PROBE_MAX_INPUT_BYTES === 8192)
  })

  it('接受 http(s) 与 data:image/...;base64，拒绝其他 scheme/空 data', () => {
    assert.equal(probeImageURLShapeValid('https://example.com/a.png'), true)
    assert.equal(probeImageURLShapeValid('HTTP://example.com/a.png'), true)
    assert.equal(probeImageURLShapeValid('data:image/png;base64,AAAA'), true)
    assert.equal(probeImageURLShapeValid('DATA:IMAGE/PNG;BASE64,AAAA'), true)
    assert.equal(probeImageURLShapeValid('data:image/png,AAAA'), false)
    assert.equal(probeImageURLShapeValid('data:text/plain;base64,AAAA'), false)
    assert.equal(probeImageURLShapeValid('data:image/;base64,AAAA'), false)
    assert.equal(probeImageURLShapeValid('data:image/png\r\nX-Injected: 1;base64,AAAA'), false)
    assert.equal(probeImageURLShapeValid('https://user:pass@example.com/a.png'), false)
    assert.equal(probeImageURLShapeValid('ftp://example.com/a.png'), false)
    assert.equal(probeImageURLShapeValid('/relative.png'), false)
    assert.equal(probeImageURLShapeValid(''), false)
    assert.ok(PROBE_MAX_IMAGE_URL_BYTES === 6 * 1024 * 1024)
  })
})

describe('buildProbeRequest', () => {
  const base = { target: 'openai-chat' as const, model: '  m1  ', input: '', imageURL: '' }

  it('空白 input 不发送，非空先 trim', () => {
    assert.deepEqual(buildProbeRequest(base), { model: 'm1', format: 'openai-chat' })
    assert.deepEqual(buildProbeRequest({ ...base, input: '  你好  ' }), {
      model: 'm1',
      format: 'openai-chat',
      input: '你好',
    })
  })

  it('非图片目标忽略 imageURL；generations 发送 image_mode 但不发送 image_url', () => {
    assert.deepEqual(buildProbeRequest({ ...base, imageURL: 'https://example.com/a.png' }), {
      model: 'm1',
      format: 'openai-chat',
    })
    assert.deepEqual(buildProbeRequest({
      ...base,
      target: 'openai-images.generations',
      imageURL: 'https://example.com/a.png',
    }), {
      model: 'm1',
      format: 'openai-images',
      image_mode: 'generations',
    })
  })

  it('images edits 携带 trim 后的 image_url 与 image_mode', () => {
    assert.deepEqual(buildProbeRequest({
      ...base,
      target: 'openai-images.edits',
      imageURL: '  data:image/png;base64,AAAA  ',
    }), {
      model: 'm1',
      format: 'openai-images',
      image_mode: 'edits',
      image_url: 'data:image/png;base64,AAAA',
    })
  })

  it('search 目标只映射 format', () => {
    assert.deepEqual(buildProbeRequest({ ...base, target: 'openai-search', input: 'news', imageURL: 'data:image/png;base64,AAAA' }), {
      model: 'm1',
      format: 'openai-search',
      input: 'news',
    })
  })
})

describe('probeModelsFor', () => {
  it('Models 为空时仍从 format_models 产生候选', () => {
    const tpl = template({
      SupportedFormats: ['openai-responses'],
      Models: [],
      FormatModels: { 'openai-responses': ['gpt-5.2', 'gpt-5.1'] },
    })
    assert.deepEqual(probeModelsFor(tpl, 'openai-responses'), { models: ['gpt-5.1', 'gpt-5.2'], wildcard: false })
  })

  it('mapping-only 模板把映射别名纳入候选', () => {
    const tpl = template({ ModelMapping: mapping })
    assert.deepEqual(probeModelsFor(tpl, 'openai-chat'), { models: ['alias'], wildcard: false })
  })

  it('格式模型表已配置时排除该格式禁止的 Models 与映射模型', () => {
    const tpl = template({
      SupportedFormats: ['openai-chat', 'anthropic'],
      Models: ['shared', 'chat-only'],
      FormatModels: { 'openai-chat': ['chat-only'], anthropic: ['shared', 'alias'] },
      ModelMapping: mapping,
    })
    assert.deepEqual(probeModelsFor(tpl, 'openai-chat').models, ['chat-only'])
    assert.deepEqual(probeModelsFor(tpl, 'anthropic').models, ['alias', 'shared'])
    assert.equal(formatSupports(tpl, 'openai-chat', 'shared'), false)
    assert.equal(formatSupports(tpl, 'openai-chat', 'alias'), false)
  })

  it('未配置格式模型表时合并完整模型空间并去重排序', () => {
    const tpl = template({
      Models: ['shared', 'z-model'],
      FormatModels: { anthropic: ['a-model', 'shared'] },
      ModelMapping: mapping,
    })
    assert.deepEqual(probeModelsFor(tpl, 'openai-chat').models, ['a-model', 'alias', 'shared', 'z-model'])
    assert.deepEqual(probeModelsFor(tpl, 'openai-responses').models, [])
  })

  it('Models、FormatModels map 与映射全空时才是通配模型空间；只含空列表的 map 不是', () => {
    const wildcard = template({ Models: [], FormatModels: {}, ModelMapping: {} })
    assert.deepEqual(probeModelsFor(wildcard, 'openai-chat'), { models: [], wildcard: true })
    // 后端 HasModelSpace 以 map 键存在与否为准：{format: []} 已配置，不是通配。
    const emptyLists = template({ FormatModels: { 'openai-chat': [], anthropic: [] } })
    assert.deepEqual(probeModelsFor(emptyLists, 'openai-chat'), { models: [], wildcard: false })
    assert.equal(probeModelsFor(template({ Models: ['one'] }), 'openai-chat').wildcard, false)
    assert.equal(probeModelsFor(template({ FormatModels: { anthropic: ['one'] } }), 'openai-chat').wildcard, false)
    assert.equal(probeModelsFor(template({ ModelMapping: mapping }), 'openai-chat').wildcard, false)
  })
})

describe('probeComboboxValue', () => {
  it('通配模板的自由输入不在候选中时仍作为受控值保留', () => {
    const wildcard = template({ Models: [], FormatModels: {}, ModelMapping: {} })
    const candidates = probeModelsFor(wildcard, 'openai-chat')
    assert.equal(candidates.wildcard, true)
    assert.deepEqual(candidates.models, [])
    // 旧实现把“不在候选内”映射成 null：关闭/清空 Combobox 会连输入一起清掉。
    assert.equal(candidates.models.includes('free-model') ? 'free-model' : null, null)
    assert.equal(probeComboboxValue('free-model'), 'free-model')
    assert.equal(probeComboboxValue(''), null)
  })

  it('候选内选择与显式清空语义不变', () => {
    assert.equal(probeComboboxValue('chat-only'), 'chat-only')
    assert.equal(probeComboboxValue('   '), '   ')
    assert.equal(probeComboboxValue(''), null)
  })
})

describe('decodeBase64Bytes', () => {
  it('解标准 base64、URL-safe 变体与空白', () => {
    assert.deepEqual([...decodeBase64Bytes('aGVsbG8=')], [...new TextEncoder().encode('hello')])
    // URL-safe：'-'/'_' 与 '+'/'/' 等价（服务端两种编码都可能出现）。
    assert.deepEqual([...decodeBase64Bytes('-_8=')], [0xfb, 0xff])
    assert.deepEqual([...decodeBase64Bytes('aGVs\nbG8=')], [...new TextEncoder().encode('hello')])
  })

  it('空串直接返回空字节，不走 atob', () => {
    assert.deepEqual([...decodeBase64Bytes('')], [])
  })
})

describe('decodedRawBody', () => {
  it('utf8 承载：text 即原文，bytes 是它的 UTF-8 编码，mime 缺省 text/plain', () => {
    const view = decodedRawBody({ encoding: 'utf8', body: 'hello 世界', content_type: null })
    assert.equal(view.text, 'hello 世界')
    assert.deepEqual([...view.bytes], [...new TextEncoder().encode('hello 世界')])
    assert.equal(view.mime, 'text/plain')
  })

  it('base64 承载且无 Content-Type 的 SSE 解码后是可读文本（本单生产回执的口径）', () => {
    const sse = 'event: error\ndata: {"type":"error"}\n\n'
    const view = decodedRawBody({ encoding: 'base64', body: btoa(sse), content_type: null })
    assert.equal(view.text, sse)
    assert.equal(view.mime, 'text/plain')
  })

  it('二进制原文（非法 UTF-8）：text 为空串，bytes 逐字节还原，mime 取 content_type', () => {
    const raw = Uint8Array.from([0xff, 0xfe, 0x89])
    const view = decodedRawBody({
      encoding: 'base64',
      body: btoa(String.fromCharCode(...raw)),
      content_type: 'image/png',
    })
    assert.equal(view.text, '')
    assert.deepEqual([...view.bytes], [...raw])
    assert.equal(view.mime, 'image/png')
  })
})

describe('probeEchoPreview', () => {
  // 回执基线：正文与原始响应是**两份不同的字节**，测试里逐字写死——谁被读走一目了然。
  const RECEIPT = {
    output_preview: '**The minimum is 21 candies**',
    preview_truncated: false,
    response: {
      encoding: 'utf8' as const,
      body: 'RAW UPSTREAM BYTES (never the body text)',
      content_type: 'application/json',
    },
  }

  it('正文非空：text 逐字等于 output_preview，empty/truncated 皆为假', () => {
    assert.deepEqual(probeEchoPreview(RECEIPT), {
      text: '**The minimum is 21 candies**',
      empty: false,
      truncated: false,
    })
  })

  it('空串 = 本次没有可读文本投影（失败面/图片车道/空正文）', () => {
    assert.deepEqual(
      probeEchoPreview({ output_preview: '', preview_truncated: false }),
      { text: '', empty: true, truncated: false },
    )
    // 缺失回执（skipped 真、未探）同样按空正文处理，不炸。
    assert.deepEqual(probeEchoPreview(null), { text: '', empty: true, truncated: false })
    assert.deepEqual(probeEchoPreview(undefined), { text: '', empty: true, truncated: false })
  })

  it('截断位是独立的一位：只改 truncated，不裁 text、不伪造 empty', () => {
    // 正文是 64 KiB 上限的产物：上传回执已经截好，展示层**不做二次裁剪**
    // （裁掉尾巴就等于把「判定为什么没命中」的原因一起裁掉）。
    const ceiling = 'x'.repeat(64 * 1024)
    assert.deepEqual(
      probeEchoPreview({ output_preview: ceiling, preview_truncated: true }),
      { text: ceiling, empty: false, truncated: true },
    )
    // 空正文 + 截断位（理论不可达）仍算 empty：正文长度只由 output_preview 决定。
    assert.deepEqual(
      probeEchoPreview({ output_preview: '', preview_truncated: true }),
      { text: '', empty: true, truncated: true },
    )
  })

  it('正文只有一个来源：原始响应换成别的内容时正文逐字不变（不读 response.body）', () => {
    // 反向断言（spec §5 安全不变量）：宿主与前端都不得从原始响应反推正文。
    // 把原文换成空串 / 完全不同的文本 / 二进制三种形态，正文必须原样保持。
    for (const body of ['', 'COMPLETELY DIFFERENT RAW BODY', btoa('\xff\xfe\x00')]) {
      const withOtherRawBody = { ...RECEIPT, response: { ...RECEIPT.response, body } }
      assert.equal(
        probeEchoPreview(withOtherRawBody).text,
        RECEIPT.output_preview,
        `原始响应变成 ${JSON.stringify(body)} 时正文不得跟着变`,
      )
    }
    // 空正文 + 非空原文：仍然是 empty——不能拿原文顶上。
    const emptyPreviewWithRawBody = {
      output_preview: '',
      preview_truncated: false,
      response: RECEIPT.response,
    }
    assert.deepEqual(probeEchoPreview(emptyPreviewWithRawBody), { text: '', empty: true, truncated: false })
  })
})

describe('probeBodyPreview', () => {
  const carrier = (bytes: number[], mime: string | null = null) => ({
    encoding: 'base64' as const,
    body: btoa(String.fromCharCode(...bytes)),
    content_type: mime,
  })

  it('默认只展示前 800 字符，且 truncated 只在这种情况下为真', () => {
    assert.equal(PROBE_BODY_PREVIEW_CHARS, 800)
    const long = probeBodyPreview({ encoding: 'utf8', body: 'a'.repeat(1000), content_type: null })
    assert.equal(long.text, 'a'.repeat(800))
    assert.equal(long.truncated, true)
    assert.equal(long.binary, false)

    const short = probeBodyPreview({ encoding: 'utf8', body: 'a'.repeat(800), content_type: null })
    assert.equal(short.text.length, 800)
    assert.equal(short.truncated, false)
  })

  it('base64 承载的 SSE 解码后才展示（无 Content-Type 不等于二进制）', () => {
    // 生产回执：200 + 无 Content-Type + base64 承载的合法 UTF-8 SSE。
    const sse = 'event: error\ndata: {"error":{"code":"server_is_overloaded"}}\n\n'
    const preview = probeBodyPreview({ encoding: 'base64', body: btoa(sse), content_type: null })
    assert.equal(preview.text, sse)
    assert.equal(preview.binary, false)
    assert.equal(preview.truncated, false)
  })

  it('解不成 UTF-8 时标 binary 并退回 base64 承载串（面板据此标注「Base64（二进制）」）', () => {
    const source = carrier([0xff, 0xfe, 0x00], 'image/png')
    const preview = probeBodyPreview(source)
    assert.equal(preview.binary, true)
    assert.equal(preview.text, source.body)
    assert.equal(preview.truncated, false)
  })

  it('空响应体与缺失回执都不算二进制（面板走空响应体文案）', () => {
    for (const preview of [
      probeBodyPreview({ encoding: 'utf8', body: '', content_type: null }),
      probeBodyPreview({ encoding: 'base64', body: '', content_type: null }),
      probeBodyPreview(null),
      probeBodyPreview(undefined),
    ]) {
      assert.deepEqual(preview, { text: '', binary: false, truncated: false })
    }
  })

  it('切点落在代理对中间时不留下孤立半个字符', () => {
    const preview = probeBodyPreview({ encoding: 'utf8', body: 'ab😀cd', content_type: null }, 3)
    assert.equal(preview.text, 'ab')
    assert.equal(preview.truncated, true)
    assert.equal(/[\uD800-\uDBFF]$/.test(preview.text), false)
  })
})
