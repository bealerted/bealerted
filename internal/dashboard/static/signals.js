// A sound or a notification of the browser when a serious alert comes, for a page left open. Each
// person chooses it in the settings, which stay in the browser. It is off by default.
import { button, count, h, select, settings, time } from './lib.js'
import { levelNames } from './state.js'

const modes = { off: 'No signal', sound: 'A sound', notification: 'A notification of the browser', both: 'A sound and a notification' }
const levels = Object.keys(levelNames)
// Between two signals, in ms: the alerts that come in the meantime are in the next one.
const pause = 15000
// How long an outage lasts before its signal, in ms: a restart needs none.
const patience = 60000
// How long an alert that is gone is remembered, in ms: a server that restarts gives it again.
const memory = 3600000

const mode = () => modes[settings.get('signal', 'off')] ? settings.get('signal', 'off') : 'off'
const minLevel = () => levels.includes(settings.get('signal_level')) ? settings.get('signal_level') : 'high'
const withSound = () => ['sound', 'both'].includes(mode())
const withNotification = () => ['notification', 'both'].includes(mode())
const levelOf = a => a.level || 'none'
const wanted = a => mode() !== 'off' && levels.indexOf(levelOf(a)) <= levels.indexOf(minLevel())

const known = new Map() // The alerts seen firing: when each one started, and since when it is gone.
const waiting = new Map() // The new alerts, until the next signal.
const outages = new Map() // What does not answer: since when, and whether it was told.
let before // The servers that had answered. Until then, nothing is new.
let last = -Infinity
let changed = () => {} // Shows the problems again.

// follow looks for the new alerts of an answer. It is called without any if ba-dashboard does not answer.
// chosen tells whether the page has an alert, without the filters that people type.
export function follow(next, chosen) {
  const now = Date.now()
  if (withSound()) prepareSound()
  if (next) {
    const firing = new Set()
    for (const a of next.alerts) {
      if (a.state !== 'firing') { // It is new again once it is no longer muted.
        known.delete(a.id)
        waiting.delete(a.id)
        continue
      }
      firing.add(a.id)
      const old = known.get(a.id)
      known.set(a.id, { startsAt: a.startsAt })
      // The first answer of a server has old alerts.
      const isNew = (!old || old.gone && old.startsAt !== a.startsAt) && a.servers.some(s => before?.has(s.name))
      if (isNew && wanted(a) && chosen(a)) waiting.set(a.id, a)
    }
    for (const [id, one] of known) {
      if (firing.has(id)) continue
      waiting.delete(id)
      one.gone ??= now
      if (now - one.gone > memory) known.delete(id)
    }
  }
  const down = next ? next.servers.filter(s => s.state === 'down').map(s => s.name) : ['ba-dashboard']
  for (const name of outages.keys()) if (!down.includes(name) && (next || name === 'ba-dashboard')) outages.delete(name)
  // Whoever opens the page sees the outages that are already there.
  for (const name of down) if (!outages.has(name)) outages.set(name, { since: now, told: !before })
  // A server that is down has only answered if it says when.
  if (next) before = new Set([...before ?? [], ...next.servers.filter(s => s.state === 'up' || s.readAt).map(s => s.name)].filter(name => next.servers.some(s => s.name === name)))

  const silent = mode() === 'off' ? [] : [...outages].filter(([, o]) => !o.told && now - o.since >= patience)
  if (now - last < pause || !waiting.size && !silent.length) return
  last = now
  for (const [, o] of silent) o.told = true
  const alerts = [...waiting.values()].sort((a, b) => levels.indexOf(levelOf(a)) - levels.indexOf(levelOf(b)))
  waiting.clear()
  signal(...message(alerts, silent.map(([name]) => name)))
}

const nameOf = a => a.labels.alertname ?? '(no name)'
const summary = a => a.annotations.summary ?? a.annotations.description ?? a.annotations.message

function message(alerts, silent) {
  const lines = silent.map(name => `${name} no longer answers: new alerts may be missing.`)
  if (!alerts.length) return [`${silent.join(', ')} no longer answers`, lines.join('\n')]
  if (alerts.length === 1) return [`${levelNames[levelOf(alerts[0])]}: ${nameOf(alerts[0])}`, [summary(alerts[0]), ...lines].filter(Boolean).join('\n')]
  const byLevel = levels.map(level => [alerts.filter(a => levelOf(a) === level).length, levelNames[level].toLowerCase()]).filter(([n]) => n)
  const shown = alerts.slice(0, 4).map(a => summary(a) ? `${nameOf(a)}: ${summary(a)}` : nameOf(a))
  if (alerts.length > shown.length) shown.push(`and ${alerts.length - shown.length} more`)
  return [`${count(alerts.length, 'new alert')}: ${byLevel.map(([n, name]) => `${n} ${name}`).join(', ')}`, [...lines, ...shown].join('\n')]
}

function signal(title, body) {
  if (withSound()) play()
  if (withNotification()) notify(title, body)
}

