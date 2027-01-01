// A small driver for Firefox, with its WebDriver BiDi protocol, to need no dependency.
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import net from 'node:net'
import os from 'node:os'
import path from 'node:path'

export const sleep = ms => new Promise(resolve => setTimeout(resolve, ms))

// A replacement needs the same port and storage lock.
export function stop(child) {
  if (child.exitCode !== null || child.signalCode !== null) return
  return new Promise(resolve => {
    child.once('exit', resolve)
    child.kill()
  })
}

const listen = port => new Promise(resolve => {
  const server = net.createServer().once('error', () => resolve()).listen(port, '127.0.0.1', () => resolve(server))
})

// The ports that a system gives to any connection start at 32768: one of them could be taken between
// the choice of a port and its use. These are below, by blocks of 100. A scenario listens on the first port of
// its block until its end, so that another one at the same time does not read its programs.
let nextPort
async function reserve() {
  for (let block = 10000; block < 32000; block += 100) {
    const server = await listen(block)
    if (!server) continue
    server.unref()
    nextPort = block + 1
    return
  }
  throw new Error('no free ports')
}
const reserved = reserve()
export async function freePort() {
  await reserved
  for (;;) {
    const port = nextPort++
    if (port % 100 === 0) throw new Error('a scenario has 99 ports')
    const server = await listen(port)
    if (!server) continue
    await new Promise(resolve => server.close(resolve))
    return port
  }
}

export async function open({ width = 1400, height = 900, dark = false } = {}) {
  const profile = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-ui-'))
  // The same theme, whatever the settings of the computer.
  fs.writeFileSync(path.join(profile, 'user.js'), `user_pref("layout.css.prefers-color-scheme.content-override", ${dark ? 0 : 1});user_pref("remote.active-protocols", 1);`)
  const firefox = spawn(process.env.FIREFOX ?? 'firefox', ['--headless', '--no-remote', '--profile', profile, '--remote-debugging-port', '0', 'about:blank'], { stdio: ['ignore', 'ignore', 'pipe'] })
  const url = await new Promise((resolve, reject) => {
    let output = ''
    firefox.stderr.on('data', data => {
      output += data
      const found = output.match(/BiDi listening on (ws:\S+)/)
      if (found) resolve(found[1])
    })
    firefox.on('error', reject)
    firefox.on('exit', () => reject(new Error('Firefox stopped: ' + output)))
  })
  const socket = new WebSocket(url + '/session')
  await new Promise((resolve, reject) => { socket.onopen = resolve; socket.onerror = reject })
  const waiting = new Map()
  const problems = [] // Errors of the page and refused files.
  socket.onmessage = event => {
    const message = JSON.parse(event.data)
    if (message.id) {
      const [resolve, reject] = waiting.get(message.id)
      waiting.delete(message.id)
      message.type === 'error' ? reject(message.message) : resolve(message.result)
    } else if (message.method === 'log.entryAdded' && ['error', 'warn'].includes(message.params.level)) {
      // Firefox writes this when it leaves a page whose icon still loads through the service worker.
      if (!/\/ba-dashboard\/logo\.svg’.*ServiceWorker intercepted/.test(message.params.text)) problems.push(message.params.text)
    }
  }
  let last = 0
  const send = (method, params = {}) => new Promise((resolve, reject) => {
    waiting.set(++last, [resolve, message => reject(new Error(`${method}: ${message}`))])
    socket.send(JSON.stringify({ id: last, method, params }))
  })
  await send('session.new', { capabilities: {} })
  await send('session.subscribe', { events: ['log.entryAdded'] })
  // The first tab may have a page of Firefox itself, which refuses to be driven.
  const { context } = await send('browsingContext.create', { type: 'tab' })
  const size = (width, height) => send('browsingContext.setViewport', { context, viewport: { width, height } })
  await size(width, height)
  const evaluate = async (context, expression) => {
    const answer = await send('script.evaluate', { expression: `(async () => JSON.stringify(await (${expression})))()`, target: { context }, awaitPromise: true })
    if (answer.type === 'exception') throw new Error(`${answer.exceptionDetails.text} in ${expression}`)
    return answer.result.value === undefined ? undefined : JSON.parse(answer.result.value)
  }
  const js = expression => evaluate(context, expression)
  return {
    problems, size, js,
    go: url => send('browsingContext.navigate', { context, url, wait: 'complete' }),
    async until(expression, timeout = 7500) {
      for (let elapsed = 0; elapsed < timeout; elapsed += 50) {
        if (await js(expression)) return
        await sleep(50)
      }
      throw new Error(`Not true after a while: ${expression}\nThe page has: ${await js('document.body?.innerText')}`)
    },
    // before runs a script in each page, before its own: a function written as a text.
    before: script => send('script.addPreloadScript', { functionDeclaration: script }),
    // press is a real click at the top of the page: a click of a script is not enough for a browser
    // to accept a sound.
    press: () => send('input.performActions', { context, actions: [{ type: 'pointer', id: 'mouse', actions: [{ type: 'pointerMove', x: 2, y: 2 }, { type: 'pointerDown', button: 0 }, { type: 'pointerUp', button: 0 }] }] }),
    // elsewhere uses another tab, which has the same cookies: it goes to an address, then evaluates
    // each expression once the page before it is there.
    async elsewhere(url, ...steps) {
      const { context: tab } = await send('browsingContext.create', { type: 'tab', background: true })
      await send('browsingContext.navigate', { context: tab, url, wait: 'complete' })
      for (const step of steps) {
        for (let tries = 0; ; tries++) {
          if (await evaluate(tab, step).catch(() => false)) break
          if (tries > 100) throw new Error('Not true after a while in the other tab: ' + step)
          await sleep(50)
        }
      }
      await send('browsingContext.close', { context: tab })
    },
    async shot(file) {
      fs.writeFileSync(file, Buffer.from((await send('browsingContext.captureScreenshot', { context })).data, 'base64'))
    },
    async close() {
      await send('browser.close').catch(() => {})
      firefox.kill()
      await sleep(300)
      fs.rmSync(profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 })
    },
  }
}

// tools does what a person does on a page.
export function tools(page) {
  // click waits for the button: a page draws its own once it has read the status of the program.
  const click = (text, inside = 'body') => page.until(`(() => {
    const found = [...document.querySelector(${JSON.stringify(inside)})?.querySelectorAll('button, a') ?? []].find(e => e.textContent.includes(${JSON.stringify(text)}))
    found?.click()
    return !!found
  })()`)
  const fill = (label, value, inside = 'body') => page.js(`(() => {
    const input = [...document.querySelector(${JSON.stringify(inside)}).querySelectorAll('.field')].find(e => e.firstChild.textContent === ${JSON.stringify(label)}).children[1]
    input.value = ${JSON.stringify(value)}
    input.dispatchEvent(new Event(input.tagName === 'SELECT' ? 'change' : 'input', { bubbles: true }))
  })()`)
  const has = (text, timeout) => page.until(`document.body?.innerText.includes(${JSON.stringify(text)})`, timeout)
  const hasNot = text => page.until(`document.body && !document.body.innerText.includes(${JSON.stringify(text)})`)
  return { click, fill, has, hasNot }
}
