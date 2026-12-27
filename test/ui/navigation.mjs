// Goes from one program to another in Firefox, with the bar that they all have: make test-ui.
// With SHOTS=directory, it also writes images of the pages.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, stop, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-navigation-'))
const children = []
async function start(program, port, config) {
  const file = path.join(directory, program + '.yml')
  fs.writeFileSync(file, config)
  const child = spawn(path.join(programs, program), ['run', '--config', file], { cwd: directory, stdio: ['ignore', 'ignore', 'pipe'] })
  children.push(child)
  let log = ''
  child.stderr.on('data', data => { log += data })
  for (let i = 0; i < 100; i++) {
    if (await fetch(`http://127.0.0.1:${port}/-/ready`).then(r => r.ok, () => false)) return
    await sleep(50)
  }
  throw new Error(program + ' does not start: ' + log)
}
// Of the password: secret.
const hash = '$2a$04$IwwoRcRrdjLo4uzPm5QdUepZ/2lkeugRH2mmcbLCGVLUPWK..gMau'
const names = ['bealerted', 'ba-dashboard', 'ba-incident', 'ba-inventory', 'ba-action', 'ba-status']
const ports = Object.fromEntries(await Promise.all(names.map(async name => [name, await freePort()])))
const at = (name, rest) => `http://127.0.0.1:${ports[name]}/${rest}`
// Some give the address of the program, others the one of its page.
const links = [['Rules', at('bealerted', '')], ['Alerts', at('ba-dashboard', 'ba-dashboard')], ['Incidents', at('ba-incident', 'ba-incident/')], ['Versions', at('ba-inventory', '')],
  ['Actions', at('ba-action', 'ba-action/')], ['Status page', at('ba-status', 'ba-status/')], ['Corrections', at('ba-status', 'ba-status/team')], ['Metrics & <b>graphs</b>', 'https://grafana.example.com/d/1?a=b']]
const web = name => `web:\n  listen: "127.0.0.1:${ports[name]}"\n  navigation:\n${links.map(([title, url]) => `    - {title: ${JSON.stringify(title)}, url: ${JSON.stringify(url)}}\n`).join('')}`
const servers = `servers: [{name: main, url: "${at('bealerted', '')}"}]\n`
const users = `accounts: {users: [{name: alice, password_hash: "${hash}", role: editor}]}\n`

