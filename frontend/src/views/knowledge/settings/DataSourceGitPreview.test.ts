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


function mount(t: test.TestContext, api: Record<string, unknown>, settings?: { admin: boolean; userId?: string; tenantId?: string }) {
  const exports: any = {}
  const storage = new Map([
    ['weknora_token', 'active'], ['weknora_user', JSON.stringify({ id: settings?.userId ?? 'u' })],
    ['weknora_tenant', JSON.stringify({ id: settings?.tenantId ?? 1 })],
    ['weknora_memberships', JSON.stringify([{ tenant_id: settings?.tenantId ?? 1, role: 'admin' }])],
  ])
  const window = new EventTarget()
  function changeStorage(key: string | null, value: string | null, notify = true) {
    if (!key) storage.clear()
    else if (value === null) storage.delete(key)
    else storage.set(key, value)
    if (notify) window.dispatchEvent(Object.assign(new Event('storage'), { key, newValue: value }))
  }
  const dependencies: Record<string, unknown> = {
    vue: createRequire(import.meta.url)('vue'),
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    '@/api/datasource': { getLatestGitTask: async () => { throw { $httpStatus: 404 } }, ...api },
    '@/stores/auth': { useAuthStore: () => ({
      token: 'active',
      hasRole: () => settings?.admin ?? true,
      get currentUserId() { return settings?.userId ?? 'u' },
      get effectiveTenantId() { return settings?.tenantId ?? 1 },
    }) },
    '@/utils/assistantDataChange': { useAssistantDataChange: () => {} },
    '@/utils/cronHumanize': { humanizeCron: () => '', relativeTime: () => '' },
    '@/composables/useConnectorLabel': { useConnectorLabel: () => ({ connectorLabel: String }) },
    'tdesign-vue-next': { MessagePlugin: { info: () => {} } },
  }
  const globals = {
    atob, require: (key: string) => key.endsWith('.vue') ? key : dependencies[key],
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
  const app = renderer.createApp({ render: () => h(exports.default, settings ? { kbId: source.value } : { sourceId: source.value }) })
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
  return { changeStorage, source, control, edit, click, text: () => flatten(root).map(el => el.text).join(' ') }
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
  const ui = mount(t, { previewGit: removal, confirmGit: (...args: unknown[]) => { calls.push(args); return task.promise } })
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
  assert.equal(ui.control('t-button', 1), undefined)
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
      calls.push(args)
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
    assert.doesNotMatch(ui.text(), /datasource.syncNow/)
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

test('a lost confirmation response remains retryable after paging a consumed preview', async t => {
  const calls: unknown[][] = []
  const create = t.mock.fn(largePreview)
  const ui = mount(t, {
    previewGit: create,
    getGitPreview: () => ({
      ...largePreview(), page: 2, confirmable: false,
      changes: [{ path: 'last.md', kind: 'pending_disable', reason: 'outside_selection' }],
    }),
    confirmGit: (...args: unknown[]) => {
      calls.push(args)
      if (calls.length === 1) throw { message: 'network error' }
      return { id: 'original-task', preview_id: 'p', status: 'pending', confirm_removal: true }
    },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  ui.control('t-checkbox')['onUpdate:modelValue'](true)
  await ui.click(1)
  await nextTick()
  await ui.control('t-pagination').onCurrentChange(2)
  await nextTick()
  assert.match(ui.text(), /last\.md/)
  assert.equal(ui.control('t-button', 1).disabled, false)
  assert.match(ui.text(), /confirmationUnknown/)
  assert.doesNotMatch(ui.text(), /invalidPreview/)
  assert.equal(ui.control('t-button').disabled, true)
  await ui.click(1)
  await nextTick()
  assert.deepEqual(calls, [['s', 'p', true, true], ['s', 'p', true, true]])
  assert.equal(create.mock.callCount(), 1)
  assert.match(ui.text(), /original-task/)
  assert.doesNotMatch(ui.text(), /confirmationUnknown/)
  assert.equal(ui.control('t-button', 1), undefined)
})

test('an unknown confirmation can retrieve an existing task after local expiry', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: Date.now() })
  const calls: unknown[][] = []
  const ui = mount(t, {
    previewGit: () => preview('p'),
    confirmGit: (...args: unknown[]) => {
      calls.push(args)
      if (calls.length === 1) throw { $httpStatus: 504 }
      return { id: 'recovered-task', preview_id: 'p', status: 'pending' }
    },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  await ui.click(1)
  t.mock.timers.tick(900001)
  await nextTick()
  assert.match(ui.text(), /retryConfirmation/)
  assert.equal(ui.control('t-button', 1).disabled, false)
  await ui.click(1)
  await nextTick()
  assert.deepEqual(calls, [['s', 'p', false, true], ['s', 'p', false, true]])
  assert.match(ui.text(), /recovered-task/)
})

for (const change of ['rules', 'source']) {
  test(`changing ${change} clears a confirmation with unknown outcome`, async t => {
    const calls: unknown[][] = []
    const ui = mount(t, {
      previewGit: () => preview('p'),
      confirmGit: (...args: unknown[]) => { calls.push(args); throw { message: 'timeout' } },
    })
    ui.edit('**')
    await ui.click()
    await nextTick()
    await ui.click(1)
    await nextTick()
    assert.match(ui.text(), /confirmationUnknown/)
    if (change === 'rules') ui.edit('docs/**')
    else ui.source.value = 'other'
    await nextTick()
    assert.doesNotMatch(ui.text(), /confirmationUnknown|retryConfirmation|sha-p/)
    assert.equal(ui.control('t-button', 1), undefined)
    assert.deepEqual(calls, [['s', 'p', false, true]])
  })
}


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
      previews.push(args)
      return previews.length === 1 ? { ...preview('p'), changes: [
        { path: 'a.md', kind: 'conflict', reason: 'manual_name' },
        { path: 'b.md', kind: 'conflict', reason: 'manual_copy' },
      ] } : { ...preview('new'), changes: [{ path: 'a.md', kind: 'added', create_separate: true }] }
    },
    confirmGit: (...args: unknown[]) => { confirmations.push(args); return { id: 'old', preview_id: 'new', status: 'pending' } },
  })
  ui.edit('**')
  await ui.click()
  await nextTick()
  assert.match(ui.text(), /createSeparate/)
  assert.equal(ui.control('t-button', 3), undefined)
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
      'manual_copy', 'manual_name', 'existing_source', 'publication_in_progress', 'createSeparate', 'separateSelected',
      'knowledge_base_invalid', 'result_not_saved', 'pageCounts', 'source', 'reloadTask', 'previousFailedTask', 'latestTask', 'retryFile', 'retryUnknown', 'retrievalInterrupted', 'lastSuccess', 'documentId', 'taskCompleted']) assert.ok(labels[key], `${locale} ${key}`)
    assert.match(labels.confirmRemoval, /\{count\}/)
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
    if (lost) {
      assert.match(ui.text(), /retryConfirmation/)
      assert.match(ui.text(), /task-A/)
      await ui.click(1)
      await flush()
    }
    assert.equal(calls.length, lost ? 2 : 1)
    for (const args of calls) assert.deepEqual(args, ['s', 'B', true, true])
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
