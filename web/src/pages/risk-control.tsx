// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useId, useState } from 'react'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ChevronLeft, ChevronRight, RefreshCw, RotateCcw, TriangleAlert } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { FilterCombobox } from '@/components/filter-combobox'
import { formatDateTime } from '@/components/fmt'
import { CopyLogValue } from '@/components/log-display'
import { Alert, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { toast } from '@/components/ui/toast'
import { adminApi as api, ApiError } from '@/lib/api/client'
import type { components } from '@/lib/api/schema.d.ts'
import { buildRiskFilter, buildRiskPolicy, confirmEnforce, loadRiskPage, remainingSeconds, riskSources, type RiskDraft } from '@/lib/risk-control'
import { useDebounced } from '@/lib/use-debounced'

type Policy = components['schemas']['RiskPolicy']
type Session = components['schemas']['RiskSession']
type Entity = 'user_id' | 'key_id' | 'group_id' | 'account_id'

function Choice({ label, items, value, onChange, disabled }: {
  label: string; items: Record<string, string>; value: string; onChange: (value: string) => void; disabled?: boolean
}) {
  const id = useId()
  return (
    <div className="min-w-0 space-y-1.5">
      <Label htmlFor={id}>{label}</Label>
      <Select items={items} value={value} disabled={disabled} onValueChange={onChange}>
        <SelectTrigger id={id} className="w-full"><SelectValue /></SelectTrigger>
        <SelectContent>
          {Object.entries(items).map(([key, text]) => <SelectItem key={key} value={key} label={text}>{text}</SelectItem>)}
        </SelectContent>
      </Select>
    </div>
  )
}

// Each picker owns its search. Only display names and numeric IDs enter the candidate cache.
function useCandidates(field: Entity) {
  const [open, setOpen] = useState(false)
  const [term, setTerm] = useState('')
  const search = useDebounced(term, 300)
  const candidates = useQuery({
    queryKey: ['risk-candidates', field, search],
    queryFn: async () => {
      const params = { name: search || undefined, limit: 20 }
      const { rows } = field === 'user_id' ? await api.listUsers({ email: search || undefined, limit: 20 })
        : field === 'key_id' ? await api.listKeys(params)
        : field === 'group_id' ? await api.listGroups(params) : await api.listAccounts(params)
      return rows.flatMap(({ ID, Name, Email }: { ID?: number; Name?: string; Email?: string }) => {
        const name = Name || Email
        return ID ? [{ id: ID, label: name ? `${name} · #${ID}` : `#${ID}` }] : []
      })
    },
    enabled: open || !search,
    staleTime: 60_000,
    placeholderData: keepPreviousData,
  })
  return {
    field, open: open && !candidates.isError, onOpenChange: setOpen, onInputChange: setTerm,
    options: candidates.data ?? [], loading: candidates.isFetching,
    retry: candidates.isError ? () => void candidates.refetch() : undefined,
  }
}

function PolicyEditor({ policy, busy, refresh, modes }: {
  policy?: Policy; busy: boolean; refresh: () => void; modes: Record<Policy['mode'], string>
}) {
  const { t } = useTranslation()
  const [draft, setDraft] = useState<Partial<Record<keyof Policy, string>>>({})
  const [confirm, setConfirm] = useState<Policy | null>(null)
  const save = useMutation({
    mutationFn: api.updateRiskPolicy,
    gcTime: 0,
    onSettled: refresh,
    onSuccess: () => {
      setDraft({})
      toast.add({ title: t('risk.saved'), type: 'success' })
    },
    onError: () => toast.add({ title: t('risk.saveFailed'), type: 'error' }),
  })
  // Keep edits and the in-flight mutation mounted across refreshes, not approval.
  if (confirm && (busy || !policy)) setConfirm(null)
  if (!policy) return null
  const mode = draft.mode ?? policy.mode
  const hours = draft.ttl_hours ?? String(policy.ttl_hours)
  const capacity = draft.capacity ?? String(policy.capacity)
  const next = buildRiskPolicy(mode, hours, capacity)
  const disabled = busy || save.isPending
  const unchanged = next?.mode === policy.mode && next.ttl_hours === policy.ttl_hours && next.capacity === policy.capacity
  const submit = (approved?: Policy) => {
    if (!next || disabled || unchanged || (approved && next.mode !== 'enforce')) return
    if (confirmEnforce(next, approved)) setConfirm(next)
    else {
      setConfirm(null)
      save.mutate(next)
    }
  }
  return (
    <>
      <div className="grid items-end gap-3 sm:grid-cols-2 lg:grid-cols-4">
        <Choice label={t('risk.mode')} items={modes} value={mode} disabled={disabled} onChange={mode => setDraft({ ...draft, mode })} />
        <div className="space-y-1.5">
          <Label htmlFor="risk-hours">{t('risk.hours')}</Label>
          <Input id="risk-hours" type="number" min={1} max={168} required value={hours} disabled={disabled}
            onChange={e => setDraft({ ...draft, ttl_hours: e.target.value })} />
        </div>
        <div className="space-y-1.5">
          <Label htmlFor="risk-capacity">{t('risk.capacity')}</Label>
          <Input id="risk-capacity" type="number" min={1} max={100000} required value={capacity} disabled={disabled}
            onChange={e => setDraft({ ...draft, capacity: e.target.value })} />
        </div>
        <Button className="lg:justify-self-end" disabled={disabled || !next || unchanged} onClick={() => submit()}>
          {save.isPending ? t('common.saving') : t('common.saveChanges')}
        </Button>
      </div>
      {!next && <p role="alert" className="text-destructive">{t('risk.policyInvalid')}</p>}
      <p className="text-xs text-muted-foreground">{t('risk.retention')}</p>
      <Dialog open={!!confirm} onOpenChange={open => { if (!open) setConfirm(null) }}>
        <DialogContent>
          <DialogHeader>
            <DialogTitle>{t('risk.confirmTitle')}</DialogTitle>
            <DialogDescription>{t('risk.confirmAll')}</DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="outline" onClick={() => setConfirm(null)}>{t('common.cancel')}</Button>
            <Button disabled={disabled || !next || unchanged} onClick={() => confirm && submit(confirm)}>{t('risk.confirmSave')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </>
  )
}

export default function RiskControl() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  // A mutation can outlive its editor. Publish only a reset signal to the current
  // mount, never the possibly stale PUT response or the previous search terms.
  const { data: epoch } = useQuery({ queryKey: ['risk-epoch'], initialData: 0, enabled: false, queryFn: () => 0, gcTime: 0 })
  const refresh = () => { qc.setQueryData<number>(['risk-epoch'], n => (n ?? 0) + 1) }
  const policy = useQuery({ queryKey: ['risk-policy', epoch], queryFn: ({ signal }) => api.getRiskPolicy(signal), gcTime: 0 })
  const modes = { off: t('risk.off'), observe: t('risk.observe'), enforce: t('risk.enforce') }
  const [filters, setFilters] = useState<RiskDraft>({})
  const settled = useDebounced(filters, 300)
  const [limit, setLimit] = useState(20)
  const [page, setPage] = useState({ epoch, revision: 0, cursors: [] as string[] })
  const [dialog, setDialog] = useState<{ row: Session; confirm: boolean } | null>(null)
  const scope = useId()
  const filter = buildRiskFilter(filters, limit)
  // Changing the revision immediately cancels the old scan, even during debounce.
  // Query keys never contain filters. Only opaque page boundaries survive navigation.
  const sessions = useQuery({
    queryKey: ['risk-sessions', scope, epoch, page.revision],
    enabled: page.epoch === epoch && !!filter && settled === filters,
    queryFn: ({ signal }) => loadRiskPage(filter!, page.cursors, signal, api.searchRiskSessions),
    gcTime: 0,
  })
  const go = (cursors: string[] = []) => {
    setDialog(null)
    setPage(prev => ({ epoch, revision: prev.revision + 1, cursors }))
  }
  if (page.epoch !== epoch) go()
  const change = (patch: RiskDraft) => { setFilters(prev => ({ ...prev, ...patch })); go() }
  const release = useMutation({
    mutationFn: api.releaseRiskSession,
    gcTime: 0,
    onSettled: refresh,
    onSuccess: () => toast.add({ title: t('risk.released'), type: 'success' }),
    onError: error => toast.add({
      title: error instanceof ApiError && error.status === 409 ? t('risk.conflict') : t('risk.releaseFailed'), type: 'error',
    }),
  })

  const entities = [
    { label: t('logs.table.user'), ...useCandidates('user_id') },
    { label: t('logs.table.key'), ...useCandidates('key_id') },
    { label: t('logs.table.group'), ...useCandidates('group_id') },
    { label: t('logs.table.account'), ...useCandidates('account_id') },
  ]
  const choices = [
    ['source', t('risk.source'), riskSources], ['type', t('risk.type'), { cyber_policy: 'cyber_policy' }], ['mode', t('risk.status'), modes],
  ] as const
  const ranges = [
    [t('risk.count'), 'min_count', 'max_count'], [t('risk.remaining'), 'min_remaining_seconds', 'max_remaining_seconds'],
    [t('risk.first'), 'first_from', 'first_to'], [t('risk.last'), 'last_from', 'last_to'], [t('risk.expires'), 'expires_from', 'expires_to'],
  ] as const
  const data = sessions.data
  const columns = [
    ...entities.map(({ field, label, options }) => ({
      label, value: (row: Session) => options.find(o => o.id === row[field])?.label ?? `#${row[field]}`,
    })),
    { label: t('risk.source'), value: (row: Session) => riskSources[row.source] },
    { label: t('logs.table.model'), value: (row: Session) => row.model || '—' },
    { label: t('risk.type'), value: (row: Session) => row.type },
    { label: t('risk.status'), value: (row: Session) => modes[row.mode] },
    { label: t('risk.count'), value: (row: Session) => row.count },
    { label: t('risk.first'), value: (row: Session) => formatDateTime(row.first_at) },
    { label: t('risk.last'), value: (row: Session) => formatDateTime(row.last_at) },
    { label: t('risk.expires'), value: (row: Session) => formatDateTime(row.expires_at) },
    { label: t('risk.remaining'), value: (row: Session) => data && remainingSeconds(row.expires_at, data.now) },
  ]
  const selected = dialog?.row
  const error = (message: string, retry: () => void) => (
    <div role="alert" className="flex flex-wrap items-center gap-3 text-sm text-destructive">
      {message}<Button variant="outline" size="sm" onClick={retry}>{t('common.retry')}</Button>
    </div>
  )

  return (
    <div className="min-w-0 space-y-6">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">{t('nav.riskControl')}</h1>
        <p className="text-sm text-muted-foreground">{t('risk.subtitle')}</p>
      </div>
      <Card className="p-4">
        <div className="space-y-1">
          <h2 className="font-medium">{t('risk.policy')}</h2>
          <p className="text-muted-foreground">{t('risk.billing')}</p>
        </div>
        <PolicyEditor policy={policy.data} busy={policy.isFetching || policy.isError} refresh={refresh} modes={modes} />
        {policy.isError ? error(t('risk.policyFailed'), () => void policy.refetch())
          : !policy.data && <Skeleton className="h-14" />}
      </Card>

      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="space-y-1">
          <h2 className="text-sm font-medium">{t('risk.sessions')}</h2>
          {data && !sessions.isError && <p className="text-xs text-muted-foreground tabular-nums" role="status">
            {t('risk.active', { total: data.total, capacity: data.capacity })} · {t('risk.updated', { time: formatDateTime(data.now) })}
          </p>}
        </div>
        <Button variant="outline" size="sm" onClick={() => refresh()}><RefreshCw />{t('ops.refresh')}</Button>
      </div>
      {data?.warning && !sessions.isError && <Alert variant="destructive"><TriangleAlert />
        <AlertTitle>{t('risk.warning', { total: data.total, capacity: data.capacity })}</AlertTitle>
      </Alert>}
      <Card className="p-4">
        <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-6">
          {entities.map(({ field, label, retry, ...picker }) => (
            <div key={field} className="min-w-0 space-y-1.5">
              <Label htmlFor={`risk-${field}`}>{label}</Label>
              <FilterCombobox {...picker} id={`risk-${field}`} value={filters[field] ?? ''} placeholder={t('logs.filter.searchHint')}
                onSelect={v => change({ [field]: v })} />
              {retry && error(t('risk.candidatesFailed'), retry)}
            </div>
          ))}
          <div className="col-span-2 space-y-1.5">
            <Label htmlFor="risk-session">{t('risk.session')}</Label>
            <Input id="risk-session" autoComplete="off" spellCheck={false} autoCapitalize="none" placeholder={t('risk.exact')}
              value={filters.session_id ?? ''} onChange={e => change({ session_id: e.target.value })} />
          </div>
          <div className="col-span-2 space-y-1.5">
            <Label htmlFor="risk-model">{t('logs.filter.model')}</Label>
            <Input id="risk-model" placeholder={t('risk.contains')} value={filters.model ?? ''} onChange={e => change({ model: e.target.value })} />
          </div>
          {choices.map(([field, label, items]) => (
            <Choice key={field} label={label} items={{ __all__: t('logs.filter.all'), ...items }} value={filters[field] || '__all__'}
              onChange={v => change({ [field]: v === '__all__' ? '' : v })} />
          ))}
          <Button className="self-end" variant="outline" onClick={() => {
            setFilters({})
            for (const picker of entities) { picker.onOpenChange(false); picker.onInputChange('') }
            go()
          }}><RotateCcw />{t('logs.filter.reset')}</Button>
        </div>
        <details>
          <summary className="cursor-pointer font-medium">{t('risk.ranges')}</summary>
          <div className="mt-3 grid grid-cols-[repeat(auto-fit,minmax(min(100%,18rem),1fr))] gap-3">
            {ranges.map(([label, from, to]) => (
              <fieldset key={from} className="min-w-0 space-y-1.5">
                <legend className="font-medium">{label}</legend>
                {[from, to].map((key, index) => {
                  const side = index ? t('dateRange.to') : t('dateRange.from')
                  return <Label key={key} className="text-xs font-normal text-muted-foreground">
                    <span className="w-9 shrink-0">{side}</span>
                    <Input {...(from.startsWith('min_') ? { inputMode: 'numeric' } : { type: 'datetime-local', step: 1 })}
                      className="min-w-0 text-foreground" aria-label={`${label} · ${side}`} value={filters[key] ?? ''}
                      onChange={e => change({ [key]: e.target.value })} />
                  </Label>
                })}
              </fieldset>
            ))}
          </div>
        </details>
        {!filter && <p role="alert" className="text-destructive">{t('risk.invalid')}</p>}
      </Card>

      {filter && (sessions.isError ? error(t('risk.listFailed'), () => go())
        : !data ? <Card className="p-4" role="status"><span className="sr-only">{t('common.loading')}</span><Skeleton className="h-20" /></Card>
        : <>
          {data.rows.length === 0 ? <Card className="items-center px-4 py-12 text-muted-foreground" role="status">
            {page.cursors.length ? t('risk.end') : t('risk.empty')}
          </Card> : (
            <Table aria-label={t('risk.sessions')} containerClassName="max-h-[65vh] overflow-auto">
              <TableHeader><TableRow>
                {[t('risk.session'), ...columns.map(c => c.label), t('risk.actions')].map(label => (
                  <TableHead key={label} scope="col" className="sticky top-0 z-10 bg-white/60 text-xs uppercase tracking-wider text-muted-foreground backdrop-blur-[var(--glass-blur)] dark:bg-[#22262f]/92">{label}</TableHead>
                ))}
              </TableRow></TableHeader>
              <TableBody>{data.rows.map(row => (
                <TableRow key={row.id}>
                  <TableCell>
                    <CopyLogValue value={row.session_id} className="max-w-48 font-mono" />
                    <Button variant="link" size="sm" className="h-auto p-0 text-xs" onClick={() => setDialog({ row, confirm: false })}>{t('risk.details')}</Button>
                  </TableCell>
                  {columns.map(c => <TableCell key={c.label} className="max-w-52 truncate text-xs tabular-nums">{c.value(row)}</TableCell>)}
                  <TableCell><Button variant="outline" size="sm" onClick={() => setDialog({ row, confirm: true })}>{t('risk.release')}</Button></TableCell>
                </TableRow>
              ))}</TableBody>
            </Table>
          )}
          <div className="flex flex-wrap items-end justify-between gap-3">
            <Choice label={t('list.pageSize')} value={String(limit)} items={{ 10: '10', 20: '20', 50: '50', 100: '100' }}
              onChange={v => { setLimit(Number(v)); go() }} />
            <div className="flex items-center gap-2 text-sm tabular-nums">
              <Button size="sm" variant="outline" disabled={!page.cursors.length} onClick={() => go(page.cursors.slice(0, -1))}><ChevronLeft />{t('list.prev')}</Button>
              {t('logs.pagination.pageOnly', { page: page.cursors.length + 1 })}
              <Button size="sm" variant="outline" disabled={!data.next_cursor} onClick={() => data.next_cursor && go([...page.cursors, data.next_cursor])}>{t('list.next')}<ChevronRight /></Button>
            </div>
          </div>
        </>)}

      {selected && dialog && <Dialog open onOpenChange={open => { if (!open && !release.isPending) setDialog(null) }}>
        <DialogContent className="sm:max-w-xl">
          <DialogHeader>
            <DialogTitle>{dialog.confirm ? t('risk.releaseTitle') : t('risk.details')}</DialogTitle>
            <DialogDescription>{dialog.confirm ? t('risk.releaseHint') : t('risk.copyHint')}</DialogDescription>
          </DialogHeader>
          <dl className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div className="min-w-0 sm:col-span-2">
              <dt className="text-xs text-muted-foreground">{t('risk.session')}</dt>
              <dd><CopyLogValue value={selected.session_id} className="whitespace-pre-wrap break-all font-mono text-sm text-foreground" /></dd>
            </div>
            {columns.map(c => <div key={c.label} className="min-w-0">
              <dt className="text-xs text-muted-foreground">{c.label}</dt><dd className="break-all">{c.value(selected)}</dd>
            </div>)}
          </dl>
          <DialogFooter>
            <Button variant="outline" disabled={release.isPending} onClick={() => setDialog(null)}>{dialog.confirm ? t('common.cancel') : t('common.close')}</Button>
            <Button variant="destructive" disabled={release.isPending} onClick={() => {
              if (dialog.confirm) release.mutate(selected.id)
              else setDialog({ row: selected, confirm: true })
            }}>{dialog.confirm ? t('risk.confirmRelease') : t('risk.release')}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>}
    </div>
  )
}
