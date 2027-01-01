// Uses ba-dashboard in Firefox, on real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the pages.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import crypto from 'node:crypto'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, stop, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-dashboard-'))
const file = (name, content) => { fs.writeFileSync(path.join(directory, name), content); return path.join(directory, name) }
const children = {}
async function start(name, program, port, ...args) {
  const child = children[name] = spawn(path.join(programs, program), ['run', ...args], { cwd: directory, stdio: ['ignore', 'ignore', 'pipe'] })
  // With port zero, use the address the child actually bound. A log line can span chunks.
  let startup = ''
  child.stderr.on('data', data => {
    fs.appendFileSync(path.join(directory, 'log'), name + ' ' + data)
    if (!port) {
      startup += data
      const found = startup.match(/msg=listening address=127\.0\.0\.1:(\d+)\s/)
      if (found) port = Number(found[1])
    }
  })
  for (let i = 0; i < 100; i++) {
    if (port && await fetch(`http://127.0.0.1:${port}/-/ready`).then(r => r.ok, () => false)) return port
    await sleep(50)
  }
  throw new Error(name + ' does not start: ' + fs.readFileSync(path.join(directory, 'log')))
}
const post = (port, path, body) => fetch(`http://127.0.0.1:${port}/api/v2/${path}`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
  .then(r => { assert(r.ok, path + ': ' + r.status); return r })

// A text that would run a script if the page took it as HTML.
const attack = '<img src=x onerror="document.title=1">'
const ago = minutes => new Date(Date.now() - minutes * 60000).toISOString()
const later = new Date(Date.now() + 3600000).toISOString()
const alert = (labels, summary, minutes, more = {}) => ({ labels, annotations: summary ? { summary } : {}, startsAt: ago(minutes), endsAt: later, ...more })

let paris, lyon, board
const routing = file('routing.yml', `route:
  receiver: ops
  group_by: [alertname]
  group_wait: 1h
  routes: [{matchers: [team="night"], receiver: office, active_time_intervals: [never]}]
time_intervals: [{name: never, time_intervals: [{years: ["2000"]}]}]
inhibit_rules: [{source_matchers: [alertname="HostDown"], target_matchers: [alertname="HostUnreachable"], equal: [host]}]
receivers: [{name: ops}, {name: office}]
`)
const servers = (port, external = '') => `servers:
  - {name: paris, url: "http://127.0.0.1:${paris}"${external}}
  - {name: lyon, url: "http://127.0.0.1:${lyon}"}
refresh_interval: 1s
web: {listen: "127.0.0.1:${port}"}
`
// Of the password: secret.
const hash = '$2a$04$IwwoRcRrdjLo4uzPm5QdUepZ/2lkeugRH2mmcbLCGVLUPWK..gMau'

const disks = Array.from({ length: 8 }, (_, i) => alert({ alertname: 'DiskFull', level: 'critical', team: 'infra', datacenter: 'paris', host: `db-${i + 1}` }, `The disk of db-${i + 1} is full at ${90 + i}%`, 200 + i))
const inParis = [
  ...disks,
  alert({ alertname: 'HighLatency', severity: 'warning', team: 'web', service: 'checkout' }, 'The checkout takes 2.4s', 12, { generatorURL: 'https://example.com/source', annotations: { summary: 'The checkout takes 2.4s', runbook: 'https://example.com/runbook', bad: 'javascript:alert(1)' } }),
  alert({ alertname: 'QueueStuck', level: 'high', team: 'web', queue: 'orders' }, '1,204 orders wait', 31),
  alert({ alertname: 'HostDown', level: 'critical', team: 'infra', host: 'web-3' }, 'web-3 no longer answers', 4),
  alert({ alertname: 'HostUnreachable', level: 'medium', team: 'infra', host: 'web-3' }, 'web-3 cannot be reached', 4),
  alert({ alertname: 'BackupLate', level: 'low', team: 'infra', job: 'nightly' }, 'The last backup is 30h old', 1500),
  alert({ alertname: 'Report', level: 'low', team: 'night' }, '', 50),
  alert({ alertname: 'Strange', note: attack }, attack, 70),
]
const inLyon = [
  inParis.find(a => a.labels.alertname === 'QueueStuck'),
  alert({ alertname: 'CertificateExpires', level: 'medium', team: 'web', domain: 'shop.example.com' }, 'The certificate of shop.example.com expires in 6 days', 700),
]

let page, click, fill, has, hasNot
const titles = () => page.js(`[...document.querySelectorAll('.board-card h2')].map(e => e.innerText)`)
const figures = () => page.js(`[...document.querySelectorAll('.board .figure')].map(e => e.innerText.replace('\\n', ' '))`)
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'dashboard-' + name + '.png'))
// behindProxy opens a port through a proxy that adds a path.
async function behindProxy(port, use) {
  const proxy = http.createServer((request, response) => {
    if (!request.url.startsWith('/board/')) return response.writeHead(404).end()
    const target = http.request(`http://127.0.0.1:${port}` + request.url.slice('/board'.length), { method: request.method, headers: request.headers }, answer => {
      response.writeHead(answer.statusCode, answer.headers)
      answer.pipe(response)
    })
    request.pipe(target)
  })
  await new Promise(resolve => proxy.listen(0, '127.0.0.1', resolve))
  try {
    await use(`http://127.0.0.1:${proxy.address().port}/board/`)
  } finally {
    proxy.close()
    proxy.closeAllConnections()
  }
}
let visits = 0
const visit = hash => page.go(`http://127.0.0.1:${board}/ba-dashboard/?${++visits}#/${hash}`)

