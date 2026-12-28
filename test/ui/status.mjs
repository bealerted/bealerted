// Shows the page of ba-status in Firefox, on a real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the page.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import http from 'node:http'
import net from 'node:net'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, stop, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-status-'))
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
// The one of "secret".
const hash = '$2a$04$IwwoRcRrdjLo4uzPm5QdUepZ/2lkeugRH2mmcbLCGVLUPWK..gMau'
const started = new Date(Date.now() - 90 * 60000)
const alert = (labels, over) => ({ labels, startsAt: started.toISOString(), endsAt: new Date(Date.now() + (over ? -1000 : 3600000)).toISOString() })
const post = (...alerts) => fetch(`http://127.0.0.1:${server}/api/v2/alerts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(alerts) }).then(r => assert(r.ok))
const routing = file('routing.yml', 'route: {receiver: ops, group_wait: 1h}\nreceivers: [{name: ops}]\n')
const configuration = page => `servers: [{name: paris, url: "http://127.0.0.1:${server}"}]
refresh_interval: 1s
products:
  - name: shop
    title: Online shop
    description: Orders and payments
    delay: 2s
    unavailable: [{matchers: [alertname="ShopDown"]}]
    degraded: [{matchers: [alertname="ShopSlow"]}]
  - {name: api, title: API, delay: 2s, degraded: [{matchers: [alertname="ApiErrors"]}]}
  - {name: strange, title: '${attack}', delay: 2s, degraded: [{matchers: [alertname="Never"]}]}
page:
${page}
web: {listen: "127.0.0.1:${port}"}
`
const config = file('ba-status.yml', configuration('  title: Example status'))
const servers = ['server', 'bealerted', server, '--alertmanager-config', routing, '--listen', `127.0.0.1:${server}`, '--storage-path', '']

// A small SMTP server, which keeps the messages.
const mails = []
const smtp = net.createServer(socket => {
  let [text, inside] = ['', false]
  socket.on('error', () => {})
  socket.write('220 ready\r\n')
  socket.on('data', data => {
    text += data
    for (let end; (end = text.indexOf(inside ? '\r\n.\r\n' : '\r\n')) >= 0;) {
      const part = text.slice(0, end)
      text = text.slice(end + (inside ? 5 : 2))
      if (inside) mails.push(part)
      const start = !inside && part === 'DATA'
      socket.write(start ? '354 go\r\n' : '250 OK\r\n')
      inside = start
      if (part === 'QUIT') socket.end()
    }
  })
})

// The last days of the shop: 70 days without a problem, except some. Each day has its minutes, in UTC.
const today = Math.floor(Date.now() / 86400000)
const days = Object.fromEntries(Array.from({ length: 71 }, (_, i) => [today - i, '1440o']))
Object.assign(days, { [today - 12]: '600o12u828o', [today - 13]: '300o200d940o', [today - 30]: '1000o440-', [today - 31]: '90-1350o', [today - 50]: '100o65u35d1240o' })
// This minute is known too: ba-status may only start in the next one. Nothing is known after it.
const known = Math.floor(Date.now() / 60000) % 1440 + 1
days[today] = `${known}o${1440 - known}-`
fs.mkdirSync(path.join(directory, 'ba-status-data'))
file('ba-status-data/history.json', JSON.stringify({ version: 1, savedAt: new Date(), data: { products: { shop: { since: (today - 70) * 1440, days } }, fixes: {} } }))

let page, click, fill, has, hasNot
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'status-' + name + '.png'))
const states = () => page.js(`[...document.querySelectorAll('.state p:first-child')].map(e => e.innerText)`)
// A page in the background, then in front again, does not wait for the next interval.
const refresh = () => page.js(`void document.dispatchEvent(new Event('visibilitychange'))`)
async function becomes(text) {
  for (let i = 0; i < 60; i++) {
    await refresh()
    await sleep(150)
    if (await page.js(`document.body.innerText.includes(${JSON.stringify(text)})`)) return
  }
  throw new Error(`the page has no ${text}: ${await page.js('document.body.innerText')}`)
}

try {
  page = await open({ width: 1000, height: 760 })
  ;({ click, fill, has, hasNot } = tools(page))
  await start(...servers)
  await start('status', 'ba-status', port, '--config', config)

  const steps = {
    async 'all is well, no HTML'() {
      await page.go(`http://127.0.0.1:${port}/`)
      await becomes('All products are operational')
      assert.equal(await page.js('location.pathname'), '/ba-status/')
      assert.deepEqual(await states(), ['Operational', 'Operational', 'Operational'])
      assert.equal(await page.js('document.title'), 'Example status')
      assert.equal(await page.js('document.querySelectorAll("img").length'), 0)
      await has(attack)
      await shot('operational')
    },
    async 'the last days'() {
      const past = `document.querySelector('.past')`
      const date = n => page.js(`new Intl.DateTimeFormat('en', { dateStyle: 'medium', timeZone: 'UTC' }).format(new Date(${(today - n) * 86400000}))`)
      // 77 minutes of about 101,000.
      assert.match(await page.js(`${past}.querySelector('.percent').innerText`), /^Availability: 99\.92%$/)
      assert.deepEqual(await page.js(`[...${past}.querySelectorAll('.ends time')].map(e => e.innerText)`), [await date(89), await date(0)])
      await page.js(`${past}.querySelector('summary').focus()`)
      await page.js(`${past}.querySelector('summary').click()`)
      const lines = await page.js(`[...${past}.querySelectorAll('li')].map(e => e.innerText.replace(/\\s+/g, ' '))`)
      assert.deepEqual(lines, [`${await date(12)} Unavailable 12 min`, `${await date(13)} Degraded 3 h 20 min`, `${await date(30)} Unknown 7 h 20 min`, `${await date(31)} Unknown 1 h 30 min`, `${await date(50)} Unavailable 1 h 05 min Degraded 35 min`])
      // A worse day has a lower bar.
      const height = state => page.js(`${past}.querySelector('path.${state}').getBBox().height`)
      assert.deepEqual([await height('operational'), await height('degraded'), await height('unavailable'), await height('none')], [40, 26, 12, 2])
      await page.size(1000, 1300)
      await shot('days')
      await page.size(320, 1300)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'cut')
      await shot('days-phone')
      await page.size(1000, 760)
      // Everything is there without JavaScript.
      const text = await fetch(`http://127.0.0.1:${port}/ba-status/`).then(r => r.text())
      for (const part of ['99.92%', 'Unavailable 12 min', 'Days with a problem']) assert(text.includes(part), part)
    },
    async 'the page changes by itself, with the time of the customer'() {
      await post(alert({ alertname: 'ApiErrors', host: 'db-7' }))
      await becomes('Some products are degraded')
      await post(alert({ alertname: 'ShopDown', host: 'db-7' }))
      await becomes('Some products are unavailable')
      assert.deepEqual(await states(), ['Unavailable', 'Degraded', 'Operational'])
      const time = await page.js(`new Intl.DateTimeFormat('en', { dateStyle: 'medium', timeStyle: 'short' }).format(new Date(${+started}))`)
      await has('since ' + time)
      assert(!(await page.js('document.documentElement.outerHTML')).match(/db-7|ShopDown|paris/), 'the page shows the alerts')
      await shot('unavailable')
    },
    async 'on a phone, nothing is cut'() {
      for (const width of [320, 375]) {
        await page.size(width, 760)
        assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), `cut at ${width}`)
      }
      await shot('phone')
      await page.size(1000, 760)
    },
    async 'the end of the alerts'() {
      await post(alert({ alertname: 'ShopDown', host: 'db-7' }, true), alert({ alertname: 'ApiErrors', host: 'db-7' }, true))
      await becomes('All products are operational')
      await hasNot('since')
    },
    async 'a bealerted that stops: nobody knows'() {
      await stop(children.server)
      await becomes('The state of some products is unknown')
      assert.deepEqual(await states(), ['Unknown', 'Unknown', 'Unknown'])
      await shot('unknown')
      await start(...servers)
      await becomes('All products are operational')
    },
    async 'ba-status stops, then comes back in another language'() {
      await stop(children.status)
      await becomes('This page is not up to date since')
      await has('All products are operational')
      assert(await page.js('getComputedStyle(document.getElementById("summary")).opacity < 0.5'), 'an old state looks like the current one')
      await shot('lost')
      file('ba-status.yml', configuration('  title: État des services\n  language: fr\n  texts:\n    all_operational: Tous les services fonctionnent\n    since: depuis le {time}'))
      await start('status', 'ba-status', port, '--config', config)
      await becomes('Tous les services fonctionnent')
      await hasNot('not up to date')
      assert.equal(await page.js('document.title'), 'État des services')
      await post(alert({ alertname: 'ShopSlow' }))
      await page.go(`http://127.0.0.1:${port}/ba-status/`)
      await becomes('depuis le')
      const time = await page.js(`new Intl.DateTimeFormat('fr', { dateStyle: 'medium', timeStyle: 'short' }).format(new Date(${+started}))`)
      await has('depuis le ' + time)
    },
  }
  Object.assign(steps, {
    async 'the incidents and the maintenances of ba-incident'() {
      const incidents = await freePort()
      await start('incident', 'ba-incident', incidents, '--config', file('ba-incident.yml', `servers: [{name: paris, url: "http://127.0.0.1:${server}"}]
web: {listen: "127.0.0.1:${incidents}"}
`))
      const send = async (path, body) => {
        const answer = await fetch(`http://127.0.0.1:${incidents}/api/ba-incident/v1/${path}`, { method: 'POST', body: JSON.stringify({ author: 'alex', ...body }) })
        assert(answer.ok, await answer.text())
      }
      const say = { public: true, publicTitle: 'Slow payments ' + attack }
      await send('incidents', { title: 'internal', text: 'Some payments take more than a minute.\nWe look for the cause.', ...say })
      await send('incidents/1/messages', { text: 'The database was full. We make room.', status: 'identified', ...say })
      const on = hours => new Date(Date.now() + hours * 3600000).toISOString()
      const plan = { title: 'internal', servers: ['paris'], matchers: [{ name: 'a', value: 'b', isEqual: true }] }
      await send('maintenances', { ...plan, publicTitle: 'New version of the shop', publicText: 'Orders stop for 10 minutes.', startsAt: on(0), endsAt: on(1) })
      await send('maintenances', { ...plan, publicTitle: 'Move to another site', startsAt: on(48), endsAt: on(50) })
      await stop(children.status)
      file('ba-status.yml', configuration('  title: Example status') + `incidents: {url: "http://127.0.0.1:${incidents}"}\n`)
      await start('status', 'ba-status', port, '--config', config)
      await page.go(`http://127.0.0.1:${port}/ba-status/`)
      await becomes('The database was full')
      await has('In progress')
      await has('Move to another site')
      await hasNot('internal')
      assert.equal(await page.js('document.querySelectorAll("img").length'), 0)
      await page.size(1000, 1100)
      await shot('incidents')
      const links = await page.js(`[...document.querySelectorAll('footer p a')].map(e => e.innerText + ' ' + new URL(e.href).pathname)`)
      assert.deepEqual(links, ['RSS feed /ba-status/feed.xml', 'Calendar of the maintenances /ba-status/maintenances.ics'])
      const feed = await fetch(`http://127.0.0.1:${port}/ba-status/feed.xml`).then(r => r.text())
      const calendar = await fetch(`http://127.0.0.1:${port}/ba-status/maintenances.ics`).then(r => r.text())
      if (process.env.SHOTS) for (const [name, text] of [['feed.xml', feed], ['maintenances.ics', calendar]]) fs.writeFileSync(path.join(process.env.SHOTS, name), text)
      assert(!(feed + calendar).includes('internal'), 'the feeds have what is for the team')
      assert.equal(await page.js(`[...new DOMParser().parseFromString(${JSON.stringify(feed)}, 'text/xml').querySelectorAll('item')].length`), 4)
      assert.equal(calendar.match(/BEGIN:VEVENT/g).length, 2)
      await page.size(320, 760)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'cut')
      await page.size(1000, 760)
      await send('incidents/1/messages', { text: 'All is well again.', status: 'resolved', ...say })
      await becomes('Resolved incidents')
      await hasNot('All is well again.')
      await page.js(`void (document.querySelector('#history details').open = true)`)
      await has('All is well again.')
      // What is opened stays so when the page changes.
      await send('incidents', { title: 'internal', text: 'Again.', status: 'resolved', ...say, publicTitle: 'Another one' })
      await becomes('Another one')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('#history details')].map(e => e.open)`), [false, true])
      await shot('history')
    },
    async 'a customer asks to be told'() {
      await new Promise(resolve => smtp.listen(0, '127.0.0.1', resolve))
      await stop(children.status)
      file('ba-status.yml', configuration('  title: Example status') + `subscriptions:
  url: http://localhost:${port}/ba-status/
  browser: true
  email: {smarthost: "127.0.0.1:${smtp.address().port}", from: status@example.com, require_tls: false}
`)
      await start('status', 'ba-status', port, '--config', config)
      // Browsers only trust localhost without https.
      await page.go(`http://localhost:${port}/ba-status/`)
      await post(alert({ alertname: 'ShopSlow' }, true), alert({ alertname: 'ApiErrors' }))
      await becomes('Tell me when it works again')
      await page.until(`(document.dispatchEvent(new Event('visibilitychange')), [...document.querySelectorAll('.subscribe')].map(e => e.dataset.product).join() === 'api')`)
      await shot('subscribe-button')
      await click('Tell me when it works again', '#products')
      await has('Notify me in this browser')
      assert.equal(await page.js(`document.getElementById('subscribe-product').textContent`), 'API')
      await shot('subscribe')
      await click('Send me an email', 'dialog')
      assert.equal(await page.js(`document.getElementById('subscribe-ways').hidden`), false, 'an empty address is sent')
      await page.js(`void (document.getElementById('subscribe-email').value = 'alice@example.com')`)
      await page.size(320, 760)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'cut')
      await shot('subscribe-phone')
      await page.size(1000, 760)
      await click('Send me an email', 'dialog')
      await has('You will know when API works again.')
      await shot('subscribed')
      assert.equal(await page.js(`document.activeElement.id`), 'subscribe-close')
      await click('Close', 'dialog')
      // The browser accepts the script that shows the notifications.
      assert.equal(await page.js(`navigator.serviceWorker.register('push.js').then(() => navigator.serviceWorker.ready).then(r => new URL(r.scope).pathname)`), '/ba-status/')
      // It works again while the window is open.
      await click('Tell me when it works again', '#products')
      await post(alert({ alertname: 'ApiErrors' }, true))
      await becomes('All products are operational')
      await page.js(`void (document.getElementById('subscribe-email').value = 'bob@example.com')`)
      await click('Send me an email', 'dialog')
      await has('API works again')
      assert.equal(await page.js(`document.querySelectorAll('.subscribe').length`), 0)
      for (let i = 0; i < 100 && !mails.length; i++) await sleep(100)
      assert.equal(mails.length, 1)
      assert(mails[0].includes('To: <alice@example.com>') && mails[0].includes('API works again'), mails[0])
      await post(alert({ alertname: 'ShopSlow' }))
    },
    async 'the team corrects the page'() {
      await stop(children.status)
      file('ba-status.yml', configuration('  title: Example status') + `accounts:
  users:
    - {name: alice, password_hash: "${hash}", role: editor}
    - {name: bob, password_hash: "${hash}"}
`)
      await start('status', 'ba-status', port, '--config', config)
      const logIn = async name => {
        await has('Password')
        await fill('Name', name, 'dialog')
        await fill('Password', 'secret', 'dialog')
        await click('Log in', 'dialog')
        await has('Log out')
      }
      await page.go(`http://127.0.0.1:${port}/ba-status/team`)
      await logIn('bob')
      await has('Because of: alert ShopSlow')
      assert.equal(await page.js(`document.querySelectorAll('.product button').length`), 0)
      await click('Log out', '#controls')
      await logIn('alice')
      const correct = `document.querySelector('[data-key="correct shop"]')`
      await page.until(correct)
      await page.js(`${correct}.click()`)
      assert.equal(await page.js(`document.querySelector('dialog option[value=""]').disabled`), true)
      await fill('Comment, only for the team', attack, 'dialog')
      await shot('correct')
      await click('Correct the page', 'dialog')
      await has('Corrected by alice')
      await has('Without the correction: degraded (alert ShopSlow)')
      await has(attack)
      for (const width of [320, 375]) {
        await page.size(width, 760)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
      }
      await page.size(1000, 760)
      await shot('team')
      // The one of someone else, for ever, then removed.
      await page.js(`${correct}.click()`)
      await fill('The customers see', 'unavailable', 'dialog')
      await fill('For', '', 'dialog')
      await click('Correct the page', 'dialog')
      await has('until someone removes it')
      const seen = () => fetch(`http://127.0.0.1:${port}/ba-status/`).then(r => r.text())
      const customers = await seen()
      assert(customers.includes('Some products are unavailable') && !/alice|ShopSlow|onerror="document.title=1"/.test(customers.replace(/&#34;/g, '')), customers)
      // The past can be corrected too.
      await click('Remove the correction')
      await has('Because of: alert ShopSlow')
      await page.js(`${correct}.click()`)
      await fill('From', 'date', 'dialog')
      await fill('Start', new Date((today - 12) * 86400000).toISOString().slice(0, 16), 'dialog')
      await fill('For', 'date', 'dialog')
      await fill('End', new Date((today - 11) * 86400000).toISOString().slice(0, 16), 'dialog')
      await has('Only the last days of the product change, not its state now.')
      await shot('correct-past')
      await click('Correct the page', 'dialog')
      await page.until(`!document.querySelector('dialog form')`)
      assert(!(await seen()).includes('Unavailable 12 min'))
      await has('Because of: alert ShopSlow')
      assert((await seen()).includes('Some products are degraded'))
      await page.js(`document.querySelector('[aria-label="Audit log"]').click()`)
      await page.until(`document.querySelector('dialog .item')?.innerText.includes('Past corrected')`)
      assert.match(await page.js(`document.querySelector('dialog').innerText`), /Past corrected[^]*Correction set[^]*alice/)
      await shot('audit')
      await page.js(`document.querySelector('dialog [aria-label="Close"]').click()`)
    },
    async 'a product that needs another one, which the customers do not see'() {
      await stop(children.status)
      const accounts = fs.readFileSync(config, 'utf8')
      file('ba-status.yml', accounts.replace('  - {name: api,', `  - {name: database, title: Main database, internal: true, delay: 2s, unavailable: [{matchers: [alertname="DatabaseDown"]}]}
  - {name: payments, title: Payments, depends_on: [{product: database, if_unavailable: degraded}]}
  - {name: api,`))
      await post(alert({ alertname: 'ShopSlow' }, true), alert({ alertname: 'DatabaseDown' }))
      await start('status', 'ba-status', port, '--config', config)
      await page.go(`http://127.0.0.1:${port}/ba-status/`)
      await becomes('Some products are degraded')
      assert.deepEqual(await states(), ['Operational', 'Degraded', 'Operational', 'Operational'])
      assert(!/database/i.test(await page.js('document.documentElement.outerHTML')), 'the page tells the cause')
      await shot('depends')
      await page.go(`http://127.0.0.1:${port}/ba-status/team`)
      await has('Password')
      await fill('Name', 'alice', 'dialog')
      await fill('Password', 'secret', 'dialog')
      await click('Log in', 'dialog')
      await has('Because of: product database: alert DatabaseDown')
      await has('Internal')
      for (const width of [320, 375]) {
        await page.size(width, 760)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
      }
      await page.size(1000, 760)
      await shot('team-depends')
      // A correction of the database corrects those that need it.
      await page.js(`document.querySelector('[data-key="correct database"]').click()`)
      await fill('State', 'operational', 'dialog')
      await click('Correct the page', 'dialog')
      await has('Corrected by alice')
      await hasNot('Because of')
      assert((await fetch(`http://127.0.0.1:${port}/ba-status/`).then(r => r.text())).includes('All products are operational'))
    },
    async 'a page for each customer'() {
      await stop(children.status)
      const one = fs.readFileSync(config, 'utf8')
      file('ba-status.yml', one.replace('page:\n', 'page:\n  products: [shop, api]\n').replace(/^web:/m, `pages:
  - {name: acme, title: Status for Acme, products: [strange, api], texts: {all_operational: All is well at Acme}}
  - {name: globex, title: Status for Globex, products: [payments], language: fr, public: false}
web:`))
      await post(alert({ alertname: 'ShopSlow' }, true), alert({ alertname: 'DatabaseDown' }, true), alert({ alertname: 'ApiErrors' }))
      await start('status', 'ba-status', port, '--config', config)
      const acme = `http://127.0.0.1:${port}/ba-status/acme/`
      await page.go(acme.slice(0, -1))
      await becomes('Some products are degraded')
      assert.equal(await page.js('location.href'), acme)
      assert.deepEqual(await states(), ['Operational', 'Degraded'])
      assert(!/globex|shop|payments|Example status/i.test(await page.js('document.documentElement.outerHTML')), 'the page tells that there are others')
      await shot('acme')
      // It stays up to date from its own address.
      await post(alert({ alertname: 'ApiErrors' }, true))
      await becomes('All is well at Acme')
      await page.go(`http://127.0.0.1:${port}/ba-status/team`)
      await has('Password')
      await fill('Name', 'alice', 'dialog')
      await fill('Password', 'secret', 'dialog')
      await click('Log in', 'dialog')
      await has('Each page has its own customers')
      await has('On Example status, Status for Acme (acme)')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('.pages li')].map(e => e.innerText.replace(/\\s+/g, ' ').trim())`), ['Example status Operational', 'Status for Acme (acme) Operational', 'Status for Globex (globex) Password Operational'])
      for (const width of [320, 375]) {
        await page.size(width, 760)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
      }
      await page.size(1000, 760)
      await shot('team-pages')
      // The browser asks for no other password.
      await click('Status for Globex (globex)')
      await page.until(`location.pathname === '/ba-status/globex/' && document.querySelector('h1')`)
      assert.match(await page.js('document.title'), /Globex/)
      await page.go(`http://127.0.0.1:${port}/ba-status/team`)
      await has('Each page has its own customers')
      await click('Status for Acme (acme)')
      await becomes('All is well at Acme')
      assert.equal(await page.js('location.href'), acme)
    },
    async 'a logo and colors'() {
      await stop(children.status)
      // The style and the script inside the first one: a browser must use the style only.
      const svg = color => `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 48"><style>.a{fill:${color}}</style><script>document.title = 'attack'</script><circle class="a" cx="24" cy="24" r="22"/><path style="fill:${color}" d="M60 12h132v24h-132z"/></svg>`
      file('logo.svg', svg('#ffcc00'))
      file('logo-dark.svg', svg('#8ab4ff'))
      const one = fs.readFileSync(config, 'utf8')
      file('ba-status.yml', one.replace('page:\n', `page:
  brand:
    logo: logo.svg
    logo_dark: logo-dark.svg
    icon: logo.svg
    light: {background: "#eef2fa", text: "#10203c", accent: "#0b3d91", header: "#0b3d91"}
    dark: {background: "#0b1220", accent: "#8ab4ff"}
`))
      await start('status', 'ba-status', port, '--config', config)
      const address = `http://127.0.0.1:${port}/ba-status/`
      const style = (of, name) => page.js(`getComputedStyle(document.querySelector(${JSON.stringify(of)}))[${JSON.stringify(name)}]`)
      // pixel is the color of the logo as the browser draws it.
      const pixel = () => page.js(`(async () => {
        const image = document.querySelector('header img')
        await image.decode()
        const canvas = Object.assign(document.createElement('canvas'), { width: 200, height: 48 })
        const drawing = canvas.getContext('2d')
        drawing.drawImage(image, 0, 0, 200, 48)
        return [[24, 24], [100, 24]].map(([x, y]) => [...drawing.getImageData(x, y, 1, 1).data].slice(0, 3).join())
      })()`)
      await post(alert({ alertname: 'ApiErrors' }))
      await page.go(address)
      await becomes('Some products are degraded')
      assert.deepEqual(await pixel(), ['255,204,0', '255,204,0'])
      assert.equal(await style('body', 'backgroundColor'), 'rgb(238, 242, 250)')
      assert.equal(await style('header', 'backgroundColor'), 'rgb(11, 61, 145)')
      assert.equal(await style('h1', 'color'), 'rgb(255, 255, 255)')
      assert.equal(await style('footer a', 'color'), 'rgb(11, 61, 145)')
      assert.equal(await style('#summary p', 'backgroundColor'), 'rgb(143, 98, 0)')
      await shot('brand')
      for (const width of [320, 375, 1000]) {
        await page.size(width, 760)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
        assert(await page.js(`(() => { const r = document.querySelector('header img').getBoundingClientRect(); return r.height === 48 && r.width === 200 })()`), `the logo at ${width}`)
        if (width === 320) await shot('brand-narrow')
      }
      // Opened alone, the image is a page, which cannot run anything.
      await page.go(address + 'brand-logo.svg')
      assert.notEqual(await page.js('document.title').catch(() => ''), 'attack')
      const light = page
      page = await open({ width: 1000, height: 760, dark: true })
      try {
        await page.go(address)
        await becomes('Some products are degraded')
        assert.deepEqual(await pixel(), ['138,180,255', '138,180,255'])
        assert.equal(await style('body', 'backgroundColor'), 'rgb(11, 18, 32)')
        assert.equal(await style('header', 'backgroundColor'), 'rgba(0, 0, 0, 0)')
        await shot('brand-dark')
        assert.deepEqual(page.problems.filter(p => !/NetworkError|Cross-Origin|can.t establish/.test(p)), [])
      } finally {
        await page.close()
        page = light
      }
    },
  })
  Object.assign(steps, {
    async 'measures with a small graph'() {
      // The response time of a day, with a hole of two hours, and an outage at the end.
      let down = false
      const now = Date.now() / 1000
      const time = at => 180 + 40 * Math.sin(at / 9000) + 15 * Math.sin(at / 1700)
      const metrics = http.createServer((request, response) => {
        const query = new URL(request.url, 'http://a').searchParams
        let body = ''
        request.on('data', data => { body += data }).on('end', () => {
          const all = new URLSearchParams(body)
          const get = name => query.get(name) ?? all.get(name)
          if (down) return response.writeHead(503).end()
          const text = get('time')
          const at = !text ? now : /T/.test(text) ? Date.parse(text) / 1000 : Number(text)
          const hole = at > now - 10 * 3600 && at < now - 8 * 3600
          const value = get('query') === 'orders' ? 1234567.8 : time(at)
          response.end(JSON.stringify({ status: 'success', data: { resultType: 'vector', result: hole ? [] : [{ metric: { host: 'secret' }, value: [at, String(value)] }] } }))
        })
      })
      const source = await freePort()
      await new Promise(resolve => metrics.listen(source, '127.0.0.1', resolve))
      try {
        const withMeasures = more => configuration(`  title: Measures\n${more}`)
          .replace('products:\n', `datasources: [{name: m, type: victoriametrics, url: "http://127.0.0.1:${source}"}]\nproducts:\n`)
          .replace('    delay: 2s\n', `    delay: 2s\n    measures:\n      - {title: Response time, query: time, unit: ms, decimals: 0, interval: 1s}\n      - {title: Orders of the day, query: orders, interval: 1s}\n`)
        await stop(children.status) // The accounts of the other steps leave.
        file('ba-status.yml', withMeasures(''))
        await start('status', 'ba-status', port, '--config', config)
        const address = `http://127.0.0.1:${port}/ba-status/`
        await page.go(address)
        await becomes('Response time')
        const line = () => page.js(`document.querySelector('.measures path')?.getAttribute('d') ?? ''`)
        for (let i = 0; i < 60 && (await line()).split(/[ML]/).length < 56; i++) { await refresh(); await sleep(150) }
        assert.equal((await line()).split('M').length, 3, 'one hole')
        const texts = () => page.js(`[...document.querySelectorAll('.measures .now')].map(e => e.innerText)`)
        assert.match((await texts())[0], /^\d{3} ms$/)
        assert.equal((await texts())[1], '1.235M')
        assert.equal(await page.js(`document.querySelectorAll('.measures').length`), 1)
        assert.match(await page.js(`document.querySelector('.measures section').innerText`), /Lowest \d{3} ms · Highest \d{3} ms/)
        // The line can be seen, and is not filled.
        assert.equal(await page.js(`(() => { const s = getComputedStyle(document.querySelector('.measures path')); return s.fill + ' ' + s.stroke })()`), 'none rgb(24, 33, 29)')
        // The availability is still a percentage.
        assert.match(await page.js(`document.querySelector('.percent').innerText`), /%/)
        await shot('measures')
        for (const width of [320, 1000]) {
          await page.size(width, 760)
          assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
          if (width === 320) await shot('measures-narrow')
        }
        down = true
        for (let i = 0; i < 60 && (await texts()).some(text => text !== 'No data'); i++) { await refresh(); await sleep(150) }
        assert.deepEqual(await texts(), ['No data', 'No data'])
        assert.notEqual(await line(), '')
        await shot('measures-outage')
        down = false
        file('ba-status.yml', withMeasures('  language: fr\n'))
        children.status.kill('SIGHUP')
        for (let i = 0; i < 60 && !(await page.go(address), await texts())[1]?.includes(','); i++) await sleep(150)
        assert.match((await texts())[1], /^1,235\sM$/)
        const light = page
        page = await open({ width: 1000, height: 760, dark: true })
        try {
          await page.go(address)
          await becomes('Response time')
          await shot('measures-dark')
        } finally {
          await page.close()
          page = light
        }
      } finally {
        metrics.closeAllConnections()
        metrics.close()
      }
    },
  })
  for (const [name, step] of Object.entries(steps)) {
    try {
      await step()
    } catch (error) {
      error.message = `${name}: ${error.message}`
      throw error
    }
    console.log('ok  ', name)
  }
  // What the browser says of the server that is stopped on purpose, and of the image that is opened alone.
  assert.deepEqual(page.problems.filter(p => !/NetworkError|Cross-Origin|can.t establish|favicon.ico/.test(p)), [])
} finally {
  smtp.close()
  await page?.close()
  await Promise.all(Object.values(children).map(stop))
  fs.rmSync(directory, { recursive: true, force: true })
}
