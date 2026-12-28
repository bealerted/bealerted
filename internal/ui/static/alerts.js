import { graphBlock, graphButton } from './graph.js'
import { annotated, badge, button, duration, facts, fold, h, labelChips, labelFilter, link, matcherText, runbook, search, select, since, time, api } from './lib.js'
import { routeLink } from './routes.js'
import { relatedView } from './related.js'
import { silenceForm } from './silences.js'

const states = { firing: 'firing', pending: 'pending', silenced: 'muted', inhibited: 'muted', muted: 'muted' }

function stateOf(status) {
  if (status.silencedBy.length) return 'silenced'
  if (status.inhibitedBy.length) return 'inhibited'
  return status.mutedBy.length ? 'muted' : 'firing'
}

// The alerts that start too often, as they were with the last groups.
let unstable = { alerts: [], byLabels: new Map() }

const labelsKey = labels => JSON.stringify(Object.entries(labels).sort(([a], [b]) => (a < b ? -1 : 1)))
const unstableOf = a => unstable.byLabels.get(labelsKey(a.labels))

const why = a => `It started ${a.starts} times in ${duration(unstable.within)}. Its starts and ends are not notified until nothing changes for ${duration(unstable.calm)}, so not before ${time(a.calmAt)}.`

// Those that do not fire now are in no group, but their receivers still see them as firing.
function unstableBlock(page, matches) {
  const list = unstable.alerts.filter(a => !a.firing && matches(a.labels))
  return list.length > 0 && !page.get('receiver') && !page.get('state') && fold(page, 'unstable', {
    block: true, name: ['Unstable alerts that do not fire now'], badges: [badge(`unstable: ${list.length}`, 'pending')],
    content: () => h('div', { class: 'items' }, page.limit(list, a => fold(page, 'unstable ' + labelsKey(a.labels), {
      state: 'pending', name: [a.labels.alertname ?? '(no name)'], badges: [h('span', {}, since(a.changedAt)), badge('unstable', 'pending')],
      content: () => h('div', { class: 'details' }, facts([['Unstable', why(a)], ['Unstable since', time(a.since)], ['Ended', time(a.changedAt)], ['Labels', labelChips(a.labels)]])),
    }), 'unstable')),
  })
}

// The groups come from the routes, or from the rules if bealerted does not notify.
async function load(status, page) {
  const [groups, related] = await Promise.all([loadGroups(status), isRelated(page) && api('api/bealerted/v1/related-alerts')])
  return { groups, related }
}

const canRelate = status => !status.disabled.includes('related_alerts')
const isRelated = page => canRelate(page.status) && page.get('group') === 'related'

async function loadGroups(status) {
  if (status.notifications) {
    const known = status.disabled.includes('unstable_alerts') ? { alerts: [] } : await api('api/bealerted/v1/unstable-alerts')
    unstable = { ...known, byLabels: new Map(known.alerts.map(a => [labelsKey(a.labels), a])) }
    return (await api('api/v2/alerts/groups')).map(g => ({
      key: JSON.stringify([g.receiver.name, g.labels]), labels: g.labels, receiver: g.receiver.name,
      alerts: g.alerts.map(a => ({ ...a, state: stateOf(a.status), since: a.startsAt })),
    }))
  }
  const groups = new Map()
  for (const a of (await api('api/v1/alerts')).data.alerts) {
    const name = a.labels.alertgroup ?? ''
    if (!groups.has(name)) groups.set(name, { key: name, labels: { alertgroup: name }, alerts: [] })
    groups.get(name).alerts.push({ ...a, since: a.activeAt })
  }
  return [...groups.values()]
}

