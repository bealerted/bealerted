// What started and ended during the last hours on all the servers, from their history.
import { annotated, api, badge, button, count, duration, facts, fold, h, isUTC, labelChips, labelFilter, link, runbook, search, select, since, time } from './lib.js'
import { levelBoard, levelOf } from './levels.js'
import { app, levelNames } from './state.js'

const periods = { '': 'Last 24 hours', 72: 'Last 3 days', 168: 'Last 7 days' }
const kinds = { '': 'Started and ended', started: 'Started', ended: 'Ended' }
// How often the history is read again, in ms, and how many lines are shown before a button.
// A network that loses everything must not keep the page waiting: longest is the longest wait, in ms.
const interval = 60000, longest = 120000, many = 100

const hours = () => periods[app.get('hours')] ? app.get('hours') : ''
// past is the last answer, for some hours. failure is there while a newer one cannot be read.
let past, failure, asked, timer, asking

// open reads the history now, then again while the view is there.
function open() {
  load()
  timer ??= setInterval(() => asking || load(), interval) // A slow answer must still count.
}

function close() {
  clearInterval(timer)
  asking?.abort()
  timer = asked = asking = undefined
}

async function load() {
  asking?.abort()
  const wanted = hours(), request = asked = {}, mine = asking = new AbortController(), end = setTimeout(() => mine.abort(), longest)
  if (past && past.hours !== wanted) {
    past = failure = undefined
    app.page.draw() // The old answer is not about these hours.
  }
  try {
    const answer = await api('api/ba-dashboard/v1/history' + (wanted && '?hours=' + wanted), { cache: 'no-store', signal: mine.signal })
    if (request !== asked) return
    past = { ...answer, hours: wanted }
    failure = undefined
  } catch (e) {
    if (request !== asked) return
    failure = e.message
  } finally {
    clearTimeout(end)
    if (request === asked) asking = undefined
  }
  app.page.draw()
}

const placesOf = name => past?.views.find(v => v.name === name)?.alerts
// What fired all the time is on the first page.
const alertsOf = view => (view ? placesOf(view.name)?.map(i => past.alerts[i]) ?? [] : past?.alerts ?? []).filter(a => a.endsAt || new Date(a.startsAt) >= new Date(past.from))

// problems tells what is missing, or an outage would look like a quiet night.
function problems() {
  const server = app.get('server')
  return past.servers.filter(s => !server || s.name === server).flatMap(s => {
    const name = () => h('b', {}, s.name)
    return [stateOf(s, name()), s.silent > 0 && h('p', { class: 'notice error' }, `${count(s.silent, 'instance')} of `, name(), ` ${s.silent === 1 ? 'does' : 'do'} not answer: what only ${s.silent === 1 ? 'this instance' : 'these instances'} saw is missing. `, h('span', { class: 'cause' }, s.error))]
  })
}

function stateOf(s, name) {
  switch (s.state) {
    case 'unknown': return h('p', { class: 'notice error' }, name, ' does not answer: its history is missing. ', h('span', { class: 'cause' }, s.error))
    case 'partial': return h('p', { class: 'notice' }, name, ` only has a complete history since ${time(s.since)}: some of what happened before is missing.`)
    case 'empty': return h('p', { class: 'notice' }, name, ' has no end of an alert in its history: it may have started recently.')
    case 'none': return h('p', { class: 'notice' }, name, ' is an Alertmanager, which has no history: what happened there is missing.')
    case 'disabled': return h('p', { class: 'notice' }, name, ' has no history: it is disabled, or this bealerted is older than 0.15.0.')
  }
}

const dayFormat = () => new Intl.DateTimeFormat('en-GB', { weekday: 'long', day: 'numeric', month: 'long', timeZone: isUTC() ? 'UTC' : undefined })
const clockFormat = () => new Intl.DateTimeFormat('en-GB', { timeStyle: 'medium', timeZone: isUTC() ? 'UTC' : undefined })
const serversOf = a => [...new Set(a.servers.map(s => s.name))]
const length = a => (new Date(a.endsAt) - new Date(a.startsAt)) / 1000

function toolbar() {
  const servers = app.data?.servers ?? []
  return [
    select('Period', [['', periods['']], ['72', periods[72]], ['168', periods[168]]], hours(), v => { app.set({ hours: v }); load() }),
    select('Show', Object.entries(kinds), kinds[app.get('show')] ? app.get('show') : '', v => app.set({ show: v })),
    servers.length > 1 && select('Server', [['', 'All'], ...servers.map(s => [s.name, s.name])], app.get('server'), v => app.set({ server: v })),
    search('Filter', 'team="db", severity=~"page|high" or any text', app.get('filter'), v => app.set({ filter: v })),
  ]
}

