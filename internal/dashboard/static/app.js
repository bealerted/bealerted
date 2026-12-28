import { auditButton } from './auditlog.js'
import { annotated, api, badge, button, count, facts, fold, h, hideTip, icon, keepFocus, labelChips, labelFilter, link, matcherText, openSettings, runbook, search, select, selecting, since, startTheme, time } from './lib.js'
import { approvalNotices } from './approval.js'
import { approvals } from './approvals.js'
import { startLogin } from './login.js'
import { showNavigation } from './navigation.js'
import { askIncident, canCreateIncident, incidentBadge, incidentNotices, incidentOf } from './incidents.js'
import { askSilence, newSilenceButton, silencesView, together } from './silences.js'
import { follow, signalNotices, signalSettings, startSignals } from './signals.js'
import { levelBoard, levelOf, levels } from './levels.js'
import { pastView } from './past.js'
import { openLastView, phoneSettings, rememberView, startPhone } from './phone.js'
import { app, canSilence, levelNames } from './state.js'

const main = document.getElementById('main'), nav = document.getElementById('nav'), title = h('h1', { hidden: true })
// How often the page asks for the changes, in ms: an answer without any is almost free.
const interval = 5000
// How long an answer may take, and how old the last one can be before the page says it, in ms.
const patience = 15000, fresh = 15000
// How many cards are shown before a button, and alerts in each one.
const manyCards = 60, manyAlerts = 5

const states = { firing: 'Firing', muted: 'Muted', all: 'All' }
const isMuted = a => a.state !== 'firing'
const alone = '-' // One card for each alert.

const toolbar = h('div', { class: 'block toolbar' })
// outage stays visible, whatever part of the page is shown.
const outage = h('div', { class: 'outage', role: 'status' })
const views = h('nav', { class: 'views', 'aria-label': 'Views', hidden: true })
const notices = h('div', { role: 'status' })
const content = h('div', {}, h('p', { class: 'empty' }, 'Loading…'))
main.replaceChildren(title, outage, views, toolbar, notices, content)

// page has what the filters choose, which is in the address, and what is opened. chosen has the keys of
// the chosen cards, and is nothing while nobody chooses.
const page = { opened: new Set(), shown: new Map(), draw }
let params, data, text
let failure // Why the last request failed.
let answeredAt // The time of the last answer.
let view // The alerts, the silences or the history.
let lastSaved = '' // The last view of the configuration on the page.

const get = name => params.get(name) ?? ''
function set(values, redraw = false) {
  for (const [name, value] of Object.entries(values)) value ? params.set(name, value) : params.delete(name)
  const query = params.toString()
  history.replaceState(null, '', '#/' + (view.path ?? '') + (query ? '?' + query : ''))
  if (redraw) drawToolbar()
  drawFilterButton()
  drawNavigation()
  draw()
}

// drawNavigation keeps the filters between the alerts and their history. The silences are not those of a view, but the
// way back leads to it. The link of the current page clears its filters.
function drawNavigation() {
  const kept = Object.fromEntries(['view', 'server', 'filter', 'level'].map(name => [name, get(name)]).filter(([, value]) => value))
  const address = one => one === silencesView ? '#/silences' : addressOf(one, one === view || view === silencesView ? { view: lastSaved } : kept)
  const restore = keepFocus(nav)
  nav.replaceChildren(...all.map(one => h('a', { href: address(one), 'data-key': 'page ' + one.title, 'aria-current': one === view ? 'page' : undefined }, one.title)))
  restore()
}

