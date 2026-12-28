// The values of a screen: a number, its level in words, and a small graph. When a number is no longer known, it
// leaves, and the page tells why.
import { duration, h, svg } from './lib.js'
import { hour } from './view.js'

const width = 200, height = 40, edge = 3

const compact = new Intl.NumberFormat('en-US', { maximumSignificantDigits: 4, notation: 'compact' })
// Very small numbers are unreadable without an exponent.
const text = (n, decimals) => typeof decimals === 'number' ? n.toLocaleString('en-US', { minimumFractionDigits: decimals, maximumFractionDigits: decimals })
  : n !== 0 && Math.abs(n) < 0.0001 ? n.toExponential(2) : compact.format(n)

const reasons = { waiting: 'Waiting for the first answer…', empty: 'No data', several: 'Several values', partial: 'Only a part of the data' }
const reason = one => one.state === 'down' ? `No answer since ${hour(one.since)}` : reasons[one.state]

// graph draws the points, then the value of now. The line stops where nothing is known.
function graph({ graph: { points }, thresholds, value, decimals, threshold, title }) {
  const all = [...points, value], known = all.filter(v => v !== null)
  if (!known.length) return null
  let low = Math.min(...known), high = Math.max(...known)
  const range = high - low || Math.abs(high) || 1
  // A threshold that is far would make the line flat.
  const near = thresholds.filter(t => t.limit >= low - range && t.limit <= high + range)
  const [lowest, highest] = [low, high]
  low = Math.min(low, ...near.map(t => t.limit))
  high = Math.max(high, ...near.map(t => t.limit))
  if (low === high) [low, high] = [low - range, high + range]
  const x = i => (edge + (width - 2 * edge) * i / (all.length - 1)).toFixed(1)
  const y = v => (edge + (height - 2 * edge) * (high - v) / (high - low)).toFixed(1)
  const line = all.reduce(({ path, drawing }, v, i) => v === null ? { path, drawing: false }
    : { path: path + `${drawing ? 'L' : 'M'}${x(i)} ${y(v)}` + (drawing ? '' : 'h0'), drawing: true }, { path: '' }).path
  return { known: [lowest, highest].map(v => text(v, decimals)), drawing: svg('svg', { viewBox: `0 0 ${width} ${height}`, preserveAspectRatio: 'none', role: 'img', 'aria-label': `${title}: from ${text(lowest, decimals)} to ${text(highest, decimals)}` },
    near.map(t => svg('path', { class: 'limit' + (t.level === threshold?.level ? ' reached' : ''), d: `M0 ${y(t.limit)}H${width}` })), svg('path', { class: 'trend', d: line })) }
}

const tile = lost => one => {
  // When ba-display does not answer, nobody knows the value of now, nor the time of the graph.
  const known = !lost && one.value !== null, drawn = !lost && one.graph && graph(one)
  const { threshold } = one
  return h('section', { class: 'value ' + (known ? threshold?.level ?? 'normal' : 'other') },
    h('h2', {}, one.title),
    h('p', { class: 'now' }, h('b', {}, known ? text(one.value, one.decimals) : '–'), known && one.unit && [' ', h('span', {}, one.unit)]),
    (!known || threshold) && h('p', { class: 'why' }, known ? `${threshold.level}: ${threshold.op} ${threshold.limit.toLocaleString('en-US', { maximumSignificantDigits: 6 })}` : lost ? 'No answer' : reason(one)),
    drawn && [drawn.drawing, h('p', { class: 'span' }, `${duration(one.graph.seconds)}: ${drawn.known[0]} to ${drawn.known[1]}`)])
}

let shown
export function values(box, data, lost) {
  const next = h('div', {}, data.values.map(tile(lost)))
  if (next.innerHTML === shown) return
  shown = next.innerHTML
  box.replaceChildren(...next.childNodes)
}

// Whether all the values are known, and none of them reaches a threshold.
export const normal = data => data.values.every(one => one.state === 'up' && !one.threshold)
