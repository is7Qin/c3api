// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useMemo, useState } from 'react'
import { keepPreviousData, useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { Plus, Pencil, Play, Trash2, Activity } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { Pagination } from '@/components/pagination'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Combobox, ComboboxContent, ComboboxEmpty, ComboboxInput, ComboboxItem, ComboboxList } from '@/components/ui/combobox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Textarea } from '@/components/ui/textarea'
import { formatDateTime } from '@/components/fmt'
import { probeBodyPreview, probeEchoPreview } from '@/lib/account-test'
import { useDebounced } from '@/lib/use-debounced'
import { cn } from '@/lib/utils'
import type { components } from '@/lib/api/schema'
import {
  ACCOUNT_STATUS_LABEL_KEY,
  CONDITION_STATUS_LABEL_KEY,
  PROBE_LABEL_FACT_HINT_KEY,
  PROBE_LABEL_FACT_LABEL_KEY,
  PROBE_LABEL_FACTS,
  PROBE_RULE_FORMATS,
  PROBE_RULE_KINDS,
  RELATIVE_AGE_LABEL_KEY,
  TARGET_DIMENSIONS,
  TARGET_DIMENSION_LABEL_KEY,
  addLabelRow,
  cellTone,
  cellToneClass,
  conditionStatusClass,
  expectRegexAllowed,
  groupStatesByAccount,
  labelEntries,
  labelFactInert,
  labelRowsInvalid,
  labelsToBody,
  labelsToRows,
  latencyBudgetRequired,
  matchedRefs,
  mergeTargetId,
  normalizeTargets,
  relativeAge,
  removeLabelRow,
  removeTargetId,
  ruleLabelEntries,
  seedLabelRows,
  targetDisplayName,
  targetPickerItems,
  targetsAreEmpty,
  targetsToBody,
  truncationShare,
  unmatchedRefs,
  unmatchedTotal,
  updateLabelRow,
  type ProbeConditionStatus,
  type ProbeLabelFact,
  type ProbeLabelRow,
  type ProbeRuleFormat,
  type ProbeRuleKind,
  type TargetCandidate,
  type TargetDimension,
} from '@/lib/probe-rule-grid'

type ProbeRule = components['schemas']['ProbeRule']
type ProbeRuleInput = components['schemas']['ProbeRuleInput']
type ProbeRuleState = components['schemas']['ProbeRuleState']
type ProbeRuleGridView = components['schemas']['ProbeRuleGridView']
type ProbeRuleRunResult = components['schemas']['ProbeRuleRunResult']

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
// spec probe-facts-only §4.3 / spec probe-labels-picker §4.5）：
// 规则列表 + 状态格矩阵。
//
// 这一页是**观测面**：格子只显示观测事实与结论，不提供「摘账号」「改路由」这类动作——
// 规则结论不进调度、不影响路由（spec 边界表第一条）。唯一的动作是「测试」，
// 它不落库、不推进状态机。
//
// 三条口径全部在 lib/probe-rule-grid.ts（纯函数 + 测试）：格子的颜色（只看事实
// assertion_status/preview_truncated，不自己比较阈值）、选择器三维的写面形状（空维度
// 省略键、去重升序）、以及 kind 对 labels / latency_budget_ms / expect_regex 的联动。
// 组件里只做布局——那是唯一无法被 node --test 钉住的部分，源码形状由
// probe-rule-grid.test.ts / probe-rule-targets.test.ts 兜住。
//
// label 是**旁注**：命中与未命中渲染成同一个 `key=value` chip，差别只在边框是否高亮。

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
  // 规则声明的 label（spec probe-labels-picker §4.2/§4.5）：编辑器的行模型在 lib 里
  // （一行 = 一个 key 的一条事实）。序列化/回填/校验全走 lib 的纯函数——组件不拼
  // wire 形状，也不判断哪条 label 成立。
  labels: ProbeLabelRow[]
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
    // 新建 answer 规则时预填一条**示例标签**（键/值 + 连续答错 3 次判据都填好）：
    // 服务端不种子（spec §4.4），用户不必先想 key/value 该怎么写。其它 kind 初值 `{}`。
    labels: seedLabelRows(DEFAULT_KIND),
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
    // 读面回填：`when` 的每条事实各占一行。`labels_corrupt` 的行服务端已返回 `{}`，
    // 回填成空编辑器即可（展示面另有黄字提示 + 禁用「测试」）。
    labels: labelsToRows(rule.labels),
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
// 三个 targets 键）：targets 走 targetsToBody（空维度省略键，不写 null——`{"groups":null}`
// 会被 DB 的 shape CHECK 判 false，落库是 500 不是 400）。
//
// kind 决定另外三个字段，判据与后端写面校验同源：
//   - expect_regex：只有 answer 形态有意义；其余形态后端 400 ⇒ 直接发空串；
//   - latency_budget_ms：latency 形态必填 ≥1，其余形态恒 0（DB CHECK 是双向等价）；
//   - labels：规则声明的 label 数据（`key → {value, when}`）。**没有**规则级阈值列
//     了——早期的那一列已随 0013 物理删除，它的语义就是一条 label 的
//     `when.min_consecutive_answer_failures`。序列化只做形状投影（同一个 key 的多行
//     合并成一条 spec），缺省 = `{}`（合法状态，服务端不种子）。
function toBody(form: RuleForm): ProbeRuleInput {
  const interval = Number.parseInt(form.intervalS, 10)
  const budget = Number.parseInt(form.latencyBudgetMs, 10)
  const budgetRequired = latencyBudgetRequired(form.kind)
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
    labels: labelsToBody(form.labels),
    targets: targetsToBody({
      groups: form.targetGroups,
      templates: form.targetTemplates,
      accounts: form.targetAccounts,
    }),
  }
}

