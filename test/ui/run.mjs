// Uses ba-ui in Firefox, on a real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the pages.
import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, tools } from './browser.mjs'

const program = path.resolve(process.argv[2] ?? 'bin/bealerted')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-ui-'))
const file = (name, content) => { fs.writeFileSync(path.join(directory, name), content); return path.join(directory, name) }
// A text that would run a script if a page took it as HTML.
const attack = '<img src=x onerror="document.title=1">'
const series = {
  latency: ['web1', 'web2', 'web3'].map((host, i) => ({ metric: { host, team: 'web' }, value: [1, String(0.5 + i / 4)] })),
  attack: [{ metric: { host: attack }, value: [1, '1'] }],
  many: Array.from({ length: 150 }, (_, i) => ({ metric: { n: String(i) }, value: [1, '1'] })),
}
// waves gives values that go up until now, with a hole.
function waves(form, list) {
  const from = Date.parse(form.get('start')) / 1000, to = Date.parse(form.get('end')) / 1000, values = []
  for (let at = from; at <= to; at += Number(form.get('step'))) {
    const part = (at - from) / (to - from || 1)
    if (part < 0.2 || part > 0.3) values.push([at, String(40 * part * part + 3 * Math.sin(part * 40) - 6)])
  }
  return { status: 'success', data: { resultType: 'matrix', result: list.map(({ metric }) => ({ metric, values })) } }
}
const metrics = http.createServer((request, response) => {
  let body = ''
  request.on('data', data => { body += data })
  request.on('end', () => {
    const query = new URLSearchParams(body || request.url.split('?')[1]).get('query') ?? ''
    const failed = query.startsWith('broken')
    if (!failed && request.url.includes('query_range')) {
      const answer = waves(new URLSearchParams(body), series[query.split(' ')[0]] ?? []), above = query.match(/ > (\S+)$/)
      if (above) for (const one of answer.data.result) one.values = one.values.filter(([, value]) => Number(value) > Number(above[1]))
      return response.end(JSON.stringify(answer))
    }
    response.writeHead(failed ? 422 : 200, { 'Content-Type': 'application/json' })
    response.end(JSON.stringify(failed ? { status: 'error', errorType: 'execution', error: 'too many series' }
      : { status: 'success', data: { resultType: 'vector', result: series[query.split(' ')[0]] ?? [] } }))
  })
})
await new Promise(resolve => metrics.listen(0, '127.0.0.1', resolve))
const source = `http://127.0.0.1:${metrics.address().port}`

const config = file('bealerted.yml', `datasources: [{name: metrics, type: prometheus, url: "${source}/hidden"}, {name: spare, type: victoriametrics, url: "http://127.0.0.1:1"}]\nremote_write: [{name: metrics, url: "${source}/write"}]\nrestore_from: metrics\nevaluation_interval: 1s\n`)
const rules = file('rules.yml', `groups:
  - name: api
    datasource: metrics
    rules:
      - {alert: HighLatency, expr: latency > 0, labels: {severity: page}, annotations: {summary: "{{ $labels.host }} is slow", runbook: "https://example.com/runbook", bad: "javascript:alert(1)"}}
      - {alert: Broken, expr: broken}
      - {alert: Quiet, expr: nothing}
      - {record: "a:b", expr: nothing}
  - name: other
    datasource: metrics
    rules:
      - {alert: Attack, expr: attack, annotations: {summary: '{{ $labels.host }}'}}
      - {alert: Many, expr: many}
      - {alert: Waiting, expr: attack, for: 26h30m5s}
`)
const routing = file('alertmanager.yml', `route: {receiver: team, group_by: [alertname], group_wait: 1h}
receivers: [{name: team, webhook_configs: [{url: "${source}"}]}, {name: nobody}]
`)
const children = []
async function start(...args) {
  const address = `127.0.0.1:${await freePort()}`
  const child = spawn(program, ['run', '--listen', address, ...args], { cwd: directory, stdio: ['ignore', 'ignore', 'pipe'] })
  child.stderr.on('data', data => fs.appendFileSync(path.join(directory, 'log'), data))
  children.push(child)
  for (let i = 0; i < 100; i++) {
    if (await fetch(`http://${address}/-/ready`).then(r => r.ok, () => false)) return `http://${address}`
    await sleep(50)
  }
  throw new Error('bealerted does not start: ' + fs.readFileSync(path.join(directory, 'log')))
}

// prefixed is a proxy that adds /alerts/ to the addresses of a bealerted.
async function prefixed(base) {
  const proxy = http.createServer((request, response) => {
    if (!request.url.startsWith('/alerts/')) return response.writeHead(404).end()
    const target = http.request(base + request.url.slice('/alerts'.length), { method: request.method, headers: request.headers }, answer => {
      response.writeHead(answer.statusCode, answer.headers)
      answer.pipe(response)
    })
    request.pipe(target)
  })
  await new Promise(resolve => proxy.listen(0, '127.0.0.1', resolve))
  return proxy
}

let page, click, fill, has, hasNot
const names = selector => page.js(`[...document.querySelectorAll(${JSON.stringify(selector)})].map(e => e.innerText.split('\\n')[0])`)
const figures = () => page.js(`[...document.querySelectorAll('.figure strong')].map(e => e.innerText)`)
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, name + '.png'))
let visits = 0
// The query forces to load the page, not only to change the part after #.
const visit = (base, hash) => page.go(`${base}/ba-ui/?${++visits}#/${hash}`)

