import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import test from 'node:test'
import { runInNewContext } from 'node:vm'
import ts from 'typescript'

test('Git preview uses the saved preview ID for pages and sends only the removal decision on confirmation', async () => {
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
  for (const choice of [false, true]) assert.equal((await api.confirmGit('s', 'p', choice)).id, 'result')
  const path = '/api/v1/datasource/s/git/previews'
  assert.deepEqual(JSON.parse(JSON.stringify(calls)), [
    ['POST', path, { include: ['**'], exclude: [] }],
    ['GET', `${path}/p?page=2`, null],
    ['POST', `${path}/p/confirm`, { confirm_removal: false }],
    ['POST', `${path}/p/confirm`, { confirm_removal: true }],
  ])
})
