// Uses ba-dashboard as an application of a phone in Firefox, on a real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the pages.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, stop, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-phone-'))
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

const [paris, board, locked, network] = [await freePort(), await freePort(), await freePort(), await freePort()]
const routing = file('routing.yml', 'route: {receiver: ops, group_wait: 1h}\nreceivers: [{name: ops}]\n')
const dashboard = (port, more = '') => `servers: [{name: paris, url: "http://127.0.0.1:${paris}"}, {name: other, url: "http://127.0.0.1:${paris}"}]
refresh_interval: 1s
views: [{name: web, title: Web team, matchers: [team="web"]}, {name: infra, title: The team of the infrastructure, matchers: [team="infra"]}]
web: {listen: "127.0.0.1:${port}"${more}}
`
// Of the password: secret.
const hash = '$2a$04$IwwoRcRrdjLo4uzPm5QdUepZ/2lkeugRH2mmcbLCGVLUPWK..gMau'

// The network of the phone: a proxy that adds a path, and gives nothing if it hangs.
let state = 'up'
const proxy = http.createServer((request, response) => {
  if (state === 'hangs') return
  if (state === 'down') return request.socket.destroy()
  if (state === 502) return response.writeHead(502).end('Bad gateway')
  const target = http.request(`http://127.0.0.1:${board}` + request.url.replace(/^\/phone/, ''), { method: request.method, headers: request.headers }, answer => {
    response.writeHead(answer.statusCode, answer.headers)
    answer.pipe(response)
  })
  target.on('error', () => response.destroy())
  request.pipe(target)
})
await new Promise(resolve => proxy.listen(network, '127.0.0.1', resolve))
const become = next => { state = next; proxy.closeAllConnections() }
const address = `http://127.0.0.1:${network}/phone/ba-dashboard/`

