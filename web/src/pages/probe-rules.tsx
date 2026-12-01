// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useMemo, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Pencil, Play, Trash2, Activity } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Textarea } from '@/components/ui/textarea'
import { formatDateTime } from '@/components/fmt'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'
import {
  CONDITION_STATUS_LABEL_KEY,
  DEFAULT_DEGRADED_THRESHOLD,
  MAX_DEGRADED_THRESHOLD,
  MIN_DEGRADED_THRESHOLD,
  PROBE_RULE_FORMATS,
  PROBE_RULE_KINDS,
  RELATIVE_AGE_LABEL_KEY,
  TARGET_DIMENSIONS,
  TARGET_DIMENSION_LABEL_KEY,
  cellTone,
  cellToneClass,
  conditionStatusClass,
  countDegraded,
  degradedThresholdInvalid,
  degradedThresholdRequired,
  expectRegexAllowed,
  groupStatesByAccount,
  latencyBudgetRequired,
  matchedRefs,
  normalizeTargets,
  relativeAge,
  targetsAreEmpty,
  targetsToBody,
  truncationShare,
  unmatchedRefs,
  unmatchedTotal,
  type ProbeConditionStatus,
  type ProbeRuleFormat,
  type ProbeRuleKind,
  type TargetDimension,
} from '@/lib/probe-rule-grid'

type ProbeRule = components['schemas']['ProbeRule']
type ProbeRuleInput = components['schemas']['ProbeRuleInput']
type ProbeRuleState = components['schemas']['ProbeRuleState']
type ProbeRuleRunResult = components['schemas']['ProbeRuleRunResult']
type Group = components['schemas']['Group']
type Template = components['schemas']['Template']
type Account = components['schemas']['Account']

// 格子的 i18n key 用**字面量联合**而不是拼接字符串：`t()` 的 key 参数是生成的
// 字面量类型，模板拼接会退化成 string 并被类型系统拒绝（这也顺带保证四档都有词）。
const CELL_TONE_KEY = {
  pass: 'probeRules.grid.pass',
  'answer-fail': 'probeRules.grid.answerFail',
  truncated: 'probeRules.grid.truncated',
  'no-answer': 'probeRules.grid.noAnswer',
} as const

// 断言形态的 i18n key（同上：字面量映射，不拼字符串）。
const KIND_LABEL_KEY = {
  answer: 'probeRules.kind.answer',
  reachability: 'probeRules.kind.reachability',
  latency: 'probeRules.kind.latency',
} as const satisfies Record<ProbeRuleKind, string>

// 探测规则页（spec-probe-rules §6 / spec probe-conditions §4.2 §5.1 /
// spec probe-facts-only §4.3）：
// 规则列表 + 状态格矩阵。
//
// 这一页是**观测面**：格子只显示观测事实与结论，不提供「摘账号」「改路由」这类动作——
// 规则结论不进调度、不影响路由（spec 边界表第一条）。唯一的动作是「测试」，
// 它不落库、不推进状态机。
//
// 三条口径全部在 lib/probe-rule-grid.ts（纯函数 + 测试）：格子的颜色（只看事实
// assertion_status/preview_truncated 与后端派生的 degraded，不自己比较阈值）、
// 选择器三维的写面形状（空维度省略键、去重升序）、以及 kind 对
// degraded_threshold / latency_budget_ms / expect_regex 的三态联动。
// 组件里只做布局——那是唯一无法被 node --test 钉住的部分，源码形状由
// probe-rule-grid.test.ts / probe-rule-targets.test.ts 兜住。

interface RuleForm {
  name: string
  model: string
  prompt: string
  expectRegex: string
  intervalS: string
  enabled: boolean
  format: ProbeRuleFormat
  kind: ProbeRuleKind
  latencyBudgetMs: string
  // 降智阈值（`kind=answer` 才启用）：表单里存字符串，判据在 lib 的纯函数里，
  // 组件不自己比较计数——阈值本身只在服务端参与判定。
  degradedThreshold: string
  // 三维目标选择（spec probe-conditions §5.1）：维度内 OR、维度间 AND、三维皆空 =
  // 该 owner 名下全部账号。用 number[] 而不是逗号串：去重/升序/省略空维度都在
  // lib 的纯函数里，组件不做字符串拼装。
  targetGroups: number[]
  targetTemplates: number[]
  targetAccounts: number[]
}

