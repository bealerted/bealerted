// Uses ba-ui and ba-incident in Firefox, through a network that loses everything: make test-ui.
import assert from 'node:assert/strict'
import { spawn } from 'node:child_process'
import fs from 'node:fs'
import net from 'node:net'
import os from 'node:os'
import path from 'node:path'
import { freePort, open, sleep, tools } from './browser.mjs'

const programs = path.resolve(process.argv[2] ?? 'bin')
const directory = fs.mkdtempSync(path.join(os.tmpdir(), 'ba-lost-'))
const children = []
async function start(program, port, config) {
  fs.writeFileSync(path.join(directory, program + '.yml'), config)
  const child = spawn(path.join(programs, program), ['run', '--config', program + '.yml', '--listen', `127.0.0.1:${port}`], { cwd: directory, stdio: ['ignore', 'ignore', 'pipe'] })
  children.push(child)
  let log = ''
  child.stderr.on('data', data => { log += data })
  for (let i = 0; i < 100; i++) {
    if (await fetch(`http://127.0.0.1:${port}/-/ready`).then(r => r.ok, () => false)) return
    await sleep(50)
  }
  throw new Error(program + ' does not start: ' + log)
}

// In this network, what is lost gets no answer and no connection is closed, as with a VPN that stops.
// The connections of that time remain lost after it: a firewall has forgotten them.
const network = { lost: false }
async function through(port) {
  const server = net.createServer(client => {
    const upstream = net.connect(port, '127.0.0.1')
    let dead = false
    const pass = to => data => {
      dead ||= network.lost
      if (!dead) to.write(data)
    }
    client.on('data', pass(upstream)).on('error', () => {}).on('close', () => upstream.destroy())
    upstream.on('data', pass(client)).on('error', () => {}).on('close', () => { if (!dead) client.destroy() })
  })
  await new Promise(resolve => server.listen(0, '127.0.0.1', resolve))
  server.unref()
  return `http://127.0.0.1:${server.address().port}`
}

const [own, incident] = [await freePort(), await freePort()]
const post = name => fetch(`http://127.0.0.1:${own}/api/v2/alerts`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify([{ labels: { alertname: name }, endsAt: new Date(Date.now() + 3600000) }]) })
let page, failed = false
try {
  page = await open()
  const { has, hasNot } = tools(page)
  await start('bealerted', own, 'route: {receiver: ops, group_by: [alertname]}\nreceivers: [{name: ops}]\n')
  await start('ba-incident', incident, `servers: [{name: main, url: "http://127.0.0.1:${own}"}]\nrefresh_interval: 1s\ndatabase: {path: incident.db}\n`)
  await post('Before')
  for (const [name, port, address] of [['bealerted', own, '/ba-ui/#/alerts'], ['ba-incident', incident, '/ba-incident/#/alerts']]) {
    const url = await through(port)
    await page.go(url + '/-/healthy')
    await page.js(`(localStorage.setItem('ba-ui.refresh', '5'), 1)`)
    await page.go(url + address)
    await has('Before')
    network.lost = true
    await post('During-' + name)
    // Long enough for several requests to be lost.
    await has(`${name} does not answer.`, 22000)
    await has('This page is not up to date')
    await sleep(10000)
    await hasNot('During-' + name)
    network.lost = false
    await has('During-' + name, 22000)
    await hasNot('does not answer')
    console.log('ok  ', name)
  }
  assert.deepEqual(page.problems, [], 'errors in the console')
} catch (e) {
  failed = true
  console.log(e)
} finally {
  await page?.close()
  children.forEach(child => child.kill())
  await sleep(300)
  fs.rmSync(directory, { recursive: true, force: true })
}
process.exit(failed ? 1 : 0)