export default {
  title: 'Alerts',
  load,
  toolbar(page) {
    const { notifications, receivers } = page.status
    const choices = notifications ? ['firing', 'silenced', 'inhibited', 'muted'] : ['firing', 'pending']
    return [
      canRelate(page.status) && select('Group by', [['', notifications ? 'Route' : 'Group of rules'], ['related', 'What they have in common']], isRelated(page) ? 'related' : '', v => { page.set({ group: v }); page.refresh() }),
      notifications && select('Receiver', [['', 'All'], ...receivers.map(r => [r.name, r.name])], page.get('receiver'), v => page.set({ receiver: v })),
      select('State', [['', 'All'], ...choices.map(s => [s, s[0].toUpperCase() + s.slice(1)])], page.get('state'), v => page.set({ state: v })),
      search('Filter', 'team="db", severity=~"page|high" or any text', page.get('filter'), v => page.set({ filter: v })),
      notifications && page.canEdit && button('New silence', () => silenceForm(page, {}), 'filled', 'mute'),
    ]
  },
  draw(page, { groups, related }) {
    const matches = labelFilter(page.get('filter'))
    const [receiver, state] = [page.get('receiver'), page.get('state')]
    const addFilter = (name, value) => {
      const text = matcherText({ name, op: '=', value }), filter = page.get('filter').trim()
      if (!filter.includes(text)) page.set({ filter: filter ? `${filter}, ${text}` : text }, true)
    }
    const kept = groups.filter(g => !receiver || g.receiver === receiver).map(g => ({
      ...g, alerts: g.alerts.filter(a => (!state || a.state === state) && matches(a.labels, ...Object.values(a.annotations))),
    })).filter(g => g.alerts.length)
    const total = list => new Set(list.flatMap(g => g.alerts.map(a => JSON.stringify(a.labels)))).size
    return [
      h('p', { class: 'totals' }, h('span', {}, 'Alerts/groups: ', h('b', {}, `${total(kept)} / ${kept.length}`)),
        h('span', {}, 'Total: ', h('b', {}, `${total(groups)} / ${groups.length}`))),
      kept.length === 0 && h('p', { class: 'block empty' }, groups.length ? 'No alert matches the filters.' : unstable.alerts.length ? 'No alert fires now.' : 'No alert. All is well.'),
      unstableBlock(page, matches),
      isRelated(page) && related ? relatedView(page, related, kept, labelsKey, (a, why) => alertItem(page, { key: 'related', labels: {} }, a, addFilter, why)) : page.limit(kept, g => fold(page, 'group ' + g.key, {
        block: true,
        name: [Object.keys(g.labels).length ? Object.entries(g.labels).map(([k, v]) => `${k}: ${v}`).join(', ') : 'All the alerts of the route', g.receiver && h('small', {}, g.receiver)],
        badges: Object.keys(states).map(s => [s, g.alerts.filter(a => a.state === s).length]).filter(([, n]) => n).map(([s, n]) => badge(`${s}: ${n}`, states[s])),
        content: () => h('div', { class: 'items' }, page.limit(g.alerts, a => alertItem(page, g, a, addFilter), g.key)),
      })),
    ]
  },
}

function alertItem(page, group, a, addFilter, reason) {
  const others = Object.entries(a.labels).filter(([name]) => name !== 'alertname' && !(name in group.labels))
  return fold(page, `alert ${group.key} ${JSON.stringify(a.labels)}`, {
    state: states[a.state],
    name: [a.labels.alertname ?? '(no name)', h('small', {}, a.annotations.summary ?? others.map(([k, v]) => `${k}: ${v}`).join(', '))],
    badges: [h('span', {}, since(a.since)), unstableOf(a) && badge('unstable', 'pending'), badge(a.state, states[a.state])],
    content: () => h('div', { class: 'details' },
      h('div', { class: 'actions' }, runbook(a.annotations), graphButton(page, a), page.status.notifications && [page.canEdit && button('Silence', () => silenceForm(page, {
        matchers: Object.entries(a.labels).map(([name, value]) => ({ name, op: '=', value })),
      }), '', 'mute'), !page.status.disabled.includes('route_simulator') && h('a', { class: 'button', href: routeLink(a.labels) }, 'Who is notified')]),
      graphBlock(page, a),
      facts([
        ['Active since', time(a.since)],
        reason && ['Related by', reason],
        unstableOf(a) && ['Unstable', why(unstableOf(a))],
        a.value !== undefined && ['Value', String(Number(a.value))],
        ['Labels', labelChips(a.labels, addFilter)],
        ...Object.entries(a.annotations).map(([name, value]) => [name, annotated(value)]),
        a.status?.silencedBy.length && ['Silenced by', a.status.silencedBy.map(id => h('div', {}, h('a', { href: '#/silences?id=' + encodeURIComponent(id) }, id)))],
        a.status?.inhibitedBy.length && ['Inhibited by', h('span', {}, 'Another alert that fires')],
        a.status?.mutedBy.length && ['Muted by the time interval', a.status.mutedBy.join(', ')],
        a.receivers && ['Receivers', a.receivers.map(r => r.name).join(', ')],
        a.labels.alertgroup && page.status.rules && ['Rule', h('a', { href: '#/rules?' + new URLSearchParams({ group: a.labels.alertgroup, rule: a.labels.alertname }) }, a.labels.alertname)],
        a.generatorURL && ['Source', link(a.generatorURL)],
      ])),
  })
}
