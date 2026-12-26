import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { ArrowDown, ArrowUp, ChevronLeft, ChevronRight, X } from 'lucide-react'
import { useProxyWindow } from '@/lib/use-proxy-window'
import { MAX_ACCOUNT_PROXIES, proxySelectItems, type ProxyEcho, type ProxyPickerItem, type ProxySelection } from '@/lib/account-proxy'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'

type Props = {
  value: ProxySelection | null
  onValueChange: (next: ProxySelection | null) => void
  batch?: boolean
  disabled?: boolean
  echo?: ProxyEcho | null
  ownerId?: number | null
  reselect?: boolean
}

export function ProxyPicker({ value, onValueChange, batch, disabled = false, echo, ownerId, reselect }: Props) {
  const { t } = useTranslation()
  const { kind, q, rows, total, pending, term, limit, offset, changeSearch, setOffset } = useProxyWindow()
  const supplier = kind === 'supplier'
  const ids = value ?? []
  const [picked, setPicked] = useState<ProxyPickerItem[]>([])
  const { items, values, labels, picked: current } = proxySelectItems(q.isError ? [] : rows, {
    kind, ownerId, value: ids, echo, picked, disabledSuffix: t('accounts.proxy.disabledSuffix'),
  })
  if (current.length !== picked.length || current.some((row, i) => row !== picked[i])) setPicked(current)

  // 重排后跟随该行；到边界时改聚焦可用方向，移除后留在相邻行，清空回搜索框。
  const input = useRef<HTMLInputElement>(null)
  const list = useRef<HTMLOListElement>(null)
  const focus = useRef<{ index: number; action: 'up' | 'down' | 'remove' } | 'search' | null>(null)
  useEffect(() => {
    const next = focus.current
    if (!next) return
    focus.current = null
    if (next === 'search') return input.current?.focus()
    const row = list.current?.children[next.index]
    const button = row?.querySelector<HTMLButtonElement>(`button[data-action=${next.action}]:enabled`) ?? row?.querySelector<HTMLButtonElement>('button:enabled')
    const target = button ?? input.current
    target?.focus()
  }, [value])
  function move(index: number, delta: -1 | 1) {
    const to = index + delta
    const next = [...ids]
    next[index] = ids[to]
    next[to] = ids[index]
    focus.current = { index: to, action: delta < 0 ? 'up' : 'down' }
    onValueChange(next)
  }
  function remove(index: number) {
    const next = ids.filter((_, i) => i !== index)
    focus.current = { index: Math.min(index, next.length - 1), action: 'remove' }
    onValueChange(next)
  }
  const empty = value !== null && !ids.length && !reselect
  const full = ids.length >= MAX_ACCOUNT_PROXIES
  return (
    <div role="group" aria-label={t('accounts.proxy.label')} className="min-w-0 space-y-2">
      <div className="flex flex-wrap items-center gap-2">
        <span role="status" className="mr-auto text-xs text-muted-foreground">
          {value === null ? t('accounts.proxy.unchanged') : empty && supplier ? t('accounts.proxy.noOwned')
            : t('accounts.proxy.selected', { count: ids.length, limit: MAX_ACCOUNT_PROXIES })}
        </span>
        {batch && (
          <Button type="button" size="sm" variant="outline" disabled={disabled || value === null} aria-pressed={value === null}
            onClick={() => { input.current?.focus(); onValueChange(null) }}>{t('accounts.proxy.unchanged')}</Button>
        )}
        <Button type="button" size="sm" variant="outline" disabled={disabled || empty} aria-pressed={empty}
          onClick={() => { input.current?.focus(); onValueChange([]) }}>
          {supplier ? t('accounts.proxy.clearOwned') : t('accounts.proxy.direct')}
        </Button>
      </div>
      {reselect && <p role="alert" className="text-xs text-destructive">{t('accounts.proxy.reselect')}</p>}
      {supplier && (echo || batch) && <p className="text-xs text-muted-foreground">{t('accounts.proxy.invisibleHint')}</p>}
      {ids.length > 0 && (
        <ol ref={list} aria-label={t('accounts.proxy.label')} className="max-h-48 divide-y overflow-y-auto rounded-lg border p-1">
          {ids.map((id, i) => {
            const name = labels[i]
            const up = t('accounts.proxy.moveUp', { name })
            const down = t('accounts.proxy.moveDown', { name })
            const removeLabel = t('accounts.proxy.remove', { name })
            return (
              <li key={id} className="flex items-center gap-1 px-1 py-1 text-sm">
                <span className="w-5 shrink-0 text-xs text-muted-foreground tabular-nums">{i + 1}.</span>
                <span className="min-w-0 flex-1 break-all">{name}</span>
                <Button type="button" data-action="up" variant="ghost" size="icon-sm" aria-label={up} title={up} disabled={disabled || i === 0} onClick={() => move(i, -1)}><ArrowUp /></Button>
                <Button type="button" data-action="down" variant="ghost" size="icon-sm" aria-label={down} title={down} disabled={disabled || i === ids.length - 1} onClick={() => move(i, 1)}><ArrowDown /></Button>
                <Button type="button" data-action="remove" variant="ghost" size="icon-sm" aria-label={removeLabel} title={removeLabel} disabled={disabled} onClick={() => remove(i)}><X /></Button>
              </li>
            )
          })}
        </ol>
      )}
      <Input
        ref={input}
        type="search"
        value={term}
        aria-label={t('proxies.searchProxy')}
        placeholder={t('proxies.searchProxy')}
        onChange={e => changeSearch(e.target.value)}
        disabled={disabled}
      />
      <Select<string>
        items={items}
        value={null}
        disabled={disabled || pending || !values.length}
        onValueChange={next => {
          if (disabled || pending || !values.includes(next)) return
          // 最后一项加入后触发器会禁用，不能依赖下拉框自动返回焦点。
          if (ids.length + 1 === MAX_ACCOUNT_PROXIES) focus.current = { index: ids.length, action: 'up' }
          else if (values.length === 1) focus.current = 'search'
          onValueChange([...ids, Number(next)])
        }}
      >
        <SelectTrigger className="w-full" aria-label={t('accounts.proxy.add')}><SelectValue placeholder={t('accounts.proxy.add')} /></SelectTrigger>
        <SelectContent>
          {values.map(key => (
            <SelectItem key={key} value={key} label={items[key]}><span className="break-all whitespace-normal">{items[key]}</span></SelectItem>
          ))}
        </SelectContent>
      </Select>
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-muted-foreground">
        {q.isError ? (
          <>
            <span role="alert" className="text-destructive">{t('list.choicesFailed')}</span>
            <Button type="button" variant="outline" size="sm" onClick={() => { input.current?.focus(); void q.refetch() }} disabled={disabled || pending || q.isFetching}>{t('proxies.refresh')}</Button>
          </>
        ) : pending ? t('common.loading') : full ? t('accounts.proxy.limit', { limit: MAX_ACCOUNT_PROXIES })
          : rows.length === 0 ? t('proxies.noProxyMatches') : !values.length ? t('list.noChoicesOnPage') : (
          <span>{t('list.pageInfo', { page: offset / limit + 1, totalPages: Math.ceil(total / limit), total })}</span>
        )}
        <div className="flex gap-1">
          <Button type="button" variant="outline" size="sm" disabled={disabled || pending || offset === 0} onClick={() => { input.current?.focus(); setOffset(offset - limit) }}>
            <ChevronLeft />{t('list.prev')}
          </Button>
          <Button type="button" variant="outline" size="sm" disabled={disabled || pending || offset + limit >= total} onClick={() => { input.current?.focus(); setOffset(offset + limit) }}>
            {t('list.next')}<ChevronRight />
          </Button>
        </div>
      </div>
    </div>
  )
}
