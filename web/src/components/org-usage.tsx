// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 组织用量报表的展示件（P5，spec §五：org 总量 / 按模型 / 按分组（组表））。
//
// 两处消费方共用（不重复实现表格与天数选择器）：
//   - 管理台 /app/organizations 的组织「用量」弹窗（admin `/organizations/{id}/usage`）；
//   - 用户台 /user/organization 的 owner 区块（owner `/api/user/org/usage`）。
//
// 天数选择器**只**从 capabilities 的 `max_days` 派生选项（K17）——组件不接收也不
// 携带任何写死天数；`lib/stats-days` 是唯一的选项生成实现（纯函数有 node --test）。
// 数据形状含 `groups`（按分组窗口汇总，≤100 行）与 `daily`/`models`；by-group 端点
// **有界读面（F2）**：默认只回按组汇总，选中某个分组后由 `OrgUsageGroupDayTable`
// 消费该组的按天序列（`?group_id=`）——永不渲染「天 × 组」全交叉。
//
// 空数据按空数据渲染（K18：不回填也**不提示**「自上线起」——禁止在此类文案出现）。

import { useTranslation } from 'react-i18next'

import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { formatCost, formatUTCDate, fmtTokens } from '@/components/fmt'
import { statsDaysOptions } from '@/lib/stats-days'
import type { components } from '@/lib/api/schema'

type OrgUsageGroupReport = components['schemas']['OrganizationUsageGroupReport']
type OrgUsageDay = components['schemas']['OrganizationUsageDay']
type OrgUsageModel = components['schemas']['OrganizationUsageModel']
type OrgUsageGroup = components['schemas']['OrganizationUsageGroup']
type OrgUsageGroupDay = components['schemas']['OrganizationUsageGroupDay']
type UserKeyUsageReport = components['schemas']['UserKeyUsageReport']

