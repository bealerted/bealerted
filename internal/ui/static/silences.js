import { api, badge, button, confirm, count, duration, facts, fold, fromAPI, h, labelChips, matcherChips, matcherText, parseFilter, search, select, time, toast } from './lib.js'
import { silenceForm as askSilence } from './silenceform.js'
import { describe, repetition } from './recurring.js'

const states = { active: 'firing', pending: 'pending', expired: 'muted' }
const remaining = s => {
  const seconds = value => (new Date(value) - Date.now()) / 1000
  return { active: () => 'ends in ' + duration(seconds(s.endsAt)), pending: () => 'starts in ' + duration(seconds(s.startsAt)), expired: () => 'ended ' + duration(seconds(s.endsAt)) + ' ago' }[s.status.state]()
}

export default {
  title: 'Silences',
  async load(status, page, signal) {
    const [silences, recurring] = await Promise.all([api('api/v2/silences', { signal }), repeats(status) ? api('api/bealerted/v1/recurring-silences', { signal }) : []])
    return { silences, recurring }
  },
  toolbar: page => [
    select('State', [['', 'Active and pending'], ['active', 'Active'], ['pending', 'Pending'], ['expired', 'Expired'], ['all', 'All']], page.get('state'), v => page.set({ state: v })),
    search('Search', 'Filter by matcher, author or comment', page.get('search'), v => page.set({ search: v })),
    page.canEdit && button('New silence', () => silenceForm(page, {}), 'filled', 'plus'),
    page.canEdit && repeats(page.status) && button('New recurring silence', () => recurringForm(page, {}), '', 'refresh'),
  ],
  // Links to #/silences/new are those of Alertmanager.
  start(page) {
    if (page.path[1] === 'new' && page.canEdit) silenceForm(page, { matchers: parseFilter(page.get('filter')).matchers, comment: page.get('comment') })
  },
  draw(page, { silences, recurring }) {
    const id = page.get('id') || (page.path[1] !== 'new' && page.path[1]) || ''
    const state = page.get('state'), words = page.get('search').toLowerCase().split(/\s+/).filter(Boolean)
    if (id && page.once('link')) page.opened.add('silence ' + id)
    const kept = silences.filter(s => {
      if (id) return s.id === id
      const all = [s.id, s.createdBy, s.comment, ...s.matchers.map(m => matcherText(fromAPI(m)))].join('\n').toLowerCase()
      return (state === 'all' || (state ? s.status.state === state : s.status.state !== 'expired')) && words.every(word => all.includes(word))
    })
    const origin = new Map(recurring.flatMap(r => r.silences.map(one => [one, r])))
    const coming = id || !['', 'all'].includes(state) ? [] : recurring.filter(r => {
      const all = [r.id, r.createdBy, r.comment, describe(r), ...r.matchers.map(m => matcherText(fromAPI(m)))].join('\n').toLowerCase()
      return words.every(word => all.includes(word))
    })
    return [
      id && h('p', { class: 'notice' }, 'Only one silence. ', h('a', { href: '#/silences' }, 'Show all the silences')),
      h('p', { class: 'totals' }, h('span', {}, 'Silences: ', h('b', {}, String(kept.length))), h('span', {}, 'Total: ', h('b', {}, String(silences.length)))),
      coming.length > 0 && h('section', { class: 'block card' }, h('h2', {}, count(coming.length, 'recurring silence')),
        h('div', { class: 'items' }, page.limit(coming, r => recurringItem(page, r, silences.some(s => s.status.state === 'active' && r.silences.includes(s.id))), 'recurring'))),
      kept.length === 0 && h('p', { class: 'block empty' }, id ? 'This silence does not exist, or it was forgotten.' : 'No silence.'),
      page.limit(kept, s => fold(page, 'silence ' + s.id, {
        block: true,
        name: [matcherChips(s.matchers.map(fromAPI)), h('small', {}, `${s.createdBy}: ${s.comment}`)],
        badges: [origin.has(s.id) && badge('recurring'), h('span', {}, remaining(s)), badge(s.status.state, states[s.status.state])],
        content: () => details(page, s, origin.get(s.id)),
      })),
    ]
  },
}

const repeats = status => !status.disabled.includes('recurring_silences')

