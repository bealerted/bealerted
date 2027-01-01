import { api, badge, count, facts, fold, h, search, select, since, time } from './lib.js'

const states = { up: 'inactive', down: 'firing', unknown: 'muted' }
const products = { prometheus: 'Prometheus', victoriametrics: 'VictoriaMetrics', victorialogs: 'VictoriaLogs', loki: 'Loki' }
// The name is already on the page.
const short = error => error.replace(/^data source "[^"]*": /, '')
const address = s => s.address || 'no server found'
const milliseconds = seconds => seconds < 0.001 ? 'less than 1 ms' : seconds < 1 ? `${Math.round(seconds * 1000)} ms` : `${seconds.toFixed(1)} s`

export default {
  title: 'Data sources',
  load: (_, page, signal) => api('api/ui/v1/datasources', { signal }),
  toolbar: page => [
    select('State', [['', 'All'], ['up', 'Up'], ['down', 'Down'], ['unknown', 'Unknown']], page.get('state'), v => page.set({ state: v })),
    select('Type', [['', 'All'], ...Object.entries(products)], page.get('type'), v => page.set({ type: v })),
    search('Search', 'Filter by name, address or error', page.get('search'), v => page.set({ search: v })),
  ],
  draw(page, sources) {
    const [state, type, name] = ['state', 'type', 'name'].map(key => page.get(key))
    const words = page.get('search').toLowerCase().split(/\s+/).filter(Boolean)
    if (name && page.once('link')) page.opened.add('source ' + name)
    const kept = sources.filter(s => {
      const all = [s.name, address(s), s.lastError, s.lastFailure].join('\n').toLowerCase()
      return (!state || s.state === state) && (!type || s.type === type) && (!name || s.name === name) && words.every(word => all.includes(word))
    })
    const checked = !page.status.disabled.includes('datasource_checks')
    const up = list => `${list.filter(s => s.state === 'up').length} / ${list.length}`
    return [
      name && h('p', { class: 'notice' }, `Only the data source ${name}. `, h('a', { href: '#/sources' }, 'Show all the data sources')),
      !checked && h('p', { class: 'notice' }, 'The configuration disables the checks of the data sources. The failures of the queries of the rules are still counted.'),
      checked && h('p', { class: 'totals' }, h('span', {}, 'Up: ', h('b', {}, up(kept))), h('span', {}, 'Total up: ', h('b', {}, up(sources)))),
      kept.length === 0 && h('p', { class: 'block empty' }, 'No data source matches the filters.'),
      page.limit(kept, s => h('div', { class: 'block source ' + states[s.state] }, fold(page, 'source ' + s.name, {
        state: states[s.state],
        name: [s.name, h('small', {}, `${products[s.type]}, ${address(s)}`), s.lastError && h('small', { class: 'failure' }, short(s.lastError))],
        badges: [
          s.failures > 0 && h('span', {}, count(s.failures, 'failed query', 'failed queries')),
          s.lastCheck && h('span', {}, `checked ${since(s.lastCheck)} ago in ${milliseconds(s.checkDuration)}`),
          checked && badge(s.state, states[s.state]),
        ],
        content: () => details(s, checked),
      }))),
    ]
  },
}

function details(s, checked) {
  return h('div', { class: 'details' },
    facts([
      ['Address', address(s)],
      s.discovery && ['Discovery', count(s.discovery.servers, 'server'), s.discovery.error && h('div', { class: 'failure' }, s.discovery.error)],
      ['Query language', s.language],
      checked && ['Last check', s.lastCheck ? `${time(s.lastCheck)}, in ${milliseconds(s.checkDuration)}` : 'not yet'],
      s.since && [s.state === 'up' ? 'Up since' : 'Down since', `${time(s.since)}, ${since(s.since)}`],
      s.lastError && ['Error', h('span', { class: 'failure' }, short(s.lastError))],
      ['Used by', s.rules ? h('a', { href: '#/rules?' + new URLSearchParams({ datasource: s.name }) }, `${count(s.rules, 'rule')} in ${count(s.groups, 'group')}`) : 'no rule'],
    ]),
    h('h3', {}, 'Queries of the rules'),
    facts([
      ['Sent', s.queries.toLocaleString('en')],
      ['Failed', s.failures.toLocaleString('en')],
      s.partial > 0 && ['Partial results', s.partial.toLocaleString('en')],
      s.lastFailureAt && ['Last failure', time(s.lastFailureAt), h('div', { class: 'failure' }, short(s.lastFailure))],
    ]))
}
