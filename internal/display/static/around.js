// What a screen shows around the alerts: the incidents, the maintenances and the products.
import { duration, h } from './lib.js'
import { ago, hour } from './view.js'

const states = {
  unavailable: ['critical', 'unavailable'], degraded: ['medium', 'degraded'], unknown: ['other', 'unknown'], operational: ['fine', 'ok'],
}
const chip = (level, ...content) => h('span', { class: 'chip-line ' + level }, content)
// A day is only useful if it is not today.
const when = date => {
  const d = new Date(date)
  return (d.toDateString() === new Date().toDateString() ? '' : d.toLocaleDateString([], { weekday: 'short', day: 'numeric', month: 'short' }) + ' ') + hour(d)
}

const incident = one => chip(one.level || 'someone', h('b', {}, `Incident #${one.id}`), one.title && h('span', { class: 'name' }, one.title),
  h('small', {}, [one.status, one.createdAt && ago(one.createdAt)].filter(Boolean).join(' · ')))
const maintenance = one => chip(one.active ? 'work' : 'other', h('b', {}, one.active ? 'Maintenance' : 'Planned'), h('span', { class: 'name' }, one.title || '#' + one.id),
  h('small', {}, one.active ? 'until ' + when(one.endsAt) : `${when(one.startsAt)}, for ${duration((new Date(one.endsAt) - new Date(one.startsAt)) / 1000)}`))
const product = one => {
  const [level, text] = states[one.state] ?? states.unknown
  return chip(level, h('span', { class: 'name' }, one.title), h('b', {}, text), one.since && h('small', {}, ago(one.since)))
}

let drawn
// around draws a line for each part. What does not fit on it is only counted: the first ones are the
// most useful.
export function around(box, data) {
  const parts = [data.incidents.map(incident), data.maintenances.map(maintenance), data.products.map(product)].filter(items => items.length)
  const next = h('div', {}, parts.map(items => h('div', { class: 'line' }, items)))
  const content = JSON.stringify([innerWidth, innerHeight, next.innerHTML])
  if (content === drawn) return
  drawn = content
  box.replaceChildren(...next.childNodes)
  for (const line of box.children) {
    let hidden = 0
    const more = h('small', { class: 'hidden' })
    while (line.scrollWidth > line.clientWidth && line.querySelectorAll('.chip-line').length > 1) {
      ;[...line.querySelectorAll('.chip-line')].at(-1).remove()
      more.textContent = `and ${++hidden} more`
      line.append(more)
    }
  }
}

// Whether what is around the alerts is also known to be well.
export const quiet = data => data.programs.every(p => p.state === 'up') && !data.incidents.length && data.products.every(p => p.state === 'operational')