function readAddress() {
  const [path, query] = location.hash.replace(/^#\/?/, '').split(/\?(.*)/s)
  params = new URLSearchParams(query ?? '')
  const before = view
  view = all.find(one => one.path === path) ?? alertsView
  if (before !== view) before?.close?.()
  page.chosen = undefined
  title.textContent = view.title
  if (view !== silencesView) {
    lastSaved = get('view')
    rememberView(lastSaved)
  }
  drawNavigation()
  if (view === silencesView && get('id')) page.opened.add('silence ' + get('id'))
  document.querySelector('dialog')?.close()
  drawToolbar()
  draw()
  view.open?.()
}

function addressOf(one, values) {
  const query = new URLSearchParams(Object.entries(values).filter(([, value]) => value)).toString()
  return '#/' + (one.path ?? '') + (query && '?' + query)
}
// saved is the view of the configuration that the address names, if it still exists.
const saved = () => data?.views.find(v => v.name === get('view'))
const defaultLabels = () => (saved() ?? data)?.groupBy ?? []
const groupLabels = () => get('group') === alone ? undefined : params.has('group') ? get('group').split(',').filter(Boolean) : defaultLabels()

// On a small screen, the filters are behind a button, which says those that are used.
const filterButton = h('button', { type: 'button', class: 'button filters', 'data-key': 'filters', 'aria-expanded': 'false', onclick: () => {
  filterButton.setAttribute('aria-expanded', String(toolbar.classList.toggle('open')))
} })
function drawToolbar() {
  toolbar.replaceChildren(filterButton, ...view.toolbar().filter(Boolean))
  drawFilterButton()
}
function drawFilterButton() {
  const used = [...toolbar.querySelectorAll('.field select, .field input')].map(e => e.tagName === 'SELECT' ? e.selectedIndex > 0 && e.selectedOptions[0].text : e.value.trim()).filter(Boolean)
  filterButton.replaceChildren(icon('down'), h('span', {}, used.length ? 'Filters: ' + used.join(', ') : 'Filters'))
}

function alertsToolbar() {
  const names = new Set((data?.alerts ?? []).flatMap(a => Object.keys(a.labels)))
  const chosen = get('group')
  const byDefault = defaultLabels().join(', ') || 'All together'
  const groups = [['', byDefault], ...[...names].sort().filter(name => name !== defaultLabels().join() && !name.includes(',')).map(name => [name, name]), [alone, 'One card per alert']]
  if (chosen && !groups.some(([key]) => key === chosen)) groups.push([chosen, chosen.replaceAll(',', ', ')])
  const servers = data?.servers ?? []
  return [
    select('State', Object.entries(states), states[get('state')] ? get('state') : 'firing', v => set({ state: v === 'firing' ? '' : v })),
    servers.length > 1 && select('Server', [['', 'All'], ...servers.map(s => [s.name, s.name])], get('server'), v => set({ server: v })),
    select('Group by', groups, chosen, v => set({ group: v })),
    search('Filter', 'team="db", severity=~"page|high" or any text', get('filter'), v => set({ filter: v })),
    data && newSilenceButton(),
  ]
}

// The browser keeps nothing: without a network, it could give an old answer again.
const seen = {}
let asking // The request that waits, of which only the last one counts.
async function refresh() {
  asking?.abort()
  const mine = asking = new AbortController(), at = mine.at = Date.now()
  const late = setTimeout(() => mine.abort(), patience)
  try {
    const next = await api('api/ba-dashboard/v1/alerts', { signal: mine.signal }, seen)
    if (asking !== mine) return
    failure = undefined
    answeredAt = at
    const here = next.views.find(v => v.name === lastSaved), ofView = here && new Set(here.alerts.map(i => next.alerts[i].id))
    follow(next, a => !ofView || ofView.has(a.id))
    // The minute is there for the durations, such as "since 2h".
    const nextText = Math.floor(Date.now() / 60000) + JSON.stringify(next)
    if (nextText === text) return drawNotices()
    const choices = d => JSON.stringify([d?.groupBy, d?.views.map(v => [v.name, v.groupBy]), d?.readOnly, d?.servers.map(s => [s.name, s.canSilence]), [...new Set(d?.alerts.flatMap(a => Object.keys(a.labels)))].sort()])
    const redraw = choices(next) !== choices(data) && !toolbar.contains(document.activeElement)
    if (data && selecting(content)) return drawNotices()
    ;[data, text] = [next, nextText]
    app.data = data
    if (redraw) drawToolbar()
    draw()
  } catch (e) {
    if (asking !== mine) return
    failure = e.message
    follow()
    if (!data) content.replaceChildren()
    drawNotices()
  } finally {
    clearTimeout(late)
    if (asking === mine) asking = undefined
  }
}

// comeBack is for a phone that wakes up: the page still has the alerts from before, and the request of that
// time may never end.
function comeBack() {
  if (document.hidden) return
  if (!asking || Date.now() - asking.at > 2000) refresh()
  drawOutage()
}

// isOld tells that the alerts of the page may no longer be the current ones. The clock may also go back.
const isOld = () => failure !== undefined || answeredAt !== undefined && Math.abs(Date.now() - answeredAt) > fresh

// drawOutage makes sure that old alerts never look like the current ones.
function drawOutage() {
  const old = isOld(), text = old && [navigator.onLine ? failure ?? 'Waiting for ba-dashboard.' : 'This device has no network.',
    data && `These alerts are those of ${time(new Date(answeredAt).toISOString())}: some may be over, and new ones are missing.`].filter(Boolean).join(' ')
  main.classList.toggle('old', Boolean(old && data))
  if (outage.textContent !== (text || '')) outage.replaceChildren(...text ? [h('p', { class: 'notice error' }, text)] : [])
  drawTitle()
}

function drawTitle() {
  if (!data) return
  const one = view !== silencesView && saved(), firing = firingOf(one)
  document.title = (isOld() ? '(?) ' : firing ? `(${firing}) ` : '') + (one ? one.title + ' - ' : '') + 'ba-dashboard'
}

// An outage must never look like a quiet day.
function drawNotices() {
  drawOutage()
  const list = []
  for (const s of data?.servers ?? []) {
    if (s.state === 'down') {
      list.push(h('p', { class: 'notice error' }, h('b', {}, `${s.name} does not answer since ${time(s.failedAt)}. `),
        s.readAt ? `Its alerts are those of ${time(s.readAt)}: some may be over, and new ones are missing. ` : 'Its alerts are unknown. ', h('span', { class: 'cause' }, s.error)))
    } else if (s.state === 'unknown') {
      list.push(h('p', { class: 'notice' }, `Waiting for the first answer of ${s.name}…`))
    }
  }
  list.push(...approvalNotices(data?.actions.servers ?? []), ...incidentNotices(), ...signalNotices())
  const next = h('div', {}, list)
  if (next.textContent !== notices.textContent) notices.replaceChildren(...next.childNodes) // Otherwise it would be read aloud again.
}

function draw() {
  if (!data) return
  document.getElementById('version').textContent = 'ba-dashboard ' + data.version
  drawNotices()
  const restore = keepFocus(content)
  const one = view !== silencesView && saved()
  let next
  try {
    next = view === pastView ? [...ofView(one), view.draw(one)] : view.draw()
  } catch (e) {
    if (!(e instanceof SyntaxError)) throw e
    next = [h('p', { class: 'notice error', role: 'alert' }, 'Invalid filter: ' + e.message)]
  }
  drawViews()
  hideTip()
  content.replaceChildren(...next.flat(Infinity).filter(Boolean))
  arrange()
  restore()
}

const alertsOf = one => one ? one.alerts.map(i => data.alerts[i]) : data.alerts
const firingOf = one => alertsOf(one).filter(a => !isMuted(a)).length

// drawViews shows the views of the configuration: links, to open or to share them.
function drawViews() {
  views.hidden = view === silencesView || !data.views.length
  const restore = keepFocus(views)
  views.replaceChildren(...[undefined, ...data.views].map(v => {
    const n = view === pastView ? pastView.number(v) : firingOf(v)
    return h('a', { href: addressOf(view, { view: v?.name, hours: view === pastView && get('hours') }), 'data-key': 'view ' + (v?.name ?? ''), 'aria-current': v === saved() ? 'page' : undefined }, v?.title ?? 'All alerts', ' ', h('span', { class: 'badge', 'aria-label': view === pastView ? pastView.count(v) : `${n} firing` }, String(n)))
  }))
  restore()
}

// chosenBy tells what a view keeps, or nobody would know why an alert is not there.
function chosenBy(one) {
  const parts = [one.matchers, one.minLevel && (one.minLevel === levels[0] ? levelNames[one.minLevel] : levelNames[one.minLevel] + ' or more serious'), one.servers?.length && 'on ' + one.servers.join(' or ')].filter(Boolean)
  return h('p', { class: 'chosen-by' }, `This view only has ${parts.length ? 'these alerts: ' + parts.join(', ') : 'its own way to group the alerts'}.`)
}

// ofView tells which view is shown.
const ofView = one => [get('view') && !one && h('p', { class: 'notice error' }, `There is no view named "${get('view')}": here are all the alerts.`), one && chosenBy(one)]

// arrange puts each card right under another one, whatever their heights. The order of the
// document remains the one of the levels.
function arrange() {
  const list = [...content.querySelectorAll('.board-card')]
  const heights = list.map(e => e.getBoundingClientRect().height)
  list.forEach((e, i) => { e.style.gridRowEnd = `span ${Math.ceil((heights[i] + 12) / 4)}` })
}

const alertsView = { title: 'Alerts', path: '', toolbar: alertsToolbar, draw: cards }
const all = [alertsView, pastView, silencesView]

function cards() {
  const matches = labelFilter(get('filter'))
  const [server, level] = [get('server'), get('level')]
  const one = saved(), known = alertsOf(one)
  const found = known.filter(a => (!server || a.servers.some(s => s.name === server)) && matches(a.labels, ...Object.values(a.annotations)))
  const firing = found.filter(a => !isMuted(a)), muted = found.filter(isMuted)
  const ofState = { muted, all: found }[get('state')] ?? firing
  const kept = level ? ofState.filter(a => levelOf(a) === level) : ofState

  const labels = groupLabels()
  const groups = new Map()
  for (const a of kept) { // The most serious and recent ones are first, and so are their cards.
    const values = labels?.map(name => [name, a.labels[name] ?? ''])
    const key = labels ? JSON.stringify(values) : a.id
    if (!groups.has(key)) groups.set(key, { key, labels: values?.filter(([, value]) => value) ?? [], alerts: [] })
    groups.get(key).alerts.push(a)
  }
  const list = [...groups.values()]
  const complete = data.servers.every(s => s.state === 'up')
  const other = get('state') === 'muted' ? [firing.length, 'firing', ''] : get('state') === 'all' ? [0] : [muted.length, 'muted', 'muted']
  return [
    ...ofView(one),
    approvals(),
    levelBoard(ofState),
    h('p', { class: 'totals' }, h('span', {}, h('b', {}, count(kept.length, 'alert')), ` in ${count(list.length, 'card')}`),
      other[0] > 0 && button(`${other[0]} ${other[1]}`, () => set({ state: other[2] }, true), 'plain'),
      canSilence() && !page.chosen && list.length > 1 && button('Choose cards', () => choose([]), 'plain', 'mute')),
    list.length === 0 && h('p', { class: 'block empty' }, known.length ? 'No alert matches the filters.' : complete ? one ? 'No alert in this view.' : 'No alert. All is well.' : 'No known alert, but some servers do not answer.'),
    h('div', { class: 'cards' }, limit(list, manyCards, card, 'cards')),
    list.length > (page.shown.get('cards') ?? manyCards) && h('p', { class: 'more' }, more(list, manyCards, 'cards')),
    canSilence() && page.chosen && choice(list),
  ]
}

function choose(keys) {
  page.chosen = keys && new Set(keys)
  draw()
}

// choice is what can be done with the chosen cards. Only those that the filters show count.
function choice(list) {
  const cards = list.filter(group => page.chosen.has(group.key)), alerts = cards.flatMap(group => group.alerts)
  return h('div', { class: 'block choice', role: 'group', 'aria-label': 'Chosen cards' },
    h('p', { role: 'status' }, cards.length ? `${count(cards.length, 'card')}, ${count(alerts.length, 'alert')}` : 'Choose the cards to silence.'),
    cards.length < list.length && button(`All the ${list.length} cards`, () => choose(list.map(group => group.key)), 'plain'),
    button('Cancel', () => choose(), 'plain'),
    h('button', {
      type: 'button', class: 'button filled', disabled: !cards.length, 'data-key': 'silence the cards',
      onclick: () => askSilence({ matchers: together(cards.map(labelsOf)), servers: silencing(alerts), chosen: alerts, created: () => choose() }),
    }, icon('mute'), 'Silence'))
}

// labelsOf returns those that all the alerts of a card have.
const labelsOf = ({ alerts }) => Object.fromEntries(Object.entries(alerts[0].labels).filter(([name, value]) => alerts.every(a => a.labels[name] === value)))

const limit = (list, many, draw, key) => list.slice(0, page.shown.get(key) ?? many).map(draw)
const more = (list, many, key) => {
  const shown = page.shown.get(key) ?? many
  return list.length > shown && button(`Show more (${list.length - shown})`, () => { page.shown.set(key, shown + many * 4); draw() }, 'plain')
}

function addFilter(name, value) {
  const matcher = matcherText({ name, op: '=', value }), filter = get('filter').trim()
  if (!filter.includes(matcher)) set({ filter: filter ? `${filter}, ${matcher}` : matcher }, true)
}

function card(group) {
  const { alerts } = group
  const inTitle = new Set(group.labels.map(([name]) => name))
  // What all the alerts of the card share is only written once.
  const common = Object.fromEntries(Object.entries(labelsOf(group)).filter(([name]) => !inTitle.has(name)))
  const title = group.labels.length ? group.labels.map(([name, value]) => name === 'alertname' ? value : `${name}: ${value}`).join(', ') : groupLabels() ? 'Other alerts' : alerts[0].labels.alertname ?? '(no name)'
  if (!group.labels.length && !groupLabels()) delete common.alertname
  const level = levelOf(alerts[0])
  const key = 'card ' + group.key
  const names = a => a.servers.map(s => s.name).join(', ')
  const several = data.servers.length > 1, together = alerts.every(a => names(a) === names(alerts[0]))
  // An incident of all the alerts is only written once.
  const incident = incidentOf(alerts[0]), same = alerts.every(a => incidentOf(a) === incident)
  const choosing = canSilence() && page.chosen, chosen = choosing && page.chosen.has(group.key)
  const toggle = () => choose(chosen ? [...page.chosen].filter(one => one !== group.key) : [...page.chosen, group.key])
  return h('section', { class: `block board-card ${level === 'none' ? 'other' : level}${chosen ? ' chosen' : ''}` },
    h('header', {}, choosing && h('input', { type: 'checkbox', checked: chosen, 'data-key': 'choose ' + group.key, 'aria-label': `Choose ${title}`, onchange: toggle }), h('h2', {}, title), several && together && h('small', { class: 'servers' }, names(alerts[0])), alerts.length > 1 && badge(String(alerts.length)), badge(levelNames[level], 'level-badge'),
      canCreateIncident() && !alerts.every(incidentOf) && h('button', { type: 'button', class: 'mute incident', 'data-key': 'incident ' + group.key, 'aria-label': `Create an incident of ${title}`, title: 'Create an incident', onclick: () => askIncident(alerts, title) }, icon('flag')),
      canSilence() && h('button', { type: 'button', class: 'mute', 'data-key': 'mute ' + group.key, 'aria-label': `Silence ${title}`, title: 'Silence', onclick: () => silenceCard(group) }, icon('mute'))),
    same && incident && h('div', { class: 'common' }, incidentBadge(incident)),
    Object.keys(common).length > 0 && h('div', { class: 'common' }, labelChips(common, addFilter)),
    limit(alerts, manyAlerts, a => line(a, common, inTitle, title, several && !together && names(a), !same && incidentOf(a)), key), more(alerts, manyAlerts, key))
}

const equal = labels => Object.entries(labels).map(([name, value]) => ({ name, op: '=', value }))
const silencing = alerts => data.servers.filter(s => s.canSilence && alerts.some(a => a.servers.some(one => one.name === s.name))).map(s => s.name)

// silenceCard proposes the labels that all the alerts of the card have.
function silenceCard(group) {
  askSilence({ matchers: equal(labelsOf(group)), servers: silencing(group.alerts), shown: group.alerts.length })
}

function line(a, common, inTitle, title, servers, incident) {
  const own = Object.entries(a.labels).filter(([name]) => !(name in common) && !inTitle.has(name) && !(name === 'alertname' && a.labels.alertname === title))
  const several = data.servers.length > 1
  const differences = own.map(([name, value]) => `${name}: ${value}`).join(', ')
  const summary = a.annotations.summary ?? a.annotations.description ?? a.annotations.message
  return fold(page, 'alert ' + a.id, {
    state: a.state === 'firing' ? 'firing' : 'muted',
    name: [summary || differences || a.labels.alertname || '(no name)', summary && differences && h('small', {}, differences),
      servers && h('small', { class: 'servers' }, servers)],
    badges: [incident && badge('#' + incident.id), a.outdated && badge('outdated', 'pending'), isMuted(a) && badge(a.state), h('span', { title: time(a.startsAt) }, since(a.startsAt))],
    content: () => h('div', { class: 'details' },
      h('div', { class: 'actions' },
        runbook(a.annotations),
        canSilence() && button('Silence', () => askSilence({ matchers: equal(a.labels), servers: silencing([a]) }), '', 'mute'),
        canCreateIncident() && !incidentOf(a) && button('Create an incident', () => askIncident([a]), '', 'flag')),
      facts([
      ['Active since', time(a.startsAt)],
      ['Labels', labelChips(a.labels, addFilter)],
      incidentOf(a) && ['Incident', incidentBadge(incidentOf(a))],
      ...Object.entries(a.annotations).map(([name, value]) => [name, annotated(value)]),
      ...a.servers.map(s => [several ? s.name : 'State', onServer(a, s)]),
      a.link && ['Source', link(a.link)],
    ])),
  })
}

// onServer tells what a server does with an alert, and why it may be quiet.
function onServer(a, s) {
  const { externalURL, state } = data.servers.find(one => one.name === s.name) ?? {}
  const filter = '{' + Object.entries(a.labels).map(([name, value]) => matcherText({ name, op: '=', value })).join(', ') + '}'
  return h('div', { class: 'on-server' },
    h('div', {}, badge(s.state, s.state === 'firing' ? 'firing' : ''), state === 'down' && ' when it last answered', s.receivers.length > 0 && ` Receivers: ${s.receivers.join(', ')}`),
    s.silences.map(one => h('div', {}, `Silenced${one.createdBy ? ' by ' + one.createdBy : ''}${one.endsAt ? ' until ' + time(one.endsAt) : ''}${one.comment ? ': ' : ''}`, one.comment && annotated(one.comment), ' ', h('a', { href: '#/silences?id=' + encodeURIComponent(one.id) }, 'Show the silence'))),
    s.inhibitedBy.length > 0 && h('div', {}, `Inhibited by another alert: ${s.inhibitedBy.join(', ')}`),
    s.mutedBy.length > 0 && h('div', {}, `Muted by the time interval: ${s.mutedBy.join(', ')}`),
    externalURL && h('div', {}, h('a', { href: `${externalURL}/#/alerts?` + new URLSearchParams({ filter }), rel: 'noreferrer' }, 'Open on ' + s.name)))
}

function openServers() {
  // The versions are only useful here.
  openSettings(draw)
  document.querySelector('dialog .form').append(signalSettings(), ...phoneSettings(), h('div', { class: 'server-list', role: 'group', 'aria-label': 'Servers' }, h('b', {}, 'Servers'), (data?.servers ?? []).map(s =>
    h('div', {}, badge(s.state, { up: 'ok', down: 'firing' }[s.state] ?? ''), ` ${s.name} `, h('small', {}, s.version)))))
}

document.querySelector('.skip').addEventListener('click', e => { e.preventDefault(); main.focus() })
document.getElementById('controls').append(h('button', { type: 'button', class: 'icon-button', 'aria-label': 'Settings', title: 'Settings', onclick: openServers }, icon('gear')))
document.querySelector('.logo').addEventListener('click', e => { e.preventDefault(); location.hash = '#/' })
addEventListener('hashchange', readAddress)
addEventListener('resize', arrange)
document.addEventListener('visibilitychange', comeBack)
for (const name of ['pageshow', 'online', 'offline']) addEventListener(name, comeBack)
// The outage is under the header, whose height depends on the screen.
new ResizeObserver(([header]) => main.style.setProperty('--header', header.target.offsetHeight + 'px')).observe(document.querySelector('.header'))
startTheme()
startPhone()
startSignals(() => drawNotices())
Object.assign(app, { page, get, set, refresh, addFilter })
readAddress()
const showSession = startLogin('api/ba-dashboard/v1/', start)
openLastView()
const account = h('div', { class: 'controls' })
document.getElementById('controls').prepend(account)
async function start() {
  refresh()
  try {
    const session = await api('api/ba-dashboard/v1/session')
    Object.assign(app, session)
    showNavigation('api/ba-dashboard/v1/')
    account.replaceChildren(...showSession(session), ...(session.audit ? [auditButton('api/ba-dashboard/v1/')] : []))
    drawToolbar()
    draw()
  } catch { /* Otherwise the server still knows it. */ }
}
start()
setInterval(() => { asking || refresh() }, interval) // Also when the page is hidden: its title has the number of alerts.
setInterval(() => { if (!document.hidden) drawOutage() }, 1000) // A hidden page asks less often.