// 默认间隔（秒）：与后端 defaultProbeRuleIntervalS 同值，但这里只是**表单缺省**，
// 不是校验边界（下限 60 由后端 + DB CHECK 保证）。
const DEFAULT_INTERVAL_S = 300
// 契约缺省值（后端同样按这两个值落库）。
const DEFAULT_FORMAT: ProbeRuleFormat = 'openai-chat'
const DEFAULT_KIND: ProbeRuleKind = 'answer'

function emptyForm(): RuleForm {
  return {
    name: '',
    model: '',
    prompt: '',
    expectRegex: '',
    intervalS: String(DEFAULT_INTERVAL_S),
    enabled: true,
    format: DEFAULT_FORMAT,
    kind: DEFAULT_KIND,
    latencyBudgetMs: '',
    // 契约缺省（= 3，`domain.ProbeDefaultDegradedThreshold`）：新建 answer 规则时
    // 预填缺省值，用户不必知道后端还有一个 default。
    degradedThreshold: String(DEFAULT_DEGRADED_THRESHOLD),
    targetGroups: [],
    targetTemplates: [],
    targetAccounts: [],
  }
}

function formFromRule(rule: ProbeRule): RuleForm {
  const targets = normalizeTargets(rule.targets)
  return {
    name: rule.name,
    model: rule.model,
    prompt: rule.prompt,
    expectRegex: rule.expect_regex ?? '',
    intervalS: String(rule.interval_s),
    enabled: rule.enabled,
    format: rule.format ?? DEFAULT_FORMAT,
    kind: rule.kind ?? DEFAULT_KIND,
    // 只有 latency 形态允许非零预算；读面回显的 0 表达成空串（= 未填写）。
    latencyBudgetMs: rule.latency_budget_ms > 0 ? String(rule.latency_budget_ms) : '',
    // 同理：只有 answer 形态有阈值；非 answer 行的 0 回显成空串（= 不适用）。
    degradedThreshold: rule.degraded_threshold > 0 ? String(rule.degraded_threshold) : '',
    targetGroups: targets.groups,
    targetTemplates: targets.templates,
    targetAccounts: targets.accounts,
  }
}

function selectedOf(form: RuleForm, dim: TargetDimension): number[] {
  if (dim === 'groups') return form.targetGroups
  if (dim === 'templates') return form.targetTemplates
  return form.targetAccounts
}

function withSelected(form: RuleForm, dim: TargetDimension, ids: number[]): RuleForm {
  if (dim === 'groups') return { ...form, targetGroups: ids }
  if (dim === 'templates') return { ...form, targetTemplates: ids }
  return { ...form, targetAccounts: ids }
}

// toBody 是**唯一**的写面装配点（源码 tripwire probe-rule-targets.test.ts 钉住它的
// 三个键）：targets 走 targetsToBody（空维度省略键，不写 null——`{"groups":null}`
// 会被 DB 的 shape CHECK 判 false，落库是 500 不是 400）。
//
// kind 决定另外三个字段，判据与后端写面校验同源：
//   - expect_regex：只有 answer 形态有意义；其余形态后端 400 ⇒ 直接发空串；
//   - latency_budget_ms：latency 形态必填 ≥1，其余形态恒 0（DB CHECK 是双向等价）；
//   - degraded_threshold：answer 形态 1..100，其余形态恒 0（0010 的双向 CHECK）。
//     阈值是**规则级**输入：同一账号在两条 answer 规则下可以有两个降智结论，
//     所以它必须随规则发出，而不是靠前端某个全局常量。
function toBody(form: RuleForm): ProbeRuleInput {
  const interval = Number.parseInt(form.intervalS, 10)
  const budget = Number.parseInt(form.latencyBudgetMs, 10)
  const budgetRequired = latencyBudgetRequired(form.kind)
  const threshold = Number.parseInt(form.degradedThreshold, 10)
  const thresholdRequired = degradedThresholdRequired(form.kind)
  return {
    name: form.name.trim(),
    model: form.model.trim(),
    prompt: form.prompt,
    expect_regex: expectRegexAllowed(form.kind) ? form.expectRegex : '',
    interval_s: Number.isFinite(interval) ? interval : undefined,
    enabled: form.enabled,
    format: form.format,
    kind: form.kind,
    latency_budget_ms: budgetRequired && Number.isFinite(budget) ? budget : 0,
    degraded_threshold: thresholdRequired && Number.isFinite(threshold) ? threshold : 0,
    targets: targetsToBody({
      groups: form.targetGroups,
      templates: form.targetTemplates,
      accounts: form.targetAccounts,
    }),
  }
}

