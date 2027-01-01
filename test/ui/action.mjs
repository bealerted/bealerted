// Shows the actions of ba-action in Firefox: make test-ui.
// With SHOTS=directory, it also writes images of the page.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-action-'))
const attack = '<img src=x onerror="document.title=1">'
const alert = (alertname, instance) => ({ labels: { alertname, instance }, annotations: {}, startsAt: '2026-12-26T00:00:00Z', fingerprint: alertname + instance, receivers: [{ name: 'ops' }], status: { state: 'active', silencedBy: [], inhibitedBy: [], mutedBy: [] } })
const series = value => JSON.stringify({ status: 'success', data: { resultType: 'vector', result: value ? [{ metric: { instance: 'queue-1' }, value: [1, value] }] : [] } })
const answers = {
  '/api/v2/status': '{"versionInfo":{"version":"0.35.1","revision":"abc"}}', '/api/v2/silences': '[]', '/api/v2/alerts': '{}',
  '/api/v2/alerts/groups': JSON.stringify([{ receiver: { name: 'ops' }, labels: {}, alerts: [alert('QueueStuck', 'node-1'), alert(attack, 'node-2'), alert('Worked', 'node-9')] }]),
  '/api/ba-incident/v1/maintenances': JSON.stringify({ maintenances: [{ id: 7, title: attack, matchers: [{ name: 'instance', value: 'node-9' }], startsAt: '2026-01-01T00:00:00Z', endsAt: '2999-01-01T00:00:00Z' }] }),
}
const queries = { 'queue_length > 9000': series('9500'), 'disk_free < 10': series(''), broken: '' }
const server = http.createServer(async (request, response) => {
  let body = ''
  for await (const part of request) body += part
  const at = request.url.split('?')[0]
  const answer = at === '/api/v1/query' ? queries[new URLSearchParams(body).get('query')] : answers[at]
  response.writeHead(answer ? 200 : at === '/api/v1/query' ? 503 : 404).end(answer)
})
await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
const at = `http://127.0.0.1:${server.address().port}`
const port = await freePort()
const program = path.join(directory, 'act.sh')
fs.writeFileSync(program, `#!/bin/sh\necho '${attack}'\nexit $1\n`, { mode: 0o755 })
const config = path.join(directory, 'ba-action.yml')
fs.writeFileSync(config, `servers: [{name: paris, url: "${at}"}]
datasources: [{name: main, type: prometheus, url: "${at}"}]
incidents: {url: "${at}"}
refresh_interval: 1s
limits: [{name: machines, runs: 1, per: 1h}]
actions:
  - {name: night, title: Only at night, when: [{matchers: [alertname=QueueStuck]}], hours: [{years: ["2000"]}], command: [${program}, "0"]}
  - {name: worked, title: Someone is there, when: [{matchers: [alertname=Worked]}], command: [${program}, "0"]}
  - {name: restart-worker, title: Restart the worker, when: [{matchers: [alertname=QueueStuck]}, {query: queue_length > 9000}], command: [${program}, "0"], wait: 1h}
  - {name: scale, title: ${JSON.stringify(attack)}, when: [{query: queue_length > 9000}], runs: 2, wait: 1s, command: [${program}, "3"]}
  - {name: reboot, title: Reboot, when: [{query: queue_length > 9000}], limits: [machines], command: [${program}, "0"], wait: 1h}
  - {name: reboot2, title: Reboot, when: [{query: queue_length > 9000}], limits: [machines], command: [${program}, "0"], wait: 1h}
  - {name: clean, title: Clean the disk, when: [{query: disk_free < 10}], request: {url: "http://hooks.example.com/secret"}}
  - {name: unsure, title: Unsure, when: [{matchers: [alertname=QueueStuck]}, {query: broken}], command: [${program}, "0"]}
  - {name: later, title: Later, when: [{matchers: ['alertname=~"<img.*"']}], for: 1h, command: [${program}, "0"]}
  - {name: trial, title: Move the traffic, when: [{query: queue_length > 9000}], command: [${program}, "0"], dry_run: true, wait: 1h}
  - {name: restart-db, title: Restart the database, when: [{matchers: [alertname=QueueStuck]}], command: [${program}, "0"], check: {after: 1s, otherwise: failover-db}}
  - {name: failover-db, title: Move the database, command: [${program}, "0"], check: {after: 1h, otherwise: call}}
  - {name: call, title: Stop the shop, command: [${program}, "0"]}
  - {name: machine, title: Restart the machine, when: [{matchers: [alertname=QueueStuck]}], steps: [{title: ${JSON.stringify(attack)}, command: [${program}, "0"]}, {title: Restart it, command: [${program}, "4"]}, {request: {url: "http://hooks.example.com/secret"}}]}
web: {listen: "127.0.0.1:${port}"}
`)
let log = '', page, failed = false
const run = file => {
  const child = spawn(path.join(programs, 'ba-action'), ['run', '--config', file], { stdio: ['ignore', 'ignore', 'pipe'] })
  child.stderr.on('data', data => { log += data })
  return child
}
const child = run(config)
// Another one, with accounts and an action that asks.
const hash = '$2a$04$IwwoRcRrdjLo4uzPm5QdUepZ/2lkeugRH2mmcbLCGVLUPWK..gMau' // Of the password: secret.
const other = await freePort()
fs.writeFileSync(path.join(directory, 'approval.yml'), `servers: [{name: paris, url: "${at}"}]
refresh_interval: 1s
storage_path: approval
accounts:
  users:
    - {name: alice, password_hash: "${hash}", role: editor}
    - {name: bob, password_hash: "${hash}"}
    - {name: carol, password_hash: "${hash}", role: editor}
actions:
  - {name: purge, title: Empty the cache, by_hand: true, runs: 2, wait: 1s, reset_after: 1h, command: [${program}, "0"]}
  - {name: failover, title: Move the database, approval: 2, when: [{matchers: [alertname=QueueStuck]}], command: [${program}, "0"], runs: 2, wait: 1s}
web: {listen: "127.0.0.1:${other}"}
`)
const asking = run(path.join(directory, 'approval.yml'))
const login = async name => {
  await until('the form', () => page.js(`!!document.querySelector('[aria-labelledby=login-title]')`))
  await page.js(`(() => {
    const form = document.querySelector('[aria-labelledby=login-title] form'), [user, password] = form.querySelectorAll('input')
    user.value = '${name}'; password.value = 'secret'; form.requestSubmit()
  })()`)
  await until('the actions', async () => (await rows()).length === 2)
}
const press = text => page.js(`[...document.querySelectorAll('button')].findLast(b => b.innerText === '${text}').click()`)
const step = async (name, run) => {
  await run()
  console.log('ok   ' + name)
}
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'action-' + name + '.png'))
const rows = () => page.js(`[...document.querySelectorAll('.what tbody tr')].map(r => r.querySelector('.name').innerText + ': ' + [...r.querySelectorAll('[data-label=State] .badge')].map(b => b.innerText).join(', '))`)
const until = async (what, check) => {
  for (let i = 0; i < 100; i++) {
    if (await check()) return
    await sleep(100)
  }
  throw new Error('timeout: ' + what + ': ' + await page.js('document.body.innerText'))
}
const again = () => page.js(`document.dispatchEvent(new Event('visibilitychange'))`)
const cell = (name, label) => page.js(`[...document.querySelectorAll('.what tbody tr')].find(r => r.querySelector('.name').innerText === ${JSON.stringify(name)}).querySelector('[data-label="${label}"]').innerText`)
try {
  for (let i = 0; i < 100 && !await fetch(`http://127.0.0.1:${port}/-/ready`).then(r => r.ok, () => false); i++) await sleep(50)
  page = await open({ width: 1200, height: 900 })
  await page.go(`http://127.0.0.1:${port}/`)
  await step('the actions that need someone are first', async () => {
    await until('the runs', async () => (again(), (await cell(attack, 'Runs').catch(() => '')).startsWith('2 of 2') && (await cell(attack, 'State')).includes('Needs someone') && (await cell('Move the database', 'State')).includes('Checking the effect') && (await cell('Restart the machine', 'State')).includes('Needs someone')))
    assert.deepEqual(await rows(), [
      attack + ': No run left', 'Restart the machine: No run left', 'Move the traffic: No run left, Trial', 'Reboot: No run left', 'Restart the database: No run left', 'Restart the worker: No run left', 'Move the database: Checking the effect', 'Later: Conditions met', 'Only at night: On hold', 'Reboot: On hold', 'Someone is there: On hold', 'Stop the shop: Standby', 'Unsure: Unknown', 'Clean the disk: Idle',
    ])
    assert.equal(await page.js('document.title'), '(2) ba-action')
    assert((await cell(attack, 'State')).includes('it ran 2 times, and the last run failed: exit status 3'))
    assert((await cell('Only at night', 'State')).includes('It is outside its hours'))
    assert((await cell('Someone is there', 'State')).includes('The maintenance #7 is in progress: ' + attack))
    // Either of them can be the first one.
    const reboots = await page.js(`[...document.querySelectorAll('.what tbody tr')].filter(r => r.querySelector('.name').innerText === 'Reboot').map(r => r.querySelector('[data-label=State]').innerText)`)
    assert.match(reboots[1], /The limit machines allows 1 run in 1h\s+Runs from /)
    await shot('page')
  })
  await step('the conditions, and what they found', async () => {
    const found = await cell('Restart the worker', 'Conditions')
    for (const text of ['alertname="QueueStuck"', 'QueueStuck (node-1)', 'queue_length > 9000', '9500 (queue-1)']) assert(found.includes(text), text)
    assert.match(await cell('Unsure', 'Conditions'), /Unknown\s+broken\s+.*503/)
    assert((await cell('Later', 'Conditions')).includes(attack + ' (node-2)'))
    assert.match(await cell('Later', 'State'), /Runs from /)
  })
  await step('the effect of an action, and the next one', async () => {
    const first = await cell('Restart the database', 'Runs')
    for (const text of ['Success', 'Not enough']) assert(first.includes(text), text)
    assert.match(await cell('Move the database', 'Runs'), /Effect not checked yet[^]*Restart the database was not enough/)
    assert.match(await cell('Move the database', 'State'), /Effect checked from /)
    assert((await cell('Stop the shop', 'State')).includes('It only runs if Move the database is not enough'))
    const name = await page.js(`[...document.querySelectorAll('.what td:first-child')].find(c => c.innerText.startsWith('Move the database')).innerText`)
    assert.match(name, /Runs if Restart the database is not enough\s+Then, if it is not enough: Stop the shop/)
  })
  await step('the steps of an action', async () => {
    const [plan, ran] = await page.js(`(() => {
      const row = [...document.querySelectorAll('.what tbody tr')].find(r => r.querySelector('.name').innerText === 'Restart the machine')
      return [...row.querySelectorAll('ol')].map(list => [...list.children].map(e => e.innerText.replace(/\\s*\\n\\s*/g, ' | ')))
    })()`)
    assert.deepEqual(plan, [attack + ' | act.sh', 'Restart it | act.sh', 'POST hooks.example.com'])
    assert.deepEqual(ran, [`Success ${attack} | exit code 0 | ${attack}`, `Failed Restart it | exit status 4 | ${attack}`, 'Not run POST hooks.example.com'])
    assert((await cell('Restart the machine', 'State')).includes('the last run failed: step 2 of 3 (Restart it): exit status 4'))
  })
  await step('the runs, with their output', async () => {
    assert.equal(await page.js(`document.querySelector('.what pre').innerText`), attack)
    assert((await cell('Move the traffic', 'Runs')).includes('it would run now'))
    await page.js(`document.querySelector('.what details').open = true`)
    queries['disk_free < 10'] = ''
    await until('the next answer', async () => (again(), (await rows()).includes('Clean the disk: Unknown')))
    assert(await page.js(`document.querySelector('.what details').open`), 'the older runs are closed')
    assert(!(await page.js('document.body.innerText')).includes('secret'))
  })
  await step('someone approves, or refuses', async () => {
    await page.go(`http://127.0.0.1:${other}/`)
    await login('bob')
    await until('the state', async () => (again(), (await rows()).includes('Move the database: Waits for an approval')))
    await until('the rights', async () => (await cell('Move the database', 'State')).includes('Your account can only read'))
    assert.equal(await page.js(`document.querySelectorAll('.answers button').length`), 0)
    await press('Log out')
    await login('alice')
    await until('the buttons', () => page.js(`document.querySelectorAll('.answers [aria-label$="Move the database"]').length === 2`))
    assert.equal(await page.js(`document.querySelector('.answers button').getAttribute('aria-label')`), 'Approve Move the database')
    await shot('approval')
    await press('Approve')
    assert.match(await page.js(`document.querySelector('dialog').innerText`), /Approve Move the database\?[^]*It runs act.sh once someone else agrees too\./)
    await press('Approve')
    await until('the first approval', () => page.js(`document.body.innerText.includes('Your approval of Move the database is given. 1 more is needed.')`))
    await until('its place', async () => /1 of 2 approvals[^]*alice[^]*You approved it/.test(await cell('Move the database', 'State')))
    assert.equal(await page.js(`document.querySelector('.answers button').getAttribute('aria-label')`), 'Refuse Move the database')
    await shot('approval-one-of-two')
    await press('Log out')
    await login('carol')
    await until('the buttons', () => page.js(`document.querySelectorAll('.answers [aria-label$="Move the database"]').length === 2`))
    await press('Approve')
    assert.match(await page.js(`document.querySelector('dialog').innerText`), /Run Move the database\?[^]*It runs act.sh now\./)
    await press('Run')
    await until('the run', async () => (again(), (await cell('Move the database', 'Runs')).includes('Approved by alice; carol')))
    // The run may be seen before the answer to the request.
    await until('the message', () => page.js(`document.body.innerText.includes('Move the database is approved.')`))
    await until('the next one', () => page.js(`document.querySelectorAll('.answers [aria-label$="Move the database"]').length === 2`))
    await press('Refuse')
    await press('Refuse')
    await until('the refusal', async () => (again(), (await cell('Move the database', 'Runs')).includes('By carol')))
    assert.deepEqual(await rows(), ['Move the database: No run left', 'Empty the cache: Idle'])
    // One that nobody needs a reason for.
    assert.match(await cell('Empty the cache', 'Conditions'), /Only by hand/)
    const start = `document.querySelector('[aria-label="Run Empty the cache now"]')`
    await shot('by-hand')
    await page.js(start + '.click()')
    assert.match(await page.js(`document.querySelector('dialog').innerText`), /Run Empty the cache\?[^]*It runs act.sh now\./)
    await press('Run')
    await until('the message', () => page.js(`document.body.innerText.includes('Empty the cache is started.')`))
    await until('the run', async () => (again(), (await cell('Empty the cache', 'Runs')).includes('Started by carol')))
    await until('the next one', async () => (again(), await page.js(`!!${start}`)))
    await page.js(start + '.click()')
    await press('Run')
    await until('no more', async () => (again(), (await cell('Empty the cache', 'State')).includes('Cannot be started by hand: it has no run left')))
    await page.js(`document.querySelector('[aria-label="Audit log"]').click()`)
    await until('the audit log', () => page.js(`document.querySelectorAll('dialog .item').length === 5`))
    assert.match(await page.js(`document.querySelector('dialog').innerText`), /Run started[^]*Empty the cache[^]*carol[^]*Run refused[^]*Move the database[^]*carol[^]*Run approved[^]*Approval given[^]*alice/)
    await shot('audit')
    await page.js(`document.querySelector('dialog [aria-label="Close"]').click()`)
    await page.go(`http://127.0.0.1:${port}/`)
    await until('the actions', async () => (await rows()).length === 14)
  })
  await step('answers slower than the refresh of the page', async () => {
    let delay = 6000, refused = 0 // The page asks again after 5 s.
    const slow = http.createServer(async (request, response) => {
      if (request.url.endsWith('/v1/session') && refused++ === 0) return response.writeHead(502).end()
      if (request.url.includes('/v1/actions')) await sleep(delay)
      http.get(`http://127.0.0.1:${port}${request.url}`, { headers: request.headers }, answer => {
        response.writeHead(answer.statusCode, answer.headers)
        answer.pipe(response)
      }).on('error', () => response.destroy())
    })
    await new Promise(resolve => slow.listen(0, '127.0.0.1', resolve))
    await page.go(`http://127.0.0.1:${slow.address().port}/ba-action/`)
    await until('the actions', async () => (await rows()).length === 14)
    await until('the session, after an error', () => page.js(`!!document.querySelector('[aria-label="Audit log"]')`))
    delay = 40000
    await sleep(17000)
    await until('the notice', () => page.js(`document.body.innerText.includes('ba-action does not answer.')`))
    assert.equal((await rows()).length, 14)
    await page.go(`http://127.0.0.1:${port}/`)
    slow.close()
    slow.closeAllConnections()
    await until('the actions', async () => (await rows()).length === 14)
  })
  await step('a server that no longer answers', async () => {
    delete answers['/api/v2/status']
    await until('the error', async () => (again(), await page.js(`document.body.innerText.includes('paris does not answer: ')`)))
    await until('the state', async () => (again(), (await rows()).includes('Restart the worker: Unknown')))
    await shot('failure')
  })
  await step('narrow screen and dark theme', async () => {
    await page.js(`localStorage.setItem('ba-ui.theme', 'dark')`)
    await page.size(360, 740)
    await page.go(`http://127.0.0.1:${port}/ba-action/`)
    await until('the actions', async () => (await rows()).length === 14)
    assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'the page is too wide')
    await shot('narrow')
  })
  await step('ba-action stops', async () => {
    child.kill()
    await until('the notice', async () => (again(), await page.js(`document.body.innerText.includes('ba-action does not answer.')`)))
    assert.equal((await rows()).length, 14)
  })
} catch (e) {
  failed = true
  console.log(e, log)
} finally {
  await page?.close()
  child.kill()
  asking.kill()
  server.close()
  fs.rmSync(directory, { recursive: true, force: true })
}
process.exit(failed ? 1 : 0)
