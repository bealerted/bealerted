import { api, badge, count, duration, facts, fold, h, labelChips, matcherText, search, select, time } from './lib.js'

const states = { firing: 'firing', pending: 'pending', error: 'error-state', inactive: 'inactive' }
const severities = { page: 'urgent', ticket: 'not urgent' }
const days = seconds => count(seconds / 86400, 'day')

// The numbers are never rounded to a better one: 99.99% left is not 100%.
const floor = (n, digits) => (Math.floor(n * 10 ** digits + 1e-9) / 10 ** digits).toLocaleString('en-US', { maximumFractionDigits: digits })
const percent = share => share > 0 && share < 0.001 ? 'less than 0.1%' : floor(share * 100, 1) + '%'
// The share of the errors that an objective accepts, without the error of the subtraction.
const accepted = o => Number(((100 - o.objective) / 100).toPrecision(10))
const left = b => b.remaining > 0 ? `${percent(b.remaining)} left` : b.remaining === 0 ? 'nothing left' : 'missed'

const worst = o => Math.min(...o.budgets.map(b => b.remaining)) // Infinity if nothing is known.
const stateOf = o => {
  if (!o.budgets.length) return 'unknown'
  if (worst(o) <= 0) return 'missed'
  return o.alerts.some(a => a.state === 'firing') ? 'burning' : 'met'
}
const kinds = { missed: 'Missed', burning: 'Alert firing', met: 'Met', unknown: 'Not known' }
const colors = { missed: 'firing', burning: 'pending', met: 'inactive', unknown: 'muted' }

function meter(b) {
  const share = Math.max(0, Math.min(1, b.remaining))
  const inner = h('span', {})
  inner.style.width = share * 100 + '%'
  return h('span', { class: 'budget', role: 'img', 'aria-label': 'Error budget: ' + left(b) }, inner)
}

export default {
  title: 'Objectives',
  patience: 60000, // bealerted asks the data sources.
  load: (_, page, signal) => api('api/bealerted/v1/objectives', { signal }),
  toolbar: page => [
    select('State', [['', 'All'], ...Object.entries(kinds)], page.get('state'), v => page.set({ state: v })),
    search('Search', 'Filter by service, objective or label', page.get('search'), v => page.set({ search: v })),
  ],
  draw(page, { objectives, readAt }) {
    const words = page.get('search').toLowerCase().split(/\s+/).filter(Boolean)
    const matches = o => {
      const all = [o.service, o.name, o.description, ...Object.entries(o.labels ?? {}).map(label => label.join('='))].join('\n').toLowerCase()
      return (!page.get('state') || stateOf(o) === page.get('state')) && words.every(word => all.includes(word))
    }
    const kept = objectives.filter(matches).sort((a, b) => worst(a) === worst(b) ? 0 : worst(a) - worst(b))
    const unknown = objectives.filter(o => stateOf(o) === 'unknown').length
    return [
      h('p', { class: 'totals' }, h('span', {}, 'Objectives: ', h('b', {}, `${kept.length} / ${objectives.length}`)), h('span', {}, `Read at ${time(readAt)}`)),
      unknown > 0 && h('p', { class: 'notice' }, `The error budget of ${count(unknown, 'objective')} is not known.`),
      kept.length === 0 && h('p', { class: 'block empty' }, objectives.length ? 'No objective matches the filters.' : 'No rule file has objectives.'),
      kept.length > 0 && h('section', { class: 'block source' }, page.limit(kept, o => item(page, o))),
    ]
  },
}

function item(page, o) {
  const state = stateOf(o)
  const lowest = o.budgets.reduce((a, b) => b.remaining < a.remaining ? b : a, o.budgets[0])
  return fold(page, `objective ${o.id}`, {
    state: colors[state],
    name: [`${o.service}: ${o.name}`, h('small', {}, `${o.objective}% over ${days(o.period)}`), lowest && meter(lowest)],
    badges: [
      ...o.alerts.filter(a => a.state !== 'inactive').map(a => badge(`${severities[a.severity]}: ${a.state}`, states[a.state])),
      badge(lowest ? left(lowest) : 'not known', colors[state]),
    ],
    content: () => h('div', { class: 'details' },
      h('div', { class: 'actions' }, h('a', { class: 'button', href: '#/rules?' + new URLSearchParams({ search: o.id }) }, 'Rules'),
        page.status.history && o.alerts.length > 0 && h('a', { class: 'button', href: '#/history?' + new URLSearchParams({ filter: matcherText({ name: 'sloth_id', op: '=', value: o.id }) }) }, 'Past alerts')),
      o.unknown && h('p', { class: 'notice' }, `The error budget is not known: ${o.unknown}.`),
      facts([
        o.description && ['Description', o.description],
        ['Error budget', `${Number((accepted(o) * 100).toPrecision(10))}% of errors, or ${duration(o.period * accepted(o))} of complete outage in ${days(o.period)}`],
        ...(o.budgets.length === 1 ? budgetRows(o, o.budgets[0]) : []),
        ['Alerts', o.alerts.length ? o.alerts.map(a => h('div', { class: 'budget-alert' }, `${a.name}, ${severities[a.severity]} `, badge(a.state, states[a.state]))) : 'None'],
        o.labels && ['Labels', labelChips(o.labels)],
        ['File', o.file],
        ['Data source', o.datasource],
      ]),
      o.budgets.length > 1 && [...o.budgets].sort((a, b) => a.remaining - b.remaining).map(b => h('div', { class: 'budget-series' },
        labelChips(b.labels ?? {}), meter(b), facts(budgetRows(o, b))))),
  })
}

function budgetRows(o, b) {
  const outage = b.remaining * o.period * accepted(o)
  return [
    ['Left', b.remaining > 0 ? `${percent(b.remaining)}, or ${duration(outage)} of complete outage` : `Nothing: ${floor(1 - b.remaining, 2)} times the budget was used`],
    ['Used now', b.burnRate === null ? 'Not known: nothing happens now, or the last values are missing' : `${floor(b.burnRate, 2)} times the budget in ${days(o.period)}, at this pace`],
    ['Measured', [`${percent(b.measured)} of the ${days(o.period)}`, b.measured < 0.95 && h('small', {}, ' The rest has no value, such as before the objective existed or without traffic, and does not count.')]],
  ]
}
