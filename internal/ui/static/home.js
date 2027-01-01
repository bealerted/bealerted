import { api, button, fromField, h, isUTC, settings, svg, tip, zone } from './lib.js'

const number = n => n.toLocaleString('en-US')
const alertsText = n => n === 1 ? '1 alert' : number(n) + ' alerts'
const periods = [30, 90, 180, 365]
// The colors of the sources are given in the order of the configuration, the same in both charts.
const colors = 7
const bars = 10

const card = (title, className, ...content) => h('section', { class: 'block card ' + className }, h('h2', {}, title), content)
const query = values => '?' + new URLSearchParams(values)

// The days of the period cannot be older than what the history keeps.
function periodsOf(status) {
  const kept = Math.ceil((status.history?.retention ?? 0) / 86400)
  return periods.filter((days, i) => i === 0 || periods[i - 1] < kept)
}
function daysOf(page) {
  const days = Number(page.get('days') || settings.get('days', '90')), choices = periodsOf(page.status)
  return choices.includes(days) ? days : choices.at(-1)
}

export default {
  title: 'Home',
  remote: true,
  load: (status, page, signal) => api('api/ui/v1/home' + query({ days: daysOf(page), zone: zone() }), { signal }),
  toolbar: () => [],
  draw: (page, s) => [
    kubernetesNotice(page.status),
    s.rules?.missingData > 0 && h('p', { class: 'notice' }, h('a', { href: '#/rules' + query({ state: 'missing data' }) }, s.rules.missingData === 1 ? '1 rule no longer finds its data' : number(s.rules.missingData) + ' rules no longer find their data'), s.rules.missingData === 1 ? ' and does nothing.' : ' and do nothing.'),
    figures(s),
    s.activity && h('div', { class: 'charts' }, activity(page, s.activity), s.activity.receivers.length > 0 && receivers(page, s.activity)),
    s.notifiers?.receivers.length > 0 && notifications(page, s.notifiers),
    s.sources.length > 1 && h('div', { class: 'charts' },
      pie(s.sources, 'alerts', 'Firing alerts by data source', 'No alert of a rule fires.', name => '#/rules' + query({ datasource: name, state: 'firing' })),
      pie(s.sources, 'rules', 'Rules by data source', 'No rule.', name => '#/rules' + query({ datasource: name }))),
  ],
}

function kubernetesNotice(status) {
  const all = status.kubernetesRules ?? []
  const invalid = all.reduce((n, k) => n + k.invalid.length, 0), failed = all.some(k => k.lastError)
  const problems = [failed && 'the rules of Kubernetes cannot be read', invalid > 0 && (invalid === 1 ? '1 PrometheusRule is invalid' : number(invalid) + ' PrometheusRule are invalid')].filter(Boolean).join(', and ')
  return problems && h('p', { class: 'notice' }, h('a', { href: '#/rules' }, problems[0].toUpperCase() + problems.slice(1)), '.')
}

function figure(label, note, href, ...value) {
  return h('a', { class: 'figure', href }, h('span', {}, label), h('strong', {}, value), h('small', {}, note))
}

function figures(s) {
  const of = (part, total) => [number(part), h('span', {}, ' / ' + number(total))]
  return h('div', { class: 'block figures' },
    s.unsilenced === null ? figure('Firing alerts', 'in total', '#/alerts?state=firing', number(s.firing))
      : figure('Firing alerts', 'without silence / in total', '#/alerts', of(s.unsilenced, s.firing)),
    s.rules && figure('Firing rules', 'firing / in total', '#/rules?state=firing', of(s.rules.firing, s.rules.total)),
    s.levels && h('div', { class: 'levels', role: 'group', 'aria-label': 'Firing alerts by level' }, s.levels.map(({ name, alerts }) =>
      h('a', { class: `figure level ${name} ${alerts ? '' : 'none'}`, href: '#/alerts' + query({ filter: `level=~"(?i)${name}"` }) },
        h('span', {}, name[0].toUpperCase() + name.slice(1)), h('strong', {}, number(alerts)), h('small', {}, alerts === 1 ? 'alert' : 'alerts')))))
}

// steps cuts the numbers of alerts of the days in at most four ranges with as many values.
function steps(days) {
  const values = [...new Set(days.map(d => d.alerts).filter(Boolean))].sort((a, b) => a - b), ranges = Math.min(4, values.length)
  return Array.from({ length: ranges }, (_, i) => values.slice(Math.floor(i * values.length / ranges), Math.floor((i + 1) * values.length / ranges)))
    .map(part => [part[0], part.at(-1)])
}

const dayText = (day, options) => new Intl.DateTimeFormat('en-GB', { ...options, timeZone: 'UTC' }).format(new Date(day + 'T12:00Z'))

