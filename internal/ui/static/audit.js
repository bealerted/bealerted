import { capital, change, summary } from './auditlog.js'
import { api, field, fromField, h, search, select, toField } from './lib.js'

const periods = [['', 'All'], ['24h', 'Last 24 hours'], ['7d', 'Last 7 days'], ['30d', 'Last 30 days'], ['custom', 'Custom']]
const seconds = { '24h': 86400, '7d': 7 * 86400, '30d': 30 * 86400 }
const size = 50

function load(status, page, signal) {
  const period = page.get('period')
  const query = new URLSearchParams([['limit', size], ...page.get('search').trim().split(/\s+/).filter(Boolean).map(word => ['word', word])])
  if (seconds[period]) query.set('from', new Date(Date.now() - seconds[period] * 1000).toISOString())
  for (const name of ['action', 'cursor', ...(period === 'custom' ? ['from', 'to'] : [])]) if (page.get(name)) query.set(name, page.get(name))
  return api('api/bealerted/v1/audit?' + query, { signal })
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
  title: 'Audit log',
  remote: true,
  load,
  toolbar(page) {
    // The actions are known with the first answer. The one of the address may have none anymore.
    const actions = [...new Set([...(page.data?.actions ?? []), ...(page.get('action') ? [page.get('action')] : [])])].sort()
    page.actions = actions.join()
    return [
      select('Period', periods, page.get('period'), v => filter(page, v === 'custom'
        ? { period: v, from: page.get('from') || new Date(Date.now() - 86400000).toISOString() } : { period: v, from: '', to: '' }, true)),
      page.get('period') === 'custom' && dateField(page, 'From', 'from'),
      page.get('period') === 'custom' && dateField(page, 'To', 'to'),
      select('Action', [['', 'All'], ...actions.map(a => [a, capital(a)])], page.get('action'), v => filter(page, { action: v })),
      search('Search', 'A person, a comment, a label…', page.get('search'), v => filter(page, { search: v })),
    ]
  },
  draw(page, answer) {
    const { events, next, actions } = answer, cursor = page.get('cursor')
    page.trail ??= []
    const missing = actions.filter(a => !page.actions.split(',').includes(a))
    if (missing.length && !page.toolbar.contains(document.activeElement)) page.toolbar.replaceChildren(...this.toolbar(page).filter(Boolean))
    const filtered = ['period', 'action', 'search'].some(name => page.get(name))
    return [
      summary(answer),
      events.length === 0 && h('p', { class: 'block empty' }, filtered || cursor ? 'No change matches the filters.' : 'No change yet.'),
      events.length > 0 && h('div', { class: 'block source' }, events.map(e => change(page, e))),
      (cursor || next) && h('nav', { class: 'pager', 'aria-label': 'Pages' },
        h('button', { type: 'button', class: 'button', 'data-key': 'newest', disabled: !cursor, onclick: () => { page.trail = []; turn(page, '') } }, 'Newest'),
        h('button', { type: 'button', class: 'button', 'data-key': 'newer', disabled: !page.trail.length, onclick: () => turn(page, page.trail.pop()) }, 'Newer'),
        h('button', { type: 'button', class: 'button', 'data-key': 'older', disabled: !next, onclick: () => { page.trail.push(cursor); turn(page, next) } }, 'Older')),
    ]
  },
}
