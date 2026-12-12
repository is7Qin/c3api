// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

import { useEffect, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { motion } from 'framer-motion'
import { Plus, Pencil, Ban, CircleCheck, UserCog, Filter, UsersRound, X, Coins, History } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { api } from '@/App'
import { ApiError, ApiUnauthorized } from '@/lib/api/client'
import { ListToolbar } from '@/components/list-toolbar'
import { Pagination } from '@/components/pagination'
import { SortableHeader, type SortOrder } from '@/components/sortable-header'
import { Button } from '@/components/ui/button'
import { Card } from '@/components/ui/card'
import { Checkbox } from '@/components/ui/checkbox'
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { ScrollArea } from '@/components/ui/scroll-area'
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { StatusBadge } from '@/components/status-badge'
import { Badge } from '@/components/ui/badge'
import { toast } from '@/components/ui/toast'
import { cn } from '@/lib/utils'
import { MIN_MULTIPLIER_STEP, fmtUSD, formatDateTime, formatUSD } from '@/components/fmt'
import { formatGroupMultiplier as formatMultiplier } from '@/components/group-option'
import { assignableRoles, filterableRoles } from '@/lib/supplier-visibility'
import { useFeatures } from '@/lib/use-features'
import type { components } from '@/lib/api/schema'

type User = components['schemas']['User']
type UserCreate = components['schemas']['UserCreate']
type UserUpdate = components['schemas']['UserUpdate']
type UserRole = components['schemas']['UserRole']
type UserStatus = components['schemas']['UserStatus']
type GroupVisibility = components['schemas']['GroupVisibility']
type UserGroupsBody = components['schemas']['UserGroupsBody']
type BalanceLog = components['schemas']['BalanceLog']

const STATUSES: UserStatus[] = ['active', 'disabled']

// 余额（USD 浮点，已由 API 边界换算）→ $N.NN；空 → —。
const formatBalance = (b?: number): string => (b == null ? '—' : `$${b.toFixed(2)}`)

// 余额变动额（有符号 USD）→ +$X / -$X；变更后余额 → $X（可合法为 0）。
// 9 位去尾零：`toFixed(5)` 会把 `$6e-7`（1e-9 单位下真实存在的余额变动）抹成 $0。
const formatLogAmount = (v: number): string => `${v < 0 ? '-' : '+'}${fmtUSD(Math.abs(v))}`
const formatLogBalance = (v: number): string => fmtUSD(v)

// 角色徽章：platform_admin 蓝点（管理面）/ supplier 绿点（供应商面）/
// user 灰点（普通用户，与 groups VisibilityBadge 同风格）。
function RoleBadge({ role }: { role?: UserRole }) {
  const { t } = useTranslation()
  const isAdmin = role === 'platform_admin'
  const isSupplier = role === 'supplier'
  const tone = isAdmin ? 'text-blue-700 dark:text-blue-400' : isSupplier ? 'text-emerald-700 dark:text-emerald-400' : 'text-muted-foreground'
  const dot = isAdmin ? 'bg-blue-500' : isSupplier ? 'bg-emerald-500' : 'bg-muted-foreground/60'
  const key = isAdmin ? 'users.role.platform_admin' : isSupplier ? 'users.role.supplier' : 'users.role.user'
  return (
    <Badge variant="secondary" className={cn('gap-1.5', tone)}>
      <span className={cn('size-1.5 shrink-0 rounded-full', dot)} />
      {t(key)}
    </Badge>
  )
}

// 分组管理行内专属倍率态：mult = 输入框文本（'' = 未填）；cleared = 用户显式点过
// 「清除为未设置」（提交 null）；勾选留空且未清除 = 省略键（沿用当前值）。
interface AssignRowMult { mult: string; cleared: boolean }

// 组可见性小标：public 绿点 / private 灰点（与 RoleBadge 同风格）。
function GroupVisibilityDot({ visibility }: { visibility?: GroupVisibility }) {
  const { t } = useTranslation()
  const isPublic = visibility === 'public'
  return (
    <span className={cn('flex shrink-0 items-center gap-1 text-xs', isPublic ? 'text-emerald-700 dark:text-emerald-400' : 'text-muted-foreground')}>
      <span className={cn('size-1.5 shrink-0 rounded-full', isPublic ? 'bg-emerald-500' : 'bg-muted-foreground/60')} />
      {t(isPublic ? 'groups.visibilityPublic' : 'groups.visibilityPrivate')}
    </span>
  )
}

// 创建/编辑共用一个表单态：email/password 仅创建时使用（email 不可变）。
interface UserForm {
  email: string
  password: string
  role: UserRole
  status: UserStatus
  max_concurrency: string
  balance: string
}

const emptyForm = (): UserForm => ({
  email: '',
  password: '',
  role: 'user',
  status: 'active',
  max_concurrency: '',
  balance: '',
})

function toForm(u: User): UserForm {
  return {
    email: u.Email ?? '',
    password: '',
    role: u.Role ?? 'user',
    status: u.Status ?? 'active',
    max_concurrency: u.MaxConcurrency == null ? '' : String(u.MaxConcurrency),
    balance: u.Balance == null ? '' : String(u.Balance),
  }
}

// 创建体：email/password 必填；数值字段空 = 不发送（后端 settings 缺省）。
function toCreateBody(f: UserForm): UserCreate {
  const body: UserCreate = {
    email: f.email.trim(),
    password: f.password,
    role: f.role,
    status: f.status,
  }
  if (f.max_concurrency !== '') body.max_concurrency = Number(f.max_concurrency)
  if (f.balance !== '') body.balance = Number(f.balance)
  return body
}

// 更新体（UserUpdate 全可选）：role/status 为 Select 必有值，总是发送
// （读改写幂等）；数值字段空 = 不发送（后端视为未提供，保持不变）。
function toUpdateBody(f: UserForm): UserUpdate {
  const body: UserUpdate = {
    role: f.role,
    status: f.status,
  }
  if (f.max_concurrency !== '') body.max_concurrency = Number(f.max_concurrency)
  if (f.balance !== '') body.balance = Number(f.balance)
  return body
}

export default function Users() {
  const { t } = useTranslation()
  const qc = useQueryClient()
  // 供应商功能开关（加载中 / 失败按关闭）：角色筛选与表单的「供应商」选项读它。
  const { supplier } = useFeatures()

  // —— 列表：筛选/分页状态归 queryKey（排序白名单：id/email/role/status/
  // max_concurrency/created_at/updated_at——balance 不可排）——
  const [email, setEmail] = useState('')
  const [role, setRole] = useState<'all' | UserRole>('all')
  const [activeSort, setActiveSort] = useState<string | null>(null) // null = 无主动排序（默认 id desc）
  const [order, setOrder] = useState<SortOrder>('desc')
  const [offset, setOffset] = useState(0)
  const [limit, setLimit] = useState(20)

  const { data, isLoading, isError, error } = useQuery({
    queryKey: ['users', { limit, offset, email, role, sort: activeSort ?? 'id', order }],
    queryFn: () => api.listUsers({ limit, offset, email: email || undefined, role: role === 'all' ? undefined : role, sort: activeSort ?? 'id', order }),
  })
  const rows = data?.rows ?? []

  const resetPage = () => setOffset(0)
  // 每页条数变化 → 重置 offset。
  const changeLimit = (l: number) => { setLimit(l); resetPage() }
  const changeEmail = (v: string) => { setEmail(v); resetPage() }
  const changeRole = (v: string) => { setRole(v as 'all' | UserRole); resetPage() }
  // 列头三态：新列 → 降序；同列降序 → 升序；同列升序 → 取消（回默认 id desc）
  const onColumnToggle = (col: string) => {
    resetPage()
    if (activeSort !== col) {
      setActiveSort(col)
      setOrder('desc')
    } else if (order === 'desc') {
      setOrder('asc')
    } else {
      setActiveSort(null)
      setOrder('desc')
    }
  }
  const hasFilters = email !== '' || role !== 'all'
  const clearFilters = () => { setEmail(''); setRole('all'); resetPage() }
  // 角色筛选项（单一事实来源）：items（供 SelectValue 解析并显示标签）与下拉项共用，避免两处漂移
  const roleOptions: { value: 'all' | UserRole; label: string }[] = [{ value: 'all', label: t('users.allRoles') }, ...filterableRoles(supplier).map(r => ({ value: r, label: t(`users.role.${r}`) }))]
  const roleItems = Object.fromEntries(roleOptions.map((o) => [o.value, o.label]))

  // —— 创建/编辑 ——
  const [dialogOpen, setDialogOpen] = useState(false)
  const [editing, setEditing] = useState<User | null>(null)
  const [form, setForm] = useState<UserForm>(emptyForm())
  // 表单角色选项：开关关闭时不提供「供应商」，但正在编辑的用户当前就是供应商时保留（下拉
  // 能显示当前值，不改角色直接保存不会改掉它）。Select.items 与 SelectItem 同源于此。
  const formRoles = assignableRoles(supplier, editing?.Role)

  const openCreate = () => {
    setEditing(null)
    setForm(emptyForm())
    setDialogOpen(true)
  }
  const openEdit = (u: User) => {
    setEditing(u)
    setForm(toForm(u))
    setDialogOpen(true)
  }

  // —— 临时额度查看（行按钮 → 弹窗；全量视角，前端过滤有效行算合计）——
  const [tempUser, setTempUser] = useState<User | null>(null)
  const tempBalancesQ = useQuery({
    queryKey: ['admin', 'temp-balances', tempUser?.ID],
    // page_size 取后端上限 1000 拉全量（额度行通常个位数——避免截断致合计少算）
    queryFn: () => api.getAdminTempBalances({ user_id: tempUser!.ID!, page_size: 1000 }),
    enabled: tempUser != null,
  })
  const tempRows = tempBalancesQ.data?.rows ?? []
  // 有效合计：仅未过期（expires_at null = 永久）且正余额行——与 /user/temp-balances 同口径
  const tempActiveTotal = tempRows
    .filter((r) => r.amount_usd > 0 && (r.expires_at == null || new Date(r.expires_at) > new Date()))
    .reduce((s, r) => s + r.amount_usd, 0)

  // —— 余额变动记录查看（行按钮 → 弹窗；limit/offset 分页）——
  const [logUser, setLogUser] = useState<User | null>(null)
  const [logOffset, setLogOffset] = useState(0)
  const [logLimit, setLogLimit] = useState(20)
  const openLog = (u: User) => { setLogUser(u); setLogOffset(0) }
  const logQ = useQuery({
    queryKey: ['admin', 'balance-logs', logUser?.ID, { limit: logLimit, offset: logOffset }],
    queryFn: () => api.getUsersIdBalanceLogs(logUser!.ID!, { limit: logLimit, offset: logOffset }),
    enabled: logUser != null,
  })
  const logRows: BalanceLog[] = logQ.data?.rows ?? []

  const save = useMutation({
    mutationFn: (f: UserForm) =>
      editing ? api.updateUser(editing.ID!, toUpdateBody(f)) : api.createUser(toCreateBody(f)),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['users'] })
      setDialogOpen(false)
    },
  })
  // 启用/禁用 quick action（与 accounts 同款；无 DELETE API，不提供删除）。
  const toggleStatus = useMutation({
    mutationFn: (u: User) =>
      api.updateUser(u.ID!, { status: u.Status === 'disabled' ? 'active' : 'disabled' }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ['users'] }),
  })

  // —— 分组管理（替换语义：勾选 = 授予，未勾选 = 撤销）——
  const [groupsTarget, setGroupsTarget] = useState<User | null>(null)
  const [groupsChecked, setGroupsChecked] = useState<number[]>([])
  const [groupsMult, setGroupsMult] = useState<Record<number, AssignRowMult>>({})
  const [clearGroupsOpen, setClearGroupsOpen] = useState(false)

  // 全部组（组倍率/可见性展示；账号弹窗同款 limit:100 取全量）。
  const groupsAll = useQuery({
    queryKey: ['groups', 'user-groups-dialog'],
    queryFn: () => api.listGroups({ limit: 100 }),
    enabled: !!groupsTarget,
  })
  const allGroups = groupsAll.data?.rows ?? []
  // 公开组天然属于所有用户（无授予概念）：固定勾选、不进提交 body、无专属倍率。
  const publicGroupIds = new Set(allGroups.filter(g => g.Visibility === 'public').map(g => g.ID!))
  // 授予计数仅统计私有组勾选（公开组不计）。
  const grantedCount = groupsChecked.filter(id => !publicGroupIds.has(id)).length
  // 回显该用户的授予：后端读端点可能尚未实现（404）→ retry:false 快速降级，
  // 空预填充 + toast，弹窗照常可用（不崩溃）。
  const userGroupsEcho = useQuery({
    queryKey: ['user-groups', groupsTarget?.ID],
    queryFn: () => api.getUserGroups(groupsTarget!.ID!),
    enabled: !!groupsTarget,
    retry: false,
  })
  // 回显未就绪（加载中**或失败**）一律禁写：PUT /users/{id}/groups 是替换语义，
  // 拿「看起来是空」的勾选态提交 = 撤销该用户全部授予。失败不做降级（旧行为是
  // 失败后弹窗照常可交互，一点保存就清空）。
  const groupsEchoReady = !groupsTarget || userGroupsEcho.data !== undefined
  const groupsEchoBlocked = !!groupsTarget && !groupsEchoReady
  const groupsEchoLoading = groupsEchoBlocked && userGroupsEcho.isFetching

  // 回显成功 → 预填充勾选态 + 专属倍率初值（null/缺省 = 未设置）。
  useEffect(() => {
    if (!groupsTarget || !userGroupsEcho.data) return
    setGroupsChecked(userGroupsEcho.data.group_ids ?? [])
    const m: Record<number, AssignRowMult> = {}
    for (const [k, v] of Object.entries(userGroupsEcho.data.multipliers ?? {})) {
      const id = Number(k)
      m[id] = v == null ? { mult: '', cleared: true } : { mult: String(v), cleared: false }
    }
    setGroupsMult(m)
  }, [groupsTarget, userGroupsEcho.data])

  // 回显失败不再降级为可交互：错误与重试入口在对话框头部内联展示（见 JSX）。

  const openGroups = (u: User) => {
    setGroupsTarget(u)
    setGroupsChecked([])
    setGroupsMult({})
  }
  const toggleGroup = (id: number, on: boolean) =>
    setGroupsChecked(s => (on ? (s.includes(id) ? s : [...s, id]) : s.filter(x => x !== id)))
  const setGroupMult = (id: number, mult: string) => {
    // 填值即操作该组：private 未勾选时自动授予（专属倍率必然伴随组成员身份）。
    if (!publicGroupIds.has(id) && !groupsChecked.includes(id)) toggleGroup(id, true)
    setGroupsMult(m => ({ ...m, [id]: { mult, cleared: false } }))
  }
  const clearGroupMult = (id: number) => {
    if (!publicGroupIds.has(id) && !groupsChecked.includes(id)) toggleGroup(id, true)
    setGroupsMult(m => ({ ...m, [id]: { mult: '', cleared: true } }))
  }

  // multipliers 三态：勾选且填值 → 数字；勾选留空（未清除）→ 省略键（沿用当前值）；
  // 勾选且显式清除 → null（回退组倍率）。未列出组沿用当前值 ✓（契约 PUT 语义）。
  const saveUserGroups = useMutation({
    mutationFn: () => {
      // 有效组 = private 授予（勾选全量）∪ public 组中做了倍率操作的（专属倍率
      // 也存于授予表，需进 group_ids；无倍率操作的 public 组不进——天然属于所有用户）。
      const effectiveIds = groupsChecked.filter(id => !publicGroupIds.has(id))
      const muls: Record<string, number | null> = {}
      for (const pid of publicGroupIds) {
        const row = groupsMult[pid]
        if (row && (row.mult.trim() !== '' || row.cleared)) effectiveIds.push(pid)
      }
      for (const gid of effectiveIds) {
        const row = groupsMult[gid]
        const v = row?.mult.trim()
        if (v !== undefined && v !== '') {
          const n = Number(v)
          if (!Number.isFinite(n) || n < 0 || n > 10) throw new Error(t('groups.multiplierInvalid'))
          muls[String(gid)] = n
        } else if (row?.cleared) {
          muls[String(gid)] = null
        }
      }
      const body: UserGroupsBody = { group_ids: effectiveIds }
      if (Object.keys(muls).length > 0) body.multipliers = muls
      return api.setUserGroups(groupsTarget!.ID!, body)
    },
    onSuccess: (resp) => {
      qc.invalidateQueries({ queryKey: ['groups'] })
      qc.invalidateQueries({ queryKey: ['user-groups'] })
      // 空勾选提交 = 清空（契约语义）：toast 用清空文案，避免「已授予 0 组」歧义
      toast.add({
        title: t('users.groups.saved'),
        description: resp.group_ids.length > 0 ? t('users.groups.savedDesc', { count: resp.group_ids.length }) : t('users.groups.clearedDesc'),
        type: 'success',
      })
      setGroupsTarget(null)
    },
  })
  // 清空全部（确认后 group_ids=[] 直接提交）。
  const clearUserGroups = useMutation({
    mutationFn: () => api.setUserGroups(groupsTarget!.ID!, { group_ids: [] }),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ['groups'] })
      qc.invalidateQueries({ queryKey: ['user-groups'] })
      toast.add({ title: t('users.groups.saved'), description: t('users.groups.clearedDesc'), type: 'success' })
      setGroupsTarget(null)
      setClearGroupsOpen(false)
    },
  })

  const submit = () => {
    if (!form.email.trim() || (!editing && !form.password)) return
    save.mutate(form)
  }

  const errMsg = (e: unknown) => (e instanceof ApiUnauthorized ? null : (e as Error)?.message)
  // 用户表单（新建/编辑）：409 且为新建 = 邮箱已存在（编辑不改邮箱，其 409 是
  // 罕见的并发 CAS 冲突，仍走服务端文案）。
  const saveErrMsg = (): string | null => {
    if (!save.isError) return null
    if (save.error instanceof ApiUnauthorized) return null
    if (!editing && save.error instanceof ApiError && save.error.status === 409) return t('users.emailExists')
    return (save.error as Error)?.message ?? null
  }

  return (
    <div className="space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t('users.title')}</h1>
          <p className="text-sm text-muted-foreground">{t('users.subtitle')}</p>
        </div>
        <Button onClick={openCreate}><Plus /> {t('users.new')}</Button>
      </div>

      <ListToolbar
        name={email}
        onNameChange={changeEmail}
        placeholder={t('users.searchEmail')}
      >
        {/* 角色筛选（all = 不过滤） */}
        <Select items={roleItems} value={role} onValueChange={changeRole}>
          <SelectTrigger size="default" className="w-40 data-[size=default]:h-9" aria-label={t('users.filterRole')}>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {roleOptions.map((o) => (
              <SelectItem key={o.value} value={o.value} label={o.label}>{o.label}</SelectItem>
            ))}
          </SelectContent>
        </Select>
      </ListToolbar>

      {isError ? (
        <p className="text-sm text-destructive">{t('common.loadFailed', { message: (error as Error).message })}</p>
      ) : isLoading ? (
        <div className="space-y-2">
          {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-12" />)}
        </div>
      ) : rows.length === 0 ? (
        <motion.div initial={{ opacity: 0, y: 12 }} animate={{ opacity: 1, y: 0 }} transition={{ duration: 0.25 }}>
          <Card className="flex flex-col items-center gap-2 py-12 text-muted-foreground">
            <UserCog className="size-10" />
            <p className="font-medium">{hasFilters ? t('users.filterEmpty') : t('users.emptyTitle')}</p>
            {!hasFilters && <p className="text-sm">{t('users.emptyDesc')}</p>}
            {hasFilters ? (
              <Button className="mt-2" variant="outline" onClick={clearFilters}><Filter /> {t('list.reset')}</Button>
            ) : (
              <Button className="mt-2" onClick={openCreate}><Plus /> {t('users.new')}</Button>
            )}
          </Card>
        </motion.div>
      ) : (
        <>
          <ScrollArea data-od-id="table-scroll-users" className="rounded-[14px] border border-[rgba(19,45,83,0.26)] bg-[color:var(--glass-card-light)] shadow-[inset_0_1px_0_rgba(255,255,255,0.5),0_10px_36px_rgba(19,45,83,0.16)] backdrop-blur-[var(--glass-blur)] dark:bg-[color:var(--glass-card-dark)] dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.07),0_10px_36px_rgba(2,6,14,0.5)] dark:border-[rgba(148,180,220,0.32)]" showHorizontal>
            <Table className="min-w-[900px]" containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
              <TableHeader>
                <TableRow>
                  <SortableHeader field="id" label="ID" active={activeSort === 'id'} order={order} onToggle={onColumnToggle} />
                  <SortableHeader field="email" label={t('users.table.email')} active={activeSort === 'email'} order={order} onToggle={onColumnToggle} />
                  <SortableHeader field="role" label={t('users.table.role')} active={activeSort === 'role'} order={order} onToggle={onColumnToggle} />
                  <SortableHeader field="status" label={t('users.table.status')} active={activeSort === 'status'} order={order} onToggle={onColumnToggle} />
                  <SortableHeader field="max_concurrency" label={t('users.table.maxConcurrency')} active={activeSort === 'max_concurrency'} order={order} onToggle={onColumnToggle} className="text-right [&_button]:justify-end" />
                  <TableHead className="text-right">{t('users.table.balance')}</TableHead>
                  <SortableHeader field="created_at" label={t('users.table.createdAt')} active={activeSort === 'created_at'} order={order} onToggle={onColumnToggle} />
                  <TableHead className="text-right">{t('users.table.actions')}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody className="[&_td]:py-3">
                {rows.map(u => (
                  <TableRow key={u.ID}>
                    <TableCell className="tabular-nums">{u.ID}</TableCell>
                    <TableCell className="max-w-52 truncate" title={u.Email}>{u.Email}</TableCell>
                    <TableCell><RoleBadge role={u.Role} /></TableCell>
                    <TableCell><StatusBadge status={u.Status} /></TableCell>
                    <TableCell className="text-right tabular-nums">
                      {u.MaxConcurrency == null ? '—' : u.MaxConcurrency === 0 ? t('user.overview.unlimited') : u.MaxConcurrency}
                    </TableCell>
                    <TableCell className="text-right tabular-nums">{formatBalance(u.Balance)}</TableCell>
                    <TableCell className="text-xs text-muted-foreground whitespace-nowrap">{formatDateTime(u.CreatedAt)}</TableCell>
                    <TableCell className="text-right">
                      <div className="flex justify-end gap-1">
                        <Button variant="ghost" size="icon-sm" title={t('users.balanceLogs.button')} data-od-id="users-balance-logs" onClick={() => openLog(u)}><History /></Button>
                        <Button variant="ghost" size="icon-sm" title={t('users.tempBalances.button')} data-od-id="users-temp-balances" onClick={() => setTempUser(u)}><Coins /></Button>
                        <Button variant="ghost" size="icon-sm" title={t('users.groups.button')} onClick={() => openGroups(u)}><UsersRound /></Button>
                        <Button
                          variant="ghost"
                          size="icon-sm"
                          title={u.Status === 'disabled' ? t('users.enable') : t('users.disable')}
                          onClick={() => toggleStatus.mutate(u)}
                          disabled={toggleStatus.isPending}
                        >
                          {u.Status === 'disabled' ? <CircleCheck /> : <Ban />}
                        </Button>
                        <Button variant="ghost" size="icon-sm" title={t('common.edit')} onClick={() => openEdit(u)}><Pencil /></Button>
                      </div>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          </ScrollArea>
          <Pagination total={data?.total ?? 0} limit={limit} offset={offset} onOffsetChange={setOffset} onLimitChange={changeLimit} />
        </>
      )}

      {/* —— 创建/编辑对话框 —— */}
      <Dialog open={dialogOpen} onOpenChange={setDialogOpen}>
        <DialogContent className="sm:max-w-md">
          <DialogHeader>
            <DialogTitle>{editing ? t('users.editTitle', { id: editing.ID ?? 0 }) : t('users.newTitle')}</DialogTitle>
            <DialogDescription>{t('users.dialogDesc')}</DialogDescription>
          </DialogHeader>
          <div className="space-y-3">
            <div className="space-y-1.5">
              <Label htmlFor="usr-email">{t('users.emailLabel')}</Label>
              <Input
                id="usr-email"
                type="email"
                value={form.email}
                placeholder={t('users.emailPlaceholder')}
                onChange={e => setForm(f => ({ ...f, email: e.target.value }))}
                disabled={!!editing}
              />
              {editing && <p className="text-xs text-muted-foreground">{t('users.emailImmutable')}</p>}
            </div>
            {!editing && (
              <div className="space-y-1.5">
                <Label htmlFor="usr-password">{t('users.passwordLabel')}</Label>
                <Input
                  id="usr-password"
                  type="password"
                  value={form.password}
                  onChange={e => setForm(f => ({ ...f, password: e.target.value }))}
                />
                <p className="text-xs text-muted-foreground">{t('users.passwordHint')}</p>
              </div>
            )}
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label>{t('users.roleLabel')}</Label>
                <Select value={form.role} items={Object.fromEntries(formRoles.map(r => [r, t(`users.role.${r}`)]))} onValueChange={v => setForm(f => ({ ...f, role: v as UserRole }))}>
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {formRoles.map(r => <SelectItem key={r} value={r} label={t(`users.role.${r}`)}>{t(`users.role.${r}`)}</SelectItem>)}
                  </SelectContent>
                </Select>
              </div>
              <div className="space-y-1.5">
                <Label>{t('users.statusLabel')}</Label>
                <Select value={form.status} items={Object.fromEntries(STATUSES.map(s => [s, t(`status.${s}`)]))} onValueChange={v => setForm(f => ({ ...f, status: v as UserStatus }))}>
                  <SelectTrigger className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    {STATUSES.map(s => <SelectItem key={s} value={s} label={t(`status.${s}`)}>{t(`status.${s}`)}</SelectItem>)}
                  </SelectContent>
                </Select>
              </div>
            </div>
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="usr-max">{t('users.maxLabel')}</Label>
                <Input id="usr-max" type="number" min={0} value={form.max_concurrency} onChange={e => setForm(f => ({ ...f, max_concurrency: e.target.value }))} />
                <p className="text-xs text-muted-foreground">{t('users.maxHint')}</p>
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="usr-balance">{t('users.balanceLabel')}</Label>
                <Input id="usr-balance" type="number" min={0} step={0.01} value={form.balance} onChange={e => setForm(f => ({ ...f, balance: e.target.value }))} />
              </div>
            </div>
            {save.isError && saveErrMsg() && (
              <p className="text-sm text-destructive">{saveErrMsg()}</p>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setDialogOpen(false)} disabled={save.isPending}>{t('common.cancel')}</Button>
            <Button onClick={submit} disabled={save.isPending || !form.email.trim() || (!editing && !form.password)}>
              {save.isPending ? t('common.saving') : editing ? t('common.saveChanges') : t('common.create')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 临时额度查看：有效合计 + 全量列表（管理视角含过期/用尽） —— */}
      <Dialog open={!!tempUser} onOpenChange={o => { if (!o) { setTempUser(null) } }}>
        <DialogContent className="sm:max-w-lg overflow-hidden">
          <DialogHeader>
            <DialogTitle>{t('users.tempBalances.title', { name: tempUser?.Email ?? '' })}</DialogTitle>
            <DialogDescription>{t('users.tempBalances.desc')}</DialogDescription>
            {/* 空态不渲染合计（对齐 profile 参考形态） */}
            {tempRows.length > 0 && (
              <p className="text-sm font-medium">{t('users.tempBalances.total', { amount: formatUSD(tempActiveTotal) })}</p>
            )}
          </DialogHeader>
          {tempBalancesQ.isLoading ? (
            <div className="space-y-1.5">
              {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-9" />)}
            </div>
          ) : tempBalancesQ.isError ? (
            <p className="text-sm text-destructive">{t('common.loadFailed', { message: (tempBalancesQ.error as Error).message })}</p>
          ) : tempRows.length === 0 ? (
            <p className="py-6 text-center text-sm text-muted-foreground">{t('users.tempBalances.empty')}</p>
          ) : (
            <ScrollArea className="max-h-72 rounded-md border">
              <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
                <TableHeader>
                  <TableRow>
                    <TableHead className="text-right">{t('users.tempBalances.amount')}</TableHead>
                    <TableHead>{t('users.tempBalances.expiresAt')}</TableHead>
                    <TableHead>{t('users.tempBalances.note')}</TableHead>
                    <TableHead>{t('users.tempBalances.createdAt')}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {tempRows.map(r => (
                    <TableRow key={r.id}>
                      <TableCell className="text-right tabular-nums">{formatUSD(r.amount_usd)}</TableCell>
                      <TableCell className="whitespace-nowrap text-xs text-muted-foreground">
                        {r.expires_at == null ? t('user.profile.tempPermanent') : formatDateTime(r.expires_at)}
                      </TableCell>
                      <TableCell className="max-w-40 truncate text-xs text-muted-foreground" title={r.note ?? undefined}>{r.note ?? '—'}</TableCell>
                      <TableCell className="whitespace-nowrap text-xs text-muted-foreground">{formatDateTime(r.created_at)}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </ScrollArea>
          )}
        </DialogContent>
      </Dialog>

      {/* —— 余额变动记录：分页查看（永久余额的非 usage 变动：注册默认/管理面创建/管理面调整/兑换码） —— */}
      <Dialog open={!!logUser} onOpenChange={o => { if (!o) setLogUser(null) }}>
        <DialogContent className="sm:max-w-2xl overflow-hidden">
          <DialogHeader>
            <DialogTitle>{t('users.balanceLogs.title', { name: logUser?.Email ?? '' })}</DialogTitle>
            <DialogDescription>{t('users.balanceLogs.desc')}</DialogDescription>
          </DialogHeader>
          {logQ.isLoading ? (
            <div className="space-y-1.5">
              {Array.from({ length: 3 }).map((_, i) => <Skeleton key={i} className="h-9" />)}
            </div>
          ) : logQ.isError ? (
            <p className="text-sm text-destructive">{t('common.loadFailed', { message: (logQ.error as Error).message })}</p>
          ) : logRows.length === 0 ? (
            <p className="py-6 text-center text-sm text-muted-foreground">{t('users.balanceLogs.empty')}</p>
          ) : (
            <ScrollArea className="max-h-96 rounded-md border">
              <Table containerClassName="overflow-x-visible border-0 shadow-none rounded-none bg-transparent backdrop-blur-none">
                <TableHeader>
                  <TableRow>
                    <TableHead>{t('users.balanceLogs.col.time')}</TableHead>
                    <TableHead>{t('users.balanceLogs.col.source')}</TableHead>
                    <TableHead className="text-right">{t('users.balanceLogs.col.amount')}</TableHead>
                    <TableHead className="text-right">{t('users.balanceLogs.col.balanceAfter')}</TableHead>
                    <TableHead className="text-right">{t('users.balanceLogs.col.operator')}</TableHead>
                    <TableHead>{t('users.balanceLogs.col.note')}</TableHead>
                  </TableRow>
                </TableHeader>
                <TableBody>
                  {logRows.map(r => (
                    <TableRow key={r.ID}>
                      <TableCell className="whitespace-nowrap text-xs text-muted-foreground">{formatDateTime(r.CreatedAt)}</TableCell>
                      <TableCell className="whitespace-nowrap text-xs">{t(`users.balanceLogs.source.${r.Source}`)}</TableCell>
                      <TableCell className={cn('text-right tabular-nums', r.Amount < 0 ? 'text-destructive' : 'text-emerald-600 dark:text-emerald-400')}>
                        {formatLogAmount(r.Amount)}
                      </TableCell>
                      <TableCell className="text-right tabular-nums">{formatLogBalance(r.BalanceAfter)}</TableCell>
                      <TableCell className="text-right tabular-nums">{r.OperatorID === 0 ? '—' : r.OperatorID}</TableCell>
                      <TableCell className="max-w-40 truncate text-xs text-muted-foreground" title={r.Note ?? undefined}>{r.Note ?? '—'}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </ScrollArea>
          )}
          <Pagination
            total={logQ.data?.total ?? 0}
            limit={logLimit}
            offset={logOffset}
            onOffsetChange={setLogOffset}
            onLimitChange={l => { setLogLimit(l); setLogOffset(0) }}
            pageSizes={[10, 20, 50, 100]}
          />
        </DialogContent>
      </Dialog>

      {/* —— 分组管理：勾选 = 授予，未勾选 = 撤销（完整列表替换）+ 专属倍率三态 —— */}
      <Dialog open={!!groupsTarget} onOpenChange={o => { if (!o && !saveUserGroups.isPending && !clearUserGroups.isPending) { setGroupsTarget(null); setClearGroupsOpen(false) } }}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{t('users.groups.title', { name: groupsTarget?.Email ?? '' })}</DialogTitle>
            <DialogDescription>{t('users.groups.desc')}</DialogDescription>
            <p className="text-sm font-medium">{groupsEchoReady ? t('users.groups.count', { count: grantedCount }) : '\u00a0'}</p>
            {groupsEchoLoading && <p className="text-xs text-muted-foreground">{t('users.groups.echoLoading')}</p>}
            {groupsTarget && userGroupsEcho.isError && (
              <div className="flex items-start gap-2">
                <p className="text-sm text-destructive">{t('users.groups.echoBlocked')}</p>
                <Button variant="outline" size="sm" onClick={() => void userGroupsEcho.refetch()} disabled={userGroupsEcho.isFetching}>
                  {t('users.groups.retry')}
                </Button>
              </div>
            )}
            <p className="text-xs text-muted-foreground">{t('users.groups.multiplierHint')}</p>
          </DialogHeader>
          <div className="space-y-3">
            {groupsAll.isLoading ? (
              <div className="space-y-1.5">
                {Array.from({ length: 4 }).map((_, i) => <Skeleton key={i} className="h-9" />)}
              </div>
            ) : groupsAll.isError ? (
              <p className="text-sm text-destructive">{t('common.loadFailed', { message: (groupsAll.error as Error).message })}</p>
            ) : allGroups.length === 0 ? (
              <p className="py-6 text-center text-sm text-muted-foreground">{t('users.groups.empty')}</p>
            ) : (
              <ScrollArea className={cn('max-h-72 pr-1', groupsEchoBlocked && 'pointer-events-none opacity-50')}>
                <div className="space-y-1.5">
                {allGroups.map(g => {
                  const isPublic = g.Visibility === 'public'
                  const checked = groupsChecked.includes(g.ID!)
                  const row = groupsMult[g.ID!]
                  return (
                    <div key={g.ID} className="flex items-center gap-2.5 rounded-md border px-2 py-1.5">
                      <Checkbox
                        checked={checked || isPublic}
                        disabled={isPublic}
                        onCheckedChange={c => toggleGroup(g.ID!, c === true)}
                        aria-label={g.Name}
                        className={isPublic ? 'data-checked:border-muted-foreground/40 data-checked:bg-muted data-checked:text-muted-foreground' : undefined}
                      />
                      <span className="min-w-0 flex-1 truncate text-sm" title={g.Name}>{g.Name}</span>
                      <GroupVisibilityDot visibility={g.Visibility} />
                      <span className="w-14 shrink-0 text-right text-xs tabular-nums text-muted-foreground" title={t('groups.table.priceMultiplier')}>
                        {formatMultiplier(g.PriceMultiplier, t)}
                      </span>
                      <Input
                        type="number"
                        min={0}
                        max={10}
                        step={MIN_MULTIPLIER_STEP}
                        value={row?.mult ?? ''}
                        placeholder={t('groups.assignMultiplierPlaceholder')}
                        onChange={e => setGroupMult(g.ID!, e.target.value)}
                        className="h-7 w-24 text-xs"
                      />
                      <Button
                        variant="ghost"
                        size="icon-sm"
                        title={t('groups.assignMultiplierClear')}
                        disabled={!row?.mult && !row?.cleared}
                        onClick={() => clearGroupMult(g.ID!)}
                      >
                        <X />
                      </Button>
                      {row?.cleared && (
                        <span className="w-24 text-xs text-muted-foreground">{t('groups.assignMultiplierUnset')}</span>
                      )}
                    </div>
                  )
                })}
                </div>
              </ScrollArea>
            )}
            {saveUserGroups.isError && errMsg(saveUserGroups.error) && (
              <p className="text-sm text-destructive">{errMsg(saveUserGroups.error)}</p>
            )}
          </div>
          <DialogFooter>
            <Button variant="outline" onClick={() => setClearGroupsOpen(true)} disabled={saveUserGroups.isPending || groupsEchoBlocked}>
              {t('users.groups.clearAll')}
            </Button>
            <Button variant="outline" onClick={() => setGroupsTarget(null)} disabled={saveUserGroups.isPending}>{t('common.cancel')}</Button>
            <Button onClick={() => saveUserGroups.mutate()} disabled={saveUserGroups.isPending || groupsEchoBlocked}>
              {saveUserGroups.isPending ? t('common.saving') : t('common.save')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      {/* —— 清空全部组授予（确认后直接提交 group_ids: []） —— */}
      <Dialog open={clearGroupsOpen} onOpenChange={o => { if (!o && !clearUserGroups.isPending) setClearGroupsOpen(false) }}>
        <DialogContent className="sm:max-w-sm">
          <DialogHeader>
            <DialogTitle>{t('users.groups.clearAll')}</DialogTitle>
            <DialogDescription>{t('users.groups.clearAllDesc', { name: groupsTarget?.Email ?? '' })}</DialogDescription>
          </DialogHeader>
          {clearUserGroups.isError && errMsg(clearUserGroups.error) && (
            <p className="text-sm text-destructive">{errMsg(clearUserGroups.error)}</p>
          )}
          <DialogFooter>
            <Button variant="outline" onClick={() => setClearGroupsOpen(false)} disabled={clearUserGroups.isPending}>{t('common.cancel')}</Button>
            <Button variant="destructive" onClick={() => clearUserGroups.mutate()} disabled={clearUserGroups.isPending}>
              {clearUserGroups.isPending ? t('common.saving') : t('users.groups.clearAllConfirm')}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
