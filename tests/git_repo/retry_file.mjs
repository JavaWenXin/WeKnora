async function retryFile(page, { kb, task, path }) {
  const uuid = /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/
  if (!uuid.test(kb) || !uuid.test(task) || path !== 'docs/field-01.md') throw Error('Invalid fixture')
  const url = `http://127.0.0.1:15114/platform/knowledge-bases/${kb}`
  const valid = await page.evaluate(url => location.href === url && document.body.innerText.includes('G14 parserds'), url)
  if (!valid) throw Error('Open the isolated parser source history first')
  await page.click('css:section.history article:first-of-type button')
  await page.waitForFunction(id => [...document.querySelectorAll('[role=status] code')]
    .some(code => code.textContent === id), task, { timeout: 5000 })
  const selected = await page.evaluate(({ url, task, path }) => {
    if (location.href !== url || ![...document.querySelectorAll('[role=status] code')].some(c => c.textContent === task)) return false
    const rows = [...document.querySelectorAll('.changes .change')]
    const targets = rows.filter(row => row.querySelector('code')?.textContent === path)
    const buttons = document.querySelectorAll('.changes .recovery button')
    return rows.length === 2 && targets.length === 1 && buttons.length === 1 &&
      targets[0].contains(buttons[0]) && !buttons[0].disabled && buttons[0].innerText.trim() === '重试此文件'
  }, { url, task, path })
  if (!selected) throw Error('Expected one retryable file in the selected task')
  await page.click('css:.changes .recovery button')
}
