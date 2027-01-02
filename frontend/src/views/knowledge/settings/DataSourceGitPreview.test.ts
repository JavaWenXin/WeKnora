import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import test from 'node:test'
import { runInNewContext } from 'node:vm'
import { compileScript, parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import { createRenderer, h, nextTick, reactive, ref } from 'vue'

function compile(filename: string) {
  const { descriptor } = parse(readFileSync(new URL(filename, import.meta.url), 'utf8'), { filename })
  return ts.transpileModule(compileScript(descriptor, { id: 'preview', inlineTemplate: true }).content, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText
}
const compiled = compile('DataSourceGitPreview.vue')

function preview(id: string) {
  return {
    id, sha: `sha-${id}`, expires_at: new Date(Date.now() + 900000).toISOString(),
    counts: { added: 1, updated: 0, unchanged: 0, pending_disable: 0, conflict: 0, skipped: 0 },
    confirmable: true, zero_matches: false, unmatched_include: null, unmatched_exclude: null,
    page: 1, page_size: 1, total: 1, changes: [{ path: 'a.md', kind: 'added' }],
  }
}


function mount(t: test.TestContext, api: Record<string, unknown>, settings?: { admin: boolean; userId?: string; tenantId?: string }, previewProps: Record<string, unknown> = {}) {
  const exports: any = {}
  const storage = new Map([
    ['weknora_token', 'active'], ['weknora_user', JSON.stringify({ id: settings?.userId ?? 'u' })],
    ['weknora_tenant', JSON.stringify({ id: settings?.tenantId ?? 1 })],
    ['weknora_memberships', JSON.stringify([{ tenant_id: settings?.tenantId ?? 1, role: 'admin' }])],
  ])
  const activeUser = ref(settings?.userId ?? 'u')
  const window = Object.assign(new EventTarget(), { setTimeout, clearTimeout })
  function changeStorage(key: string | null, value: string | null, notify = true) {
    if (!key) storage.clear()
    else if (value === null) storage.delete(key)
    else storage.set(key, value)
    if (notify) window.dispatchEvent(Object.assign(new Event('storage'), { key, newValue: value }))
  }
  const errors: string[] = []
  const dependencies: Record<string, unknown> = {
    vue: createRequire(import.meta.url)('vue'),
    './gitSyncResult': createRequire(import.meta.url)('./gitSyncResult'),
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    '@/api/datasource': { getLatestGitTask: async () => { throw { $httpStatus: 404 } }, ...api },
    '@/stores/auth': { useAuthStore: () => ({
      token: 'active',
      hasRole: () => settings?.admin ?? true,
      get currentUserId() { return settings?.userId ?? activeUser.value },
      get effectiveTenantId() { return settings?.tenantId ?? 1 },
    }) },
    '@/utils/assistantDataChange': { useAssistantDataChange: () => {} },
    '@/utils/cronHumanize': { humanizeCron: () => '', relativeTime: () => '' },
    '@/composables/useConnectorLabel': { useConnectorLabel: () => ({ connectorLabel: String }) },
    'tdesign-vue-next': { MessagePlugin: { info: () => {}, error: (message: string) => errors.push(message) } },
  }
  const globals = {
    TextEncoder, atob, require: (key: string) => key.endsWith('.vue') ? key : dependencies[key],
    setTimeout, clearTimeout, Date, URL, console, window, localStorage: { getItem: (key: string) => storage.get(key) ?? null },
  }
  const session = ts.transpileModule(readFileSync(new URL('./useGitSession.ts', import.meta.url), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText
  dependencies['./useGitSession'] = {}
  runInNewContext(session, { ...globals, exports: dependencies['./useGitSession'] })
  runInNewContext(settings ? compile('DataSourceSettings.vue') : compiled, { ...globals, exports })
  const node = (tag: string, text = ''): any => ({ tag, text, children: [], props: {} })
  const renderer = createRenderer<any, any>({
    createElement: tag => node(tag), createText: text => node('text', text), createComment: () => node('comment'),
    setText: (el, text) => { el.text = text }, setElementText: (el, text) => { el.text = text; el.children = [] },
    patchProp: (el, key, _, value) => { el.props[key] = value },
    parentNode: el => el.parent, nextSibling: el => el.parent.children[el.parent.children.indexOf(el) + 1],
    insert(el, parent, anchor) {
      el.parent = parent
      parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, el)
    },
    remove(el) { el.parent.children.splice(el.parent.children.indexOf(el), 1) },
  })
  const source = ref('s')
  const app = renderer.createApp({ render: () => h(exports.default, settings ? { kbId: source.value } : { sourceId: source.value, ...previewProps }) })
  for (const tag of ['t-button', 't-textarea', 't-checkbox', 't-pagination', 't-tag', 't-alert', 't-loading', 't-icon',
    't-dropdown-menu', 't-dropdown-item', 't-popconfirm', 't-tooltip', 't-drawer', 't-empty']) {
    app.component(tag, (props, { slots }) => h(tag, props, slots.default?.()))
  }
  app.component('t-dropdown', (_, { slots }) => h('menu', slots.dropdown?.()))
  const root = node('root')
  app.mount(root)
  t.after(() => app.unmount())
  const flatten = (el: any): any[] => [el, ...el.children.flatMap(flatten)]
  const control = (tag: string, index = 0) => flatten(root).filter(el => el.tag === tag)[index]?.props
  const edit = (value: string, index = 0) => control('t-textarea', index)['onUpdate:modelValue'](value)
  const click = (index = 0) => control('t-button', index).onClick()
  const button = (key: string) => flatten(root).find(el => el.tag === 't-button' &&
    flatten(el).some(child => child.text === `datasource.gitRepo.${key}`))?.props
  return { errors, activeUser, button, changeStorage, source, control, edit, click, text: () => flatten(root).map(el => el.text).join(' ') }
}

test('edited rules invalidate the earlier request even when it finishes last', async t => {
  const old = deferred<ReturnType<typeof preview>>()
  const ui = mount(t, { previewGit: (id: string, include: string[], exclude: string[]) => {
    if (include[0] === '**') return old.promise
    assert.equal(id, 's')
    assert.equal(JSON.stringify([include, exclude]), '[["docs/**","README.md"],["docs/tmp/**"]]')
    return preview('new')
  } })
  ui.edit('**')
  const pending = ui.click()
  ui.edit('docs/**\r\nREADME.md')
  ui.edit('docs/tmp/**', 1)
  await ui.click()
  old.resolve(preview('old'))
  await pending
  await nextTick()
  assert.match(ui.text(), /sha-new/)
  assert.doesNotMatch(ui.text(), /sha-old/)
})

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>(done => { resolve = done })
  return { promise, resolve }
}

test('paged changes show reasons and counts and a source switch discards the pending page', async t => {
  const page = deferred<ReturnType<typeof preview>>()
  const ui = mount(t, {
    previewGit: () => ({ ...preview('p'), total: 2, unmatched_exclude: ['tmp/**'] }),
    getGitPreview: (source: string, id: string, number: number) => {
      assert.deepEqual([source, id, number], ['s', 'p', 2])
      return page.promise
    },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  assert.match(ui.text(), /tmp\/\*\*/)
  for (const kind of Object.keys(preview('p').counts)) assert.ok(ui.text().includes(kind))
  const pending = ui.control('t-pagination').onCurrentChange(2)
  ui.source.value = 'other'
  await nextTick()
  page.resolve(preview('p'))
  await pending
  await nextTick()
  assert.equal(ui.control('t-textarea').modelValue, '')
  assert.doesNotMatch(ui.text(), /sha-p/)
})

test('second page replaces paths and shows the reason', async t => {
  const ui = mount(t, {
    previewGit: () => ({ ...preview('p'), total: 2 }),
    getGitPreview: () => ({ ...preview('p'), total: 2, page: 2, changes: [{ kind: 'skipped', path: 'b.md', reason: 'binary' }] }),
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  await ui.control('t-pagination').onCurrentChange(2)
  await nextTick()
  assert.doesNotMatch(ui.text(), /a\.md/)
  assert.match(ui.text(), /b\.md/)
  assert.match(ui.text(), /binary/)
})

const removal = () => ({ ...preview('p'), counts: { ...preview('p').counts, pending_disable: 1 } })

test('pending disable requires separate consent, guards duplicate clicks and shows only the pending task', async t => {
  const task = deferred<unknown>()
  const calls: unknown[][] = []
  const ui = mount(t, { previewGit: removal, confirmGit: (...args: unknown[]) => { calls.push(args.slice(0, 4)); return task.promise } })
  ui.edit('docs/**')
  await ui.click()
  await nextTick()
  assert.equal(ui.control('t-button', 1).disabled, true)
  await ui.click(1)
  assert.equal(calls.length, 0)
  ui.control('t-checkbox')['onUpdate:modelValue'](true)
  await nextTick()
  assert.equal(ui.control('t-button', 1).disabled, false)
  const pending = ui.click(1)
  await ui.click(1)
  task.resolve({ id: 'task-1', preview_id: 'p', status: 'pending' })
  await pending
  await nextTick()
  assert.match(ui.text(), /task-1/)
  assert.match(ui.text(), /pendingTask/)
  assert.equal(ui.control('t-button', 1), ui.button('reconcile'))
  assert.deepEqual(calls, [['s', 'p', true, true]])
})

test('editing a rule before confirmation discards consent and requires a fresh preview', async t => {
  const ui = mount(t, { previewGit: removal })
  ui.edit('docs/**')
  await ui.click()
  await nextTick()
  ui.control('t-checkbox')['onUpdate:modelValue'](true)
  ui.edit('tmp/**', 1)
  await nextTick()
  assert.doesNotMatch(ui.text(), /sha-p/)
  await ui.click()
  await nextTick()
  assert.equal(ui.control('t-checkbox').modelValue, false)
  assert.equal(ui.control('t-button', 1).disabled, true)
})

for (const [label, fields] of [
  ['zeroMatches', { zero_matches: true, confirmable: false }],
  ['invalidPreview', { confirmable: false }],
  ['expired', { expires_at: '2000-01-01T00:00:00Z' }],
] as const) {
  test(`${label} explains why confirmation is disabled`, async t => {
    const calls: unknown[] = []
    const ui = mount(t, { previewGit: () => ({ ...preview('p'), ...fields }), confirmGit: () => calls.push('confirm') })
    ui.edit('**')
    await ui.click()
    await nextTick()
    assert.ok(ui.text().includes(label))
    assert.equal(ui.control('t-button', 1).disabled, true)
    await ui.click(1)
    assert.equal(calls.length, 0)
  })
}

test('confirmation expires while the preview remains open', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: Date.now() })
  const ui = mount(t, { previewGit: () => preview('p') })
  ui.edit('**')
  await ui.click()
  await nextTick()
  assert.equal(ui.control('t-button', 1).disabled, false)
  t.mock.timers.tick(900001)
  await nextTick()
  assert.equal(ui.control('t-button', 1).disabled, true)
})

for (const status of [403, 404, 409]) {
  test(`HTTP ${status} on confirmation invalidates the snapshot`, async t => {
    const calls: unknown[][] = []
    const ui = mount(t, { previewGit: () => preview('p'), confirmGit: (...args: unknown[]) => {
      calls.push(args.slice(0, 4))
      throw { $httpStatus: status, error: status === 409 ? 'git_preview_invalid' : 'git_preview_not_found' }
    } })
    ui.edit('**')
    await ui.click()
    await nextTick()
    await ui.click(1)
    await nextTick()
    assert.deepEqual(calls, [['s', 'p', false, true]])
    assert.doesNotMatch(ui.text(), /sha-p/)
    assert.match(ui.text(), /invalidPreview|unavailable/)
  })
}

for (const admin of [true, false]) {
  test(`Git preview entry respects management rights (admin=${admin}) and never triggers sync`, async t => {
    const sync = t.mock.fn()
    const ui = mount(t, {
      listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'active', knowledge_base_id: 's' }],
      triggerSync: sync,
    }, { admin })
    await new Promise(resolve => setImmediate(resolve))
    assert.equal(ui.text().includes('datasource.gitRepo.openPreview'), admin)
    assert.equal(ui.text().includes('datasource.syncNow'), admin)
    if (admin) {
      ui.control('t-dropdown-item', 1).onClick()
      await nextTick()
      assert.equal(ui.control('./DataSourceGitPreview.vue')['source-id'], 'git')
    }
    assert.equal(sync.mock.callCount(), 0)
  })
}

function largePreview() {
  return {
    ...removal(), page_size: 50, total: 51, counts: { ...removal().counts, added: 50 },
    changes: Array.from({ length: 50 }, (_, i) => ({ path: `${i}.md`, kind: 'added' })),
  }
}

for (const disable of [false, true]) {
  test(`unknown ${disable ? 'disable' : 'publish'} outcome only reads the original task, even after expiry`, async t => {
    t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: Date.now() })
    const write = t.mock.fn(async () => { throw { $httpStatus: 504 } })
    let reads = 0
    const getGitTask = t.mock.fn(async () => {
      if (++reads === 1) throw { $httpStatus: 503 }
      return { ...taskPage('completed'), id: 'recovered-task' }
    })
    const ui = mount(t, {
      previewGit: () => disable ? candidates(1) : largePreview(),
      getGitTask, disableGit: write, confirmGit: write,
    })
    ui.edit('**')
    await ui.click()
    await nextTick()
    ui.control('t-checkbox')['onUpdate:modelValue'](true)
    await nextTick()
    if (disable) {
      ui.button('reviewDisable').onClick()
      await nextTick()
    }
    await ui.button(disable ? 'confirmDisable' : 'confirm').onClick()
    await flush()
    assert.equal(reads, 1)
    assert.match(ui.text(), /confirmationUnknown/)
    ui.edit('other/**')
    t.mock.timers.tick(900001)
    await nextTick()
    assert.equal(ui.control('t-button').disabled, true)
    await ui.button('reloadTask').onClick()
    await flush()
    assert.equal(write.mock.callCount(), 1)
    assert.equal(reads, 2)
    for (const call of getGitTask.mock.calls) assert.deepEqual([...call.arguments], ['s', 'p', 1])
    assert.match(ui.text(), /recovered-task/)
    assert.doesNotMatch(ui.text(), /confirmationUnknown/)
  })
}

