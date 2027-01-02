// Uses ba-incident in Firefox, on a real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the pages.
import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-incident-'))
const file = (name, content) => { fs.writeFileSync(path.join(directory, name), content); return path.join(directory, name) }
const children = {}
async function start(name, program, port, ...args) {
  const child = children[name] = spawn(path.join(programs, program), ['run', ...args], { cwd: directory, stdio: ['ignore', 'ignore', 'pipe'] })
  child.stderr.on('data', data => fs.appendFileSync(path.join(directory, 'log'), name + ' ' + data))
  for (let i = 0; i < 100; i++) {
    if (await fetch(`http://127.0.0.1:${port}/-/ready`).then(r => r.ok, () => false)) return
    await sleep(50)
  }
  throw new Error(name + ' does not start: ' + fs.readFileSync(path.join(directory, 'log')))
}

// A text that would run a script if the page took it as HTML.
const attack = '<img src=x onerror="document.title=1">'
const at = minutes => new Date(Date.now() + minutes * 60000).toISOString()
const alert = (labels, summary, minutes, ends = 60) => ({ labels, annotations: summary ? { summary } : {}, startsAt: at(-minutes), endsAt: at(ends) })
const [server, own, accounts] = [await freePort(), await freePort(), await freePort()]
const post = async alerts => {
  const answer = await fetch(`http://127.0.0.1:${server}/api/v2/alerts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(alerts) })
  assert(answer.ok, String(answer.status))
}
// The customers get the messages, and the partners refuse them until they are told otherwise.
const received = []
let refuse = true
const customers = http.createServer((request, response) => {
  let body = ''
  request.on('data', data => { body += data }).on('end', () => {
    if (request.url === '/partners' && refuse) return response.writeHead(403).end('not now')
    received.push(`${request.url} ${JSON.parse(body).title}`)
    response.end()
  })
})
await new Promise(resolve => customers.listen(0, '127.0.0.1', resolve))
const hook = name => `{name: ${name}, webhook_configs: [{url: "http://127.0.0.1:${customers.address().port}/${name}"}]}`
const routing = file('routing.yml', `route: {receiver: ops, group_wait: 1h}\nreceivers: [{name: ops}, ${hook('customers')}, ${hook('partners')}]\n`)
const config = (port, more = '') => `servers: [{name: paris, url: "http://127.0.0.1:${server}"}]
refresh_interval: 1s
database: {path: ${port}.db}
public_receivers: [{receiver: customers, name: Customers}, {receiver: partners, name: Partners}]
web: {listen: "127.0.0.1:${port}"}
${more}`
// The tools where the team follows its work: one project is private, and the other one is public.
let lost = true
const tracked = []
const tracker = http.createServer((request, response) => {
  let body = ''
  request.on('data', data => { body += data }).on('end', () => {
    const project = request.url.split('/').slice(2, 4).join('/')
    response.setHeader('Content-Type', 'application/json')
    if (request.method === 'GET') return response.end(JSON.stringify({ private: project !== 'example/website', html_url: 'https://github.example.com/' + project }))
    if (project === 'example/website' && lost) return response.writeHead(502).end()
    tracked.push({ project, ...JSON.parse(body) })
    response.end(JSON.stringify({ number: tracked.length, html_url: `https://github.example.com/${project}/issues/${tracked.length}` }))
  })
})
await new Promise(resolve => tracker.listen(0, '127.0.0.1', resolve))
const trackers = `issue_trackers: [${['example/backend', 'example/website'].map(project => `{type: github, url: "http://127.0.0.1:${tracker.address().port}", project: ${project}, bearer_token: x}`)}]`
const copies = path.join(directory, 'copies')
fs.mkdirSync(copies)
const hash = '$2a$04$IwwoRcRrdjLo4uzPm5QdUepZ/2lkeugRH2mmcbLCGVLUPWK..gMau' // Of the password: secret.

const disks = [1, 2, 3].map(i => alert({ alertname: 'DiskFull', level: 'critical', team: 'infra', host: `db-${i}` }, `The disk of db-${i} is full at ${95 + i}%`, 40 + i))
const others = [
  alert({ alertname: 'HighLatency', level: 'high', team: 'web', service: 'checkout' }, 'The checkout takes 2.4s', 35),
  alert({ alertname: 'BackupLate', level: 'low', team: 'infra' }, 'The last backup is 30h old', 1500),
  alert({ alertname: 'Strange', note: attack }, attack, 70),
]

let page, click, fill, has, hasNot
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'incident-' + name + '.png'))
const choose = text => page.js(`[...document.querySelectorAll('.alert-row')].find(e => e.innerText.includes(${JSON.stringify(text)})).querySelector('input').click()`)
const tick = (text, inside) => page.js(`[...document.querySelector(${JSON.stringify(inside)}).querySelectorAll('.receivers label')].find(e => e.innerText.includes(${JSON.stringify(text)})).querySelector('input').click()`)
const disabled = text => page.js(`[...document.querySelectorAll('button')].find(e => e.textContent.includes(${JSON.stringify(text)})).disabled`)
const narrow = async name => {
  for (const width of [320, 375]) {
    await page.size(width, 900)
    assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `${name} is too wide at ${width}`)
  }
  await shot(name + '-narrow')
  await page.size(1400, 900)
}

