import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ChevronLeft, ChevronRight } from 'lucide-react'
import { useRegisteredChoice } from '@/lib/account-choices'
import { useProxyWindow } from '@/lib/use-proxy-window'
import { proxySelectItems, type ProxyEcho, type ProxyPickerItem } from '@/lib/account-proxy'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'

type Props = {
  value: string
  onValueChange: (value: string) => void
  batch?: boolean
  disabled?: boolean
  echo?: ProxyEcho | null
}

export function ProxyPicker({ value, onValueChange, batch, disabled = false, echo }: Props) {
  const { t } = useTranslation()
  const { q, rows, total, pending, term, limit, offset, changeSearch, setOffset } = useProxyWindow()
  // 只留本对话框的已选行；编辑回显首次进入窗口也要记住停用标记。
  const [picked, setPicked] = useState<ProxyPickerItem>()
  const current = rows.find(p => String(p.id) === value)
  if (current && current !== picked) setPicked(current)
  const choices = proxySelectItems(q.isError ? [] : rows, {
    directLabel: t('accounts.proxy.direct'),
    unchangedLabel: batch ? t('accounts.proxy.unchanged') : undefined,
    disabledSuffix: t('accounts.proxy.disabledSuffix'),
    value, echo, picked,
  })
  const { values } = choices
  const { items, offPage } = useRegisteredChoice(choices)
  return (
    <div className="space-y-2">
      <Input
        type="search"
        value={term}
        aria-label={t('proxies.searchProxy')}
        placeholder={t('proxies.searchProxy')}
        onChange={e => changeSearch(e.target.value)}
        disabled={disabled}
      />
      <Select
        items={items}
        value={value}
        disabled={disabled || pending}
        onValueChange={next => {
          if (!values.includes(next)) return
          onValueChange(next)
        }}
      >
        <SelectTrigger className="w-full" aria-label={t('accounts.proxy.label')}><SelectValue /></SelectTrigger>
        <SelectContent>
          {offPage && (
            <SelectItem value={offPage} label={items[offPage]} disabled>{items[offPage]}</SelectItem>
          )}
          {values.map(key => (
            <SelectItem key={key} value={key} label={items[key]}>{items[key]}</SelectItem>
          ))}
        </SelectContent>
      </Select>
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
        {q.isError ? (
          <>
            <span role="alert" className="text-destructive">{t('common.loadFailed', { message: q.error.message })}</span>
            <Button type="button" variant="outline" size="sm" onClick={() => void q.refetch()} disabled={disabled || pending || q.isFetching}>{t('proxies.refresh')}</Button>
          </>
        ) : pending ? t('common.loading') : rows.length === 0 ? t('proxies.noProxyMatches') : (
          <span>{t('list.pageInfo', { page: offset / limit + 1, totalPages: Math.ceil(total / limit), total })}</span>
        )}
        <div className="flex gap-1">
          <Button type="button" variant="outline" size="sm" disabled={disabled || pending || offset === 0} onClick={() => setOffset(offset - limit)}>
            <ChevronLeft />{t('list.prev')}
          </Button>
          <Button type="button" variant="outline" size="sm" disabled={disabled || pending || offset + limit >= total} onClick={() => setOffset(offset + limit)}>
            {t('list.next')}<ChevronRight />
          </Button>
        </div>
      </div>
    </div>
  )
}