const alert = (labels, summary) => ({ labels, annotations: { summary }, startsAt: new Date(Date.now() - 600000).toISOString(), endsAt: new Date(Date.now() + 3600000).toISOString() })
const fire = async (...list) => assert((await fetch(`http://127.0.0.1:${paris}/api/v2/alerts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(list) })).ok)

const page = await open({ width: 375, height: 700 })
const { click, fill, has, hasNot } = tools(page)
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'phone-' + name + '.png'))
const isOld = () => page.js(`document.querySelector('main').classList.contains('old')`)
const inView = selector => page.js(`(() => { const b = document.querySelector(${JSON.stringify(selector)}).getBoundingClientRect(); return b.height > 0 && b.top >= 0 && b.bottom <= innerHeight })()`)

try {
  await start('paris', 'bealerted', paris, '--alertmanager-config', routing, '--listen', `127.0.0.1:${paris}`, '--storage-path', '')
  await fire(...Array.from({ length: 9 }, (_, i) => alert({ alertname: 'Disk' + i, level: ['critical', 'high', 'medium'][i % 3], team: 'infra' }, `The disk ${i} is full`)), alert({ alertname: 'Slow', team: 'web' }, 'The shop is slow'))
  await start('board', 'ba-dashboard', board, '--config', file('board.yml', dashboard(board)))
  await start('locked', 'ba-dashboard', locked, '--config', file('locked.yml', dashboard(locked, `, basic_auth_users: {alex: "${hash}"}`)))

  const steps = {
    async 'what a phone needs to install the page'() {
      await page.go(address)
      await has('10 alerts')
      const icons = await page.js(`(async () => {
        const link = document.querySelector('link[rel="manifest"]')
        const manifest = await (await fetch(link.href)).json()
        if (new URL(manifest.start_url, link.href).href !== location.origin + location.pathname || manifest.display !== 'standalone') throw new Error('start_url')
        const size = async src => { const image = new Image(); image.src = new URL(src, link.href); await image.decode(); return image.naturalWidth + 'x' + image.naturalHeight }
        return [...await Promise.all(manifest.icons.map(async i => [i.sizes, await size(i.src)])), ['180x180', await size(document.querySelector('link[rel="apple-touch-icon"]').href)]]
      })()`)
      assert.equal(icons.length, 4)
      for (const [said, real] of icons) assert.equal(real, said)
      await page.until(`navigator.serviceWorker.ready.then(r => r.active?.state === 'activated' && r.scope === ${JSON.stringify(address)})`)
      assert.equal(await page.js(`document.querySelector('meta[name="theme-color"]').content`), '#ffffff')
      await page.js(`document.querySelector('[aria-label="Settings"]').click()`)
      await has('Add to Home screen')
      await fill('Theme', 'dark', 'dialog')
      await page.until(`document.querySelector('meta[name="theme-color"]').content === '#1b2420'`)
      await fill('Theme', 'light', 'dialog')
      await page.js(`document.querySelector('dialog').close()`)
    },
    async 'a small screen: the alerts first, the pages under the thumb'() {
      for (const width of [320, 375]) {
        await page.size(width, 700)
        await sleep(100)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
        assert(await inView('.board-card h2'), 'the first card')
        assert(await inView('.header nav a:last-child'), 'the pages')
        await shot('alerts-' + width)
      }
      assert(!await inView('.toolbar .field'), 'a filter')
      await click('Filters', '.toolbar')
      assert(await inView('.toolbar .field'))
      await fill('State', 'all')
      await fill('Filter', 'team=infra')
      await shot('filters')
      await click('Filters', '.toolbar')
      assert(!await inView('.toolbar .field'))
      // A filter that is used is never hidden.
      await has('Filters: All, team=infra')
      await has('9 alerts')
      await click('Alerts', '#nav')
      await hasNot('Filters:')
      await click('The team of the infrastructure', '.views')
      await click('Choose cards')
      await click('All the 9 cards')
      assert(await inView('.choice'))
      await page.js('scrollTo(0, 400)')
      await shot('choice')
      const [choice, nav] = await page.js(`[document.querySelector('.choice').getBoundingClientRect().bottom, document.querySelector('.header nav').getBoundingClientRect().top]`)
      assert(choice <= nav, 'one over the other')
      await click('Cancel', '.choice')
      await page.size(1400, 900)
      assert(await inView('.toolbar .field'), 'a large screen has all its filters')
      await page.size(375, 700)
    },
    async 'a network that fails: the alerts are said to be old, everywhere'() {
      await page.js('scrollTo(0, 600)')
      become('down')
      await has('These alerts are those of')
      assert(await isOld())
      assert(await inView('.outage .notice'), 'also far from the top')
      assert.match(await page.js('document.title'), /^\(\?\) /)
      await shot('old')
      await fire(alert({ alertname: 'New', team: 'infra' }, 'It came during the outage'))
      become('up')
      await has('It came during the outage')
      assert(!await isOld())
      await hasNot('These alerts are those of')
      assert.match(await page.js('document.title'), /^\(10\) /)
    },
    async 'a network that gives nothing: the page does not wait for it'() {
      become('hangs')
      await has('These alerts are those of', 20000)
      assert(await isOld())
      become('up')
      await page.until(`!document.querySelector('main').classList.contains('old')`, 20000)
    },
    async 'a phone that wakes up: what it had is old at once'() {
      become('hangs')
      await page.js(`(() => { const now = Date.now.bind(Date); window.skew = 0; Date.now = () => now() + window.skew })()`)
      await page.js(`(() => { window.skew = 8 * 3600000; document.dispatchEvent(new Event('visibilitychange')) })()`)
      assert(await isOld(), 'without waiting for the network')
      become('up')
      await page.js(`(() => { window.skew += 5000; document.dispatchEvent(new Event('visibilitychange')) })()`)
      await page.until(`!document.querySelector('main').classList.contains('old')`)
    },
    async 'opened without a network: no alert at all, then the page'() {
      for (const problem of ['down', 502]) {
        become(problem)
        page.problems.length = 0
        await page.go(`${address}?${problem}#/?view=web`)
        await has('The alerts are unknown')
        await hasNot('Disk')
        await has('Last try at')
        assert(await page.js(`getComputedStyle(document.querySelector('button')).minHeight === '44px' && document.querySelector('img').naturalWidth > 0`), 'its style and its image')
        if (problem === 'down') await shot('offline')
        become('up')
        await has('The shop is slow', 15000)
        assert.equal(await page.js('location.hash'), '#/?view=web')
      }
      // Nothing of the alerts is kept.
      const kept = await page.js(`(async () => (await Promise.all((await caches.keys()).map(async name => (await (await caches.open(name)).keys()).map(r => new URL(r.url).pathname)))).flat())()`)
      assert.deepEqual(kept.map(p => p.replace('/phone/ba-dashboard/', '')).sort(), ['logo.svg', 'offline.css', 'offline.html', 'offline.js'])
    },
    async 'the application opens the last view again'() {
      await page.before(`() => { const real = window.matchMedia.bind(window); window.matchMedia = query => query.includes('standalone') ? { matches: true } : real(query) }`)
      await page.go(address + '?installed#/?view=web')
      await has('The shop is slow')
      await page.go(address + '?again')
      await page.until(`location.hash === '#/?view=web'`)
      await has('The shop is slow')
      await hasNot('Disk1')
      await click('All alerts', '.views')
      await has('Disk1')
      await page.go(address + '?all')
      await has('Disk1')
      assert.equal(await page.js('location.hash'), '')
    },
    async 'with a password'() {
      await page.go(`http://alex:secret@127.0.0.1:${locked}/ba-dashboard/`)
      await has('11 alerts')
      for (const visit of ['again', 'controlled']) {
        await page.go(`http://127.0.0.1:${locked}/ba-dashboard/?${visit}`)
        await has('11 alerts')
        await page.until(`navigator.serviceWorker.ready.then(r => r.active?.state === 'activated')`)
      }
      assert(await page.js('!!navigator.serviceWorker.controller'))
      assert.equal(await page.js(`fetch(document.querySelector('link[rel="manifest"]').href).then(r => r.status)`), 200)
      await stop(children.locked)
      await page.go(`http://127.0.0.1:${locked}/ba-dashboard/?stopped`)
      await has('The alerts are unknown')
      // The password changes: the browser must ask for it, which it never does for an answer of the worker.
      const other = 'locked.yml', text = fs.readFileSync(path.join(directory, other), 'utf8')
      await start('locked', 'ba-dashboard', locked, '--config', file(other, text.replace('alex: "', 'sam: "')))
      const asked = page.go(`http://127.0.0.1:${locked}/ba-dashboard/?changed`).then(() => 'opened', () => 'closed')
      assert.equal(await Promise.race([asked, sleep(3000).then(() => 'asks')]), 'asks')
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
  assert.deepEqual(page.problems.filter(p => !/NetworkError|can.t establish|502|interrupted|aborted/.test(p)), [], 'errors in the console')
} finally {
  await Promise.all([page?.close(), ...Object.values(children).map(stop)])
  proxy.close()
  proxy.closeAllConnections()
  fs.rmSync(directory, { recursive: true, force: true })
}
