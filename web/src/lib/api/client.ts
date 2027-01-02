// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

// 薄 fetch 封装：token 注入、401 归一化、类型化返回（schema.d.ts 生成）。
// 响应字段为 Go 大写风格（ID/Name/...），前端按此使用，不做 camelCase 转换。
import type { components, operations } from './schema.d.ts'
import type { DeviceLoginCompleteFields } from '@/lib/device-login'
import { userAuth } from '@/lib/auth'
// 协议元数据（spec §18-2）的响应形状：字段元数据是 **UI 元数据**，`kind` 刻意是开集
// （openapi 不写 enum，否则协议新增 kind 时旧前端编译即红），故类型与消费点同住
// payment-form.ts，不塞进 codegen 产物。

// 类实现（原设计为 type 别名，但 throw new ApiError(...) 需要运行时值）
export class ApiError extends Error {
  status: number
  // 统计窗口拒绝的机读字段（spec §4.4(c)）：服务端在 400 体里把"哪个原因、
  // 实际读哪套存储、上限/保留期、判定后的生效窗口"一并给出。非统计错误全为
  // undefined（ErrorResponse 的这六个字段都是可选的）。带上它们的目的地是
  // "错误位旁显示服务端实际查的窗口"——客户端不猜、不重算。
  reason?: components['schemas']['ErrorResponse']['reason']
  effectiveFrom?: string
  effectiveTo?: string
  limitSeconds?: number
  retentionDays?: number
  // 报表 days 超运行时上限（K17）时服务端回带的 max_days：**前端据此收敛天数
  // 选择器**（clampStatsDays），不让选择器停在非法值。可选（仅此类 400 才有）。
  maxDays?: number
  constructor(status: number, message: string, detail?: { [K in keyof components['schemas']['ErrorResponse']]?: components['schemas']['ErrorResponse'][K] }) {
    super(message)
    this.status = status
    this.name = 'ApiError'
    this.reason = detail?.reason
    this.effectiveFrom = detail?.effective_from
    this.effectiveTo = detail?.effective_to
    this.limitSeconds = detail?.limit_seconds
    this.retentionDays = detail?.retention_days
    this.maxDays = detail?.max_days
  }
}

// —— 列表查询参数（三页通用 + 专属）——
export interface ListParams {
  limit?: number
  offset?: number
  name?: string
  sort?: string
  order?: 'asc' | 'desc'
}
export type TemplateListParams = ListParams
export interface AccountListParams extends ListParams {
  template_id?: number
  enabled?: boolean
  // 分组三态（spec 2026-11-17）：undefined = 缺席（不过滤）/ 0 = 未分组 / >0 = 该分组。
  // **不要**用「0 = 不过滤」读它——0 是「未分组」这一档。
  group_id?: number
}
export type GroupListParams = ListParams

// —— 日志/统计查询参数（usage/err 游标分页；from/to 必填）——
export interface UsageLogParams {
  limit?: number
  cursor?: number
  group_id?: number
  account_id?: number
  user_id?: number
  key_id?: number
  model?: string
  format?: string
  error_type?: string
  from: string
  to: string
}
export interface ErrLogParams extends UsageLogParams {
  status_code?: number
  exclude_aborts?: boolean
}
export class AbortFilterUnavailable extends Error {}
// 用户端无 user_id 过滤（服务端强制本人），也无 account_id（用户级契约不含该参数）
export type MyUsageLogParams = Omit<UsageLogParams, 'user_id' | 'account_id'>
export type MyErrLogParams = Omit<ErrLogParams, 'user_id' | 'account_id'>
// 统计窗口恰择一：绝对 from+to，或相对 window（时长串，如 24h/168h）。
// 用重载而不是「可选 from 再加可选 window」：一个调用点不能类型上同时给出
// 两者（服务端两态都给是 400 window_ambiguous）。
type AbsoluteWindow = { from: string; to: string }
type RelativeWindow = { window: string }
export type UserStatParams = (AbsoluteWindow | RelativeWindow) & {
  granularity?: 'hour' | 'day'
  model?: string
  timezone?: string
}

// 过滤 undefined/null/空串，返回 '' 或 '?k=v&...' 查询串。
export function toQuery(p?: object): string {
  if (!p) return ''
  const qs = new URLSearchParams()
  for (const [k, v] of Object.entries(p)) {
    if (v === undefined || v === null || v === '') continue
    qs.set(k, String(v))
  }
  const s = qs.toString()
  return s ? `?${s}` : ''
}

// base：管理端 '/api/admin' / 用户端 '/api/user'；token 统一由 userAuth 注入（一套登录态）。
// 架构约束：所有 API 统一收口于 /api/*，前端 SPA 与 API 无前缀重叠。
export class ApiClient {
  private base: string
  private getToken: () => string | null
  constructor(getToken: () => string | null, base: string = '/api/admin') {
    this.getToken = getToken
    this.base = base
  }