function recurringItem(page, r, active) {
  const values = { id: r.id, matchers: r.matchers.map(fromAPI), comment: r.comment, createdBy: r.createdBy, schedule: r.schedule, timeZone: r.timeZone, duration: r.duration }
  const started = r.next && new Date(r.next.startsAt) <= Date.now()
  return fold(page, 'recurring ' + r.id, {
    state: active ? 'firing' : 'pending',
    name: [matcherChips(values.matchers), h('small', {}, describe(r)), h('small', {}, `${r.createdBy}: ${r.comment}`)],
    badges: [r.next && h('span', {}, active ? 'now, until ' + time(r.next.endsAt) : started ? 'ended, for this period' : 'next: ' + time(r.next.startsAt))],
    content: () => h('div', { class: 'details' },
      page.canEdit && h('div', { class: 'actions' }, button('Edit', () => recurringForm(page, values)),
        button('Stop', () => confirm('Stop the recurring silence', 'It will not come back, and its current silence ends now.', 'Stop', async () => {
          try {
            await api('api/bealerted/v1/recurring-silences/' + encodeURIComponent(r.id), { method: 'DELETE' })
            toast('The silence does not come back anymore.')
          } catch (e) { toast(e.message) }
          page.refresh()
        }), 'danger')),
      facts([
        ['Repeated', describe(r)],
        r.next && [started ? 'Current period' : 'Next period', `${time(r.next.startsAt)} to ${time(r.next.endsAt)}`],
        ['Time zone', r.timeZone], ['Schedule', r.schedule], ['Created by', r.createdBy], ['Comment', r.comment], ['Updated', time(r.updatedAt)], ['Identifier', r.id],
      ]),
      h('p', { class: 'note' }, 'Each period is an ordinary silence, created up to 7 days before. End this one to skip only this period.')),
  })
}

// The server gives this name to what someone who logged in on the page creates.
const authorOf = page => page.status.session.accounts ? page.status.session.user : ''

const recurringForm = (page, values) => askSilence(values, {
  author: authorOf(page),
  preview: matchers => affected(matchers),
  when: repetition(values),
  texts: { create: 'New recurring silence', edit: 'Edit the recurring silence', created: 'The recurring silence is created.', changed: 'The recurring silence is changed.' },
  async save(silence) {
    await api('api/bealerted/v1/recurring-silences', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: values.id, ...silence }) })
    page.refresh()
  },
})

function details(page, s, origin) {
  const values = { matchers: s.matchers.map(fromAPI), comment: s.comment, createdBy: s.createdBy, annotations: s.annotations }
  return h('div', { class: 'details' },
    page.canEdit && h('div', { class: 'actions' }, s.status.state === 'expired'
      ? button('Create again', () => silenceForm(page, values), '', 'plus')
      : [button('Edit', () => silenceForm(page, { ...values, id: s.id, startsAt: s.startsAt, endsAt: s.endsAt })),
          button('End now', () => confirm('End the silence', 'The alerts that it mutes will be notified again.', 'End now', async () => {
            try {
              await api('api/v2/silence/' + encodeURIComponent(s.id), { method: 'DELETE' })
              toast('The silence is ended.')
            } catch (e) { toast(e.message) }
            page.refresh()
          }), 'danger')]),
    facts([['Starts', time(s.startsAt)], ['Ends', time(s.endsAt)], origin && ['Repeated', describe(origin)], ['Created by', s.createdBy], ['Comment', s.comment], ['Updated', time(s.updatedAt)], ['Identifier', s.id]]),
    s.status.state !== 'expired' && affected(values.matchers, kept(page, s)))
}

// kept returns the same box each time that the page is drawn, so that it does not blink.
const boxes = new WeakMap()
function kept(page, s) {
  if (!boxes.has(page)) boxes.set(page, new Map())
  const all = boxes.get(page), key = `${s.id} ${s.updatedAt}`
  if (!all.has(key)) all.set(key, h('div', { 'aria-live': 'polite' }))
  return all.get(key)
}

// affected shows the current alerts that match, as the server understands the matchers.
function affected(matchers, box = h('div', { 'aria-live': 'polite' })) {
  api('api/v2/alerts?' + new URLSearchParams(matchers.map(m => ['filter', matcherText(m)]))).then(alerts => {
    const text = JSON.stringify(alerts.map(a => a.labels))
    if (box.shown === text) return // Nothing to announce again.
    box.shown = text
    box.replaceChildren(h('h3', {}, `${count(alerts.length, 'current alert')} ${alerts.length === 1 ? 'matches' : 'match'}`),
      ...alerts.slice(0, 20).map(a => h('div', { class: 'item firing' }, h('div', { class: 'details' }, labelChips(a.labels)))),
      alerts.length > 20 ? h('p', {}, `And ${alerts.length - 20} more.`) : '')
  }, e => {
    box.shown = undefined
    box.replaceChildren(h('p', { class: 'failure' }, e.message))
  })
  return box
}

// silenceForm creates or changes a silence of this bealerted.
export const silenceForm = (page, values) => askSilence(values, {
  author: authorOf(page),
  preview: matchers => affected(matchers),
  async save(silence) {
    await api('api/v2/silences', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: values.id, ...silence }) })
    page.refresh()
  },
})