try {
  page = await open() // First, to be closed if the rest fails.
  ;({ click, fill, has, hasNot } = tools(page))
  const [base, alone] = await Promise.all([start('--config', file('all.yml', fs.readFileSync(config) + 'rule_files: [rules.yml]\n' + fs.readFileSync(routing))), start('--config', config, rules)])
  for (let i = 0; i < 100 && (await (await fetch(base + '/api/v2/alerts')).json()).length < 154; i++) await sleep(50)

  // The hash of "browser-test", with the lowest cost.
  const web = file('web.yml', `basic_auth_users: {tester: "$2a$04$xWW4rNWMzGK6d.VOql4v5.3.3c4XLh/QKI9tKtVO7f8TZvbsq2qSi"}\n`)
  const locked = await start('--alertmanager-config', routing, '--storage-path', 'locked', '--web-config-file', web)

  const steps = {
    async 'rules of Kubernetes'() {
      const objects = [['good', 'latency > 0', {}], ['bad', 'latency >', { [attack]: 'x' }]].map(([name, expr, more], i) => (
        { metadata: { name, namespace: 'shop', resourceVersion: String(i + 1) }, spec: { groups: [{ name, rules: [{ alert: name, expr, ...more }] }] } }))
      const kubernetes = http.createServer((request, response) => {
        if (request.url.includes('watch=1')) return response.writeHead(200).flushHeaders()
        response.end(JSON.stringify({ metadata: { resourceVersion: '2' }, items: objects }))
      })
      await new Promise(resolve => kubernetes.listen(0, '127.0.0.1', resolve))
      try {
        const base = await start('--config', file('kubernetes.yml', `${fs.readFileSync(config)}kubernetes_rules: [{api_server: "http://127.0.0.1:${kubernetes.address().port}", datasource: metrics}]\n`))
        await visit(base, 'home')
        await has('1 PrometheusRule is invalid')
        await shot('kubernetes-home')
        await click('1 PrometheusRule is invalid')
        await has('kubernetes/shop/bad is invalid. Its rules are not evaluated.')
        await has('kubernetes/shop/good')
        await has(JSON.stringify(attack).slice(1, -1)) // As a text.
        assert.equal(await page.js("document.querySelectorAll('.notice img').length"), 0)
        await shot('kubernetes-rules')
      } finally {
        kubernetes.closeAllConnections()
        kubernetes.close()
      }
    },
    async 'with a password'() {
      assert.equal((await fetch(locked + '/ba-ui/')).status, 401)
      // The browser keeps the password of the address, and the page uses it.
      await visit(locked.replace('//', '//tester:browser-test@'), 'silences')
      await has('No silence')
      await visit(locked, 'status')
      await has('Configuration loaded')
    },
    async 'alerts: groups, details, no HTML'() {
      // The links of the notifications have no /ba-ui/.
      await page.go(base + '/#/alerts?receiver=team')
      await has('Alerts/groups: 154 / 3')
      assert.equal(await page.js('location.hash'), '#/alerts?receiver=team')
      assert.equal(await page.js('location.pathname'), '/ba-ui/')
      await click('alertname: Attack')
      await click('Attack', '.items')
      await has('Active since')
      await has(attack)
      assert.equal(await page.js('document.title'), 'Alerts - ba-ui')
      assert.equal(await page.js('document.querySelector("footer").lastElementChild.innerText'), execFileSync(program, ['--version'], { encoding: 'utf8' }).trim())
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      await click('alertname: HighLatency')
      await click('web2 is slow')
      const links = await page.js('[...document.querySelectorAll("main dd a")].map(a => a.getAttribute("href"))')
      assert(links.includes('https://example.com/runbook'))
      assert(!links.some(l => l.startsWith('javascript')))
      assert.equal(await page.js(`[...document.querySelectorAll('.item.open .actions a.filled')].map(a => a.innerText + ' ' + a.href).join()`), 'Runbook https://example.com/runbook')
      await shot('alerts')
    },
    async 'alerts: graph'() {
      await visit(base, 'alerts?receiver=team')
      await click('alertname: HighLatency')
      await click('web2 is slow')
      await click('Graph', '.item.open')
      await has('Fires if > 0')
      await has('One value every')
      assert.equal(await page.js('document.querySelectorAll(".graph path.line").length'), 2) // With the legend.
      assert.deepEqual(await names('.graph pre'), ['latency'])
      await page.js('document.querySelector(".point").focus()')
      const points = await page.js('document.querySelectorAll(".point").length')
      await page.js(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }))`)
      assert.equal(await page.js('document.activeElement.dataset.key'), 'point ' + (points - 1))
      await shot('graph')
      await page.js(`(s => { s.value = '6h'; s.dispatchEvent(new Event('change', { bubbles: true })) })(document.querySelector('.graph select'))`)
      await page.until(`document.querySelectorAll('.point').length > ${points}`)
      await shot('graph-6h')
      await click('Graph', '.item.open')
      assert.equal(await page.js('document.querySelectorAll(".graph").length'), 0)
      // Its data source does not answer.
      const down = await start('--config', file('down.yml', `datasources: [{name: metrics, type: prometheus, url: "${source}"}]\nevaluation_interval: 1s\n`), '--alertmanager-config', routing, '--storage-path', 'down', file('down-rules.yml', 'groups: [{name: g, rules: [{alert: Gone, expr: broken > 1}]}]\n'))
      const labels = { alertname: 'Gone', alertgroup: 'g' }
      await fetch(down + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify([{ labels, startsAt: new Date(Date.now() - 7200000).toISOString(), endsAt: new Date(Date.now() - 3600000).toISOString() }, { labels: { alertname: 'Elsewhere' }, startsAt: new Date(Date.now() - 60000).toISOString() }]) })
      await visit(down, 'history')
      await click('Elsewhere', 'main')
      await hasNot('Graph')
      await click('Elsewhere', 'main')
      await click('Gone', 'main')
      await click('Graph', '.item.open')
      await has('No graph: data source "metrics"')
      await has('too many series')
      await shot('graph-error')
    },
    async 'alerts: long lists'() {
      await visit(base, 'alerts?filter=alertname%3D%22Many%22')
      await has('Alerts/groups: 150 / 1')
      await click('alertname: Many')
      assert.equal((await names('.item')).length, 100)
      await click('Show more (50)')
      assert.equal((await names('.item')).length, 150)
    },
    async 'alerts: filters'() {
      await visit(base, 'alerts?filter=%7Bhost%3D~%22web%5B12%5D%22%7D&receiver=team&silenced=false')
      await has('Alerts/groups: 2 / 1')
      for (const [filter, want] of [['host="web1"', '1 / 1'], ['team!="web"', '151 / 2'], ['alertname!~"Many|Attack"', '3 / 1'], ['web3 is slow', '1 / 1'], ['severity=page, host=web1', '1 / 1'], ['', '154 / 3']]) {
        await fill('Filter', filter)
        await has('Alerts/groups: ' + want)
      }
      await fill('Filter', 'host=~"("')
      await has('Invalid filter')
      await fill('Filter', 'nothing-like-this')
      await has('No alert matches the filters.')
      assert.match(await page.js('location.hash'), /filter=nothing-like-this/)
    },
    async 'alerts: opened lines and focus stay after a refresh'() {
      await visit(base, 'alerts')
      await has('alertname: HighLatency')
      await page.js('[...document.querySelectorAll(".fold")].find(e => e.innerText.includes("HighLatency")).focus()')
      await click('alertname: HighLatency')
      await page.js(`(window.before = document.querySelector('.fold'), document.querySelector('[aria-label="Refresh now"]').click())`)
      await fetch(base + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '[{"labels":{"alertname":"New"},"generatorURL":"https://example.com/source"},{"labels":{"alertname":"New","bad":"yes"},"generatorURL":"javascript:alert(1)"}]' })
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      await has('alertname: New')
      assert.equal((await names('.item')).length, 3)
      assert.match(await page.js('document.activeElement.dataset.key ?? ""'), /HighLatency/)
      // A button of an opened line has no key: it is found again by its place.
      await click('web2 is slow')
      await page.js('[...document.querySelectorAll(".details .button")].find(e => e.innerText.includes("Silence")).focus()')
      await page.js('window.focused = document.activeElement')
      await fetch(base + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '[{"labels":{"alertname":"New","again":"yes"},"endsAt":"' + new Date(Date.now() + 3000).toISOString() + '"}]' })
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      await page.until('!window.focused.isConnected')
      assert.equal(await page.js('document.activeElement.innerText.trim()'), 'Silence')
      await new Promise(resolve => setTimeout(resolve, 3000))
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      // Its group is closed, and only shows how many alerts it has. A slow answer would replace what is clicked next.
      await page.until(`[...document.querySelectorAll('.fold')].some(e => /alertname: New[^]*firing: 2/.test(e.innerText))`)
      await click('web2 is slow')
      await click('alertname: New')
      await page.js('[...document.querySelectorAll(".item .fold")].slice(-2).map(e => e.dataset.key).forEach(key => [...document.querySelectorAll(".fold")].find(e => e.dataset.key === key).click())')
      await has('javascript:alert(1)') // As a text.
      const sources = await page.js('[...document.querySelectorAll("main dd a")].map(a => a.getAttribute("href"))')
      assert.deepEqual(sources, ['https://example.com/source'])
    },
    async 'silences: create from an alert, edit, end, create again'() {
      await visit(base, 'alerts')
      await has('alertname: HighLatency')
      await click('alertname: HighLatency')
      await click('web2 is slow')
      await click('Silence', '.details')
      assert.equal((await names('dialog .matcher')).length, 5)
      await click('Preview', 'dialog')
      await has('1 current alert matches')
      await page.js(`(() => { const e = document.querySelector('dialog .label-value'); window.value = e.value; e.value = 'Other'; e.dispatchEvent(new Event('input', { bubbles: true })) })()`)
      await hasNot('1 current alert matches')
      await page.js(`(document.querySelector('dialog .label-value').value = window.value, 1)`)
      await fill('Created by', 'alex', 'dialog')
      await fill('Comment', 'Maintenance ' + attack, 'dialog')
      await shot('silence')
      await click('Create', 'dialog')
      await has('The silence is created.')
      await has('silenced: 1')
      const [created] = await (await fetch(base + '/api/v2/silences')).json()
      const hours = (new Date(created.endsAt) - new Date(created.startsAt)) / 3600000
      assert(Math.abs(hours - 2) < 0.01, `lasts ${hours}h`)
      await fill('State', 'silenced')
      await has('Alerts/groups: 1 / 1')

      await visit(base, 'silences/' + created.id)
      await has('1 current alert matches')
      await shot('silences')
      await click('Edit')
      await click('1d', 'dialog')
      await click('Save', 'dialog')
      await has('The silence is changed.')
      // At the start of a minute the remaining time can still round to a full day.
      await page.until('/ends in (23h|1d)/.test(document.body.innerText)')
      const [edited] = await (await fetch(base + '/api/v2/silences')).json()
      assert.equal(edited.id, created.id)
      assert.equal(edited.startsAt, created.startsAt)
      const startMinute = Math.floor(Date.parse(created.startsAt) / 60000)
      assert.equal(Date.parse(edited.endsAt), (startMinute + 1440) * 60000)
      assert.deepEqual(edited.matchers, created.matchers)
      await click('End now')
      await click('End now', 'dialog')
      await has('ended 0s ago')
      await click('Create again')
      assert.equal(await page.js('document.querySelector("dialog textarea").value'), 'Maintenance ' + attack)
      await click('Cancel', 'dialog')
    },
    async 'silences: recurring'() {
      const tick = day => page.js(`[...document.querySelectorAll('dialog .targets label')].find(e => e.innerText === '${day}').click()`)
      // In 2 and 4 days, in the order of the form: its period of today may have started.
      const days = [2, 4].map(n => (new Date().getUTCDay() + n) % 7).sort((a, b) => (a || 7) - (b || 7))
      const chosen = days.map(day => ['Sunday', 'Monday', 'Tuesday', 'Wednesday', 'Thursday', 'Friday', 'Saturday'][day])
      await visit(base, 'silences')
      await has('New recurring silence')
      await click('New recurring silence')
      await fill('Label', 'backup', 'dialog .matcher')
      await fill('Value', attack, 'dialog .matcher')
      await fill('Time zone', 'Europe/Paris', 'dialog')
      await fill('Created by', 'alex', 'dialog')
      await fill('Comment', 'Weekly backup', 'dialog')
      await tick('Sunday') // Without any day.
      await click('Create', 'dialog')
      await has('Choose at least one day')
      for (const day of chosen) await tick(day)
      await shot('recurring-form')
      await click('Create', 'dialog')
      await has('The recurring silence is created.')
      await has(`Every ${chosen.join(', ')} at 02:00, for 2h (Europe/Paris)`)
      await has('next: ')
      const list = async () => (await fetch(base + '/api/bealerted/v1/recurring-silences')).json()
      const [created] = await list()
      assert.equal(created.schedule, `0 2 * * ${days}`)
      // Its period is an ordinary silence, that can be ended alone.
      const [period] = await (await fetch(base + '/api/v2/silences?expired=false')).json()
      assert.deepEqual([period.id, period.comment, period.status.state], [created.silences[0], 'Weekly backup', 'pending'])
      await click(chosen.join(', '), 'main')
      await shot('recurring')
      await click('Edit', '.items')
      await page.until('document.querySelector("dialog")')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('dialog .targets input')].filter(e => e.checked).map(e => e.parentElement.innerText)`), chosen)
      await fill('Repeat', 'cron', 'dialog')
      await fill('Cron expression', 'x', 'dialog')
      await click('Save', 'dialog')
      await has('invalid schedule')
      await fill('Repeat', 'month', 'dialog')
      await fill('Day of the month', '31', 'dialog')
      await fill('Duration', '1d', 'dialog')
      await click('Save', 'dialog')
      await has('On day 31 of every month at 02:00, for 1d (Europe/Paris)')
      assert.equal((await list())[0].id, created.id)
      // The silence of the current period is ended: the page must not tell that it is active.
      await fetch(base + '/api/bealerted/v1/recurring-silences', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ...created, schedule: '0 0 * * *', duration: '1d' }) })
      await page.until(`(document.querySelector('[aria-label="Refresh now"]').click(), document.body.innerText.includes('now, until'))`)
      const [current] = (await list())[0].silences
      await fetch(base + '/api/v2/silence/' + current, { method: 'DELETE' })
      await page.until(`(document.querySelector('[aria-label="Refresh now"]').click(), document.body.innerText.includes('ended, for this period'))`)
      await click('Stop', '.items')
      await click('Stop', 'dialog')
      await has('The silence does not come back anymore.')
      await hasNot('Every day at')
      assert.deepEqual(await list(), [])
    },
    async 'silences: link of Alertmanager, refused silence'() {
      await visit(base, 'silences/new?filter=%7Balertname%3D%22A%22%2C%20host%21~%22a%5C%5C.b%22%7D&comment=Why')
      await page.until('document.querySelectorAll("dialog .matcher").length === 2')
      assert.deepEqual(await page.js('[...document.querySelectorAll("dialog .matcher input, dialog .matcher select")].map(e => e.value)'), ['alertname', '=', 'A', 'host', '!~', 'a\\.b'])
      assert.equal(await page.js('document.querySelector("dialog textarea").value'), 'Why')
      await page.js('(document.querySelectorAll("dialog .label-value")[1].value = "(", 1)')
      await fill('Created by', 'alex', 'dialog')
      await click('Create', 'dialog')
      await page.until('document.querySelector("dialog .failure").textContent !== ""')
      assert.equal(await page.js('document.querySelector("dialog [type=submit]").disabled'), false)
    },
    async 'silences: a value with a line break'() {
      const send = (path, body) => fetch(base + '/api/v2/' + path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
      await send('alerts', [{ labels: { alertname: 'Slow', query: 'SELECT 1\nFROM t' }, endsAt: new Date(Date.now() + 60000) }])
      await visit(base, 'alerts?filter=alertname%3DSlow')
      await click('alertname: Slow')
      await click('query: SELECT 1')
      await click('Silence', '.details')
      await fill('Created by', 'alex', 'dialog')
      await fill('Comment', 'x', 'dialog')
      await click('Create', 'dialog')
      await has('The silence is created.')
      const [slow] = await (await fetch(base + '/api/v2/alerts?filter=alertname%3DSlow')).json()
      assert.equal(slow.status.silencedBy.length, 1)
      await fetch(base + '/api/v2/silence/' + slow.status.silencedBy[0], { method: 'DELETE' })
      await send('alerts', [{ labels: slow.labels, startsAt: slow.startsAt, endsAt: new Date() }])
    },
    async 'rules: states, filters and links'() {
      await visit(base, 'rules')
      await has('Rules/groups: 7 / 2')
      await click('api')
      await click('Broken')
      await has('too many series')
      await click('HighLatency')
      await has('{{ $labels.host }} is slow')
      assert.equal((await names('tbody tr')).length, 3)
      await shot('rules')
      for (const [label, value, want] of [['State', 'error', '1 / 1'], ['State', 'pending', '1 / 1'], ['State', 'firing', '3 / 2'], ['State', '', '7 / 2'], ['Rule type', 'recording', '1 / 1'], ['Rule type', '', '7 / 2'], ['Search', 'LATENCY', '1 / 1']]) {
        await fill(label, value)
        await has('Rules/groups: ' + want)
      }
      await visit(base, 'rules?group=api&rule=Quiet')
      await has('Rules/groups: 1 / 1')
      await has('Last evaluation')
      await click('Show all the rules')
      await has('Rules/groups: 7 / 2')
    },
    async 'rules: missing data'() {
      // bealerted needs several minutes to find it: only the answers are changed here.
      await page.js(`void (() => {
        const real = window.fetch
        window.fetch = async (url, options) => {
          const response = await real(url, options)
          if (!/api\\/v1\\/rules|ui\\/v1\\/home/.test(url)) return response
          const body = await response.json()
          for (const r of body.data?.groups.flatMap(g => g.rules) ?? []) if (r.name === 'Quiet') r.missingData = ['http_requests_total{job="shop",code=~"5.."}', ${JSON.stringify(attack)}]
          if (body.rules) body.rules.missingData = 1
          return new Response(JSON.stringify(body), { status: response.status, headers: response.headers })
        }
        window.realFetch = real
      })()`)
      await click('Home', 'nav')
      await has('1 rule no longer finds its data and does nothing.')
      await shot('home-missing-data')
      await click('1 rule no longer finds its data')
      await has('Rules/groups: 1 / 1')
      await has('missing data: 1')
      await click('api')
      await click('Quiet')
      await has('http_requests_total{job="shop",code=~"5.."}')
      await has(attack)
      await has('its exporter is stopped')
      await shot('rules-missing-data')
      await page.size(320, 760)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'cut')
      await page.size(1200, 800)
      await page.js('void (window.fetch = window.realFetch)')
    },
    async 'data sources: states, filters and links'() {
      await visit(base, 'sources')
      await has('Up: 1 / 2')
      await has('connection refused')
      await click('metrics', 'main')
      await has('Up since')
      await has('too many series')
      await has('7 rules in 2 groups')
      assert.equal(await page.js('document.body.innerText.includes("hidden")'), false)
      await shot('sources')
      for (const [label, value, want] of [['State', 'down', '0 / 1'], ['State', 'up', '1 / 1'], ['State', '', '1 / 2'], ['Type', 'victorialogs', '0 / 0'], ['Type', '', '1 / 2'], ['Search', 'REFUSED', '0 / 1'], ['Search', '', '1 / 2']]) {
        await fill(label, value)
        await page.until(`document.querySelector('.totals').innerText.startsWith(${JSON.stringify('Up: ' + want)})`)
      }
      await click('7 rules in 2 groups')
      await has('Only the data source metrics')
      await has('Rules/groups: 7 / 2')
      await click('api', 'main')
      await click('metrics', '.items')
      await has('Only the data source metrics')
      await has('Up since')
      await visit(base, 'rules?datasource=spare')
      await has('No rule matches the filters.')
    },
    async 'history: pages and filters'() {
      const now = Date.now(), at = minutes => new Date(now - minutes * 60000).toISOString()
      const send = list => fetch(past + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(list) })
      const alert = (name, start, end, more = {}) => ({ labels: { alertname: name, team: 'web', ...more }, annotations: { summary: name + ' on ' + attack }, startsAt: at(start), ...(end !== undefined && { endsAt: at(end) }) })
      const past = await start('--alertmanager-config', routing, '--storage-path', 'past')
      await visit(past, 'history')
      await has('No alert yet.')
      await has('An alert is kept for 90d after its end.')
      await send([...Array.from({ length: 120 }, (_, i) => alert(`Past${i}`, 3000 - i, 2990.5 - i)), alert('Disk', 90, 30, { team: 'db' }), alert('Now', 5)])
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      await page.until(`document.querySelectorAll('.item').length === 50`)
      const list = await names('.item')
      assert.deepEqual([list[0], list[1], list[2]], ['Now', 'Disk', 'Past119'])
      await click('Disk', 'main')
      await has('for 1h')
      await has(attack)
      await shot('history')
      // A page has its own request, and the filters go to the server.
      await click('Older', '.pager')
      await has('Past71')
      await hasNot('Past72')
      assert.equal(await page.js('document.activeElement.id'), 'main')
      await click('Older', '.pager')
      await has('Past0')
      assert.equal((await names('.item')).length, 22)
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.pager button')].map(b => b.disabled)`), [false, false, true])
      await shot('history-last')
      await click('Newer', '.pager')
      await has('Past71')
      await click('Newest', '.pager')
      await has('Disk')
      await click('Older', '.pager')
      await has('Past71')
      await fill('Filter', 'team="db"')
      await page.until(`document.querySelectorAll('.item').length === 1`)
      assert.deepEqual(await names('.item'), ['Disk'])
      assert.equal(await page.js('location.hash.includes("cursor")'), false)
      await fill('Filter', 'past1 alertname=~".*7"')
      await page.until(`document.querySelectorAll('.item').length === 3`) // 17, 107 and 117.
      await fill('Filter', 'team=~"("')
      await has('invalid filter')
      await fill('Filter', '')
      await fill('State', 'firing')
      await page.until(`document.querySelectorAll('.item').length === 1`)
      await fill('State', '')
      await fill('Period', '24h')
      await page.until(`document.querySelectorAll('.item').length === 2`)
      await fill('Period', 'custom')
      assert.equal((await names('.toolbar .field')).length, 5)
      await page.js(`(() => {
        const to = [...document.querySelectorAll('.toolbar .field')].find(e => e.firstChild.textContent === 'To').children[1]
        to.value = ${JSON.stringify(new Date(now - 60 * 60000 - new Date().getTimezoneOffset() * 60000).toISOString().slice(0, 16))}
        to.dispatchEvent(new Event('change'))
      })()`)
      await page.until(`document.querySelectorAll('.item').length === 1`)
      assert.deepEqual(await names('.item'), ['Disk'])
      await shot('history-custom')
      const hash = await page.js('location.hash.slice(2)')
      await visit(past, hash) // The address has the filters.
      await has('Disk')
      assert.equal((await names('.item')).length, 1)
      await click('Disk', 'main')
      await click('team: db', 'main')
      await page.until(`document.querySelector('input[type=search]').value === 'team="db"'`)
    },
    async 'audit log'() {
      const log = await start('--alertmanager-config', routing, '--storage-path', 'audit')
      const send = async (path, body, method = 'POST') => {
        const response = await fetch(log + path, { method, headers: { 'Content-Type': 'application/json' }, ...(body && { body: JSON.stringify(body) }) })
        assert.equal(response.status, 200)
        return response.text()
      }
      await visit(log, 'status')
      await click('What people changed', 'main')
      await has('No change yet.')
      await has('What people change is kept for 365d.')
      assert.equal((await names('nav a')).includes('Audit log'), false)
      assert.deepEqual(await names('nav a[aria-current]'), ['Status'])
      const silence = (host, createdBy, more = {}) => ({ matchers: [{ name: 'host', value: host, isRegex: false }], startsAt: '2099-01-01T00:00:00Z', endsAt: '2100-01-01T00:00:00Z', createdBy, comment: 'work on ' + attack, ...more })
      const { silenceID: id } = JSON.parse(await send('/api/v2/silences', silence('web1', 'alice')))
      await send('/api/v2/silences', silence('web1', 'bob', { id, endsAt: '2100-02-01T00:00:00Z' }))
      await send('/api/v2/silence/' + id, undefined, 'DELETE')
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      await page.until(`document.querySelectorAll('.item').length === 3`)
      await has('alice (not checked)')
      await click('Silence changed', 'main')
      await has('Previous end')
      await has(attack)
      await shot('audit')
      await fill('Action', 'silence ended')
      await page.until(`document.querySelectorAll('.item').length === 1`)
      await fill('Action', '')
      await fill('Search', 'WEB1 Alice')
      await page.until(`document.querySelectorAll('.item').length === 1`)
      assert.deepEqual(await page.js(`location.hash.includes('search=WEB1')`), true)
      await fill('Search', 'nobody')
      await has('No change matches the filters.')
      for (let i = 0; i < 60; i++) await send('/api/v2/silences', silence('many' + i, 'carol'))
      await visit(log, 'audit')
      await page.until(`document.querySelectorAll('.item').length === 50`)
      await click('Older', '.pager')
      await page.until(`document.querySelectorAll('.item').length === 13`)
      await click('Newer', '.pager')
      await page.until(`document.querySelectorAll('.item').length === 50`)
      await fill('Period', 'custom')
      assert.equal((await names('.toolbar .field')).length, 5)
    },
    async 'home: figures, days, receivers and sources'() {
      const day = 86400000, now = Date.now()
      const home = await start('--history-retention', '400d', '--storage-path', 'home', '--alertmanager-config', file('home-routing.yml', `route:
  {receiver: team-web, group_wait: 1ms, group_interval: 1s, routes: [{matchers: [team="db"], receiver: team-db}, {matchers: [team="none"], receiver: nobody}]}
receivers: [{name: team-web, webhook_configs: [{url: "${source}"}, {url: "${source}/2"}]}, {name: team-db, webhook_configs: [{url: "${source}"}, {url: "http://a/{{ index .Alerts 9 }}"}]}, {name: nobody}]
`), '--config', file('home.yml', `datasources: [{name: metrics, type: prometheus, url: "${source}"}, {name: spare, type: prometheus, url: "${source}"}, {name: unused, type: prometheus, url: "${source}"}]\nremote_write: [{name: metrics, url: "${source}/write"}]\nrestore_from: metrics\nevaluation_interval: 1s\n`),
      file('home-rules.yml', `groups:
  - {name: a, datasource: metrics, rules: [{alert: Latency, expr: latency > 0, labels: {level: high}}, {alert: Quiet, expr: nothing}, {alert: Quiet2, expr: nothing}]}
  - {name: b, datasource: spare, rules: [{alert: Attack, expr: attack, labels: {level: Critical}}]}
`))
      const send = list => fetch(home + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(list) })
      const alert = (name, start, end, team) => ({ labels: { alertname: name, team }, startsAt: new Date(now - start).toISOString(), ...(end !== undefined && { endsAt: new Date(now - end).toISOString() }) })
      await send([...Array.from({ length: 300 }, (_, i) => alert(`Past${i}`, Math.floor((i * i) % 320) * day + 2000, Math.floor((i * i) % 320) * day + 1000, 'none')), alert('Disk', 5000, undefined, 'db'), alert('Disk2', 5000, undefined, 'db'), alert('Lonely', 5000, undefined, 'none')])
      const answer = async () => (await fetch(home + '/api/ui/v1/home?zone=UTC')).json()
      for (let i = 0; i < 100; i++) {
        const { activity } = await answer()
        if (activity.receivers[0]?.alerts === 4 && activity.receivers[1].alerts === 2) break
        await sleep(100)
      }
      await fetch(home + '/api/v2/silences', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ matchers: [{ name: 'alertname', value: 'Disk', isRegex: false }], startsAt: new Date(now).toISOString(), endsAt: new Date(now + day).toISOString(), createdBy: 'alex', comment: 'x' }) })
      await page.go(home + '/ba-ui/') // The first page.
      await has('without silence / in total')
      assert.equal(await page.js('document.title'), 'Home - ba-ui')
      assert.deepEqual(await figures(), ['6 / 7', '2 / 4', '1', '3', '0', '0'])
      assert.deepEqual(await names('.level'), ['Critical', 'High', 'Medium', 'Low'])
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.bars:not(.notifications) li')].map(e => e.innerText.split(/\\s+/).join(' '))`), ['team-web 4', 'team-db 2', 'nobody 0'])
      assert.deepEqual(await names('.notifications li'), ['team-web', 'team-db'])
      assert.match(await page.js(`document.querySelectorAll('.notifications li')[1].innerText`), /\d+ \+ \d+ lost/)
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.notifications li')].map(e => [...e.querySelectorAll('.bar')].map(b => b.className))`), [['bar sent'], ['bar sent', 'bar lost']])
      assert.deepEqual(await names('.card h2'), ['Alerts by day', 'Alerts sent by receiver', 'Notifications by receiver', 'Firing alerts by data source', 'Rules by data source'])
      const rows = () => page.js(`[...document.querySelectorAll('.pie')].map(p => [...p.querySelectorAll('tr')].map(e => e.innerText.trim().split(/\\s+/).join(' ')))`)
      assert.deepEqual(await rows(), [['metrics 3 75%', 'spare 1 25%', 'unused 0 0%'], ['metrics 3 75%', 'spare 1 25%', 'unused 0 0%']])
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.pie')].map(p => p.querySelectorAll('.slice').length)`), [2, 2])
      assert.equal(await page.js(`document.querySelectorAll('.day').length`), 90)
      await shot('home')
      // The keyboard gives the values too.
      await page.js(`(document.querySelector('.day[tabindex="0"]').focus({ focusVisible: true }), document.activeElement.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowUp', bubbles: true })))`)
      assert.equal(await page.js(`[...document.querySelectorAll('.day')].indexOf(document.activeElement)`), 88)
      await page.js(`document.querySelector('.bars li').dispatchEvent(new PointerEvent('pointermove', { clientX: 5, clientY: 5 }))`)
      assert.equal(await page.js(`document.querySelector('.tip').innerText.split(/\\s+/).join(' ')`), '4 alerts team-web')
      await page.js(`(s => { s.value = '365'; s.dispatchEvent(new Event('change')) })(document.querySelector('.card-head select'))`)
      await page.until(`document.querySelectorAll('.day').length === 365`)
      await has('307 alerts started')
      await hasNot('true')
      await shot('home-year')
      await page.js(`document.querySelector('[aria-label="Settings"]').click()`)
      await fill('Theme', 'dark', 'dialog')
      await click('', 'dialog .dialog-title')
      await shot('home-dark')
      await page.size(380, 1500)
      await visit(home, 'home')
      await has('Rules by data source')
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'wider than the screen')
      await page.until(`document.querySelector('.scroll').scrollLeft > 0`) // The last days are visible.
      await shot('home-narrow')
      await page.size(1400, 900)
      await page.js('localStorage.clear()')
      // The links give the same alerts.
      await page.js(`document.querySelector('.level.high').click()`)
      await has('Alerts/groups: 3 / 1')
      await visit(home, 'home')
      await has('Rules by data source')
      await click('spare', '.pie')
      await has('Rules/groups: 1 / 1')
      await visit(home, 'home')
      await has('Alerts by day')
      await page.js(`document.querySelector('.day[tabindex="0"]').dispatchEvent(new MouseEvent('click', { bubbles: true, cancelable: true }))`)
      await has('Disk2')
      assert.match(await page.js('location.hash'), /period=custom&from=.*T.*&to=/)
      await page.js(`document.querySelector('.logo').click()`)
      await has('Alerts by day')
    },
    async 'home: many data sources'() {
      const list = Array.from({ length: 10 }, (_, i) => `s${i}`)
      const many = await start('--history-retention', '0', '--config', file('many.yml', `datasources: [${list.map(name => `{name: ${name}, type: prometheus, url: "${source}"}`)}]\n`),
        file('many-rules.yml', 'groups:\n' + list.map(name => `  - {name: ${name}, datasource: ${name}, rules: [{alert: Quiet, expr: nothing}]}\n`).join('')))
      await visit(many, 'home')
      await has('No alert of a rule fires.')
      // Seven have their color, and the others share a slice.
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.pie')].map(p => [p.querySelectorAll('.slice').length, p.querySelectorAll('tr').length])`), [[0, 10], [8, 10]])
      assert.equal(await page.js(`document.querySelector('.slice.series-other').getAttribute('aria-label')`), 'Other data sources: 3 (30%)')
      assert.deepEqual(await names('.card h2'), ['Firing alerts by data source', 'Rules by data source'])
      await shot('home-sources')
    },
    async 'noisy alerts: lists and suggestions'() {
      const now = Date.now(), at = minutes => new Date(now - minutes * 60000).toISOString()
      const noisy = await start('--alertmanager-config', routing, '--storage-path', 'noisy', '--config', file('noisy.yml', `datasources: [{name: metrics, type: prometheus, url: "${source}"}]\n`), file('noisy-rules.yml', 'groups: [{name: g, rules: [{alert: Blip, expr: nothing, for: 1m}]}]\n'))
      const send = list => fetch(noisy + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(list) })
      await visit(noisy, 'noisy')
      await has('No alert starts often.')
      await has('No alert has been firing for 7 days.')
      const alert = (name, instance, start, end) => ({ labels: { alertname: name, instance }, startsAt: at(start), ...(end !== undefined && { endsAt: at(end) }) })
      for (let i = 0; i < 8; i++) await send([alert('Blip', 'web-1', 900 - i * 100, 897 - i * 100), alert('Load', 'web-' + i % 4, 890 - i * 100, 850 - i * 100)])
      await send([alert('Forgotten', attack, 20 * 1440), alert('Once', 'web-1', 50, 10)])
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      await page.until(`document.querySelectorAll('.item').length === 4`)
      assert.deepEqual(await names('.item'), ['Blip', 'Load', 'Blip', 'Forgotten'])
      await has('Make “for” 5m longer (now 1m): none of the 8 alerts would have fired.')
      await has('for 20d')
      await shot('noisy')
      await click('Load', 'main')
      await has('8, 0 of them lasted 5 minutes or less')
      await has('40m')
      await click('Forgotten', 'main')
      await has(attack)
      await shot('noisy-open')
      await click('History', '.item.open')
      await has('for 40m')
      await visit(noisy, 'noisy')
      await click('Blip', 'main')
      await click('Rule', '.item.open')
      await has('Only the rule Blip')
    },
    async 'related alerts: what they have in common, and none is hidden'() {
      const inhibits = file('inhibits.yml', `route: {receiver: team, group_by: [alertname], group_wait: 1h}
inhibit_rules: [{source_matchers: [alertname="HostDown"], target_matchers: [alertname="HostSlow"], equal: [host]}]
receivers: [{name: team}]
`)
      const related = await start('--alertmanager-config', inhibits, '--storage-path', '')
      const send = list => fetch(related + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(list) })
      const now = Date.now() // The same for all: a millisecond more would make another minute.
      const alert = (alertname, more, minutes) => ({ labels: { alertname, ...more }, startsAt: new Date(now - minutes * 60000).toISOString() })
      await send([alert('HostSlow', { host: 'db-1' }, 9), alert('HostDown', { host: 'db-1' }, 8), ...['Postgres', 'Backup', 'Replication'].map(name => alert(name, { instance: 'db-1:9187', team: 'data' }, 6)), alert('Strange', { note: attack }, 7)])
      await visit(related, 'alerts')
      await has('6 / 6')
      await fill('Group by', 'related')
      await has('These 5 alerts started within 3m and have instance="db-1:9187" or host="db-1", of the 6 that started then.')
      assert.equal(await page.js('location.hash'), '#/alerts?group=related')
      assert.deepEqual(await names('main .block .name'), ['db-1', 'Other alerts'])
      await click('db-1', 'main')
      await has('Look at this one first. It mutes another one, by an inhibition rule.')
      assert.deepEqual(await names('.item .name'), ['HostDown', 'HostSlow', 'Backup', 'Postgres', 'Replication'])
      await shot('related')
      await click('HostSlow', 'main')
      await has('host="db-1", and inhibited by HostDown')
      await click('Other alerts', 'main')
      await click('Strange', 'main')
      await has(attack)
      // A filter tells how many alerts it hides.
      await fill('Filter', 'team=data')
      await has('3 of 5 alerts')
      await hasNot('Other alerts')
      await fill('Filter', 'Strange')
      await has('Nothing relates these alerts to each other.')
      await has('Strange')
      await fill('Filter', '')
      await page.size(320, 800)
      assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'))
      await shot('related-narrow')
      await page.size(1400, 900)
      await fill('Group by', '')
      await has('alertname: Postgres')
      // Without routes, the alerts are those of the rules.
      await visit(alone, 'alerts?group=related')
      await has('Nothing relates these alerts to each other.')
      await fill('Filter', 'HighLatency')
      await has('web1 is slow')
    },
    async 'objectives: what is left of the error budgets'() {
      await visit(base, 'objectives')
      await has('Firing alerts by data source') // Without any, there is no such page.
      const id = name => ({ sloth_id: 'shop-' + name, sloth_service: 'shop', sloth_slo: name, team: 'web' })
      const left = { orders: 0.72, search: -0.4, pages: 0.9996, login: 0.0004 }, rate = { orders: 0.35, search: 21, pages: 0 }
      const vector = list => list.map(([metric, value]) => ({ metric, value: [Date.now() / 1000, String(value)] }))
      const store = http.createServer((request, response) => {
        let body = ''
        request.on('data', data => { body += data })
        request.on('end', () => {
          const query = new URLSearchParams(body).get('query') ?? ''
          let result = []
          if (query.startsWith('slo:period_error_budget_remaining:ratio{sloth_id=~')) result = vector([...Object.entries(left).map(([name, n]) => [id(name), n]), [{ ...id('api'), region: attack }, 0.1], [{ ...id('api'), region: 'us' }, 0.8]])
          else if (query.startsWith('slo:current_burn_rate:ratio{sloth_id=~')) result = vector(Object.entries(rate).map(([name, n]) => [id(name), n]))
          else if (query.startsWith('count_over_time(')) result = vector(Object.keys(left).map(name => [id(name), name === 'orders' ? 864000 : 2592000]))
          else if (query.startsWith('(\n') && query.includes('shop-search') && query.includes('14.4')) result = vector([[id('search'), 1]])
          else if (query.startsWith('sum(broken')) return response.writeHead(422).end('{"status":"error","errorType":"execution","error":"too many series"}')
          response.end(JSON.stringify({ status: 'success', data: { resultType: 'vector', result } }))
        })
      })
      await new Promise(resolve => store.listen(0, '127.0.0.1', resolve))
      try {
        const address = `http://127.0.0.1:${store.address().port}`
        const slo = (name, objective, more = '') => `  - {name: ${name}, objective: ${objective}, ${more} sli: {events: {error_query: 'sum(rate(bad{slo="${name}"}[{{.window}}]))', total_query: 'sum(rate(all{slo="${name}"}[{{.window}}]))'}}, alerting: {name: ${name}Fails}}\n`
        const file1 = file('objectives.yml', `version: prometheus/v1\nservice: shop\nlabels: {team: web}\nslos:\n${slo('orders', 99.95, `description: ${JSON.stringify(attack)},`)}${slo('search', 99)}${slo('pages', 99.9)}${slo('login', 99.9)}${slo('api', 99.5)}${slo('nothing', 99.9)}`)
        const base = await start('--config', file('objectives-config.yml', `datasources: [{name: metrics, type: prometheus, url: "${address}"}]\nremote_write: [{name: metrics, url: "${address}/write"}]\nevaluation_interval: 1s\n`), file1)
        for (let i = 0; i < 100 && !(await (await fetch(base + '/api/v1/alerts')).text()).includes('searchFails'); i++) await sleep(50)
        for (let i = 0; i < 100 && !(await (await fetch(base + '/api/bealerted/v1/objectives')).text()).includes('find nothing'); i++) await sleep(50)
        await visit(base, 'objectives')
        await has('The error budget of 1 objective is not known.')
        assert.deepEqual(await names('.item .name'), ['shop: search', 'shop: login', 'shop: api', 'shop: orders', 'shop: pages', 'shop: nothing'])
        assert.deepEqual(await page.js(`[...document.querySelectorAll('.item .fold .badge:last-of-type')].map(e => e.innerText)`), ['missed', 'less than 0.1% left', '10% left', '72% left', '99.9% left', 'not known'])
        await has('urgent: firing')
        await shot('objectives')
        await click('shop: search', 'main')
        await has('Nothing: 1.4 times the budget was used')
        await has('21 times the budget in 30 days, at this pace')
        await click('shop: orders', 'main')
        await has(attack) // As a text.
        await has('0.05% of errors, or 21m 36s of complete outage in 30 days')
        await has('72%, or 15m 33s of complete outage')
        await has('33.3% of the 30 days')
        await click('shop: api', 'main')
        await click('shop: nothing', 'main')
        await has('the queries find nothing in the last 5 minutes')
        await shot('objectives-open')
        await page.size(320, 800)
        assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'the page is too wide')
        await shot('objectives-narrow')
        await page.size(1200, 900)
        await click('Rules', '.item.open')
        await has('sloth-slo-alerts-shop-search')
        await visit(base, 'objectives?state=missed')
        await page.until(`document.querySelectorAll('.item').length === 1`)
      } finally {
        store.close()
      }
    },
    async 'try a rule: when it would have fired'() {
      await visit(base, 'rules?rule=Waiting')
      await has('1d 2h 30m 5s')
      await click('Try with changes', 'main')
      await page.until(`document.querySelector('.trial input')?.value === '1d2h30m5s'`)
      await visit(base, 'rules?rule=HighLatency')
      await click('Try with changes', 'main')
      await page.until(`document.querySelector('.trial select')?.value.startsWith('group ')`)
      assert.equal(await page.js(`document.querySelector('#nav [aria-current]').innerText`), 'Rules')
      const expr = await page.js(`document.querySelector('.trial textarea').value`)
      assert(expr.includes('latency'), expr)
      await has('It creates no alert and sends nothing.')
      await click('Try', '.trial')
      await has('It would have fired')
      await has('Would fire')
      await shot('trial')
      const write = (selector, value) => page.js(`(e => { e.value = ${JSON.stringify(value)}; for (const type of ['input', 'change']) e.dispatchEvent(new Event(type, { bubbles: true })) })(document.querySelector(${JSON.stringify(selector)}))`)
      await write('.trial textarea', 'latency > 1000000')
      await write('.trial input', '5m')
      await write('.trial-settings label:last-of-type select', '1d')
      await click('Try', '.trial')
      await has('It would not have fired in the last 24 hours.')
      await has('Fires if > 1,000,000')
      assert.match(await page.js('location.hash'), /for=5m/)
      await shot('trial-never')
      // With the keyboard, the field that still has the focus counts.
      await page.js(`(() => { const e = document.querySelector('.trial input'); e.value = '7m'; e.dispatchEvent(new Event('input', { bubbles: true })); e.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', ctrlKey: true, bubbles: true, cancelable: true })) })()`)
      await page.until(`new URLSearchParams(location.hash.split('?')[1]).get('for') === '7m'`)
      await write('.trial textarea', 'latency >')
      await click('Try', '.trial')
      await has('invalid expression')
      assert.equal(await page.js(`document.querySelector('.trial textarea').value`), 'latency >')
      await write('.trial textarea', 'broken > 1')
      await click('Try', '.trial')
      await has('too many series')
      await shot('trial-error')
      await page.size(375, 800)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'the form is too wide')
      await shot('trial-narrow')
      await page.size(1200, 900)
    },
    async 'disabled features'() {
      const features = (name, ...list) => file(name, `datasources: [{name: metrics, type: prometheus, url: "${source}"}]\nfeatures: {${list.map(f => f + ': false')}}\n`)
      const less = await start('--storage-path', 'less', '--alertmanager-config', routing, '--config', features('less.yml', 'home_page', 'digests', 'history', 'receiver_tests', 'datasource_checks', 'http_reload', 'recurring_silences', 'route_simulator', 'audit_log', 'noisy_alerts', 'alert_graphs', 'rule_trials', 'related_alerts', 'objectives'), file('less-rules.yml', 'groups: [{name: g, rules: [{alert: Quiet, expr: nothing}]}]\n'))
      await page.go(less + '/ba-ui/')
      await has('Alerts/groups') // The next page is the first one.
      await hasNot('What they have in common')
      assert.deepEqual(await names('nav a'), ['Alerts', 'Rules', 'Silences', 'Data sources', 'Notifiers', 'Status'])
      await visit(less, 'home')
      await has('Alerts/groups')
      await visit(less, 'sources')
      await has('The configuration disables the checks')
      await hasNot('unknown')
      await visit(less, 'notifiers')
      await has('are counted since')
      await click('team', 'main')
      await has('webhook[0]')
      await hasNot('Send a test')
      await visit(less, 'status')
      await has('alert_graphs, audit_log, datasource_checks, digests, history, home_page, http_reload, noisy_alerts, objectives, receiver_tests, recurring_silences, related_alerts, route_simulator, rule_trials')
      await hasNot('Reload the configuration')
      await hasNot('What people changed')
      await visit(less, 'noisy')
      await has('Alerts/groups')
      await visit(less, 'audit')
      await has('Alerts/groups')
    },
    async 'notifiers: channels in error'() {
      // It refuses the first notification of this channel, answers to the second one, then stops.
      let requests = 0
      const server = http.createServer((request, response) => { request.resume(); response.writeHead(++requests === 2 ? 200 : 500).end('broken') })
      await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
      const broken = `http://127.0.0.1:${server.address().port}`
      const notifiers = await start('--storage-path', 'notifiers', '--alertmanager-config', file('notifiers.yml', `route: {receiver: ops, group_wait: 1ms, group_interval: 1s, routes: [{matchers: [team="db"], receiver: db}]}
receivers: [{name: ops, webhook_configs: [{url: "${source}"}, {url: "${broken}/hidden"}]}, {name: db, fallback: later, webhook_configs: [{url: "${source}"}]}, {name: later, webhook_configs: [{url: "${source}"}]}, {name: nobody}]
`))
      await fetch(notifiers + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '[{"labels":{"alertname":"A"}},{"labels":{"alertname":"B","team":"db"}}]' })
      for (let i = 0; i < 100 && requests < 2; i++) await sleep(50)
      server.close()
      server.closeAllConnections()
      await fetch(notifiers + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '[{"labels":{"alertname":"C"}}]' })
      await visit(notifiers, 'notifiers')
      await page.until(`(document.querySelector('[aria-label="Refresh now"]').click(), document.body.innerText.includes('Channels in error: 1 / 4') && document.body.innerText.includes('ok'))`)
      // An error is visible without opening anything.
      assert.deepEqual(await page.js(`[...document.querySelectorAll('main .source')].map(e => [e.querySelector('.name').innerText.split('\\n')[0], e.querySelector('.badge')?.innerText ?? ''])`),
        [['ops', 'in error: 1'], ['db', 'ok'], ['later', 'not used yet'], ['nobody', '']])
      assert.match(await page.js(`document.querySelector('main .failure').innerText`), /^webhook\[1\]: .*connection refused/)
      assert.equal((await names('.items .item')).length, 0)
      await click('ops', 'main')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.items .item')].map(e => [e.querySelector('.name').innerText.split('\\n')[0], e.querySelector('.badge').innerText, e.classList.contains('firing')])`),
        [['webhook[0]', 'ok', false], ['webhook[1]', 'in error', true]])
      await click('webhook[1]', '.items')
      await has('Last error')
      await has('Recent failures')
      await has('sent later')
      await has('Kept for 30d.')
      assert.equal(await page.js('document.body.innerText.includes("hidden")'), false)
      await has('If a channel fails: later')
      await shot('notifiers-error')
      for (const [label, value, want] of [['State', 'error', ['ops']], ['State', 'ok', ['db']], ['State', 'unused', ['later', 'nobody']], ['State', '', ['ops', 'db', 'later', 'nobody']], ['Search', 'REFUSED', ['ops']], ['Search', 'nothing', []]]) {
        await fill(label, value)
        assert.deepEqual(await names('main .source > .item > .fold > .name'), want, value)
      }
      await has('No receiver matches the filters.')
      await fill('Search', '')
      await visit(notifiers, 'home')
      await has('Notifications by receiver')
      await shot('home-notifications')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.notifications li')].map(e => [e.querySelectorAll('.bar').length, e.querySelector('.bar-name').innerText])`), [[1, 'ops'], [1, 'db'], [0, 'later']])
      await page.js(`document.querySelector('.notifications li a').click()`)
      await has('Receivers: 1 / 4')
      await visit(notifiers, 'routes?labels=team%3D%22db%22')
      await has('If a channel fails')
    },
    async 'notifiers and status'() {
      await visit(base, 'notifiers')
      await has('No channel: its alerts are not notified')
      await click('team', 'main')
      await has('webhook[0]')
      await shot('notifiers')
      await click('Send a test', 'main')
      await fill('Channel', 'webhook[0]', 'dialog')
      await click('Send', 'dialog')
      await has('Sent, with the end of the alert')
      await shot('test')
      await click('Close', 'dialog .actions')
      await click('nobody', 'main')
      assert.equal(await page.js(`[...document.querySelectorAll('main button')].filter(b => b.textContent === 'Send a test').length`), 1)
      await visit(base, 'status')
      await has('Storage')
      await click('Reload the configuration')
      await has('The configuration is reloaded.')
      const content = fs.readFileSync(rules)
      fs.writeFileSync(rules, 'groups: [{')
      await click('Reload the configuration')
      await has('The last reload failed')
      await has('Nothing changed: ')
      fs.writeFileSync(rules, content)
      await shot('status')
    },
    async 'notifiers: limit of messages'() {
      const limited = await start('--storage-path', 'limited', '--alertmanager-config', file('limited.yml', `route: {receiver: team, group_by: [alertname], group_wait: 1ms, routes: [{matchers: [team="db"], receiver: db}]}
receivers: [{name: team, limit: {messages: 2, within: 1h}, webhook_configs: [{url: "${source}"}]}, {name: db, limit: {messages: 20, within: 1d, summary: 1h}, webhook_configs: [{url: "${source}"}]}]
`))
      const send = names => fetch(limited + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(names.map(alertname => ({ labels: { alertname } }))) })
      const limit = async () => (await (await fetch(limited + '/api/ui/v1/status')).json()).receivers[0].channels[0].limit
      await send(['A', 'B'])
      for (let i = 0; i < 100 && (await limit()).sent < 2; i++) await sleep(50)
      await send(['C', 'D', 'E'])
      for (let i = 0; i < 100 && (await limit()).waiting < 3; i++) await sleep(50)
      await visit(limited, 'notifiers')
      await has('limit reached')
      await has('webhook[0]: limit of 2 messages in 1h reached, 3 messages waiting for a summary at')
      await click('team', 'main')
      await click('webhook[0]', '.items')
      await has('One summary every 15m at most.')
      await shot('notifiers-limit')
      await visit(limited, 'notifiers?state=limited')
      await has('Receivers: 1 / 2')
      await visit(limited, 'notifiers?search=db')
      await click('db', 'main')
      await click('webhook[0]', '.items')
      await has('0 of 20 messages in 1d')
      await hasNot('limit reached')
    },
    async 'alerts: unstable'() {
      const flapping = await start('--storage-path', 'flapping', '--config', file('flapping.yml', `unstable_alerts: {starts: 3}
route: {receiver: team, group_wait: 1h}
receivers: [{name: team, webhook_configs: [{url: "${source}"}]}]
`))
      const send = list => fetch(flapping + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(list) })
      for (let i = 0; i < 3; i++) {
        await send([{ labels: { alertname: 'Fires', host: attack } }, { labels: { alertname: 'Over' } }])
        await sleep(5) // An end has no smaller unit than the millisecond.
        if (i < 2) await send([{ labels: { alertname: 'Fires', host: attack }, endsAt: new Date() }])
        await send([{ labels: { alertname: 'Over' }, endsAt: new Date() }])
      }
      await send([{ labels: { alertname: 'Steady' } }])
      await visit(flapping, 'alerts')
      await has('Alerts/groups: 2 / 1')
      await click('Unstable alerts that do not fire now', 'main')
      await click('Over', '.items')
      await has('It started 3 times in 1h. Its starts and ends are not notified until nothing changes for 30m')
      await click('All the alerts of the route', 'main')
      assert.equal(await page.js(`[...document.querySelectorAll('.item')].map(i => i.innerText.match(/Fires|Over|Steady/)[0] + ' ' + i.querySelector('.fold').innerText.includes('unstable')).sort().join()`), 'Fires true,Over true,Steady false')
      await click('Fires', 'main')
      await has('Active since')
      await shot('alerts-unstable')
      await visit(flapping, 'alerts?filter=Steady')
      await has('Alerts/groups: 1 / 1')
      await hasNot('Unstable alerts')
    },
    async 'routes: who is notified, nothing sent'() {
      await visit(base, 'routes')
      await has('Nothing is sent')
      await fill('Labels of the alert', 'HighLatency, team="db"')
      await has('Notified: team')
      await has('alertname: HighLatency')
      await has('after 1h, then at most every 5m, repeated every 4h')
      await shot('routes')
      await fill('Labels of the alert', 'a b')
      await has('Write the labels like')
      await fill('Labels of the alert', 'team=~"db"')
      await has('is not a label')
      // From an alert, whose labels may be anything.
      await visit(base, 'alerts?filter=' + encodeURIComponent('alertname="Attack"'))
      await has('alertname: Attack')
      await click('alertname: Attack', 'main')
      await click('Attack', '.items')
      await click('Who is notified', 'main')
      await has('Notified: team')
      assert.ok((await page.js('document.querySelector("main input[type=search]").value')).includes(JSON.stringify(attack)))
      assert.equal(await page.js('document.title'), 'Routes - ba-ui')
      const silence = { matchers: [{ name: 'host', value: attack, isRegex: false }], startsAt: new Date(), endsAt: new Date(Date.now() + 60000), createdBy: 'tester', comment: attack }
      const { silenceID } = await (await fetch(base + '/api/v2/silences', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(silence) })).json()
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      await has('Notified: nobody')
      await has('tester: ' + attack)
      await shot('routes-muted')
      await fetch(base + '/api/v2/silence/' + silenceID, { method: 'DELETE' })
      await visit(alone, 'routes')
      await page.until(`!document.querySelector('#nav').innerText.includes('Routes') && document.querySelector('#nav').children.length > 0`)
    },
    async 'digests'() {
      const digests = await start('--storage-path', 'digests', '--alertmanager-config', routing, '--config', file('digests.yml', `datasources: [{name: metrics, type: prometheus, url: "${source}"}]
digests:
  - {name: weekly, schedule: '0 8 * * mon', timezone: Europe/Paris, receiver: team, period: 7d, matchers: [severity=page], group_by: [alertname, host]}
  - {name: daily, schedule: '0 0 1 1 *', receiver: team, period: 1d, matchers: [team=nobody], send_empty: false}
`), file('digests-rules.yml', 'groups: [{name: g, rules: [{alert: Quiet, expr: nothing}]}]\n'))
      const labels = ['web1', 'web2', attack].map(host => ({ labels: { alertname: 'HighLatency', severity: 'page', host } }))
      assert.equal((await fetch(digests + '/api/v2/alerts', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(labels) })).status, 200)
      await visit(digests, 'digests')
      await has('Digests in error: 0 / 2')
      await has('The last 7d, to team')
      await click('weekly', 'main')
      await has('0 8 * * mon')
      await has('severity="page"')
      await click('Preview', 'main')
      await has('HighLatency, web1: 1')
      await has(`HighLatency, ${attack}: 1`)
      await has('weekly: 3 alerts, 3 still firing')
      await shot('digest-preview')
      await click('Close', 'dialog')
      await click('Send a test', 'main')
      await has('Its title starts with [TEST]')
      await fill('Channel', await page.js('document.querySelector("dialog select").options[1].value'), 'dialog')
      await click('Send', 'dialog .actions')
      await page.until(`document.querySelector('dialog').innerText.includes('sent ')`)
      assert.equal(await page.js('document.querySelectorAll("dialog dt").length'), 1)
      await shot('digest-test')
      await click('Close', 'dialog')
      await click('Send now', 'main')
      await click('Send', 'dialog .actions')
      await page.until(`document.querySelector('dialog').innerText.includes('sent ')`)
      await shot('digest-sent')
      await click('Close', 'dialog')
      await click('weekly', 'main')
      await click('daily', 'main')
      await click('Preview', 'main')
      await has('this digest would not be sent')
      await click('Close', 'dialog')
      await shot('digests')
      await page.js('location.hash = "#/digests?search=week"')
      await hasNot('daily')
      // The link of a digest opens the same alerts.
      const { text } = await (await fetch(digests + '/api/ui/v1/digests/preview?name=weekly')).json()
      await page.go(digests + '/' + text.slice(text.indexOf('#/history')))
      await has('web2')
      assert.match(await page.js('document.body.innerText'), /severity="page"|web1/)
    },
    async 'servers of a discovery'() {
      const host = source.replace('http://', '')
      const found = await start('--config', file('found.yml', `datasources: [{name: metrics, type: prometheus, static_configs: [{targets: ["${host}"]}]}, {name: empty, type: prometheus, file_sd_configs: [{files: [none.json]}]}]
remote_write: [{name: w, url: "${source}/write"}]
restore_from: metrics
alertmanagers: [{name: main, static_configs: [{targets: ["${host}"]}]}, {name: lost, file_sd_configs: [{files: [none.json]}]}]
`), rules)
      await visit(found, 'sources')
      await has('Up: 1 / 2')
      await has('no server found')
      await click('empty', 'main')
      await has('no such file')
      await shot('discovery-sources')
      await visit(found, 'notifiers')
      await has('Discovery of the Alertmanagers')
      await has(`main/${host}`)
      await has('no such file')
      await shot('discovery-notifiers')
    },
    async 'settings: theme and time zone'() {
      await visit(base, 'status')
      await has('Storage')
      await page.js(`document.querySelector('[aria-label="Settings"]').click()`)
      await fill('Theme', 'dark', 'dialog')
      await fill('Time zone', 'UTC', 'dialog')
      const { startedAt } = await (await fetch(base + '/api/ui/v1/status')).json()
      await has(new Date(startedAt).toISOString().slice(11, 19))
      await visit(base, 'alerts')
      await has('Alerts/groups')
      assert.equal(await page.js('document.documentElement.dataset.theme'), 'dark')
      await shot('dark')
      await page.js('localStorage.clear()')
    },
    async 'narrow screen'() {
      await page.size(380, 800)
      for (const name of ['home', 'alerts', 'history', 'rules', 'silences', 'sources', 'notifiers', 'routes', 'digests', 'status', 'audit']) {
        await visit(base, name)
        await page.until('!document.querySelector("main").innerText.includes("Loading") && document.querySelector("main .block")')
        await page.js('(document.querySelector("main .fold")?.click(), document.querySelector("main .item .fold")?.click())')
        assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), name + ' is wider than the screen')
      }
      assert.equal(await page.js('getComputedStyle(document.querySelector("nav")).display'), 'none')
      assert(await page.js('document.querySelector("header").offsetHeight < 60'), 'the header takes two lines')
      await page.size(1280, 800) // About the narrowest with the whole menu.
      await page.until('getComputedStyle(document.querySelector("nav")).display !== "none"')
      assert(await page.js('document.querySelector("header").offsetHeight < 60 && document.documentElement.scrollWidth <= innerWidth'), 'the header is too wide')
      // The fonts of other systems are wider.
      const room = await page.js('document.getElementById("controls").getBoundingClientRect().left - document.querySelector("nav").getBoundingClientRect().right')
      assert(room > 40, `only ${room}px left in the header`)
      await shot('header')
      await page.size(380, 800)
      await page.js('document.getElementById("menu").click()')
      await shot('narrow')
      await click('Rules', 'nav')
      await has('Rules/groups')
      await page.size(1400, 900)
    },
    async 'without Alertmanager configuration'() {
      await visit(alone, 'silences')
      await has('in total') // The page is not there: it is the home page.
      assert.deepEqual(await names('nav a'), ['Home', 'Alerts', 'History', 'Noisy alerts', 'Rules', 'Data sources', 'Notifiers', 'Status'])
      assert.deepEqual(await figures(), ['154', '3 / 7'])
      assert.deepEqual(await names('.card h2'), ['Alerts by day', 'Firing alerts by data source', 'Rules by data source'])
      await visit(alone, 'alerts')
      await has('Alerts/groups: 155 / 2')
      await hasNot('New silence')
      await fill('State', 'pending')
      await has('Alerts/groups: 1 / 1')
    },
    async 'behind a proxy that adds a path'() {
      const proxy = await prefixed(base)
      try {
        const address = `http://127.0.0.1:${proxy.address().port}/alerts/`
        await page.go(address + '#/status')
        await has('Storage')
        assert.equal(await page.js('location.pathname'), '/alerts/ba-ui/')
        await click('Reload the configuration')
        await has('The configuration is reloaded.')
        await hasNot('The last reload failed')
      } finally {
        proxy.close()
        proxy.closeAllConnections()
      }
    },
    async 'accounts: log in, read only, log out'() {
      const hash = '$2a$04$xWW4rNWMzGK6d.VOql4v5.3.3c4XLh/QKI9tKtVO7f8TZvbsq2qSi'
      const users = file('accounts.yml', fs.readFileSync(config) + 'rule_files: [rules.yml]\nstorage: {path: accounts}\n' + fs.readFileSync(routing) +
        `accounts: {users: [{name: alice, password_hash: "${hash}", role: editor}, {name: bob, password_hash: "${hash}"}]}\n`)
      const proxy = await prefixed(await start('--config', users)) // The cookie must follow the prefix.
      const address = `http://127.0.0.1:${proxy.address().port}/alerts/ba-ui/`
      const logIn = async (name, password) => {
        await has('Password')
        await fill('Name', name, 'dialog')
        await fill('Password', password, 'dialog')
        await click('Log in', 'dialog')
      }
      const changes = ['New silence', 'New recurring silence', 'Silence', 'Edit', 'End now', 'Send a test', 'Reload the configuration']
      const offered = () => page.js(`[...document.querySelectorAll('main button')].map(e => e.innerText.trim()).filter(t => ${JSON.stringify(changes)}.includes(t))`)
      try {
        await page.go(address + '#/silences')
        await logIn('alice', 'wrong')
        await has('wrong name or password')
        await shot('login')
        await logIn('alice', 'browser-test')
        await has('No silence')
        assert.equal(await page.js('location.hash'), '#/silences')
        await click('New silence')
        assert.deepEqual(await page.js(`(() => { const e = [...document.querySelectorAll('dialog .field')].find(e => e.firstChild.textContent === 'Created by').children[1]; return [e.value, e.readOnly] })()`), ['alice', true])
        await fill('Label', 'alertname', 'dialog .matcher')
        await fill('Value', 'HighLatency', 'dialog .matcher')
        await fill('Comment', 'Known', 'dialog')
        await click('Create', 'dialog')
        await has('alice: Known')
        await page.go(address + '?1#/status')
        await click('Reload the configuration') // With the session too.
        await has('The configuration is reloaded.')
        await has('alice')
        await shot('accounts')
        await click('Log out', '#controls')
        await logIn('bob', 'browser-test')
        await has('Configuration loaded')
        assert.deepEqual(await offered(), [])
        for (const [n, hash, text] of [[2, 'silences', 'alice: Known'], [3, 'alerts', 'Alerts/groups'], [4, 'notifiers', 'Channels in error']]) {
          await page.go(address + `?${n}#/${hash}`)
          await has(text)
          await page.js(`document.querySelectorAll('main [aria-expanded="false"], main summary').forEach(e => e.click())`)
          assert.deepEqual(await offered(), [], hash)
        }
        await shot('viewer')
        // An old link of Alertmanager opens no form that the server would refuse.
        await page.go(address + '?5#/silences/new?filter=%7Ba%3D%22b%22%7D')
        await has('alice: Known')
        assert.equal(await page.js(`document.querySelectorAll('dialog').length`), 0)
      } finally {
        proxy.close()
        proxy.closeAllConnections()
      }
      page.problems.splice(0, page.problems.length, ...page.problems.filter(p => !/401/.test(p))) // The browser reports each answer 401.
    },
    async 'links in a text'() {
      const all = await page.js(`import('./lib.js').then(({ annotated }) => ['See https://a.example.com/disk.', '(https://a.example.com/b_(c)), or http://b.example.com?q=1!', 'https://a.example.com/x/'].map(text => [annotated(text).textContent === text, ...[...annotated(text).querySelectorAll('a')].map(a => a.getAttribute('href'))]))`)
      assert.deepEqual(all, [[true, 'https://a.example.com/disk'], [true, 'https://a.example.com/b_(c)', 'http://b.example.com?q=1'], [true, 'https://a.example.com/x/']])
    },
    async 'bealerted stops'() {
      await visit(alone, 'alerts?state=pending')
      await has('Alerts/groups: 1 / 1')
      children[1].kill()
      await sleep(300)
      await page.js(`document.querySelector('[aria-label="Refresh now"]').click()`)
      await has('This page is not up to date.')
      await has('Alerts/groups: 1 / 1')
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
  children.forEach(child => child.kill())
  metrics.close()
  metrics.closeAllConnections()
  await page?.close()
  await sleep(300)
  fs.rmSync(directory, { recursive: true, force: true })
}