// The sound. A browser refuses it until someone uses the page.
let audio, preparedAt, clickedAt
function prepareSound() {
  if (audio || !window.AudioContext) return
  audio = new AudioContext()
  preparedAt = Date.now()
  audio.addEventListener('statechange', () => changed())
}
function allowSound() {
  if (!withSound() || !audio || audio.state === 'running') return
  clickedAt ??= Date.now()
  audio.resume().catch(() => {})
  setTimeout(changed, 1500) // Without a sound device, it never starts.
}
for (const name of ['pointerdown', 'keydown']) addEventListener(name, allowSound)

function play() {
  prepareSound()
  if (audio?.state !== 'running') return // Otherwise it would come late: see problems.
  const start = audio.currentTime + 0.05
  for (const [at, frequency] of [[0, 660], [0.2, 880], [0.6, 660], [0.8, 880]]) {
    const tone = audio.createOscillator(), volume = audio.createGain()
    tone.frequency.value = frequency
    volume.gain.setValueAtTime(0, start + at)
    volume.gain.linearRampToValueAtTime(0.4, start + at + 0.02)
    volume.gain.linearRampToValueAtTime(0, start + at + 0.18)
    tone.connect(volume).connect(audio.destination)
    tone.start(start + at)
    tone.stop(start + at + 0.2)
  }
}

let failed // Why the last notification was not shown.
async function notify(title, body) {
  if (!window.Notification || Notification.permission !== 'granted') return // See problems.
  // With the same tag, two tabs show only one.
  const content = { body, icon: 'icon-192.png', tag: 'ba-dashboard ' + title }
  try {
    try {
      const shown = new Notification(title, content)
      shown.onclick = () => { window.focus(); shown.close() }
    } catch { // A phone only accepts those of worker.js, which also has the click.
      await (await navigator.serviceWorker.getRegistration()).showNotification(title, content)
    }
    failed = undefined
  } catch {
    failed = 'This browser cannot show the notifications of a page: choose the sound.'
  }
  changed()
}

// problems tells why a signal would not come. Otherwise a silent page would look like a quiet day.
function problems() {
  const list = []
  if (withSound() && !window.AudioContext) list.push('This browser cannot play the sound of the new alerts.')
  else if (withSound() && audio && audio.state !== 'running' && Date.now() - (clickedAt ?? preparedAt) > 1000) {
    list.push(clickedAt ? 'The browser cannot play the sound of the new alerts: check the sound of this computer.' : 'The browser refuses the sound of the new alerts until you click on this page.')
  }
  if (withNotification()) {
    if (!window.isSecureContext) list.push('The browser only shows the notifications of the new alerts if this page uses HTTPS.')
    else if (!window.Notification) list.push('This browser has no notifications for the new alerts.')
    else if (Notification.permission === 'denied') list.push('The browser refuses the notifications of the new alerts: allow them in its settings for this page.')
    else if (Notification.permission !== 'granted') list.push('The notifications of the new alerts are not allowed yet: press "Try it" in the settings.')
    else if (failed) list.push(failed)
  }
  return list
}

export const signalNotices = () => problems().map(text => h('p', { class: 'notice error' }, text))

// startSignals gives what shows the problems.
export function startSignals(show) {
  changed = show
  if (withSound()) prepareSound()
  setTimeout(changed, 1500) // The browser takes some time to accept the sound.
}

async function askPermission() {
  if (withNotification() && window.isSecureContext && window.Notification?.permission === 'default') await Notification.requestPermission()
}

// signalSettings are for the window of the settings.
export function signalSettings() {
  const box = h('div', { class: 'signals', role: 'group', 'aria-label': 'New alerts' })
  const draw = () => {
    const off = mode() === 'off', list = problems()
    box.replaceChildren(...[
      select('When an alert comes', Object.entries(modes), mode(), choose),
      !off && select('From this level', levels.map((level, i) => [level, i === 0 ? 'Only critical' : level === 'none' ? 'All, even without a level' : `${levelNames[level]} or more serious`]), minLevel(), v => settings.set('signal_level', v)),
      !off && h('small', {}, 'Only while this page is open, for the alerts of its view that are not muted. This browser remembers it.', matchMedia('(pointer: coarse)').matches && ' A phone stops the page when its screen is off: what must wake you up is a receiver of bealerted.'),
      ...list.map(text => h('p', { class: 'notice error', role: 'alert' }, text)),
      !off && button('Try it', async () => {
        await askPermission()
        signal('This is a test', `This is how ba-dashboard tells a new alert. It is ${time(new Date().toISOString())}.`)
        setTimeout(draw, 300)
      }),
    ].filter(Boolean))
  }
  async function choose(value) {
    settings.set('signal', value)
    waiting.clear()
    if (withSound()) { prepareSound(); allowSound() }
    await askPermission()
    draw()
    box.querySelector('select').focus()
    changed()
  }
  draw()
  return box
}
