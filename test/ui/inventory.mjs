// Shows the versions of ba-inventory in Firefox: make test-ui.
// With SHOTS=directory, it also writes images of the page.
import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import fs from 'node:fs'
import http from 'node:http'
import https from 'node:https'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-inventory-'))
const container = (namespace, image_spec) => ({ metric: { namespace, image_spec, image: image_spec }, value: [1, '1'] })
const attack = '<img src=x onerror="document.title=1">'
const answers = {
  '/grafana': '13.2.0', '/grafana/latest': '13.4.1', '/postgresql': '16.4', '/postgresql/latest': '17.2', '/redis': '8.4.1', '/redis/latest': '8.4.2',
  '/shop': '4.12.0', '/nginx': '1.29.4', '/nginx/latest': '1.29.4', '/strange': attack, '/strange/latest': '1.0',
  '/prom/api/v1/query': JSON.stringify({ status: 'success', data: { resultType: 'vector', result: ['3.8.0', '3.9.0', '3.9.0'].map((version, i) => ({ metric: { version, instance: `node-${i}:9090` }, value: [1, '1'] })) } }),
  '/prometheus/latest': '3.9.0',
}
const vulnerability = (id, severity, fixed) => ({ id: 'BIT-' + id, aliases: ['CVE-' + id], summary: attack, database_specific: { severity }, affected: [{ package: { ecosystem: 'Bitnami', name: 'any' }, ranges: [{ type: 'SEMVER', events: [{ introduced: '8.0' }, ...(fixed ? [{ fixed }] : [])] }] }] })
answers['/runs/api/v1/query'] = JSON.stringify({ status: 'success', data: { resultType: 'vector', result: [container('shop', 'ghcr.io/acme/grafana:13.2.0'), container('data', 'acme/new:1.2.3'), container('web', 'nginxinc/nginx-unprivileged'), container('a-very-long-namespace-of-a-team', 'registry.example.com/another/very/long/path/to/an/image/of/the/team:2.3.4')] } })
answers['/v1/query'] = JSON.stringify({ vulns: [vulnerability('2026-1', 'High', '8.4.2'), vulnerability('2026-2', 'Critical', '8.4.3'), vulnerability('2026-3', 'Low', '8.4.0')] })
const release = (tag, body) => ({ tag_name: tag, html_url: `https://github.com/acme/grafana/releases/tag/${tag}`, published_at: '2026-12-01T10:00:00Z', body })
answers['/repos/acme/grafana/releases'] = JSON.stringify([release('v13.4.1', `## Fixes\n\n- The login works again ${attack}\n- See https://example.com/13.4.1`), release('v13.4.0', '## Breaking changes\n\n- The setting `old` is removed\n'.repeat(12)), release('v13.3.0', '')])
answers['/repos/acme/grafana/git/matching-refs/tags/'] = JSON.stringify(['v13.2.0', 'v13.2.1', 'v13.3.0', 'v13.4.0', 'v13.4.1'].map(tag => ({ ref: 'refs/tags/' + tag })))
// day is a date some days from now.
const day = days => new Date(Date.now() + days * 86400000).toISOString().slice(0, 10)
answers['/api/v1/products/postgresql'] = JSON.stringify({ result: { links: { html: 'https://endoflife.date/postgresql' }, releases: [{ name: '17', isEol: false, eolFrom: day(900) }, { name: '16', isEol: false, eolFrom: day(20) }] } })
const projects = http.createServer((request, response) => {
  const answer = answers[request.url.split('?')[0]]
  if (request.url === '/paris/api/bealerted/v1/messages') return response.writeHead(403).end('"no message for you"')
  response.writeHead(answer ? 200 : 503).end(answer)
})
await new Promise(resolve => projects.listen(0, '127.0.0.1', resolve))
const at = `http://127.0.0.1:${projects.address().port}`
const port = await freePort()
// Two addresses whose certificates end in 5 and 60 days.
const secure = []
for (const days of [5, 60]) {
  const [key, cert] = ['key', 'cert'].map(name => path.join(directory, `${name}-${days}.pem`))
  execFileSync('openssl', ['req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-subj', '/CN=Example', '-days', String(days), '-keyout', key, '-out', cert], { stdio: 'ignore' })
  const server = https.createServer({ key: fs.readFileSync(key), cert: fs.readFileSync(cert) })
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
  secure.push(server)
}
const [soon, late] = secure.map(server => '127.0.0.1:' + server.address().port)
const service = (name, title, team, more = '') => `  - {name: ${name}, title: ${JSON.stringify(title)}, labels: {team: ${team}}, version: {url: "${at}/${name}"}${more}}\n`
const latest = name => `, latest: {url: "${at}/${name}/latest"}`
const safe = ', vulnerabilities: {package: any}'
// The report was due yesterday, when ba-inventory was stopped.
const yesterday = new Date(Date.now() - 86400000), before = new Date(Date.now() - 8 * 86400000).toISOString()
const due = `0 0 ${yesterday.getUTCDate()} ${yesterday.getUTCMonth() + 1} *`
fs.mkdirSync(path.join(directory, 'ba-inventory-data'))
fs.writeFileSync(path.join(directory, 'ba-inventory-data', 'report.json'), JSON.stringify({ version: 1, savedAt: before, data: { schedule: due + ' UTC', since: before, from: before } }))
answers['/paris/api/bealerted/v1/receivers'] = '[{"Name":"team","Channels":["email[0]"]}]'
const config = path.join(directory, 'ba-inventory.yml')
fs.writeFileSync(config, `datasources: [{name: main, type: prometheus, url: "${at}/prom"}, {name: containers, type: prometheus, url: "${at}/runs"}]
find: {datasource: containers}
refresh_interval: 1s
github: {url: "${at}"}
osv: {url: "${at}"}
endoflife: {url: "${at}"}
servers: [{name: paris, url: "${at}/paris"}]
report: {schedule: "${due}", timezone: UTC, receiver: team}
alerts: {major: medium, patch: none}
services:
${service('grafana', 'Grafana', 'infra', ', latest: {github: acme/grafana}, link: "https://grafana.example.com", certificates: {enabled: false}')}${service('postgresql', 'PostgreSQL', 'data', latest('postgresql') + ', support: {product: postgresql}')}${service('redis', 'Redis', 'data', latest('redis') + safe)}\
${service('shop', 'Online shop', 'web', `, certificates: {addresses: ["${soon}", "${late}"], warn_before: 10d}, support: {dates: {4: ${day(400)}}}`)}${service('nginx', 'nginx', 'web', latest('nginx') + safe)}${service('strange', attack, 'web', latest('strange'))}\
  - {name: prometheus, title: Prometheus, labels: {team: infra}, version: {query: prometheus_build_info, datasource: main}, latest: {url: "${at}/prometheus/latest"}, support: {dates: {3.8: ${day(-30)}}}}
web: {listen: "127.0.0.1:${port}"}
`)
const child = spawn(path.join(programs, 'ba-inventory'), ['run', '--config', config], { stdio: ['ignore', 'ignore', 'pipe'] })
let log = '', page, failed = false
child.stderr.on('data', data => { log += data })
const step = async (name, run) => {
  await run()
  console.log('ok   ' + name)
}
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'inventory-' + name + '.png'))
const rows = () => page.js(`[...document.querySelectorAll('.services tbody tr')].map(r => r.querySelector('.name').innerText + ': ' + r.querySelector('.badge').innerText)`)
const until = async (what, check) => {
  for (let i = 0; i < 100; i++) {
    if (await check()) return
    await sleep(100)
  }
  throw new Error('timeout: ' + what + ': ' + await page.js('document.body.innerText'))
}
const again = () => page.js(`document.dispatchEvent(new Event('visibilitychange'))`)
try {
  for (let i = 0; i < 100 && !await fetch(`http://127.0.0.1:${port}/-/ready`).then(r => r.ok, () => false); i++) await sleep(50)
  page = await open({ width: 1200, height: 800 })
  await sleep(500)
  await page.go(`http://127.0.0.1:${port}/`)
  await step('the most important updates are first', async () => {
    await until('the versions', async () => (again(), (await rows()).length === 7 && (await rows())[2].startsWith('Online shop') && (await rows())[3].endsWith('ends soon')))
    assert.deepEqual(await rows(), [
      'Redis: Vulnerable', 'Prometheus: No longer maintained', 'Online shop: Certificate expires soon', 'PostgreSQL: Maintenance ends soon', 'Grafana: Minor update', attack + ': Unknown', 'nginx: Up to date',
    ])
    assert.equal(await page.js('document.title'), '(5) ba-inventory')
    assert.deepEqual(await page.js(`[...document.querySelectorAll('.services tbody tr')].map(r => r.innerText.match(/Alert: (\\w+)/)?.[1] ?? '')`), ['high', 'medium', 'high', 'medium', 'low', '', ''])
    await until('the server without alerts', async () => (again(), await page.js(`document.body.innerText.includes('paris does not receive the alerts: HTTP status 503')`)))
    answers['/paris/api/v2/alerts'] = '{}'
    await shot('page')
  })
  await step('the instances of each version', async () => {
    assert.equal(await page.js(`(() => { const all = [...document.querySelectorAll('[data-label=Running] details')]; all[1].open = true; return all.map(e => e.textContent).join() })()`), '1 instancenode-0:9090,2 instancesnode-1:9090node-2:9090')
    answers['/shop'] = '4.13.0'
    await until('the next version', async () => (again(), await page.js(`document.body.innerText.includes('4.13.0')`)))
    assert.deepEqual(await page.js(`[...document.querySelectorAll('[data-label=Running] details')].map(e => e.open)`), [false, true])
  })
  await step('the known vulnerabilities', async () => {
    const cells = await page.js(`[...document.querySelectorAll('[data-label=Vulnerabilities]')].map(e => e.textContent)`)
    assert.equal(cells[0], `2, up to criticalCVE-2026-2 (critical): ${attack}Fixed in 8.4.3CVE-2026-1 (high): ${attack}Fixed in 8.4.2`)
    assert.deepEqual(cells.slice(1), ['Not tracked', 'Not tracked', 'Not tracked', 'Not tracked', 'Not tracked', 'None'])
    assert.equal(await page.js(`document.querySelector('.vulnerabilities a').href`), 'https://osv.dev/vulnerability/BIT-2026-2')
    assert.deepEqual(await page.js(`[...document.querySelector('.services tbody tr').querySelectorAll('.badge')].map(b => b.innerText)`), ['Vulnerable', 'Patch'])
    await page.js(`document.querySelector('[data-instances="vulnerabilities redis"]').open = true`)
    await shot('vulnerabilities')
    await page.js(`document.querySelector('[data-instances="vulnerabilities redis"]').open = false`)
  })
  await step('the end of the maintenance', async () => {
    const cells = await page.js(`[...document.querySelectorAll('[data-label=Maintenance]')].map(e => e.innerText.replace(/\\s+/g, ' '))`)
    assert.match(cells[1], /^3\.8\.0 Ended on .* 30 days ago 3\.9\.0 Unknown: no date for this version$/)
    assert.match(cells[2], /^Until .* In 400 days$/)
    assert.match(cells[3], /^Until .* In 20 days$/)
    assert.deepEqual([0, 4, 5, 6].map(i => cells[i]), Array(4).fill('Not tracked'))
    assert.equal(await page.js(`document.querySelector('.support a').href`), 'https://endoflife.date/postgresql')
  })
  await step('the certificates', async () => {
    const cells = await page.js(`[...document.querySelectorAll('[data-label=Certificates]')].map(e => e.innerText)`)
    assert.match(cells[2], new RegExp(`^${soon}\\s+Expires in 4d 23h\\s+Not trusted: .*\\s+${late}\\s+Expires in 59d 23h`))
    assert.deepEqual(cells.toSpliced(2, 1), Array(6).fill('Not tracked'))
    assert.deepEqual(await page.js(`[...document.querySelectorAll('.services tbody tr')[2].querySelectorAll('.badge')].map(b => b.innerText)`), ['Certificate expires soon', 'Not tracked'])
    secure[1].close()
    secure[1].closeAllConnections()
    await until('the failure', async () => (again(), await page.js(`/Not read since .*refused/.test(document.querySelectorAll('[data-label=Certificates]')[2].innerText)`)))
    await shot('certificates')
  })
  await step('the filters', async () => {
    await page.js(`[...document.querySelectorAll('.summary button')].find(b => b.innerText.includes('Minor')).click()`)
    assert.deepEqual(await rows(), ['Prometheus: No longer maintained', 'Grafana: Minor update'])
    assert.equal(await page.js('location.hash'), '#/?state=minor')
    await page.js(`document.querySelector('.summary button[aria-pressed=true]').click()`)
    await page.js(`[...document.querySelectorAll('.chip')].find(b => b.innerText === 'team: data').click()`)
    assert.deepEqual(await rows(), ['Redis: Vulnerable', 'PostgreSQL: Maintenance ends soon'])
    await page.go(`http://127.0.0.1:${port}/ba-inventory/#/?filter=${encodeURIComponent('name=~"g.*"')}`)
    await until('the address', async () => (await rows()).join() === 'Grafana: Minor update')
    await page.js(`location.hash = '#/'`)
    await until('no filter', async () => (await rows()).length === 7)
  })
  await step('the release notes', async () => {
    await page.js(`document.querySelector('[aria-label="Release notes of Grafana"]').click()`)
    await until('the notes', () => page.js(`document.querySelectorAll('.notes details').length === 2`))
    const text = await page.js(`document.querySelector('.notes').innerText`)
    assert.match(text, /Release notes of Grafana\s+4 versions after 13\.2\.0, which runs, up to v13\.4\.1\./)
    assert.match(text, /The project wrote no notes for 2 versions: v13\.3\.0, v13\.2\.1/)
    assert(text.includes('The login works again ' + attack))
    assert.equal(await page.js(`document.querySelectorAll('.notes img').length`), 0)
    assert.equal(await page.js(`document.querySelector('.note a').href`), 'https://example.com/13.4.1')
    assert.equal(await page.js('document.title'), 'Release notes of Grafana - ba-inventory')
    assert.equal(await page.js(`document.querySelector('.summary').hidden && document.querySelector('.toolbar').hidden`), true)
    await shot('notes')
    await page.js(`document.querySelector('.notes details').open = false`)
    answers['/shop'] = '4.14.0' // Another service changes: what is folded stays so.
    await sleep(1500)
    await again()
    await sleep(300)
    assert.equal(await page.js(`document.querySelector('.notes details').open`), false)
    await page.size(360, 740)
    assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'the notes are too wide')
    await shot('notes-narrow')
    await page.size(1200, 800)
    // The project no longer answers, and an older version runs again: the notes of before remain.
    const tags = '/repos/acme/grafana/git/matching-refs/tags/', kept = answers[tags]
    delete answers[tags]
    answers['/grafana'] = '13.1.0'
    await page.go(`http://127.0.0.1:${port}/ba-inventory/#/`)
    await until('the older version', async () => (again(), await page.js(`document.body.innerText.includes('13.1.0')`)))
    await page.js(`document.querySelector('[aria-label="Release notes of Grafana"]').click()`)
    await until('the notes of before', () => page.js(`/These are the notes of .*, and some versions may be missing\\. HTTP status 503/.test(document.body.innerText) && document.querySelectorAll('.notes details').length === 2`))
    await shot('notes-failure')
    answers[tags] = kept
    answers['/grafana'] = '13.2.0'
    await page.js(`document.querySelector('.notes a').click()`)
    await until('the services', async () => (await rows()).length === 7)
    await page.go(`http://127.0.0.1:${port}/ba-inventory/#/notes?service=nginx`)
    await until('the refusal', () => page.js(`document.body.innerText.includes('ba-inventory does not read the release notes of this service')`))
    await page.go(`http://127.0.0.1:${port}/ba-inventory/#/`)
    await until('the services again', async () => (await rows()).length === 7)
  })
  await step('the report', async () => {
    assert.match(await page.js(`document.querySelector('.totals').innerText`), /^7 services\s+Next report in \d+d\w*( \d+\w+)*\s+3 found and not followed$/)
    await until('the report that failed', async () => (again(), await page.js(`/The report of .* was not sent to everyone: paris: HTTP status 403/.test(document.body.innerText)`)))
    await page.js(`document.querySelector('.totals a').click()`)
    await until('the report', () => page.js(`!!document.querySelector('.notes .note')`))
    const text = await page.js(`document.querySelector('.notes').innerText`)
    assert.match(text, /The next one is sent on .* to the receiver team of paris\./)
    assert.match(text, /The one of .*: Not sent/i)
    assert.match(text, /Services: 1 vulnerable, \d to update, 2 at the end of the maintenance, 1 with a certificate to renew, 1 with a certificate that is not trusted, \d not known/)
    assert(text.includes('- Redis: 8.4.1 has 2 known vulnerabilities, critical at most: CVE-2026-2, CVE-2026-1. Fixed in 8.4.3'))
    assert(text.includes(attack))
    assert.equal(await page.js(`document.querySelectorAll('.notes img').length`), 0)
    assert.equal(await page.js('document.title'), 'Report - ba-inventory')
    await shot('report')
    await page.size(360, 740)
    assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'the report is too wide')
    await shot('report-narrow')
    await page.size(1200, 800)
    await page.js(`document.querySelector('.notes a').click()`)
    await until('the services', async () => (await rows()).length === 7)
  })
  await step('what runs and is not followed', async () => {
    await page.js(`document.querySelector('.totals a[href="#/found"]').click()`)
    await until('the services', () => page.js(`document.querySelectorAll('.found pre').length === 3`))
    assert.deepEqual(await page.js(`[...document.querySelectorAll('.found h2')].map(e => e.innerText + ': ' + e.nextSibling.innerText)`), ['new: Ready', 'nginxinc-nginx-unprivileged: To complete', 'team: Ready'])
    assert.match(await page.js(`document.querySelector('.found').innerText`), /3 services on .*\. 1 other image followed, 0 ignored\./)
    assert.equal(await page.js(`document.querySelector('.found pre').textContent`), '  - name: new\n    # acme/new: 1.2.3, in data\n    version: { image: acme/new }\n    latest: { image: acme/new }\n')
    assert.equal(await page.js('document.title'), 'Found and not followed - ba-inventory')
    await shot('found')
    await page.size(320, 740)
    assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'the lines are too wide')
    await shot('found-narrow')
    await page.size(1200, 800)
    const kept = answers['/runs/api/v1/query']
    delete answers['/runs/api/v1/query']
    await page.js(`document.querySelector('.notes a').click()`)
    await until('the failure', async () => (again(), await page.js(`/The search of the services that run fails, this is what it found on .*: .*HTTP status 503/.test(document.body.innerText)`)))
    assert(await page.js(`document.querySelector('.totals').innerText.includes('3 found and not followed')`))
    await shot('found-failure')
    answers['/runs/api/v1/query'] = kept
    await until('the end of the failure', async () => (again(), await page.js(`!document.body.innerText.includes('The search of the services')`)))
  })
  await step('a service that no longer answers', async () => {
    delete answers['/nginx']
    await until('the error', async () => (again(), await page.js(`document.querySelector('.services').innerText.includes('HTTP status 503')`)))
    assert((await rows()).includes('nginx: Up to date'))
    assert(await page.js(`/1\\.29\\.4\\s+Not read since .*: HTTP status 503/.test(document.querySelector('.services').innerText)`))
    await shot('failure')
  })
  await step('narrow screen and dark theme', async () => {
    await page.js(`localStorage.setItem('ba-ui.theme', 'dark')`)
    await page.size(360, 740)
    await page.go(`http://127.0.0.1:${port}/ba-inventory/`)
    await until('the versions', async () => (await rows()).length === 7)
    assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'the page is too wide')
    await shot('narrow')
  })
  await step('ba-inventory stops', async () => {
    child.kill()
    await until('the notice', async () => (again(), await page.js(`document.body.innerText.includes('ba-inventory does not answer.')`)))
    assert.equal((await rows()).length, 7)
  })
} catch (e) {
  failed = true
  console.log(e, log)
} finally {
  await page?.close()
  child.kill()
  projects.close()
  for (const server of secure) server.close()
  fs.rmSync(directory, { recursive: true, force: true })
}
process.exit(failed ? 1 : 0)
