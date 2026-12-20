import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { accountGroupEcho, choiceItems, matchesTemplateFace, readyGroupEcho, retainOffPage } from './account-choices.ts'
import { changeGrant, grantDraft, grantReadState, groupReplacement } from './user-groups.ts'

test('replacement compatibility is not creation policy; all sources must be resolved and agree', () => {
  const faces = [['api_key', 'responses-special', 'custom'], ['codex-oauth', 'codex-pat'], ['bps'], ['siwc']]
  const eligible = (sources: (string | undefined)[]) => faces.flat().filter(ct => matchesTemplateFace(sources, ct))
  assert.deepEqual(eligible([]), [...faces[0], ...faces[1]])
  for (const face of faces) {
    for (const source of face) assert.deepEqual(eligible([source]), face)
    assert.deepEqual(eligible(face), face)
  }
  for (const sources of [['api_key', 'codex-pat'], ['bps', 'siwc'], ['custom', undefined], [undefined], ['future']]) {
    assert.deepEqual(eligible(sources), [])
  }
  assert.equal(matchesTemplateFace(['future'], 'future'), false)
  assert.equal(matchesTemplateFace([], undefined), false)
})

test('off-page selection stays registered, even on failure; current labels win without duplicates', () => {
  assert.deepEqual(choiceItems([['all', 'All'], ['2', 'Other']], '110', 'Late'), {
    items: { all: 'All', 2: 'Other', 110: 'Late' }, offPage: '110',
  })
  assert.deepEqual(choiceItems([], '110'), { items: { 110: '#110' }, offPage: '110' })
  assert.deepEqual(choiceItems([['110', 'Renamed']], '110', 'Late'), { items: { 110: 'Renamed' }, offPage: undefined })
  assert.equal(choiceItems([['__none', 'None']], '__none').offPage, undefined)
})

test('replacing an off-page choice keeps its disabled label through the value change only', () => {
  const next = choiceItems([['all', 'All'], ['59', 'Template 59']], '59')
  assert.deepEqual(retainOffPage(next, '3', 'Template 3'), {
    items: { all: 'All', 59: 'Template 59', 3: 'Template 3' }, offPage: '3',
  })
  assert.deepEqual(retainOffPage(next), { items: { all: 'All', 59: 'Template 59' }, offPage: undefined })
  assert.equal(retainOffPage(next, '59', 'Old label'), next, 'never duplicate a returning candidate')
  const pinned = choiceItems([], '59', 'Template 59')
  assert.equal(retainOffPage(pinned, '3', 'Template 3'), pinned, 'current registration takes priority')
  const control = source('../components/account-choices.tsx')
  assert.ok(control.includes('useRegisteredChoice(choiceItems(') && control.includes('next !== offPage'))
  assert.ok(source('./account-choices.ts').includes('useDeferredValue(offPage)'), 'do not unregister in the value commit')
})

test('only a successful account echo can turn explicit null into an editable empty baseline', () => {
  const success = { isSuccess: true, isFetchedAfterMount: true, fetchStatus: 'idle' }
  const raw = { group_ids: null }
  const data = accountGroupEcho(raw)
  assert.deepEqual(data, { group_ids: [] })
  assert.equal(readyGroupEcho({ ...success, data }), true)
  assert.equal(readyGroupEcho({ ...success, data: raw }), false, 'user grants must not accept null')
  for (const state of [{ isSuccess: false }, { isFetchedAfterMount: false }, { fetchStatus: 'fetching' }, { fetchStatus: 'paused' }]) {
    assert.equal(readyGroupEcho({ ...success, ...state, data }), false)
  }
  for (const bad of [null, {}, { group_ids: {} }, { group_ids: '3' }, { group_ids: [3, null] }, { group_ids: [0] }]) {
    assert.throws(() => accountGroupEcho(bad))
  }
  assert.deepEqual(accountGroupEcho({ group_ids: [2, 111] }), { group_ids: [2, 111] })
  assert.match(accounts, /await api\.getAccountGroups\(editing!\.ID!\)\s+signal\.throwIfAborted\(\)\s+return accountGroupEcho\(echo\)/)
  assert.doesNotMatch(users, /accountGroupEcho/)
})

test('cached data is not a replacement prefill while loading, paused or after failure', () => {
  const success = { isSuccess: true, isFetchedAfterMount: true, fetchStatus: 'idle', data: { group_ids: [2, 110] } }
  assert.equal(readyGroupEcho(success), true)
  for (const state of [{ isFetchedAfterMount: false }, { fetchStatus: 'fetching' }, { fetchStatus: 'paused' }, { isSuccess: false }, { data: undefined }]) {
    assert.equal(readyGroupEcho({ ...success, ...state }), false)
  }
})