function draw(view) {
  const matches = labelFilter(app.get('filter'))
  const old = failure && h('p', { class: 'notice error' }, failure + (past ? ` This history stops at ${time(past.readAt)}.` : ''))
  if (!past) return [old || h('p', { class: 'empty' }, 'Loading…')]
  const [server, level] = [app.get('server'), app.get('level')], from = new Date(past.from)
  const found = alertsOf(view).filter(a => (!server || a.servers.some(s => s.name === server)) && matches(a.labels, ...Object.values(a.annotations)))
  const kept = level ? found.filter(a => levelOf(a) === level) : found
  const events = kept.flatMap(a => [
    new Date(a.startsAt) >= from && { a, at: new Date(a.startsAt), kind: 'started' },
    a.endsAt && { a, at: new Date(a.endsAt), kind: 'ended' },
  ].filter(Boolean))
  const started = events.filter(e => e.kind === 'started'), ended = events.length - started.length, fires = started.filter(e => !e.a.endsAt).length
  // The last event is first. An alert ends after its start, even in the same second.
  const list = events.filter(e => e.kind === (kinds[app.get('show')] ? app.get('show') || e.kind : e.kind)).sort((a, b) => b.at - a.at || (a.kind === 'started') - (b.kind === 'started'))
  const shown = app.page.shown.get('past') ?? many
  const day = dayFormat(), clock = clockFormat(), days = new Map()
  for (const e of list.slice(0, shown)) {
    const name = day.format(e.at)
    days.set(name, [...days.get(name) ?? [], e])
  }
  const missing = problems()
  return [
    old, missing,
    levelBoard(found),
    h('p', { class: 'totals' }, h('span', {}, h('b', {}, `${started.length} started`), `, ${ended} ended`, fires > 0 && `, ${fires} still ${fires === 1 ? 'fires' : 'fire'}`), h('span', {}, `Since ${time(past.from)}`)),
    list.length === 0 && h('p', { class: 'block empty' }, alertsOf(view).length ? 'Nothing matches the filters.' : missing.some(Boolean) ? 'Nothing is known to have started or ended.' : 'Nothing started or ended.'),
    [...days].map(([name, events]) => h('section', { class: 'block source day' }, h('h2', {}, name), events.map(e => line(e, clock)))),
    list.length > shown && h('p', { class: 'more' }, button(`Show more (${list.length - shown})`, () => { app.page.shown.set('past', shown + many * 4); app.page.draw() }, 'plain')),
  ]
}

function line({ a, at, kind }, clock) {
  const several = app.data.servers.length > 1, over = kind === 'ended', others = Object.entries(a.labels).filter(([name]) => name !== 'alertname')
  const level = levelOf(a)
  return fold(app.page, `past ${kind} ${a.id} ${a.startsAt}`, {
    state: over ? 'inactive' : 'firing',
    name: [h('time', { datetime: at.toISOString() }, clock.format(at)), ' ', a.labels.alertname ?? '(no name)',
      h('small', {}, a.annotations.summary ?? a.annotations.description ?? others.map(([name, value]) => `${name}: ${value}`).join(', ')),
      several && h('small', { class: 'servers' }, serversOf(a).join(', '))],
    badges: [level !== 'none' && h('span', { class: `badge level-badge ${level}` }, levelNames[level]),
      h('span', {}, over ? `after ${duration(length(a))}` : a.endsAt ? `for ${duration(length(a))}` : `still fires, ${since(a.startsAt)}`),
      badge(over ? 'ended' : 'started', over ? 'inactive' : 'firing')],
    content: () => h('div', { class: 'details' }, h('div', { class: 'actions' }, runbook(a.annotations)), facts([
      ['Started', time(a.startsAt)],
      ['Ended', a.endsAt ? time(a.endsAt) : 'It still fires.'],
      ['Labels', labelChips(a.labels, app.addFilter)],
      ...Object.entries(a.annotations).map(([name, value]) => [name, annotated(value)]),
      ...a.servers.map(s => [several ? s.name : 'Notified', onServer(s, several)]),
      a.link && ['Source', link(a.link)],
    ])),
  })
}

const onServer = (s, several) => h('div', { class: 'on-server' },
  several && h('div', {}, s.endsAt ? `From ${time(s.startsAt)} to ${time(s.endsAt)}` : `Since ${time(s.startsAt)}`),
  h('div', {}, s.receivers.length ? (several ? 'Notified: ' : '') + s.receivers.join(', ') : 'Nobody was notified by this server.'))

export const pastView = { title: 'History', path: 'history', toolbar, draw, open, close, count: view => count(alertsOf(view).length, 'alert'), number: view => alertsOf(view).length }
