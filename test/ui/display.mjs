// Shows the screens of ba-display in Firefox, on a real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the screens.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-display-'))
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

const [server, port] = [await freePort(), await freePort()]
const attack = '<img src=x onerror="document.title=1">'
const alert = (labels, summary, minutes, end = 60) => ({
  labels, annotations: { summary }, startsAt: new Date(Date.now() - minutes * 60000).toISOString(), endsAt: new Date(Date.now() + end * 60000).toISOString(),
})
const post = alerts => fetch(`http://127.0.0.1:${server}/api/v2/alerts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(alerts) }).then(r => assert(r.ok))
const some = [
  alert({ alertname: 'HostDown', level: 'critical', team: 'infra', host: 'web-3' }, 'web-3 no longer answers', 4),
  ...[1, 2, 3].map(i => alert({ alertname: 'DiskFull', level: 'critical', team: 'infra', host: 'db-' + i }, `The disk of db-${i} is full at 9${i}%`, 200 + i)),
  alert({ alertname: 'QueueStuck', level: 'high', team: 'web', queue: 'orders' }, '1,204 orders wait since the last update of the program that reads them, and customers start to call', 31),
  alert({ alertname: 'HighLatency', severity: 'warning', team: 'web', service: 'checkout' }, 'The checkout takes 2.4s', 12),
  alert({ alertname: 'Strange', team: 'web', note: attack }, attack, 70),
]
const many = Array.from({ length: 80 }, (_, i) => alert({ alertname: 'Extra' + String(i).padStart(2, '0'), level: 'low', team: 'extra' }, 'One of many', 600 + i))
const routing = file('routing.yml', 'route: {receiver: ops, group_wait: 1h}\nreceivers: [{name: ops}]\n')
const config = file('ba-display.yml', `servers: [{name: paris, url: "http://127.0.0.1:${server}"}]
refresh_interval: 1s
screens:
  - {name: office, title: Office}
  - {name: web, title: Web team, matchers: ['team="web"'], theme: light}
  - {name: turning, turn_pages: 5s}
  - {name: lab, title: Laboratory, matchers: ['team="lab"']}
  - {name: shop, title: Shop, matchers: ['team="shop"']}
rotations:
  - {name: wall, screens: [{name: lab, for: 5s}, {name: shop, for: 6s}, {name: lab, for: 5s}]}
widgets:
  - {name: web, title: Web team, matchers: ['team="web"']}
  - {name: closed, sites: ['https://other.example.com']}
images: [{name: web, label: Web shop, matchers: ['team="web"']}, {name: lab, matchers: ['team="lab"']}]
web: {listen: "127.0.0.1:${port}"}
`)

let page, has, hasNot
const titles = () => page.js(`[...document.querySelectorAll('.tile h2')].map(e => e.innerText)`)
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'display-' + name + '.png'))
const visit = name => page.go(`http://127.0.0.1:${port}/ba-display/${name}`)
// Nothing is cut, nothing scrolls and no card is on another one.
const fits = () => page.js(`(() => {
  const main = document.getElementById('main').getBoundingClientRect()
  const root = document.documentElement
  const boxes = [...document.querySelectorAll('.tile')].map(e => e.getBoundingClientRect())
  return root.scrollHeight <= innerHeight && root.scrollWidth <= innerWidth &&
    [...document.querySelectorAll('header, footer')].every(e => { const b = e.getBoundingClientRect(); return b.left >= 0 && b.right <= innerWidth + 1 && b.bottom <= innerHeight + 1 }) &&
    boxes.every((a, i) => a.right <= main.right + 1 && a.bottom <= main.bottom + 1 && boxes.every((b, j) => i === j || a.right <= b.left || b.right <= a.left || a.bottom <= b.top || b.bottom <= a.top))
})()`)

try {
  page = await open({ width: 1920, height: 1080 })
  ;({ has, hasNot } = tools(page))
  await start('server', 'bealerted', server, '--alertmanager-config', routing, '--listen', `127.0.0.1:${server}`, '--storage-path', '')
  await start('display', 'ba-display', port, '--config', config)

  const steps = {
    async 'no alert'() {
      await page.go(`http://127.0.0.1:${port}/`)
      await has('No alert')
      await has('All is well.')
      assert.equal(await page.js('location.pathname'), '/ba-display/')
      assert.equal(await page.js('document.documentElement.dataset.theme'), 'dark')
      await shot('quiet')
    },
    async 'the alerts appear, the most serious first, no HTML'() {
      await post(some)
      await has('HostDown')
      assert.deepEqual(await titles(), ['HostDown', 'DiskFull', 'QueueStuck', 'HighLatency', 'Strange'])
      assert.equal(await page.js('document.title'), '(7) Office')
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.count')].map(e => e.innerText.replace('\\n', ' ').replace(/\\s+/g, ' '))`), ['4 critical', '1 high', '1 medium', '1 without level'])
      assert(await fits())
      await shot('some')
    },
    async 'one screen for a team, in another theme'() {
      await visit('web')
      await has('QueueStuck')
      assert.deepEqual(await titles(), ['QueueStuck', 'HighLatency', 'Strange'])
      assert.equal(await page.js('document.documentElement.dataset.theme'), 'light')
      assert(await fits())
      await shot('team')
    },
    async 'widgets and images in the page of another site'() {
      const base = `http://127.0.0.1:${port}/ba-display`
      const site = http.createServer((_, response) => response.writeHead(200, { 'Content-Type': 'text/html' }).end(`<!DOCTYPE html><title>Wiki</title>
        <h1>Our wiki</h1><p><img src="${base}/images/web.svg"> <img src="${base}/images/lab.svg"></p>
        <iframe src="${base}/widgets/web" width="420" height="330"></iframe> <iframe src="${base}/widgets/web" width="420" height="150"></iframe>
        <iframe src="${base}/widgets/closed" width="420" height="150"></iframe>`))
      await new Promise(resolve => site.listen(0, '127.0.0.1', resolve))
      try {
        // Some versions of Firefox report the widget that must be refused as an error of the page.
        await page.go(`http://127.0.0.1:${site.address().port}/`).catch(error => { if (!error.message.includes('Address rejected')) throw error })
        await page.until(`[...document.images].every(i => i.complete && i.naturalHeight === 20 && i.naturalWidth > 40)`)
        await page.until('window.length === 3')
        await sleep(1500)
        await shot('wiki')
      } finally {
        site.close()
        site.closeAllConnections()
      }
      for (const [width, height, rows, more] of [[420, 330, 3, ''], [420, 150, 1, 'And 2 other alerts']]) {
        await page.size(width, height)
        await page.go(`${base}/widgets/web`)
        await has('QueueStuck')
        assert.deepEqual([(await titles()).length, await page.js('document.getElementById("more").innerText')], [rows, more], `${width}x${height}`)
        assert(await fits(), `the widget does not fit in ${width}x${height}`)
      }
      assert.equal(await page.js('document.querySelectorAll("main img").length'), 0)
      await page.size(1920, 1080)
    },
    async 'too many alerts: the most serious ones and a number'() {
      await post(many)
      for (const [width, height] of [[1920, 1080], [3840, 2160], [1080, 1920], [1280, 720], [800, 480]]) {
        await page.size(width, height)
        await visit('office')
        await has('low')
        const shown = await titles()
        assert.equal(shown[0], 'HostDown')
        assert(await fits(), `does not fit in ${width}x${height}`)
        const text = await page.js('document.getElementById("more").innerText')
        const alerts = 87 - (shown.length + 2) // DiskFull has three of them.
        assert(shown.length < 85 && text.includes(`And ${alerts} other alerts in ${85 - shown.length} cards`), `${width}x${height}: ${shown.length} cards, ${text}`)
        if (width === 1920 || width === 1080) await shot('many-' + width)
      }
      await page.size(1920, 1080)
    },
    async 'pages that turn show all of them'() {
      await visit('turning')
      await has('Page ')
      const pages = Number((await page.js('document.getElementById("more").innerText')).match(/of (\d+)/)[1])
      const seen = new Set()
      for (let i = 0; i < pages; i++) {
        const now = await page.js('document.querySelector("#more b").innerText')
        ;(await titles()).forEach(t => seen.add(t))
        assert(await fits())
        await page.until(`document.querySelector("#more b").innerText !== ${JSON.stringify(now)}`)
      }
      assert.equal(seen.size, 85)
    },
    async 'incidents, maintenances and products'() {
      const [incidents, products, around] = [await freePort(), await freePort(), await freePort()]
      const servers = `servers: [{name: paris, url: "http://127.0.0.1:${server}"}]\nrefresh_interval: 1s\n`
      await start('incident', 'ba-incident', incidents, '--config', file('ba-incident.yml', servers + `web: {listen: "127.0.0.1:${incidents}"}\n`))
      const names = ['Online shop', 'Payments', 'Customer area', 'Mobile application', 'Search', 'Invoices', 'Partners', 'Statistics', 'Documentation', 'Blog']
      await start('status', 'ba-status', products, '--config', file('ba-status.yml', servers + `storage_path: ''\nweb: {listen: "127.0.0.1:${products}"}\nproducts:\n` +
        names.map((title, i) => `  - {name: p${i}, title: ${title}, delay: 0s, ${i === 4 ? 'degraded' : 'unavailable'}: [{matchers: ['alertname="${{ 0: 'QueueStuck', 4: 'HighLatency' }[i] ?? 'None' + i}"']}]}\n`).join('')))
      const api = `http://127.0.0.1:${incidents}/api/ba-incident/v1/`
      const send = async (path, body) => {
        const answer = await fetch(api + path, { method: 'POST', body: JSON.stringify({ author: 'alex', ...body }) })
        assert(answer.ok, await answer.text())
      }
      let alerts = []
      for (let i = 0; i < 100 && !alerts.length; i++) {
        alerts = (await (await fetch(api + 'alerts')).json()).alerts
        await sleep(50)
      }
      const idOf = name => alerts.find(a => a.labels.alertname === name).id
      await send('incidents', { title: 'The orders wait: the worker is down ' + attack, level: 'high', alerts: [idOf('QueueStuck')], text: 'Orders wait.', public: true, publicTitle: 'Slow orders' })
      await send('incidents', { title: 'Replace the disks of db', level: 'critical', alerts: [idOf('DiskFull')] })
      const on = hours => new Date(Date.now() + hours * 3600000).toISOString()
      const plan = { servers: ['paris'], matchers: [{ name: 'a', value: 'b', isEqual: true }] }
      await send('maintenances', { ...plan, title: 'internal move', publicTitle: 'New version of the shop', startsAt: on(0), endsAt: on(1) })
      await send('maintenances', { ...plan, title: 'Upgrade of the switches', startsAt: on(5), endsAt: on(6.5) })
      await start('around', 'ba-display', around, '--config', file('around.yml', servers + `incidents: {url: "http://127.0.0.1:${incidents}"}
status: {url: "http://127.0.0.1:${products}"}
screens:
  - {name: hall, title: Hall}
  - {name: team, title: Team, internal_details: true, theme: light, matchers: ['team!="extra"']}
  - {name: quiet, title: Laboratory, matchers: ['team="lab"']}
web: {listen: "127.0.0.1:${around}"}
`))
      const go = name => page.go(`http://127.0.0.1:${around}/ba-display/${name}`)
      const lines = () => page.js(`[...document.querySelectorAll('.line')].map(e => e.innerText.replace(/\\s+/g, ' '))`)
      // Each line is whole, and the last item of each one is on the screen.
      const whole = () => page.js(`[...document.querySelectorAll('.line')].every(e => e.scrollWidth <= e.clientWidth && [...e.children].every(c => c.getBoundingClientRect().right <= innerWidth))`)
      await go('hall')
      await has('Slow orders')
      await has('Online shop')
      const [first, second, third] = await lines()
      assert.match(first, /^Incident #2 now Incident #1 Slow orders investigating · now$/)
      assert.match(second, /^Maintenance New version of the shop until .* Planned #2 .*, for 1h 30m$/)
      assert.match(third, /^Online shop unavailable 31m Search degraded 12m Payments ok /)
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.tile')].slice(0, 4).map(e => e.querySelector('h2').innerText + (e.querySelector('.taken')?.innerText ?? ''))`), ['HostDown', 'DiskFull#2', 'QueueStuck#1', 'HighLatency'])
      await hasNot('internal move')
      for (const [width, height] of [[1920, 1080], [1080, 1920], [1280, 720], [800, 480], [3840, 2160]]) {
        await page.size(width, height)
        await sleep(1200)
        assert(await fits() && await whole(), `does not fit in ${width}x${height}`)
        assert.equal((await lines()).length, 3)
        if (width === 1920 || width === 800) await shot('around-' + width)
      }
      await page.size(1920, 1080)
      await go('team')
      await has('The orders wait: the worker is down')
      await has('internal move')
      assert.equal(await page.js('document.querySelectorAll("img").length'), 0)
      assert(await fits() && await whole())
      await shot('around-team')
      await go('quiet')
      await has('No alert')
      await has('Online shop')
      await hasNot('All is well.') // For the alerts of this screen only.
      children.status.kill()
      children.incident.kill()
      await has('does not answer: the incidents and maintenances may be old.')
      await has('does not answer: the state of the products may be old.')
      await has('Slow orders')
      assert(await fits() && await whole())
      await shot('around-down')
      children.around.kill()
    },
    async 'a logo and colors, which take nothing from the alerts'() {
      const usual = fs.readFileSync(config, 'utf8')
      const svg = color => `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 48"><style>.a{fill:${color}}</style><circle class="a" cx="24" cy="24" r="22"/><path style="fill:${color}" d="M60 12h132v24h-132z"/></svg>`
      file('logo.svg', svg('#0b3d91'))
      file('logo-dark.svg', svg('#ffcc00'))
      const reload = async content => {
        fs.writeFileSync(config, content)
        children.display.kill('SIGHUP')
      }
      const mainBox = () => page.js(`(({ x, y, width, height }) => [x, y, width, height].map(Math.round))(document.getElementById('main').getBoundingClientRect())`)
      const style = (of, name) => page.js(`getComputedStyle(document.querySelector(${JSON.stringify(of)}))[${JSON.stringify(name)}]`)
      const sizes = [[1920, 1080], [3840, 2160], [1080, 1920], [1280, 720], [800, 480]]
      const levels = () => page.js(`[...document.querySelectorAll('.tile')].map(e => getComputedStyle(e).borderLeftColor).join()`)
      await visit('office')
      await has('HostDown')
      const [boxes, bars] = [[], await levels()]
      for (const [width, height] of sizes) {
        await page.size(width, height)
        await sleep(1100)
        boxes.push([await mainBox(), await titles()])
      }
      await page.size(1920, 1080)
      await sleep(1100)
      // The page of a screen is never loaded again: it finds its logo by itself.
      await page.js('void (window.same = true)')
      await reload(usual.replace('screens:', `brand:
  logo: logo.svg
  logo_dark: logo-dark.svg
  light: {background: "#eef2fa", text: "#10203c"}
  dark: {background: "#0b1220", header: "#0b3d91"}
screens:
  - {name: plain, title: Plain, brand: {}}`))
      await page.until(`document.querySelector('.logo')?.naturalWidth > 0`)
      assert(await page.js('window.same'), 'the page was loaded again')
      assert.equal(await levels(), bars)
      assert.equal(await style('body', 'backgroundColor'), 'rgb(11, 18, 32)')
      assert.equal(await style('#top', 'backgroundColor'), 'rgb(11, 61, 145)')
      assert.equal(await style('h1', 'color'), 'rgb(255, 255, 255)')
      await page.js(`void (window.logo = document.querySelector('.logo'))`)
      for (const [i, [width, height]] of sizes.entries()) {
        await page.size(width, height)
        await sleep(1100)
        assert.deepEqual([await mainBox(), await titles()], boxes[i], `the logo takes some room in ${width}x${height}`)
        assert(await fits(), `not everything fits in ${width}x${height}`)
        assert(await page.js(`(() => {
          const [logo, title] = ['.logo', 'h1'].map(q => document.querySelector(q))
          const top = document.getElementById('top').getBoundingClientRect()
          return title.scrollWidth <= title.clientWidth && [...document.querySelectorAll('#top > *')].every(e => e.getBoundingClientRect().right <= top.right + 1)
        })()`), `the title or the numbers are cut in ${width}x${height}`)
        if (i === 0 || i === 2) await shot('brand-' + width)
      }
      assert(await page.js(`window.logo === document.querySelector('.logo')`), 'the logo is drawn again each second')
      await page.size(1920, 1080)
      // Another theme, with its own logo.
      await visit('web')
      await page.until(`document.querySelector('.logo')?.naturalWidth > 0`)
      await sleep(300)
      assert.equal(await style('body', 'backgroundColor'), 'rgb(238, 242, 250)')
      assert.equal(await page.js(`document.body.classList.contains('band')`), false)
      await shot('brand-light')
      // No screen has the logo of the others if it does not want it.
      await visit('plain')
      await has('HostDown')
      assert.equal(await page.js(`document.querySelectorAll('.logo').length`), 0)
      assert.equal(await style('body', 'backgroundColor'), 'rgb(18, 24, 21)')
      // The colors go away without loading the page again.
      await visit('office')
      await page.until(`document.querySelector('.logo')`)
      await reload(usual)
      await page.until(`!document.querySelector('.logo')`)
      assert.equal(await style('body', 'backgroundColor'), 'rgb(18, 24, 21)')
      assert.equal(await style('h1', 'color'), 'rgb(230, 235, 231)')
    },
    async 'values and small graphs'() {
      const [source, display] = [await freePort(), await freePort()]
      const queries = { orders: at => 60 + 30 * Math.sin(at / 700), disk: () => 93.456, latency: at => 0.2 + (at % 900) / 9000, big: () => 1234567, tiny: () => 0.00001234, zero: () => 0, gap: at => at % 1800 < 600 ? null : 5, none: () => null }
      let down = false
      const metrics = http.createServer((request, response) => {
        let body = ''
        request.on('data', data => { body += data }).on('end', () => {
          if (down) return response.writeHead(503).end()
          const form = new URLSearchParams(body), value = queries[form.get('query')]
          const point = at => value(at) === null ? [] : [[at, String(value(at))]]
          let data
          if (request.url.endsWith('query_range')) {
            const [start, end, step] = [Date.parse(form.get('start')) / 1000, Date.parse(form.get('end')) / 1000, Number(form.get('step'))]
            const values = Array.from({ length: (end - start) / step + 1 }, (_, i) => point(start + i * step)).flat()
            data = { resultType: 'matrix', result: values.length ? [{ metric: {}, values }] : [] }
          } else data = { resultType: 'vector', result: point(Date.now() / 1000).map(value => ({ metric: {}, value })) }
          response.setHeader('Content-Type', 'application/json')
          response.end(JSON.stringify({ status: 'success', data }))
        })
      }).listen(source, '127.0.0.1')
      try {
        const names = Object.keys(queries)
        await start('values', 'ba-display', display, '--config', file('values.yml', `servers: [{name: paris, url: "http://127.0.0.1:${server}"}]
refresh_interval: 1s
datasources: [{name: metrics, type: prometheus, url: "http://127.0.0.1:${source}"}]
values:
  - {name: orders, title: Orders, query: orders, unit: per minute, decimals: 0, graph: 3h, thresholds: {critical: '< 10', high: '< 40'}}
  - {name: disk, title: Disk of the database, query: disk, unit: '%', decimals: 1, thresholds: {critical: '> 90', medium: '> 80'}}
  - {name: latency, title: '${attack}', query: latency, unit: s, graph: 1h, thresholds: {medium: '> 0.1'}}
${names.slice(3).map(name => `  - {name: ${name}, query: ${name}${name === 'gap' ? ', graph: 3h' : ''}}`).join('\n')}
screens:
  - {name: all, title: Shop}
  - {name: three, title: Shop, values: [orders, disk, latency], theme: light}
  - {name: well, title: Laboratory, values: [zero], matchers: ['team="lab"']}
  - {name: bad, title: Laboratory, values: [disk], matchers: ['team="lab"']}
web: {listen: "127.0.0.1:${display}"}
`))
        const go = name => page.go(`http://127.0.0.1:${display}/ba-display/${name}`)
        const now = () => page.js(`[...document.querySelectorAll('.value')].map(e => [...e.querySelectorAll('h2, .now, .why')].map(e => e.innerText).join(' ').replace(/\\s+/g, ' '))`)
        // The numbers, their reasons and their graphs are whole. Only a long title can be cut.
        const whole = () => page.js(`[...document.querySelectorAll('.value')].every(e => { const b = e.getBoundingClientRect(); return b.right <= innerWidth && b.bottom <= innerHeight && e.scrollHeight <= e.clientHeight + 1 && [...e.querySelectorAll('.now, .why, .span')].every(c => c.scrollWidth <= c.clientWidth) })`)
        await go('all')
        await has('Disk of the database')
        await page.until(`document.querySelectorAll('.value svg').length === 3`)
        await has('No data') // All of them have their first answer.
        await hasNot('Waiting for the first answer')
        const list = await now()
        assert.match(list[0], /^Orders \d\d per minute( high: < 40)?$/)
        assert.equal(list[1], 'Disk of the database 93.5 % critical: > 90')
        assert.match(list[2], /^<img .* 0\.\d+ s medium: > 0\.1$/)
        assert.deepEqual(list.slice(3, 6).concat(list[7]), ['big 1.235M', 'tiny 1.23e-5', 'zero 0', 'none – No data'])
        assert.equal(await page.js('document.querySelectorAll("img").length'), 0)
        // The holes of a graph. It has only the number of now until its points are read.
        await page.until(`document.querySelectorAll('.value')[6].querySelector('.trend')?.getAttribute('d').split('M').length >= 6`)
        for (const [width, height] of [[1920, 1080], [1080, 1920], [1280, 720], [800, 480], [3840, 2160]]) {
          await page.size(width, height)
          await sleep(1200)
          assert(await fits() && await whole(), `does not fit in ${width}x${height}`)
          await shot('values-' + width)
        }
        await page.size(1920, 1080)
        await go('three')
        await has('per minute')
        await sleep(1200)
        assert(await fits() && await whole())
        await shot('values-three')
        await go('bad')
        await has('No alert')
        await hasNot('All is well.')
        await go('well')
        await has('All is well.')
        await go('three')
        await has('per minute')
        down = true
        await has('No answer since')
        assert((await now()).every(text => / – No answer since /.test(text)), String(await now()))
        await page.until(`document.querySelectorAll('.value svg').length === 2`) // The past is still true.
        await shot('values-down')
        down = false
        await has('93.5')
        children.values.kill()
        await page.until(`[...document.querySelectorAll('.value')].every(e => /– No answer$/.test(e.innerText.replace(/\\s+/g, ' ').trim())) && !document.querySelector('.value svg')`)
      } finally {
        metrics.close()
        metrics.closeAllConnections()
      }
    },
    async 'several screens in turn'() {
      await visit('wall')
      await has('Screen ')
      const title = () => page.js(`document.querySelector('h1').innerText + ', ' + document.querySelector('#more span').innerText`)
      const seen = []
      for (const until = Date.now() + 17000; Date.now() < until; await sleep(200)) {
        const now = await title()
        if (seen.at(-1) !== now) seen.push(now)
      }
      assert(seen.length >= 4 && new Set(seen).size === 3, seen.join('; '))
      for (const [i, one] of seen.entries()) assert.match(one, [/^Laboratory, Screen 1 of 3$/, /^Shop, Screen 2 of 3$/, /^Laboratory, Screen 3 of 3$/][(['1', '2', '3'].indexOf(seen[0].at(-6)) + i) % 3])
      await shot('rotation')
    },
    async 'a serious alert stops the turns'() {
      const serious = (team, level = 'critical', end = 60) => alert({ alertname: 'Down', level, team }, `${team} is down`, 0, end)
      const shown = () => page.js(`document.querySelector('h1').innerText + ', ' + document.querySelector('#more span').innerText`)
      const stays = async (want, time) => {
        for (const until = Date.now() + time; Date.now() < until; await sleep(200)) assert.equal(await shown(), want)
      }
      await post([serious('shop', 'high')]) // Not serious enough.
      await sleep(6500)
      assert.match(await shown(), /Screen \d of 3$/)
      for (const team of ['lab', 'shop']) { // Each one is shown at once, even if another one is already serious.
        await post([serious(team)])
        await has(`${team} is down`)
        assert.match(await shown(), /, Stays here: 1 serious alert$/)
        if (team === 'lab') await stays('Laboratory, Stays here: 1 serious alert', 7000)
      }
      assert(await fits())
      await shot('rotation-serious')
      await page.until(`document.querySelector('h1').innerText === 'Laboratory'`) // Both of them in turn.
      const over = team => ({ ...serious(team), endsAt: new Date(Date.now() - 1000).toISOString(), startsAt: new Date(Date.now() - 60000).toISOString() })
      await post([over('lab')])
      await page.until(`document.querySelector('h1').innerText === 'Shop'`)
      await sleep(1500)
      await stays('Shop, Stays here: 1 serious alert', 7000)
      await post([over('shop')])
      await page.until(`/Screen \\d of 3/.test(document.querySelector('#more span').innerText)`)
      await post([{ ...serious('shop', 'high'), endsAt: new Date(Date.now() - 1000).toISOString(), startsAt: new Date(Date.now() - 60000).toISOString() }])
    },
    async 'a month of turns, and a clock that jumps'() {
      const result = await page.js(`(async () => {
        const { rotation } = await import(new URL('rotation.js', location.href))
        const real = [Date.now, performance.now]
        let wall = 1767225600000, steady = 0
        Date.now = () => wall
        performance.now = () => steady
        try {
          const choose = rotation(), screen = (name, serious = 0, seriousAt) => ({ serious, seriousAt, view: { name } })
          const turns = [{ screen: 'a', seconds: 30 }, { screen: 'b', seconds: 60 }, { screen: 'a', seconds: 10 }]
          const quiet = { turns, screens: [screen('a'), screen('b')] }
          const times = { a: 0, b: 0 }, pages = { a: new Set(), b: new Set() }
          let last = {}, errors = 0
          for (let s = 0; s < 30 * 86400; s++, wall += 1000, steady += 1000) {
            const { view, seconds } = choose(quiet)
            times[view.name]++
            pages[view.name].add(Math.floor(seconds / 7) % 11)
            if (last[view.name] !== undefined && Math.abs(seconds - last[view.name] - 1) > 0.01) errors++
            last[view.name] = seconds
          }
          // The clock goes back by a year during a serious alert.
          const both = { turns, screens: [screen('a', 1, '2026-01-01T00:00:00Z'), screen('b', 1, '2026-01-01T00:00:00.5Z')] }
          const order = []
          for (let s = 0; s < 300; s++, steady += 1000) {
            if (s === 50) wall -= 365 * 86400000
            const name = choose(both).view.name
            if (order.at(-1) !== name) order.push(name)
          }
          const again = choose({ turns, screens: [screen('a', 2, '2026-01-01T00:01:00Z'), both.screens[1]] })
          return { times, pages: [pages.a.size, pages.b.size], errors, order: order.join(''), again: again.view.name + again.seconds + again.note }
        } finally {
          [Date.now, performance.now] = real
        }
      })()`)
      assert.deepEqual(result, { times: { a: 1036800, b: 1555200 }, pages: [11, 11], errors: 0, order: 'bababab', again: 'a0Stays here: 2 serious alerts' })
    },
    async 'a network that loses everything'() {
      await visit('wall')
      await has('Screen ')
      await page.js(`(() => { // A request that never ends, unless the page gives up.
        const real = window.fetch
        window.fetch = (path, options) => new Promise((_, reject) => {
          const abort = () => reject(new Error('aborted'))
          options.signal.addEventListener('abort', abort)
          window.giveBack = () => { window.fetch = real; abort() }
        })
      })()`)
      for (let i = 0; i < 230 && !(await page.js('document.body.innerText')).includes('not up to date since'); i++) await sleep(100)
      await has('ba-display does not answer.')
      await has('Screen ') // It still turns, with what it knows.
      await page.js('giveBack()')
      await page.until(`!document.body.innerText.includes('not up to date since')`)
    },
    async 'a map with places'() {
      await visit('office') // The page before can be of another program.
      // A plan with a door at 25% and 50%, without any width: only its proportions.
      file('plan.svg', '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 800 500"><rect width="800" height="500" fill="#dfe7e2"/><path d="M40 40h320v420H40zM420 40h340v180H420zM420 270h340v190H420z" fill="#fff" stroke="#567" stroke-width="6"/><circle cx="200" cy="250" r="4" fill="red"/></svg>')
      const usual = fs.readFileSync(config, 'utf8')
      const reload = content => { fs.writeFileSync(config, content); children.display.kill('SIGHUP') }
      const crowd = Array.from({ length: 30 }, (_, i) => `        - {name: Rack ${i}, x: ${70 + i % 6}, y: ${60 + Math.floor(i / 6) * 1.5}, matchers: ['rack="${i}"']}`).join('\n')
      reload(usual.replace('screens:', `screens:
  - name: plan
    matchers: ['team!="extra"']
    title: Server room
    map:
      image: plan.svg
      places:
        - {name: Door, x: 25, y: 50, matchers: ['host="web-3"']}
        - {name: Databases, x: 70, y: 25, matchers: ['host=~"db-.*"']}
        - {name: Next to the databases, x: 72, y: 26, matchers: ['queue="orders"']}
        - {name: ${JSON.stringify(attack)}, x: 100, y: 100, matchers: ['alertname="Strange"']}
        - {name: Quiet corner, x: 55, y: 80, matchers: ['host="none"']}
  - name: crowd
    matchers: ['team!="extra"']
    theme: light
    map:
      image: plan.svg
      places:
${crowd}`))
      await page.until(`fetch('/api/ba-display/v1/screens/plan').then(r => r.ok)`)
      await visit('plan')
      await page.until(`document.querySelector('.picture img')?.naturalWidth > 0`)
      const boxes = `[...document.querySelectorAll('.place')]`
      const tidy = () => page.js(`(() => {
        const box = e => e.getBoundingClientRect(), plan = box(document.querySelector('.plan'))
        const all = ${boxes}.map(box)
        const apart = (a, b) => a.right <= b.left + 1 || b.right <= a.left + 1 || a.bottom <= b.top + 1 || b.bottom <= a.top + 1
        return all.every((a, i) => a.left >= plan.left - 1 && a.right <= plan.right + 1 && a.top >= plan.top - 1 && a.bottom <= plan.bottom + 1 && all.every((b, j) => i === j || apart(a, b))
          && [...document.querySelectorAll('.dot')].every(d => apart(a, box(d))))
      })()`)
      const told = () => page.js(`${boxes}.map(e => e.innerText.replace(/\\s+/g, ' ')).sort()`)
      assert.deepEqual(await told(), [attack + ' without level', 'Databases critical · 3 alerts', 'Door critical', 'Next to the databases high', 'Quiet corner'])
      assert.equal(await page.js(`document.querySelector('.elsewhere').innerText`), 'Not on the map: medium')
      assert.deepEqual(await titles(), ['HostDown', 'DiskFull', 'QueueStuck', 'HighLatency', 'Strange'])
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.tile .labels b')].map(e => e.innerText)`), ['Door', 'Databases', 'Next to the databases', 'Not on the map', attack])
      // The dot is where the picture has its door, whatever the size of the screen is.
      const exact = () => page.js(`(() => {
        const picture = document.querySelector('.picture').getBoundingClientRect(), image = document.querySelector('.picture img')
        const near = [...document.querySelectorAll('.dot')].map(d => d.getBoundingClientRect()).map(d => [(d.left + d.width / 2 - picture.left) / picture.width, (d.top + d.height / 2 - picture.top) / picture.height])
        return Math.abs(picture.width / picture.height - 1.6) < 0.01 && near.some(([x, y]) => Math.abs(x - 0.25) < 0.005 && Math.abs(y - 0.5) < 0.005)
      })()`)
      for (const [width, height] of [[1920, 1080], [3840, 2160], [1280, 720], [1080, 1920], [800, 600]]) {
        await page.size(width, height)
        await sleep(1200)
        assert(await fits() && await tidy() && await exact(), `the plan at ${width}x${height}`)
        await shot(`map-${width}`)
      }
      await page.size(1920, 1080)
      // Thirty places in a corner: all the alerts are there.
      await post(Array.from({ length: 30 }, (_, i) => alert({ alertname: 'RackHot', level: i % 3 ? 'medium' : 'critical', rack: String(i) }, 'Too hot', 5)))
      await visit('crowd')
      await page.until(`${boxes}.length === 30 && document.querySelectorAll('.place b').length === 30`)
      assert(await fits() && await tidy(), 'the crowd')
      await shot('map-crowd')
      await post(Array.from({ length: 30 }, (_, i) => alert({ alertname: 'RackHot', level: i % 3 ? 'medium' : 'critical', rack: String(i) }, 'Too hot', 5, -1)))
      await page.until(`document.querySelectorAll('.place b').length === 0`)
      // To write the configuration.
      await visit('plan?grid')
      await page.until(`document.querySelectorAll('.picture .column').length === 10`)
      await page.js(`(() => { const b = document.querySelector('.picture').getBoundingClientRect(); document.querySelector('.plan').dispatchEvent(new PointerEvent('pointermove', { clientX: b.left + b.width / 4, clientY: b.top + b.height / 2, bubbles: true })) })()`)
      assert.match(await page.js(`document.querySelector('.pointer').textContent`), /^x: 25(\.1)?, y: (50|49\.9|50\.1)$/)
      await shot('map-grid')
      // Without its picture, the alerts are still there.
      await visit('plan')
      await page.until(`${boxes}.length === 5`)
      await page.js(`(() => {
        const real = window.fetch
        window.fetch = async (...args) => new Response((await (await real(...args)).text()).replace(/map-[0-9a-f]+/g, 'map-0'))
      })()`)
      await has('The picture cannot be shown.')
      assert(await page.js(`${boxes}.length === 5`) && await tidy())
      // Another attempt, ten seconds later, does not take the places away.
      await page.js(`(() => {
        const plan = document.querySelector('.plan'), now = Date.now, requests = () => performance.getEntriesByType('resource').filter(e => e.name.includes('map-0')).length, before = requests()
        window.emptied = false
        new MutationObserver(() => { window.emptied ||= !plan.querySelector('.place') }).observe(plan, { childList: true })
        window.again = () => requests() > before
        Date.now = () => now() + 11000
      })()`)
      await page.until('again()')
      await sleep(1500)
      assert(await page.js(`!emptied && ${boxes}.length === 5`), 'the places leave during another attempt')
      // Nobody knows if a place is quiet when a server does not answer.
      assert.equal(await page.js(`document.querySelectorAll('.dot.quiet').length`), 1)
      reload(fs.readFileSync(config, 'utf8').replace('servers: [', 'servers: [{name: lost, url: "http://127.0.0.1:1"}, '))
      await page.until(`document.querySelector('.dot.unknown')?.innerText === '?' && document.querySelectorAll('.dot.quiet').length === 0`)
      await shot('map-outage')
      reload(usual)
      await visit('office')
      await has('HostDown')
      assert.equal(await page.js(`document.querySelectorAll('.plan').length`), 0)
    },
    async 'a server that stops'() {
      await visit('web')
      await has('QueueStuck')
      children.server.kill()
      await has('paris (since ')
      await has('does not answer: some alerts may be missing or over.')
      await has('QueueStuck')
      await has('outdated')
      assert(await fits())
      await shot('down')
    },
    async 'ba-display stops, then comes back'() {
      children.display.kill()
      await has('This page is not up to date since')
      await has('QueueStuck')
      await start('server', 'bealerted', server, '--alertmanager-config', routing, '--listen', `127.0.0.1:${server}`, '--storage-path', '')
      await start('display', 'ba-display', port, '--config', config)
      await hasNot('not up to date')
      await has('All is well.')
    },
    async 'after an upgrade, the page loads the new files'() {
      await page.js(`(() => {
        window.old = true
        const real = window.fetch
        window.fetch = async (...args) => new Response((await (await real(...args)).text()).replace(/"version":"[^"]*"/, '"version":"new"'))
      })()`)
      await page.until('window.old === undefined')
      await has('All is well.')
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
  // What the browser says of the servers that are stopped on purpose.
  assert.deepEqual(page.problems.filter(p => !/NetworkError|Cross-Origin|can.t establish|other\\.example\\.com|frame-ancestors/.test(p)), [])
} finally {
  await page?.close()
  await Promise.all(Object.values(children).map(child => child.exitCode ?? child.signalCode ?? new Promise(resolve => { child.on('exit', resolve); child.kill() })))
  fs.rmSync(directory, { recursive: true, force: true })
}
