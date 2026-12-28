// The alerts that fire together, under what they have in common. It is only another way to read them: all
// of them are there, and nothing changes for the notifications.
import { badge, count, fold, h } from './lib.js'

const kinds = { server: 'same server', label: 'same label', inhibition: 'inhibition rule', past: 'seen before' }

// relatedView draws the groups of the server with the alerts that the filters keep. item draws an alert.
export function relatedView(page, related, kept, keyOf, item) {
  const known = new Map() // An alert may be in several groups of the routes.
  for (const a of kept.flatMap(g => g.alerts)) {
    // One receiver is enough to say that it fires.
    if (!known.has(keyOf(a.labels)) || a.state === 'firing') known.set(keyOf(a.labels), a)
  }
  const take = labels => {
    const a = known.get(keyOf(labels))
    known.delete(keyOf(labels))
    return a
  }
  const groups = related.groups.map(g => {
    const first = g.first === null ? undefined : keyOf(g.alerts[g.first].labels)
    const alerts = g.alerts.map(one => ({ why: one.why, isFirst: keyOf(one.labels) === first, a: take(one.labels) })).filter(one => one.a)
    return { ...g, total: g.alerts.length, alerts: alerts.sort((a, b) => b.isFirst - a.isFirst) }
  }).filter(g => g.alerts.length)
  // What is left also has the alerts that came since the answer, and those that wait.
  const alone = [...known.values()]
  return [
    !related.history && h('p', { class: 'notice' }, 'The history is disabled: only a common server and the inhibition rules can relate the alerts.'),
    kept.length > 0 && groups.length === 0 && h('p', { class: 'notice' }, 'Nothing relates these alerts to each other.'),
    page.limit(groups, g => fold(page, `related ${g.kind} ${g.title}`, {
      block: true,
      name: [g.title, h('small', {}, g.reason)],
      badges: [badge(kinds[g.kind]), badge(g.alerts.length < g.total ? `${g.alerts.length} of ${count(g.total, 'alert')}` : count(g.total, 'alert'), 'firing')],
      content: () => h('div', { class: 'items' }, page.limit(g.alerts, one => [
        one.isFirst && h('p', { class: 'look-first' }, h('b', {}, 'Look at this one first. '), g.firstReason),
        item(one.a, one.why),
      ], 'related ' + g.title)),
    }), 'related'),
    alone.length > 0 && groups.length > 0 && fold(page, 'related alone', {
      block: true, name: ['Other alerts', h('small', {}, 'Nothing relates them to another one.')], badges: [badge(count(alone.length, 'alert'))],
      content: () => h('div', { class: 'items' }, page.limit(alone, a => item(a), 'alone')),
    }),
    alone.length > 0 && groups.length === 0 && h('div', { class: 'block items' }, page.limit(alone, a => item(a), 'alone')),
  ]
}
