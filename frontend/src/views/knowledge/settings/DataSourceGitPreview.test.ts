import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import test from 'node:test'
import { runInNewContext } from 'node:vm'
import { compileScript, parse } from '@vue/compiler-sfc'
import ts from 'typescript'
import { createRenderer, h, nextTick, ref } from 'vue'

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


function mount(t: test.TestContext, api: Record<string, unknown>, settings?: { admin: boolean }) {
  const exports: any = {}
  const dependencies: Record<string, unknown> = {
    vue: createRequire(import.meta.url)('vue'),
    'vue-i18n': { useI18n: () => ({ t: (key: string) => key }) },
    '@/api/datasource': api,
    '@/stores/auth': { useAuthStore: () => ({ hasRole: () => settings?.admin }) },
    '@/utils/assistantDataChange': { useAssistantDataChange: () => {} },
    '@/utils/cronHumanize': { humanizeCron: () => '', relativeTime: () => '' },
    '@/composables/useConnectorLabel': { useConnectorLabel: () => ({ connectorLabel: String }) },
    'tdesign-vue-next': { MessagePlugin: { info: () => {} } },
  }
  runInNewContext(settings ? compile('DataSourceSettings.vue') : compiled, {
    exports, require: (key: string) => key.endsWith('.vue') ? key : dependencies[key],
    setTimeout, clearTimeout, Date, console,
  })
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
  return { source, control, edit, click, text: () => flatten(root).map(el => el.text).join(' ') }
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
  assert.deepEqual(calls, [['s', 'p', true]])
})

test('editing a rule discards consent and the previous confirmation response', async t => {
  const task = deferred<unknown>()
  const ui = mount(t, { previewGit: removal, confirmGit: () => task.promise })
  ui.edit('docs/**')
  await ui.click()
  await nextTick()
  ui.control('t-checkbox')['onUpdate:modelValue'](true)
  const pending = ui.click(1)
  ui.edit('tmp/**', 1)
  await nextTick()
  assert.doesNotMatch(ui.text(), /sha-p/)
  await ui.click()
  task.resolve({ id: 'task-old', preview_id: 'p', status: 'pending' })
  await pending
  await nextTick()
  assert.doesNotMatch(ui.text(), /task-old/)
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
    assert.deepEqual(calls, [['s', 'p', false]])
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
  assert.deepEqual(calls, [['s', 'p', true], ['s', 'p', true]])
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
  assert.deepEqual(calls, [['s', 'p', false], ['s', 'p', false]])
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
    assert.deepEqual(calls, [['s', 'p', false]])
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