test('changing source discards a delayed verification of an unknown confirmation', async t => {
  const read = deferred<unknown>()
  const ui = mount(t, { previewGit: () => preview('p'), confirmGit: () => { throw { $httpStatus: 502 } },
    getGitTask: () => read.promise })
  ui.edit('**')
  await ui.click()
  await nextTick()
  ui.click(1)
  await flush()
  ui.source.value = 'other'
  await nextTick()
  read.resolve(taskPage('completed'))
  await flush()
  assert.doesNotMatch(ui.text(), /task-id|confirmationUnknown|sha-p/)
})

test('blank rule entries block preview and an empty exclude list is optional', async t => {
  const calls: string[][] = []
  const ui = mount(t, { previewGit: (_: string, _include: string[], exclude: string[]) => {
    calls.push([...exclude])
    return preview('valid')
  } })
  for (const [include, exclude] of [['\na.md', ''], ['', ''], ['docs/**\n\nREADME.md', ''], ['**', 'tmp/\n'], ['**', '  '], ['**', 'a\r\n \r\nb']]) {
    ui.edit(include)
    ui.edit(exclude, 1)
    await ui.click()
    await nextTick()
    assert.equal(calls.length, 0)
    assert.match(ui.text(), /datasource.gitRepo.emptyRule/)
  }
  ui.edit('**')
  ui.edit('', 1)
  await ui.click()
  await nextTick()
  assert.deepEqual(calls, [[]])
  assert.doesNotMatch(ui.text(), /emptyRule/)
})

