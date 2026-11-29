// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Pencil, Play, Trash2, Activity } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Textarea } from '@/components/ui/textarea'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'
import {
  cellTone,
  cellToneClass,
  countDegraded,
  groupStatesByAccount,
  truncationShare,
} from '@/lib/probe-rule-grid'

type ProbeRule = components['schemas']['ProbeRule']
type ProbeRuleInput = components['schemas']['ProbeRuleInput']
type ProbeRuleRunResult = components['schemas']['ProbeRuleRunResult']
type Group = components['schemas']['Group']

// 「全部账号」在分组下拉里的 sentinel：空串（不是 '0'，也不是 Base UI 的 null）。
// 与 `RuleForm.groupID` 的约定同源：空串 = null = 该 owner 名下全部账号。
const SCOPE_ALL = ''

// 格子的 i18n key 用**字面量联合**而不是拼接字符串：`t()` 的 key 参数是生成的
// 字面量类型，模板拼接会退化成 string 并被类型系统拒绝（这也顺带保证四档都有词）。
const CELL_TONE_KEY = {
  pass: 'probeRules.grid.pass',
  'answer-fail': 'probeRules.grid.answerFail',
  truncated: 'probeRules.grid.truncated',
  'no-answer': 'probeRules.grid.noAnswer',
} as const

// 探测规则页（spec-probe-rules §6）：规则列表 + 状态格矩阵。
//
// 这一页是**观测面**：格子只显示结论，不提供「摘账号」「改路由」这类动作——
// 规则结论不进调度、不影响路由（spec 边界表第一条）。唯一的动作是「测试」，
// 它不落库、不推进状态机。
//
// 格子的颜色口径全部在 lib/probe-rule-grid.ts（纯函数 + 测试）：本组件不自己
// 比较阈值，也不自己判 reason 的分类——那是唯一有语义的地方，放在组件里就只能
// 靠肉眼验证。

interface RuleForm {
  name: string
  model: string
  prompt: string
  expectRegex: string
  intervalS: string
  enabled: boolean
  // 账号范围三态（spec-probe-rules §1.1）：'' = 全部账号；否则是分组 id 的十进制串。
  // 用 string 而不是 number|null：控件是字符串下拉，且空串与「还没选」天然同义。
  groupID: string
}

// 默认间隔（秒）：与后端 defaultProbeRuleIntervalS 同值，但这里只是**表单缺省**，
// 不是校验边界（下限 60 由后端 + DB CHECK 保证）。
const DEFAULT_INTERVAL_S = 300

function emptyForm(): RuleForm {
  return {
    name: '',
    model: '',
    prompt: '',
    expectRegex: '',
    intervalS: String(DEFAULT_INTERVAL_S),
    enabled: true,
    groupID: SCOPE_ALL,
  }
}

function formFromRule(rule: ProbeRule): RuleForm {
  return {
    name: rule.name,
    model: rule.model,
    prompt: rule.prompt,
    expectRegex: rule.expect_regex ?? '',
    intervalS: String(rule.interval_s),
    enabled: rule.enabled,
    groupID: rule.group_id == null ? SCOPE_ALL : String(rule.group_id),
  }
}

// toBody 只把**非空**覆盖项发给后端：group_id 是三态（null = 全部账号），因此
// 用显式的 null 而不是省略。
// 空串必须走 `=== ''` 而不是 `Number('')`——后者是 0，会把「全部账号」发成
// 「未分组」（后端 service 再把 0 归一成 NULL，表面上一样，但语义已经绕了一圈）。
function toBody(form: RuleForm): ProbeRuleInput {
  const interval = Number.parseInt(form.intervalS, 10)
  return {
    name: form.name.trim(),
    model: form.model.trim(),
    prompt: form.prompt,
    expect_regex: form.expectRegex,
    interval_s: Number.isFinite(interval) ? interval : undefined,
    enabled: form.enabled,
    group_id: form.groupID === '' ? null : Number(form.groupID),
  }
}

