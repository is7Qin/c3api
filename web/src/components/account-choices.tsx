import { ChevronLeft, ChevronRight } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { choiceItems, useRegisteredChoice } from '@/lib/account-choices'
import type { ChoiceWindow as Page } from '@/lib/use-choice-window'
import { Button } from '@/components/ui/button'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'

export function CatalogPager({ page, disabled, count = page.rows.length, empty }: {
  page: Page; disabled?: boolean; count?: number; empty?: string
}) {
  const { t } = useTranslation()
  const { q, limit, offset, setOffset, complete } = page
  const total = q.data?.total ?? 0
  if (!q.isEnabled || (complete && count)) return null
  return (
    <div className="flex flex-wrap items-center justify-between gap-1 text-xs text-muted-foreground">
      {q.isError ? (
        <>
          <span role="alert" className="text-destructive">{t('list.choicesFailed')}</span>
          <Button type="button" size="sm" variant="outline" disabled={disabled || q.isFetching} onClick={() => void q.refetch()}>{t('common.retry')}</Button>
        </>
      ) : q.isPending ? t('common.loading') : !count ? (
        <span>{complete && empty ? empty : t('list.noChoicesOnPage')}</span>
      ) : (
        <span>{t('list.pageInfo', { page: offset / limit + 1, totalPages: Math.ceil(total / limit), total })}</span>
      )}
      {(offset > 0 || total > limit) && (
        <div className="flex gap-1">
          <Button type="button" variant="outline" size="icon-sm" aria-label={t('list.prev')} disabled={disabled || offset === 0} onClick={() => setOffset(offset - limit)}><ChevronLeft /></Button>
          <Button type="button" variant="outline" size="icon-sm" aria-label={t('list.next')} disabled={disabled || !q.isSuccess || offset + limit >= total} onClick={() => setOffset(offset + limit)}><ChevronRight /></Button>
        </div>
      )}
    </div>
  )
}

export function CatalogSelect({ page, options, value, onValueChange, label, id, placeholder, pickedLabel, count, empty, disabled, className }: {
  page: Page; options: [string, string][]; value: string | null; onValueChange: (value: string) => void
  label: string; id?: string; placeholder?: string; pickedLabel?: string; count?: number; empty?: string; disabled?: boolean; className?: string
}) {
  const { items, offPage } = useRegisteredChoice(choiceItems(options, value, pickedLabel ?? page.picked?.Name))
  return (
    <div role="group" aria-label={label} className={`min-w-0 space-y-1 ${className ?? ''}`}>
      <Select items={items} value={value} disabled={disabled || page.q.isPending} onValueChange={next => {
        if (!disabled && next && next !== offPage && Object.hasOwn(items, next)) onValueChange(next)
      }}>
        <SelectTrigger id={id} className="w-full data-[size=default]:h-9" aria-label={label}><SelectValue placeholder={placeholder} /></SelectTrigger>
        <SelectContent>
          {offPage && <SelectItem value={offPage} label={items[offPage]} disabled>{items[offPage]}</SelectItem>}
          {options.map(([key]) => <SelectItem key={key} value={key} label={items[key]}>{items[key]}</SelectItem>)}
        </SelectContent>
      </Select>
      <CatalogPager page={page} count={count} empty={empty} disabled={disabled} />
    </div>
  )
}
