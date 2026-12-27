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
const attack = '<img src=x onerror="document.title=1">'
const answers = {
  '/grafana': '13.2.0', '/grafana/latest': '13.4.1', '/postgresql': '16.4', '/postgresql/latest': '17.2', '/redis': '8.4.1', '/redis/latest': '8.4.2',
  '/shop': '4.12.0', '/nginx': '1.29.4', '/nginx/latest': '1.29.4', '/strange': attack, '/strange/latest': '1.0',
  '/prom/api/v1/query': JSON.stringify({ status: 'success', data: { resultType: 'vector', result: ['3.8.0', '3.9.0', '3.9.0'].map((version, i) => ({ metric: { version, instance: `node-${i}:9090` }, value: [1, '1'] })) } }),
  '/prometheus/latest': '3.9.0',
}
const vulnerability = (id, severity, fixed) => ({ id: 'BIT-' + id, aliases: ['CVE-' + id], summary: attack, database_specific: { severity }, affected: [{ package: { ecosystem: 'Bitnami', name: 'any' }, ranges: [{ type: 'SEMVER', events: [{ introduced: '8.0' }, ...(fixed ? [{ fixed }] : [])] }] }] })
answers['/v1/query'] = JSON.stringify({ vulns: [vulnerability('2026-1', 'High', '8.4.2'), vulnerability('2026-2', 'Critical', '8.4.3'), vulnerability('2026-3', 'Low', '8.4.0')] })
// day is a date some days from now.
const day = days => new Date(Date.now() + days * 86400000).toISOString().slice(0, 10)
answers['/api/v1/products/postgresql'] = JSON.stringify({ result: { links: { html: 'https://endoflife.date/postgresql' }, releases: [{ name: '17', isEol: false, eolFrom: day(900) }, { name: '16', isEol: false, eolFrom: day(20) }] } })
const projects = http.createServer((request, response) => {
  const answer = answers[request.url.split('?')[0]]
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
const config = path.join(directory, 'ba-inventory.yml')
fs.writeFileSync(config, `datasources: [{name: main, type: prometheus, url: "${at}/prom"}]
refresh_interval: 1s
osv: {url: "${at}"}
endoflife: {url: "${at}"}
servers: [{name: paris, url: "${at}/paris"}]
alerts: {major: medium, patch: none}
services:
${service('grafana', 'Grafana', 'infra', latest('grafana') + ', link: "https://grafana.example.com", certificates: {enabled: false}')}${service('postgresql', 'PostgreSQL', 'data', latest('postgresql') + ', support: {product: postgresql}')}${service('redis', 'Redis', 'data', latest('redis') + safe)}\
${service('shop', 'Online shop', 'web', `, certificates: {addresses: ["${soon}", "${late}"], warn_before: 10d}, support: {dates: {4: ${day(400)}}}`)}${service('nginx', 'nginx', 'web', latest('nginx') + safe)}${service('strange', attack, 'web', latest('strange'))}\
  - {name: prometheus, title: Prometheus, labels: {team: infra}, version: {query: prometheus_build_info}, latest: {url: "${at}/prometheus/latest"}, support: {dates: {3.8: ${day(-30)}}}}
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