test('reopen with a real query cache: no write on stale data, failed refresh or pending retry', async () => {
  const client = new QueryClient()
  const queryKey = ['account-groups', 'supplier', 42]
  const stale = { group_ids: [2, 111, 112] }
  client.setQueryData(queryKey, stale)
  let ok = false
  const observer = new QueryObserver(client, {
    queryKey, retry: false, enabled: false,
    queryFn: async () => {
      if (!ok) throw new Error('unavailable')
      return { group_ids: [4, 115] }
    },
  })
  const unsubscribe = observer.subscribe(() => {})
  try {
    const failed = observer.refetch()
    assert.equal(readyGroupEcho(observer.getCurrentResult()), false)
    assert.deepEqual((await failed).data, stale)
    assert.equal(readyGroupEcho(observer.getCurrentResult()), false)
    ok = true
    const retry = observer.refetch()
    assert.equal(readyGroupEcho(observer.getCurrentResult()), false)
    assert.deepEqual((await retry).data?.group_ids, [4, 115])
    assert.equal(readyGroupEcho(observer.getCurrentResult()), true)
  } finally {
    unsubscribe()
    client.clear()
  }
})

test('save and clear pin the edit or confirmation baseline and recheck the cache before PUT', () => {
  assert.ok(users.includes('grantReadState(qc.getQueryState(userGroupsKey), echo, groupEdits?.initial)'))
  assert.ok(users.includes('setGroupEdits({ ...edit, draft: changeGrant('))
  const submit = users.slice(users.indexOf('const submitGroups ='), users.indexOf('saveUserGroups.mutate(body)'))
  assert.ok(submit.includes("if (!edit || grantsBlocked || currentGrantRead() !== 'ready') return"))
  assert.match(submit, /group_ids.length === 0\)\) \{\s+setGroupEdits\(edit\)\s+setClearGroupsOpen\(true\)/)
  for (const action of ['save', 'clear', 'confirmClear']) {
    assert.ok(users.includes(`onClick={() => submitGroups('${action}')} disabled={grantsBlocked`))
  }
  assert.ok(users.includes("const grantsBlocked = grantRead !== 'ready' || saveUserGroups.isPending"))
  assert.ok(users.includes('{!clearGroupsOpen && grantConflict}') && users.includes('{grantConflict}'))
})

test('fresh grants cannot re-enable an old draft after a membership or override change', async () => {
  const client = new QueryClient()
  const queryKey = ['user-groups', 17]
  const initial = { group_ids: [2, 110, 113], multipliers: { 2: null, 110: 1.25, 113: 0 } }
  const shown = client.setQueryData(queryKey, initial)
  const state = () => grantReadState(client.getQueryState(queryKey), client.getQueryData(queryKey), initial)
  assert.equal(state(), 'ready')
  client.setQueryData(queryKey, { group_ids: [113, 2, 110], multipliers: { 110: 1.25, 113: 0 } })
  assert.equal(state(), 'ready', 'order and null vs absent in GET do not change a grant')
  for (const next of [
    { ...initial, group_ids: [2, 110, 113, 115] }, { ...initial, group_ids: [2, 110] },
    { ...initial, group_ids: [2, 115, 113] }, { ...initial, multipliers: { 110: 2.5, 113: 0 } },
    { ...initial, multipliers: { 110: 1.25, 113: null } },
  ]) {
    client.setQueryData(queryKey, next)
    assert.equal(grantReadState(client.getQueryState(queryKey), shown, initial), 'blocked', 'click before render')
    assert.equal(state(), 'changed')
    assert.equal(grantReadState(client.getQueryState(queryKey), client.getQueryData(queryKey)), 'ready', 'reopened')
  }
  client.setQueryData(queryKey, initial)
  const gate = Promise.withResolvers<never>()
  const retry = client.fetchQuery({ queryKey, queryFn: () => gate.promise })
  assert.equal(state(), 'blocked')
  gate.reject(new Error('unavailable'))
  await assert.rejects(retry)
  assert.equal(state(), 'blocked')
  client.setQueryData(queryKey, initial)
  await client.invalidateQueries({ queryKey })
  assert.equal(state(), 'blocked')
  client.clear()
})

test('grant replacement keeps untouched public and private rows, including zero, across windows', () => {
  const echo = { group_ids: [2, 110, 113], multipliers: { 2: null, 110: 1.5, 113: 0 } }
  let draft = grantDraft(echo)
  draft = changeGrant(draft, 1, true)
  draft = changeGrant(draft, 3, '0.0001', true)
  draft = changeGrant(draft, 111, true)
  assert.deepEqual(groupReplacement(draft), {
    group_ids: [1, 2, 3, 110, 111, 113], multipliers: { 2: null, 3: 0.0001, 110: 1.5, 113: 0 },
  })
  assert.equal(groupReplacement(changeGrant(draft, 3, '0.00001', true)), null)
  draft = changeGrant(draft, 3, '', true)
  draft = changeGrant(draft, 110, false)
  draft = changeGrant(draft, 113, null)
  assert.deepEqual(groupReplacement(draft), { group_ids: [1, 2, 111, 113], multipliers: { 2: null, 113: null } })
  assert.deepEqual(groupReplacement(grantDraft(echo)), echo)
})

