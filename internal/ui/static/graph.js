import { api, duration, h, isUTC, matcherText, select, svg, time, tip } from './lib.js'

// The graph of an alert: the values that its rule sees, and its threshold.

const ranges = [['', 'Whole alert'], ['1h', '1 hour'], ['6h', '6 hours'], ['1d', '24 hours'], ['7d', '7 days']]
const width = 760, height = 230, left = 58, right = 14, top = 12, bottom = 26
const colors = 7

// An alert that comes from another program has no rule here.
export const hasGraph = (page, a) => Boolean(page.status.rules && a.labels.alertgroup && a.labels.alertname && !page.status.disabled.includes('alert_graphs'))

const keyOf = a => JSON.stringify([a.labels, a.startsAt ?? a.activeAt])

export function graphButton(page, a) {
  if (!hasGraph(page, a)) return null
  page.graphs ??= new Map()
  const key = keyOf(a), open = page.graphs.has(key)
  return h('button', {
    type: 'button', class: 'button', 'aria-expanded': String(open), 'data-key': 'graph ' + key,
    onclick: () => { open ? page.graphs.delete(key) : load(page, a, ''); page.draw() },
  }, 'Graph')
}

async function load(page, a, range) {
  const key = keyOf(a), mine = { range, before: page.graphs.get(key)?.data }
  page.graphs.set(key, mine)
  const query = new URLSearchParams([...Object.entries(a.labels).map(([name, value]) => ['label', matcherText({ name, op: '=', value })]), ['start', a.startsAt ?? a.activeAt]])
  const over = a.state === 'resolved' || (a.endsAt && new Date(a.endsAt) < new Date())
  if (over) query.set('end', a.endsAt)
  if (range) query.set('range', range)
  try {
    mine.data = await api('api/bealerted/v1/alert-graph?' + query)
  } catch (e) {
    mine.error = e.message
  }
  if (page.graphs.get(key) === mine) page.draw() // It may be closed, or have another range now.
}

export function graphBlock(page, a) {
  const shown = page.graphs?.get(keyOf(a))
  if (!shown) return null
  const g = shown.data ?? shown.before
  return h('section', { class: 'graph', 'aria-label': 'Graph', 'aria-busy': shown.data || shown.error ? undefined : 'true' },
    h('div', { class: 'graph-head' }, select('Period', ranges, shown.range, v => { load(page, a, v); page.draw() }),
      g && !shown.error && h('small', {}, `One value every ${duration(g.step)}, from ${g.datasource}`)),
    shown.error ? h('p', { class: 'notice error', role: 'alert' }, 'No graph: ' + shown.error)
      : !g ? h('p', { class: 'empty' }, 'Loading…') : content(a, g))
}

function content(a, g) {
  const drawn = g.series.some(s => s.values.some(v => v !== null))
  const over = a.state === 'resolved' || (a.endsAt && new Date(a.endsAt) < new Date())
  const periods = [{ startsAt: a.startsAt ?? a.activeAt, endsAt: over ? a.endsAt : undefined }]
  return [
    g.partial && h('p', { class: 'notice' }, 'The data source only has a part of the data now.'),
    drawn ? h('div', { class: 'scroll' }, chart(periods, g)) : h('p', { class: 'empty' }, 'The rule has no value for this alert in this period.'),
    drawn && legend(g, 'Alert active'),
    h('pre', {}, g.expr),
    g.threshold?.others && h('p', { class: 'note' }, 'The rule also has other conditions, which are not in the graph.'),
  ]
}

const compact = new Intl.NumberFormat('en-US', { maximumSignificantDigits: 4, notation: 'compact' })
const exact = new Intl.NumberFormat('en-US', { maximumSignificantDigits: 6 })
// Very small numbers are unreadable without an exponent.
const short = (n, format = compact) => n !== 0 && Math.abs(n) < 0.0001 ? n.toExponential(2) : format.format(n)

const colorOf = i => i < colors ? 'line-' + (i + 1) : 'line-other'
const swatch = className => svg('svg', { width: 18, height: 12, 'aria-hidden': 'true' }, svg('path', { d: 'M1 6H17', class: className }))

export function legend(g, active) {
  // Only the labels that tell the lines apart.
  const names = [...new Set(g.series.flatMap(s => Object.keys(s.labels)))].filter(name => new Set(g.series.map(s => s.labels[name])).size > 1)
  return h('p', { class: 'legend' },
    g.series.length === 1 ? h('span', {}, swatch('line line-1'), 'Value')
      : g.series.map((s, i) => h('span', {}, swatch('line ' + colorOf(i)), names.map(name => `${name}: ${s.labels[name] ?? ''}`).join(', '))),
    g.threshold && h('span', {}, swatch('threshold'), `Fires if ${g.threshold.op} ${short(g.threshold.value, exact)}` + (g.for ? ` for ${duration(g.for)}` : '')),
    active && h('span', {}, svg('svg', { width: 12, height: 12, 'aria-hidden': 'true' }, svg('rect', { width: 12, height: 12, class: 'alert-time' })), active))
}

