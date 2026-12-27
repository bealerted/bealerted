import { graphBlock, graphButton } from './graph.js'
import { annotated, api, badge, button, duration, facts, field, fold, fromField, h, labelChips, link, matcherText, parseFilter, runbook, search, select, since, time, toField } from './lib.js'

const periods = [['', 'All'], ['1h', 'Last hour'], ['24h', 'Last 24 hours'], ['7d', 'Last 7 days'], ['30d', 'Last 30 days'], ['custom', 'Custom']]
const seconds = { '1h': 3600, '24h': 86400, '7d': 7 * 86400, '30d': 30 * 86400 }

const size = 50
// A request only reads a part of a long history: how many follow by themselves.
const requests = 20

// The server filters and cuts in pages: only the page that is shown is loaded.
async function load(status, page) {
  const { matchers, words } = parseFilter(page.get('filter')), period = page.get('period')
  const query = new URLSearchParams([...matchers.map(m => ['filter', matcherText(m)]), ...words.map(w => ['word', w])])
  if (seconds[period]) query.set('from', new Date(Date.now() - seconds[period] * 1000).toISOString())
  for (const name of ['state', 'cursor', ...(period === 'custom' ? ['from', 'to'] : [])]) if (page.get(name)) query.set(name, page.get(name))
  const asked = page.asked, alerts = []
  for (let i = 1; ; i++) {
    query.set('limit', size - alerts.length)
    const part = await api('api/ui/v1/history?' + query)
    alerts.push(...part.alerts)
    // Another request of the page replaces this one.
    if (!part.reached || i === requests || page.asked !== asked) return { ...part, alerts }
    query.set('cursor', part.next)
  }
}

// Other filters start again from the first page.
function filter(page, values, redraw) {
  page.trail = []
  page.set({ ...values, cursor: '' }, redraw)
}

function turn(page, cursor) {
  page.opened.clear()
  page.set({ cursor })
  document.getElementById('main').focus()
  scrollTo(0, 0)
}

const dateField = (page, label, name) => field(label, h('input', {
  type: 'datetime-local', value: page.get(name) ? toField(new Date(page.get(name))) : '',
  onchange: e => filter(page, { [name]: e.target.value ? fromField(e.target.value).toISOString() : '' }),
}))

export default {
  title: 'History',
  remote: true,
  load,
  toolbar: page => [
    select('Period', periods, page.get('period'), v => filter(page, v === 'custom'
      ? { period: v, from: page.get('from') || new Date(Date.now() - 86400000).toISOString() } : { period: v, from: '', to: '' }, true)),
    page.get('period') === 'custom' && dateField(page, 'From', 'from'),
    page.get('period') === 'custom' && dateField(page, 'To', 'to'),
    select('State', [['', 'All'], ['firing', 'Firing'], ['resolved', 'Resolved']], page.get('state'), v => filter(page, { state: v })),
    search('Filter', 'team="db", severity=~"page|high" or any text', page.get('filter'), v => filter(page, { filter: v })),
  ],
  draw(page, { alerts, next, reached, oldest }) {
    const { stored, retention } = page.status.history, cursor = page.get('cursor')
    page.trail ??= []
    const addFilter = (name, value) => {
      const text = matcherText({ name, op: '=', value }), current = page.get('filter').trim()
      if (!current.includes(text)) filter(page, { filter: current ? `${current}, ${text}` : text }, true)
    }
    const filtered = ['period', 'state', 'filter'].some(name => page.get(name))
    return [
      h('p', { class: 'totals' },
        h('span', {}, `An alert is kept for ${duration(retention)} after its end.`),
        !stored && h('span', {}, 'In memory only: a restart clears it.'), stored && oldest && h('span', {}, 'Recorded since ' + time(oldest))),
      reached && h('p', { class: 'notice' }, `Few alerts match. The search went back to ${time(reached)}: go to the older ones to continue.`),
      alerts.length === 0 && !reached && h('p', { class: 'block empty' }, filtered || cursor ? 'No alert matches the filters.' : 'No alert yet.'),
      alerts.length > 0 && h('div', { class: 'block source' }, alerts.map(a => pastAlert(page, a, addFilter))),
      (cursor || next) && h('nav', { class: 'pager', 'aria-label': 'Pages' },
        h('button', { type: 'button', class: 'button', 'data-key': 'newest', disabled: !cursor, onclick: () => { page.trail = []; turn(page, '') } }, 'Newest'),
        h('button', { type: 'button', class: 'button', 'data-key': 'newer', disabled: !page.trail.length, onclick: () => turn(page, page.trail.pop()) }, 'Newer'),
        h('button', { type: 'button', class: 'button', 'data-key': 'older', disabled: !next, onclick: () => { page.trail.push(cursor); turn(page, next) } }, 'Older')),
    ]
  },
}

function pastAlert(page, a, addFilter) {
  const firing = a.state === 'firing', others = Object.entries(a.labels).filter(([name]) => name !== 'alertname')
  const length = firing ? since(a.startsAt) : duration((new Date(a.endsAt) - new Date(a.startsAt)) / 1000)
  return fold(page, a.startsAt + JSON.stringify(a.labels) + (a.endsAt ?? ''), {
    state: firing ? 'firing' : 'inactive',
    name: [a.labels.alertname ?? '(no name)', h('small', {}, a.annotations.summary ?? others.map(([k, v]) => `${k}: ${v}`).join(', '))],
    badges: [h('span', {}, time(a.startsAt)), h('span', {}, `for ${length}`), badge(a.state, firing ? 'firing' : 'inactive')],
    content: () => h('div', { class: 'details' }, h('div', { class: 'actions' }, runbook(a.annotations), graphButton(page, a)), graphBlock(page, a), facts([
      ['Started', time(a.startsAt)],
      !firing && ['Ended', time(a.endsAt)],
      ['Duration', length],
      ['Labels', labelChips(a.labels, addFilter)],
      ...Object.entries(a.annotations).map(([name, value]) => [name, annotated(value)]),
      a.generatorURL && ['Source', link(a.generatorURL)],
    ])),
  })
}