test('only a manual name conflict allows separate creation and requires a new explicit confirmation', async t => {
  const previews: unknown[][] = []
  const confirmations: unknown[][] = []
  const ui = mount(t, {
    previewGit: (...args: unknown[]) => {
      previews.push(args.slice(0, 4))
      return previews.length === 1 ? { ...preview('p'), changes: [
        { path: 'a.md', kind: 'conflict', reason: 'manual_name' },
        { path: 'b.md', kind: 'conflict', reason: 'manual_copy' },
      ] } : { ...preview('new'), changes: [{ path: 'a.md', kind: 'added', create_separate: true }] }
    },
    confirmGit: (...args: unknown[]) => { confirmations.push(args.slice(0, 4)); return { id: 'old', preview_id: 'new', status: 'pending' } },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  assert.match(ui.text(), /createSeparate/)
  assert.equal(ui.control('t-button', 3), ui.button('reconcile'))
  await ui.click(1)
  await nextTick()
  assert.deepEqual(JSON.parse(JSON.stringify(previews[1])), ['s', ['**'], [], ['a.md']])
  assert.match(ui.text(), /sha-new/)
  assert.match(ui.text(), /separateSelected/)
  assert.equal(confirmations.length, 0)
  await ui.click(1)
  await nextTick()
  assert.deepEqual(confirmations, [['s', 'new', false, true]])
  assert.match(ui.text(), /pendingTask/)
})

function taskPage(status: string, page = 1) {
  return { id: 'task-id', preview_id: 'p', status, sha: 'current-sha', total: 2, page, page_size: 1,
    results: [{ path: `page-${page}.md`, kind: 'added', status: 'queued' }] }
}

const flush = () => new Promise(resolve => setImmediate(resolve))

test('latest task resumes by preview, polls the selected page and stops at completion with per-page counts', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const pages: unknown[][] = []
  const ui = mount(t, {
    getLatestGitTask: () => taskPage('queued'),
    getGitTask: (...args: unknown[]) => {
      pages.push(args)
      return pages.length === 1 ? taskPage('running', 2) : { ...taskPage('completed', 2), results: [
        { path: 'blocked.md', kind: 'updated', status: 'skipped', reason: 'manually_modified' },
      ] }
    },
  })
  await flush()
  assert.match(ui.text(), /queued/)
  await ui.control('t-pagination').onCurrentChange(2)
  await flush()
  assert.match(ui.text(), /running/)
  assert.doesNotMatch(ui.text(), /page-1/)
  t.mock.timers.tick(5000)
  await flush()
  assert.match(ui.text(), /taskCompleted/)
  assert.match(ui.text(), /completed 0/)
  assert.match(ui.text(), /conflict 1/)
  assert.match(ui.text(), /manually_modified/)
  t.mock.timers.tick(10000)
  await flush()
  assert.deepEqual(pages, [['s', 'p', 2], ['s', 'p', 2]])
})

test('published links use the historical SHA and reject unsafe sources', async t => {
  const url = 'https://git.example.org/org/docs/-/blob/old/a.md'
  const ui = mount(t, { getLatestGitTask: () => ({ ...taskPage('partial'), results: [
    { path: 'a.md', status: 'skipped', kind: 'unchanged', knowledge_id: 'doc-1', published_sha: 'old', source_url: url },
    ...['javascript:alert(1)', 'http://unsafe', 'https://user:password@unsafe/', '//unsafe', 'https://unsafe/?token=secret'].map(
      (source_url, i) => ({ path: `${i}.md`, status: 'uncertain', kind: 'updated', published_sha: 'old', source_url })),
  ] }) })
  await flush()
  assert.match(ui.text(), /doc-1/)
  assert.match(ui.text(), /old/)
  assert.match(ui.text(), /uncertain/)
  assert.match(ui.text(), /taskFailed 5/)
  assert.equal(ui.control('a').href, url)
  assert.equal(ui.control('a').rel, 'noopener noreferrer')
  assert.equal(ui.control('a', 1), undefined)
  assert.doesNotMatch(ui.text(), /unsafe|secret/)
})

test('confirmation fetches the exact task and access loss clears its paths, preview and timers', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const calls: unknown[][] = []
  const ui = mount(t, { previewGit: () => preview('p'), confirmGit: () => taskPage('queued'),
    getGitTask: (...args: unknown[]) => {
      calls.push(args)
      if (calls.length > 1) throw { $httpStatus: 403 }
      return taskPage('processing')
    },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  await ui.click(1)
  await flush()
  assert.match(ui.text(), /page-1/)
  t.mock.timers.tick(5000)
  await flush()
  assert.match(ui.text(), /unavailable/)
  assert.doesNotMatch(ui.text(), /task-id|page-1|sha-p/)
  assert.equal(ui.control('t-textarea').modelValue, '')
  t.mock.timers.tick(5000)
  await flush()
  assert.deepEqual(calls, [['s', 'p', 1], ['s', 'p', 1]])
})

test('a late latest response cannot restore data after switching source', async t => {
  const old = deferred<unknown>()
  const ui = mount(t, { getLatestGitTask: (id: string) => id === 's' ? old.promise : Promise.reject({ $httpStatus: 404 }) })
  ui.source.value = 'other'
  await flush()
  old.resolve(taskPage('running'))
  await flush()
  assert.doesNotMatch(ui.text(), /task-id|page-1|unavailable/)
})

test('Git publication states and decisions have labels in all six locales', async () => {
  for (const locale of ['zh-CN', 'zh-TW', 'en-US', 'ja-JP', 'ko-KR', 'ru-RU']) {
    const { default: messages } = await import(`../../../i18n/locales/${locale}/datasource.ts`)
    const labels = messages.datasource.gitRepo
    for (const key of ['queued', 'running', 'processing', 'submitted', 'completed', 'partial', 'taskFailed', 'uncertain',
      'restore', 'restoreUpdated', 'restore_conflict', 'verification_failed', 'disabled', 'restored', 'disableBlocked',
      'disableSelection', 'reviewDisable', 'disableWarning', 'backToSelection', 'confirmDisable', 'disableReselect',
      'manual_copy', 'manual_name', 'existing_source', 'publication_in_progress', 'createSeparate', 'separateSelected',
      'knowledge_base_invalid', 'result_not_saved', 'pageCounts', 'source', 'reloadTask', 'previousFailedTask', 'latestTask', 'retryFile', 'retryUnknown', 'retrievalInterrupted', 'lastSuccess', 'documentId', 'taskCompleted']) assert.ok(labels[key], `${locale} ${key}`)
    for (const key of ['disableTooLarge', 'previewTooLarge']) assert.match(labels[key], /128 KiB/)
    for (const key of ['confirmRemoval', 'disableSelection', 'disableWarning']) assert.match(labels[key], /\{count\}/)
  }
})

for (const change of ['admin', 'userId', 'tenantId'] as const) {
  test(`open Git drawer closes when ${change} changes`, async t => {
    const auth = reactive({ admin: true, userId: 'u', tenantId: 'tenant' })
    const ui = mount(t, {
      listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'active', knowledge_base_id: 's' }],
    }, auth)
    await flush()
    ui.control('t-dropdown-item', 1).onClick()
    await nextTick()
    assert.ok(ui.control('./DataSourceGitPreview.vue'))
    if (change === 'admin') auth.admin = false
    else auth[change] = 'other'
    await flush()
    assert.equal(ui.control('./DataSourceGitPreview.vue'), undefined)
  })
}