function activity(page, { days, oldest }) {
  const chosen = daysOf(page), ranges = steps(days), total = days.reduce((n, d) => n + d.alerts, 0)
  const pitch = days.length > 200 ? 15 : days.length > 100 ? 18 : 22, size = pitch - 3, left = 32, top = 18
  const first = (new Date(days[0].name + 'T12:00Z').getUTCDay() + 6) % 7 // From Monday.
  const weeks = Math.ceil((first + days.length) / 7)
  const next = day => new Date(Date.parse(day + 'T12:00Z') + 86400000).toISOString().slice(0, 10)
  const cells = days.map(({ name, alerts }, i) => {
    const level = alerts && ranges.findIndex(([, end]) => alerts <= end) + 1
    const range = { period: 'custom', from: fromField(name + 'T00:00').toISOString(), to: new Date(fromField(next(name) + 'T00:00') - 1).toISOString() }
    return tip(svg('a', {
      href: '#/history' + query(range), tabindex: i === days.length - 1 ? 0 : -1, 'data-key': 'day ' + name, class: 'day',
    }, svg('rect', { x: left + Math.floor((first + i) / 7) * pitch, y: top + (first + i) % 7 * pitch, width: size, height: size, rx: 3, class: 'heat-' + level })),
    alerts ? alertsText(alerts) : 'No alert', dayText(name, { weekday: 'short', day: 'numeric', month: 'long', year: 'numeric' }))
  })
  // One stop for the keyboard, then the arrows.
  const move = e => {
    const step = { ArrowLeft: -7, ArrowRight: 7, ArrowUp: -1, ArrowDown: 1, Home: -cells.length, End: cells.length }[e.key]
    if (!step) return
    e.preventDefault()
    const at = cells.indexOf(document.activeElement)
    const to = Math.abs(step) === cells.length ? (step < 0 ? 0 : cells.length - 1) : at + step
    if (at < 0 || !cells[to]) return
    cells[at].setAttribute('tabindex', -1)
    cells[to].setAttribute('tabindex', 0)
    cells[to].focus()
  }
  let last = -3
  const months = days.map(({ name }, i) => {
    const week = Math.floor((first + i) / 7)
    if ((i > 0 && !name.endsWith('-01')) || week - last < 3) return null
    // The first month has no name if the next one is too close.
    if (i === 0 && days.slice(0, 21 - first).some((d, j) => j > 0 && d.name.endsWith('-01'))) return null
    last = week
    return svg('text', { x: Math.min(left + week * pitch, left + weeks * pitch - 24), y: 11 }, dayText(name, { month: 'short' }))
  })
  const width = left + weeks * pitch, height = top + 7 * pitch
  const choose = h('select', {
    'aria-label': 'Period', 'data-key': 'period', value: String(chosen),
    onchange: e => { settings.set('days', e.target.value); page.set({ days: e.target.value }) },
  }, periodsOf(page.status).map(n => h('option', { value: String(n) }, `Last ${n} days`)))
  const start = oldest && new Date(new Date(oldest).getTime() - (isUTC() ? 0 : new Date(oldest).getTimezoneOffset() * 60000)).toISOString().slice(0, 10)
  const drawing = h('div', { class: 'scroll' }, svg('svg', { class: 'chart', viewBox: `0 0 ${width} ${height}`, width, height, role: 'group', 'aria-label': 'Alerts that started each day', onkeydown: move },
    months, ['Mon', 'Wed', 'Fri'].map((text, i) => svg('text', { x: 0, y: top + i * 2 * pitch + size / 2 + 4 }, text)), cells))
  requestAnimationFrame(() => { drawing.scrollLeft = drawing.scrollWidth }) // The last days first, on a narrow screen.
  return h('section', { class: 'block card heat' },
    h('div', { class: 'card-head' }, h('h2', {}, 'Alerts by day'), choose),
    h('p', { class: 'note' }, h('b', {}, number(total)), total === 1 ? ' alert started' : ' alerts started', start > days[0].name && `, the history starts on ${dayText(start, { day: 'numeric', month: 'long', year: 'numeric' })}`,
      !page.status.history.stored && ', a restart clears them'),
    drawing,
    h('p', { class: 'legend' }, [['0', 0], ...ranges.map(([from, to], i) => [from === to ? number(from) : `${number(from)}–${number(to)}`, i + 1])].map(([text, level]) =>
      h('span', {}, svg('svg', { width: 12, height: 12, 'aria-hidden': 'true' }, svg('rect', { width: 12, height: 12, rx: 3, class: 'heat-' + level })), text)), 'by day'))
}