try {
  page = await open()
  ;({ click, fill, has, hasNot } = tools(page))
  ;[paris, lyon] = await Promise.all([
    start('paris', 'bealerted', 0, '--alertmanager-config', routing, '--listen', '127.0.0.1:0', '--storage-path', ''),
    start('lyon', 'bealerted', 0, '--alertmanager-config', routing, '--listen', '127.0.0.1:0', '--storage-path', ''),
  ])
  await post(paris, 'alerts', inParis)
  await post(lyon, 'alerts', inLyon)
  await post(paris, 'silences', { matchers: [{ name: 'alertname', value: 'BackupLate', isRegex: false }], startsAt: ago(0), endsAt: later, createdBy: 'alex', comment: 'Known, see https://example.com/ticket ' + attack })
  const config = file('ba-dashboard.yml', servers(0, `, external_url: "https://alerts.example.com/paris"`))
  board = await start('board', 'ba-dashboard', 0, '--config', config)

  const steps = {
    async 'cards: once for each alert, the most serious first'() {
      await page.go(`http://127.0.0.1:${board}/`)
      await has('13 alerts in 6 cards')
      assert.equal(await page.js('location.pathname'), '/ba-dashboard/')
      assert.equal(await page.js('document.title'), '(13) ba-dashboard')
      assert.deepEqual(await titles(), ['HostDown', 'DiskFull', 'QueueStuck', 'HighLatency', 'CertificateExpires', 'Strange'])
      assert.deepEqual(await figures(), ['9 Critical', '1 High', '2 Medium', '0 Low', '1 No level'])
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.servers')].map(e => e.innerText).filter(t => t.includes(','))`), ['paris, lyon'])
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      const boxes = await page.js(`[...document.querySelectorAll('.board-card')].map(e => { const b = e.getBoundingClientRect(); return [b.left, b.top, b.right, b.bottom] })`)
      assert(boxes.every((a, i) => boxes.every((b, j) => i === j || a[2] <= b[0] || b[2] <= a[0] || a[3] <= b[1] || b[3] <= a[1])), 'cards on top of each other')
      await shot('cards')
      await click('Show more (3)')
      assert.equal(await page.js(`document.querySelectorAll('.board-card')[1].querySelectorAll('.item').length`), 8)
    },
    async 'details of an alert, no HTML'() {
      await visit('')
      await has('13 alerts in 6 cards')
      await click('The checkout takes 2.4s')
      await has('Active since')
      const links = await page.js('[...document.querySelectorAll("main dd a")].map(a => a.getAttribute("href"))')
      assert.deepEqual(links.slice(0, 3), ['https://example.com/runbook', 'https://alerts.example.com/paris/#/alerts?filter=%7Balertname%3D%22HighLatency%22%2C+service%3D%22checkout%22%2C+severity%3D%22warning%22%2C+team%3D%22web%22%7D', 'https://example.com/source'])
      await has('Receivers: ops')
      assert.equal(await page.js(`document.querySelector('.details .actions a.filled').href`), 'https://example.com/runbook')
      await shot('details')
      await click('team: web', '.details')
      await has('3 alerts in 3 cards')
      assert.match(decodeURIComponent(await page.js('location.hash')), /filter=team="web"/)
      // A label whose name only ends like another one is not already there.
      const added = {
        'team="web"': 'team="web"', 'a="b" , team = "web"': 'a="b" , team = "web"', 'team="web" x': 'team="web" x',
        'exported_team="web"': 'exported_team="web", team="web"', 'team!="web"': 'team!="web", team="web"', '': 'team="web"',
      }
      await page.js(`import('/ba-dashboard/lib.js').then(lib => { window.added = ${JSON.stringify(Object.keys(added))}.map(filter => lib.withMatcher(filter, 'team', 'web')) }), 0`)
      await page.until('window.added')
      assert.deepEqual(await page.js('window.added'), Object.values(added))
    },
    async 'filters: in the address'() {
      await visit('?group=team&level=critical&server=paris')
      await has('9 alerts in 1 card')
      assert.deepEqual(await titles(), ['team: infra'])
      await click('Critical')
      await has('12 alerts in 3 cards')
      await fill('Server', 'lyon')
      await has('2 alerts in 1 card')
      await fill('Server', '')
      await fill('Group by', '-')
      await has('13 alerts in 13 cards')
      await fill('Group by', '')
      for (const [filter, want] of [['team!="infra"', '4 alerts'], ['host=~"db-[12]"', '2 alerts'], ['orders', '1 alert'], ['host=~"("', 'Invalid filter'], ['no-such-text', 'No alert matches']]) {
        await fill('Filter', filter)
        await has(want)
      }
      assert.match(await page.js('location.hash'), /^#\/\?filter=no-such-text$/)
      await click('BeAlerted', 'header')
      await has('13 alerts in 6 cards')
      assert.equal(await page.js(`document.querySelector('input[type=search]').value`), '')
    },
    async 'muted alerts: who, why and until when'() {
      await click('3 muted')
      await has('3 alerts in 3 cards')
      assert.deepEqual(await titles(), ['HostUnreachable', 'Report', 'BackupLate'])
      await click('The last backup')
      await has('Silenced by alex until')
      assert((await page.js('[...document.querySelectorAll("main dd a")].map(a => a.getAttribute("href"))')).includes('https://example.com/ticket'))
      await click('web-3 cannot be reached')
      await has('Inhibited by another alert: HostDown')
      await page.js(`document.querySelectorAll('.board-card')[1].querySelector('.fold').click()`)
      await has('Muted by the time interval: never')
      await shot('muted')
      await fill('State', 'all')
      await has('16 alerts in 9 cards')
    },
    async 'silences: a card, on two servers, then edit and end'() {
      await visit('')
      await has('13 alerts in 6 cards')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('#nav a')].map(a => a.innerText)`), ['Alerts', 'History', 'Silences'])
      await page.js(`document.querySelector('[aria-label="Silence QueueStuck"]').click()`)
      assert.deepEqual(await page.js(`[...document.querySelectorAll('dialog .matcher .label-name')].map(e => e.value)`), ['alertname', 'level', 'queue', 'team'])
      assert.deepEqual(await page.js(`[...document.querySelectorAll('dialog [type=checkbox]')].map(e => e.value + e.checked)`), ['paristrue', 'lyontrue'])
      await fill('Created by', 'robin', 'dialog')
      await fill('Comment', 'Working on it', 'dialog')
      await click('Preview the alerts', 'dialog')
      await has('1 current alert matches')
      await shot('silence')
      await click('Create', 'dialog')
      await has('The silence is created.')
      await has('12 alerts in 5 cards')
      await click('Silences', '#nav')
      await has('2 silences')
      await has('robin: Working on it')
      await shot('silences')
      await click('Working on it')
      await click('Edit', '.details')
      await fill('Comment', 'Almost done', 'dialog')
      await click('Save', 'dialog')
      await has('robin: Almost done')
      for (const port of [paris, lyon]) {
        const list = await (await fetch(`http://127.0.0.1:${port}/api/v2/silences`)).json()
        assert.equal(list.filter(s => s.comment === 'Almost done' && s.status.state === 'active').length, 1)
      }
      await visit('?state=muted')
      await has('4 alerts in 4 cards')
      await click('1,204 orders wait')
      await click('Show the silence', '.on-server')
      await has('Only one silence.')
      await click('End now', '.details')
      await click('End now', 'dialog')
      await has('The silence is ended.')
      await has('This silence is over.')
      await click('Alerts', '#nav')
      await has('13 alerts in 6 cards')
    },
    async 'silences: more than the card'() {
      await visit('?filter=host%3D~"db-[12]"')
      await has('2 alerts in 1 card')
      await page.js(`document.querySelector('[aria-label="Silence DiskFull"]').click()`)
      await has('These labels match 8 current alerts, not only the 2 of the card.')
      await click('Cancel', 'dialog')
    },
    async 'silences: several cards at once'() {
      await visit('')
      await has('13 alerts in 6 cards')
      const choose = title => page.js(`document.querySelector('[aria-label="Choose ${title}"]').click()`)
      const matchers = () => page.js(`[...document.querySelectorAll('dialog .matcher')].map(e => e.querySelector('.label-name').value + e.querySelector('select').value + e.querySelector('.label-value').value)`)
      const compared = () => page.js(`document.querySelector('dialog .form [role=status]').innerText`)
      const parts = () => page.js(`[...document.querySelectorAll('dialog .compared summary')].map(e => e.innerText + ' ' + e.parentElement.open)`)
      const write = value => page.js(`(() => { const e = document.querySelector('dialog .label-value'); e.value = ${JSON.stringify(value)}; e.dispatchEvent(new Event('input', { bubbles: true })) })()`)
      await click('Choose cards')
      await has('Choose the cards to silence.')
      assert(await page.js(`[...document.querySelectorAll('.choice button')].at(-1).disabled`))
      await choose('HostDown')
      await choose('QueueStuck')
      await has('2 cards, 2 alerts')
      await sleep(2500) // The page changes by itself meanwhile, and keeps what is chosen, with the focus.
      await has('2 cards, 2 alerts')
      await page.js(`document.querySelector('[aria-label="Choose QueueStuck"]').focus()`)
      await choose('HighLatency')
      await has('3 cards, 3 alerts')
      await shot('choose')
      // A filter hides a card: it is not silenced.
      await page.js(`[...document.querySelectorAll('.figure')].find(e => e.innerText.includes('Critical')).click()`)
      await has('1 card, 1 alert')
      await page.js(`[...document.querySelectorAll('.figure')].find(e => e.innerText.includes('Critical')).click()`)
      await has('3 cards, 3 alerts')
      await choose('HighLatency')
      await has('2 cards, 2 alerts')
      await click('Silence', '.choice')
      // host and queue are not on both.
      assert.deepEqual(await matchers(), ['alertname=~HostDown|QueueStuck', 'level=~critical|high', 'team=~infra|web'])
      assert.deepEqual(await page.js(`[...document.querySelectorAll('dialog [type=checkbox]')].map(e => e.value + e.checked)`), ['paristrue', 'lyontrue'])
      assert.equal(await compared(), '2 of the 2 chosen alerts will be silenced, and no other one.')
      assert.deepEqual(await parts(), ['2 chosen alerts silenced false'])
      // Another server still has one of them.
      await page.js(`document.querySelector('dialog [value=lyon]').click()`)
      assert.equal(await compared(), '1 of the 2 chosen alerts will be silenced, and no other one.')
      assert((await parts()).includes('1 chosen alert not silenced false'))
      await page.js(`document.querySelector('dialog [value=lyon]').click()`)
      // Fewer labels match more alerts.
      await page.js(`document.querySelector('dialog [aria-label="Remove the matcher"]').click()`)
      assert.equal(await compared(), '2 of the 2 chosen alerts will be silenced, and 8 other alerts.')
      await has('These labels also match alerts that you did not choose.')
      await page.js(`document.querySelector('dialog [data-part=others]').open = true`)
      await write('high|(')
      assert.match(await compared(), /^Invalid regular expression: /)
      await write('critical|high')
      await page.js(`document.querySelector('dialog [data-part=others]').open = true`)
      await shot('choose-form')
      await click('Cancel', 'dialog')
      await has('2 cards, 2 alerts') // Nothing is lost.
      await click('Silence', '.choice')
      await fill('Created by', 'robin', 'dialog')
      await fill('Comment', 'The same outage', 'dialog')
      await click('Create', 'dialog')
      await has('The silence is created.')
      await has('11 alerts in 4 cards')
      await hasNot('Choose the cards to silence.')
      for (const port of [paris, lyon]) {
        const list = (await (await fetch(`http://127.0.0.1:${port}/api/v2/silences`)).json()).filter(s => s.comment === 'The same outage')
        assert.deepEqual(list.map(s => s.matchers.map(m => m.name + m.isRegex + m.value).sort()), [['alertnametrueHostDown|QueueStuck', 'leveltruecritical|high', 'teamtrueinfra|web']])
        await fetch(`http://127.0.0.1:${port}/api/v2/silence/${list[0].id}`, { method: 'DELETE' })
      }
      await has('13 alerts in 6 cards')
      // All of them, with a value that is not a regular expression.
      await visit('?group=-')
      await has('13 alerts in 13 cards')
      await click('Choose cards')
      await click('All the 13 cards')
      await has('13 cards, 13 alerts')
      await click('Silence', '.choice') // One of them only has a name and a note.
      assert.deepEqual((await matchers()).map(text => text.split('=')[0]), ['alertname'])
      assert.equal(await compared(), '13 of the 13 chosen alerts will be silenced, and no other one.')
      await page.js(`document.querySelector('dialog [aria-label="Remove the matcher"]').click()`)
      assert.match(await compared(), /^Add at least one label/)
      await click('Cancel', 'dialog')
      await click('Cancel', '.choice')
      await visit('?group=-&filter=domain%3D~".%2B"%20')
      assert.equal(await page.js(`[...document.querySelectorAll('button')].some(e => e.innerText === 'Choose cards')`), false) // There is only one.
      const quoted = await page.js(`import('./silences.js').then(m => JSON.stringify(m.together([{ a: 'x.y', b: '1' }, { a: 'x(y)', b: '1' }, { a: 'x.y', b: '1', c: '2' }])))`)
      assert.equal(quoted, JSON.stringify([{ name: 'a', op: '=~', value: 'x\\(y\\)|x\\.y' }, { name: 'b', op: '=', value: '1' }]))
    },
    async 'changes appear, the focus and what is opened stay'() {
      await visit('')
      await has('13 alerts in 6 cards')
      await click('The checkout takes 2.4s')
      await page.js(`[...document.querySelectorAll('.fold')].find(e => e.innerText.includes('checkout')).focus()`)
      await post(lyon, 'alerts', [alert({ alertname: 'New', level: 'critical' }, 'It just started', 0)])
      await has('14 alerts in 7 cards')
      assert.equal((await titles())[0], 'New')
      assert.match(await page.js('document.activeElement.innerText'), /checkout/)
      await has('Active since')
      // A selected text stays for a while, but not forever: the changes must appear.
      const selected = () => page.js('getSelection().toString()')
      await page.js(`getSelection().selectAllChildren(document.querySelector('.board-card h2'))`)
      await post(lyon, 'alerts', [{ labels: { alertname: 'New', level: 'critical' }, endsAt: ago(0) }])
      await sleep(6500)
      assert.equal(await selected(), 'New')
      await has('14 alerts in 7 cards')
      // The 10s grace period begins when a 5s refresh notices the change.
      // Allow another refresh if the timer fires just before the grace period ends.
      await has('13 alerts in 6 cards', 17500)
    },
    async 'history: what started and ended, with the same filters'() {
      await post(paris, 'alerts', [alert({ alertname: 'NightJob', level: 'high', team: 'web', note: attack }, 'The export failed ' + attack, 180, { endsAt: ago(120) })])
      await post(lyon, 'alerts', [alert({ alertname: 'NightJob', level: 'high', team: 'web', note: attack }, 'The export failed ' + attack, 179, { endsAt: ago(110) })])
      await sleep(1500) // The history is written each second.
      await visit('')
      await has('alerts in')
      await fill('Filter', 'team=web')
      await click('History', '#nav')
      await has('NightJob')
      assert.equal(await page.js('location.hash'), '#/history?filter=team%3Dweb')
      const lines = () => page.js(`[...document.querySelectorAll('.day .item')].map(e => e.innerText.replace(/\\s+/g, ' ').replace(/^\\d\\d:\\d\\d:\\d\\d /, ''))`)
      const all = await lines()
      assert.equal(all.filter(l => l.startsWith('NightJob')).length, 2, 'once for both servers')
      assert.match(all.find(l => l.startsWith('NightJob') && l.endsWith('ended')), /paris, lyon High after 1h 10m ended$/)
      assert(all.every(l => !l.startsWith('DiskFull')), 'the filter')
      assert(all.some(l => /^HighLatency .* still fires, 1\d+m( \d+s)? started$/.test(l)), all.join('\n'))
      await has('only has a complete history since') // They just started, in memory.
      await fill('Show', 'ended')
      assert.deepEqual((await lines()).map(l => l.split(' ')[0]), ['NightJob'])
      await click('NightJob', '.day')
      await has('Nobody was notified by this server.')
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      await page.js(`[...document.querySelectorAll('.day .chip')].find(e => e.innerText === 'alertname: NightJob').click()`)
      await page.until(`location.hash.includes('NightJob')`)
      await fill('Filter', '')
      await fill('Show', '')
      await has('DiskFull')
      await has('The disk of db-8 is full')
      await shot('history')
      await page.js(`document.querySelector('[data-key="level high"]').click()`)
      await page.until(`![...document.querySelectorAll('.day .item')].some(e => e.innerText.includes('DiskFull'))`)
      await page.js(`document.querySelector('[data-key="level high"]').click()`)
      // The answer for another period never comes: what happened during the last one leaves.
      await page.js(`(() => { const real = window.fetch; window.fetch = (address, ...more) => String(address).includes('hours=72') ? new Promise(() => {}) : real(address, ...more) })()`)
      await fill('Period', '72')
      await has('Loading…')
      await hasNot('DiskFull')
      await fill('Period', '168')
      await page.until(`location.hash.includes('hours=168')`)
      await has('BackupLate') // It started 25 hours ago.
      for (const width of [320, 375]) {
        await page.size(width, 800)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
      }
      await shot('history-narrow')
      await page.size(1400, 900)
      await fill('Server', 'lyon')
      await has('CertificateExpires')
      await hasNot('DiskFull')
      // The filters come back with the alerts, and the way back to the page without them is its own link.
      await click('Alerts', '#nav')
      assert.equal(await page.js('location.hash'), '#/?server=lyon')
      await click('Alerts', '#nav')
      await page.until(`location.hash === '#/'`)
      await fill('Filter', '')
    },
    async 'history: an answer slower than the refresh'() {
      const url = await page.js('location.href')
      await page.js(`(() => {
        const real = window.fetch, every = window.setInterval
        window.restore = () => { window.fetch = real; window.setInterval = every }
        window.setInterval = (f, ms) => every(f, ms === 60000 ? 300 : ms)
        window.fetch = async (address, options) => {
          if (String(address).includes('/v1/history')) await new Promise(resolve => setTimeout(resolve, 1000))
          return real(address, options)
        }
        location.hash = '#/history'
      })()`)
      await page.until(`location.hash.startsWith('#/history') && !document.querySelector('main').innerText.includes('Loading…') && document.querySelectorAll('main .item, main .empty').length > 0`)
      await page.js('window.restore()')
      await page.go(url)
    },
    async 'settings: theme and state of the servers'() {
      await page.js(`document.querySelector('[aria-label="Settings"]').click()`)
      await has('paris bealerted')
      await fill('Theme', 'dark', 'dialog')
      assert.equal(await page.js('document.documentElement.dataset.theme'), 'dark')
      await page.js(`document.querySelector('dialog').close()`)
      await shot('dark')
      await page.js(`document.querySelector('[aria-label="Settings"]').click()`)
      await fill('Theme', 'light', 'dialog')
      await page.js(`document.querySelector('dialog').close()`)
    },
    async 'narrow screen'() {
      for (const width of [375, 320, 768]) {
        await page.size(width, 800)
        await sleep(100)
        assert.equal(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), true, `too wide at ${width}`)
        if (width === 375) await shot('narrow')
      }
      await page.size(1400, 900)
    },
    async 'a server that stops: its alerts remain, and the page says it'() {
      await visit('')
      await has('13 alerts in 6 cards')
      await stop(children.lyon)
      await has('lyon does not answer since')
      await has('13 alerts in 6 cards')
      await has('outdated') // Only the certificate: paris still has the queue.
      assert.equal(await page.js(`document.querySelectorAll('.badge.pending').length`), 1)
      await shot('down')
      // One server does it, the other one does not: only the latter is asked again.
      await page.js(`document.querySelector('[aria-label="Silence QueueStuck"]').click()`)
      await fill('Comment', 'Half', 'dialog')
      await click('Create', 'dialog')
      await has('Done on paris.')
      await has('lyon: dial tcp')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('dialog [type=checkbox]')].map(e => e.disabled)`), [true, false])
      await shot('half')
      await start('lyon', 'bealerted', lyon, '--alertmanager-config', routing, '--listen', `127.0.0.1:${lyon}`, '--storage-path', '')
      await hasNot('does not answer')
      await click('Create', 'dialog')
      await has('The silence is created.')
      const [half] = (await (await fetch(`http://127.0.0.1:${paris}/api/v2/silences`)).json()).filter(s => s.comment === 'Half')
      assert.equal((await (await fetch(`http://127.0.0.1:${paris}/api/v2/silences`)).json()).filter(s => s.comment === 'Half').length, 1)
      await fetch(`http://127.0.0.1:${paris}/api/v2/silence/${half.id}`, { method: 'DELETE' })
      await has('12 alerts in 5 cards')
    },
    async 'an invalid configuration changes nothing, a valid one is used'() {
      const before = fs.readFileSync(config, 'utf8')
      file('ba-dashboard.yml', 'servers: []')
      children.board.kill('SIGHUP')
      await sleep(300)
      assert.match(fs.readFileSync(path.join(directory, 'log'), 'utf8'), /reload failed, the previous configuration remains/)
      await has('12 alerts in 5 cards')
      file('ba-dashboard.yml', before.replace(/ {2}- \{name: lyon.*\n/, '') + 'group_by: [team]\nread_only: true\n')
      children.board.kill('SIGHUP')
      await has('12 alerts in 3 cards')
      assert.equal(await page.js(`document.querySelectorAll('.mute').length`), 0) // Read-only.
      await hasNot('New silence')
      assert.equal(await page.js(`[...document.querySelectorAll('.toolbar .field')].some(e => e.innerText.startsWith('Server'))`), false)
    },
    async 'views: links with their own alerts, and never a hidden one'() {
      const before = fs.readFileSync(config, 'utf8')
      assert.equal(await page.js(`document.querySelector('.views').checkVisibility()`), false)
      file('ba-dashboard.yml', servers(0).replace('web:', `views:
  - {name: web, title: Web team, matchers: [team="web"], group_by: [service]}
  - {name: serious, title: 'Serious ${attack}', min_level: high, servers: [paris]}
  - {name: quiet, title: Quiet, matchers: [team=nobody]}
web:`))
      children.board.kill('SIGHUP')
      await visit('')
      await has('Web team')
      const views = () => page.js(`[...document.querySelectorAll('.views a')].map(a => a.innerText.replace(/\\s+/g, ' ') + (a.getAttribute('aria-current') ? '*' : ''))`)
      const all = (await views())[0].match(/\d+/)[0]
      assert.deepEqual(await views(), [`All alerts ${all}*`, 'Web team 2', `Serious ${attack} 10`, 'Quiet 0'])
      await click('Web team', '.views')
      await has('2 alerts in 2 cards')
      await has('This view only has these alerts: {team="web"}.')
      assert.equal(await page.js('location.hash'), '#/?view=web')
      assert.equal(await page.js('document.title'), '(2) Web team - ba-dashboard')
      assert.deepEqual(await titles(), ['Other alerts', 'service: checkout'])
      await shot('view')
      // The filters are inside the view, and in the address with it.
      await fill('Filter', 'orders')
      await has('1 alert in 1 card')
      assert.equal(await page.js('location.hash'), '#/?view=web&filter=orders')
      await click('Silences', '#nav')
      await hasNot('Web team')
      await click('Alerts', '#nav')
      await has('2 alerts in 2 cards')
      await click('Serious', '.views')
      await has('10 alerts in 3 cards')
      await has('High or more serious, on paris.')
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      await click('Quiet', '.views')
      await has('No alert in this view.')
      await page.size(320, 800)
      await sleep(100)
      assert.equal(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), true)
      await shot('views-narrow')
      await page.size(1400, 900)
      // A link to a view that was removed must not look like a quiet day.
      await visit('?view=gone')
      await has('There is no view named "gone": here are all the alerts.')
      await has(`${all} alerts in`)
      await click('BeAlerted', 'header')
      await hasNot('There is no view')
      file('ba-dashboard.yml', before)
      children.board.kill('SIGHUP')
      await hasNot('Web team')
    },
    async 'behind a proxy that adds a path'() {
      await behindProxy(board, async address => {
        await page.go(address)
        await has('12 alerts in 3 cards')
      })
    },
    async 'accounts: log in with a provider'() {
      const [port, other] = [await freePort(), await freePort()]
      const address = `http://127.0.0.1:${port}`, issuer = `http://127.0.0.1:${other}`
      let groups = ['ops'], person = 'alex'
      const nonces = {}, code = text => Buffer.from(typeof text === 'string' ? text : JSON.stringify(text)).toString('base64url')
      const { publicKey, privateKey } = crypto.generateKeyPairSync('rsa', { modulusLength: 2048 })
      const provider = http.createServer((request, response) => {
        const url = new URL(request.url, issuer), json = body => { response.setHeader('Content-Type', 'application/json'); response.end(JSON.stringify(body)) }
        if (url.pathname === '/.well-known/openid-configuration') return json({ issuer, authorization_endpoint: issuer + '/authorize', token_endpoint: issuer + '/token', jwks_uri: issuer + '/keys', id_token_signing_alg_values_supported: ['RS256'] })
        if (url.pathname === '/keys') return json({ keys: [{ ...publicKey.export({ format: 'jwk' }), kid: 'k', alg: 'RS256', use: 'sig' }] })
        if (url.pathname === '/authorize') { // Its own page, with a button.
          const id = crypto.randomUUID(), back = url.searchParams.get('redirect_uri') + '?' + new URLSearchParams({ code: id, state: url.searchParams.get('state') })
          nonces[id] = url.searchParams.get('nonce')
          response.setHeader('Content-Type', 'text/html')
          return response.end(`<title>Provider</title><a href="${back.replaceAll('&', '&amp;')}">Continue</a>`)
        }
        let body = ''
        request.on('data', data => { body += data }).on('end', () => {
          const now = Math.floor(Date.now() / 1000), claims = { iss: issuer, aud: 'board', sub: person, iat: now, exp: now + 60, nonce: nonces[new URLSearchParams(body).get('code')], preferred_username: person, groups }
          const content = code({ alg: 'RS256', kid: 'k' }) + '.' + code(claims)
          json({ access_token: 'x', token_type: 'Bearer', id_token: content + '.' + crypto.sign('sha256', Buffer.from(content), privateKey).toString('base64url') })
        })
      }).listen(other, '127.0.0.1')
      try {
        const users = file('provider.yml', servers(port) + `accounts:
  oidc: {name: Example, issuer: "${issuer}", client_id: board, client_secret: x, redirect_url: "${address}/api/ba-dashboard/v1/oidc-callback", editors: [ops]}
`)
        await start('provider', 'ba-dashboard', port, '--config', users)
        await page.go(`${address}/#/?level=high`)
        await has('Log in with Example')
        await hasNot('Password')
        await shot('login-provider')
        await page.js(`document.querySelector('dialog a').click()`)
        await page.until(`document.title === 'Provider'`)
        await page.js(`document.querySelector('a').click()`)
        await has('QueueStuck')
        await has('alex')
        assert.equal(await page.js('location.hash'), '#/?level=high') // Where they were.
        assert(await page.js('document.querySelectorAll(".mute").length > 0'))
        groups = ['none']
        await click('Log out', '#controls')
        await has('Log in with Example')
        await page.js(`document.querySelector('dialog a').click()`)
        await page.until(`document.title === 'Provider'`)
        await page.js(`document.querySelector('a').click()`)
        await has('Your account cannot open this page')
        assert.equal(await page.js('location.search'), '')
        assert(await page.js(`document.querySelector('dialog a').href.includes('other=1')`))

        // A restart ends the session: another window logs in, and what is typed remains.
        groups = ['ops']
        await page.js(`document.querySelector('dialog a').click()`)
        await page.until(`document.title === 'Provider'`)
        await page.js(`document.querySelector('a').click()`)
        await has('QueueStuck')
        await page.js(`document.querySelector('[aria-label="Silence QueueStuck"]').click()`)
        await fill('Comment', 'Typed before', 'dialog')
        file('provider.yml', fs.readFileSync(users, 'utf8') + `  users: [{name: bob, password_hash: "${hash}"}]\n`)
        await stop(children.provider)
        await start('provider', 'ba-dashboard', port, '--config', users)
        await has('Or with a password')
        await shot('login-both')
        // The test opens the other window itself: Firefox blocks those that nobody asked for.
        await page.js(`(() => { window.open = (address, name) => { window.opened = [address, name]; return {} }; document.querySelector('[aria-labelledby=login-title] a').click() })()`)
        const [away, name] = await page.js('window.opened')
        assert.equal(name, 'ba-login')
        assert(away.startsWith(address + '/api/ba-dashboard/v1/provider-login?page='))
        await page.elsewhere(away, `document.title === 'Provider' && (document.querySelector('a').click(), true)`, `document.body.innerText.includes('Log out')`)
        await page.js(`dispatchEvent(new Event('focus'))`)
        await page.until('!document.body.classList.contains("logged-out")')
        assert.equal(await page.js('document.querySelector("dialog textarea").value'), 'Typed before')
      } finally {
        provider.closeAllConnections()
        provider.close()
        await stop(children.provider)
      }
    },
    async 'accounts: log in, read only, log out'() {
      const port = await freePort()
      const users = file('accounts.yml', servers(port) + `accounts:
  users:
    - {name: alice, password_hash: "${hash}", role: editor}
    - {name: bob, password_hash: "${hash}"}
`)
      const run = () => start('accounts', 'ba-dashboard', port, '--config', users)
      const logIn = async (name, password) => {
        await fill('Name', name, 'dialog')
        await fill('Password', password, 'dialog')
        await click('Log in', 'dialog')
      }
      await run()
      await page.go(`http://127.0.0.1:${port}/#/?level=high`)
      await has('Password')
      assert.equal(await page.js('document.querySelectorAll(".board-card").length'), 0)
      await shot('login')
      await logIn('bob', 'wrong')
      await has('wrong name or password')
      await logIn('bob', 'secret')
      await has('QueueStuck')
      await has('Log out')
      assert.equal(await page.js('location.hash'), '#/?level=high')
      assert.equal(await page.js('document.querySelectorAll(".mute").length'), 0)
      await hasNot('New silence')
      await click('Log out', '#controls')
      await has('Password')
      await hasNot('QueueStuck')
      await logIn('alice', 'secret')
      await has('QueueStuck')
      await page.until('document.querySelectorAll(".mute").length > 0')
      await shot('account')
      for (const width of [320, 375]) {
        await page.size(width, 800)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
        if (width === 375) await shot('account-narrow')
      }
      await page.size(1400, 900)
      // A restart ends the session: what is typed remains, once logged in again.
      await page.js(`document.querySelector('[aria-label="Silence QueueStuck"]').click()`)
      await fill('Comment', 'Typed before', 'dialog')
      await stop(children.accounts)
      await run()
      await page.until('document.body.classList.contains("logged-out")')
      assert.equal(await page.js('getComputedStyle(document.getElementById("main")).visibility'), 'hidden')
      const last = '[aria-labelledby=login-title]'
      assert.equal(await page.js(`document.querySelector('${last} input').value`), 'alice')
      await fill('Password', 'secret', last)
      await click('Log in', last)
      await page.until('!document.body.classList.contains("logged-out")')
      assert.equal(await page.js('document.querySelector("dialog textarea").value'), 'Typed before')
      await click('Create', 'dialog')
      await has('The silence is created.')
      const made = (await (await fetch(`http://127.0.0.1:${paris}/api/v2/silences`)).json()).find(s => s.comment === 'Typed before')
      assert.equal(made.createdBy, 'alice')
      for (const one of [paris, lyon]) {
        for (const s of (await (await fetch(`http://127.0.0.1:${one}/api/v2/silences`)).json()).filter(s => s.comment === 'Typed before')) {
          await fetch(`http://127.0.0.1:${one}/api/v2/silence/${s.id}`, { method: 'DELETE' })
        }
      }
      await behindProxy(port, async address => {
        await page.go(address)
        await has('Password')
        await logIn('bob', 'secret')
        await has('QueueStuck')
        await page.go(address + '?again')
        await has('Log out')
        await click('Log out', '#controls')
        await has('Password')
      })
      children.accounts.kill()
      // The browser reports each answer 401.
      page.problems.splice(0, page.problems.length, ...page.problems.filter(p => !/401|NetworkError|can.t establish/.test(p)))
    },
    async 'incidents: create, go to it, an outage'() {
      const [port, tickets] = [await freePort(), await freePort()]
      await start('incident', 'ba-incident', tickets, '--config', file('ba-incident.yml', `servers: [{name: paris, url: "http://127.0.0.1:${paris}"}]
refresh_interval: 1s
database: {path: "${path.join(directory, 'incidents.db')}"}
accounts: {users: [{name: board, password_hash: "${hash}", role: editor}]}
web: {listen: "127.0.0.1:${tickets}"}
`))
      await start('incidents', 'ba-dashboard', port, '--config', file('incidents.yml', servers(port) +
        `incidents: {url: "http://127.0.0.1:${tickets}", external_url: "http://127.0.0.1:${tickets}", basic_auth: {username: board, password: secret}}\n`))
      const press = name => page.js(`document.querySelector(${JSON.stringify(`[aria-label="${name}"]`)}).click()`)
      const boxes = () => page.js(`[...document.querySelectorAll('.choose input')].map(e => [e.checked, e.disabled].join())`)
      await page.go(`http://127.0.0.1:${port}/`)
      await has('DiskFull')
      await press('Create an incident of DiskFull')
      assert.equal(await page.js(`document.querySelector('dialog input').value`), 'DiskFull')
      assert.equal(await page.js(`document.querySelector('dialog select').value`), 'critical')
      assert.equal((await boxes()).length, 8)
      await page.js(`document.querySelectorAll('.choose input').forEach((e, i) => { e.checked = false })`)
      await fill('Your name', 'alex', 'dialog')
      await click('Create', 'dialog')
      await has('Choose at least one alert.')
      await page.js(`document.querySelectorAll('.choose input').forEach((e, i) => { e.checked = i < 2; e.dispatchEvent(new Event('input', { bubbles: true })) })`)
      await hasNot('Choose at least one alert.')
      await fill('Title', 'Disks ' + attack, 'dialog')
      await fill('First message, for the team (optional)', 'I empty them', 'dialog')
      await shot('incident-form')
      await page.size(375, 700)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth && (e => e.scrollWidth <= e.clientWidth)(document.querySelector("dialog"))'))
      await shot('incident-form-narrow')
      await page.size(1400, 900)
      await click('Create', 'dialog')
      await has('The incident #1 is created.')
      await page.until(`document.querySelectorAll('.board-card .badge').length && [...document.querySelectorAll('.badge')].filter(e => e.innerText === '#1').length === 2`)
      await press('Create an incident of DiskFull') // For the others.
      assert.deepEqual(await boxes(), ['false,true', 'false,true', ...Array(6).fill('true,false')])
      await has('Already in the incident #1')
      await click('Cancel', 'dialog')
      // One alert, from its details. The card then only has the link.
      await click('1,204 orders wait')
      await click('Create an incident', '.details')
      assert.equal(await page.js(`document.querySelector('dialog input').value`), '1,204 orders wait')
      await click('Create', 'dialog')
      await has('Incident #2: 1,204 orders wait')
      assert.equal(await page.js(`document.querySelector('[aria-label="Create an incident of QueueStuck"]')`), null)
      await shot('incidents')
      const href = await page.js(`[...document.querySelectorAll('.incident-link a')].find(a => a.innerText.includes('#2')).href`)
      assert.equal(href, `http://127.0.0.1:${tickets}/ba-incident/#/incidents/2`)
      const made = await (await fetch(`http://127.0.0.1:${tickets}/api/ba-incident/v1/incidents/1`, { headers: { Authorization: 'Basic ' + btoa('board:secret') } })).json()
      assert.deepEqual([made.title, made.createdBy, made.alerts.length, made.entries[1].text], ['Disks ' + attack, 'alex, through board', 2, 'I empty them'])
      await stop(children.incident)
      await has('ba-incident does not answer.')
      await has('Incident #2') // It remains.
      await press('Create an incident of HostDown')
      await click('Create', 'dialog')
      await page.until(`document.querySelector('dialog .failure').innerText.includes('refused')`)
      await shot('incidents-down')
      await click('Cancel', 'dialog')
      await stop(children.incidents)
      page.problems.splice(0, page.problems.length, ...page.problems.filter(p => !/502|NetworkError|can.t establish/.test(p)))
    },
    async 'actions: approve, refuse, an outage'() {
      const [port, acting] = [await freePort(), await freePort()]
      const ran = path.join(directory, 'ran')
      file('act.sh', `#!/bin/sh\necho run >> ${ran}\n`)
      fs.chmodSync(path.join(directory, 'act.sh'), 0o755)
      const one = (name, title, alertname, approval = true) => `  - {name: ${name}, title: ${JSON.stringify(title)}, approval: ${approval}, wait: 1h, when: [{matchers: [alertname=${alertname}]}], command: [${path.join(directory, 'act.sh')}, hidden-argument]}\n`
      await start('action', 'ba-action', acting, '--config', file('ba-action.yml', `servers: [{name: paris, url: "http://127.0.0.1:${paris}"}]
refresh_interval: 1s
accounts: {users: [{name: board, password_hash: "${hash}", role: editor}]}
on_behalf_of: [board]
actions:
${one('restart', 'Restart the worker', 'QueueStuck', 2)}${one('strange', attack, 'Strange')}web: {listen: "127.0.0.1:${acting}"}
`))
      await start('approvals', 'ba-dashboard', port, '--config', file('approvals.yml', servers(port) + `accounts:
  users:
    - {name: alice, password_hash: "${hash}", role: editor}
    - {name: bob, password_hash: "${hash}"}
    - {name: carol, password_hash: "${hash}", role: editor}
actions: [{name: main, url: "http://127.0.0.1:${acting}", basic_auth: {username: board, password: secret}}]
`))
      const logIn = async name => {
        await has('Password')
        await fill('Name', name, 'dialog')
        await fill('Password', 'secret', 'dialog')
        await click('Log in', 'dialog')
      }
      const count = n => page.until(`document.querySelectorAll('.approval').length === ${n}`)
      const press = name => page.js(`document.querySelector(${JSON.stringify(`[aria-label="${name}"]`)}).click()`)
      await page.go(`http://127.0.0.1:${port}/`)
      await logIn('bob')
      await count(2)
      await has('Restart the worker')
      await has(attack) // As a text.
      await hasNot('hidden-argument')
      assert.equal(await page.js(`document.querySelectorAll('.approval button').length`), 0) // Bob only reads.
      await click('Log out', '#controls')
      await logIn('alice')
      await page.until(`document.querySelectorAll('.approval .actions button').length === 4`)
      await shot('approvals')
      await page.size(375, 700)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'))
      await shot('approvals-narrow')
      await page.size(1400, 900)
      await press('Approve Restart the worker')
      await has('Approve Restart the worker?')
      await has('once someone else agrees too.')
      await click('Cancel', 'dialog')
      await has('0 of 2 approvals')
      await press('Approve Restart the worker')
      await click('Approve', 'dialog')
      await has('Your approval of Restart the worker is given. 1 more is needed.')
      await has('1 of 2 approvals')
      await has('You approved it')
      await page.until(`document.querySelectorAll('.approval .actions button').length === 3`) // Still two to refuse.
      await shot('approvals-one-of-two')
      await page.size(375, 700)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'))
      await page.size(1400, 900)
      assert.equal(fs.existsSync(ran), false)
      await click('Log out', '#controls')
      await logIn('carol')
      await has('alice, through board')
      await press('Approve Restart the worker')
      await has('Run Restart the worker?')
      await click('Run', 'dialog')
      await has('Restart the worker is approved.')
      await count(1)
      await press('Refuse ' + attack.replaceAll('"', '\\"'))
      await click('Refuse', 'dialog')
      await count(0)
      for (let i = 0; i < 100 && !fs.existsSync(ran); i++) await sleep(50)
      assert.equal(fs.readFileSync(ran, 'utf8'), 'run\n')
      const known = await (await fetch(`http://127.0.0.1:${acting}/api/ba-action/v1/actions`, { headers: { Authorization: 'Basic ' + btoa('board:secret') } })).json()
      assert.deepEqual(known.actions.map(a => a.history[0].by).sort(), ['alice, through board; carol, through board', 'carol, through board'])
      // Who answered is in the audit log.
      await press('Audit log')
      await page.until(`document.querySelectorAll('dialog .item').length === 3`)
      assert.match(await page.js(`document.querySelector('dialog').innerText`), /kept for 365d[^]*In memory only[^]*Run refused[^]*carol[^]*Run approved[^]*carol[^]*Approval given[^]*alice/)
      await click('Run refused', 'dialog')
      await page.until(`document.querySelector('dialog .details')?.innerText.includes('ba-action')`)
      await shot('audit')
      await fill('Action', 'run approved', 'dialog')
      await page.until(`document.querySelectorAll('dialog .item').length === 1`)
      await fill('Search', 'nobody', 'dialog')
      await page.until(`document.querySelector('dialog').innerText.includes('No change matches the filters.')`)
      await page.size(375, 800)
      assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth && document.querySelector("dialog").scrollWidth <= document.querySelector("dialog").clientWidth'), 'the audit log is too wide')
      await shot('audit-narrow')
      await page.size(1400, 900)
      await page.js(`document.querySelector('dialog [aria-label="Close"]').click()`)
      await page.until(`!document.body.innerText.includes('ActionToApprove')`) // It tells bealerted that they are over.
      children.action.kill()
      await has('The ba-action main does not answer.')
      await has('QueueStuck') // The alerts do not need it.
      children.approvals.kill()
      page.problems.splice(0, page.problems.length, ...page.problems.filter(p => !/401|NetworkError|can.t establish/.test(p)))
    },
    async 'ba-dashboard stops'() {
      await visit('')
      await has('12 alerts')
      children.board.kill()
      await has('ba-dashboard does not answer. These alerts are those of')
      await has('12 alerts')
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
  await Promise.all([page?.close(), ...Object.values(children).map(stop)])
  fs.rmSync(directory, { recursive: true, force: true })
}