test('retrying a failed result query does not resubmit publication', async t => {
  const confirmGit = t.mock.fn(() => taskPage('failed'))
  let queries = 0
  const ui = mount(t, { previewGit: () => preview('p'), confirmGit,
    getGitTask: () => {
      if (!queries++) throw { $httpStatus: 503 }
      return { ...taskPage('failed'), results: [{ path: 'failed.md', kind: 'added', status: 'failed', reason: 'enqueue_failed' }] }
    },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  await ui.click(1)
  await flush()
  assert.match(ui.text(), /reloadTask/)
  await ui.click(1)
  await flush()
  assert.match(ui.text(), /enqueue_failed/)
  assert.equal(confirmGit.mock.callCount(), 1)
})

for (const [key, value] of [
  ['weknora_token', null], ['weknora_token', 'other'], ['weknora_user', '{"id":"other"}'], ['weknora_selected_tenant_id', '2'],
  ['weknora_tenant', '{"id":2}'], ['weknora_memberships', '[{"tenant_id":1,"role":"viewer"}]'], [null, null],
] as const) {
  test(`cross-tab ${key} removes terminal details and prevents opening with stale Pinia state`, async t => {
    const settings = mount(t, {
      listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'active', knowledge_base_id: 's' }],
    }, { admin: true })
    const ui = mount(t, { getLatestGitTask: () => taskPage('completed') })
    await flush()
    const open = settings.control('t-dropdown-item', 1).onClick
    open()
    await nextTick()
    assert.ok(settings.control('./DataSourceGitPreview.vue'))
    assert.match(ui.text(), /page-1/)
    settings.changeStorage(key, value)
    ui.changeStorage(key, value)
    await nextTick()
    open()
    await nextTick()
    assert.doesNotMatch(settings.text(), /openPreview|syncNow/)
    assert.equal(settings.control('./DataSourceGitPreview.vue'), undefined)
    assert.doesNotMatch(ui.text(), /task-id|page-1/)
  })
}

test('identity changes before the storage event block confirmation and delayed responses', async t => {
  const confirmGit = t.mock.fn()
  const ui = mount(t, { previewGit: () => preview('p'), confirmGit })
  ui.edit('**')
  await ui.click()
  await nextTick()
  ui.changeStorage('weknora_selected_tenant_id', '2', false)
  await ui.click(1)
  await nextTick()
  assert.equal(confirmGit.mock.callCount(), 0)
  assert.doesNotMatch(ui.text(), /sha-p/)
  const late = deferred<unknown>()
  const pending = mount(t, { getLatestGitTask: () => late.promise })
  pending.changeStorage('weknora_user', '{"id":"other"}', false)
  late.resolve(taskPage('completed'))
  await flush()
  assert.doesNotMatch(pending.text(), /task-id|page-1/)
})

test('editing rules keeps a confirmed task polling and shows publication failure causes', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  let calls = 0
  const ui = mount(t, {
    previewGit: () => preview('p'), confirmGit: () => taskPage('queued'),
    getGitTask: () => ++calls === 1 ? taskPage('processing') : { ...taskPage('failed'), results: [
      { path: 'a.md', kind: 'added', status: 'failed', reason: 'knowledge_base_invalid' },
      { path: 'b.md', kind: 'updated', status: 'failed', reason: 'result_not_saved' },
    ] },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  await ui.click(1)
  await flush()
  ui.edit('docs/**')
  ui.edit('tmp/**', 1)
  await nextTick()
  assert.match(ui.text(), /page-1/)
  t.mock.timers.tick(5000)
  await flush()
  assert.match(ui.text(), /knowledge_base_invalid/)
  assert.match(ui.text(), /result_not_saved/)
  assert.equal(calls, 2)
})

test('same-user token refresh preserves the task and a different user token clears it', async t => {
  const ui = mount(t, { getLatestGitTask: () => taskPage('completed') })
  const token = (user_id: string) => `header.${Buffer.from(JSON.stringify({ user_id, tenant_id: 1 })).toString('base64url')}.signature`
  await flush()
  ui.changeStorage('weknora_token', token('u'))
  await nextTick()
  assert.match(ui.text(), /page-1/)
  ui.changeStorage('weknora_token', token('other'))
  await nextTick()
  assert.doesNotMatch(ui.text(), /task-id|page-1/)
})

test('a confirmation returning after a cross-tab logout cannot start polling', async t => {
  const late = deferred<unknown>()
  const getGitTask = t.mock.fn()
  const ui = mount(t, { previewGit: () => preview('p'), confirmGit: () => late.promise, getGitTask })
  ui.edit('**')
  await ui.click()
  await nextTick()
  const request = ui.click(1)
  ui.changeStorage('weknora_token', null)
  late.resolve(taskPage('running'))
  await request
  await nextTick()
  assert.equal(getGitTask.mock.callCount(), 0)
  assert.doesNotMatch(ui.text(), /task-id|page-1|sha-p/)
})

test('a new preview and the previous task use independent request lifetimes', async t => {
  const late = deferred<unknown>()
  const ui = mount(t, { getLatestGitTask: () => late.promise, previewGit: () => preview('new') })
  ui.edit('**')
  await ui.click()
  late.resolve(taskPage('completed'))
  await flush()
  assert.match(ui.text(), /sha-new/)
  assert.match(ui.text(), /page-1/)
  assert.equal(ui.control('t-button', 1).disabled, false)
  ui.edit('new/**')
  await nextTick()
  assert.doesNotMatch(ui.text(), /sha-new/)
  assert.match(ui.text(), /page-1/)
})

for (const lost of [false, true]) {
  test(`confirmation of B survives attempted edits while A is polling (lost response=${lost})`, async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] })
    const confirmation = deferred<void>()
    const calls: unknown[][] = []
    const pages: string[] = []
    const running = (id: string) => ({ ...taskPage('running'), id: `task-${id}`, preview_id: id })
    const ui = mount(t, {
      getLatestGitTask: () => running('A'),
      getGitTask: (_source: string, id: string) => { pages.push(id); return running(id) },
      previewGit: () => ({ ...removal(), id: 'B' }),
      confirmGit: async (...args: unknown[]) => {
        calls.push(args)
        await confirmation.promise
        if (lost && calls.length === 1) throw { $httpStatus: 504 }
        return running('B')
      },
    })
    await flush()
    ui.edit('docs/**')
    await ui.click()
    await nextTick()
    ui.control('t-checkbox')['onUpdate:modelValue'](true)
    const pending = ui.click(1)
    ui.edit('other/**')
    ui.edit('tmp/**', 1)
    await nextTick()
    assert.equal(ui.control('t-textarea').disabled, true)
    assert.equal(ui.control('t-textarea', 1).disabled, true)
    assert.equal(ui.control('t-textarea').modelValue, 'docs/**')
    assert.equal(ui.control('t-textarea', 1).modelValue, '')
    assert.equal(ui.control('t-button').disabled, true)
    assert.match(ui.text(), /task-A/)
    t.mock.timers.tick(3000)
    await flush()
    confirmation.resolve()
    await pending
    await flush()
    assert.equal(calls.length, 1)
    assert.deepEqual(calls[0].slice(0, 4), ['s', 'B', true, true])
    assert.match(ui.text(), /task-B/)
    assert.doesNotMatch(ui.text(), /task-A/)
    assert.equal(ui.control('t-textarea').disabled, false)
    ui.edit('after/**')
    t.mock.timers.tick(3000)
    await flush()
    assert.deepEqual(pages, ['A', 'B', 'B'])
  })
}

