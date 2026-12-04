// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useEffect, useMemo, useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { Check, Copy, LoaderCircle } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { useAccountSurface } from '@/lib/api/scope'
import type { components } from '@/lib/api/schema.d.ts'
import { ApiError } from '@/lib/api/client'
import {
  buildProbeRequest,
  decodedRawBody,
  PROBE_MAX_IMAGE_URL_BYTES,
  PROBE_MAX_INPUT_BYTES,
  probeComboboxValue,
  probeEchoPreview,
  probeImageURLByteLength,
  probeImageURLShapeValid,
  probeInputByteLength,
  probeModelsFor,
  probeTargetFormat,
  probeTargets,
  type ProbeTarget,
} from '@/lib/account-test'
import { copyText } from '@/components/key-box'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Combobox, ComboboxContent, ComboboxEmpty, ComboboxInput, ComboboxItem, ComboboxList } from '@/components/ui/combobox'
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Textarea } from '@/components/ui/textarea'

type AccountView = components['schemas']['AccountView']
type AccountTestResult = components['schemas']['AccountTestResult']

// 原文的解码（decodedRawBody/decodeBase64Bytes）在 lib/account-test.ts：规则测试
// 面板（pages/probe-rules.tsx）要展示同一份原文，判据只能有一份。

// useObjectURL 把二进制原文变成 <img> 可用的 Blob URL。
// 每次 bytes 变化都重建并在清理时 revoke：原文是 MiB 级，泄漏一个 URL 就是
// 一整份响应体驻留在内存里。
function useObjectURL(bytes: Uint8Array<ArrayBuffer> | null, mime: string): string {
  const [url, setURL] = useState('')
  useEffect(() => {
    if (!bytes || bytes.length === 0 || !mime.startsWith('image/')) {
      setURL('')
      return
    }
    const next = URL.createObjectURL(new Blob([bytes], { type: mime }))
    setURL(next)
    return () => URL.revokeObjectURL(next)
  }, [bytes, mime])
  return url
}

export type AccountTestDialogProps = {
  account: AccountView | null
  onOpenChange: (open: boolean) => void
}

export function AccountTestDialog({ account, onOpenChange }: AccountTestDialogProps) {
  return (
    <Dialog open={!!account} onOpenChange={onOpenChange}>
      {account && <AccountTestDialogContent key={account.ID} account={account} />}
    </Dialog>
  )
}