export default function ProbeRules() {
  const { t } = useTranslation()
  const qc = useQueryClient()

  const rulesQuery = useQuery({
    queryKey: ['probe-rules'],
    queryFn: () => api.listProbeRules(),
    refetchInterval: 15_000,
  })
  const statesQuery = useQuery({
    queryKey: ['probe-rule-states'],
    queryFn: () => api.listProbeRuleStates({ limit: 500 }),
    refetchInterval: 15_000,
  })
  // 分组下拉的数据源：与账号页**同一个 query key**，因此共享缓存、不新增请求。
  const groupsQ = useQuery({ queryKey: ['groups'], queryFn: () => api.listGroups({ limit: 100 }) })
  const rules = rulesQuery.data?.items ?? []
  const states = statesQuery.data?.items ?? []
  const groups: Group[] = groupsQ.data?.rows ?? []
  // Base UI 的 Select 需要一个 value→label 的全集映射（否则 trigger 拿不到当前项的文案）。
  const groupItems: Record<string, string> = {
    [SCOPE_ALL]: t('probeRules.scope.all'),
    ...Object.fromEntries(groups.map((g) => [String(g.ID), g.Name ?? `#${g.ID}`])),
  }
  const gridRows = useMemo(() => groupStatesByAccount(states), [states])
  const degradedCount = countDegraded(states)
  // 截断占比是**规则健康度**指标（不是账号健康度）：持续偏高说明 prompt 让模型
  // 输出过长，应改 prompt 而不是怀疑账号（spec §6）。
  const truncatedShare = truncationShare(states)

  // —— 表单 / 删除 / 测试 ——
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editing, setEditing] = useState<ProbeRule | null>(null)
  const [form, setForm] = useState<RuleForm>(emptyForm())
  const [deleting, setDeleting] = useState<ProbeRule | null>(null)
  const [runResult, setRunResult] = useState<ProbeRuleRunResult | null>(null)
  const [runError, setRunError] = useState<string | null>(null)

  // 编辑一条绑着**已软删分组**的规则时，那个 id 不在 groups 里（listGroups 过滤
  // deleted_at）。不补进映射，Select 的 trigger 会拿不到文案而显示成空——用户会以为
  // 分组被清空了，于是「保存」悄悄变成一次改绑（或直接看不懂发生了什么）。
  // 后端只在分组**确实变化**时才要求存活，所以这里保持原值即可直接保存。
  const staleGroupID =
    editing?.group_id != null && groupItems[String(editing.group_id)] === undefined
      ? editing.group_id
      : null
  // 就地补一条映射（不新建对象：groupItems 只在本 render 内使用）。
  if (staleGroupID !== null) {
    groupItems[String(staleGroupID)] = t('probeRules.scope.groupDeleted', { id: staleGroupID })
  }

  const openCreate = () => {
    setEditing(null)
    setForm(emptyForm())
    setDialogOpen(true)
  }
  const openEdit = (rule: ProbeRule) => {
    setEditing(rule)
    setForm(formFromRule(rule))
    setDialogOpen(true)
  }

  const invalidate = () => {
    qc.invalidateQueries({ queryKey: ['probe-rules'] })
    qc.invalidateQueries({ queryKey: ['probe-rule-states'] })
  }

  const save = useMutation({
    mutationFn: (f: RuleForm) =>
      editing ? api.updateProbeRule(editing.id, toBody(f)) : api.createProbeRule(toBody(f)),
    onSuccess: () => {
      invalidate()
      setDialogOpen(false)
    },
  })
  const remove = useMutation({
    mutationFn: (id: number) => api.deleteProbeRule(id),
    onSuccess: () => {
      invalidate()
      setDeleting(null)
    },
  })
  const runOnce = useMutation({
    mutationFn: (id: number) => api.runProbeRuleOnce(id),
    onSuccess: (res) => {
      setRunResult(res)
      setRunError(null)
    },
    onError: (err: Error) => {
      setRunResult(null)
      setRunError(err.message)
    },
  })

  const heading = (
    <div className="flex items-start justify-between gap-4">
      <div>
        <h1 className="text-2xl font-semibold">{t('probeRules.title')}</h1>
        <p className="text-sm text-muted-foreground">{t('probeRules.subtitle')}</p>
      </div>
      <Button onClick={openCreate}>
        <Plus className="mr-1 h-4 w-4" />
        {t('probeRules.newRule')}
      </Button>
    </div>
  )

  if (rulesQuery.isLoading || statesQuery.isLoading) {
    return (
      <div className="space-y-4">
        {heading}
        <Skeleton className="h-48 w-full" />
      </div>
    )
  }

  if (rulesQuery.isError || statesQuery.isError) {
    const err = (rulesQuery.error ?? statesQuery.error) as Error
    return (
      <div className="space-y-4">
        {heading}
        <Alert variant="destructive">
          <AlertTitle>{t('common.loadFailed', { message: err?.message ?? '' })}</AlertTitle>
        </Alert>
      </div>
    )
  }

  return (
    <div className="space-y-6">
      {heading}

      {/* 摘要：降智格数是运维唯一需要一眼看到的数字；截断占比是规则配置健康度。 */}
      <div className="grid gap-3 sm:grid-cols-3">
        <Card>
          <CardHeader className="pb-2">
            <CardDescription>{t('probeRules.summary.rules')}</CardDescription>
            <CardTitle className="text-2xl">{rules.length}</CardTitle>
          </CardHeader>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardDescription>{t('probeRules.summary.degraded')}</CardDescription>
            <CardTitle className={cn('text-2xl', degradedCount > 0 && 'text-rose-600 dark:text-rose-400')}>
              {degradedCount}
            </CardTitle>
          </CardHeader>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardDescription>{t('probeRules.summary.truncated')}</CardDescription>
            <CardTitle className="text-2xl">{(truncatedShare * 100).toFixed(0)}%</CardTitle>
          </CardHeader>
        </Card>
      </div>

      <Card>
        <CardHeader>
          <CardTitle className="text-base">{t('probeRules.list.title')}</CardTitle>
          <CardDescription>{t('probeRules.list.subtitle')}</CardDescription>
        </CardHeader>
        <CardContent>
          {rules.length === 0 ? (
            <p className="py-8 text-center text-sm text-muted-foreground">{t('probeRules.list.empty')}</p>
          ) : (
            <Table>
              <TableHeader>
                <TableRow>
                  <TableHead>{t('probeRules.columns.name')}</TableHead>
                  <TableHead>{t('probeRules.columns.model')}</TableHead>
                  <TableHead>{t('probeRules.columns.interval')}</TableHead>
                  <TableHead>{t('probeRules.columns.scope')}</TableHead>
                  <TableHead>{t('probeRules.columns.enabled')}</TableHead>
                  <TableHead className="text-right">{t('probeRules.columns.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rules.map((rule) => (
                  <TableRow key={rule.id}>
                    <TableCell className="font-medium">{rule.name}</TableCell>
                    <TableCell className="font-mono text-xs">{rule.model}</TableCell>
                    <TableCell>{rule.interval_s}s</TableCell>
                    <TableCell className="text-muted-foreground">
                      {/* 作用域完全由后端的 `scope_effective` 决定（C1）。**不要**在这里
                          判「分组是否存活」或 `group_id == null`：分组被软删后 group_id
                          仍指着那个 id，而巡检会探该 owner 名下**全部**账号——前端一旦
                          自行推断就造出第二份真相，列表会写「分组 #N」而实际探全部账号。

                          三态渲染：
                            group                   ⇒「分组 #N」
                            all 且 group_id == null ⇒「全部账号」（本来就不分组）
                            all 且 group_id != null ⇒「分组 #N（已删除 → 当前探全部账号）」

                          第三态**不是**错误：后端已合法退化（与硬删同语义），文案只需
                          如实说明「你选的组没了，现在探得更宽」，并给出改绑提示。 */}
                      {/* 判据顺序是**结构性的**，不是风格问题：
                          `scope_effective` 先判，`group_id == null` 只在 all 分支里
                          用来区分「本来就不分组」与「分组没了」。反过来写就成了
                          「先看列值、再看判定」——软删分组在列上仍是 >0，于是会落进
                          「分组 #N」分支，正好复现 C1。 */}
                      {rule.scope_effective === 'group' && rule.group_id != null
                        ? t('probeRules.scope.group', { id: rule.group_id })
                        : rule.group_id != null
                          ? (
                              <span title={t('probeRules.scope.deletedHint')}>
                                {t('probeRules.scope.groupDeletedNowAll', { id: rule.group_id })}
                              </span>
                            )
                          : t('probeRules.scope.all')}
                    </TableCell>
                    <TableCell>
                      <span className={cn('text-xs', rule.enabled ? 'text-emerald-600' : 'text-muted-foreground')}>
                        {rule.enabled ? t('probeRules.enabled') : t('probeRules.disabled')}
                      </span>
                    </TableCell>
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        <Button
                          variant="ghost"
                          size="icon"
                          title={t('probeRules.run')}
                          disabled={runOnce.isPending}
                          onClick={() => runOnce.mutate(rule.id)}
                        >
                          <Play className="h-4 w-4" />
                        </Button>
                        <Button variant="ghost" size="icon" title={t('common.edit')} onClick={() => openEdit(rule)}>
                          <Pencil className="h-4 w-4" />
                        </Button>
                        <Button variant="ghost" size="icon" title={t('common.delete')} onClick={() => setDeleting(rule)}>
                          <Trash2 className="h-4 w-4" />
                        </Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </CardContent>
      </Card>

      {/* —— 状态格矩阵：行 = 账号，列 = 规则 —— */}
      <Card>
        <CardHeader>
          <CardTitle className="flex items-center gap-2 text-base">
            <Activity className="h-4 w-4" />
            {t('probeRules.grid.title')}
          </CardTitle>
          <CardDescription>{t('probeRules.grid.subtitle')}</CardDescription>
        </CardHeader>
        <CardContent>
          {states.length === 0 ? (
            <p className="py-8 text-center text-sm text-muted-foreground">{t('probeRules.grid.empty')}</p>
          ) : (
            <div className="overflow-x-auto">
              <Table>
                <TableHeader>
                  <TableRow>
                    <TableHead>{t('probeRules.grid.account')}</TableHead>
                    {rules.map((rule) => (
                      <TableHead key={rule.id} className="text-center">
                        {rule.name}
                      </TableHead>
                    ))}
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {[...gridRows.entries()].map(([accountID, cells]) => (
                    <TableRow key={accountID}>
                      <TableCell className="text-xs">
                        {/* 账号名来自状态行的冗余投影（JOIN accounts）。为空时退回 #id：
                            账号被软删或状态行早于该字段时仍要能定位，而不是留白。 */}
                        {cells[0]?.account_name || <span className="font-mono">#{accountID}</span>}
                      </TableCell>
                      {rules.map((rule) => {
                        const cell = cells.find((c) => c.rule_id === rule.id)
                        if (!cell) {
                          // 没有状态行 = 还没探过（新账号/新规则）。显式画成「未探测」
                          // 而不是留空——留空会被误读成「探过且没问题」。
                          return (
                            <TableCell key={rule.id} className="text-center">
                              <span className="text-xs text-muted-foreground">{t('probeRules.grid.noState')}</span>
                            </TableCell>
                          )
                        }
                        const tone = cellTone(cell)
                        return (
                          <TableCell key={rule.id} className="text-center">
                            <span
                              className={cn('inline-block rounded px-2 py-1 text-xs', cellToneClass(tone))}
                              title={cell.reason ?? ''}
                            >
                              {t(CELL_TONE_KEY[tone])}
                            </span>
                          </TableCell>
                        )
                      })}
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </div>
          )}
        </CardContent>
      </Card>

      {/* 测试结果：skipped 不是失败——我们没探它。 */}
      {runError && (
        <Alert variant="destructive">
          <AlertTitle>{t('probeRules.runFailed')}</AlertTitle>
          <AlertDescription>{runError}</AlertDescription>
        </Alert>
      )}
      {runResult && (
        <Alert>
          <AlertTitle>
            {runResult.skipped ? t('probeRules.runSkipped') : t('probeRules.runVerdict')}
          </AlertTitle>
          <AlertDescription>
            {runResult.skipped ? (
              t('probeRules.runSkippedDetail')
            ) : (
              <div className="space-y-1 text-xs">
                <div>
                  {t('probeRules.verdict.outcome')}:{' '}
                  <span className="font-mono">{runResult.verdict?.outcome ?? '-'}</span>
                </div>
                <div>
                  {t('probeRules.verdict.reason')}:{' '}
                  <span className="font-mono">{runResult.verdict?.reason || t('probeRules.verdict.emptyReason')}</span>
                </div>
                <div>
                  {t('probeRules.verdict.failures')}: {runResult.verdict?.consecutive_failures ?? 0} (
                  {t('probeRules.verdict.answerFailures')}: {runResult.verdict?.consecutive_answer_failures ?? 0})
                </div>
                <div>
                  {t('probeRules.verdict.httpStatus')}:{' '}
                  <span className="font-mono">{runResult.test?.http_status ?? 0}</span>
                  {' · '}
                  {t('probeRules.verdict.latency')}:{' '}
                  <span className="font-mono">{runResult.test?.latency_ms ?? 0}ms</span>
                </div>
                <div className="break-all">
                  {/* 这里的 body **确实是**上游原文：规则测试端点走原文通道
                      （ProbeWithRaw），与账号测试同一条实现——这一点由 handler 的
                      TestProbeRulesIdRunCarriesRawBody 与 cmd/server 的
                      TestRulesPathNeverCallsProbeWithRaw 两个方向钉住（测试路径必须
                      带原文，**巡检**路径绝不许带）。
                      只展示前 800 字符：原文可能是 2 MiB（图片族 8 MiB），把它整个
                      塞进 DOM 会让页面卡死，而排障需要的只是开头那段。
                      编码为 base64 时（图片族）展示的是编码后的串，没有可读性——那
                      类响应看 HTTP 状态与 error 就够，因此不做额外解码。 */}
                  {t('probeRules.verdict.body')}:{' '}
                  <span className="font-mono">
                    {(runResult.test?.response.body ?? '').slice(0, 800) || t('probeRules.verdict.emptyBody')}
                  </span>
                  {(runResult.test?.response.body?.length ?? 0) > 800 && (
                    <span className="text-muted-foreground"> …</span>
                  )}
                </div>
              </div>
            )}
          </AlertDescription>
        </Alert>
      )}

      {/* —— 建/改对话框 —— */}
      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent className="max-w-2xl">
          <DialogHeader>
            <DialogTitle>{editing ? t('probeRules.editRule') : t('probeRules.newRule')}</DialogTitle>
            <DialogDescription>{t('probeRules.dialogDescription')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1">
                <Label htmlFor="probe-name">{t('probeRules.columns.name')}</Label>
                <Input
                  id="probe-name"
                  value={form.name}
                  maxLength={64}
                  onChange={(e) => setForm((f) => ({ ...f, name: e.target.value }))}
                />
              </div>
              <div className="space-y-1">
                <Label htmlFor="probe-model">{t('probeRules.columns.model')}</Label>
                <Input
                  id="probe-model"
                  value={form.model}
                  maxLength={128}
                  onChange={(e) => setForm((f) => ({ ...f, model: e.target.value }))}
                />
              </div>
            </div>
            <div className="space-y-1">
              <Label htmlFor="probe-prompt">{t('probeRules.fields.prompt')}</Label>
              <Textarea
                id="probe-prompt"
                value={form.prompt}
                maxLength={8192}
                rows={4}
                onChange={(e) => setForm((f) => ({ ...f, prompt: e.target.value }))}
              />
              <p className="text-xs text-muted-foreground">{t('probeRules.fields.promptHint')}</p>
            </div>
            <div className="space-y-1">
              <Label htmlFor="probe-regex">{t('probeRules.fields.expectRegex')}</Label>
              <Input
                id="probe-regex"
                value={form.expectRegex}
                maxLength={1024}
                placeholder="^\s*21\s*$"
                onChange={(e) => setForm((f) => ({ ...f, expectRegex: e.target.value }))}
              />
              <p className="text-xs text-muted-foreground">{t('probeRules.fields.expectRegexHint')}</p>
            </div>
            <div className="grid gap-3 sm:grid-cols-2">
              <div className="space-y-1">
                <Label htmlFor="probe-interval">{t('probeRules.fields.interval')}</Label>
                <Input
                  id="probe-interval"
                  type="number"
                  min={60}
                  value={form.intervalS}
                  onChange={(e) => setForm((f) => ({ ...f, intervalS: e.target.value }))}
                />
                <p className="text-xs text-muted-foreground">{t('probeRules.fields.intervalHint')}</p>
              </div>
              <div className="space-y-3 pt-6">
                <label className="flex items-center gap-2 text-sm">
                  <Checkbox
                    checked={form.enabled}
                    onCheckedChange={(v) => setForm((f) => ({ ...f, enabled: v === true }))}
                  />
                  {t('probeRules.columns.enabled')}
                </label>
              </div>
            </div>
            {/* 账号范围：'' = 全部账号（默认），否则 = 该分组。选项文案直接用分组名，
                不走 i18n（与 accounts 页的分组筛选同一惯例）。 */}
            <div className="space-y-1">
              <Label htmlFor="probe-group">{t('probeRules.columns.scope')}</Label>
              <Select
                items={groupItems}
                value={form.groupID}
                onValueChange={(v) => setForm((f) => ({ ...f, groupID: v }))}
              >
                <SelectTrigger id="probe-group" className="w-full">
                  <SelectValue placeholder={t('probeRules.scope.all')} />
                </SelectTrigger>
                <SelectContent>
                  <SelectItem value={SCOPE_ALL} label={t('probeRules.scope.all')}>
                    {t('probeRules.scope.all')}
                  </SelectItem>
                  {staleGroupID !== null && (
                    // 已软删的分组：仍然列出当前取值（否则 trigger 没有文案），
                    // 但它只是一个「保持原样」的占位，不是可选项。
                    <SelectItem value={String(staleGroupID)} label={groupItems[String(staleGroupID)]}>
                      {groupItems[String(staleGroupID)]}
                    </SelectItem>
                  )}
                  {groups.map((g) => (
                    <SelectItem key={g.ID} value={String(g.ID)} label={g.Name ?? `#${g.ID}`}>
                      {g.Name ?? `#${g.ID}`}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            {save.isError && (
              <Alert variant="destructive">
                <AlertDescription>{(save.error as Error).message}</AlertDescription>
              </Alert>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDialogOpen(false)}>
              {t('common.cancel')}
            </Button>
            <Button disabled={save.isPending} onClick={() => save.mutate(form)}>
              {save.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 删除确认 —— */}
      <Dialog open={deleting !== null} onOpenChange={(open) => !open && setDeleting(null)}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('common.confirmDelete')}</DialogTitle>
            <DialogDescription>
              {t('probeRules.deleteDescription', { name: deleting?.name ?? '' })}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDeleting(null)}>
              {t('common.cancel')}
            </Button>
            <Button
              variant="destructive"
              disabled={remove.isPending}
              onClick={() => deleting && remove.mutate(deleting.id)}
            >
              {remove.isPending ? t('common.deleting') : t('common.delete')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