function retryView() {
  return { ...taskPage('partial', 2), page_size: 50, total: 58, generation: 8, results: [
    { path: 'ok.md', kind: 'added', status: 'completed', ordinal: 56 },
    { path: 'failed.md', kind: 'updated', status: 'failed', reason: 'native_failed', ordinal: 57,
      retryable: true, retrieval_interrupted: true, published_sha: 'old' },
  ] }
}

test('after refresh a later confirmation links to older failures and keeps retry pagination', async t => {
  const retry = t.mock.fn(() => ({ ...taskPage('queued'), preview_id: 'A' }))
  const reads: unknown[][] = []
  const ui = mount(t, {
    getLatestGitTask: () => ({ ...taskPage('completed'), preview_id: 'C', previous_failed_preview_id: 'B' }),
    getGitTask: (...args: unknown[]) => {
      reads.push(args)
      if (args[1] === 'B') return { ...taskPage('partial'), preview_id: 'B', previous_failed_preview_id: 'A' }
      return { ...(args[2] === 2 ? retryView() : taskPage('failed')), preview_id: 'A' }
    },
    retryGitTask: retry,
  })
  await flush()
  assert.match(ui.text(), /previousFailedTask/)
  await ui.click(1)
  await flush()
  await ui.click(1)
  await flush()
  await ui.control('t-pagination').onCurrentChange(2)
  await flush()
  await ui.click(1)
  await flush()
  assert.deepEqual([...retry.mock.calls[0].arguments].slice(0, 4), ['s', 'A', 57, 8])
  assert.deepEqual(reads, [['s', 'B', 1], ['s', 'A', 1], ['s', 'A', 2], ['s', 'A', 2]])
  assert.match(ui.text(), /latestTask/)
  await ui.click(2)
  await flush()
  assert.doesNotMatch(ui.text(), /failed.md|latestTask/)
})

test('retry uses the persisted ordinal once and reloads the selected task page', async t => {
  const pending = deferred<unknown>()
  const retry = t.mock.fn(() => pending.promise)
  const reload = t.mock.fn(() => taskPage('completed', 2))
  const ui = mount(t, { getLatestGitTask: retryView, retryGitTask: retry, getGitTask: reload })
  await flush()
  assert.match(ui.text(), /retrievalInterrupted/)
  assert.match(ui.text(), /lastSuccess/)
  const first = ui.click(1)
  ui.click(1)
  assert.equal(retry.mock.callCount(), 1)
  assert.deepEqual(Array.from(retry.mock.calls[0].arguments).slice(0, 4), ['s', 'p', 57, 8])
  pending.resolve(taskPage('queued'))
  await first
  await flush()
  assert.deepEqual([...reload.mock.calls[0].arguments], ['s', 'p', 2])
  assert.doesNotMatch(ui.text(), /retryFile|failed.md/)
})

for (const status of [403, 409, 503]) {
  test(`retry ${status} clears access or requires a fresh task read`, async t => {
    const ui = mount(t, { getLatestGitTask: retryView, retryGitTask: async () => { throw { $httpStatus: status } },
      getGitTask: () => taskPage('completed', 2) })
    await flush()
    await ui.click(1)
    await flush()
    assert.doesNotMatch(ui.text(), /retryFile/)
    if (status === 403) {
      assert.doesNotMatch(ui.text(), /failed.md|task-id|reloadTask/)
      return
    }
    assert.match(ui.text(), /reloadTask/)
    await ui.click(1)
    await flush()
    assert.match(ui.text(), /taskCompleted/)
  })
}

test('late retry cannot restore private results after sign-out', async t => {
  const pending = deferred<unknown>()
  const reload = t.mock.fn()
  const ui = mount(t, { getLatestGitTask: retryView, retryGitTask: () => pending.promise, getGitTask: reload })
  await flush()
  const first = ui.click(1)
  ui.changeStorage('weknora_token', null)
  pending.resolve(taskPage('queued'))
  await first
  await flush()
  assert.equal(reload.mock.callCount(), 0)
  assert.doesNotMatch(ui.text(), /task-id|failed.md|retryFile/)
})

test('unverified, manually edited and expired snapshots never offer retry', async t => {
  const ui = mount(t, { getLatestGitTask: () => ({ ...retryView(), results: [
    { path: 'a', ordinal: 0, kind: 'added', status: 'uncertain', retryable: true },
    { path: 'b', ordinal: 1, kind: 'updated', status: 'failed', reason: 'manually_modified' },
    { path: 'c', ordinal: 2, kind: 'added', status: 'failed', reason: 'preview_required' },
  ] }) })
  await flush()
  assert.doesNotMatch(ui.text(), /retryFile/)
  assert.match(ui.text(), /preview_required/)
})


test('unknown retry outcome blocks another confirmation until the original page reloads', async t => {
  const confirmGit = t.mock.fn()
  let reads = 0
  const reload = t.mock.fn(async (_id: string, _preview: string, page: number) => {
    assert.equal(page, 2)
    if (++reads === 2) throw { $httpStatus: 503 }
    return retryView()
  })
  const ui = mount(t, { getLatestGitTask: () => ({ ...taskPage('partial'), total: 58, page_size: 50 }),
    getGitTask: reload, retryGitTask: () => taskPage('queued'), previewGit: () => preview('new'), confirmGit })
  await flush()
  await ui.control('t-pagination').onCurrentChange(2)
  ui.edit('**')
  await ui.click()
  await flush()
  await ui.click(2)
  await flush()
  assert.match(ui.text(), /reloadTask/)
  assert.equal(ui.control('t-button', 1).disabled, true)
  await ui.click(1)
  assert.equal(confirmGit.mock.callCount(), 0)
  await ui.click(2)
  await flush()
  assert.equal(ui.control('t-button', 1).disabled, false)
  assert.match(ui.text(), /retryFile/)
})

