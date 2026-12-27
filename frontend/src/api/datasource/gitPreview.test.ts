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
  assert.equal((await api.previewGit('s', ['**'], [])).id, 'result')
  assert.equal((await api.getGitPreview('s', 'p', 2)).id, 'result')
  for (const choice of [false, true]) assert.equal((await api.confirmGit('s', 'p', choice, true)).id, 'result')
  await api.previewGit('s', ['**'], [], ['a.md'])
  await api.getLatestGitTask('s/1', 1)
  await api.getGitTask('s', 'p/2', 3)
  const path = '/api/v1/datasource/s/git/previews'
  assert.deepEqual(JSON.parse(JSON.stringify(calls)), [
    ['POST', path, { include: ['**'], exclude: [] }],
    ['GET', `${path}/p?page=2`, null],
    ['POST', `${path}/p/confirm`, { confirm_publish: true, confirm_removal: false }],
    ['POST', `${path}/p/confirm`, { confirm_publish: true, confirm_removal: true }],
    ['POST', path, { include: ['**'], exclude: [], create_separate: ['a.md'] }],
    ['GET', '/api/v1/datasource/s%2F1/git/tasks/latest?page=1&page_size=50', null],
    ['GET', `${path}/p%2F2/task?page=3&page_size=50`, null],
  ])
})