try {
  page = await open()
  ;({ click, fill, has, hasNot } = tools(page))
  const startServer = () => start('server', 'bealerted', server, '--alertmanager-config', routing, '--listen', `127.0.0.1:${server}`, '--storage-path', '')
  await startServer()
  await post([...disks, ...others])
  await start('own', 'ba-incident', own, '--config', file('own.yml', config(own, `backups: {directory: "${copies}"}\n${trackers}`)))

  const steps = {
    async 'alerts: choose some, and create an incident'() {
      await page.go(`http://127.0.0.1:${own}/`)
      await has('No open incident.')
      assert.equal(await page.js('location.pathname'), '/ba-incident/')
      await click('Alerts', '#nav')
      await has('The checkout takes 2.4s')
      assert.equal(await page.js('document.querySelectorAll(".alert-row").length'), 6)
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      assert.equal(await disabled('Create an incident'), true)
      await fill('Filter', 'alertname="DiskFull"')
      await hasNot('The checkout takes 2.4s')
      await page.js(`document.querySelector('.selection input').click()`)
      await has('3 alerts chosen')
      await fill('Filter', '')
      await has('The checkout takes 2.4s')
      await choose('db-3')
      await has('2 alerts chosen')
      await shot('alerts')
      await narrow('alerts')
      await click('Create an incident')
      await fill('Title', '  ', 'dialog')
      await fill('Your name', 'alex', 'dialog')
      await click('Create', 'dialog')
      await has('A title is required')
      await fill('Title', 'The disks of the databases are full ' + attack, 'dialog')
      await fill('First message (optional)', 'We are looking at it.\nSee https://example.com/runbook ' + attack, 'dialog')
      await fill('For', 'public', 'dialog')
      await page.until('document.querySelector("dialog")?.innerText.includes("Partners")')
      assert.equal(await page.js(`[...document.querySelectorAll('dialog .field')].find(e => e.innerText.startsWith('Title for the public')).querySelector('input').value`), '')
      await fill('Title for the public', 'Slow payments', 'dialog')
      await tick('Partners', 'dialog')
      await shot('create')
      await click('Create and send to 1 receiver', 'dialog')
      await has('Opened by alex')
      await has('2 alerts, 2 firing')
      assert.equal(await page.js('location.hash'), '#/incidents/1')
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      assert.equal(await page.js('document.querySelector(".entry a").href'), 'https://example.com/runbook')
      assert.equal(await page.js('document.querySelectorAll(".entry.public").length'), 1)
      await has('Sent to Customers')
      assert.deepEqual(received, ['/customers Investigating: Slow payments'])
    },
    async 'public messages: refused, sent again'() {
      assert.equal(await page.js('document.querySelector(".composer .public-fields").hidden'), true)
      await fill('For', 'public', '.composer')
      assert.equal(await page.js(`document.querySelector('.composer .public-fields input').value`), 'Slow payments')
      await fill('Message', 'It will be solved at 18:00.', '.composer')
      await shot('public')
      await click('Add and send to 2 receivers', '.composer')
      await has('Not sent to Partners')
      await has('webhook[0]: HTTP status 403')
      await page.until('document.querySelector(".composer .public-fields").hidden')
      await shot('refused')
      await narrow('refused')
      assert.equal(received.length, 2)
      refuse = false
      await click('Send again', '.entry')
      await page.until('document.querySelector("dialog")')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('dialog .receivers label')].map(e => e.innerText.trim())`), ['Partners'])
      await shot('again')
      await click('Send', 'dialog .form > .actions')
      await has('Sent to Partners')
      assert.equal(received.at(-1), '/partners Investigating: Slow payments')
      await hasNot('Send again')
      await click('Edit', '.entry')
      await has('ba-status shows the new text. Those who already received it keep the old one')
      await click('Cancel', 'dialog')
    },
    async 'log: messages, status, corrections'() {
      await fill('Message', 'An internal note', '.composer')
      await fill('Status', 'identified', '.composer')
      assert.equal(await page.js(`[...document.querySelectorAll('.composer .field')].find(e => e.innerText.startsWith('Your name')).querySelector('input').value`), 'alex')
      await click('Add', '.composer')
      await page.until('document.querySelector(".entry").innerText.includes("Identified")')
      assert.equal(await page.js('document.querySelector(".entry").classList.contains("public")'), false)
      assert.equal(await page.js('document.querySelector(".composer textarea").value'), '')
      await click('Add', '.composer')
      await has('Write a message, or choose another status')
      await click('Edit', '.entry')
      await fill('Message', 'An internal note, corrected', 'dialog')
      await click('Save', 'dialog')
      await has('An internal note, corrected')
      await has('edited')
      await click('Edit', '.incident-head')
      await fill('Title', 'The disks of the databases are full', 'dialog')
      await fill('Level', 'high', 'dialog')
      await click('Save', 'dialog')
      await has('Level: critical → high')
      await page.until('document.title === "#1 The disks of the databases are full - ba-incident"')
      await click('Edit', '.incident-head')
      await fill('Level', 'low', 'dialog')
      const change = level => fetch(`http://127.0.0.1:${own}/api/ba-incident/v1/incidents/1`, { method: 'PUT', body: JSON.stringify({ author: 'robin', title: 'The disks of the databases are full', level }) })
      assert.equal((await change('critical')).status, 200)
      await click('Save', 'dialog')
      await has('omeone changed this incident since you read it')
      await click('Cancel', 'dialog')
      assert.equal((await change('high')).status, 200)
    },
    async 'someone else writes: what is typed remains'() {
      await page.js(`(() => { const e = document.querySelector('.composer textarea'); e.focus(); e.value = 'Half of a'; e.setSelectionRange(4, 4); window.typed = e })()`)
      const answer = await fetch(`http://127.0.0.1:${own}/api/ba-incident/v1/incidents/1/messages`, { method: 'POST', body: JSON.stringify({ author: 'robin', text: 'The old logs are removed', status: 'monitoring' }) })
      assert.equal(answer.status, 200)
      await has('The old logs are removed')
      assert.deepEqual(await page.js('[document.activeElement === window.typed, window.typed.value, window.typed.selectionStart]'), [true, 'Half of a', 4])
      assert.equal(await page.js(`document.querySelectorAll('.composer select')[1].selectedOptions[0].textContent`), 'No change (Monitoring)')
      await click('Alerts', '#nav')
      await has('Choose the alerts of an incident')
      await click('Incidents', '#nav')
      await has('2 of 2 alerts firing')
      await click('The disks of the databases')
      await has('2 alerts, 2 firing')
      assert.equal(await page.js('document.querySelector(".composer textarea").value'), 'Half of a')
      await fill('Message', '', '.composer')
    },
    async 'alerts of an incident: add, remove, over'() {
      await click('Add alerts')
      await has('Choose the alerts of an incident')
      assert.equal(await page.js('document.querySelectorAll(".alert-row").length'), 4)
      await choose('db-3')
      await choose('checkout')
      await click('Add to #1')
      await page.until('document.querySelector("dialog")')
      await click('Add', 'dialog')
      await has('4 alerts, 4 firing')
      await has('DiskFull, HighLatency')
      await click('The checkout takes', '.side')
      await shot('incident')
      await click('Remove from the incident')
      await click('Remove', 'dialog')
      await has('3 alerts, 3 firing')
      await narrow('incident')
      await post(disks.map(a => ({ ...a, endsAt: at(-0.01) })))
      await has('All its alerts are over.')
      await has('3 alerts, 0 firing')
      await fill('Status', 'resolved', '.composer')
      await click('Add', '.composer')
      await page.until('document.querySelector(".incident-head").innerText.includes("Resolved")')
      await hasNot('Add alerts')
      await shot('resolved')
    },
    async 'review: written, changed by two people, exported'() {
      const api = (method, body) => fetch(`http://127.0.0.1:${own}/api/ba-incident/v1/incidents/1/review`, { method, body: body && JSON.stringify(body) }).then(r => r.json())
      const typed = name => page.js(`[...document.querySelectorAll('.review .field')].find(e => e.innerText.startsWith(${JSON.stringify(name)})).querySelector('textarea').value`)
      await click('Write the review')
      await has('Timeline')
      await has('Cause identified')
      await has('Alerts started: DiskFull')
      await has('robin')
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      await click('Save', '.review')
      await has('Write at least one text')
      await fill('Cause', 'The old logs were never removed ' + attack, '.review')
      await page.js(`[...document.querySelectorAll('.review textarea')].forEach(e => e.dispatchEvent(new Event('input', { bubbles: true })))`)
      await has('Not saved yet')
      await click('Save', '.review')
      await has('The review is saved.')
      await has('Last change by alex')
      await hasNot('Not saved yet')
      await shot('review')
      await narrow('review')
      // Someone else saves while this person types.
      await fill('What to do next', 'Mine', '.review')
      assert.equal((await api('PUT', { author: 'robin', version: 1, cause: 'Logs', next: 'Theirs' })).version, 2)
      await has('robin changed this review. What you typed is not saved.')
      assert.equal(await typed('What to do next'), 'Mine')
      await click('Save', '.review')
      await has('Robin changed this review since you read it')
      await shot('review-conflict')
      await narrow('review-conflict')
      await click('Keep mine', '.review')
      await click('Save', '.review')
      await hasNot('Not saved yet')
      assert.equal((await api('GET')).next, 'Mine')
      await fill('What to do next', 'Lost', '.review')
      await api('PUT', { author: 'robin', version: 3, cause: 'Logs', next: 'Remove the logs each day' })
      await has('robin changed this review.')
      await click('Use theirs', '.review')
      assert.equal(await typed('What to do next'), 'Remove the logs each day')
      // Without anything typed, the text of the others is there at once.
      await api('PUT', { author: 'robin', version: 4, cause: 'The logs', next: '' })
      await page.until(`document.querySelectorAll('.review textarea')[1].value === 'The logs'`)
      const file = await page.js(`fetch([...document.querySelectorAll('a')].find(a => a.innerText === 'Export to Markdown').href).then(r => r.text())`)
      assert.match(file, /^# Review of the incident #1: The disks of the databases are full\n[^]*## Cause\n\nThe logs\n[^]*## Timeline\n/)
      await click('#1 The disks')
      await has('alex wrote the review')
    },
    async 'tasks: added, late, done, in the list of all the incidents'() {
      const add = async (what, person, due) => {
        await click('Add', '.tasks')
        await fill('What to do', what, 'dialog')
        await fill('Person', person, 'dialog')
        await fill('By', due, 'dialog')
        if (person === 'robin') await shot('task-form')
        await click('Add', 'dialog')
        await page.until(`!document.querySelector('dialog')`)
        await page.until(`document.querySelector('.tasks').innerText.includes(${JSON.stringify(what)})`)
      }
      await add('Rotate the logs ' + attack, 'robin', '2026-01-31')
      await add('Alert at 80%', 'alex', '2199-01-31')
      await add('Buy bigger disks', 'sam', '2199-02-28')
      assert.match(await page.js(`document.querySelector('.tasks').innerText`), /Rotate the logs <img[^]*robin, by 31 Jan 2026[^]*Late[^]*Alert at 80%[^]*31 Jan 2199[^]*To do/)
      await shot('tasks-incident')
      await narrow('tasks-incident')
      await page.js(`document.querySelector('[aria-label="Done: Alert at 80%"]').click()`)
      await click('Done', 'dialog')
      await has('alex did')
      await page.go(`http://127.0.0.1:${own}/ba-incident/#/tasks`)
      await has('2 to do, 1 late')
      await page.until(`[...document.querySelectorAll('.toolbar option')].some(o => o.value === 'sam')`)
      await shot('tasks')
      await narrow('tasks')
      await page.js(`(e => { e.value = 'sam'; e.dispatchEvent(new Event('change', { bubbles: true })) })(document.querySelectorAll('.toolbar select')[1])`)
      await has('1 to do, 0 late')
      await page.js(`document.querySelector('[aria-label="Edit: Buy bigger disks"]').click()`)
      await page.js(`document.querySelector('dialog select').value = 'dropped'`)
      await click('Save', 'dialog')
      await has('Nothing matches.')
      await page.go(`http://127.0.0.1:${own}/ba-incident/#/tasks?state=closed`)
      await has('Buy bigger disks')
      await has('Alert at 80%')
      await page.go(`http://127.0.0.1:${own}/ba-incident/#/alerts?show=all`)
      await has('Late: Rotate the logs')
      await page.go(`http://127.0.0.1:${own}/ba-incident/#/incidents/1/review`)
      await has('Rotate the logs')
      await shot('tasks-review')
      await page.go(`http://127.0.0.1:${own}/ba-incident/#/incidents/1`)
      await has('alex wrote the review')
      await click('Review', '.incident-head')
      await has('Timeline')
      await click('#1 The disks')
      await has('Resolved ')
    },
    async 'issues: the text is read first, a lost answer, again'() {
      await page.go(`http://127.0.0.1:${own}/#/incidents/1`)
      const value = name => page.js(`[...document.querySelectorAll('dialog .field')].find(e => e.innerText.startsWith(${JSON.stringify(name)})).querySelector('input, textarea').value`)
      await click('Create an issue', 'main') // The bottom of the page has a link with this text.
      await page.until('document.querySelector("dialog")?.innerText.includes("Only the members of this project")')
      assert.equal(await value('Title'), 'The disks of the databases are full')
      assert.match(await value('Text'), /Alerts:\*\* `DiskFull`/)
      await shot('issue')
      await narrow('issue')
      // For everyone: nothing that only the team knows, unless someone typed it.
      await fill('Project', 'example/website', 'dialog')
      await page.until('document.querySelector("dialog")?.innerText.includes("Everyone can read this project")')
      assert.equal(await value('Title'), 'Slow payments')
      assert.match(await value('Text'), /^- Started: .*\n- Resolved: .*$/)
      assert.equal(await page.js('document.querySelector("dialog")?.innerText.includes("written for another")'), false)
      await fill('Project', 'example/backend', 'dialog')
      await page.until('document.querySelector("dialog")?.innerText.includes("Only the members of this project")')
      await fill('Title', 'Slow payments', 'dialog')
      await fill('Text', 'The payments were slow. ' + attack, 'dialog')
      await fill('Project', 'example/website', 'dialog')
      await page.until('document.querySelector("dialog")?.innerText.includes("The text was written for another project")')
      assert.equal(await value('Text'), 'The payments were slow. ' + attack)
      await shot('issue-public')
      await click('Create the issue', 'dialog')
      await has('Maybe not created')
      await has('HTTP status 502')
      assert.equal(tracked.length, 0)
      lost = false
      await click('Try again')
      await page.until('document.querySelector("dialog")?.innerText.includes("Nobody knows whether example/website")')
      await page.until('!document.querySelector("dialog button[type=submit]").disabled')
      assert.equal(await value('Text'), 'The payments were slow. ' + attack)
      await click('Create the issue', 'dialog')
      await has('example/website#1')
      await hasNot('Maybe not created')
      assert.deepEqual(tracked.map(one => one.body), ['The payments were slow. ' + attack])
      assert.equal(await page.js(`document.querySelector('.task a').href`), 'https://github.example.com/example/website/issues/1')
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      await shot('issues')
    },
    async 'similar incidents: suggested for the alerts and in the incident'() {
      const again = alert({ alertname: 'DiskFull', level: 'critical', team: 'infra', host: 'db-9' }, 'The disk of db-9 is full at 99%', 2)
      await post([{ ...disks[0], startsAt: at(-0.005), endsAt: at(60) }, again])
      await click('Alerts', '#nav')
      await has('The disk of db-9')
      await has('Like #1')
      assert.equal(await page.js(`[...document.querySelectorAll('.alert-row')].find(e => e.innerText.includes('The checkout')).innerText.includes('Like')`), false)
      await click('The disk of db-9')
      await has('DiskFull, also with level: critical, team: infra')
      await has('Last message: The old logs are removed')
      await shot('like')
      await narrow('like')
      await choose('db-1')
      await choose('db-9')
      await click('Create an incident')
      await page.until(`document.querySelector('dialog')?.innerText.includes('DiskFull, the same alert')`)
      await shot('create-similar')
      assert.equal(await page.js(`document.querySelector('dialog .similar a').target`), '_blank')
      await fill('Title', 'Full disks again', 'dialog')
      await click('Create', 'dialog')
      await has('Opened by alex')
      await page.until(`!document.querySelectorAll('.side')[1].hidden`)
      await has('DiskFull, the same alert')
      await shot('similar')
      await narrow('similar')
      await click('#1 The disks', '.similar')
      await page.until('location.hash === "#/incidents/1"')
      await has('#2 Full disks again')
      await click('Incidents', '#nav')
      await has('Full disks again')
      await fetch(`http://127.0.0.1:${own}/api/ba-incident/v1/incidents/2/messages`, { method: 'POST', body: JSON.stringify({ author: 'a', status: 'resolved' }) })
      await has('No open incident.')
    },
    async 'maintenances: planned, changed, muted again, ended'() {
      const silences = async () => (await (await fetch(`http://127.0.0.1:${server}/api/v2/silences`)).json()).filter(s => s.status.state !== 'expired')
      await click('Maintenances', '#nav')
      await has('No planned maintenance.')
      await click('Plan a maintenance')
      await page.until('document.querySelector("dialog")')
      await fill('Title', 'New version of the checkout ' + attack, 'dialog')
      await fill('Label', 'service', 'dialog')
      await fill('Value', 'check(', 'dialog')
      await fill('Operator', '=~', 'dialog')
      await fill('Description (optional)', 'Payments stop for 5 minutes.\nSee https://example.com/plan', 'dialog')
      assert.equal(await page.js(`document.querySelector('dialog').innerText.includes('Text for the customers')`), false)
      await fill('Title for the customers (optional)', 'Payments', 'dialog')
      await fill('Text for the customers (optional)', 'They stop for 5 minutes ' + attack, 'dialog')
      await fill('Your name', 'alex', 'dialog')
      await click('Create', 'dialog')
      await has('The label service has an invalid regular expression')
      await fill('Value', 'check.*', 'dialog')
      await click('Preview the alerts', 'dialog')
      await has('1 current alert matches')
      await shot('maintenance-new')
      await narrow('maintenance-new')
      await click('Create', 'dialog')
      await has('In progress')
      await page.until(`!document.querySelector('.maintenance').innerText.includes('Not muted yet')`)
      assert.equal((await silences()).length, 1)
      await click('New version of the checkout')
      await has('Payments stop for 5 minutes.')
      await has('They stop for 5 minutes')
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      await shot('maintenances')
      await narrow('maintenances')
      await click('Edit', '.maintenance')
      await page.until('document.querySelector("dialog")')
      await fill('Title', 'Checkout 2', 'dialog')
      await click('Save', 'dialog')
      await has('#1 Checkout 2')
      await page.until(`!document.querySelector('.maintenance').innerText.includes('Not muted yet')`)
      const { maintenances: [shown] } = await (await fetch(`http://127.0.0.1:${own}/api/ba-incident/v1/public`)).json()
      assert.deepEqual([shown.title, shown.text], ['Payments', 'They stop for 5 minutes ' + attack])
      const [one, ...others] = await silences()
      assert.equal(others.length, 0)
      assert(one.comment.startsWith('Checkout 2 [maintenance #1, '), one.comment)
      await fetch(`http://127.0.0.1:${server}/api/v2/silence/${one.id}`, { method: 'DELETE' })
      await has('No longer muted on paris')
      await shot('maintenance-ended')
      await click('Mute again', '.maintenance')
      await page.until('document.querySelector("dialog")')
      await click('Mute again', 'dialog')
      await hasNot('No longer muted on paris')
      await page.until(`!document.querySelector('.maintenance').innerText.includes('muted')`)
      assert.equal((await silences()).length, 1)
      await click('End now', '.maintenance')
      await page.until('document.querySelector("dialog")')
      await click('End now', 'dialog')
      await has('No planned maintenance.')
      await fill('State', 'past')
      await has('#1 Checkout 2')
      await page.until(`!document.querySelector('.maintenance').innerText.includes('Still muted')`)
      assert.equal((await silences()).length, 0)
      await fill('State', '')
    },
    async 'backups: done, failing, done again'() {
      await click('Backups', '#nav')
      await has('Next backup:')
      await has('Ok')
      const again = async () => {
        await click('Back up now', '.toolbar')
        await page.until('document.querySelector("dialog")')
        await click('Back up now', 'dialog')
        await page.until('!document.querySelector("dialog")')
      }
      await again()
      await has('2 backups')
      await page.js('document.querySelector("summary").click()')
      await page.until('document.querySelector("details").open')
      await has(fs.readdirSync(copies)[0])
      await shot('backups')
      await narrow('backups')
      fs.renameSync(copies, copies + '-gone')
      await again()
      await has('The backups fail. directory: no such file or directory')
      await has('Failing')
      assert.equal(await page.js('document.querySelector("details").open'), true)
      await shot('backups-failing')
      await click('Alerts', '#nav')
      await has('The backups fail.')
      fs.renameSync(copies + '-gone', copies)
      await click('Backups', '#nav')
      await has('Failing')
      await again()
      await hasNot('The backups fail.')
      await has('Ok')
    },
    async 'incidents: open, resolved, search, pages'() {
      await click('Incidents', '#nav')
      await has('No open incident.')
      await fill('State', 'resolved')
      await has('3 alerts, all over')
      await fill('Search', 'nothing')
      await has('No incident matches.')
      await fill('Search', '#1')
      await has('The disks of the databases')
      for (let i = 1; i <= 55; i++) {
        await fetch(`http://127.0.0.1:${own}/api/ba-incident/v1/incidents`, { method: 'POST', body: JSON.stringify({ author: 'a', title: 'Many ' + i, level: ['critical', 'medium', 'low', ''][i % 4] }) })
      }
      await click('Alerts', '#nav')
      await has('Choose the alerts')
      await click('Incidents', '#nav')
      await has('Many 55')
      assert.equal(await page.js('document.querySelectorAll(".rows li").length'), 50)
      await shot('incidents')
      await narrow('incidents')
      await click('Older')
      await has('Many 1\n')
      await hasNot('Many 55')
      await click('First page')
      await has('Many 55')
    },
    async 'statistics: a year, and other dates'() {
      // A year of incidents in the database, in a program of its own.
      const port = await freePort(), database = `${port}.db`
      const settings = file('statistics.yml', config(port))
      await start('statistics', 'ba-incident', port, '--config', settings)
      await page.go(`http://127.0.0.1:${port}/#/statistics`)
      await has('No incident was opened during this period.')
      await hasNot('before')
      const api = `http://127.0.0.1:${port}/api/ba-incident/v1/`
      const { alerts } = await (await fetch(api + 'alerts')).json()
      const key = name => alerts.find(a => a.labels.alertname === name).id
      const add = async (path, change) => (await (await fetch(api + path, { method: 'POST', body: JSON.stringify({ author: 'a', ...change }) })).json()).id
      const total = 60
      for (let i = 0; i < total; i++) {
        const id = await add('incidents', { title: i === 30 ? attack : `Problem ${i}`, level: ['critical', 'high', 'low', ''][i % 4], alerts: [...i % 2 ? [key('DiskFull')] : [], ...i % 3 ? [] : [key('Strange')], ...i % 5 ? [] : [key('HighLatency')]] })
        if (i % 3) await add(`incidents/${id}/messages`, { status: 'identified' })
        if (i < total - 2) await add(`incidents/${id}/messages`, { status: 'resolved' })
        else if (i === total - 2) await fetch(`${api}incidents/${id}/alerts/${(await (await fetch(`${api}incidents/${id}`)).json()).alerts?.[0]?.id}`, { method: 'DELETE', body: JSON.stringify({ author: 'a' }) })
      }
      const closed = new Promise(resolve => children.statistics.on('exit', resolve))
      children.statistics.kill()
      await closed
      let changes = ''
      for (let i = 0; i < total; i++) { // More and more of them.
        let opened = Date.now() - Math.round(400 * 86400000 * (1 - Math.sqrt((i + 1) / total))) - 60000
        if (i === total - 1) opened = Math.max(opened, new Date().setHours(0, 0, 0, 0)) // One is of today, even just after midnight.
        const lasted = 600000 * (1 + i * 7 % 50)
        changes += `UPDATE incidents SET created_at = ${opened}, resolved_at = CASE WHEN resolved_at = 0 THEN 0 ELSE ${opened + lasted} END WHERE id = ${i + 1};
          UPDATE entries SET at = ${opened + Math.round(lasted / 3)} WHERE incident_id = ${i + 1} AND status = 'identified';`
      }
      // Node.js can open this database only since its version 22.
      execFileSync('python3', ['-c', 'import sqlite3, sys; sqlite3.connect(sys.argv[1]).executescript(sys.stdin.read())', path.join(directory, database)], { input: changes })
      await start('statistics', 'ba-incident', port, '--config', settings)
      await page.go(`http://127.0.0.1:${port}/#/statistics?period=365`)
      await has('Incidents by month')
      await has('Median of')
      await has('DiskFull')
      await hasNot('the 365 days before') // Its first incident is more recent than their start.
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      assert.equal(await page.js(`document.querySelector('.recurring li').innerText.startsWith('DiskFull')`), true)
      await shot('statistics-year')
      await narrow('statistics')
      await fill('Period', '90')
      await has('Incidents by week')
      await has('in the 90 days before')
      assert.match(await page.js('location.hash'), /period=90$/)
      await page.js(`document.querySelector('.column[tabindex="0"]').focus()`)
      await page.js(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true, cancelable: true }))`)
      assert.match(await page.js(`document.activeElement.getAttribute('aria-label')`), /^Week from Mon.*: \d+ incidents?$/)
      await shot('statistics')
      await page.js(`document.documentElement.dataset.theme = 'dark'`)
      await shot('statistics-dark')
      await page.js(`document.documentElement.dataset.theme = 'light'`)
      await fill('Period', 'dates')
      await has('Incidents by week')
      const month = await page.js(`document.querySelector('input[name=to]').value`)
      await page.js(`(() => { const input = document.querySelector('input[name=from]'); input.value = ${JSON.stringify(month)}; input.dispatchEvent(new Event('change')) })()`)
      await has('Incidents by day')
      await has('in the day before')
      assert(await page.js('location.hash.includes("from=' + month + '&to=' + month + '")'))
      await page.js(`document.querySelector('.recurring a, .longest a')?.click()`)
      children.statistics.kill()
    },
    async 'accounts: a viewer changes nothing'() {
      await start('accounts', 'ba-incident', accounts, '--config', file('accounts.yml', config(accounts, `accounts: {users: [{name: alice, password_hash: "${hash}", role: editor}, {name: bob, password_hash: "${hash}"}]}\n`)))
      const logIn = async name => {
        await has('Password')
        await fill('Name', name, 'dialog')
        await fill('Password', 'secret', 'dialog')
        await click('Log in', 'dialog')
        await has('Log out')
      }
      await page.go(`http://127.0.0.1:${accounts}/`)
      await logIn('alice')
      await click('New incident')
      await fill('Title', 'By alice', 'dialog')
      assert.equal(await page.js(`document.querySelector('dialog').innerText.includes('Your name')`), false)
      await click('Create', 'dialog')
      await has('Opened by alice')
      await click('Log out', '#controls')
      await logIn('bob')
      await has('Opened by alice')
      await hasNot('Add to the log')
      await page.go(`http://127.0.0.1:${accounts}/ba-incident/#/incidents/1/review`)
      await has('It can be written once the incident is resolved.')
      assert.equal(await page.js('document.querySelectorAll("main textarea").length'), 0)
      await click('#1 By alice')
      await hasNot('Add alerts')
      await click('Maintenances', '#nav')
      await has('No planned maintenance.')
      await hasNot('Plan a maintenance')
      assert.equal(await page.js(`document.querySelector('#nav').innerText.includes('Backups')`), false)
      await click('Alerts', '#nav')
      await has('The checkout takes')
      assert.equal(await page.js('document.querySelectorAll("main input[type=checkbox]").length'), 0)
      await click('Incidents', '#nav')
      await has('By alice')
      await hasNot('New incident')
      children.accounts.kill()
    },
    async 'actions: approve and refuse, in the log'() {
      const [port, acting] = [await freePort(), await freePort()]
      const ran = path.join(directory, 'ran')
      fs.chmodSync(file('act.sh', `#!/bin/sh\necho run >> ${ran}\n`), 0o755)
      const one = (name, title, alertname, approval = true) => `  - {name: ${name}, title: ${JSON.stringify(title)}, approval: ${approval}, wait: 1h, when: [{matchers: [alertname=${alertname}]}], command: [${path.join(directory, 'act.sh')}]}\n`
      await start('action', 'ba-action', acting, '--config', file('ba-action.yml', `servers: [{name: paris, url: "http://127.0.0.1:${server}"}]
refresh_interval: 1s
alerts: {level: none}
accounts: {users: [{name: tickets, password_hash: "${hash}", role: editor}]}
on_behalf_of: [tickets]
actions:
${one('scale', 'Add a server', 'HighLatency', 2)}${one('strange', attack, 'Strange')}${one('backup', 'Run the backup', 'BackupLate')}web: {listen: "127.0.0.1:${acting}"}
`))
      await start('approvals', 'ba-incident', port, '--config', file('approvals.yml', config(port, `accounts: {users: [{name: alice, password_hash: "${hash}", role: editor}, {name: bob, password_hash: "${hash}"}, {name: carol, password_hash: "${hash}", role: editor}]}
actions: [{name: main, url: "http://127.0.0.1:${acting}", basic_auth: {username: tickets, password: secret}}]\n`)))
      const ask = (path, body) => fetch(`http://127.0.0.1:${port}/api/ba-incident/v1/${path}`, { method: body ? 'POST' : 'GET', body: body && JSON.stringify(body), headers: { Authorization: 'Basic ' + btoa('alice:secret') } }).then(r => r.json())
      const alerts = (await ask('alerts')).alerts.filter(a => ['HighLatency', 'Strange'].includes(a.labels.alertname)).map(a => a.id)
      assert.equal((await ask('incidents', { title: 'A slow shop', alerts })).id, 1)
      const logIn = async name => {
        await has('Password')
        await fill('Name', name, 'dialog')
        await fill('Password', 'secret', 'dialog')
        await click('Log in', 'dialog')
        await has('Log out')
      }
      const cards = n => page.until(`document.querySelectorAll('.approval').length === ${n}`)
      const press = name => page.js(`document.querySelector(${JSON.stringify(`[aria-label="${name}"]`)}).click()`)
      await page.go(`http://127.0.0.1:${port}/#/incidents/1`)
      await logIn('bob')
      await cards(2) // Not the one of BackupLate, which is not in this incident.
      await has(attack)
      await has('HighLatency, the same alert')
      assert.equal(await page.js(`document.querySelectorAll('.approval button').length`), 0)
      await click('Log out', '#controls')
      await logIn('alice')
      await page.until(`document.querySelectorAll('.approval .actions button').length === 4`)
      await fill('Message', 'Typed before')
      await shot('actions')
      await narrow('actions')
      await press('Approve Add a server')
      await click('Approve', 'dialog')
      await has('Your approval of Add a server is given.')
      await has('1 of 2 approvals')
      await has('You approved it')
      await has('Add a server (approval 1 of 2)')
      assert.equal(await page.js(`document.querySelector('.composer textarea').value`), 'Typed before')
      assert.equal(fs.existsSync(ran), false)
      await shot('actions-one-of-two')
      await click('Log out', '#controls')
      await logIn('carol')
      await page.until(`document.querySelector('.composer textarea')`)
      await fill('Message', 'Typed before')
      await press('Approve Add a server')
      await click('Run', 'dialog')
      await has('Add a server (approval 2 of 2)')
      await cards(1)
      await has('carol approved an action')
      assert.equal(await page.js(`document.querySelector('.composer textarea').value`), 'Typed before')
      await press('Refuse ' + attack.replaceAll('"', '\\"'))
      await click('Refuse', 'dialog')
      await cards(0)
      await has('carol refused an action')
      for (let i = 0; i < 100 && !fs.existsSync(ran); i++) await sleep(50)
      assert.equal(fs.readFileSync(ran, 'utf8'), 'run\n')
      await shot('actions-log')
      await page.js(`document.querySelector('[aria-label="Audit log"]').click()`)
      await page.until(`document.querySelector('dialog .item')`)
      assert.match(await page.js(`document.querySelector('dialog').innerText`), /Run refused[^]*carol[^]*Run approved[^]*carol[^]*Approval given[^]*alice/)
      await page.js(`document.querySelector('dialog .fold').click()`)
      await page.until(`document.querySelector('dialog .details')?.innerText.includes('ba-action')`)
      await shot('audit')
      await page.js(`document.querySelector('dialog [aria-label="Close"]').click()`)
      children.action.kill()
      await has('The ba-action main does not answer.')
      await has('A slow shop')
      children.approvals.kill()
    },
    async 'outages: of bealerted, then of ba-incident'() {
      page.problems.splice(0, page.problems.length, ...page.problems.filter(p => !/401|NetworkError|can.t establish/.test(p))) // The browser reports each answer 401.
      await page.go(`http://127.0.0.1:${own}/#/alerts`)
      await has('The checkout takes')
      children.server.kill()
      await has('paris does not answer since')
      await has('outdated')
      await page.js(`document.documentElement.dataset.theme = 'dark'`)
      await shot('dark')
      children.own.kill()
      await has('ba-incident does not answer. This page is not up to date since')
      await has('The checkout takes')
      page.problems.splice(0, page.problems.length, ...page.problems.filter(p => !/NetworkError|can.t establish/.test(p)))
    },
  }
  for (const [name, step] of Object.entries(steps)) {
    try {
      await step()
    } catch (error) {
      error.message = `${name}: ${error.message}`
      throw error
    }
    console.log('ok  ', name)
  }
  assert.deepEqual(page.problems, [], 'errors in the console')
} finally {
  Object.values(children).forEach(child => child.kill())
  await page?.close()
  customers.close()
  tracker.close()
  fs.rmSync(directory, { recursive: true, force: true })
}