test('retry session guard rejects the previous user before a 401 replay', async t => {
  const pending = deferred<unknown>()
  let current!: () => boolean
  const ui = mount(t, { getLatestGitTask: retryView, retryGitTask: (...args: unknown[]) => {
    current = args[4] as () => boolean
    return pending.promise
  } })
  await flush()
  const first = ui.click(1)
  assert.equal(current(), true)
  ui.changeStorage('weknora_user', JSON.stringify({ id: 'other' }), false)
  assert.equal(current(), false)
  pending.resolve(taskPage('queued'))
  await first
  await flush()
  assert.doesNotMatch(ui.text(), /task-id|failed.md/)
})


test('a repaired preview conflict counts as published and a failed repair remains retryable', async t => {
  const ui = mount(t, { getLatestGitTask: () => ({ ...retryView(), results: [
    { path: 'fixed.md', kind: 'conflict', status: 'completed', ordinal: 1 },
    { path: 'missing.md', kind: 'conflict', status: 'failed', reason: 'target_missing', ordinal: 2, retryable: true },
  ] }) })
  await flush()
  assert.match(ui.text(), /completed 1/)
  assert.match(ui.text(), /taskFailed 1/)
  assert.match(ui.text(), /retryFile/)
})


test('an unknown POST result can only be verified on the original page', async t => {
  const reload = t.mock.fn(() => taskPage('completed', 2))
  const ui = mount(t, { getLatestGitTask: retryView, retryGitTask: async () => { throw { $httpStatus: 503 } }, getGitTask: reload })
  await flush()
  await ui.click(1)
  await flush()
  const pager = ui.control('t-pagination')
  await pager.onCurrentChange(1)
  assert.equal(reload.mock.callCount(), 0)
  assert.equal(pager.disabled, true)
  await ui.click(1)
  await flush()
  assert.deepEqual([...reload.mock.calls[0].arguments], ['s', 'p', 2])
  assert.match(ui.text(), /taskCompleted/)
})

function candidates(page: number) {
  return { ...preview('p'), can_disable: true, confirmable: false, zero_matches: true, page, total: 3,
    counts: { ...preview('p').counts, added: 0, pending_disable: 3 },
    changes: [{ path: `old-${page}.md`, kind: 'pending_disable', reason: 'outside_selection', binding_version: 4 }] }
}

test('rename on a later page requires publishing and a fresh preview before selecting old paths', async t => {
  let ready = false
  const ui = mount(t, { previewGit: () => ready ? candidates(1) : { ...candidates(1), can_disable: false,
    zero_matches: false, confirmable: true, counts: { ...candidates(1).counts, added: 1, pending_disable: 2 } } })
  ui.edit('docs/**')
  await ui.click()
  await nextTick()
  assert.match(ui.text(), /disableBlocked/)
  assert.equal(ui.button('reviewDisable'), undefined)
  ready = true
  await ui.click()
  await nextTick()
  assert.equal(ui.button('reviewDisable').disabled, true)
  assert.equal(ui.control('t-checkbox').modelValue, false)
  ui.control('t-checkbox')['onUpdate:modelValue'](true)
  await nextTick()
  assert.equal(ui.button('reviewDisable').disabled, false)
  ui.changeStorage('weknora_selected_tenant_id', '2')
  ui.changeStorage('weknora_selected_tenant_id', null)
  await nextTick()
  assert.doesNotMatch(ui.text(), /old-1|reviewDisable/)
})

test('zero matches requires explicit review of paths across pages and only one guarded disable request', async t => {
  const writes: string[][] = []
  const commit = deferred<unknown>()
  let valid!: () => boolean
  const ui = mount(t, {
    previewGit: () => candidates(1), getGitPreview: (_s: string, _p: string, page: number) => candidates(page),
    disableGit: (s: string, p: string, paths: string[], guard: () => boolean) => {
      valid = guard
      writes.push([s, p, ...paths])
      return commit.promise
    },
    getGitTask: () => ({ ...taskPage('completed'), results: [{ path: 'old-3.md', kind: 'pending_disable', status: 'disabled' }] }),
  })
  ui.edit('missing/**')
  await ui.click()
  await nextTick()
  for (const [index, page] of [1, 3, 1].entries()) {
    await ui.control('t-pagination').onCurrentChange(page)
    await nextTick()
    const box = ui.control('t-checkbox')
    assert.equal(box.modelValue, index === 2)
    box['onUpdate:modelValue'](true)
    await nextTick()
  }
  ui.button('reviewDisable').onClick()
  await nextTick()
  assert.match(ui.text(), /old-3.md/)
  assert.equal(writes.length, 0)
  ui.button('confirmDisable').onClick()
  ui.button('confirmDisable').onClick()
  assert.deepEqual(writes, [['s', 'p', 'old-1.md', 'old-3.md']])
  assert.equal(valid(), true)
  commit.resolve(taskPage('queued'))
  await flush()
  assert.match(ui.text(), /gitRepo.disabled 1/)
  assert.doesNotMatch(ui.text(), /confirmDisable|NaN/)
  assert.equal(valid(), false)
})

test('restore distinguishes reusing a document from rebuilding and requires publish consent', async t => {
  const confirmGit = t.mock.fn(() => taskPage('queued'))
  const ui = mount(t, { previewGit: () => ({ ...preview('p'), counts: { restore: 1, updated: 1 }, changes: [
    { kind: 'restore', reason: 'restore', path: 'same.md' }, { kind: 'updated', reason: 'restore', path: 'changed.md' },
  ] }), confirmGit, getGitTask: () => ({ ...taskPage('completed'), results: [
    { kind: 'restore', status: 'completed', path: 'same.md' },
    { kind: 'updated', reason: 'restore', status: 'completed', path: 'changed.md' },
  ] }) })
  ui.edit('**')
  await ui.click()
  await nextTick()
  assert.match(ui.text(), /same.md.*gitRepo.restore .*changed.md.*restoreUpdated/)
  assert.equal(confirmGit.mock.callCount(), 0)
  await ui.button('confirm').onClick()
  await flush()
  assert.match(ui.text(), /same.md.*restored.*changed.md.*restoreUpdated/)
})

for (const total of [1, 2]) {
  test(`disable verification failure with ${total} file(s) respects server retry eligibility`, async t => {
    const retryGitTask = t.mock.fn(() => taskPage('queued'))
    const ui = mount(t, { getLatestGitTask: () => ({ ...taskPage('failed'), generation: 3, total, results: [
      { kind: 'pending_disable', status: 'failed', reason: 'verification_failed', path: 'a.md', ordinal: 0, retryable: total === 1 },
    ] }), retryGitTask, getGitTask: () => ({ ...taskPage('completed'), results: [
      { kind: 'pending_disable', status: 'restored', path: 'a.md' },
    ] }) })
    await flush()
    if (total === 2) {
      assert.match(ui.text(), /disableReselect/)
      assert.equal(ui.button('retryFile'), undefined)
      return
    }
    await ui.button('retryFile').onClick()
    await flush()
    assert.deepEqual([...retryGitTask.mock.calls[0].arguments].slice(0, 4), ['s', 'p', 0, 3])
    assert.match(ui.text(), /restored 1/)
    assert.doesNotMatch(ui.text(), /NaN/)
  })
}