// —— 选择器的数据源：**搜索即添加**（spec §4.5 第二段）——
//
// 候选走服务端 `name=` 模糊搜索（`limit: 20`，去掉了上一版的全量 100/100/200）；
// 名字回显走「候选 + 单查」写同一个 `id → name` 缓存，命中不了就回退 `#id`。
// 三个维度用同一对函数（切维度即切路径），避免三份平行实现。
const TARGET_SEARCH_LIMIT = 20
// 编辑态单查的上限（评审 M6）：三维 × 50 = 150 个并发单查在开窗瞬间打出去不可接受，
// 超出的部分直接显示 `#id`——名字是**装饰**，缺它不影响保存与探测。
const TARGET_LOOKUP_LIMIT = 20

function asCandidates(rows: { ID?: number; Name?: string }[]): TargetCandidate[] {
  return rows.flatMap((row) => {
    const id = row.ID
    if (id == null || id <= 0) return []
    return [{ id, name: row.Name ?? '' }]
  })
}

async function searchTargets(dim: TargetDimension, term: string): Promise<TargetCandidate[]> {
  const params = { name: term || undefined, limit: TARGET_SEARCH_LIMIT }
  if (dim === 'groups') return asCandidates((await api.listGroups(params)).rows)
  if (dim === 'templates') return asCandidates((await api.listTemplates(params)).rows)
  return asCandidates((await api.listAccounts(params)).rows)
}

async function fetchTargetName(dim: TargetDimension, id: number): Promise<TargetCandidate | null> {
  const row = dim === 'groups' ? await api.getGroup(id) : dim === 'templates' ? await api.getTemplate(id) : await api.getAccount(id)
  const [candidate] = asCandidates([row])
  return candidate ?? null
}

