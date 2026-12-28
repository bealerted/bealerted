// What the screens and the widgets have in common: they ask for their alerts again and again,
// and tell when they are no longer up to date.
import { dress } from './brand.js'
import { api, duration, h } from './lib.js'

// How often the page asks for the alerts, and how long an answer can take, in ms. Without a limit, a network that
// loses everything would leave old alerts on the screen, without any notice.
const interval = 5000, patience = 15000
const main = document.getElementById('main'), notices = document.getElementById('notices')

// The times are those of the place where the page is shown.
export const hour = date => new Date(date).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
export const ago = date => {
  const minutes = Math.floor((Date.now() - new Date(date)) / 60000)
  return minutes < 1 ? 'now' : duration(minutes * 60)
}
export const levels = [['critical', 'critical'], ['high', 'high'], ['medium', 'medium'], ['low', 'low'], ['none', 'without level']]
// details are the servers and the labels of a card, on a line.
export const details = (one, data) => [
  data.map && [h('b', {}, one.places ? one.places.slice(0, 3).join(', ') + (one.places.length > 3 ? ` and ${one.places.length - 3} more` : '') : 'Not on the map'), one.labels.length > 0 || data.servers.length > 1 ? ' · ' : ' '],
  one.outdated && h('span', { class: 'outdated' }, 'outdated '),
  [data.servers.length > 1 && one.servers.join(', '), ...one.labels.map(l => `${l.name}: ${l.value}`)].filter(Boolean).join(' · '),
]

const darkSystem = matchMedia('(prefers-color-scheme: dark)')

// follow calls draw with the last answer, at each change and each second. choose finds what to show in an answer.
export function follow(path, draw, choose = data => ({ view: data })) {
  let answer, lostAt, asking = false
  const missing = { 'ba-incident': 'incidents and maintenances', 'ba-status': 'state of the products' }
  const show = () => {
    const chosen = answer && choose(answer), data = chosen?.view
    document.body.classList.toggle('lost', Boolean(lostAt))
    const down = data?.servers.filter(s => s.state === 'down') ?? []
    notices.replaceChildren(...[
      lostAt && h('p', {}, `${lostAt.text} ${data ? `This page is not up to date since ${hour(lostAt.at)}.` : ''}`),
      down.length > 0 && h('p', {}, `${down.map(s => `${s.name} (since ${hour(s.since)})`).join(', ')} ${down.length === 1 ? 'does' : 'do'} not answer: some alerts may be missing or over.`),
      ...(data?.programs ?? []).filter(p => p.state === 'down').map(p => h('p', { class: 'aside' }, `${p.name} (since ${hour(p.since)}) does not answer: the ${missing[p.name]} ${p.known ? 'may be old.' : 'cannot be shown.'}`)),
    ].filter(Boolean))
    if (!data) return lostAt && main.replaceChildren()
    const theme = data.theme === 'system' ? (darkSystem.matches ? 'dark' : 'light') : data.theme
    dress(data.looks?.[theme], theme)
    document.title = `${data.alerts ? `(${data.alerts}) ` : ''}${data.title}`
    draw(data, { ...chosen, lost: Boolean(lostAt) })
  }
  const refresh = async () => {
    if (asking) return
    asking = true
    const limit = new AbortController()
    const timer = setTimeout(() => limit.abort(), patience)
    try {
      const next = await api(path, { signal: limit.signal })
      // After an upgrade, the files of the page may be new too. The server answers: it can be read again.
      if (answer && next.version !== answer.version) return location.reload()
      answer = next
      lostAt = undefined
    } catch (e) {
      lostAt ??= { at: Date.now() }
      lostAt.text = limit.signal.aborted ? 'ba-display does not answer.' : e.message
    } finally {
      clearTimeout(timer)
      asking = false
    }
    show()
  }
  refresh()
  setInterval(refresh, interval)
  setInterval(show, 1000) // The clock, the durations and the pages that turn.
  addEventListener('resize', show)
}

// calm is what to show without any alert. It never says that all is well during an outage.
// Well is false if something else is wrong.
export function calm({ servers }, well = true) {
  const of = state => servers.filter(s => s.state === state)
  const unknown = of('unknown'), sure = !unknown.length && !of('down').length
  return h('p', { class: 'calm' }, unknown.length ? `Waiting for the first answer of ${unknown.map(s => s.name).join(', ')}…` : sure ? 'No alert' : 'No known alert', sure && well && h('small', {}, 'All is well.'))
}