let page
try {
  page = await open()
  const { click, fill } = tools(page)
  const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'navigation-' + name + '.png'))
  const bar = () => page.js(`[...document.querySelectorAll('#programs a')].map(e => e.innerText)`)
  const current = () => page.js(`[...document.querySelectorAll('#programs [aria-current]')].map(e => e.innerText).join()`)
  await start('bealerted', ports.bealerted, 'route: {receiver: ops}\nreceivers: [{name: ops}]\n' + web('bealerted'))
  await Promise.all([
    start('ba-dashboard', ports['ba-dashboard'], servers + users + web('ba-dashboard')),
    start('ba-incident', ports['ba-incident'], servers + web('ba-incident')),
    start('ba-inventory', ports['ba-inventory'], `services: [{name: Blog, version: {url: "${at('bealerted', '-/healthy')}"}}]\n` + web('ba-inventory')),
    start('ba-action', ports['ba-action'], servers + 'storage_path: actions\nactions: [{name: restart, when: [{matchers: ["a=b"]}], command: [/bin/true]}]\n' + web('ba-action')),
    start('ba-status', ports['ba-status'], servers + users + "storage_path: ''\nproducts: [{name: shop, unavailable: [{matchers: ['a=b']}]}]\n" + web('ba-status')),
  ])
  const logIn = async () => {
    await page.until(`document.querySelector('dialog input[type=password]')`)
    await fill('Name', 'alice', 'dialog')
    await fill('Password', 'secret', 'dialog')
    await click('Log in', 'dialog')
  }
  const titles = links.map(([title]) => title)
  const steps = {
    async 'from one program to another'() {
      await page.go(at('bealerted', ''))
      for (const [title, name] of [['Rules', 'ba-ui'], ['Alerts', 'ba-dashboard'], ['Incidents', 'ba-incident'], ['Versions', 'ba-inventory'], ['Actions', 'ba-action']]) {
        if (title !== 'Rules') await click(title, '#programs')
        if (title === 'Alerts') {
          await page.until(`document.querySelector('dialog input[type=password]')`)
          assert.deepEqual(await bar(), [], 'the bar is there before the login')
          await logIn()
        }
        await page.until(`document.querySelector('.logo small')?.textContent === '${name}' && document.querySelector('#programs [aria-current]')?.innerText === '${title}'`)
        assert.deepEqual(await bar(), titles)
        assert.equal(await current(), title)
        // The bar is the first thing after the link to skip it, and above the header.
        assert.equal(await page.js(`document.querySelector('.skip').nextElementSibling.id + ' ' + document.querySelector('#programs').nextElementSibling.className`), 'programs header')
        if (title === 'Rules' || title === 'Alerts') await shot(name)
      }
      assert.equal(await page.js(`document.querySelectorAll('#programs b').length`), 0) // Not taken as HTML.
    },
    async 'the public page has no bar, the one of the team does'() {
      await click('Status page', '#programs')
      await page.until(`location.pathname === '/ba-status/' && document.readyState === 'complete'`)
      await sleep(500)
      assert.deepEqual(await bar(), [])
      assert(!(await page.js('document.documentElement.outerHTML')).includes('grafana'))
      await page.go(at('ba-status', 'ba-status/team'))
      await logIn()
      await page.until(`document.querySelector('#programs')`)
      assert.equal(await current(), 'Corrections') // And not Status page, whose address is the start of this one.
    },
    async 'small screens: the bar moves alone, and the page is not wider'() {
      for (const name of ['bealerted', 'ba-incident', 'ba-action']) {
        await page.go(at(name, ''))
        for (const width of [320, 768]) {
          await page.size(width, 740)
          await page.until(`document.querySelector('#programs')`)
          assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `${name} is too wide at ${width}`)
        }
        await page.size(320, 740)
        if (name === 'ba-action') {
          await page.go(at(name, ''))
          await page.until(`document.querySelector('#programs')`)
          assert(await page.js(`document.querySelector('#programs [aria-current]').getBoundingClientRect().right <= innerWidth + 1`), 'the current program is out of the screen')
        }
        await shot('narrow-' + name)
        // With the keyboard, the last link comes into view.
        await page.js(`document.querySelector('#programs a:last-child').focus()`)
        assert(await page.js(`document.querySelector('#programs a:last-child').getBoundingClientRect().right <= innerWidth + 1`))
      }
      await page.size(1400, 900)
    },
    async 'a proxy with several programs on one name'() {
      await page.go(at('ba-incident', ''))
      await page.until(`document.querySelector('#programs')`)
      const chosen = await page.js(`(async () => {
        const real = window.fetch
        window.fetch = async () => new Response(JSON.stringify({ links: [{ title: 'root', url: location.origin }, { title: 'other', url: location.origin + '/ba-inc' }, { title: 'this', url: location.origin + '/ba-incident' }, { title: 'elsewhere', url: 'https://a.example.com/ba-incident/' }] }))
        const { showNavigation } = await import('./navigation.js?again')
        document.getElementById('programs').remove()
        await showNavigation('x/')
        window.fetch = real
        return [...document.querySelectorAll('#programs [aria-current]')].map(e => e.innerText).join()
      })()`)
      assert.equal(chosen, 'this')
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
  assert.deepEqual(page.problems.filter(p => !/401/.test(p)), [])
} finally {
  await page?.close()
  await Promise.all(children.map(stop))
  fs.rmSync(directory, { recursive: true, force: true })
}