// 每维一个搜索框 + 候选列表 + 已选 chips（点按移除）。
//
// 三条实现约束（写进注释是因为它们都不是「显然」的）：
//   ① 复用**单选** `ui/combobox.tsx`：受控 API 是 `value`/`onValueChange`（不是
//      `selectedValue`），`value` 恒为 null——本组件把「选中」当作**命令**（append），
//      不是状态；base-ui 在单选模式下选中后会自动关闭并清空输入框，正好是
//      「加一条、继续搜下一条」。
//   ② 输入文本的唯一事实源是 base-ui 的 `onInputValueChange`（内部 state 会自己清空/
//      同步，我们只镜像它并 300ms 防抖出查询词）——自己拿 `value` 控制输入框会被内部
//      props 覆盖。
//   ③ 候选用 `autoHighlight`：回车选中的是**高亮项**，而合成项（「直接使用 id」）恒在
//      首位 ⇒「输入裸 id + 回车」即可添加，不需要先按方向键。
function TargetPicker({
  dimension,
  label,
  hint,
  value,
  onChange,
  dialogOpen,
  names,
}: {
  dimension: TargetDimension
  label: string
  hint: string
  value: number[]
  onChange: (ids: number[]) => void
  dialogOpen: boolean
  /** 页面级 `id → name` 缓存（每维一张：不同维度的 id 空间互相独立）。 */
  names: Map<number, string>
}) {
  const { t } = useTranslation()
  const [term, setTerm] = useState('')
  const [open, setOpen] = useState(false)
  const debounced = useDebounced(term, 300)
  const searchTerm = debounced.trim()
  // 空搜索词**不发请求**（`toQuery` 已过滤空串，这里连请求都不发）：选择器是
  // 「搜索即添加」，没有全量列表可翻。
  const canSearch = dialogOpen && searchTerm !== ''

  const candidatesQ = useQuery({
    queryKey: ['probe-target-search', dimension, { term: searchTerm }],
    queryFn: () => searchTargets(dimension, searchTerm),
    enabled: canSearch,
    placeholderData: keepPreviousData,
    staleTime: 60_000,
  })
  const candidates = candidatesQ.data ?? []

  // 已选且未命中缓存的 id：单查补名字。每维上限 TARGET_LOOKUP_LIMIT，`enabled` 绑
  // 对话框开合，`staleTime` ≥ 60s（重复开窗不重打）。
  const uncachedIDs = value.filter((id) => !names.has(id)).slice(0, TARGET_LOOKUP_LIMIT)
  const lookups = useQueries({
    queries: uncachedIDs.map((id) => ({
      queryKey: ['probe-target-name', dimension, id],
      queryFn: () => fetchTargetName(dimension, id),
      enabled: dialogOpen,
      staleTime: 60_000,
    })),
  })

  // 缓存写入放在渲染期（与 supplier-picker/logs 同款）：候选与单查结果都写同一张表，
  // 下一帧 chip 就能显示名字。**404/失败不写**——名字拿不到就显示 `#id`，绝不据此
  // 断言「已删除」（target_summary 不区分不存在/他人/已软删）。
  for (const c of candidates) names.set(c.id, c.name)
  for (const q of lookups) {
    if (q.data) names.set(q.data.id, q.data.name)
  }

  const items = targetPickerItems(term, candidates, value)
  const add = (raw: string) => {
    const id = Number.parseInt(raw, 10)
    if (!Number.isFinite(id) || id <= 0) return
    onChange(mergeTargetId(value, id))
  }

  return (
    <div className="space-y-1">
      <Label htmlFor={`probe-target-${dimension}`}>{label}</Label>
      {value.length > 0 && (
        <div className="flex flex-wrap gap-1">
          {value.map((id) => {
            const name = names.get(id)
            return (
              <Badge
                key={id}
                variant="outline"
                className="cursor-pointer font-mono"
                // 名字未知时给**中性**提示：不写「已删除/不存在」。
                title={name ? t('probeRules.targets.removeSelected') : t('probeRules.targets.nameUnknown')}
                onClick={() => onChange(removeTargetId(value, id))}
              >
                {targetDisplayName(name, id)}
              </Badge>
            )
          })}
        </div>
      )}
      <Combobox
        items={items.map((item) => item.value)}
        filter={() => true}
        autoHighlight
        // 受控 API 是 value/onValueChange（selectedValue 已被 base-ui Omit）。恒 null：
        // 选中是命令，不是持久状态——否则第二次点同一项不会触发回调。
        value={null}
        onValueChange={(next) => {
          if (next != null) add(String(next))
        }}
        onInputValueChange={(next) => setTerm(next)}
        itemToStringLabel={(v) => targetDisplayName(names.get(Number(v)), Number(v))}
        open={open}
        onOpenChange={setOpen}
      >
        <ComboboxInput
          id={`probe-target-${dimension}`}
          placeholder={t('probeRules.targets.searchPlaceholder')}
          autoComplete="none"
        />
        <ComboboxContent>
          {items.length === 0 && (
            <ComboboxEmpty>
              {searchTerm === '' ? t('probeRules.targets.searchEmpty') : t('probeRules.targets.noMatch')}
            </ComboboxEmpty>
          )}
          <ComboboxList>
            {items.map((item) => (
              <ComboboxItem key={item.value} value={item.value}>
                <span className="min-w-0 truncate">
                  {item.synthetic
                    ? t('probeRules.targets.useId', { id: item.value })
                    : targetDisplayName(item.name, Number(item.value))}
                </span>
                {!item.synthetic && (
                  <span className="ml-auto font-mono text-xs text-muted-foreground">#{item.value}</span>
                )}
              </ComboboxItem>
            ))}
          </ComboboxList>
        </ComboboxContent>
      </Combobox>
      <p className="text-xs text-muted-foreground">{hint}</p>
    </div>
  )
}

