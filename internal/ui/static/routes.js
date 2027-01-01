import { api, badge, count, duration, facts, field, fromField, h, labelChips, matcherText, parseFilter, search, time } from './lib.js'

// routeLink is the address of this page for the labels of an alert.
export const routeLink = labels => '#/routes?' + new URLSearchParams({ labels: Object.entries(labels).map(([name, value]) => matcherText({ name, op: '=', value })).join(', ') })

// A word alone is the name of the alert.
function readLabels(text) {
  const { matchers, plain } = parseFilter(text)
  if (plain.length > 1) throw new Error('Write the labels like HighLatency, team="db"')
  return [...plain.map(value => ({ name: 'alertname', op: '=', value })), ...matchers]
}

export default {
  title: 'Routes',
  remote: true, // The server follows the routes.
  load(_, page, signal) {
    const text = page.get('labels').trim()
    if (!text) return {}
    const query = new URLSearchParams(readLabels(text).map(m => ['label', matcherText(m)]))
    if (page.get('at')) {
      const at = fromField(page.get('at'))
      if (isNaN(at)) throw new Error('Invalid time')
      query.set('at', at.toISOString())
    }
    return api('api/bealerted/v1/route?' + query, { signal })
  },
  toolbar: page => [
    search('Labels of the alert', 'HighLatency, team="db", severity="page"', page.get('labels'), v => page.set({ labels: v })),
    field('At', h('input', { type: 'datetime-local', value: page.get('at'), onchange: e => page.set({ at: e.target.value }) })),
  ],
  draw(page, r) {
    if (!r.routes) return [h('p', { class: 'block empty' }, 'Write the labels of an alert, real or not, to know who would be notified. Nothing is sent.')]
    const muted = r.silencedBy.length || r.inhibitedBy.length
    return [
      page.status.logNotifications && h('p', { class: 'notice' }, 'This bealerted only logs its notifications: nobody receives them.'),
      h('p', { class: 'totals' }, h('span', {}, 'Notified: ', h('b', {}, r.notified.join(', ') || 'nobody')), h('span', {}, 'At: ', h('b', {}, time(r.at)))),
      muted && h('div', { class: 'block source muted' }, h('div', { class: 'details' }, facts([
        ...r.silencedBy.map(s => ['Silenced by', h('a', { href: '#/silences?id=' + encodeURIComponent(s.id) }, `${s.createdBy}: ${s.comment}`), `, until ${time(s.endsAt)}`]),
        ...r.inhibitedBy.map(labels => ['Inhibited by', labelChips(labels)]),
      ]))),
      r.routes.map(one => {
        const [text, state] = !one.channels.length ? ['no channel', 'muted'] : one.mutedBy.length ? ['muted', 'muted'] : muted ? ['silent', 'muted'] : ['notified', 'inactive']
        return h('div', { class: 'block source ' + state }, h('div', { class: 'details' },
          h('h2', {}, one.receiver, ' ', badge(text, state)),
          facts([
            ['Channels', one.channels.join(', ') || 'none: nobody is notified'],
            one.fallbacks && ['If a channel fails', one.fallbacks.join(', then ')],
            ['Route', h('span', { class: 'chips' }, ['first route', ...one.path].map(m => h('span', { class: 'chip' }, m)))],
            one.mutedBy.length && ['Muted by the time interval', one.mutedBy.join(', ')],
            ['Group', Object.keys(one.groupLabels).length ? labelChips(one.groupLabels) : 'all the alerts of the route'],
            ['Times', `after ${duration(one.groupWait)}, then at most every ${duration(one.groupInterval)}, repeated every ${duration(one.repeatInterval)}`],
          ])))
      }),
      h('p', { class: 'note' }, `${count(r.routes.length, 'route')} for these labels. The inhibition uses the alerts that fire now.`),
    ]
  },
}