test('switching between authorized administrators invalidates selection and an in-flight disable even after switching back', async t => {
  const pending = deferred<unknown>()
  const getGitTask = t.mock.fn()
  let current!: () => boolean
  const ui = mount(t, { previewGit: () => candidates(1), getGitTask,
    disableGit: (_s: string, _p: string, _paths: string[], guard: () => boolean) => {
      current = guard
      return pending.promise
    },
  })
  ui.edit('docs/**')
  await ui.click()
  await nextTick()
  ui.control('t-checkbox')['onUpdate:modelValue'](true)
  await nextTick()
  ui.button('reviewDisable').onClick()
  await nextTick()
  const request = ui.button('confirmDisable').onClick()
  assert.equal(current(), true)
  for (const id of ['other', 'u']) {
    ui.changeStorage('weknora_user', JSON.stringify({ id }), false)
    ui.activeUser.value = id
  }
  assert.equal(current(), false)
  pending.resolve(taskPage('queued'))
  await request
  await flush()
  assert.equal(getGitTask.mock.callCount(), 0)
  assert.doesNotMatch(ui.text(), /old-1|reviewDisable|task-id/)
})

test('a retry response for another preview must be verified against the failed task on the original page', async t => {
  const getGitTask = t.mock.fn(() => taskPage('completed', 2))
  const ui = mount(t, { getLatestGitTask: retryView, getGitTask,
    retryGitTask: () => ({ ...taskPage('queued'), preview_id: 'other' }) })
  await flush()
  await ui.button('retryFile').onClick()
  await flush()
  assert.deepEqual([...getGitTask.mock.calls[0].arguments], ['s', 'p', 2])
  assert.match(ui.text(), /taskCompleted/)
})

test('refresh shows the latest disable and follows failed publication and disable links back to latest', async t => {
  const latest = t.mock.fn(() => ({ ...taskPage('completed'), preview_id: 'C', previous_failed_preview_id: 'B',
    results: [{ path: 'latest.md', kind: 'pending_disable', status: 'disabled' }] }))
  const ui = mount(t, { getLatestGitTask: latest, getGitTask: (_s: string, id: string) => id === 'B'
    ? { ...taskPage('failed'), preview_id: 'B', previous_failed_preview_id: 'A',
        results: [{ path: 'publish.md', kind: 'updated', status: 'failed', reason: 'native_failed' }] }
    : { ...taskPage('failed'), preview_id: 'A', generation: 3, total: 1,
        results: [{ path: 'disable.md', kind: 'pending_disable', status: 'failed', reason: 'verification_failed', ordinal: 0, retryable: true }] },
  })
  await flush()
  assert.match(ui.text(), /latest.md.*gitRepo.disabled/)
  await ui.button('previousFailedTask').onClick()
  await flush()
  assert.match(ui.text(), /publish.md.*native_failed/)
  await ui.button('previousFailedTask').onClick()
  await flush()
  assert.match(ui.text(), /disable.md.*verification_failed.*retryFile/)
  await ui.button('latestTask').onClick()
  await flush()
  assert.equal(latest.mock.callCount(), 2)
  assert.match(ui.text(), /latest.md.*gitRepo.disabled/)
  assert.doesNotMatch(ui.text(), /publish.md|disable.md/)
})

test('disable measures the JSON envelope, escaping and UTF-8 across pages, and unchecking removes the limit', async t => {
  const first = '界'.repeat(43681) + 'a".md'
  const paths = [first, 'abc.md', 'x.md']
  assert.equal(Buffer.byteLength(JSON.stringify({ paths: paths.slice(0, 2) })), 128 * 1024)
  const page = (n: number) => ({ ...candidates(n), changes: [{ ...candidates(n).changes[0], path: paths[n - 1] }] })
  const ui = mount(t, { previewGit: () => page(1), getGitPreview: (_s: string, _p: string, n: number) => page(n) })
  ui.edit('**')
  await ui.click()
  for (const n of [1, 2, 3]) {
    await nextTick()
    await ui.control('t-pagination').onCurrentChange(n)
    await nextTick()
    ui.control('t-checkbox')['onUpdate:modelValue'](true)
    await nextTick()
    assert.equal(ui.button('reviewDisable').disabled, n === 3)
  }
  assert.match(ui.text(), /disableTooLarge/)
  ui.button('reviewDisable').onClick()
  await nextTick()
  assert.equal(ui.button('confirmDisable'), undefined)
  ui.control('t-checkbox')['onUpdate:modelValue'](false)
  await nextTick()
  assert.doesNotMatch(ui.text(), /disableTooLarge/)
  assert.equal(ui.button('reviewDisable').disabled, false)
})

test('preview blocks an oversized UTF-8 rules request before submission', async t => {
  const previewGit = t.mock.fn(() => preview('p'))
  const ui = mount(t, { previewGit })
  ui.edit('界'.repeat(43691))
  await nextTick()
  assert.equal(ui.button('generate').disabled, true)
  await ui.click()
  assert.equal(previewGit.mock.callCount(), 0)
  assert.match(ui.text(), /previewTooLarge/)
  ui.edit('**')
  await nextTick()
  assert.equal(ui.button('generate').disabled, false)
})

test('offers recovery for a verified interrupted submission', async t => {
  const ui = mount(t, { getLatestGitTask: () => ({ ...retryView(), results: [
    { path: 'a.md', ordinal: 0, kind: 'added', status: 'uncertain', reason: 'completion_unverified', retryable: true },
  ] }) })
  await flush()
  assert.match(ui.text(), /retryFile/)
})

test('automatic Git sources run the saved scope and open the publication task', async t => {
  const sync = t.mock.fn(async () => ({ id: 'task' }))
  const ui = mount(t, {
    listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'active', knowledge_base_id: 's',
      config: { git_sync: { mode: 'automatic', schedule: '0 */30 * * * *', include: ['docs/'] } } }],
    syncGitNow: sync,
  }, { admin: true })
  await new Promise(resolve => setImmediate(resolve))
  assert.match(ui.text(), /datasource.syncNow/)
  await ui.control('t-dropdown-item', 2).onClick()
  await nextTick()
  assert.equal(sync.mock.callCount(), 1)
  assert.equal(ui.control('./DataSourceGitPreview.vue')['source-id'], 'git')
})

test('paused Git source shows independent check and publication times and queued work', async t => {
  const ui = mount(t, {
    listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'paused', knowledge_base_id: 's',
      config: { git_sync: { mode: 'automatic', schedule: '0 */5 * * * *' } },
      last_sync_at: '2027-01-01T00:00:00Z', last_sync_result: { checked_at: '2027-01-02T00:00:00Z', pending: true } }],
  }, { admin: true })
  await flush()
  assert.match(ui.text(), /datasource.status.paused/)
  assert.match(ui.text(), /gitRepo.lastCheck/)
  assert.match(ui.text(), /gitRepo.lastSuccessTime/)
  assert.match(ui.text(), /gitRepo.queued/)
  assert.ok(ui.text().includes(new Date('2027-01-01T00:00:00Z').toLocaleString()))
  assert.ok(ui.text().includes(new Date('2027-01-02T00:00:00Z').toLocaleString()))
})

test('manual Git sync opens the generated preview without confirming publication', async t => {
  const sync = t.mock.fn(async () => ({ status: 'preview', preview_id: 'new' }))
  const ui = mount(t, {
    listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'paused', knowledge_base_id: 's' }],
    syncGitNow: sync,
  }, { admin: true })
  await flush()
  await ui.control('t-dropdown-item', 2).onClick()
  await nextTick()
  assert.equal(sync.mock.callCount(), 1)
  assert.equal(ui.control('./DataSourceGitPreview.vue')['generated-preview'], 'new')
})