  // init.params 为 toQuery 产出的查询串（'' 或 '?k=v&...'），附加到 path 之后。
  private async request<T>(path: string, init?: RequestInit & { params?: string }): Promise<T> {
    const token = this.getToken()
    const { params, ...rest } = init ?? {}
    const headers: Record<string, string> = { 'Content-Type': 'application/json', ...(rest.headers as Record<string, string> | undefined) }
    if (token) headers['Authorization'] = `Bearer ${token}`
    const qs = params ?? ''
    const url = `${this.base}${path}${qs ? (qs.startsWith('?') ? qs : `?${qs}`) : ''}`
    const res = await fetch(url, { ...rest, headers })
    if (res.status === 401) throw new ApiUnauthorized()
    if (!res.ok) {
      const body = (await res.json().catch(() => null)) as components['schemas']['ErrorResponse'] | null
      throw new ApiError(res.status, body?.error ?? `HTTP ${res.status}`, body ?? undefined)
    }
    // DELETE /rules/{id} 等返回 204 无 body，不能 res.json()
    if (res.status === 204) return undefined as T
    return res.json() as Promise<T>
  }
  // —— 模板 ——
  listTemplates = (p?: TemplateListParams) => this.request<components['schemas']['TemplateListResponse']>('/templates', { params: toQuery(p) })
  // 单查（探测规则选择器的「名字回显」用）：已选 id 不在搜索结果里时补一次名字。
  // 404 只意味着「名字拿不到」——调用方回退 `#id`，不得据此断言「已删除」。
  getTemplate = (id: number) => this.request<components['schemas']['Template']>(`/templates/${id}`)
  createTemplate = (b: components['schemas']['TemplateCreate']) => this.request<components['schemas']['Template']>('/templates', { method: 'POST', body: JSON.stringify(b) })
  updateTemplate = (id: number, b: components['schemas']['TemplateCreate']) => this.request<components['schemas']['Template']>(`/templates/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  deleteTemplate = (id: number) => this.request<components['schemas']['DeletedResponse']>(`/templates/${id}`, { method: 'DELETE' })
  deleteTemplatesBatch = (ids: number[]) => this.request<components['schemas']['BatchDeleteResponse']>('/templates/batch-delete', { method: 'POST', body: JSON.stringify({ ids }) })
  updateTemplatesBatch = (ids: number[], fields: components['schemas']['TemplatePatch']) => this.request<components['schemas']['BatchUpdateResponse']>('/templates/batch-update', { method: 'POST', body: JSON.stringify({ ids, fields }) })
  getTemplateExt = (id: number) => this.request<components['schemas']['TemplateExt']>(`/templates/${id}/ext`)
  // opts.confirm = 出站传输降级确认令牌（`transport-downgrade`）。**只在用户确认后**
  // 才传：无条件带会让服务端 409 门形同虚设（写入是全列替换，降级必须有人点头）。
  putTemplateExt = (id: number, b: components['schemas']['TemplateExt'], opts?: { confirm?: string }) =>
    this.request<components['schemas']['TemplateExt']>(
      `/templates/${id}/ext${opts?.confirm ? `?confirm=${encodeURIComponent(opts.confirm)}` : ''}`,
      { method: 'PUT', body: JSON.stringify(b) },
    )
  // —— 上游模型目录（只读预览；不落库）——
  // 已存账号路径：用该模板下已保存账号的密钥（服务端选号，前端不传任何 base_url/key）。
  // **该 op 契约里没有请求体，服务端不读 body**：这里发 `{}` 只为与其它 POST 调用
  // 形状一致（不是解码要求——只有预览那个 `POST /templates/upstream-models` 走
  // `decodeBody` 严格解码）。
  fetchTemplateUpstreamModels = (id: number) =>
    this.request<components['schemas']['UpstreamModelsResponse']>(`/templates/${id}/upstream-models`, { method: 'POST', body: '{}' })
  // 预览路径：现填 base_url + key（key 只活在这一条请求体里，服务端不落库、不回显）。
  fetchUpstreamModels = (b: components['schemas']['UpstreamModelsPreviewBody']) =>
    this.request<components['schemas']['UpstreamModelsResponse']>('/templates/upstream-models', { method: 'POST', body: JSON.stringify(b) })
  // —— 账号 ——
  listAccounts = (p?: AccountListParams) => this.request<components['schemas']['AccountListResponse']>('/accounts', { params: toQuery(p) })
  // 单查（同上：选择器名字回显；404 只是名字未知，不是删除证据）。
  getAccount = (id: number) => this.request<components['schemas']['Account']>(`/accounts/${id}`)
  createAccount = (b: components['schemas']['AccountCreate']) => this.request<components['schemas']['Account']>('/accounts', { method: 'POST', body: JSON.stringify(b) })
  // 部分更新（三态：缺席 = 不变；可空标量 null = 清空、'' = 400；集合 null = 不变、[] = 清空；
  // 不可空标量 null = 400）。ifMatch 缺席 = 不做前置条件检查；陈旧 → 412。
  updateAccount = (id: number, b: components['schemas']['AccountConfigPatch'], ifMatch?: number) =>
    this.request<components['schemas']['Account']>(`/accounts/${id}`, {
      method: 'PATCH',
      body: JSON.stringify(b),
      ...(ifMatch != null ? { headers: { 'If-Match': `"${ifMatch}"` } } : {}),
    })
  deleteAccount = (id: number) => this.request<components['schemas']['DeletedResponse']>(`/accounts/${id}`, { method: 'DELETE' })
  deleteAccountsBatch = (ids: number[]) => this.request<components['schemas']['BatchDeleteResponse']>('/accounts/batch-delete', { method: 'POST', body: JSON.stringify({ ids }) })
  updateAccountsBatch = (ids: number[], fields: components['schemas']['AccountConfigPatch']) => this.request<components['schemas']['AccountBatchUpdateResponse']>('/accounts/batch-update', { method: 'POST', body: JSON.stringify({ ids, fields }) })
  // —— 失效恢复（/recover）：清 failed_at/last_error/failure_source；expected_revision 过期 → 409，
  // 前端须重读账号后重试；响应回显新代际 Account ——
  recoverAccount = (id: number, b: components['schemas']['AccountRecoverBody']) => this.request<components['schemas']['Account']>(`/accounts/${id}/recover`, { method: 'POST', body: JSON.stringify(b) })
  testAccount = (id: number, b: components['schemas']['AccountTestRequest']) => this.request<components['schemas']['AccountTestResult']>(`/accounts/${id}/test`, { method: 'POST', body: JSON.stringify(b) })
  // —— 出口代理池（spec proxy-pool §6）——
  // 管理面 = adminApi（'/api/admin/proxies'，六个 op 走 admin tag）；
  // 供应商面 = supplierApi（base '/api/user/supplier' ⇒ '/api/user/supplier/proxies'，
  // 六个 op 走 supplier tag）。两条路径互不重叠（tag 结构性 default-deny），但**请求形状
  // 完全相同**，故这里只写一份相对路径方法——切 base 即切作用域（与账号页同款惯例）。
  // 三态（password/username/enabled/remark 缺省 = 不变）由 lib/proxy-form 的
  // buildProxyPayload 投影，本层只负责发请求。
  listProxies = (p: { limit: number; offset: number; search: string }, signal: AbortSignal) =>
    this.request<components['schemas']['ProxyListResponse']>('/proxies', { params: toQuery(p), signal })
  createProxy = (b: components['schemas']['ProxyConfig']) =>
    this.request<components['schemas']['Proxy']>('/proxies', { method: 'POST', body: JSON.stringify(b) })
  updateProxy = (id: number, b: components['schemas']['ProxyConfig']) =>
    this.request<components['schemas']['Proxy']>(`/proxies/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  deleteProxy = (id: number) =>
    this.request<components['schemas']['DeletedResponse']>(`/proxies/${id}`, { method: 'DELETE' })
  // 探测：拨不通**不是** API 错误（后端 200 + last_probe_ok=false + 已脱敏错误），
  // 调用方把结论显示在行内，不要弹失败 toast。
  probeProxy = (id: number) =>
    this.request<components['schemas']['Proxy']>(`/proxies/${id}/probe`, { method: 'POST' })
  // 批量导入（spec-proxy-import）：请求体是 `{rows}`，行 = ProxyConfig（没有第二个写模型）。
  // 响应**恒 200**（请求合法即成功）：逐行结果在 body 里，失败的行看 rows[i].reason/error。
  importProxies = (rows: components['schemas']['ProxyConfig'][]) =>
    this.request<components['schemas']['ProxyImportResponse']>('/proxies/import', {
      method: 'POST',
      body: JSON.stringify({ rows }),
    })
  // —— 分组 ——
  listGroups = (p?: GroupListParams) => this.request<components['schemas']['GroupListResponse']>('/groups', { params: toQuery(p) })
  // 单查（同上：选择器名字回显；404 只是名字未知，不是删除证据）。
  getGroup = (id: number) => this.request<components['schemas']['Group']>(`/groups/${id}`)
  createGroup = (b: components['schemas']['GroupCreate']) => this.request<components['schemas']['Group']>('/groups', { method: 'POST', body: JSON.stringify(b) })
  updateGroup = (id: number, b: components['schemas']['GroupCreate']) => this.request<components['schemas']['Group']>(`/groups/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  deleteGroup = (id: number) => this.request<components['schemas']['DeletedResponse']>(`/groups/${id}`, { method: 'DELETE' })
  deleteGroupsBatch = (ids: number[]) => this.request<components['schemas']['BatchDeleteResponse']>('/groups/batch-delete', { method: 'POST', body: JSON.stringify({ ids }) })
  updateGroupsBatch = (ids: number[], fields: components['schemas']['GroupPatch']) => this.request<components['schemas']['BatchUpdateResponse']>('/groups/batch-update', { method: 'POST', body: JSON.stringify({ ids, fields }) })
  // —— 分组价格覆盖（spec group-price-override §9.1）：稀疏、无分页；model 走
  //    查询参数（模型名可含 "/"，禁路径拼接）。rules: [] = 删除；mode 仅自立价发送。
  //    Model 投影语义：全局基底存在时读面恒 Mode=null（陈旧值被忽略）。 ——
  listGroupPriceOverrides = (id: number) => this.request<components['schemas']['GroupPriceOverrideListResponse']>(`/groups/${id}/prices`)
  getGroupPriceOverride = (id: number, model: string) => this.request<components['schemas']['GroupPriceOverride']>(`/groups/${id}/prices/entry`, { params: toQuery({ model }) })
  putGroupPriceOverride = (id: number, model: string, b: components['schemas']['GroupPriceOverrideUpsert']) => this.request<components['schemas']['GroupPriceOverride']>(`/groups/${id}/prices/entry`, { method: 'PUT', params: toQuery({ model }), body: JSON.stringify(b) })
  deleteGroupPriceOverride = (id: number, model: string) => this.request<components['schemas']['DeletedResponse']>(`/groups/${id}/prices/entry`, { method: 'DELETE', params: toQuery({ model }) })
  getAccountGroups = (id: number) => this.request<components['schemas']['AccountGroupsResponse']>(`/accounts/${id}/groups`)
  getAccountExt = (id: number) => this.request<components['schemas']['AccountExt']>(`/accounts/${id}/ext`)
  // 账号级探测条件投影（spec probe-conditions §4.2）：`items` = `account_conditions`
  // 的**批末快照**，`labels` 由 `probe_rule_state` **现算**。两者不同数据源，允许
  // 在 ≤1 个探测 interval 窗口内不一致——调用方不得把它当成错误或做前端「对账」。
  // 供应商面无该端点（spec §11 U7）⇒ 只在管理面作用域调用。
  getAccountConditions = (id: number) =>
    this.request<components['schemas']['AccountConditionsResponse']>(`/accounts/${id}/conditions`)
  putAccountExt = (id: number, b: components['schemas']['AccountExt']) => this.request<components['schemas']['AccountExt']>(`/accounts/${id}/ext`, { method: 'PUT', body: JSON.stringify(b) })
  // —— 账号用量聚合：窗口与 from/to 恰择一（无「缺省 = 当天」）。预设发
  //     window 时长串（服务端自持 now 取整点）；自定义绝对区间发 from+to。
  // codex 账号附带上游额度快照（upstream）；api-key/无凭据账号恒 null。
  listAccountsUsage(accountIds: number[], p: AbsoluteWindow & { timezone?: string }): Promise<components['schemas']['AccountsUsageResponse']>
  listAccountsUsage(accountIds: number[], p: RelativeWindow & { timezone?: string }): Promise<components['schemas']['AccountsUsageResponse']>
  listAccountsUsage(accountIds: number[], p: (AbsoluteWindow | RelativeWindow) & { timezone?: string }) {
    return this.request<components['schemas']['AccountsUsageResponse']>('/accounts/usage', {
      params: toQuery({ account_ids: accountIds.join(','), ...p }),
    })
  }
  // —— codex 凭据批量导入（行级失败归 failed——HTTP 恒 200）——
  importCodexOauthAccounts = (b: components['schemas']['CodexOAuthImportBody']) => this.request<components['schemas']['ImportResult']>('/accounts/batch-import-codex-oauth', { method: 'POST', body: JSON.stringify(b) })
  importCodexPatAccounts = (b: components['schemas']['CodexPATImportBody']) => this.request<components['schemas']['ImportResult']>('/accounts/batch-import-codex-pat', { method: 'POST', body: JSON.stringify(b) })
  // —— shared ChatGPT/BPS device login (manual completion; no polling) ——
  // BPS DeviceProfile generation is server-side in bps-sdk; the browser sends no profile.
  startCodexDeviceLogin = (provider?: 'bps') => this.request<components['schemas']['CodexDeviceLoginStart']>(
    '/accounts/codex-device-login',
    provider === 'bps' ? { method: 'POST', body: JSON.stringify({ provider }) } : { method: 'POST' },
  )
  completeCodexDeviceLogin = (b: components['schemas']['CodexDeviceLoginCompleteBody'] & DeviceLoginCompleteFields) =>
    this.request<components['schemas']['CodexDeviceLoginResult']>('/accounts/codex-device-login/complete', { method: 'POST', body: JSON.stringify(b) })
  // —— SIWC 登录（Sign in with ChatGPT，spec codex-siwc-login §4.2）——
  // 与设备码登录**不同**：两段式（发起拿授权页 URL + 待授权状态 → 用户在新窗口授权
  // → 把浏览器地址栏的回调链接粘回来换码）。服务端不存登录会话：`pending` 由浏览器
  // 持有并原样回传，因此 start 的响应就是 complete 的入参来源。
  // 两个 API base 共用这一对相对路径（'/api/admin' ↔ '/api/user/supplier'）。
  startCodexSIWCLogin = (b: components['schemas']['SIWCLoginStart']) =>
    this.request<components['schemas']['SIWCLoginResult']>('/accounts/codex-siwc-login', { method: 'POST', body: JSON.stringify(b) })
  completeCodexSIWCLogin = (b: components['schemas']['SIWCLoginCompleteBody']) =>
    this.request<components['schemas']['SIWCLoginResult']>('/accounts/codex-siwc-login/complete', { method: 'POST', body: JSON.stringify(b) })
  // —— 规则 ——
  listRules = (p?: { enabled?: boolean }) => this.request<components['schemas']['RuleListResponse']>('/rules', { params: toQuery(p) })
  createRule = (b: components['schemas']['RuleCreate']) => this.request<components['schemas']['Rule']>('/rules', { method: 'POST', body: JSON.stringify(b) })
  updateRule = (id: number, b: components['schemas']['RulePatch']) => this.request<components['schemas']['Rule']>(`/rules/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  deleteRule = (id: number) => this.request<components['schemas']['DeletedResponse']>(`/rules/${id}`, { method: 'DELETE' })
  deleteRulesBatch = (ids: number[]) => this.request<components['schemas']['BatchDeleteResponse']>('/rules/batch-delete', { method: 'POST', body: JSON.stringify({ ids }) })

  // —— 探测规则（spec-probe-rules）——规则测试也走这里：它返回原样回执 + 判定旁注。
  listProbeRules = () => this.request<components['schemas']['ProbeRuleListResponse']>('/probe-rules')
  createProbeRule = (b: components['schemas']['ProbeRuleInput']) =>
    this.request<components['schemas']['ProbeRule']>('/probe-rules', { method: 'POST', body: JSON.stringify(b) })
  getProbeRule = (id: number) => this.request<components['schemas']['ProbeRule']>(`/probe-rules/${id}`)
  updateProbeRule = (id: number, b: components['schemas']['ProbeRuleInput']) =>
    this.request<components['schemas']['ProbeRule']>(`/probe-rules/${id}`, { method: 'PATCH', body: JSON.stringify(b) })
  // 204 无 body：request 已按状态码返回 undefined。
  deleteProbeRule = (id: number) => this.request<void>(`/probe-rules/${id}`, { method: 'DELETE' })
  // grid 按账号分页，与按格筛选的 rule_id / account_id / label 互斥。
  listProbeRuleStates = (p: { rule_id?: number; account_id?: number; label?: string; grid?: components['schemas']['ProbeRuleGridView']; limit?: number; offset?: number }) =>
    this.request<components['schemas']['ProbeRuleStateListResponse']>('/probe-rules/states', { params: toQuery(p) })
  // 规则测试：不落库、不推进状态机。skipped=true 表示本轮没探（忙），不是 fail。
  runProbeRuleOnce = (id: number, b?: components['schemas']['ProbeRuleRunRequest']) =>
    this.request<components['schemas']['ProbeRuleRunResult']>(`/probe-rules/${id}/run`, { method: 'POST', body: JSON.stringify(b ?? {}) })
  // —— 会话风控 ——
  getRiskPolicy = (signal: AbortSignal) => this.request<components['schemas']['RiskPolicy']>('/risk/policy', { signal })
  updateRiskPolicy = (policy: components['schemas']['RiskPolicy']) =>
    this.request<components['schemas']['RiskPolicy']>('/risk/policy', { method: 'PUT', body: JSON.stringify(policy) })
  searchRiskSessions = (filter: components['schemas']['RiskFilter'], signal: AbortSignal) =>
    this.request<components['schemas']['RiskPage']>('/risk/sessions/search', { method: 'POST', body: JSON.stringify(filter), cache: 'no-store', signal })
  releaseRiskSession = (id: components['schemas']['RiskRecordID']) =>
    this.request<void>(`/risk/sessions/${encodeURIComponent(id)}`, { method: 'DELETE' })

  // —— 日志 / 统计 ——
  getUsageLogs = (p: UsageLogParams) => this.request<components['schemas']['LogsResponse']>('/usage_logs', { params: toQuery(p) })
  // 混部时每页都要确认；在交给游标缓存之前拒收，翻页和补链也不能绕过。
  private async errLogPage<T extends components['schemas']['ErrLogsResponse'] | components['schemas']['UserErrLogsResponse']>(p: ErrLogParams) {
    const page = await this.request<T>('/err_logs', { params: toQuery(p) })
    if (p.exclude_aborts && page?.aborts_excluded !== true) throw new AbortFilterUnavailable()
    return page
  }
  getErrLogs = (p: ErrLogParams) => this.errLogPage<components['schemas']['ErrLogsResponse']>(p)
  // —— 统计 v2（全部可选 `timezone`：浏览器 IANA 名——服务端按该时区聚合桶界；
  //     top 无时间分组、from/to 仍必填，不接受 window）——
  getStatsTrend(p: AbsoluteWindow & { granularity: 'hour' | 'day'; group_id?: number; model?: string; timezone?: string }): Promise<components['schemas']['StatTrendPoint'][]>
  getStatsTrend(p: RelativeWindow & { granularity: 'hour' | 'day'; group_id?: number; model?: string; timezone?: string }): Promise<components['schemas']['StatTrendPoint'][]>
  getStatsTrend(p: (AbsoluteWindow | RelativeWindow) & { granularity: 'hour' | 'day'; group_id?: number; model?: string; timezone?: string }) {
    return this.request<components['schemas']['StatTrendPoint'][]>('/stats/trend', { params: toQuery(p) })
  }
  getStatsTop = (p: { from: string; to: string; entity: 'account' | 'user' | 'key'; by: 'cost' | 'requests' | 'tokens'; limit?: number; timezone?: string }) =>
    this.request<components['schemas']['StatTopEntry'][]>('/stats/top', { params: toQuery(p) })
  getStatsEntityTrend(p: AbsoluteWindow & { entity: 'account' | 'user' | 'key'; id: number; granularity: 'hour' | 'day'; model?: string; timezone?: string }): Promise<components['schemas']['StatTrendPoint'][]>
  getStatsEntityTrend(p: RelativeWindow & { entity: 'account' | 'user' | 'key'; id: number; granularity: 'hour' | 'day'; model?: string; timezone?: string }): Promise<components['schemas']['StatTrendPoint'][]>
  getStatsEntityTrend(p: (AbsoluteWindow | RelativeWindow) & { entity: 'account' | 'user' | 'key'; id: number; granularity: 'hour' | 'day'; model?: string; timezone?: string }) {
    return this.request<components['schemas']['StatTrendPoint'][]>('/stats/entity-trend', { params: toQuery(p) })
  }
  getStatsTTFT(p: AbsoluteWindow & { entity?: 'account' | 'user' | 'key'; id?: number; model?: string; timezone?: string }): Promise<components['schemas']['StatTTFTSummary']>
  getStatsTTFT(p: RelativeWindow & { entity?: 'account' | 'user' | 'key'; id?: number; model?: string; timezone?: string }): Promise<components['schemas']['StatTTFTSummary']>
  getStatsTTFT(p: (AbsoluteWindow | RelativeWindow) & { entity?: 'account' | 'user' | 'key'; id?: number; model?: string; timezone?: string }) {
    return this.request<components['schemas']['StatTTFTSummary']>('/stats/ttft', { params: toQuery(p) })
  }
  // 统计能力（本部署能查多久）：per-deployment 常量，无参数、只读。选择器裁剪与
  // TTFT 窗口上限的唯一来源——调用方 staleTime 设为无限（"可按部署缓存"）。
  getStatsCapabilities = () =>
    this.request<components['schemas']['StatsCapabilities']>('/stats/capabilities')
  // —— 用户管理 ——
  listUsers = (p?: { limit?: number; offset?: number; email?: string; role?: components['schemas']['UserRole']; supplier_surface?: boolean; sort?: string; order?: 'asc' | 'desc' }) => this.request<components['schemas']['UserListResponse']>('/users', { params: toQuery(p) })
  createUser = (b: components['schemas']['UserCreate']) => this.request<components['schemas']['User']>('/users', { method: 'POST', body: JSON.stringify(b) })
  updateUser = (id: number, b: components['schemas']['UserUpdate']) => this.request<components['schemas']['User']>(`/users/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  setGroupAssignments = (id: number, b: components['schemas']['GroupAssignmentsBody']) => this.request<components['schemas']['GroupAssignmentsResponse']>(`/groups/${id}/assignments`, { method: 'PUT', body: JSON.stringify(b) })
  getGroupAssignments = (id: number) => this.request<components['schemas']['GroupAssignmentsResponse']>(`/groups/${id}/assignments`)
  getUserGroups = (id: number) => this.request<components['schemas']['UserGroupsResponse']>(`/users/${id}/groups`)
  setUserGroups = (id: number, b: components['schemas']['UserGroupsBody']) => this.request<components['schemas']['UserGroupsResponse']>(`/users/${id}/groups`, { method: 'PUT', body: JSON.stringify(b) })
  // —— 组织政策轴（spec 2026-12-12-org-shared-balance P1，/app/organizations）——
  // 成员与组织级分组授予都是**替换式**（未列出即移除/撤销，空数组 = 清空授予）；
  // 倍率在 API 边界是正常值（1.5 = ×1.5），内部万分数由 handler 换算。
  //
  // 列表契约（org-admin-completeness S2）：**裸数组 → `{items, total}` 信封**（破坏性
  // 变更，生成物同批更新）；`search` 同时匹配组织名与成员/owner 邮箱、`status` 缺省 =
  // 全部（非法值服务端 400，不是静默忽略）、`limit` 裁剪到 [1,200]、`offset` 负数归零。
  // 参数装配的唯一实现在 `lib/org-admin.ts`（`orgListParams`），调用点不自己拼。
  listOrganizations = (p?: { search?: string; status?: 'active' | 'disabled'; limit?: number; offset?: number }) =>
    this.request<components['schemas']['OrganizationList']>('/organizations', { params: toQuery(p) })
  createOrganization = (b: components['schemas']['OrganizationCreate']) => this.request<components['schemas']['Organization']>('/organizations', { method: 'POST', body: JSON.stringify(b) })
  getOrganization = (id: number) => this.request<components['schemas']['OrganizationDetail']>(`/organizations/${id}`)
  patchOrganization = (id: number, b: components['schemas']['OrganizationPatch']) => this.request<components['schemas']['Organization']>(`/organizations/${id}`, { method: 'PATCH', body: JSON.stringify(b) })
  setOrganizationMembers = (id: number, b: components['schemas']['OrganizationMembersBody']) => this.request<components['schemas']['OrganizationMembersResponse']>(`/organizations/${id}/members`, { method: 'PUT', body: JSON.stringify(b) })
  setOrganizationGroupAssignments = (id: number, b: components['schemas']['OrganizationGroupAssignmentsBody']) => this.request<components['schemas']['OrganizationGroupAssignmentsResponse']>(`/organizations/${id}/group-assignments`, { method: 'PUT', body: JSON.stringify(b) })
  // —— 组织报表（P5；纯只读、聚合桶读面）——
  // days 上限 = 运行时 stats_retention_days（K17）：选择器由 stats/capabilities 的
  // max_days 派生，超限 400 的错误体带 max_days（前端不写死天数）。
  getOrganizationReconciliation = (id: number) => this.request<components['schemas']['OrganizationReconciliation']>(`/organizations/${id}/reconciliation`)
  getOrganizationUsage = (id: number, p?: { days?: number; model?: string }) => this.request<components['schemas']['OrganizationUsageReport']>(`/organizations/${id}/usage`, { params: toQuery(p) })
  getOrganizationUsageByGroup = (id: number, p?: { days?: number; group_id?: number }) => this.request<components['schemas']['OrganizationUsageGroupReport']>(`/organizations/${id}/usage/by-group`, { params: toQuery(p) })
  // —— 密钥（管理端脱敏搜索列表——不含 key 明文；/app/logs 筛选候选消费；
  //     user_id/group_id 关联收窄：已选筛选条件下候选限缩到该用户/分组）——
  listKeys = (p?: { limit?: number; offset?: number; name?: string; user_id?: number; group_id?: number; sort?: string; order?: 'asc' | 'desc' }) => this.request<components['schemas']['AdminKeyListResponse']>('/keys', { params: toQuery(p) })
  // —— 设置 ——
  getSettings = () => this.request<components['schemas']['Setting'][]>('/settings')
  updateSetting = (b: components['schemas']['SettingUpdate']) => this.request<components['schemas']['Setting'][]>('/settings', { method: 'PUT', body: JSON.stringify(b) })
  // —— 兑换码 ——
  listRedemptionCodes = (p?: { page?: number; page_size?: number; type?: string; status?: string; sort?: string; order?: 'asc' | 'desc' }) => this.request<components['schemas']['RedemptionCodeListResponse']>('/redemption-codes', { params: toQuery(p) })
  generateRedemptionCodes = (b: components['schemas']['GenerateRequest']) => this.request<components['schemas']['GenerateResponse']>('/redemption-codes', { method: 'POST', body: JSON.stringify(b) })
  deactivateRedemptionCode = (id: number) => this.request<components['schemas']['DeactivateResponse']>(`/redemption-codes/${id}/deactivate`, { method: 'POST' })
  deactivateRedemptionCodesBatch = (ids: number[]) => this.request<components['schemas']['BatchDeactivateResponse']>('/redemption-codes/batch-deactivate', { method: 'POST', body: JSON.stringify({ ids }) })
  getRedemptionCodeUses = (id: number, p?: { limit?: number; offset?: number }) =>
    this.request<components['schemas']['RedemptionUseListResponse']>(`/redemption-codes/${id}/uses`, { params: toQuery(p) })
  // —— 定价（统一 prices API：mode token|call|image 覆盖旧三表）——
  syncPricing = () => this.request<components['schemas']['PricingSyncResponse']>('/pricing/sync', { method: 'POST' })
  syncPricingPreview = () => this.request<components['schemas']['PricingSyncPreviewResponse']>('/pricing/sync/preview', { method: 'POST' })
  listPriceEntries = (p?: { page?: number; page_size?: number; mode?: string; source?: string; provider?: string; model?: string; sort?: string; order?: 'asc' | 'desc' }) => this.request<components['schemas']['PriceEntryListResponse']>('/prices', { params: toQuery(p) })
  // 模型 ID 含 "/"（openai/gpt-5.6-sol）——一律查询参数，禁路径拼接
  getPriceEntry = (model: string) => this.request<components['schemas']['PriceEntry']>('/prices/entry', { params: toQuery({ model }) })
  upsertPriceEntry = (model: string, b: components['schemas']['PriceEntryUpsert']) => this.request<components['schemas']['PriceEntry']>('/prices/entry', { method: 'PUT', params: toQuery({ model }), body: JSON.stringify(b) })
  deletePriceEntry = (model: string) => this.request<components['schemas']['DeletedResponse']>('/prices/entry', { method: 'DELETE', params: toQuery({ model }) })
  listPriceVariants = (model: string) => this.request<components['schemas']['PriceVariantListResponse']>('/prices/variants', { params: toQuery({ model }) })
  putPriceVariants = (model: string, b: components['schemas']['PriceVariantListRequest']) => this.request<components['schemas']['PriceVariantListResponse']>('/prices/variants', { method: 'PUT', params: toQuery({ model }), body: JSON.stringify(b) })
  deletePriceVariants = (model: string) => this.request<components['schemas']['DeletedResponse']>('/prices/variants', { method: 'DELETE', params: toQuery({ model }) })
  // —— 管理端总览（/api/admin/overview + /api/admin/users-top；聚合面 30s / 实时面 2s
  // 服务端 TTL 缓存，dashboard 轮询频率下无陈旧感）——
  getOverview = (p?: { days?: number; group_id?: number; timezone?: string }) => this.request<components['schemas']['OverviewResponse']>('/overview', { params: toQuery(p) })
  getUsersTop = (p?: { top?: number }) => this.request<components['schemas']['UsersTopResponse']>('/users-top', { params: toQuery(p) })
  // —— 运维观测（/api/admin/ops/workers；管理端专属，契约 ops tag 生成类型）——
  getOpsWorkers = () => this.request<components['schemas']['WorkersResponse']>('/ops/workers')
  // 请求链（spec 2026-11-18 §4/§4bis）：入口只有日志页的 request_id 单元格。
  // request_id 可能带 "#rK" 轮次后缀 ⇒ **必须** encodeURIComponent（否则 # 之后
  // 会被当成 fragment 丢掉，服务端拿到截断的 id 返回空链）。
  // from/to 缺省 = 服务端 now ∓ 24h（跨度上限 7 天）；页面按行 created_at 给 ±1h。
  getAttemptChain = (requestId: string, p?: { from?: string; to?: string }) =>
    this.request<components['schemas']['AttemptChainResponse']>(`/ops/attempts/${encodeURIComponent(requestId)}`, { params: toQuery(p) })
  // —— 智能路由观测面（rollup 聚合 + 当前计划投影，只读）——
  getRoutingFlow = (p: { route: string; from: string; to: string; offset?: number; limit?: number; accounts?: number }) =>
    this.request<components['schemas']['RoutingFlowResponse']>('/routing/flow', { params: toQuery(p) })
  getRoutingFrontier = (p: { route: string; from: string; to: string; offset?: number; limit?: number }) =>
    this.request<components['schemas']['RoutingFrontierResponse']>('/routing/frontier', { params: toQuery(p) })
  // 重试聚合（routing_flow_fact 只读）：route 缺省 = 窗口内全部观测到的 route
  // （服务端上限 200，超限 400 要求显式 route）。四个比值 null = 分母为 0——
  // 页面必须显示 —，不得折成 0（契约 nullable，gen:api 已生成）。
  getRoutingRetry = (p: { route?: string; from: string; to: string }) =>
    this.request<components['schemas']['RoutingRetryResponse']>('/routing/retry', { params: toQuery(p) })
  // observed_from/observed_to 成对给出时，routes 只保留半开窗口 [from,to) 内有流量的
  // 已发布路由（单端 → 服务端 400）。gen:api 只重生 schema.d.ts，故手写 params 须同步。
  getRoutingPlan = (p?: { search?: string; route?: string; observed_from?: string; observed_to?: string; offset?: number; limit?: number; candidates_offset?: number; candidates_limit?: number }) =>
    this.request<components['schemas']['RoutingPlanResponse']>('/routing/plan', { params: toQuery(p) })
  // 管理侧临时额度全量分页（/api/admin/temp-balances；/app/users 查看入口消费）
  getAdminTempBalances = (p?: { page?: number; page_size?: number; user_id?: number; sort?: string; order?: 'asc' | 'desc' }) =>
    this.request<components['schemas']['AdminTempBalancesResponse']>('/temp-balances', { params: toQuery(p) })
  // 某用户余额变动记录（/api/admin/users/{id}/balance-logs；/app/users 查看入口消费）
  getUsersIdBalanceLogs = (id: number, p?: { limit?: number; offset?: number }) =>
    this.request<components['schemas']['BalanceLogListResponse']>(`/users/${id}/balance-logs`, { params: toQuery(p) })
  // —— 用户端（userApi 专属；token 用 userAuth）——
  register = (b: components['schemas']['UserAuthRegister']) => this.request<components['schemas']['UserAuthResponse']>('/auth/register', { method: 'POST', body: JSON.stringify(b) })
  login = (b: components['schemas']['UserAuthLogin']) => this.request<components['schemas']['UserAuthResponse']>('/auth/login', { method: 'POST', body: JSON.stringify(b) })
  me = () => this.request<components['schemas']['User']>('/auth/me')
  features = () => this.request<components['schemas']['Features']>('/features')
  // 人机验证公开配置（GET /api/user/auth/captcha）：**未登录可达**（服务端在 publicPaths，
  // 消费者恰恰是未登录页）。响应只含公开量（available/provider/sitekey/五面开关），
  // 不含 secret；三个未登录页经 use-captcha-config 共用同一 query key。
  getCaptchaChallenge = () => this.request<components['schemas']['CaptchaChallenge']>('/auth/captcha')
  // 内嵌页面条目（spec 2026-11-16 §4.4）：走 **userApi** 实例（/api/user/custom-pages），
  // 管理台与用户台共用同一登录态与同一份 query key；服务端按角色过滤，
  // 响应里不含 Enabled（只下发启用项）。
  customPages = () => this.request<components['schemas']['CustomPagesResponse']>('/custom-pages')
  listUserGroups = () => this.request<components['schemas']['UserGroup'][]>('/groups')
  listUserModels = () => this.request<components['schemas']['CatalogGroup'][]>('/models')
  listUserKeys = (p?: ListParams) => this.request<components['schemas']['KeyListResponse']>('/keys', { params: toQuery(p) })
  createUserKey = (b: components['schemas']['KeyCreate']) => this.request<components['schemas']['Key']>('/keys', { method: 'POST', body: JSON.stringify(b) })
  updateUserKey = (id: number, b: components['schemas']['KeyUpdate']) => this.request<components['schemas']['Key']>(`/keys/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  deleteUserKey = (id: number) => this.request<components['schemas']['DeletedResponse']>(`/keys/${id}`, { method: 'DELETE' })
  rotateUserKey = (id: number) => this.request<components['schemas']['Key']>(`/keys/${id}/rotate`, { method: 'POST' })
  getMyUsageLogs = (p: MyUsageLogParams) => this.request<components['schemas']['UserLogsResponse']>('/usage_logs', { params: toQuery(p) })
  getMyErrLogs = (p: MyErrLogParams) => this.errLogPage<components['schemas']['UserErrLogsResponse']>(p)
  getMyStats(p: UserStatParams): Promise<components['schemas']['StatTrendPoint'][]>
  getMyStats(p: UserStatParams) {
    return this.request<components['schemas']['StatTrendPoint'][]>('/stats', { params: toQuery(p) })
  }
  getMyStatsTTFT(p: AbsoluteWindow & { model?: string; timezone?: string }): Promise<components['schemas']['StatTTFTSummary']>
  getMyStatsTTFT(p: RelativeWindow & { model?: string; timezone?: string }): Promise<components['schemas']['StatTTFTSummary']>
  getMyStatsTTFT(p: (AbsoluteWindow | RelativeWindow) & { model?: string; timezone?: string }) {
    return this.request<components['schemas']['StatTTFTSummary']>('/stats/ttft', { params: toQuery(p) })
  }
  // 用户面能力变体（同一份服务端投影）：/api/admin/* 只接受 platform_admin
  // 凭据，普通用户只能走本端点（与 /stats/ttft ↔ /api/user/stats/ttft 同惯例）。
  getMyStatsCapabilities = () =>
    this.request<components['schemas']['StatsCapabilities']>('/stats/capabilities')
  // 我的 key 用量（P5）：key 集合由后端用当前用户名下的 key 收死（请求不接受 key id
  // 参数 ⇒ 越权在构造上不可能）；数据源 = entity_type='key' 聚合桶（不读 usage_logs）。
  // days 上限 = 运行时 stats_retention_days（K17；超限 400 + max_days）。
  getMyStatsKeys = (p?: { days?: number; model?: string }) =>
    this.request<components['schemas']['UserKeyUsageReport']>('/stats/keys', { params: toQuery(p) })
  redeem = (code: string) => this.request<components['schemas']['RedeemResponse']>('/redemptions', { method: 'POST', body: JSON.stringify({ code }) })
  listUserRedemptions = (p?: { page?: number; page_size?: number; sort?: string; order?: 'asc' | 'desc' }) => this.request<components['schemas']['RedemptionRecordListResponse']>('/redemptions', { params: toQuery(p) })
  getTempBalances = (p?: { page?: number; page_size?: number }) => this.request<components['schemas']['TempBalancesResponse']>('/temp-balances', { params: toQuery(p) })
  getBalanceWarningThreshold = () => this.request<components['schemas']['BalanceWarningThresholdResponse']>('/balance-warning-threshold')
  updateBalanceWarningThreshold = (b: components['schemas']['BalanceWarningThresholdUpdate']) => this.request<components['schemas']['BalanceWarningThresholdResponse']>('/balance-warning-threshold', { method: 'PUT', body: JSON.stringify(b) })
  changePassword = (b: components['schemas']['UserAuthChangePassword']) => this.request<components['schemas']['ChangePasswordResponse']>('/auth/change-password', { method: 'POST', body: JSON.stringify(b) })
  registerCode = (b: components['schemas']['RegisterCodeRequest']) => this.request<components['schemas']['SentResponse']>('/auth/register-code', { method: 'POST', body: JSON.stringify(b) })
  forgotPassword = (b: components['schemas']['ForgotPasswordRequest']) => this.request<components['schemas']['SentResponse']>('/auth/forgot-password', { method: 'POST', body: JSON.stringify(b) })
  resetPassword = (b: components['schemas']['ResetPasswordRequest']) => this.request<components['schemas']['ChangePasswordResponse']>('/auth/reset-password', { method: 'POST', body: JSON.stringify(b) })
  // —— 邮件模板（管理端）——
  sendMailChannelTest = (b: components['schemas']['MailChannelTestRequest']) => this.request<components['schemas']['MailChannelTestResponse']>('/mail/channel-test', { method: 'POST', body: JSON.stringify(b) })
  getMailTemplates = () => this.request<components['schemas']['MailTemplate'][]>('/mail/templates')
  putMailTemplate = (purpose: string, b: components['schemas']['MailTemplateUpdate']) => this.request<components['schemas']['MailTemplate']>(`/mail/templates/${purpose}`, { method: 'PUT', body: JSON.stringify(b) })
  // —— 供应商面（supplierApi 专属；base '/api/user/supplier'；无 /api/user/supplier 前缀重复）——
  // overview/earnings/chunks/settlements 为 supplier tag 生成的绝对路径资源；本实例 base
  // 已含前缀，故此处只发相对片段（与 userApi 的 '/auth/me' 同款惯例）。
  getSupplierOverview = () => this.request<components['schemas']['SupplierOverview']>('/overview')
  getSupplierEarnings = (p?: { limit?: number; offset?: number }) => this.request<components['schemas']['SupplierEarningList']>('/earnings', { params: toQuery(p) })
  getSupplierChunks = (p?: { limit?: number; offset?: number }) => this.request<components['schemas']['SupplierChunkList']>('/chunks', { params: toQuery(p) })
  getSupplierSettlements = (p?: { limit?: number; offset?: number }) => this.request<components['schemas']['SupplierSettlementList']>('/settlements', { params: toQuery(p) })
  applySupplierSettlement = (b: components['schemas']['ApplySettlementBody']) => this.request<components['schemas']['SupplierSettlement']>('/settlements', { method: 'POST', body: JSON.stringify(b) })
  // —— 管理面结算审批（spec 2026-10-09 §6.3；base '/api/admin'）——
  // 五态 CAS 迁移（approve/reject/claim/confirm-failed/paid）+ 代申请 + 余额列表/PATCH。
  // 资金命令要求具名 JWT 操作者（I5）：静态 admin token ⇒ 403（服务端强卡，前端不感知）。
  listAdminSupplierSettlements = (p?: { status?: components['schemas']['SupplierSettlement']['status']; kind?: components['schemas']['SupplierSettlement']['kind']; limit?: number; offset?: number }) =>
    this.request<components['schemas']['SupplierSettlementList']>('/supplier/settlements', { params: toQuery(p) })
  approveSettlement = (id: number, b: components['schemas']['SettlementTransitionBody']) => this.request<components['schemas']['SupplierSettlement']>(`/supplier/settlements/${id}/approve`, { method: 'POST', body: JSON.stringify(b) })
  rejectSettlement = (id: number, b: components['schemas']['SettlementRejectBody']) => this.request<components['schemas']['SupplierSettlement']>(`/supplier/settlements/${id}/reject`, { method: 'POST', body: JSON.stringify(b) })
  claimSettlement = (id: number, b: components['schemas']['SettlementClaimBody']) => this.request<components['schemas']['SupplierSettlement']>(`/supplier/settlements/${id}/claim`, { method: 'POST', body: JSON.stringify(b) })
  confirmFailedSettlement = (id: number, b: components['schemas']['SettlementConfirmFailedBody']) => this.request<components['schemas']['SupplierSettlement']>(`/supplier/settlements/${id}/confirm-failed`, { method: 'POST', body: JSON.stringify(b) })
  paidSettlement = (id: number, b: components['schemas']['SettlementPaidBody']) => this.request<components['schemas']['SupplierSettlement']>(`/supplier/settlements/${id}/paid`, { method: 'POST', body: JSON.stringify(b) })
  adminRequestSettlement = (b: components['schemas']['AdminRequestSettlementBody']) => this.request<components['schemas']['SupplierSettlement']>('/supplier/settlements/admin-request', { method: 'POST', body: JSON.stringify(b) })
  listSupplierBalances = (p?: { limit?: number; offset?: number }) => this.request<components['schemas']['SupplierBalanceList']>('/supplier/balances', { params: toQuery(p) })
  patchSupplierBalance = (uid: number, b: components['schemas']['SupplierBalancePatchBody']) => this.request<components['schemas']['SupplierBalance']>(`/supplier/balances/${uid}`, { method: 'PATCH', body: JSON.stringify(b) })
  // —— 管理 API key（mk-，spec 2026-10-09 统一化）：仅用户面使用（userApi），路径用**相对**
  //    `/management-keys`（→ /api/user/management-keys）；key 以 owner 身份鉴权，owner 可见明文
  //    key_raw（长期可复制）。
  listManagementKeys = () => this.request<components['schemas']['ManagementKeyListResponse']>('/management-keys')
  createManagementKey = (name: string) => this.request<components['schemas']['ManagementKey']>('/management-keys', {
    method: 'POST',
    body: JSON.stringify({ name } satisfies components['schemas']['ManagementKeyCreate']),
  })
  updateManagementKey = (id: number, b: components['schemas']['ManagementKeyUpdate']) => this.request<components['schemas']['ManagementKey']>(`/management-keys/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  deleteManagementKey = (id: number) => this.request<components['schemas']['DeletedResponse']>(`/management-keys/${id}`, { method: 'DELETE' })
  // —— 支付（spec 支付网关 §7-1/§7-3）——
  // 用户面 = userApi（base /api/user ⇒ /api/user/payment/methods、/api/user/orders）；
  // 管理面 = adminApi（base /api/admin；服务端 paths 不带 /api/admin 前缀）。
  // 两侧都发相对的 '/orders'，用**方法名**区分语义（我的订单 vs 全量订单运维）。
  listPaymentMethods = () => this.request<components['schemas']['PaymentMethod'][]>('/payment/methods')
  // 金额一律字符串直传（'1e3'/'1.234'/空 → 400；前端不做 float 再格式化）。
  createOrder = (b: components['schemas']['CreateOrderRequest']) =>
    this.request<components['schemas']['CreateOrderResponse']>('/orders', { method: 'POST', body: JSON.stringify(b) })
  listMyOrders = (p?: { page?: number; page_size?: number; status?: components['schemas']['OrderStatus'] }) =>
    this.request<components['schemas']['UserOrderListResponse']>('/orders', { params: toQuery(p) })
  getMyOrder = (id: number) => this.request<components['schemas']['UserOrder']>(`/orders/${id}`)
  // 管理面：详情是运维闭环的唯一信号面（raw_notify/fail_reason/fail_count/
  // last_notify_at/resolved_at）；sync 查单、close 三态关单、resolve 防重复补账。
  listOrders = (p?: {
    user_id?: number
    status?: components['schemas']['OrderStatus']
    out_trade_no?: string
    created_from?: string
    created_to?: string
    limit?: number
    offset?: number
  }) => this.request<components['schemas']['OrderListResponse']>('/orders', { params: toQuery(p) })
  getOrder = (id: number) => this.request<components['schemas']['OrderDetail']>(`/orders/${id}`)
  syncOrder = (id: number) => this.request<components['schemas']['OrderSyncResponse']>(`/orders/${id}/sync`, { method: 'POST' })
  // force 只在「无查单能力 / 查询本身失败」时生效——查询明确报 paid 时服务端忽略它，
  // 因此这里不把它包装成「强制成功」的语义（失败仍回 502 + fail_reason）。
  closeOrder = (id: number, body: components['schemas']['OrderCloseRequest']) =>
    this.request<components['schemas']['OrderCloseResponse']>(`/orders/${id}/close`, { method: 'POST', body: JSON.stringify(body) })
  forcePayOrder = (id: number, body: components['schemas']['ForcePayOrderRequest']) =>
    this.request<components['schemas']['OrderReceipt']>(`/orders/${id}/force-pay`, { method: 'POST', body: JSON.stringify(body) })
  createManualOrder = (body: components['schemas']['ManualOrderRequest']) =>
    this.request<components['schemas']['OrderReceipt']>('/orders/manual', { method: 'POST', body: JSON.stringify(body) })
  resolveOrder = (id: number) => this.request<components['schemas']['OrderResolveResponse']>(`/orders/${id}/resolve`, { method: 'POST' })
  // —— 支付账户 / 渠道（spec §10-3，tag payment-admin；base '/api/admin'）——
  // 协议元数据（spec §18-2）：只回字段名与标志、**永不回任何配置值**（连 `***` 也不回）；
  // `fields` 的顺序即表单顺序（服务端不得重排，前端也不排序）。空注册表回 200 + 空表。
  listPaymentProviders = () => this.request<components['schemas']['ProviderMetadataList']>('/payment/providers')
  // key 是网关后台填过的回调 URL 段：创建后只读；DELETE **恒为软停**（enabled=false，
  // 行永不删除，幂等 200）——复用同名 key 会让老回调打到新账户。
  listPaymentAccounts = () => this.request<components['schemas']['PaymentAccount'][]>('/payment/accounts')
  createPaymentAccount = (b: components['schemas']['PaymentAccountCreate']) =>
    this.request<components['schemas']['PaymentAccount']>('/payment/accounts', { method: 'POST', body: JSON.stringify(b) })
  // 部分更新：只发要改的字段（缺省 = 不变）；密钥字段传 `"***"` = 保持原值。
  updatePaymentAccount = (key: string, b: components['schemas']['PaymentAccountUpdate']) =>
    this.request<components['schemas']['PaymentAccount']>(`/payment/accounts/${key}`, { method: 'PUT', body: JSON.stringify(b) })
  deletePaymentAccount = (key: string) =>
    this.request<components['schemas']['PaymentAccount']>(`/payment/accounts/${key}`, { method: 'DELETE' })
  // 渠道按 pay_type 寻址（upsert，不是整体替换）：同一账户下多个渠道互不覆盖。
  putPaymentAccountChannel = (key: string, payType: string, b: components['schemas']['PaymentChannelUpsert']) =>
    this.request<components['schemas']['PaymentAccount']>(`/payment/accounts/${key}/channels/${payType}`, {
      method: 'PUT',
      body: JSON.stringify(b),
    })
  // 删单渠道 → 204（无 body）：request 对 204 返回 undefined。
  deletePaymentAccountChannel = (key: string, payType: string) =>
    this.request<void>(`/payment/accounts/${key}/channels/${payType}`, { method: 'DELETE' })
  // 签名/连通性自检（§5-4：上线前对备用账户跑一次，是唯一探活手段）。
  testPaymentAccount = (key: string) =>
    this.request<components['schemas']['PaymentAccountTestResponse']>(`/payment/accounts/${key}/test`, { method: 'POST' })
  // —— 订阅制（spec subscription-console D3；D2b 的 18 op 里**17** 个：`/cancel` 不进 UI）——
  // 管理面 = adminApi（base '/api/admin'；服务端 paths 不带 /api/admin 前缀）；用户面 =
  // userApi（base '/api/user'）。两侧都发**相对路径**，与管理面 orders/组织面同款惯例。
  //   - 金额字段一律 USD number（内部 1e-9 USD 单位只在 handler 边界换算）⇒ 前端不做换算。
  //   - `/cycles/{n}` 的 `n` = cycle_index（0 = 首期），是发放幂等闸门的一部分。
  //   - `/revoke` 与 `/cancel` 是同一动作的两个别名；UI **只用 /revoke**（cancel 不暴露，
  //     少一个零消费者方法）。
  //   - 删除套餐返回 204 无 body ⇒ `request<void>`（同 probe-rules / 支付渠道先例）。
  listSubscriptionPlans = (p?: { page?: number; page_size?: number; enabled?: boolean; include_deleted?: boolean; search?: string }) =>
    this.request<components['schemas']['SubscriptionPlanList']>('/subscription-plans', { params: toQuery(p) })
  createSubscriptionPlan = (b: components['schemas']['SubscriptionPlanInput']) =>
    this.request<components['schemas']['SubscriptionPlan']>('/subscription-plans', { method: 'POST', body: JSON.stringify(b) })
  // 详情面**含软删行**（存量订阅的 plan_id 仍指向它）：404 才是「不存在」。
  // 消费者 = `subscription-plans.tsx` 的 `openEdit`：打开编辑器时取最新一行（列表行可能
  // 已被别处改过），失败退回列表行并提示。
  getSubscriptionPlan = (id: number) =>
    this.request<components['schemas']['SubscriptionPlan']>(`/subscription-plans/${id}`)
  // 整体替换：10 个 required 键必须在场且非 null（只发 `{enabled}` 必 400）⇒ 调用方用
  // `lib/subscription.ts` 的 `planInputFromRow` 投影整行。
  updateSubscriptionPlan = (id: number, b: components['schemas']['SubscriptionPlanInput']) =>
    this.request<components['schemas']['SubscriptionPlan']>(`/subscription-plans/${id}`, { method: 'PUT', body: JSON.stringify(b) })
  deleteSubscriptionPlan = (id: number) =>
    this.request<void>(`/subscription-plans/${id}`, { method: 'DELETE' })
  listSubscriptions = (p?: {
    page?: number
    page_size?: number
    user_id?: number
    status?: components['schemas']['Subscription']['status']
    created_from?: string
    created_to?: string
  }) => this.request<components['schemas']['SubscriptionList']>('/subscriptions', { params: toQuery(p) })
  // 后台开通（source='admin'、免单无订单）；`starts_at` **必填**（未来时刻 ⇒ pending 排期）。
  createSubscription = (b: components['schemas']['PostSubscriptionsRequest']) =>
    this.request<components['schemas']['Subscription']>('/subscriptions', { method: 'POST', body: JSON.stringify(b) })
  // 详情 = 条款 + 周期历史 + 事件时间线 + 当前授信余额（plan 可为 null：软删/行缺失）。
  getSubscription = (id: number, p?: operations['GetSubscription']['parameters']['query']) =>
    this.request<components['schemas']['SubscriptionDetail']>(`/subscriptions/${id}`, { params: toQuery(p) })
  // 改条款：七字段**全量替换**（影响后续每期，不改当前周期与授信）。
  patchSubscription = (id: number, b: components['schemas']['PatchSubscriptionRequest']) =>
    this.request<components['schemas']['Subscription']>(`/subscriptions/${id}`, { method: 'PATCH', body: JSON.stringify(b) })
  // 改本期：只改这一期的授信行与周期行（下一期回到套餐条款）；已收口/0 额 ⇒ 409。
  patchSubscriptionCycle = (id: number, cycleIndex: number, b: components['schemas']['PatchSubscriptionCycleRequest']) =>
    this.request<components['schemas']['SubscriptionCycle']>(`/subscriptions/${id}/cycles/${cycleIndex}`, { method: 'PATCH', body: JSON.stringify(b) })
  // 补发一个周期（幂等）：outcome = issued / already / skipped（skipped ⇒ cycle null）。
  grantSubscriptionCycle = (id: number) =>
    this.request<components['schemas']['PostSubscriptionGrantResponse']>(`/subscriptions/${id}/grant`, { method: 'POST' })
  // 立即终止 = 吊销（不退款、不追缴、未用完授信作废）。`/cancel` 是同一动作的别名，不进 UI。
  revokeSubscription = (id: number) =>
    this.request<components['schemas']['Subscription']>(`/subscriptions/${id}/revoke`, { method: 'POST' })
  // 升级（仅升级：降级 / 余额不足 ⇒ 400；非 active 或不在期内 ⇒ 409）。
  changeSubscription = (id: number, b: components['schemas']['PostSubscriptionChangeRequest']) =>
    this.request<components['schemas']['Subscription']>(`/subscriptions/${id}/change`, { method: 'POST', body: JSON.stringify(b) })
  // 运营报表（spec subscription-reports）：窗口 from/to 可选（RFC3339）；缺省由服务端
  // 给（to = now、from = to − min(30d, max_days)）。**管理端点**：不因
  // subscription.enabled=false 返回 404（只由前端隐藏入口）。
  // ⚠ 页面**始终同时下发 from 与 to**（两端来自同一个锚点，见
  // `lib/subscription-reports.ts` 的 `reportWindowAnchor`）：只发 from 时服务端用它的
  // now 当 to，跨度会多出请求在路上的时间——选满 max_days 就必然 400。
  // 越限 ⇒ 400 且错误体带 `max_days`（本 op 唯一的机读字段）⇒ 页面据此收敛窗口选择器。
  getSubscriptionReport = (p?: { from?: string; to?: string }) =>
    this.request<components['schemas']['SubscriptionReport']>('/subscription-reports', { params: toQuery(p) })
  // —— 用户面订阅（userApi；base '/api/user'；tag=user，四个 op）——
  // 可售套餐（仅 enabled 且未软删；订阅总开关关闭 ⇒ 503）。
  listUserSubscriptionPlans = (p?: { page?: number; page_size?: number }) =>
    this.request<components['schemas']['SubscriptionPlanList']>('/subscription-plans', { params: toQuery(p) })
  // 我的订阅：page_size 上限 20；可为每条订阅指定独立的周期分页窗口。
  listUserSubscriptions = (p?: operations['GetUserSubscriptions']['parameters']['query']) =>
    this.request<components['schemas']['UserSubscriptionList']>('/subscriptions', { params: toQuery(p) })
  // 下单（建 pending 订阅行 + 订阅订单）：pay_url 已签名 ⇒ 订阅面**只做跳转**，不展示
  // pay_amount。⚠ 「跳转前必须展示 pay_amount 权威值」是**钱包充值单**的口径（页面把金额
  // 交给支付页前先回显），对订阅 checkout 不成立；跨 spec 是否也要覆盖订阅单待用户裁决，
  // 在那之前不要照抄到这一面。
  checkoutSubscription = (b: components['schemas']['PostUserSubscriptionCheckoutRequest']) =>
    this.request<components['schemas']['PostUserSubscriptionCheckoutResponse']>('/subscriptions/checkout', { method: 'POST', body: JSON.stringify(b) })
  // 开/关自动续费（关 = 不再续订 ≠ 吊销；非本人 ⇒ 404，已 expired/canceled ⇒ 409）。
  setSubscriptionAutoRenew = (id: number, b: components['schemas']['PostUserSubscriptionAutoRenewRequest']) =>
    this.request<components['schemas']['UserSubscription']>(`/subscriptions/${id}/auto-renew`, { method: 'POST', body: JSON.stringify(b) })
  // —— 组织面（userApi；base '/api/user'；P4 owner/本人面 + P5 报表 + org-admin-completeness S1/S3/S6）——
  // 本人面 /me/org：字段白名单（role/付款开关/额度两态），**不含 org_id/组织余额**（K10）。
  getMyOrgMembership = () => this.request<components['schemas']['MyOrgMembership']>('/me/org')
  // 自建组织（org-admin-completeness S1）：**tag=user 而非 org** —— org 面整组
  // `RequireOrgOwner`，而目标用户恰好还没有组织（无成员资格即 404）。创建者成为 owner，
  // 两开关默认 true/true；已有 active 成员资格 ⇒ 409（服务端唯一判据是部分唯一索引）。
  createMyOrganization = (b: components['schemas']['OrganizationCreate']) =>
    this.request<components['schemas']['Organization']>('/me/org', { method: 'POST', body: JSON.stringify(b) })
  // 邀请会话面（S1/S4）：列表只含 pending（`id` 仅用于会话面定位——授权仍按登录邮箱匹配 +
  // 大小写变体歧义 409，id 不构成授权依据）。accept/decline 的 body 要求 id 与 token **恰一**
  // ⇒ 提示条只发 `{id}`（`lib/invitations.ts` 的 invitationActionBody 是唯一装配点）。
  // 列表 query 的 `enabled` 由调用方收敛（仅 /user 面 + 已登录，见 components/invite-banner.tsx）。
  listMyInvitations = () => this.request<components['schemas']['MyInvitationList']>('/me/invitations')
  acceptInvitation = (b: components['schemas']['MyInvitationAction']) =>
    this.request<components['schemas']['MyInvitationAcceptance']>('/me/invitations/accept', { method: 'POST', body: JSON.stringify(b) })
  declineInvitation = (b: components['schemas']['MyInvitationAction']) =>
    this.request<components['schemas']['MyInvitationDeclineResult']>('/me/invitations/decline', { method: 'POST', body: JSON.stringify(b) })
  // owner 面（整组 OrgScope：非 owner/非成员一律 404，前端按 404 收敛空态）。
  getUserOrgSummary = () => this.request<components['schemas']['OrgOwnerSummary']>('/org')
  // 组织改名（owner；`OrgPatch` 故意不含 status —— 停用/启用是管理面 kill switch）。
  patchUserOrg = (b: components['schemas']['OrgPatch']) =>
    this.request<components['schemas']['Organization']>('/org', { method: 'PATCH', body: JSON.stringify(b) })
  // roster 是 O(成员) 分页读面（P5 S1/S2）：**不含用量字段**，用量走下面的窗口报表。
  // `q`（org-admin-completeness S3）：按成员邮箱大小写不敏感子串过滤，`total` 为**过滤后**计数。
  listUserOrgMembers = (p?: { limit?: number; offset?: number; q?: string }) =>
    this.request<components['schemas']['OrgRosterResponse']>('/org/members', { params: toQuery(p) })
  // 成员资金面（owner）：付款开关 + 额度三态缺省不改；写 `spend_limit_millis: 0` 时服务端
  // **同时清零**已用额（额度两态语义由服务端定义，前端不重复判据）。
  patchUserOrgMember = (userId: number, b: components['schemas']['OrganizationMemberFundsPatch']) =>
    this.request<components['schemas']['OrganizationMemberFunds']>(`/org/members/${userId}`, { method: 'PATCH', body: JSON.stringify(b) })
  // 成员软删（行保留 status='removed'：历史与在途结算不丢）。
  removeUserOrgMember = (userId: number) =>
    this.request<components['schemas']['OrgMemberRemoval']>(`/org/members/${userId}`, { method: 'DELETE' })
  // 额度重置（清零累计已用 + 审计行）。**危险操作**：UI 必须二次确认。
  resetUserOrgMemberBudget = (userId: number) =>
    this.request<components['schemas']['OrganizationMemberBudgetResetResponse']>(`/org/members/${userId}/budget/reset`, { method: 'POST' })
  // 审计（owner）：本组织、id 降序、**不带 total**（「本页不满 limit」即末页信号）。
  getUserOrgAudit = (p?: { limit?: number; offset?: number }) =>
    this.request<components['schemas']['OrgAuditLogResponse']>('/org/audit', { params: toQuery(p) })
  // 邀请（owner）：**永不回显 token**；重复 pending 邮箱 ⇒ 409；邮件失败不阻断（email_sent）。
  listUserOrgInvites = (p?: { limit?: number; offset?: number }) =>
    this.request<components['schemas']['OrgInviteList']>('/org/invites', { params: toQuery(p) })
  createUserOrgInvite = (b: components['schemas']['OrgInviteCreate']) =>
    this.request<components['schemas']['OrgInviteCreated']>('/org/invites', { method: 'POST', body: JSON.stringify(b) })
  revokeUserOrgInvite = (id: number) =>
    this.request<components['schemas']['OrgInvite']>(`/org/invites/${id}`, { method: 'DELETE' })
  resendUserOrgInvite = (id: number) =>
    this.request<components['schemas']['OrgInviteCreated']>(`/org/invites/${id}/resend`, { method: 'POST' })
  // 转账（owner）：`request_key` 必填幂等（重放返回原结果、不双记）。**key 换代规则**在
  // `lib/org-owner.ts`（`nextTransferKeyState`）：同载荷重试复用、载荷任一变更新 key。
  createUserOrgTransfer = (b: components['schemas']['OrgTransferRequest']) =>
    this.request<components['schemas']['OrgTransferResult']>('/org/transfers', { method: 'POST', body: JSON.stringify(b) })
  // 组织资金台账（owner）：`org_balance_logs` 倒序、**真分页**（limit + offset；响应仍是数组、
  // 不带 total ⇒ 「本页不满 limit」即末页，与 audit 同口径；窗口装配/末页判据在 `lib/org-owner.ts`）。
  // 不单独封装 `GET /org/transfers`：它只是 ledger 的 transfer_* 子集，页面按 kind 展示
  // 同一张表（多一个零消费者的方法只会变成死代码）。
  getUserOrgLedger = (p?: { limit?: number; offset?: number }) =>
    this.request<components['schemas']['OrganizationLedgerResponse']>('/org/ledger', { params: toQuery(p) })
  // 对账（R4 恒等式）与窗口用量（保留期感知：days 超保留期 ⇒ 400，前端如实展示错误）。
  getUserOrgReconciliation = () => this.request<components['schemas']['OrganizationReconciliation']>('/org/reconciliation')
  getUserOrgUsage = (p?: { days?: number }) =>
    this.request<components['schemas']['OrganizationUsageReport']>('/org/usage', { params: toQuery(p) })
  // 成员自退（S2，identity-only；owner ⇒ 409）：软删成员行（status='removed'，历史与在途结算
  // 保留）+ 审计 member_leave。成功后页面失效 ['user','me','org'] 回到无组织空态。
  leaveMyOrganization = () =>
    this.request<components['schemas']['OrgMemberRemoval']>('/me/org/leave', { method: 'POST' })
}

export class ApiUnauthorized extends Error {
  constructor() { super('unauthorized'); this.name = 'ApiUnauthorized' }
}

// 用户端实例：base '/api/user'，Authorization 走 userAuth（c3api_user_token）。
export const userApi = new ApiClient(userAuth.getToken, '/api/user')

// 管理端实例：base '/api/admin'（App.tsx 以 `api` 名再导出，保持既有导入点不变）。
export const adminApi = new ApiClient(userAuth.getToken, '/api/admin')

// 供应商面实例：base '/api/user/supplier'。**与账号页复用同一 ApiClient 类与同一批方法**
// （listAccounts/createAccount/... 路径相对，切换 base 即切作用域）——这正是 spec
// 2026-10-09 §6.1「账号页复用 + 只切 BaseURL」的前端落点：不复制页面、不建平行方法集。
export const supplierApi = new ApiClient(userAuth.getToken, '/api/user/supplier')