// 三维目标多选（替换语义）：选项来自列表查询，**已选但不在列表里**的 id 单独成
// chip 保留——回填必须无损（规则可以引用超出列表范围/已软删的 id，后端把它报成
// unmatched，而不是让「编辑并保存」把它们静默丢掉）。
function TargetPicker({ label, hint, options, value, onChange, loading, emptyText }: {
  label: string
  hint: string
  options: { id: number; name: string }[]
  value: number[]
  onChange: (ids: number[]) => void
  loading: boolean
  emptyText: string
}) {
  const { t } = useTranslation()
  const toggle = (id: number) => onChange(value.includes(id) ? value.filter((x) => x !== id) : [...value, id])
  const known = new Set(options.map((o) => o.id))
  const stale = value.filter((id) => !known.has(id))
  return (
    <div className="space-y-1">
      <Label>{label}</Label>
      {loading ? (
        <Skeleton className="h-16 w-full" />
      ) : options.length === 0 ? (
        <p className="text-xs text-muted-foreground">{emptyText}</p>
      ) : (
        <ScrollArea className="max-h-32 rounded-lg border p-2">
          <div className="space-y-1">
            {options.map((o) => (
              <label
                key={o.id}
                className="flex cursor-pointer items-center gap-2.5 rounded-md px-2 py-1 hover:bg-muted"
              >
                <Checkbox checked={value.includes(o.id)} onCheckedChange={() => toggle(o.id)} />
                <span className="flex-1 truncate text-sm">{o.name}</span>
                <span className="text-xs text-muted-foreground">#{o.id}</span>
              </label>
            ))}
          </div>
        </ScrollArea>
      )}
      {stale.length > 0 && (
        <div className="flex flex-wrap items-center gap-1 text-xs text-muted-foreground">
          <span>{t('probeRules.targets.staleSelected')}</span>
          {stale.map((id) => (
            <Badge
              key={id}
              variant="outline"
              className="cursor-pointer font-mono"
              title={t('probeRules.targets.removeStale')}
              onClick={() => toggle(id)}
            >
              #{id}
            </Badge>
          ))}
        </div>
      )}
      <p className="text-xs text-muted-foreground">{hint}</p>
    </div>
  )
}