const EMPTY_GRID_ITEMS = [] as const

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
  const [gridPage, setGridPage] = useState<{ grid: ProbeRuleGridView; offset: number; limit: number }>({
    grid: 'current', offset: 0, limit: 20,
  })
  const statesQuery = useQuery({
    queryKey: ['probe-rule-states', gridPage],
    queryFn: () => api.listProbeRuleStates(gridPage),
    refetchInterval: gridPage.offset === 0 ? 15_000 : false,
  })
  const gridTotal = statesQuery.isSuccess ? statesQuery.data.total : undefined
  if (statesQuery.fetchStatus === 'idle' && gridTotal !== undefined && gridPage.offset > 0 && gridPage.offset >= gridTotal) {
    setGridPage({ ...gridPage, offset: 0 })
  }
  const rules = rulesQuery.data?.items ?? EMPTY_GRID_ITEMS
  const states = statesQuery.data?.items ?? EMPTY_GRID_ITEMS
  const gridRows = useMemo(() => groupStatesByAccount(states, rules), [states, rules])
  // 截断占比是**规则健康度**指标（不是账号健康度）：持续偏高说明 prompt 让模型
  // 输出过长，应改 prompt 而不是怀疑账号（spec §6）。
  const truncatedShare = statesQuery.isSuccess ? truncationShare(states) : null
  const gridViews = {
    current: t('probeRules.grid.current'),
    issues: t('probeRules.grid.issues'),
    disabled: t('status.disabled'),
    history: t('probeRules.grid.history'),
    all: t('probeRules.grid.all'),
  } satisfies Record<ProbeRuleGridView, string>

  // 选择器的 `id → name` 缓存（每维一张：不同维度的 id 空间互相独立）。放在页面级而
  // 不是 TargetPicker 内部：对话框关闭时子组件会被卸载，名字缓存若跟着走，每次开窗
  // 都会先闪一遍 `#id`。候选与单查结果都写这里（见 TargetPicker）。
  // 用 useState 的惰性初值持有（而不是 useRef）：ref 的 `.current` 不该在渲染期读
  // （oxlint `react(refs)`），而这张表必须在渲染期读——它是「已选 id 的名字」的唯一来源。
  const [nameCache] = useState<Record<TargetDimension, Map<number, string>>>(() => ({
    groups: new Map(),
    templates: new Map(),
    accounts: new Map(),
  }))

  // 表单派生判据（全部来自 lib 的纯函数/契约常量，组件不自己算阈值）：
  //   targetsEmpty   三维皆空 = 全部账号（必须显式告诉用户）；
  //   budgetInvalid  latency 形态的预算必须 ≥1（其余形态字段被禁用并发 0）；
  //   labelsInvalid  labels 编辑器的第一条不合法行（i18n key；null = 合法）；
  //   formValid      后端还会拒 prompt 为空 / 间隔 <60，这里先拦掉明显不可提交的。
  const targetsEmpty = targetsAreEmpty({
    groups: form.targetGroups,
    templates: form.targetTemplates,
    accounts: form.targetAccounts,
  })
  const budgetInvalid =
    latencyBudgetRequired(form.kind) && !(Number.parseInt(form.latencyBudgetMs, 10) >= 1)
  const labelsInvalid = labelRowsInvalid(form.labels)
  const intervalS = Number.parseInt(form.intervalS, 10)
  const formValid =
    form.name.trim() !== '' &&
    form.model.trim() !== '' &&
    form.prompt.trim() !== '' &&
    !budgetInvalid &&
    labelsInvalid === null &&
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

  if (rulesQuery.isLoading) {
    return (
      <div className="space-y-4">
        {heading}
        <Skeleton className="h-48 w-full" />
      </div>
    )
  }

  if (rulesQuery.isError) {
    const err = rulesQuery.error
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

  // 规则声明的 label（**数据**，不是前端认识的词表）：原样 `key=value` 渲染，开集——
  // 服务端将来新增的 label 不得在 UI 上静默消失。声明态用默认边框（这些是规则**写的**
  // 配置，不是「命中」），命中态才高亮（见状态格）。
  //
  // `labels_corrupt` 与 `targets_corrupt` 是**两个独立位**（成因与处置都不同），所以
  // 各判各的：库内 labels 无法解析时服务端返回 `{}` + 该位，行为面 400 ⇒ 这里显示
  // 黄字提示，并且「立即测试」按钮被禁用（见下面 actions 列）。
  const renderLabels = (rule: ProbeRule) => {
    if (rule.labels_corrupt) {
      return (
        <span className="text-xs text-amber-600 dark:text-amber-400" title={t('probeRules.labels.corruptHint')}>
          {t('probeRules.labels.corrupt')}
        </span>
      )
    }
    const entries = ruleLabelEntries(rule.labels)
    if (entries.length === 0) return null
    return (
      <div className="flex flex-wrap gap-1 pt-1">
        {entries.map((entry) => (
          <Badge
            key={entry.key}
            variant="outline"
            className="font-mono text-[10px]"
            title={t('probeRules.labels.ruleLabelHint')}
          >
            {entry.key}={entry.value}
          </Badge>
        ))}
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

  // 测试回执的判定旁注：**只读事实** + 服务端派生的 `labels`（`ProbeRuleVerdict`
  // 里已经没有 outcome/reason）。这里不做任何结论推导——尤其不比较
  // consecutive_answer_failures（阈值随规则声明，复制它就是第二真值源）。
  //
  // 例外：verdict 区保持**纯文本** `key=value`（D1 显式裁决）。这是紧凑的事实行，
  // 一列 label 一个 chip 会把「测试结果」挤成两行；这行也不承担命中/未命中的区分
  // ——`labels` 非空即命中，空列表另有 `emptyLabels` 文案。
  const renderVerdictFacts = (result: ProbeRuleRunResult) => {
    const v = result.verdict
    const status = (s: ProbeConditionStatus | undefined) => t(CONDITION_STATUS_LABEL_KEY[s ?? 'unknown'])
    const yesNo = (b: boolean | undefined) => (b ? t('probeRules.verdict.yes') : t('probeRules.verdict.no'))
    const verdictLabels = labelEntries(v?.labels)
    // 原文按承载解码后再截前 800 字符（纯函数在 lib/account-test.ts，与账号测试弹窗共用判据）。
    const bodyView = probeBodyPreview(result.test?.response)
    // 正文（判定面）的展示判据同样在 lib：`probeEchoPreview(result.test)` 同时给出
    // 空判据与**实际渲染的那串**，这里两个都消费它（`empty` 选文案、`text` 渲染）
    // ——单一判据，不在这里再读一次回执字段，也绝不用原文兜底。截断事实由既有
    // `verdict.previewTruncated` 行表达，不是第二位真值源。
    const echoView = probeEchoPreview(result.test)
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
          {/* 派生 label 是**开集**（词表由规则声明决定）：空 = 本次观测没有命中任何
              声明，是正常结果而不是缺失。 */}
          {t('probeRules.verdict.labels')}:{' '}
          <span className="font-mono">
            {verdictLabels.length === 0
              ? t('probeRules.verdict.emptyLabels')
              : verdictLabels.map((entry) => `${entry.key}=${entry.value}`).join(', ')}
          </span>
        </div>
        <div>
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
          {/* 正文 = 判定面：`result.test` 就是 AccountTestResult，`output_preview` 是
              `expect_regex` 唯一匹配的那份字节（同一次探测的 res 既喂判定又进回执，
              handler 只搬运，不二次抽取）。**完整**展示、不裁剪：正文被上层上限截断这件
              事由既有事实行 `verdict.previewTruncated` 表达，这里再裁一刀只会让「为什么
              没命中」无从解释。 */}
          {t('probeRules.verdict.outputPreview')}:{' '}
          <ScrollArea className="max-h-40">
            <pre className="whitespace-pre-wrap break-words rounded-md bg-muted/60 p-2 font-mono text-xs">
              {echoView.empty ? t('probeRules.verdict.emptyOutputPreview') : echoView.text}
            </pre>
          </ScrollArea>
        </div>
        <div className="break-all">
          {/* 原始响应**默认收起**（原生 <details>，仓库既有做法）：它是排障用的第二现场，
              判定面是上面那行正文。这里展示的是**解码后**的前 800 字符（判据与账号测试
              弹窗同源：lib/account-test.ts 的 probeBodyPreview）。base64 承载的文本
              （如无 Content-Type 的 SSE/JSON）解码后才可读；解不成 UTF-8 的二进制原文
              退回承载串并显式标注「Base64（二进制）」——否则操作者会把 base64 串当成
              上游原文。只展示前 800 字符：原文可能是 2 MiB（图片族 8 MiB），整个塞进
              DOM 会让页面卡死，而排障需要的只是开头那段。 */}
          <details className="rounded-md border border-border/50">
            <summary className="cursor-pointer select-none px-2 py-1 text-muted-foreground">
              {t('probeRules.verdict.body')}
            </summary>
            <div className="space-y-1 border-t p-2">
              {/* 二进制原文**必须**显式标注：不标注就等于把 base64 承载串当成上游原文。
                  这里用纯文本而不是徽标——verdict 区的不变量是「紧凑事实行、不引入
                  徽标」（probe-label-ui D1 例外，由 probe-rule-grid.test.ts 钉住）。 */}
              {bodyView.binary && (
                <div className="text-muted-foreground">{t('probeRules.verdict.bodyBase64')}</div>
              )}
              <span className="font-mono">{bodyView.text || t('probeRules.verdict.emptyBody')}</span>
              {bodyView.truncated && <span className="text-muted-foreground"> …</span>}
            </div>
          </details>
        </div>
      </div>
    )
  }

  return (
    <div className="space-y-6">
      {heading}

      {/* 摘要：规则数 + 输出被截断占比（后者是规则配置健康度）。刻意**没有**「命中某条
          label 的格数」这类卡片：label 是一等数据，不独占统计位。 */}
      <div className="grid gap-3 sm:grid-cols-2">
        <Card>
          <CardHeader className="pb-2">
            <CardDescription>{t('probeRules.summary.rules')}</CardDescription>
            <CardTitle className="text-2xl">{rules.length}</CardTitle>
          </CardHeader>
        </Card>
        <Card>
          <CardHeader className="pb-2">
            <CardDescription>{t('probeRules.summary.truncated')}</CardDescription>
            <CardTitle className="text-2xl">{truncatedShare === null ? '—' : `${(truncatedShare * 100).toFixed(0)}%`}</CardTitle>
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
                      {/* 规则声明的 label（数据面）：开集渲染，统一 `key=value` 与默认
                          边框；`labels_corrupt` 走黄字提示（与 targets_corrupt 各自
                          独立）。 */}
                      {renderLabels(rule)}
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
                        {/* 脏值规则的行为面是 400（fail-closed），禁用按钮而不是让用户点了才看到错。
                            targets 与 labels 是**两个独立位**，任一不可读都不能跑。 */}
                        <Button
                          variant="ghost"
                          size="icon"
                          title={
                            rule.targets_corrupt
                              ? t('probeRules.targets.corruptHint')
                              : rule.labels_corrupt
                                ? t('probeRules.labels.corruptHint')
                                : t('probeRules.run')
                          }
                          disabled={runOnce.isPending || rule.targets_corrupt || rule.labels_corrupt}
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
          <div className="flex flex-wrap items-center gap-2">
            <CardTitle className="flex items-center gap-2 text-base">
              <Activity className="h-4 w-4" />
              {t('probeRules.grid.title')}
            </CardTitle>
            <Select<ProbeRuleGridView>
              items={gridViews}
              value={gridPage.grid}
              onValueChange={grid => setGridPage({ ...gridPage, grid, offset: 0 })}
            >
              <SelectTrigger size="sm" aria-label={t('probeRules.grid.view')}><SelectValue /></SelectTrigger>
              <SelectContent>
                {Object.entries(gridViews).map(([value, label]) => (
                  <SelectItem key={value} value={value} label={label}>{label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
            {gridTotal !== undefined && (
              <span className="text-sm text-muted-foreground tabular-nums">{t('probeRules.grid.accounts', { total: gridTotal })}</span>
            )}
            <Button variant="outline" size="sm" className="ml-auto" disabled={statesQuery.isFetching} onClick={() => void statesQuery.refetch()}>
              {statesQuery.isError ? t('probeRules.grid.retry') : t('probeRules.grid.refresh')}
            </Button>
          </div>
          <CardDescription>{t('probeRules.grid.subtitle')}</CardDescription>
          {/* tone 判据写在页面上：格子的颜色是判据的可见结果，解释放在别处等于让
              读者自己从颜色反推口径（而口径已经不含 outcome/reason）。 */}
          <p className="text-xs text-muted-foreground">{t('probeRules.grid.toneHint')}</p>
        </CardHeader>
        <CardContent className="min-w-0">
          {gridTotal !== undefined && gridTotal > 0 && (
            <Pagination
              total={gridTotal}
              limit={gridPage.limit}
              offset={gridPage.offset}
              pageSizes={[10, 20, 50, 100]}
              onOffsetChange={offset => setGridPage({ ...gridPage, offset })}
              onLimitChange={limit => setGridPage({ ...gridPage, limit, offset: 0 })}
            />
          )}
          {statesQuery.isPending ? (
            <p role="status" className="py-8 text-center text-sm text-muted-foreground">{t('common.loading')}</p>
          ) : statesQuery.isError ? (
            <Alert variant="destructive"><AlertTitle>{t('probeRules.grid.loadFailed')}</AlertTitle></Alert>
          ) : states.length === 0 ? (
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
                  {[...gridRows.entries()].map(([accountID, { name, status, cells }]) => (
                    <TableRow key={accountID}>
                      <TableCell className="text-xs align-top">
                        <div className="flex flex-col items-start gap-1">
                          <span>{name || `#${accountID}`}</span>
                          {status && <Badge variant={status === 'failed' ? 'destructive' : 'outline'}>{t(ACCOUNT_STATUS_LABEL_KEY[status])}</Badge>}
                        </div>
                      </TableCell>
                      {rules.map((rule) => {
                        const cell = cells.get(rule.id)
                        if (!cell) {
                          return (
                            <TableCell key={rule.id} className="text-center">
                              <span className="text-xs text-muted-foreground">{t('probeRules.grid.noState')}</span>
                            </TableCell>
                          )
                        }
                        // tone 只看**事实**（assertion_status + preview_truncated）：
                        // 状态格里没有 outcome/reason，也没有任何 label 判据——一条命中
                        // label 的格子仍然按事实取色（本轮没测出来就是琥珀）。前端不在
                        // 这里复算判据（不比较 consecutive_answer_failures）。
                        const tone = cellTone(cell)
                        const cellLabels = cell.historical ? [] : labelEntries(cell.labels)
                        return (
                          <TableCell key={rule.id} className="text-center align-top">
                            <div className="flex flex-col items-center gap-1">
                              {cell.historical && <Badge variant="secondary">{t('probeRules.grid.historical')}</Badge>}
                              <span
                                className={cn('inline-block rounded px-2 py-1 text-xs', cellToneClass(tone))}
                                title={[
                                  cell.error_class,
                                  ...cellLabels.map((entry) => `${entry.key}=${entry.value}`),
                                ]
                                  .filter(Boolean)
                                  .join(' · ')}
                              >
                                {t(CELL_TONE_KEY[tone])}
                              </span>
                              {/* 派生 label 徽标（**开集**：词表由规则声明决定，前端原样
                                  渲染）。全部走同一个 `key=value` chip；命中只体现在高亮
                                  边框上——命中与未命中的颜色相同（D1）。 */}
                              {cellLabels.map((entry) => (
                                <Badge
                                  key={entry.key}
                                  variant="outline"
                                  className="border-foreground/40 font-mono text-[10px]"
                                  title={`${entry.key}=${entry.value}`}
                                >
                                  {entry.key}={entry.value}
                                </Badge>
                              ))}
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

              {/* —— labels 编辑器（spec probe-labels-picker §4.5）：一行 = 一个 label key 的
                  一条事实（key / value / 事实下拉 / 阈值）。label 是**规则声明的数据**：
                  前端不认识任何 label 字面量（除了种子初值），新增 label 不需要改代码。
                  三条口径：
                    · `when` 的 1..3 条事实由「同 key 的多行」表达，序列化时按 key 合并；
                    · 非 answer kind 下 `min_consecutive_answer_failures` 置灰并提示
                      「只对 answer 规则生效」——**仅 UI 引导**（服务端不禁止）；
                    · 校验只镜像 §4.2 的文法与阈值 ≥1，判定永远在服务端。 */}
              <div className="space-y-2 rounded-lg border p-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <Label>{t('probeRules.labels.title')}</Label>
                  <Button
                    variant="outline"
                    size="sm"
                    onClick={() => setForm((f) => ({ ...f, labels: addLabelRow(f.labels) }))}
                  >
                    <Plus className="mr-1 h-3 w-3" />
                    {t('probeRules.labels.add')}
                  </Button>
                </div>
                <p className="text-xs text-muted-foreground">{t('probeRules.labels.hint')}</p>
                {form.labels.length === 0 ? (
                  <p className="text-xs text-muted-foreground">{t('probeRules.labels.empty')}</p>
                ) : (
                  <div className="space-y-2">
                    {form.labels.map((row, index) => {
                      const inert = labelFactInert(form.kind, row.fact)
                      return (
                        <div key={index} className="space-y-1 rounded-md border p-2">
                          <div className="grid gap-2 sm:grid-cols-2">
                            <Input
                              aria-label={t('probeRules.labels.key')}
                              placeholder={t('probeRules.labels.keyPlaceholder')}
                              maxLength={64}
                              value={row.key}
                              onChange={(e) =>
                                setForm((f) => ({ ...f, labels: updateLabelRow(f.labels, index, { key: e.target.value }) }))
                              }
                            />
                            <Input
                              aria-label={t('probeRules.labels.value')}
                              placeholder={t('probeRules.labels.valuePlaceholder')}
                              maxLength={32}
                              value={row.value}
                              onChange={(e) =>
                                setForm((f) => ({ ...f, labels: updateLabelRow(f.labels, index, { value: e.target.value }) }))
                              }
                            />
                          </div>
                          <div className="grid items-start gap-2 sm:grid-cols-[1fr_7rem_auto]">
                            <Select
                              items={Object.fromEntries(
                                PROBE_LABEL_FACTS.map((fact) => [fact, t(PROBE_LABEL_FACT_LABEL_KEY[fact])]),
                              )}
                              value={row.fact}
                              onValueChange={(v) =>
                                setForm((f) => ({
                                  ...f,
                                  labels: updateLabelRow(f.labels, index, { fact: v as ProbeLabelFact }),
                                }))
                              }
                            >
                              <SelectTrigger className="w-full" aria-label={t('probeRules.labels.fact')}>
                                <SelectValue />
                              </SelectTrigger>
                              <SelectContent>
                                {PROBE_LABEL_FACTS.map((fact) => (
                                  <SelectItem
                                    key={fact}
                                    value={fact}
                                    label={t(PROBE_LABEL_FACT_LABEL_KEY[fact])}
                                    // 「合法但永不命中」的哑弹在 UI 上可见（§11 U3）：
                                    // 置灰而不是让用户配完才发现它不会触发。
                                    disabled={labelFactInert(form.kind, fact)}
                                  >
                                    {t(PROBE_LABEL_FACT_LABEL_KEY[fact])}
                                  </SelectItem>
                                ))}
                              </SelectContent>
                            </Select>
                            <Input
                              aria-label={t('probeRules.labels.threshold')}
                              type="number"
                              // 值域下限直接写在表单里（§4.5）：不再有跨语言的数字契约。
                              min={1}
                              value={row.threshold}
                              onChange={(e) =>
                                setForm((f) => ({ ...f, labels: updateLabelRow(f.labels, index, { threshold: e.target.value }) }))
                              }
                            />
                            <Button
                              variant="ghost"
                              size="icon"
                              title={t('probeRules.labels.remove')}
                              onClick={() => setForm((f) => ({ ...f, labels: removeLabelRow(f.labels, index) }))}
                            >
                              <Trash2 className="h-4 w-4" />
                            </Button>
                          </div>
                          <p className="text-xs text-muted-foreground">{t(PROBE_LABEL_FACT_HINT_KEY[row.fact])}</p>
                          {inert && (
                            <p className="text-xs text-amber-600 dark:text-amber-400">
                              {t('probeRules.labels.answerOnly')}
                            </p>
                          )}
                        </div>
                      )
                    })}
                  </div>
                )}
                {labelsInvalid !== null && <p className="text-xs text-destructive">{t(labelsInvalid)}</p>}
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
                    dimension={dim}
                    label={t(TARGET_DIMENSION_LABEL_KEY[dim])}
                    hint={t('probeRules.targets.pickerHint')}
                    value={selectedOf(form, dim)}
                    onChange={(ids) => setForm((f) => withSelected(f, dim, ids))}
                    dialogOpen={dialogOpen}
                    names={nameCache[dim]}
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