// ticks gives round numbers inside a range.
function ticks(low, high, count) {
  const rough = (high - low) / count, power = 10 ** Math.floor(Math.log10(rough))
  const step = [1, 2, 5, 10].map(n => n * power).find(n => n >= rough) ?? 10 * power
  const list = []
  for (let i = Math.ceil(low / step); i * step <= high; i++) list.push(i * step || 0) // Never -0.
  return list
}

// chart draws the values, and the periods when an alert is active.
export function chart(periods, g) {
  const from = Date.parse(g.from), step = g.step * 1000, to = from + (g.points - 1) * step
  const values = g.series.flatMap(s => s.values.filter(v => v !== null)).concat(g.threshold ? [g.threshold.value] : [])
  let low = Math.min(...values), high = Math.max(...values)
  const margin = (high - low) * 0.08 || Math.abs(high) * 0.1 || 1
  // An axis that starts below zero would be strange for what is never negative.
  low = low >= 0 && low < margin * 4 ? 0 : low - margin
  high += margin
  const x = at => left + (width - left - right) * (to > from ? (at - from) / (to - from) : 0.5)
  const y = v => top + (height - top - bottom) * (high - v) / (high - low)
  const format = new Intl.DateTimeFormat('en-GB', { ...(to - from > 2 * 86400000 ? { day: 'numeric', month: 'short' } : { hour: '2-digit', minute: '2-digit' }), timeZone: isUTC() ? 'UTC' : undefined })
  const active = periods.map(p => [Math.max(Date.parse(p.startsAt), from), Math.min(p.endsAt ? Date.parse(p.endsAt) : to, to)]).filter(([start, end]) => end >= start)
  const line = list => list.reduce(({ path, drawing }, v, i) => v === null ? { path, drawing: false }
    : { path: path + `${drawing ? 'L' : 'M'}${x(from + i * step).toFixed(1)} ${y(v).toFixed(1)}` + (drawing ? '' : 'h0'), drawing: true }, { path: '' }).path
  const half = (width - left - right) / Math.max(g.points - 1, 1) / 2
  const several = g.series.length > 1
  const points = Array.from({ length: g.points }, (_, i) => {
    const at = x(from + i * step), found = g.series.map((s, n) => [s.values[i], n]).filter(([v]) => v !== null)
    return tip(svg('g', { class: 'point', tabindex: i === 0 ? 0 : -1, role: 'img', 'data-key': 'point ' + i },
      svg('rect', { x: at - half, y: top, width: 2 * half || 10, height: height - top - bottom }),
      svg('path', { d: `M${at} ${top}V${height - bottom}` }),
      found.map(([v, n]) => svg('circle', { cx: at, cy: y(v), r: 4, class: 'dot ' + colorOf(n) }))),
    found.length ? found.map(([v]) => short(v, exact)).join(several ? ' · ' : '') : 'No value', time(new Date(from + i * step).toISOString()))
  })
  const move = e => {
    const i = points.indexOf(document.activeElement)
    const next = { ArrowLeft: i - 1, ArrowRight: i + 1, Home: 0, End: points.length - 1 }[e.key]
    if (i < 0 || !points[next]) return
    e.preventDefault()
    points[i].setAttribute('tabindex', -1)
    points[next].setAttribute('tabindex', 0)
    points[next].focus()
  }
  return svg('svg', { class: 'chart graph-chart', viewBox: `0 0 ${width} ${height}`, role: 'group', 'aria-label': `Values of the rule from ${time(new Date(from).toISOString())} to ${time(new Date(to).toISOString())}`, onkeydown: move },
    active.map(([start, end]) => svg('rect', { class: 'alert-time', x: x(start), y: top, width: Math.max(x(end) - x(start), 2), height: height - top - bottom })),
    ticks(low, high, 6).map(v => [svg('path', { class: 'grid', d: `M${left} ${y(v)}H${width - right}` }), svg('text', { x: left - 8, y: y(v) + 4, 'text-anchor': 'end' }, short(v))]),
    [0, 1, 2, 3, 4].filter(i => to > from || i === 2).map(i => {
      const at = from + (to - from) * i / 4
      return svg('text', { x: x(at), y: height - 8, 'text-anchor': to > from && i === 0 ? 'start' : to > from && i === 4 ? 'end' : 'middle' }, format.format(at))
    }),
    g.threshold && svg('path', { class: 'threshold', d: `M${left} ${y(g.threshold.value)}H${width - right}` }),
    g.series.map((s, i) => svg('path', { class: 'line ' + colorOf(i), d: line(s.values) })),
    points)
}
