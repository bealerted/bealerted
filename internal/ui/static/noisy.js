import { api, count, duration, facts, fold, h, labelChips, matcherText, select, settings, since, time } from './lib.js'

const number = n => n.toLocaleString('en-US')
const query = values => '?' + new URLSearchParams(values)
const periods = [[1, 'Last 24 hours'], [7, 'Last 7 days'], [30, 'Last 30 days'], [90, 'Last 90 days'], [365, 'Last year']]

// The same periods in the page History.
const linked = { 1: '24h', 7: '7d', 30: '30d' }

// The days of the period cannot be older than what the history keeps.
function periodsOf(status) {
  const kept = Math.ceil(status.history.retention / 86400)
  return periods.filter((_, i) => i === 0 || periods[i - 1][0] < kept)
}
function daysOf(page) {
  const days = Number(page.get('days') || 30), choices = periodsOf(page.status).map(([value]) => value)
  return choices.includes(days) ? days : choices.findLast(value => value <= 30)
}

const lists = {
  frequent: {
    title: 'Fire the most', note: 'At least 5 starts.', empty: 'No alert starts often.',
    badge: a => count(a.count, 'alert'),
  },
  short: {
    title: 'End at once', note: 'At least half of their alerts last 5 minutes or less.', empty: 'No alert ends at once.',
    badge: a => `${number(a.short)} of ${number(a.count)} end at once`,
  },
  old: {
    title: 'Active for a long time', note: 'Firing for 7 days or more, whatever the period.', empty: 'No alert has been firing for 7 days.',
    badge: a => `for ${since(a.since)}`,
  },
}

export default {
  title: 'Noisy alerts',
  remote: true,
  load: (_, page, signal) => api('api/bealerted/v1/noisy-alerts' + query({ days: daysOf(page) }), { signal }),
  toolbar: page => [
    select('Period', periodsOf(page.status).map(([value, text]) => [String(value), text]), String(daysOf(page)), v => page.set({ days: v })),
  ],
  draw: (page, s) => [
    h('p', { class: 'totals' },
      h('span', {}, 'Alerts of the period: ', h('b', {}, number(s.total))),
      !s.partial && s.oldest && new Date(s.oldest) > new Date(s.from) && h('span', {}, 'Recorded since ' + time(s.oldest))),
    s.partial && h('p', { class: 'notice' }, `There are many alerts: only those since ${time(s.from)} are counted.`),
    Object.entries(lists).map(([key, list]) => h('section', { class: 'block source' },
      h('div', { class: 'list-head' }, h('h2', {}, list.title), h('small', {}, list.note)),
      s[key].length === 0 ? h('p', { class: 'empty' }, list.empty) : s[key].map(a => item(page, key, a)))),
  ],
}

function item(page, key, a) {
  const old = key === 'old'
  return fold(page, `${key} ${a.name}`, {
    state: old ? 'firing' : 'pending',
    name: [a.name || '(no name)', h('small', {}, a.suggestions[0].text)],
    badges: [h('span', {}, lists[key].badge(a))],
    content: () => h('div', { class: 'details' },
      h('div', { class: 'actions' },
        h('a', { class: 'button', href: '#/history' + query({ filter: matcherText({ name: 'alertname', op: '=', value: a.name }), ...(old ? { state: 'firing' } : linked[daysOf(page)] && { period: linked[daysOf(page)] }) }) }, 'History'),
        a.rule && h('a', { class: 'button', href: '#/rules' + query({ rule: a.name }) }, 'Rule')),
      facts([
        ...a.suggestions.slice(1).map(one => ['Also', one.text]),
        old && ['Oldest', `since ${time(a.since)}`],
        old && ['Its labels', labelChips(a.labels)],
        !old && ['Alerts', `${number(a.count)}, ${number(a.short)} of them lasted 5 minutes or less`],
        !old && page.status.notifications && ['Notified', `${number(a.notified)} of them`],
        !old && a.count > 0 && ['Usual duration', duration(a.median)],
        !old && a.series > 1 && ['Different alerts', number(a.series)],
        !old && a.worst && [`The most: ${number(a.worst.count)}`, labelChips(a.worst.labels)],
      ])),
  })
}
