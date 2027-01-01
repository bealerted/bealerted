// Uses the form of a silence of ba-ui in Firefox, in a time zone whose clocks change: make test-ui.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, tools } from './browser.mjs'

process.env.TZ = 'Europe/Paris' // Also for the browser.
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-clocks-')), port = await freePort(), base = `http://127.0.0.1:${port}`
fs.writeFileSync(path.join(directory, 'bealerted.yml'), 'route: {receiver: ops}\nreceivers: [{name: ops}]\n')
const child = spawn(path.resolve(process.argv[2] ?? 'bin', 'bealerted'), ['run', '--config', 'bealerted.yml', '--listen', `127.0.0.1:${port}`], { cwd: directory, stdio: 'ignore' })
let page, failed = false
try {
  for (let i = 0; i < 100 && !await fetch(base + '/-/ready').then(r => r.ok, () => false); i++) await sleep(50)
  page = await open()
  const { click, fill, has } = tools(page)
  // The next year whose change is far enough, as a silence cannot end in the past.
  const year = new Date().getFullYear() + 1, last = new Date(Date.UTC(year, 9, 31)), day = 31 - last.getUTCDay()
  await page.go(base + '/ba-ui/#/silences/new?filter=%7Ba%3D%22b%22%7D&comment=x')
  await page.until(`!!document.querySelector('dialog')`)
  await fill('Start', `${year}-10-${day}T01:30`, 'dialog')
  await click('2h', 'dialog')
  await fill('Created by', 'alex', 'dialog')
  await click('Create', 'dialog')
  await has('The silence is created.')
  const [silence] = await (await fetch(base + '/api/v2/silences')).json()
  assert.equal(silence.startsAt, `${year}-10-${day - 1}T23:30:00Z`)
  assert.equal((new Date(silence.endsAt) - new Date(silence.startsAt)) / 60000, 120)
  assert.deepEqual(page.problems, [], 'errors in the console')
  console.log('ok   clocks')
} catch (e) {
  failed = true
  console.log(e)
} finally {
  await page?.close()
  child.kill()
  await sleep(300)
  fs.rmSync(directory, { recursive: true, force: true })
}
process.exit(failed ? 1 : 0)
