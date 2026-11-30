// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 价格列表壳（工具栏筛选 + 空态/加载/错误 + 表格滚动 + 分页）：自
// web/src/pages/pricing.tsx 下沉，pricing 页与分组价格覆盖弹窗（全量价表主视图）
// 共用。行为与抽取前逐位一致（pricing 页零回归）。
import type { ReactNode } from 'react'
import { motion } from 'framer-motion'
import { Coins, Filter, Plus } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { ListToolbar } from '@/components/list-toolbar'
import { PagePagination } from '@/components/page-pagination'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableHeader, TableRow } from '@/components/ui/table'
import { cn } from '@/lib/utils'
import type { PricingListState } from '@/lib/use-pricing-list'
import type { components } from '@/lib/api/schema'

export type PricingSource = components['schemas']['PricingSource']

export const SOURCES: PricingSource[] = ['litellm', 'manual']

export const PROVIDERS = ['openai', 'anthropic', 'azure', 'vertex_ai', 'bedrock', 'deepseek', 'mistral', 'cohere', 'xai', 'openrouter', 'groq', 'together_ai', 'fireworks_ai', 'replicate', 'huggingface', 'moonshot', 'zhipu', 'baidu', 'alibaba', 'meta', 'nvidia', 'cerebras', 'perplexity'] as const

// 美元展示（价格单元格）：null → —，0 → $0；≥0.0001 四位小数，否则科学计数。
export const formatUsd = (v: number | null | undefined): string => {
  if (v == null) return '—'
  if (v === 0) return '$0'
  return Math.abs(v) >= 0.0001 ? `$${v.toFixed(4)}` : `$${v.toExponential(2)}`
}

// 价格行来源徽标（litellm 自动同步 / manual 手动）。
export function PriceSourceBadge({ source }: { source: PricingSource }) {
  const { t } = useTranslation()
  const manual = source === 'manual'
  return (
    <Badge variant="secondary" className={cn('gap-1.5', manual ? 'text-blue-700 dark:text-blue-400' : 'text-muted-foreground')}>
      <span className={cn('size-1.5 shrink-0 rounded-full', manual ? 'bg-blue-500' : 'bg-muted-foreground/60')} />
      {t(`pricing.source.${source}`)}
    </Badge>
  )
}

export type PricingListShellProps = {
  list: PricingListState
  header: ReactNode
  children: ReactNode
  empty: { filterEmpty: string; emptyTitle: string; emptyDesc: string | null; newLabel: string; onNew: () => void }
}

export function PricingListShell({ list, header, children, empty }: PricingListShellProps) {
  const { t } = useTranslation()
  const sourceItems: Record<string, string> = { all: t('pricing.all'), ...Object.fromEntries(SOURCES.map(s => [s, t(`pricing.source.${s}`)])) }
  const providerItems: Record<string, string> = { all: t('pricing.providerAll'), ...Object.fromEntries(PROVIDERS.map(p => [p, p])) }
  return (
    <>
      <ListToolbar name={list.model} onNameChange={list.setModel} placeholder={t('pricing.searchModel')}>
        <Select items={sourceItems} value={list.source} onValueChange={list.setSource}>
          <SelectTrigger size="default" className="w-40" aria-label={t('pricing.all')}>
            <SelectValue placeholder={t('pricing.all')} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all" label={t('pricing.all')}>{t('pricing.all')}</SelectItem>
            {SOURCES.map(s => <SelectItem key={s} value={s} label={t(`pricing.source.${s}`)}>{t(`pricing.source.${s}`)}</SelectItem>)}
          </SelectContent>
        </Select>
        <Select items={providerItems} value={list.provider} onValueChange={list.setProvider}>
          <SelectTrigger size="default" className="w-40" aria-label={t('pricing.providerAll')}>
            <SelectValue placeholder={t('pricing.providerAll')} />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="all" label={t('pricing.providerAll')}>{t('pricing.providerAll')}</SelectItem>
            {PROVIDERS.map(p => <SelectItem key={p} value={p} label={p}>{p}</SelectItem>)}
          </SelectContent>
        </Select>
        {(list.source !== 'all' || list.provider !== 'all') && (
          <Button variant="ghost" size="lg" onClick={list.clearFilters}><Filter /> {t('list.reset')}</Button>
        )}
      </ListToolbar>

      {list.isError ? (
        <p className="text-sm text-destructive">{t('common.loadFailed', { message: list.error instanceof Error ? list.error.message : String(list.error) })}</p>
      ) : list.isLoading ? (
        <div className="space-y-2">
          {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-12" />)}
        </div>
      ) : list.rows.length === 0 ? (
        <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.25 }}>
          <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
            <Coins className="size-10" />
            <p className="font-medium">{list.hasFilters ? empty.filterEmpty : empty.emptyTitle}</p>
            {!list.hasFilters && empty.emptyDesc ? <p className="text-sm">{empty.emptyDesc}</p> : null}
            {list.hasFilters ? (
              <Button className="mt-2" variant="outline" onClick={list.clearFilters}><Filter /> {t('list.reset')}</Button>
            ) : (
              <Button className="mt-2" onClick={empty.onNew}><Plus /> {empty.newLabel}</Button>
            )}
          </Card>
        </motion.div>
      ) : (
        <>
          {/* 玻璃与滚动分离（同 logs.tsx:502 规范帧）：ScrollArea 承载外框与横向滚动，
              Table 容器中性化；纵向滚动仍归 AppShell 主滚动区，故无本地 max-h */}
          <ScrollArea data-od-id={`table-scroll-pricing-${list.mode}`} className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]" showHorizontal>
            <Table className="min-w-[1400px]" containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>{header}</TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">{children}</TableBody>
            </Table>
          </ScrollArea>
          <PagePagination total={list.data?.total ?? 0} pageSize={list.pageSize} page={list.page} onPageChange={list.setPage} onPageSizeChange={list.setPageSize} />
        </>
      )}
    </>
  )
}