export default function ProbeRules() {
  const { t } = useTranslation()
  const qc = useQueryClient()

  // —— 表单 / 删除 / 测试（状态先于查询：`enabled: dialogOpen` 要用它）——
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editing, setEditing] = useState<ProbeRule | null>(null)
  const [form, setForm] = useState<RuleForm>(emptyForm())
  const [deleting, setDeleting] = useState<ProbeRule | null>(null)
  const [runResult, setRunResult] = useState<ProbeRuleRunResult | null>(null)
  const [runError, setRunError] = useState<string | null>(null)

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
  // 三维目标下拉的数据源。分组与账号页**同一个 query key**（共享缓存、不新增请求）；
  // 模板/账号各自一条列表查询（limit 取后端 ClampLimit 上限 200，超出范围的选择由
  // TargetPicker 的 stale chip 兜住，不会静默丢 id）。
  const groupsQ = useQuery({ queryKey: ['groups'], queryFn: () => api.listGroups({ limit: 100 }) })
  // 模板/账号列表**只在对话框打开时**拉：这是观测面，进来只为看格子，不该顺手拖
  // 200 行账号。`enabled: dialogOpen` 不改变缓存语义（关闭不丢已拉到的结果）。
  const templatesQ = useQuery({
    queryKey: ['templates'],
    queryFn: () => api.listTemplates({ limit: 100 }),
    enabled: dialogOpen,
  })
  const accountsQ = useQuery({
    queryKey: ['accounts', 'probe-targets'],
    queryFn: () => api.listAccounts({ limit: 200 }),
    enabled: dialogOpen,
  })
  const rules = rulesQuery.data?.items ?? []
  const states = statesQuery.data?.items ?? []
  const groups: Group[] = groupsQ.data?.rows ?? []
  const templates: Template[] = templatesQ.data?.rows ?? []
  const accounts: Account[] = accountsQ.data?.rows ?? []
  const gridRows = useMemo(() => groupStatesByAccount(states), [states])
  const degradedCount = countDegraded(states)
  // 截断占比是**规则健康度**指标（不是账号健康度）：持续偏高说明 prompt 让模型
  // 输出过长，应改 prompt 而不是怀疑账号（spec §6）。
  const truncatedShare = truncationShare(states)

  // 三个列表的 id 在契约里都是可选（生成物的 `ID?: number`），统一过滤掉缺失/非正的项：
  // 0 不是合法 id，允许它进选择器就等于让保存必然 400。
  const asOptions = (rows: { ID?: number; Name?: string }[]): { id: number; name: string }[] =>
    rows.flatMap((row) => {
      const id = row.ID
      if (id == null || id <= 0) return []
      return [{ id, name: row.Name ?? `#${id}` }]
    })
  const targetOptions: Record<TargetDimension, { id: number; name: string }[]> = {
    groups: asOptions(groups),
    templates: asOptions(templates),
    accounts: asOptions(accounts),
  }
  const targetLoading: Record<TargetDimension, boolean> = {
    groups: groupsQ.isPending,
    templates: templatesQ.isPending,
    accounts: accountsQ.isPending,
  }
  const targetEmptyText: Record<TargetDimension, string> = {
    groups: t('probeRules.targets.noOptions'),
    templates: t('probeRules.targets.noOptions'),
    accounts: t('probeRules.targets.noOptions'),
  }

  // 表单派生判据（全部来自 lib 的纯函数/契约常量，组件不自己算阈值）：
  //   targetsEmpty   三维皆空 = 全部账号（必须显式告诉用户）；
  //   budgetInvalid  latency 形态的预算必须 ≥1（其余形态字段被禁用并发 0）；
  //   thresholdInvalid answer 形态的降智阈值必须是 1..100 的整数（其余形态禁用并发 0）；
  //   formValid      后端还会拒 prompt 为空 / 间隔 <60，这里先拦掉明显不可提交的。
  const targetsEmpty = targetsAreEmpty({
    groups: form.targetGroups,
    templates: form.targetTemplates,
    accounts: form.targetAccounts,
  })
  const budgetInvalid =
    latencyBudgetRequired(form.kind) && !(Number.parseInt(form.latencyBudgetMs, 10) >= 1)
  const thresholdInvalid = degradedThresholdInvalid(form.kind, form.degradedThreshold)
  const intervalS = Number.parseInt(form.intervalS, 10)
  const formValid =
    form.name.trim() !== '' &&
    form.model.trim() !== '' &&
    form.prompt.trim() !== '' &&
    !budgetInvalid &&
    !thresholdInvalid &&
    Number.isFinite(intervalS) &&
    intervalS >= 60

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

  const fmtIDs = (ids: number[]) => ids.map((id) => `#${id}`).join(', ')

  // 目标摘要：命中维度用 badge，unmatched 用警示色 + 完整 title 说明。
  // `targets_corrupt` 先判——它同样返回 `targets: {}`，若先判空就会把脏值显示成
  // 「全部账号」（fail-open 的展示版）。
  const renderTargets = (rule: ProbeRule) => {
    if (rule.targets_corrupt) {
      return (
        <span className="text-xs text-amber-600 dark:text-amber-400" title={t('probeRules.targets.corruptHint')}>
          {t('probeRules.targets.corrupt')}
        </span>
      )
    }
    const summary = rule.target_summary
    const unmatched = unmatchedTotal(summary)
    const unmatchedText = TARGET_DIMENSIONS.map((dim) => {
      const ids = unmatchedRefs(summary, dim)
      return ids.length === 0 ? '' : `${t(TARGET_DIMENSION_LABEL_KEY[dim])} ${fmtIDs(ids)}`
    })
      .filter(Boolean)
      .join(' · ')
    return (
      <div className="space-y-0.5 text-xs">
        {targetsAreEmpty(rule.targets) ? (
          <span className="text-muted-foreground">{t('probeRules.targets.all')}</span>
        ) : (
          <div className="flex flex-wrap gap-1">
            {TARGET_DIMENSIONS.map((dim) => {
              const ids = matchedRefs(summary, dim)
              if (ids.length === 0) return null
              return (
                <Badge key={dim} variant="secondary" className="font-mono">
                  {t(TARGET_DIMENSION_LABEL_KEY[dim])} {fmtIDs(ids)}
                </Badge>
              )
            })}
          </div>
        )}
        <div className="text-muted-foreground">
          {summary?.resolved_accounts == null
            ? t('probeRules.targets.resolvedUnknown')
            : t('probeRules.targets.resolved', { count: summary.resolved_accounts })}
        </div>
        {unmatched > 0 && (
          <div className="text-amber-600 dark:text-amber-400" title={t('probeRules.targets.unmatchedHint')}>
            {t('probeRules.targets.unmatched', { refs: unmatchedText })}
          </div>
        )}
      </div>
    )
  }

  // 观测事实（`probed_at` 可空：遗留行 / 从未真探过）。mutation 里的 `null` 与
  // 「解析不出来」都映射到「尚未探测」——那是这两个位在展示面上唯一有意义的读法。
  //
  // 明细串的每一段都带**事实列名**（error_class / latency / status_code /
  // preview_truncated / probed_at）：只给值不给名，读者无法判断「12ms」是时延还是
  // 别的什么。0011 之后状态格里没有 outcome/reason，事实就是结论的全部依据。
  const renderFacts = (cell: ProbeRuleState) => {
    const age = relativeAge(cell.probed_at)
    const ageText = age === null ? t('probeRules.grid.neverProbed') : t(RELATIVE_AGE_LABEL_KEY[age.unit], { count: age.count })
    const detail = [
      cell.error_class ? `${t('probeRules.grid.facts.errorClass')} ${cell.error_class}` : '',
      cell.latency_ms > 0 ? `${t('probeRules.grid.facts.latency')} ${cell.latency_ms}ms` : '',
      cell.status_code > 0 ? `${t('probeRules.grid.facts.statusCode')} ${cell.status_code}` : '',
      cell.preview_truncated ? t('probeRules.grid.facts.previewTruncated') : '',
      cell.probed_at
        ? `${t('probeRules.grid.facts.probedAt')} ${formatDateTime(cell.probed_at)}`
        : '',
    ]
      .filter(Boolean)
      .join(' · ')
    return (
      <div className="flex flex-col items-center gap-1">
        <div className="flex items-center gap-1 text-[10px]">
          <span className={conditionStatusClass(cell.availability_status)} title={t('probeRules.grid.availabilityHint')}>
            {t('probeRules.grid.availability')} · {t(CONDITION_STATUS_LABEL_KEY[cell.availability_status])}
          </span>
          <span className={conditionStatusClass(cell.assertion_status)} title={t('probeRules.grid.assertionHint')}>
            {t('probeRules.grid.assertion')} · {t(CONDITION_STATUS_LABEL_KEY[cell.assertion_status])}
          </span>
        </div>
        <span className="text-[10px] text-muted-foreground" title={detail || t('probeRules.grid.probedAtHint')}>
          {ageText}
        </span>
      </div>
    )
  }

  // 测试回执的判定旁注：**只读事实** + 服务端派生的 `degraded`（`ProbeRuleVerdict`
  // 里已经没有 outcome/reason）。这里不做任何结论推导——尤其不比较
  // consecutive_answer_failures（阈值随规则配置，复制它就是第二真值源）。
  const renderVerdictFacts = (result: ProbeRuleRunResult) => {
    const v = result.verdict
    const status = (s: ProbeConditionStatus | undefined) => t(CONDITION_STATUS_LABEL_KEY[s ?? 'unknown'])
    const yesNo = (b: boolean | undefined) => (b ? t('probeRules.verdict.yes') : t('probeRules.verdict.no'))
    return (
      <div className="space-y-1 text-xs">
        <div>
          {t('probeRules.verdict.availability')}:{' '}
          <span className="font-mono">{status(v?.availability_status)}</span>
          {' · '}
          {t('probeRules.verdict.assertion')}:{' '}
          <span className="font-mono">{status(v?.assertion_status)}</span>
        </div>
        <div>
          {t('probeRules.verdict.degraded')}: <span className="font-mono">{yesNo(v?.degraded)}</span>
          {' · '}
          {t('probeRules.verdict.previewTruncated')}:{' '}
          <span className="font-mono">{yesNo(v?.preview_truncated)}</span>
        </div>
        <div>
          {t('probeRules.verdict.failures')}: {v?.consecutive_failures ?? 0} (
          {t('probeRules.verdict.answerFailures')}: {v?.consecutive_answer_failures ?? 0})
        </div>
        <div>
          {t('probeRules.verdict.httpStatus')}:{' '}
          <span className="font-mono">{v?.status_code ?? result.test?.http_status ?? 0}</span>
          {' · '}
          {t('probeRules.verdict.latency')}:{' '}
          <span className="font-mono">{v?.latency_ms ?? result.test?.latency_ms ?? 0}ms</span>
        </div>
        <div>
          {t('probeRules.verdict.errorClass')}:{' '}
          <span className="font-mono">{v?.error_class || t('probeRules.verdict.emptyErrorClass')}</span>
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
            {(result.test?.response.body ?? '').slice(0, 800) || t('probeRules.verdict.emptyBody')}
          </span>
          {(result.test?.response.body?.length ?? 0) > 800 && (
            <span className="text-muted-foreground"> …</span>
          )}
        </div>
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
            {/* 分子/分母必须写出来：占比是**规则健康度**（prompt 让模型输出过长），
                不是账号健康度；读成「账号有问题」会让人去查错对象。 */}
            <p className="text-xs text-muted-foreground">{t('probeRules.summary.truncatedHint')}</p>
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
                  <TableHead>{t('probeRules.columns.targets')}</TableHead>
                  <TableHead>{t('probeRules.columns.enabled')}</TableHead>
                  <TableHead className="text-right">{t('probeRules.columns.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {rules.map((rule) => (
                  <TableRow key={rule.id}>
                    <TableCell className="font-medium">
                      {rule.name}
                      <div className="flex flex-wrap gap-1 pt-1">
                        <Badge variant="outline" className="font-mono text-[10px]">{rule.format}</Badge>
                        <Badge variant="outline" className="text-[10px]">{t(KIND_LABEL_KEY[rule.kind])}</Badge>
                      </div>
                    </TableCell>
                    <TableCell className="font-mono text-xs">{rule.model}</TableCell>
                    <TableCell>{rule.interval_s}s</TableCell>
                    <TableCell>{renderTargets(rule)}</TableCell>
                    <TableCell>
                      <span className={cn('text-xs', rule.enabled ? 'text-emerald-600' : 'text-muted-foreground')}>
                        {rule.enabled ? t('probeRules.enabled') : t('probeRules.disabled')}
                      </span>
                    </TableCell>
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        {/* 脏值规则的行为面是 400（fail-closed），禁用按钮而不是让用户点了才看到错。 */}
                        <Button
                          variant="ghost"
                          size="icon"
                          title={rule.targets_corrupt ? t('probeRules.targets.corruptHint') : t('probeRules.run')}
                          disabled={runOnce.isPending || rule.targets_corrupt}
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
          {/* tone 判据写在页面上：格子的颜色是判据的可见结果，解释放在别处等于让
              读者自己从颜色反推口径（而口径已经不含 outcome/reason）。 */}
          <p className="text-xs text-muted-foreground">{t('probeRules.grid.toneHint')}</p>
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
                        // tone 只看**事实**（assertion_status + preview_truncated）与
                        // 后端派生的 degraded：0011 之后状态格里没有 outcome/reason，
                        // 前端也不在这里复算判据（不比较 consecutive_answer_failures）。
                        const tone = cellTone(cell)
                        return (
                          <TableCell key={rule.id} className="text-center align-top">
                            <div className="flex flex-col items-center gap-1">
                              <span
                                className={cn('inline-block rounded px-2 py-1 text-xs', cellToneClass(tone))}
                                title={[cell.error_class, cell.degraded ? t('probeConditions.degraded') : '']
                                  .filter(Boolean)
                                  .join(' · ')}
                              >
                                {t(CELL_TONE_KEY[tone])}
                              </span>
                              {/* 降智徽标：`degraded` 是**服务端派生**值（按该行所属规则的
                                  degraded_threshold 算、从不落库），前端只读不推。 */}
                              {cell.degraded && (
                                <Badge variant="destructive" className="text-[10px]">
                                  {t('probeConditions.degraded')}
                                </Badge>
                              )}
                              {renderFacts(cell)}
                            </div>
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
              renderVerdictFacts(runResult)
            )}
          </AlertDescription>
        </Alert>
      )}

      {/* —— 建/改对话框 —— */}
      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent className="grid-rows-[auto_minmax(0,1fr)_auto] overflow-hidden sm:max-w-2xl">
          <DialogHeader>
            <DialogTitle>{editing ? t('probeRules.editRule') : t('probeRules.newRule')}</DialogTitle>
            <DialogDescription>{t('probeRules.dialogDescription')}</DialogDescription>
          </DialogHeader>
          <ScrollArea className="min-h-0 gap-3 pr-2">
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
              <div className="grid gap-3 sm:grid-cols-3">
                <div className="space-y-1">
                  <Label htmlFor="probe-format">{t('probeRules.fields.format')}</Label>
                  {/* 格式选项是 wire 值本身（与账号测试弹窗同一惯例）：没有可翻译的
                      文案歧义，多一层 key 只会让「选中了哪个 wire 值」更难读。 */}
                  <Select
                    items={Object.fromEntries(PROBE_RULE_FORMATS.map((f) => [f, f]))}
                    value={form.format}
                    onValueChange={(v) => setForm((f) => ({ ...f, format: v as ProbeRuleFormat }))}
                  >
                    <SelectTrigger id="probe-format" className="w-full">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {PROBE_RULE_FORMATS.map((f) => (
                        <SelectItem key={f} value={f} label={f}>
                          {f}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
                <div className="space-y-1">
                  <Label htmlFor="probe-kind">{t('probeRules.fields.kind')}</Label>
                  <Select
                    items={Object.fromEntries(PROBE_RULE_KINDS.map((k) => [k, t(KIND_LABEL_KEY[k])]))}
                    value={form.kind}
                    onValueChange={(v) => setForm((f) => ({ ...f, kind: v as ProbeRuleKind }))}
                  >
                    <SelectTrigger id="probe-kind" className="w-full">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {PROBE_RULE_KINDS.map((k) => (
                        <SelectItem key={k} value={k} label={t(KIND_LABEL_KEY[k])}>
                          {t(KIND_LABEL_KEY[k])}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <p className="text-xs text-muted-foreground">{t('probeRules.fields.kindHint')}</p>
                </div>
                <div className="space-y-1">
                  <Label htmlFor="probe-threshold">{t('probeRules.fields.degradedThreshold')}</Label>
                  <Input
                    id="probe-threshold"
                    type="number"
                    min={MIN_DEGRADED_THRESHOLD}
                    max={MAX_DEGRADED_THRESHOLD}
                    value={form.degradedThreshold}
                    // 非 answer 形态**禁用并清零**：0010 的 CHECK 是双向等价
                    // （answer 1..100、其余必须 0），留一个非零值就是保存即 400。
                    disabled={!degradedThresholdRequired(form.kind)}
                    placeholder={
                      degradedThresholdRequired(form.kind) ? String(DEFAULT_DEGRADED_THRESHOLD) : '—'
                    }
                    onChange={(e) => setForm((f) => ({ ...f, degradedThreshold: e.target.value }))}
                  />
                  <p className="text-xs text-muted-foreground">{t('probeRules.fields.degradedThresholdHint')}</p>
                  {thresholdInvalid && (
                    <p className="text-xs text-destructive">{t('probeRules.fields.degradedThresholdInvalid')}</p>
                  )}
                </div>
                <div className="space-y-1">
                  <Label htmlFor="probe-budget">{t('probeRules.fields.latencyBudget')}</Label>
                  <Input
                    id="probe-budget"
                    type="number"
                    min={1}
                    value={form.latencyBudgetMs}
                    // 非 latency 形态**禁用并清零**：DB CHECK 是双向等价，留一个非零值
                    // 就是保存即 400（不是「被忽略」）。
                    disabled={!latencyBudgetRequired(form.kind)}
                    placeholder={latencyBudgetRequired(form.kind) ? '2000' : '—'}
                    onChange={(e) => setForm((f) => ({ ...f, latencyBudgetMs: e.target.value }))}
                  />
                  <p className="text-xs text-muted-foreground">{t('probeRules.fields.latencyBudgetHint')}</p>
                  {budgetInvalid && (
                    <p className="text-xs text-destructive">{t('probeRules.fields.latencyBudgetRequired')}</p>
                  )}
                </div>
              </div>

              {/* 三维目标（维度内 OR、维度间 AND）。三维皆空 = 全部账号——这一点必须
                  显式说明：没有这句话，「什么都没选」会被读成「三个维度都没限制」的
                  反面（即「不探任何账号」）。 */}
              <div className="space-y-2 rounded-lg border p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <Label>{t('probeRules.columns.targets')}</Label>
                  {targetsEmpty && <Badge variant="secondary">{t('probeRules.targets.all')}</Badge>}
                </div>
                <p className="text-xs text-muted-foreground">{t('probeRules.targets.dimensionHint')}</p>
                {targetsEmpty && (
                  <Alert>
                    <AlertDescription>{t('probeRules.targets.allHint')}</AlertDescription>
                  </Alert>
                )}
                {TARGET_DIMENSIONS.map((dim) => (
                  <TargetPicker
                    key={dim}
                    label={t(TARGET_DIMENSION_LABEL_KEY[dim])}
                    hint={t('probeRules.targets.pickerHint')}
                    options={targetOptions[dim]}
                    value={selectedOf(form, dim)}
                    onChange={(ids) => setForm((f) => withSelected(f, dim, ids))}
                    loading={targetLoading[dim]}
                    emptyText={targetEmptyText[dim]}
                  />
                ))}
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
                  // 非 answer 形态后端直接 400（expect_regex 必须为空）⇒ 禁用而不是
                  // 让用户填完再被拒。
                  disabled={!expectRegexAllowed(form.kind)}
                  onChange={(e) => setForm((f) => ({ ...f, expectRegex: e.target.value }))}
                />
                <p className="text-xs text-muted-foreground">
                  {expectRegexAllowed(form.kind)
                    ? t('probeRules.fields.expectRegexHint')
                    : t('probeRules.fields.expectRegexDisabled')}
                </p>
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
              {save.isError && (
                <Alert variant="destructive">
                  <AlertDescription>{(save.error as Error).message}</AlertDescription>
                </Alert>
              )}
            </div>
          </ScrollArea>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDialogOpen(false)}>
              {t('common.cancel')}
            </Button>
            <Button disabled={save.isPending || !formValid} onClick={() => save.mutate(form)}>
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
