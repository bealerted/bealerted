import { around, quiet } from './around.js'
import { logo } from './brand.js'
import { count, h } from './lib.js'
import { mapped, unmapped } from './map.js'
import { rotation } from './rotation.js'
import { normal, values } from './values.js'
import { ago, calm, details, follow, hour, levels } from './view.js'

const [top, others, numbers, main, more] = ['top', 'around', 'values', 'main', 'more'].map(id => document.getElementById(id))
// The size of a card at the scale 1, and the space between two, in rem.
const card = { width: 21, height: 7 }, gap = 0.75
// The cards are as large as they can be while all of them fit.
const scales = [2.4, 2.1, 1.8, 1.5, 1.25, 1]

let drawn

// fit finds how many cards the screen has room for.
function fit(n, place) {
  const rem = parseFloat(getComputedStyle(document.documentElement).fontSize)
  const box = place.getBoundingClientRect()
  let room
  for (const scale of scales) {
    const columns = Math.max(1, Math.floor((box.width / rem + gap) / (card.width * scale + gap)))
    const rows = Math.max(1, Math.floor((box.height / rem + gap) / (card.height * scale + gap)))
    room = { scale, columns, cards: columns * rows }
    if (room.cards >= n) break
  }
  return room
}

const tile = data => one => h('section', { class: 'tile ' + (one.level || 'other') },
  h('header', {}, h('h2', {}, one.name), one.incidents.length > 0 && h('span', { class: 'taken' }, one.incidents.map(id => '#' + id).join(' ')), one.alerts > 1 && h('span', { class: 'number' }, String(one.alerts)), h('span', {}, ago(one.startsAt))),
  h('p', { class: 'text' }, one.text), h('p', { class: 'labels' }, details(one, data)))

const inTurn = rotation()
// All the screens with the same configuration show the same page.
const choose = data => data.turns ? inTurn(data) : { view: data, seconds: Date.now() / 1000 }

follow('api/ba-display/v1/screens/' + location.pathname.split('/').at(-1), (data, { seconds, note, lost }) => {
  top.replaceChildren(logo(), h('h1', {}, data.title),
    ...levels.filter(([level]) => data.levels[level]).map(([level, text]) => h('span', { class: 'count ' + (level === 'none' ? 'other' : level) }, h('b', {}, String(data.levels[level])), text)),
    h('time', {}, hour(Date.now())))
  around(others, data) // Before the cards, which take the rest of the screen.
  values(numbers, data, lost)
  if (!data.map) unmapped(main)
  // Where the cards are. Without an answer of all the servers, nobody knows if a place is quiet.
  const place = data.map ? mapped(main, data, data.servers.every(s => s.state === 'up') && !document.body.classList.contains('lost')) : main
  if (!data.cards.length) {
    drawn = undefined
    place.style.gridTemplateColumns = place.style.gridAutoRows = place.style.fontSize = ''
    place.replaceChildren(calm(data, quiet(data) && normal(data)))
    more.replaceChildren(h('span', {}, note), h('span', {}, data.muted ? `${data.muted} muted` : ''))
    return
  }
  const room = fit(data.cards.length, place)
  const pages = data.turnPages ? Math.ceil(data.cards.length / room.cards) : 1
  const page = Math.floor(seconds / (data.turnPages || 1)) % pages
  const shown = data.cards.slice(page * room.cards, (page + 1) * room.cards)
  const next = h('div', {}, shown.map(tile(data)))
  const layout = JSON.stringify([Boolean(data.map), room, next.innerHTML])
  if (layout !== drawn) {
    drawn = layout
    place.style.fontSize = room.scale + 'rem'
    place.style.gridTemplateColumns = `repeat(${Math.min(room.columns, data.cards.length)}, minmax(0, 1fr))`
    place.style.gridAutoRows = card.height * room.scale + 'rem'
    place.replaceChildren(...next.childNodes)
  }
  const rest = data.alerts - data.cards.slice(0, room.cards).reduce((sum, one) => sum + one.alerts, 0)
  more.replaceChildren(
    h('span', {}, note),
    h('span', {}, pages > 1 ? h('b', {}, `Page ${page + 1} of ${pages}`) : rest > 0 && h('b', {}, `And ${count(rest, 'other alert')} in ${count(data.total - shown.length, 'card')}`)),
    h('span', {}, data.muted ? `${data.muted} muted` : ''))
}, choose)