test('write cap applies to explicit assignments, not eligible IDs; blank keeps, null clears', () => {
  const ids = Array.from({ length: 100 }, (_, i) => i + 1000)
  const draft = grantDraft({ group_ids: ids })
  assert.deepEqual(groupReplacement(draft), { group_ids: ids })
  assert.equal(groupReplacement(changeGrant(draft, 1100, true)), null)
  assert.deepEqual(groupReplacement(changeGrant(grantDraft({ group_ids: [7] }), 7, false)), { group_ids: [] })
})

const source = (path: string) => readFileSync(new URL(path, import.meta.url), 'utf8')
const accounts = source('../pages/accounts.tsx')
const users = source('../pages/users.tsx')
const groups = source('../pages/groups.tsx')
const login = source('../components/codex-import/login-dialog.tsx')
const importer = source('../components/codex-import/import-dialog.tsx')

test('batch template labels and actual popup only map eligible replacements', () => {
  const start = accounts.lastIndexOf("<Label>{t('accounts.templateLabel')}")
  const end = accounts.indexOf('<Label htmlFor="ba-max"', start)
  assert.ok(start > 0 && end > start)
  const picker = accounts.slice(start, end)
  assert.deepEqual([...picker.matchAll(/(\w+)\.map\(/g)].map(m => m[1]), ['batchTemplateChoices'])
  assert.match(picker, /<CatalogSelect[\s\S]+options=\{\[\['all', t\('list.unchanged'\)\], \.\.\.batchTemplateChoices.map\(nameChoice\)/)
  const control = source('../components/account-choices.tsx')
  assert.ok(control.includes('choiceItems(options, value,') && control.includes('options.map(([key]) => <SelectItem'))
})

test('ineligible first window cannot lock the entry points or the next page', () => {
  const buttons = accounts.slice(accounts.indexOf('onClick={() => setLoginOpen(true)}'), accounts.indexOf("{t('accounts.new')}"))
  assert.ok(buttons.length > 0)
  assert.doesNotMatch(buttons, /disabled=\{(?:!hasLoginTemplates|creatableTemplateCount === 0|templates.length === 0)\}/)
  assert.ok(buttons.includes('completeCatalog'))
  const control = source('../components/account-choices.tsx')
  assert.ok(control.includes('offset + limit >= total') && control.includes('setOffset(offset + limit)'))
  assert.ok(control.includes('setOffset(offset - limit)') && control.includes('q.refetch()'))
  assert.ok(control.includes('label={items[offPage]} disabled'))
  const window = source('./use-choice-window.ts')
  assert.ok(window.includes("queryKey: [resource, 'choices', kind, params]") && window.includes('limit: 50, offset'))
  assert.ok(window.includes('enabled: active') && window.includes('if (!active && offset) setOffset(0)'))
})

test('one bounded, scoped candidate path per resource, active only; replacements are independent of the candidate window', () => {
  assert.equal([accounts, users].some(src => /api.list(?:Templates|Groups)\(\{ limit: 100/.test(src)), false)
  for (const src of [login, importer]) {
    assert.ok(/useTemplateWindow\(open[^,]*, templateId\)/.test(src) && /useGroupWindow\(open[^,]*, groupId\)/.test(src))
    assert.equal(src.match(/<CatalogSelect/g)?.length, 2)
  }
  assert.ok(login.includes('templateWindow.picked') && login.includes('disabled={!templateEditable}') && login.includes('disabled={pickersBusy}'))
  assert.ok(importer.includes('open && step === 3, templateId') && importer.includes('tp.CredentialType === kind'))
  assert.ok(accounts.includes('useTemplateWindow(batchUpdateOpen, batchDraft.template_id)'))
  assert.ok(accounts.includes('useTemplateWindow(dialogOpen, view.template_id)'))
  assert.ok(accounts.includes("['account-groups', kind,"))
  assert.ok(accounts.includes('readyGroupEcho(groupsEcho)') && users.includes('readyGroupEcho(userGroupsEcho)'))
  assert.ok(accounts.includes('disabled={disabled}') && accounts.includes('value={view.group_ids}'))
  assert.ok(users.includes('useGroupWindow(!!groupsTarget)'))
})

test('replacement guards: confirm a last removal; search selections keep their actual name after paging', () => {
  assert.equal(users.includes('publicGroupIds'), false, 'membership must not be derived from visible group IDs')
  assert.ok(users.includes('group_ids.length === 0') && users.includes('setClearGroupsOpen(true)'))
  assert.ok(groups.includes('!assignPrefilled') && groups.includes('assignPickedEmails'))
  assert.ok(groups.includes('`#${uid}`'))
  assert.ok(groups.includes('assignPrefillUids.length > 0 && assignChecked.length === 0'))
  assert.ok(groups.includes('assignClear && !confirmAssignClear'))
})
