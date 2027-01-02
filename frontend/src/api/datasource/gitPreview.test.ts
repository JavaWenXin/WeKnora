import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { runInNewContext } from 'node:vm'
import ts from 'typescript'

test('Git preview keeps separate creation, publication consent and task pages scoped to source and preview', async () => {
  const compiled = ts.transpileModule(readFileSync(new URL('./index.ts', import.meta.url), 'utf8'), {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
  }).outputText
  const api: Record<string, any> = {}
  const calls: unknown[] = []
  const request = (method: string) => (url: string, body: unknown) => {
    calls.push([method, url, body])
    return Promise.resolve({ id: 'result' })
  }
  runInNewContext(compiled, { exports: api, require: () => ({ get: request('GET'), post: request('POST') }) })
  assert.equal((await api.previewGit('s', ['**'], [], undefined, () => true)).id, 'result')
  assert.equal((await api.getGitPreview('s', 'p', 2)).id, 'result')
  for (const choice of [false, true]) assert.equal((await api.confirmGit('s', 'p', choice, true, () => true)).id, 'result')
  await api.previewGit('s', ['**'], [], ['a.md'], () => true)
  await api.getLatestGitTask('s/1', 1)
  await api.getGitTask('s', 'p/2', 3)
  await api.retryGitTask('s/1', 'p/2', 57, 8, () => true)
  await api.disableGit('s/1', 'p/2', ['a b.md'], () => true)
  const path = '/api/v1/datasource/s/git/previews'
  assert.deepEqual(JSON.parse(JSON.stringify(calls)), [
    ['POST', path, { include: ['**'], exclude: [] }],
    ['GET', `${path}/p?page=2`, null],
    ['POST', `${path}/p/confirm`, { confirm_publish: true, confirm_removal: false }],
    ['POST', `${path}/p/confirm`, { confirm_publish: true, confirm_removal: true }],
    ['POST', path, { include: ['**'], exclude: [], create_separate: ['a.md'] }],
    ['GET', '/api/v1/datasource/s%2F1/git/tasks/latest?page=1&page_size=50', null],
    ['GET', `${path}/p%2F2/task?page=3&page_size=50`, null],
    ['POST', '/api/v1/datasource/s%2F1/git/previews/p%2F2/task/retry', { ordinal: 57, generation: 8 }],
    ['POST', '/api/v1/datasource/s%2F1/git/previews/p%2F2/disable', { paths: ['a b.md'] }],
  ])
})


for (const action of ['retry', 'disable', 'confirm', 'preview', 'sync', 'reconcile', 'branch', 'configure']) {
  test(`Git ${action} rejects stale requests before token refresh and before replay`, async () => {
    const compile = (file: string) => ts.transpileModule(readFileSync(new URL(file, import.meta.url), 'utf8'), {
      compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
    }).outputText
    let send: any, reject: any, config: any
    let active = true, refreshed = 0, replayed = 0
    const instance = Object.assign(() => { replayed++ }, {
      interceptors: { request: { use(fn: any) { send = fn } }, response: { use(_: any, fn: any) { reject = fn } } },
      put(url: string, _: unknown, options: object) { config = { url, headers: {}, ...options } },
      post(url: string, _: unknown, options: object) { config = { url, headers: {}, ...options } },
    })
    const requests = {}, api: Record<string, any> = {}
    const mocks: Record<string, any> = {
      axios: { create: () => instance }, './api-base': { getApiBaseUrl: () => '' },
      './authRefresh': { isEmbedPage: () => false, refreshAccessTokenShared: async () => { refreshed++; active = false; return 'new' } },
      './index': { generateRandomString: () => 'id' }, '@/i18n': { global: { t: String } },
    }
    runInNewContext(compile('../../utils/request.ts'), { exports: requests, require: (key: string) => mocks[key], Blob,
      localStorage: { getItem: () => null } })
    runInNewContext(compile('./index.ts'), { exports: api, require: () => requests })
    const current = () => active
    if (action === 'reconcile') api.reconcileGit('s', current)
    if (action === 'sync') api.syncGitNow('s', current)
    if (action === 'branch') api.previewGitSettings('s', {}, current)
    if (action === 'configure') api.configureGitSync('s', {}, current)
    if (action === 'retry') api.retryGitTask('s', 'p', 0, 4, current)
    if (action === 'disable') api.disableGit('s', 'p', ['old.md'], current)
    if (action === 'confirm') api.confirmGit('s', 'p', false, true, current)
    if (action === 'preview') api.previewGit('s', ['**'], [], undefined, current)
    const unauthorized = () => reject({ config, response: { status: 401, data: {} } })
    active = false
    await assert.rejects(unauthorized)
    assert.equal(refreshed, 0)
    await assert.rejects(async () => send(config))
    active = true
    await assert.rejects(unauthorized)
    assert.equal(refreshed, 1)
    assert.equal(replayed, 0)
  })
}