// StatsDaysSelect 报表天数选择器：选项 = statsDaysOptions(max_days)（K17）。
// `maxDays = 0`（保留期关闭 = 无上限）时仍给常用档位，后端不会按天数拒绝。
export function StatsDaysSelect({
  maxDays,
  days,
  onChange,
}: {
  maxDays: number
  days: number
  onChange: (days: number) => void
}) {
  const { t } = useTranslation()
  const options = statsDaysOptions(maxDays)
  const items = Object.fromEntries(options.map(d => [String(d), t('orgUsage.daysOption', { days: d })]))
  return (
    <Select items={items} value={String(days)} onValueChange={v => onChange(Number(v))}>
      <SelectTrigger size="sm" aria-label={t('orgUsage.window')}>
        <SelectValue placeholder={t('orgUsage.window')} />
      </SelectTrigger>
      <SelectContent>
        {options.map(d => (
          <SelectItem key={d} value={String(d)} label={t('orgUsage.daysOption', { days: d })}>
            {t('orgUsage.daysOption', { days: d })}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  )
}

// TruncationHint 有界读面的**显式截断**提示（P5 G3 / D4）：响应带
// `truncated`/`groups_truncated`/`keys_truncated` 时必须让用户看见，禁止静默少算。
// message 由调用方用静态 i18n key 拼好（不在本组件里做动态 `orgUsage.${key}`，
// 否则静态抽取器看不见）。
export function TruncationHint({ message }: { message: string }) {
  return <p className="text-xs text-muted-foreground">{message}</p>
}

// UsageMeasuresView 窗口汇总的结构类型（组织报表与 key 报表的汇总字段同名同义，
// 展示件按结构接收——不为两个生成类型各造一份卡片）。
type UsageMeasuresView = {
  requests: number
  errors: number
  total_tokens: number
  cost: number
}

// OrgUsageSummaryCards 窗口汇总（请求 / 错误 / tokens / 成本）。
export function OrgUsageSummaryCards({ report }: { report: UsageMeasuresView }) {
  const { t } = useTranslation()
  return (
    <div className="grid grid-cols-2 gap-3 text-center sm:grid-cols-4">
      <div>
        <div className="text-lg font-semibold tabular-nums">{report.requests.toLocaleString()}</div>
        <div className="text-xs text-muted-foreground">{t('orgUsage.requests')}</div>
      </div>
      <div>
        <div className="text-lg font-semibold tabular-nums">{report.errors.toLocaleString()}</div>
        <div className="text-xs text-muted-foreground">{t('orgUsage.errors')}</div>
      </div>
      <div>
        <div className="text-lg font-semibold tabular-nums">{fmtTokens(report.total_tokens)}</div>
        <div className="text-xs text-muted-foreground">{t('orgUsage.tokens')}</div>
      </div>
      <div>
        <div className="text-lg font-semibold tabular-nums">{formatCost(report.cost)}</div>
        <div className="text-xs text-muted-foreground">{t('orgUsage.cost')}</div>
      </div>
    </div>
  )
}

// OrgUsageDailyTable 逐日明细（UTC 日历日升序；空 = 空态文案，不提示数据起点）。
export function OrgUsageDailyTable({ daily }: { daily: OrgUsageDay[] }) {
  const { t } = useTranslation()
  if (daily.length === 0) {
    return <p className="text-sm text-muted-foreground">{t('orgUsage.empty')}</p>
  }
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>{t('orgUsage.day')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.requests')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.errors')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.tokens')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.cost')}</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {[...daily].reverse().map(d => (
          <TableRow key={d.day}>
            <TableCell className="tabular-nums">{formatUTCDate(d.day)}</TableCell>
            <TableCell className="text-right tabular-nums">{d.requests.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{d.errors.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{fmtTokens(d.total_tokens)}</TableCell>
            <TableCell className="text-right tabular-nums">{formatCost(d.cost)}</TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

// OrgUsageModelTable 按模型（窗口汇总，模型升序）。
export function OrgUsageModelTable({ models }: { models: OrgUsageModel[] }) {
  const { t } = useTranslation()
  if (models.length === 0) {
    return <p className="text-sm text-muted-foreground">{t('orgUsage.empty')}</p>
  }
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>{t('orgUsage.model')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.requests')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.errors')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.tokens')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.cost')}</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {models.map(m => (
          <TableRow key={m.model}>
            <TableCell className="font-mono text-xs">{m.model || '—'}</TableCell>
            <TableCell className="text-right tabular-nums">{m.requests.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{m.errors.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{fmtTokens(m.total_tokens)}</TableCell>
            <TableCell className="text-right tabular-nums">{formatCost(m.cost)}</TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

// OrgUsageGroupTable 按分组（窗口汇总；group_id = 0 的「未分组」不会出现——写侧只
// 收真实分组行，见 aggOrgGroupHourlySQL 的注释）。
export function OrgUsageGroupTable({ groups }: { groups: OrgUsageGroup[] }) {
  const { t } = useTranslation()
  if (groups.length === 0) {
    return <p className="text-sm text-muted-foreground">{t('orgUsage.empty')}</p>
  }
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>{t('orgUsage.group')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.requests')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.errors')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.tokens')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.cost')}</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {groups.map(g => (
          <TableRow key={g.group_id}>
            <TableCell className="font-mono text-xs">#{g.group_id}</TableCell>
            <TableCell className="text-right tabular-nums">{g.requests.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{g.errors.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{fmtTokens(g.total_tokens)}</TableCell>
            <TableCell className="text-right tabular-nums">{formatCost(g.cost)}</TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

// OrgUsageGroupDayTable **选中分组**的按天序列（`?group_id=` 模式；行数 ≤ 窗口日数）。
// 有界读面（F2）：by-group 端点默认只回按组窗口汇总，绝不回「天 × 组」全交叉——
// 本组件只消费「单个分组」的 daily，所以表格里是按天升序（展示时倒序）。
export function OrgUsageGroupDayTable({ report }: { report: OrgUsageGroupReport }) {
  const { t } = useTranslation()
  const rows: OrgUsageGroupDay[] = [...report.daily].reverse()
  if (rows.length === 0) {
    return <p className="text-sm text-muted-foreground">{t('orgUsage.empty')}</p>
  }
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>{t('orgUsage.day')}</TableHead>
          <TableHead>{t('orgUsage.group')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.requests')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.tokens')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.cost')}</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {rows.map(r => (
          <TableRow key={`${r.day}-${r.group_id}`}>
            <TableCell className="tabular-nums">{formatUTCDate(r.day)}</TableCell>
            <TableCell className="font-mono text-xs">#{r.group_id}</TableCell>
            <TableCell className="text-right tabular-nums">{r.requests.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{fmtTokens(r.total_tokens)}</TableCell>
            <TableCell className="text-right tabular-nums">{formatCost(r.cost)}</TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}

// UserKeyUsageTable 我的 key 用量（逐 key 汇总；按成本降序由后端排好）。
export function UserKeyUsageTable({ keys }: { keys: UserKeyUsageReport['keys'] }) {
  const { t } = useTranslation()
  if (keys.length === 0) {
    return <p className="text-sm text-muted-foreground">{t('orgUsage.emptyKey')}</p>
  }
  return (
    <Table>
      <TableHeader>
        <TableRow>
          <TableHead>{t('orgUsage.key')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.requests')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.errors')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.tokens')}</TableHead>
          <TableHead className="text-right">{t('orgUsage.cost')}</TableHead>
        </TableRow>
      </TableHeader>
      <TableBody>
        {keys.map(k => (
          <TableRow key={k.key_id}>
            <TableCell>
              <span className="text-sm">{k.name || `#${k.key_id}`}</span>
              <span className="ml-1.5 font-mono text-xs text-muted-foreground">#{k.key_id}</span>
            </TableCell>
            <TableCell className="text-right tabular-nums">{k.requests.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{k.errors.toLocaleString()}</TableCell>
            <TableCell className="text-right tabular-nums">{fmtTokens(k.total_tokens)}</TableCell>
            <TableCell className="text-right tabular-nums">{formatCost(k.cost)}</TableCell>
          </TableRow>
        ))}
      </TableBody>
    </Table>
  )
}
