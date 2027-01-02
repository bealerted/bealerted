import { canTry, tryLink } from './trial.js'
import { annotated, api, badge, count, duration, exactDuration, facts, fold, h, labelChips, runbook, search, select, time } from './lib.js'

const states = { firing: 'firing', pending: 'pending', error: 'error-state', inactive: 'inactive', ok: 'ok', waiting: 'muted', 'missing data': 'pending' }

function stateOf(rule) {
  if (rule.health === 'err') return 'error'
  if (rule.health === 'unknown') return 'waiting'
  return rule.type === 'alerting' ? rule.state : 'ok'
}
// A rule that fails keeps its alerts: both are worth showing.
const statesOf = rule => {
  const all = rule.type === 'alerting' && stateOf(rule) === 'error' && rule.state !== 'inactive' ? ['error', rule.state] : [stateOf(rule)]
  return rule.missingData ? ['missing data', ...all] : all
}

export default {
  title: 'Rules',
  load: async (_, page, signal) => (await api('api/v1/rules', { signal })).data.groups,
  toolbar: page => [
    select('Rule type', [['', 'All'], ['alerting', 'Alerting'], ['recording', 'Recording']], page.get('type'), v => page.set({ type: v })),
    select('State', [['', 'All'], ...Object.keys(states).map(s => [s, s[0].toUpperCase() + s.slice(1)])], page.get('state'), v => page.set({ state: v })),
    search('Search', 'Filter by group, rule or expression', page.get('search'), v => page.set({ search: v })),
    canTry(page.status) && h('a', { class: 'button', href: '#/try' }, 'Try a rule'),
  ],
  draw(page, groups) {
    const [type, state, text, group, rule, source] = ['type', 'state', 'search', 'group', 'rule', 'datasource'].map(name => page.get(name))
    const words = text.toLowerCase().split(/\s+/).filter(Boolean)
    const matches = (g, r) => {
      const all = `${g.name}\n${g.file}\n${r.name}\n${r.query}`.toLowerCase()
      return (!type || r.type === type) && (!state || statesOf(r).includes(state)) && words.every(word => all.includes(word)) &&
        (!group || g.name === group) && (!source || g.datasource === source) && (!rule || r.name === rule)
    }
    const kept = groups.map(g => ({ ...g, rules: g.rules.map((r, index) => ({ ...r, index })).filter(r => matches(g, r)) })).filter(g => g.rules.length)
    const total = list => `${list.reduce((n, g) => n + g.rules.length, 0)} / ${list.length}`
    if (rule && page.once('link')) {
      for (const g of kept) {
        page.opened.add(`group ${g.file} ${g.name}`)
        for (const r of g.rules) page.opened.add(`rule ${g.file} ${g.name} ${r.index}`)
      }
    }
    return [
      ...kubernetesProblems(page.status),
      (group || rule || source) && h('p', { class: 'notice' }, `Only ${[group && `the group ${group}`, rule && `the rule ${rule}`, source && `the data source ${source}`].filter(Boolean).join(', ')}. `, h('a', { href: '#/rules' }, 'Show all the rules')),
      h('p', { class: 'totals' }, h('span', {}, 'Rules/groups: ', h('b', {}, total(kept))), h('span', {}, 'Total: ', h('b', {}, total(groups)))),
      kept.length === 0 && h('p', { class: 'block empty' }, page.status.rules ? 'No rule matches the filters.' : 'This bealerted does not evaluate rules, it only receives alerts.'),
      page.limit(kept, g => fold(page, `group ${g.file} ${g.name}`, {
        block: true,
        name: [g.name, h('small', {}, g.file)],
        badges: Object.keys(states).map(s => [s, g.rules.filter(r => statesOf(r).includes(s)).length]).filter(([, n]) => n).map(([s, n]) => badge(`${s}: ${n}`, states[s])),
        content: () => h('div', { class: 'items' },
          facts([['Interval', duration(g.interval)], g.datasource && ['Data source', h('a', { href: '#/sources?' + new URLSearchParams({ name: g.datasource }) }, g.datasource)], ['Last evaluation', `${time(g.lastEvaluation)}, in ${g.evaluationTime.toFixed(3)}s`]]),
          page.limit(g.rules, r => ruleItem(page, g, r), g.file + g.name)),
      })),
    ]
  },
}

// The rules of an invalid object are nowhere else.
function kubernetesProblems(status) {
  return (status.kubernetesRules ?? []).flatMap(k => [
    k.lastError && h('p', { class: 'notice' }, `The rules of Kubernetes (${k.name}) cannot be read, those already known are still evaluated: ${k.lastError}`),
    ...k.invalid.map(o => h('div', { class: 'notice' }, h('b', {}, o.file), o.kept ? ' is invalid. Its last valid rules are still evaluated.' : ' is invalid. Its rules are not evaluated.', h('pre', {}, o.error))),
  ]).filter(Boolean)
}

function ruleItem(page, g, r) {
  const list = statesOf(r)
  return fold(page, `rule ${g.file} ${g.name} ${r.index}`, {
    state: states[r.missingData && ['inactive', 'ok'].includes(list.at(-1)) ? 'missing data' : list.at(-1)],
    name: r.name,
    badges: [r.alerts?.length ? h('span', {}, count(r.alerts.length, 'alert')) : null, ...list.map(s => badge(s, states[s]))],
    content: () => h('div', { class: 'details' },
      h('div', { class: 'actions' }, canTry(page.status) && r.type === 'alerting' && h('a', { class: 'button', href: tryLink(g, r) }, 'Try with changes'), runbook(r.annotations)),
      facts([
        ['Query', h('pre', {}, r.query)],
        r.missingData && ['Missing data', r.missingData.map(s => h('pre', {}, s)), h('small', {}, 'The rule had this data and no longer finds it, so it does nothing: the metric may have another name, or its exporter is stopped.')],
        r.lastError && ['Last error', h('span', { class: 'failure' }, r.lastError)],
        ['Last evaluation', `${time(r.lastEvaluation)}, in ${r.evaluationTime.toFixed(3)}s`],
        r.duration ? ['For', exactDuration(r.duration)] : null,
        r.keepFiringFor ? ['Keep firing for', exactDuration(r.keepFiringFor)] : null,
        Object.keys(r.labels ?? {}).length ? ['Labels', labelChips(r.labels)] : null,
      ]),
      Object.keys(r.annotations ?? {}).length ? [h('h3', {}, 'Annotations'), facts(Object.entries(r.annotations).map(([name, value]) => [name, annotated(value)]))] : null,
      r.alerts?.length ? [h('h3', {}, 'Alerts'), h('div', { class: 'scroll' }, h('table', {},
        h('thead', {}, h('tr', {}, ['Active since', 'State', 'Value', 'Labels'].map(t => h('th', { scope: 'col' }, t)))),
        h('tbody', {}, r.alerts.slice(0, 200).map(a => h('tr', {}, h('td', {}, time(a.activeAt)), h('td', {}, badge(a.state, states[a.state])),
          h('td', {}, String(Number(a.value))), h('td', {}, labelChips(a.labels))))))),
      r.alerts.length > 200 && h('p', {}, `And ${r.alerts.length - 200} more.`)] : null),
  })
}
