// Uses the signals of ba-dashboard for the new alerts in Firefox, on real bealerted: make test-ui.
// With SHOTS=directory, it also writes images of the pages.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, stop, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-signals-'))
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

const [paris, lyon, board] = [await freePort(), await freePort(), await freePort()]
const routing = file('routing.yml', `route: {receiver: ops, group_wait: 1h}
inhibit_rules: [{source_matchers: [alertname="Old"], target_matchers: [alertname="Inhibited"]}]
receivers: [{name: ops}]
`)
const config = file('ba-dashboard.yml', `servers:
  - {name: paris, url: "http://127.0.0.1:${paris}"}
  - {name: lyon, url: "http://127.0.0.1:${lyon}"}
refresh_interval: 1s
views: [{name: web, title: Web team, matchers: [team="web"]}]
web: {listen: "127.0.0.1:${board}"}
`)
const startLyon = () => start('lyon', 'bealerted', lyon, '--alertmanager-config', routing, '--listen', `127.0.0.1:${lyon}`, '--storage-path', '')

const attack = '<img src=x onerror="document.title=1">'
const ago = minutes => new Date(Date.now() - minutes * 60000).toISOString()
const alert = (labels, summary) => ({ labels, annotations: summary ? { summary } : {}, startsAt: ago(0), endsAt: ago(-60) })
const fire = async (port, ...list) => assert((await fetch(`http://127.0.0.1:${port}/api/v2/alerts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(list) })).ok)
const over = (port, ...list) => fire(port, ...list.map(a => ({ ...a, endsAt: ago(0) })))

const page = await open()
const { click, fill, has, hasNot } = tools(page)
const shot = name => process.env.SHOTS && page.shot(path.join(process.env.SHOTS, 'signals-' + name + '.png'))
const signals = () => page.js('window.signals')
const later = ms => page.js(`window.skew += ${ms}`)
const settings = () => page.js(`document.querySelector('[aria-label="Settings"]').click()`)
const close = () => page.js(`document.querySelector('dialog').close()`)
// The page asks for the changes when it is shown again: no need to wait for its next turn.
const hurry = () => page.js(`void setInterval(() => document.dispatchEvent(new Event('visibilitychange')), 200)`)
// quiet waits for several answers, which must give no signal.
const quiet = async n => { await sleep(1500); assert.equal((await signals()).length, n) }

const one = alert({ alertname: 'One', level: 'critical', team: 'web' }, 'The first one')
const four = alert({ alertname: 'Four', level: 'high' }, attack)
try {
  await Promise.all([start('paris', 'bealerted', paris, '--alertmanager-config', routing, '--listen', `127.0.0.1:${paris}`, '--storage-path', ''), startLyon()])
  await fire(paris, alert({ alertname: 'Old', level: 'critical' }, 'It was there before'))
  await start('board', 'ba-dashboard', board, '--config', config)
  await page.go(`http://127.0.0.1:${board}/`)
  await has('It was there before')
  await hurry()
  // What the browser would do, and a clock to not wait.
  await page.js(`(() => {
    window.signals = []
    window.tones = 0
    window.skew = 0
    const now = Date.now.bind(Date)
    Date.now = () => now() + window.skew
    window.Notification = class { static permission = 'default'; static async requestPermission() { return this.permission = window.answer } constructor(title, { body }) { window.signals.push(title + ' | ' + body.replaceAll('\\n', ' | ')) } close() {} }
    const node = () => ({ connect: next => next, frequency: {}, gain: { setValueAtTime() {}, linearRampToValueAtTime() {} }, start: () => { window.tones++ }, stop() {} })
    window.AudioContext = class { state = 'running'; currentTime = 0; destination = {}; addEventListener() {} async resume() {} createOscillator = node; createGain = node }
  })()`)

  const steps = {
    async 'off by default, then chosen in the settings'() {
      await fire(paris, one)
      await has('The first one')
      await quiet(0)
      assert.equal(await page.js('window.tones'), 0)
      await settings()
      await hasNot('From this level')
      await page.js(`window.answer = 'denied'`)
      await fill('When an alert comes', 'both', 'dialog')
      await has('The browser refuses the notifications of the new alerts')
      await shot('refused')
      await page.js(`window.Notification.permission = 'default', window.answer = 'granted'`)
      await fill('When an alert comes', 'both', 'dialog')
      await hasNot('The browser refuses')
      await shot('settings')
      await click('Try it', 'dialog')
      assert.match((await signals())[0], /^This is a test/)
      assert.equal(await page.js('window.tones'), 4)
      await close()
      await page.js('window.signals.length = window.tones = 0')
    },
    async 'one signal for several alerts, none for a muted or a less serious one'() {
      await fire(paris, alert({ alertname: 'Two', level: 'high' }), alert({ alertname: 'Three', severity: 'page' }, 'The third one'), alert({ alertname: 'Low', level: 'medium' }, 'Only medium'), alert({ alertname: 'Inhibited', level: 'critical' }, 'Because of another one'))
      await has('Only medium')
      assert.deepEqual(await signals(), ['2 new alerts: 1 critical, 1 high | Three: The third one | Two'])
      assert.equal(await page.js('window.tones'), 4)
    },
    async 'the first answer of a server that was down has old alerts'() {
      const before = (await signals()).length
      const down = `{ name: 'x', state: 'down'`, old = `{ id: 'x', state: 'firing', level: 'critical', startsAt: '2026-01-01T00:00:00Z', labels: { alertname: 'Older' }, annotations: {}, servers: [{ name: 'x' }] }`
      // Another copy of the script, as in a page that is just opened.
      const follow = (copy, server) => page.js(`import('/ba-dashboard/signals.js?${copy}').then(({ follow }) => {
        follow({ alerts: [], servers: [${server} }] }, () => true)
        follow({ alerts: [${old}], servers: [{ name: 'x', state: 'up' }] }, () => true)
        window.copy = '${copy}'
      }), 0`)
      await follow('never', down)
      await page.until(`window.copy === 'never'`)
      assert.equal((await signals()).length, before)
      await follow('read', down + `, readAt: '2026-01-01T00:00:00Z'`)
      await page.until(`window.copy === 'read'`)
      assert.equal((await signals())[before], 'Critical: Older | ')
      await page.js('window.signals.length = ' + before)
    },
    async 'the next signal waits, without the alerts that are over'() {
      const short = alert({ alertname: 'Short', level: 'high' }, 'It ends at once')
      await fire(paris, four, short)
      await has('It ends at once')
      await over(paris, short)
      await hasNot('It ends at once')
      await quiet(1)
      await later(20000)
      await page.until('window.signals.length === 2')
      assert.equal((await signals())[1], 'High: Four | ' + attack)
    },
    async 'the same alert again is not new, unless it starts again'() {
      await later(20000)
      await over(paris, four)
      await hasNot('Four')
      await fire(paris, four)
      await has('Four')
      await quiet(2)
      await over(paris, four)
      await hasNot('Four')
      await fire(paris, { ...four, startsAt: ago(0) })
      await page.until('window.signals.length === 3')
    },
    async 'a view: only its alerts, also from the page of the silences'() {
      await later(20000)
      await click('Web team', '.views')
      await click('Silences', '#nav')
      await fire(lyon, alert({ alertname: 'Other', level: 'critical', team: 'infra' }), alert({ alertname: 'Web', level: 'critical', team: 'web' }, 'For the web'))
      await page.until('window.signals.length === 4')
      assert.equal((await signals())[3], 'Critical: Web | For the web')
    },
    async 'an outage: once, and only if it lasts'() {
      await stop(children.lyon)
      await has('lyon does not answer since')
      await later(40000)
      await quiet(4)
      await later(40000)
      await page.until('window.signals.length === 5')
      assert.equal((await signals())[4], 'lyon no longer answers | lyon no longer answers: new alerts may be missing.')
      await later(70000)
      await quiet(5)
      await startLyon()
      await hasNot('lyon does not answer')
      await stop(children.board)
      await has('ba-dashboard does not answer')
      await later(70000)
      await page.until('window.signals.length === 6')
      assert.match((await signals())[5], /^ba-dashboard no longer answers/)
      await start('board', 'ba-dashboard', board, '--config', config)
      // Its first answers have none of the alerts, then all of them: they are not new.
      await hasNot('does not answer')
      await click('Alerts', '#nav')
      await later(20000)
      await has('The first one')
      await quiet(6)
    },
    async 'the choice stays, and the page says what the browser refuses'() {
      await page.go(`http://127.0.0.1:${board}/ba-dashboard/?again`)
      await has('The browser refuses the sound of the new alerts until you click on this page.')
      await has('The notifications of the new alerts are not allowed yet')
      await shot('blocked')
      await page.press()
      await hasNot('The browser refuses the sound')
      // A click is enough, unless the computer has no sound, as in a CI.
      await sleep(2000)
      const silent = await page.js(`document.body.innerText.includes('The browser cannot play the sound')`)
      console.log(silent ? '     (no sound on this computer)' : '     (the sound is allowed)')
      await settings()
      // Permission is asked again there.
      await page.js(`window.Notification = class { static permission = 'default'; static async requestPermission() { this.permission = 'granted' } constructor(title) { window.shown = title } close() {} }`)
      await click('Try it', 'dialog')
      await page.until(`window.shown === 'This is a test'`)
      await hasNot('not allowed yet')
      for (const width of [320, 1400]) {
        await page.size(width, 900)
        await sleep(100)
        assert(await page.js('document.documentElement.scrollWidth <= document.documentElement.clientWidth'), `too wide at ${width}`)
        if (width === 320) await shot('narrow')
      }
      await fill('When an alert comes', 'off', 'dialog')
      await close()
      await hasNot('not allowed yet')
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
  assert.deepEqual(page.problems.filter(p => !/AudioContext|NetworkError|can.t establish/.test(p)), [], 'errors in the console')
} finally {
  await Promise.all([page.close(), ...Object.values(children).map(stop)])
  fs.rmSync(directory, { recursive: true, force: true })
}
