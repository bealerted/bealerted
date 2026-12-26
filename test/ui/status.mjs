// Shows the page of ba-status in Firefox, on a real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the page.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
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
      await page.size(320, 760)
      assert(await page.js('document.documentElement.scrollWidth <= innerWidth'), 'cut')
      await page.size(1000, 760)
      await send('incidents/1/messages', { text: 'All is well again.', status: 'resolved', ...say })
      await becomes('Resolved incidents')
      await hasNot('All is well again.')
      await page.js(`void (document.querySelector('details').open = true)`)
      await has('All is well again.')
      // What is opened stays so when the page changes.
      await send('incidents', { title: 'internal', text: 'Again.', status: 'resolved', ...say, publicTitle: 'Another one' })
      await becomes('Another one')
      assert.deepEqual(await page.js(`[...document.querySelectorAll('details')].map(e => e.open)`), [false, true])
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
      await click('Remove the correction')
      await has('Because of: alert ShopSlow')
      assert((await seen()).includes('Some products are degraded'))
      await page.js(`document.querySelector('[aria-label="Audit log"]').click()`)
      await page.until(`document.querySelector('dialog .item')?.innerText.includes('Correction removed')`)
      assert.match(await page.js(`document.querySelector('dialog').innerText`), /Correction set[^]*alice/)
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
  // What the browser says of the server that is stopped on purpose.
  assert.deepEqual(page.problems.filter(p => !/NetworkError|Cross-Origin|can.t establish/.test(p)), [])
} finally {
  smtp.close()
  await page?.close()
  await Promise.all(Object.values(children).map(stop))
  fs.rmSync(directory, { recursive: true, force: true })
}