function receivers(page, { receivers: list, days }) {
  const most = Math.max(1, list[0].alerts), all = page.shown.has('receivers')
  return card('Alerts sent by receiver', 'bars',
    h('p', { class: 'note' }, `Alerts of the last ${days.length} days that each receiver was notified of`),
    h('ul', {}, (all ? list : list.slice(0, bars)).map(({ name, alerts }) => {
      const bar = h('i', { class: 'bar' })
      bar.style.width = 100 * alerts / most + '%'
      return tip(h('li', { tabindex: 0, 'data-key': 'receiver ' + name }, h('span', { class: 'bar-name' }, name), h('span', { class: 'track' }, alerts > 0 && bar, h('b', {}, number(alerts)))),
        alertsText(alerts), name)
    })),
    !all && list.length > bars && button(`Show all (${list.length})`, () => { page.shown.set('receivers', 1); page.draw() }, 'plain'))
}

// notifications compares what the channels sent and lost.
function notifications(page, { receivers: list, days }) {
  const most = Math.max(1, ...list.map(r => r.sent + r.lost)), all = page.shown.has('notifications')
  const bar = (n, className) => {
    if (!n) return null
    const part = h('i', { class: 'bar ' + className })
    part.style.width = 100 * n / most + '%'
    return part
  }
  const key = className => svg('svg', { width: 12, height: 12, 'aria-hidden': 'true' }, svg('rect', { width: 12, height: 12, rx: 3, class: className }))
  return card('Notifications by receiver', 'bars notifications',
    h('p', { class: 'note' }, `Notifications of the last ${days} days, for all the channels of each receiver`),
    h('ul', {}, (all ? list : list.slice(0, bars)).map(({ name, sent, lost }) => tip(h('li', { tabindex: 0, 'data-key': 'notifications ' + name },
      h('a', { class: 'bar-name', href: '#/notifiers' + query({ search: name }) }, name),
      h('span', { class: 'track' }, bar(sent, 'sent'), bar(lost, 'lost'), h('b', {}, number(sent), lost > 0 && h('small', {}, ` + ${number(lost)} lost`)))),
    `${number(sent)} sent, ${number(lost)} lost`, name))),
    !all && list.length > bars && button(`Show all (${list.length})`, () => { page.shown.set('notifications', 1); page.draw() }, 'plain'),
    h('p', { class: 'legend' }, h('span', {}, key('sent'), 'Sent'), h('span', {}, key('lost'), 'Lost, after all the attempts')))
}

function pie(sources, what, title, empty, href) {
  const total = sources.reduce((n, s) => n + s[what], 0)
  const share = n => total ? (n > 0 && n / total < 0.01 ? '<1' : Math.round(100 * n / total)) + '%' : ''
  // The sources without a color of their own are one slice.
  const own = sources.length > colors + 1 ? colors : sources.length
  const slices = sources.slice(0, own).map((s, i) => ({ name: s.name, n: s[what], color: 'series-' + (i + 1) }))
  if (own < sources.length) slices.push({ name: 'Other data sources', n: sources.slice(own).reduce((n, s) => n + s[what], 0), color: 'series-other' })
  let turn = 0
  const at = part => `${80 + 78 * Math.sin(2 * Math.PI * part)} ${80 - 78 * Math.cos(2 * Math.PI * part)}`
  const parts = slices.filter(s => s.n > 0).map(({ name, n, color }) => {
    const from = turn / total, to = (turn += n) / total
    const shape = n === total ? svg('circle', { cx: 80, cy: 80, r: 78 }) : svg('path', { d: `M80 80L${at(from)}A78 78 0 ${to - from > 0.5 ? 1 : 0} 1 ${at(to)}Z` })
    return tip(svg('g', { class: 'slice ' + color, tabindex: 0, role: 'img', 'data-key': `${what} ${name}` }, shape), `${number(n)} (${share(n)})`, name)
  })
  return card(title, 'pie', h('div', { class: 'pie-content' },
    svg('svg', { class: 'chart', viewBox: '0 0 160 160', width: 160, height: 160, role: 'group', 'aria-label': title }, total ? parts : svg('circle', { cx: 80, cy: 80, r: 77, class: 'no-data' })),
    h('div', { class: 'pie-values' }, !total && h('p', { class: 'note' }, empty), h('table', {}, h('tbody', {}, sources.map((s, i) => h('tr', {},
      h('td', {}, svg('svg', { width: 12, height: 12, class: i < own ? 'series-' + (i + 1) : 'series-other', 'aria-hidden': 'true' }, svg('rect', { width: 12, height: 12, rx: 3 })), h('a', { href: href(s.name) }, s.name)),
      h('td', { class: 'number' }, number(s[what])), h('td', { class: 'number' }, share(s[what])))))))))
}