function AccountTestDialogContent({ account }: { account: AccountView }) {
  const { t } = useTranslation()
  const { api } = useAccountSurface()
  const template = account.Template
  const targets = useMemo(() => probeTargets(template), [template])
  const defaultTarget = targets.includes('openai-chat') ? 'openai-chat' : (targets[0] ?? '')
  const [target, setTarget] = useState<ProbeTarget | ''>(defaultTarget)
  const targetFormat = target ? probeTargetFormat(target) : undefined
  const [model, setModel] = useState(() => defaultTarget && template ? (probeModelsFor(template, probeTargetFormat(defaultTarget)).models[0] ?? '') : '')
  const candidates = useMemo(
    () => targetFormat && template ? probeModelsFor(template, targetFormat) : { models: [], wildcard: false },
    [template, targetFormat],
  )
  const [inputText, setInputText] = useState('')
  const [imageURL, setImageURL] = useState('')
  const [fileError, setFileError] = useState<string | null>(null)
  const [result, setResult] = useState<AccountTestResult | null>(null)
  const [requestError, setRequestError] = useState<string | null>(null)
  const [copied, setCopied] = useState(false)
  const [copiedPreview, setCopiedPreview] = useState(false)

  const probe = useMutation({
    mutationFn: (body: components['schemas']['AccountTestRequest']) => api.testAccount(account.ID!, body),
    onMutate: () => {
      setResult(null)
      setRequestError(null)
      setCopied(false)
      setCopiedPreview(false)
    },
    onSuccess: setResult,
    onError: (error: Error) => {
      // 不显示服务端错误体原文：仅按状态区分“输入被拒”和“请求失败”。
      setRequestError(error instanceof ApiError && error.status === 400
        ? t('accounts.test.requestInvalid')
        : t('accounts.test.requestFailed'))
    },
  })

  const clearOutcome = () => {
    setResult(null)
    setRequestError(null)
    setCopied(false)
    setCopiedPreview(false)
  }
  const changeTarget = (next: ProbeTarget) => {
    setTarget(next)
    const nextCandidates = template ? probeModelsFor(template, probeTargetFormat(next)) : { models: [], wildcard: false }
    setModel(current => nextCandidates.wildcard || nextCandidates.models.includes(current) ? current : '')
    if (next !== 'openai-images.edits') {
      setImageURL('')
      setFileError(null)
    }
    clearOutcome()
  }
  const changeModel = (next: string) => {
    setModel(next)
    clearOutcome()
  }
  const changeImageURL = (next: string) => {
    setImageURL(next)
    setFileError(null)
    clearOutcome()
  }
  const onImageFile = (file: File | undefined) => {
    setFileError(null)
    clearOutcome()
    if (!file) return
    if (file.type && !file.type.startsWith('image/')) {
      setFileError(t('accounts.test.imageFileType'))
      return
    }
    if (file.size > PROBE_MAX_IMAGE_URL_BYTES) {
      setFileError(t('accounts.test.imageUrlTooLarge'))
      return
    }
    const reader = new FileReader()
    reader.onerror = () => setFileError(t('accounts.test.imageFileRead'))
    reader.onload = () => {
      const dataURL = typeof reader.result === 'string' ? reader.result : ''
      if (dataURL === '' || probeImageURLByteLength(dataURL) > PROBE_MAX_IMAGE_URL_BYTES) {
        setFileError(t('accounts.test.imageUrlTooLarge'))
        return
      }
      setImageURL(dataURL)
      setFileError(null)
      clearOutcome()
    }
    reader.readAsDataURL(file)
  }

  const trimmed = model.trim()
  const modelValid = trimmed !== '' && (candidates.wildcard || candidates.models.includes(trimmed))
  const edits = target === 'openai-images.edits'
  const inputTooLarge = probeInputByteLength(inputText) > PROBE_MAX_INPUT_BYTES
  const imageURLBytes = probeImageURLByteLength(imageURL)
  const imageTooLarge = edits && imageURLBytes > PROBE_MAX_IMAGE_URL_BYTES
  const imageMissing = edits && imageURL.trim() === ''
  const imageInvalid = edits && !imageMissing && !imageTooLarge && !probeImageURLShapeValid(imageURL)
  // 远端 URL 不在浏览器里预取（避免管理员浏览器成为第二个取图方）；只预览
  // 本地文件/粘贴产生的 data URL。
  const imageSourcePreview = edits && !imageTooLarge && imageURL.trim().toLowerCase().startsWith('data:image/') && probeImageURLShapeValid(imageURL)
  const imageError = imageMissing
    ? t('accounts.test.imageUrlRequired')
    : imageTooLarge
      ? t('accounts.test.imageUrlTooLarge')
      : imageInvalid
        ? t('accounts.test.imageUrlInvalid')
        : null
  const disabledReason = targets.length === 0
    ? t('accounts.test.noFormats')
    : !candidates.wildcard && candidates.models.length === 0
      ? t('accounts.test.noModels')
      : trimmed === ''
        ? t('accounts.test.modelRequired')
        : null

  // 原文呈现（契约 AccountTestResponse）：
  // - encoding=utf8：body 就是文本，原样展示；
  // - encoding=base64：body 是服务端编码后的字节，客户端解码成 Blob URL 再展示/下载
  //   （直接当文本渲染会得到一坨 base64，既看不出内容也可能不是 UTF-8）。
  // 解码结果按 content_type 决定是 <img> 还是 <pre>；解码失败退回 base64 文本。
  const rawBody = result ? decodedRawBody(result.response) : null
  // 二进制原文（图片族）解码成 Blob URL，才能「直显」而不是把 base64 当文本渲染。
  const imagePreviewSrc = useObjectURL(
    rawBody && rawBody.mime.startsWith('image/') && rawBody.bytes.length > 0 ? rawBody.bytes : null,
    rawBody?.mime ?? '',
  )
  // 可复制/可下载的「原文」：UTF-8 可解时用文本；否则退回服务端给的 base64 承载
  // （二进制原文不能塞进 <pre>，base64 至少是可逐字核对的无损形态）。
  const bodyText = rawBody ? (rawBody.text !== '' ? rawBody.text : (result?.response.body ?? '')) : ''
  // 正文（判定面）：**只**来自 result.output_preview（展示判据在 lib/account-test.ts 的
  // probeEchoPreview）。绝不用 response.body 兜底——那是另一份字节（未脱敏、
  // 可能是二进制、可能是 2/8 MiB 整段），拿它当正文就是把判定解释权交给错误的字节。
  const echoPreview = probeEchoPreview(result)
  const codexTarget = account.Template?.CredentialType === 'codex-oauth' || account.Template?.CredentialType === 'codex-pat'
  const downloadRawBody = (value: AccountTestResult) => {
    const body = decodedRawBody(value.response)
    const blob = new Blob([body.bytes], { type: body.mime })
    const url = URL.createObjectURL(blob)
    const anchorEl = document.createElement('a')
    anchorEl.href = url
    anchorEl.download = 'account-test-response.bin'
    anchorEl.click()
    URL.revokeObjectURL(url)
  }

  return (
    <DialogContent className="flex max-h-[85vh] flex-col gap-0 overflow-hidden p-0 sm:max-w-xl">
      <DialogHeader className="shrink-0 px-6 pt-6">
        <DialogTitle>{t('accounts.test.title', { name: account.Name ?? '—', id: account.ID ?? 0 })}</DialogTitle>
      </DialogHeader>
      {/* 中间表单主体走自定义 ScrollArea（原生滚动隐藏、自绘 thumb）：Header/Footer 固定，
          内容超高时只在弹窗内部滚动（ScrollArea 需显式高度约束，由父级 flex + min-h-0 flex-1 提供） */}
      <ScrollArea className="min-h-0 flex-1 px-6 py-4">
        <div className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="account-test-format">{t('accounts.test.format')}</Label>
            <Select
              items={Object.fromEntries(targets.map(item => [item, item]))}
              value={target || null}
              onValueChange={value => changeTarget(value as ProbeTarget)}
              disabled={targets.length === 0 || probe.isPending}
            >
              <SelectTrigger id="account-test-format" className="w-full"><SelectValue /></SelectTrigger>
              <SelectContent>
                {targets.map(item => <SelectItem key={item} value={item} label={item}>{item}</SelectItem>)}
              </SelectContent>
            </Select>
            {targets.length === 0 && <p className="text-xs text-destructive">{t('accounts.test.noFormats')}</p>}
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="account-test-model">{t('accounts.test.model')}</Label>
            <Combobox
              items={candidates.models}
              value={probeComboboxValue(model)}
              inputValue={model}
              onValueChange={next => changeModel(next ?? '')}
              onInputValueChange={changeModel}
              disabled={!target || probe.isPending || (!candidates.wildcard && candidates.models.length === 0)}
            >
              <ComboboxInput
                id="account-test-model"
                placeholder={t('accounts.test.modelPlaceholder')}
                autoComplete="none"
                showClear
              />
              <ComboboxContent>
                {!candidates.wildcard && <ComboboxEmpty>{t('accounts.test.noModels')}</ComboboxEmpty>}
                <ComboboxList>
                  {candidates.models.map(item => <ComboboxItem key={item} value={item}>{item}</ComboboxItem>)}
                </ComboboxList>
              </ComboboxContent>
            </Combobox>
            {candidates.wildcard && <p className="text-xs text-muted-foreground">{t('accounts.test.wildcardHint')}</p>}
            {disabledReason && targets.length > 0 && <p className="text-xs text-muted-foreground">{disabledReason}</p>}
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="account-test-input">{t('accounts.test.input')}</Label>
            <Textarea
              id="account-test-input"
              value={inputText}
              onChange={event => {
                setInputText(event.target.value)
                clearOutcome()
              }}
              placeholder={t('accounts.test.inputPlaceholder')}
              aria-invalid={inputTooLarge}
              rows={3}
              disabled={probe.isPending}
            />
            <p className="text-xs text-muted-foreground">{t('accounts.test.inputHint')}</p>
            {inputTooLarge && <p className="text-xs text-destructive">{t('accounts.test.inputTooLarge')}</p>}
          </div>
          {edits && (
            <div className="space-y-3 rounded-lg border bg-background/40 p-3">
              <div className="space-y-1.5">
                <Label htmlFor="account-test-image-url">{t('accounts.test.imageUrl')}</Label>
                <Input
                  id="account-test-image-url"
                  value={imageURL}
                  onChange={event => changeImageURL(event.target.value)}
                  placeholder={t('accounts.test.imageUrlPlaceholder')}
                  aria-invalid={!!imageError}
                  autoComplete="off"
                  disabled={probe.isPending}
                />
                <p className="text-xs text-muted-foreground">{t('accounts.test.imageUrlHint')}</p>
                {imageError && <p className="text-xs text-destructive">{imageError}</p>}
              </div>
              {imageSourcePreview && (
                <div className="space-y-1.5">
                  <Label>{t('accounts.test.imageSourcePreview')}</Label>
                  <img
                    key={imageURL.trim()}
                    src={imageURL.trim()}
                    alt={t('accounts.test.imageSourcePreviewAlt')}
                    className="max-h-40 max-w-full rounded-md border object-contain"
                    loading="lazy"
                    decoding="async"
                  />
                </div>
              )}
              <div className="space-y-1.5">
                <Label htmlFor="account-test-image-file">{t('accounts.test.imageFile')}</Label>
                <Input
                  id="account-test-image-file"
                  type="file"
                  accept="image/*"
                  onChange={event => {
                    const input = event.currentTarget
                    onImageFile(input.files?.[0])
                    input.value = ''
                  }}
                  disabled={probe.isPending}
                />
                {fileError && <p className="text-xs text-destructive">{fileError}</p>}
              </div>
            </div>
          )}
          {requestError && <p className="text-xs text-destructive" role="alert">{requestError}</p>}
          {result && (
            <div className="rounded-lg border bg-background/40" role="status">
              <ScrollArea className="max-h-[55vh]">
                <div className="space-y-3 p-3">
                  <div className="flex items-center justify-between gap-2">
                    {/* ok 只表示「拿到了上游响应」，没有 success/fail 语义：内容判定属于探测规则。 */}
                    <Badge
                      variant={result.ok ? 'default' : 'destructive'}
                      className={result.ok ? 'bg-emerald-600 text-white hover:bg-emerald-600' : undefined}
                    >
                      {result.ok ? t('accounts.test.gotResponse') : t('accounts.test.noResponse')}
                    </Badge>
                    <span className="text-xs text-muted-foreground">{t('accounts.test.latency')}: {result.latency_ms} ms</span>
                  </div>
                  <p className="text-xs text-muted-foreground">{t('accounts.test.notJudged')}</p>
                  <div className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-xs">
                    <span className="text-muted-foreground">{t('accounts.test.httpStatus')}</span>
                    <span className="font-mono">{result.http_status}</span>
                    <span className="text-muted-foreground">{t('accounts.test.model')}</span>
                    <span className="font-mono">{result.request.model}</span>
                    <span className="text-muted-foreground">{t('accounts.test.upstreamModel')}</span>
                    <span className="font-mono">{result.request.upstream_model || '—'}</span>
                    <span className="text-muted-foreground">{t('accounts.test.format')}</span>
                    <span className="font-mono">{result.request.format}</span>
                    {/* error 只在传输层失败时非空；status != 200 时不填（真实状态已在上面）。 */}
                    {result.error && (
                      <>
                        <span className="text-muted-foreground">{t('accounts.test.error')}</span>
                        <span className="break-all">{result.error}</span>
                      </>
                    )}
                    <span className="text-muted-foreground">{t('accounts.test.contentType')}</span>
                    <span className="break-all font-mono">{result.response.content_type || '—'}</span>
                  </div>
                  {codexTarget && <p className="text-xs text-muted-foreground">{t('accounts.test.codexTerminalHint')}</p>}
                  {/* 判定面（正文）在前：规则 `expect_regex` 唯一匹配的就是这份字节
                      （AccountTestResult.output_preview = domain.ProbeResult.OutputPreview，
                      已脱敏、≤64 KiB）。**完整**展示、不裁剪——裁掉尾巴就等于把「判定
                      为什么没命中」的原因一起裁掉。 */}
                  <div className="space-y-1.5">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <Label>{t('accounts.test.outputPreview')}</Label>
                      <Button
                        size="xs"
                        variant="outline"
                        disabled={echoPreview.empty}
                        onClick={async () => {
                          if (await copyText(echoPreview.text)) setCopiedPreview(true)
                        }}
                      >
                        {copiedPreview ? <Check /> : <Copy />}
                        {copiedPreview ? t('accounts.test.copied') : t('accounts.test.copyOutputPreview')}
                      </Button>
                    </div>
                    {/* 截断位与 response.truncated 不是同一个位：这里说的是正文被 64 KiB
                        上限截断，那次 answer 类判定因此是 unknown（不是 false）。 */}
                    {echoPreview.truncated && (
                      <p className="text-xs text-destructive">{t('accounts.test.outputPreviewTruncated')}</p>
                    )}
                    <ScrollArea className="max-h-64">
                      <pre className="whitespace-pre-wrap break-words rounded-md bg-muted/60 p-2 font-mono text-xs">
                        {echoPreview.empty ? t('accounts.test.outputPreviewEmpty') : echoPreview.text}
                      </pre>
                    </ScrollArea>
                  </div>
                  {/* 原始响应在后，且**默认收起**：它是排障用的第二现场（2/8 MiB、未脱敏），
                      正文才是判定面。折叠用原生 details 元素（与 stats/templates 一致），
                      不新增 ui/ 组件，也不给它加 open 属性。 */}
                  <details className="rounded-md border border-border/50">
                    <summary className="flex cursor-pointer select-none flex-wrap items-center gap-1.5 px-2 py-1">
                      <Label>{t('accounts.test.responseBody')}</Label>
                      <Badge variant="outline">
                        {result.response.encoding === 'base64' ? t('accounts.test.encodingBase64') : t('accounts.test.encodingUtf8')}
                      </Badge>
                      <Badge variant="outline">{t('accounts.test.bytes')}: {result.response.bytes}</Badge>
                      <Badge variant="outline">{result.response.content_type || '—'}</Badge>
                      {result.response.truncated && <Badge variant="destructive">{t('accounts.test.truncated')}</Badge>}
                    </summary>
                    <div className="space-y-1.5 border-t p-2">
                      <div className="flex items-center gap-1.5">
                        <Button
                          size="xs"
                          variant="outline"
                          disabled={bodyText === ''}
                          onClick={async () => {
                            if (await copyText(bodyText)) setCopied(true)
                          }}
                        >
                          {copied ? <Check /> : <Copy />}
                          {copied ? t('accounts.test.copied') : t('accounts.test.copyBody')}
                        </Button>
                        <Button size="xs" variant="outline" disabled={bodyText === ''} onClick={() => downloadRawBody(result)}>
                          {t('accounts.test.downloadBody')}
                        </Button>
                      </div>
                      {result.response.truncated && <p className="text-xs text-destructive">{t('accounts.test.truncatedHint')}</p>}
                      {imagePreviewSrc ? (
                        <div className="space-y-1.5">
                          <img
                            src={imagePreviewSrc}
                            alt={t('accounts.test.responseBody')}
                            className="max-h-48 max-w-full rounded-md border object-contain"
                          />
                          <ScrollArea className="max-h-48">
                            <pre className="whitespace-pre-wrap break-words rounded-md bg-muted/60 p-2 font-mono text-xs">{bodyText}</pre>
                          </ScrollArea>
                        </div>
                      ) : (
                        <ScrollArea className="max-h-64">
                          <pre className="whitespace-pre-wrap break-words rounded-md bg-muted/60 p-2 font-mono text-xs">
                            {bodyText === '' ? t('accounts.test.responseBodyEmpty') : bodyText}
                          </pre>
                        </ScrollArea>
                      )}
                      <p className="text-xs text-muted-foreground">{t('accounts.test.rawBodyNotice')}</p>
                    </div>
                  </details>
                </div>
              </ScrollArea>
            </div>
          )}
        </div>
      </ScrollArea>
      {/* p-0 自管内边距：页脚 mx-0 mb-0 抵消 DialogFooter 默认的 -mx-4 -mb-4 */}
      <DialogFooter className="mx-0 mb-0 shrink-0 rounded-b-[14px] border-t bg-muted/10 px-6 py-5">
        <Button
          disabled={!target || !modelValid || probe.isPending || inputTooLarge || !!imageError}
          onClick={() => {
            if (!target || !modelValid || inputTooLarge || imageError) return
            probe.mutate(buildProbeRequest({ target, model: trimmed, input: inputText, imageURL }))
          }}
        >
          {probe.isPending && <LoaderCircle className="animate-spin" />}
          {probe.isPending ? t('accounts.test.testing') : t('accounts.test.start')}
        </Button>
      </DialogFooter>
    </DialogContent>
  )
}