test('unchanged automatic Git check leaves the latest publication drawer closed', async t => {
  const ui = mount(t, {
    listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'active', knowledge_base_id: 's',
      config: { git_sync: { mode: 'automatic', schedule: '0 */15 * * * *' } } }],
    syncGitNow: async () => ({ status: 'unchanged' }),
  }, { admin: true })
  await flush()
  await ui.control('t-dropdown-item', 2).onClick()
  await nextTick()
  assert.equal(ui.control('./DataSourceGitPreview.vue'), undefined)
})

test('manual reconciliation displays the complete snapshot without publishing', async t => {
  const ui = mount(t, { reconcileGit: async () => ({ ...preview('full'), include: ['**'], exclude: [] }) })
  await ui.button('reconcile').onClick()
  await nextTick()
  assert.match(ui.text(), /sha-full/)
})

test('guard approval covers the entire snapshot across pages', async t => {
  const writes: unknown[] = []
  const ui = mount(t, { previewGit: () => ({ ...candidates(1), guarded: true }),
    disableGit: (_s: string, _p: string, selection: unknown) => { writes.push(selection); return {id:'task',preview_id:'p',status:'pending'} },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  assert.match(ui.text(), /approval_required/)
  ui.button('reviewDisable').onClick()
  await nextTick()
  await ui.button('confirmDisable').onClick()
  assert.deepEqual(writes, ['all_guarded'])
})

test('Git sync reports lost authorization and refreshes the reauthorization action', async t => {
  const ds = { id: 'git', name: 'Docs', type: 'git_repo', status: 'active', knowledge_base_id: 's' }
  let paused = false
  const ui = mount(t, {
    listDataSources: () => [paused ? { ...ds, status: 'paused', error_message: 'git_authorization_failed' } : ds],
    syncGitNow: async () => {
      paused = true
      throw { $httpStatus: 409, error: 'git_authorization_failed' }
    },
  }, { admin: true })
  await flush()
  await ui.control('t-dropdown-item', 2).onClick()
  await nextTick()
  assert.deepEqual(ui.errors, ['datasource.gitRepo.authFailed'])
  assert.match(ui.text(), /gitRepo.reauthorize/)
})

test('Git reconciliation distinguishes lost authorization from a stale preview', async t => {
  const ui = mount(t, { reconcileGit: async () => { throw { $httpStatus: 409, error: 'git_authorization_failed' } } })
  await ui.button('reconcile').onClick()
  await nextTick()
  assert.match(ui.text(), /gitRepo.authFailed/)
})

test('Git authorization pause replaces sync and resume with reauthorization', async t => {
  const ui = mount(t, {
    listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'paused', knowledge_base_id: 's',
      error_message: 'git_authorization_failed' }],
  }, { admin: true })
  await flush()
  assert.match(ui.text(), /gitRepo.reauthorize/)
  assert.doesNotMatch(ui.text(), /datasource.syncNow|datasource.resume/)
  await ui.control('t-dropdown-item', 0).onClick()
  await nextTick()
  assert.equal(ui.control('./DataSourceEditorDialog.vue')['data-source'].id, 'git')
})

test('Git retry shows its due time and keeps the last successful sync visible', async t => {
  const ui = mount(t, {
    listDataSources: () => [{ id: 'git', name: 'Docs', type: 'git_repo', status: 'active', knowledge_base_id: 's',
      last_sync_at: '2027-01-01T00:00:00Z', error_message: 'git_retry_pending',
      last_sync_result: { retry: { at: '2027-01-02T01:00:00Z', count: 2 } } }],
  }, { admin: true })
  await flush()
  assert.match(ui.text(), /gitRepo.nextRetry/)
  assert.ok(ui.text().includes(new Date('2027-01-02T01:00:00Z').toLocaleString()))
  assert.ok(ui.text().includes(new Date('2027-01-01T00:00:00Z').toLocaleString()))
})

test('Git history opens the selected publication and retries only its verified file generation', async t => {
  const retry = t.mock.fn(() => taskPage('queued'))
  const ui = mount(t, {
    getGitHistory: () => ({ total: 1, alerts: [], tasks: [{ ...taskPage('partial'),
      created_at: '2027-01-01T00:00:00Z', finished_at: '2027-01-01T00:00:04Z',
      authorized_by: 'admin-u', trigger: 'system', from_sha: 'before-sha', counts: { updated: 2 }, results: { failed: 1, completed: 1 } }] }),
    getGitTask: () => retryView(), retryGitTask: retry,
  })
  await flush()
  await ui.button('history').onClick()
  await flush()
  assert.match(ui.text(), /admin-u/)
  assert.match(ui.text(), /before-sha.*current-sha/)
  assert.match(ui.text(), /updated 2/)
  assert.match(ui.text(), /taskFailed 1/)
  await ui.button('viewTask').onClick()
  await flush()
  assert.match(ui.text(), /failed.md/)
  await ui.button('retryFile').onClick()
  assert.deepEqual([...retry.mock.calls[0].arguments].slice(0, 4), ['s', 'p', 57, 8])
})

test('Git source merges duplicate warnings and opens a fresh guarded review', async t => {
  const ui = mount(t, {
    listDataSources: () => [{ id: 'git', type: 'git_repo', knowledge_base_id: 's', status: 'active',
      git_alerts: ['approval_required', 'approval_required', 'conflict'], config: { git_sync: { mode: 'automatic', include: ['**'] } } }],
  }, { admin: true })
  await flush()
  assert.equal(ui.text().match(/gitRepo.approval_required/g)?.length, 1)
  assert.match(ui.text(), /gitRepo.conflict/)
  await ui.control('button').onClick({ stopPropagation() {} })
  await nextTick()
  assert.equal(ui.control('./DataSourceGitPreview.vue')['initial-action'], 'approval_required')
})

test('approval action reloads the saved scope without consuming a historical preview', async t => {
  const writes = t.mock.fn()
  const read = t.mock.fn(() => ({ ...candidates(1), guarded: true }))
  const ui = mount(t, { previewGit: read, disableGit: writes }, undefined, {
    initialAction: 'approval_required', policy: { include: ['docs/**'], exclude: ['docs/tmp/**'] },
  })
  await flush()
  assert.equal(JSON.stringify(read.mock.calls[0].arguments.slice(0, 3)), '["s",["docs/**"],["docs/tmp/**"]]')
  assert.match(ui.text(), /approval_required/)
  assert.equal(writes.mock.callCount(), 0)
})

test('a late history page cannot expose results after sign-out', async t => {
  const pending = deferred<unknown>()
  const ui = mount(t, { getGitHistory: () => pending.promise }, undefined, { initialAction: 'history' })
  ui.changeStorage('weknora_token', null)
  pending.resolve({ tasks: [{ ...taskPage('completed'), authorized_by: 'private-user' }], total: 1 })
  await flush()
  assert.doesNotMatch(ui.text(), /private-user|current-sha/)
})

test('empty reconciliation does not load a previous task', async t => {
  const latest = t.mock.fn(async () => { throw { $httpStatus: 404 } })
  const ui = mount(t, { getLatestGitTask: latest, reconcileGit: async () => ({ status: 'unchanged', preview_id: '' }) })
  await flush()
  const before = latest.mock.callCount()
  await ui.button('reconcile').onClick()
  await flush()
  assert.equal(latest.mock.callCount(), before)
})
