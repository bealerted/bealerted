import { api, badge, count, duration, h, icon, keepFocus, labelChips, labelFilter, openSettings, search, selecting, since, startTheme, time, within } from './lib.js'
import { startLogin } from './login.js'
import { showNavigation } from './navigation.js'
import { drawNotes, notesAddress, notesOf, openNotes } from './notes.js'
import { drawFound, foundLink, foundProblem, isFound, openFound } from './found.js'
import { drawReport, isReport, openReport, reportLink, reportProblem } from './report.js'

const main = document.getElementById('main')
const root = 'api/ba-inventory/v1/'
// How often the page asks for the changes, in ms.
const interval = 15000

const names = { expired: 'Certificate expired', vulnerable: 'Vulnerable', ended: 'No longer maintained', expiring: 'Certificate expires soon', ending: 'Maintenance ends soon', major: 'Major update', minor: 'Minor update', patch: 'Patch', unknown: 'Unknown', current: 'Up to date', untracked: 'Not tracked' }
const colors = { expired: 'firing', vulnerable: 'firing', ended: 'firing', expiring: 'pending', ending: 'pending', major: 'pending', minor: 'pending', patch: 'ok', unknown: 'error-state', current: 'inactive', untracked: 'muted' }
const order = Object.keys(names)
// kinds are what is told about a service, the most serious one first: its certificates, whether it is
// vulnerable, the end of its maintenance, and its state or the size of its update.
const kinds = s => [...['expired', 'expiring'].filter(state => s.certificates?.some(one => one.state === state)), ...['ended', 'ending'].filter(state => s.support?.some(one => one.state === state)), ...(s.vulnerabilities?.length ? ['vulnerable'] : []), s.size || s.state]
  .sort((a, b) => order.indexOf(a) - order.indexOf(b))

const notices = h('div', { role: 'status' }), summary = h('div', { class: 'block summary', role: 'group', 'aria-label': 'Filter by state' })
const toolbar = h('div', { class: 'block toolbar' }), content = h('div', {})
main.replaceChildren(notices, summary, toolbar, content)

let params = new URLSearchParams(location.hash.split('?')[1])
let data, text, failedAt, failure
let turn = 0 // Of the last request: an older answer must not replace a newer one.
let asking = false // Whether the last request is still waiting for its answer.

const get = name => params.get(name) ?? ''
function set(name, value) {
  value ? params.set(name, value) : params.delete(name)
  const query = params.toString()
  history.replaceState(null, '', '#/' + (query ? '?' + query : ''))
  draw()
}

// failed tells that a version is the one of before, or was never read.
const failed = (check, read) => check?.error && h('small', { class: 'failure' }, `${read ? `Not read since ${time(check.readAt)}` : 'Never read'}: ${check.error}`)

function running(s) {
  return [
    s.running.length === 0 && !s.runningCheck.error && h('small', {}, 'Not read yet'),
    s.running.map(one => h('div', {}, h('span', { class: 'version' }, one.version),
      one.gone?.length > 0 && h('small', { title: one.gone.join(', ') }, `${count(one.gone.length, 'instance')} no longer in the metrics`),
      one.instances?.length > 0 && (one.instances.length === 1 && s.running.length === 1 ? undefined
        : h('details', { 'data-instances': s.name + ' ' + one.version }, h('summary', { 'data-key': 'instances ' + s.name + ' ' + one.version }, count(one.instances.length, 'instance')), one.instances.map(name => h('div', {}, name)))))),
    failed(s.runningCheck, s.running.length > 0),
  ]
}

function latest(s) {
  if (!s.latestCheck) return h('small', {}, 'Not tracked')
  const release = s.latest
  return [
    !release && !s.latestCheck.error && h('small', {}, 'Not read yet'),
    release && h('span', { class: 'version' }, /^https?:\/\//i.test(release.link ?? '') ? h('a', { href: release.link, rel: 'noreferrer' }, release.version) : release.version),
    release?.publishedAt && h('small', { title: time(release.publishedAt) }, `${since(release.publishedAt)} ago`),
    s.notes && h('div', {}, h('a', { href: notesAddress(s.name), 'aria-label': 'Release notes of ' + s.title }, 'Release notes')),
    failed(s.latestCheck, release),
  ]
}

// known tells about the vulnerabilities. Those that are unknown are never told as none.
function known(s) {
  const check = s.vulnerabilitiesCheck, all = s.vulnerabilities
  if (!check) return h('small', {}, 'Not tracked')
  return [
    all?.length === 0 && h('small', {}, 'None'),
    all?.length > 0 && h('details', { 'data-instances': 'vulnerabilities ' + s.name },
      h('summary', { 'data-key': 'vulnerabilities ' + s.name }, `${all.length}${all[0].severity ? (all.length > 1 ? ', up to ' : ', ') + all[0].severity : ''}`),
      h('ul', { class: 'vulnerabilities' }, all.map(one => h('li', {},
        /^https?:\/\//i.test(one.link) ? h('a', { href: one.link, rel: 'noreferrer' }, one.id) : one.id, one.severity && ` (${one.severity})`, one.summary && ': ' + one.summary,
        h('small', {}, [s.running.length > 1 && 'In ' + one.versions.join(', '), one.fixed ? 'Fixed in ' + one.fixed : 'The version with the correction is unknown'].filter(Boolean).join('. ')))))),
    !all && !check.error && h('small', {}, !check.readAt ? 'Not read yet' : s.running.length === 0 ? 'Unknown without the version that runs' : 'Unknown: a version cannot be compared'),
    failed(check, check.readAt),
  ]
}

// certificates tells when they expire. One that cannot be read is never told as valid.
function certificates(s) {
  if (!s.certificates) return h('small', {}, 'Not tracked')
  return s.certificates.map(one => {
    const left = (new Date(one.expiresAt) - Date.now()) / 1000
    return h('div', { class: 'certificate' }, h('div', {}, one.address),
      one.expiresAt ? h('small', { title: [time(one.expiresAt), one.issuer && 'issued by ' + one.issuer].filter(Boolean).join(', ') }, left > 0 ? `Expires in ${duration(left)}` : `Expired ${duration(-left)} ago`)
        : !one.check.error && h('small', {}, 'Not read yet'),
      one.problem && h('small', { class: 'failure' }, 'Not trusted: ' + one.problem),
      failed(one.check, one.expiresAt))
  })
}

// day writes a date without any hour: it is the same day everywhere.
const day = at => new Date(at).toLocaleDateString(undefined, { dateStyle: 'medium', timeZone: 'UTC' })

// support tells until when each version is maintained. What is unknown is never told as maintained.
function support(s) {
  if (!s.support) return h('small', {}, 'Not tracked')
  const check = s.supportCheck
  return [
    s.support.length === 0 && h('small', {}, 'Unknown without the version that runs'),
    s.support.map(one => {
      const left = Math.ceil((new Date(one.endsAt) - Date.now()) / 86400000)
      const text = {
        supported: () => 'Until ' + day(one.endsAt), ending: () => 'Until ' + day(one.endsAt), ended: () => one.endsAt ? 'Ended on ' + day(one.endsAt) : 'Ended',
        undated: () => 'Maintained, end not known', unknown: () => one.reason ? 'Unknown: ' + one.reason : check?.error ? '' : 'Not read yet',
      }[one.state]()
      return h('div', { class: 'support' }, s.support.length > 1 && h('div', { class: 'version' }, one.version),
        text && h('small', {}, one.link && one.state !== 'unknown' ? h('a', { href: one.link, rel: 'noreferrer' }, text) : text),
        one.endsAt && h('small', {}, left > 0 ? 'In ' + count(left, 'day') : left < 0 ? count(-left, 'day') + ' ago' : 'Today'))
    }),
    failed(check, check?.readAt),
  ]
}

const addLabel = (name, value) => {
  const matcher = `${/^[a-zA-Z_][a-zA-Z0-9_]*$/.test(name) ? name : JSON.stringify(name)}=${JSON.stringify(value)}`
  if (!get('filter').includes(matcher)) set('filter', (get('filter') + ' ' + matcher).trim())
  drawToolbar()
}

const row = (s, vulnerabilities, maintained, secure) => h('tr', {},
  h('td', {}, h('span', { class: 'name' }, s.link ? h('a', { href: s.link, rel: 'noreferrer' }, s.title) : s.title), s.title !== s.name && h('small', {}, s.name), s.labels && labelChips(s.labels, addLabel)),
  h('td', { 'data-label': 'Running' }, running(s)),
  h('td', { 'data-label': 'Latest' }, latest(s)),
  vulnerabilities && h('td', { 'data-label': 'Vulnerabilities' }, known(s)),
  maintained && h('td', { 'data-label': 'Maintenance' }, support(s)),
  secure && h('td', { 'data-label': 'Certificates' }, certificates(s)),
  h('td', { 'data-label': 'State' }, kinds(s).map(kind => badge(names[kind] ?? kind, colors[kind])), s.level && h('small', {}, 'Alert: ' + s.level), s.reason && h('small', {}, s.reason)))

function draw() {
  const deaf = (data?.servers ?? []).filter(s => s.error)
  notices.replaceChildren(...deaf.map(s => h('p', { class: 'notice error' }, `${s.name} does not receive the alerts: ${s.error}`)), reportProblem(data?.report) ? h('p', { class: 'notice error' }, reportProblem(data.report)) : '', foundProblem(data?.found) && !isFound() ? h('p', { class: 'notice error' }, foundProblem(data.found)) : '', failure ? h('p', { class: 'notice error' }, `${failure} ${data ? `This is what it said ${since(failedAt)} ago.` : ''}`) : '')
  if (!data || selecting(content)) return
  document.getElementById('version').textContent = 'ba-inventory ' + data.version
  const notes = notesOf() !== undefined
  summary.hidden = toolbar.hidden = notes || isReport() || isFound()
  if (notes) return drawnNotes || (drawnNotes = true, content.replaceChildren(drawNotes(root, redrawNotes)))
  if (isFound()) return drawnNotes || (drawnNotes = true, content.replaceChildren(drawFound(root, redrawNotes)))
  if (isReport()) return drawnNotes || (drawnNotes = true, content.replaceChildren(drawReport(root, redrawNotes)))
  const opened = new Set([...content.querySelectorAll('details[open]')].map(e => e.dataset.instances))
  const giveBack = [keepFocus(summary), keepFocus(content)]
  let matches = () => true, problem
  try { matches = labelFilter(get('filter')) } catch (e) { problem = 'Invalid filter: ' + e.message }
  const found = data.services.filter(s => matches({ ...s.labels, name: s.name }, s.title, ...s.running.map(one => one.version), s.latest?.version ?? ''))
  const chosen = get('state')
  summary.replaceChildren(...order.map(state => [state, found.filter(s => kinds(s).includes(state)).length]).filter(([state, n]) => n > 0 || state === chosen).map(([state, n]) =>
    h('button', { type: 'button', class: 'figure ' + colors[state], 'aria-pressed': String(state === chosen), 'data-key': state, onclick: () => set('state', state === chosen ? '' : state) },
      h('strong', {}, String(n)), h('span', {}, names[state]))))
  const shown = found.filter(s => !chosen || kinds(s).includes(chosen)).sort((a, b) => order.indexOf(kinds(a)[0]) - order.indexOf(kinds(b)[0]))
  const vulnerabilities = data.services.some(s => s.vulnerabilitiesCheck), maintained = data.services.some(s => s.support), secure = data.services.some(s => s.certificates)
  content.replaceChildren(
    problem ? h('p', { class: 'notice error' }, problem) : '',
    h('p', { class: 'totals' }, shown.length === data.services.length ? count(shown.length, 'service') : `${shown.length} of ${count(data.services.length, 'service')}`, data.report && reportLink(data.report), data.found && foundLink(data.found)),
    shown.length === 0 ? h('div', { class: 'block empty' }, data.services.length === 0 ? 'No service is followed yet.' : 'No service matches the filters.')
      : h('div', { class: 'block scroll' }, h('table', { class: 'services' },
        h('thead', {}, h('tr', {}, ['Service', 'Running', 'Latest', vulnerabilities && 'Vulnerabilities', maintained && 'Maintenance', secure && 'Certificates', 'State'].filter(Boolean).map(name => h('th', { scope: 'col' }, name)))), h('tbody', {}, shown.map(s => row(s, vulnerabilities, maintained, secure))))))
  for (const e of content.querySelectorAll('details')) e.open = opened.has(e.dataset.instances)
  giveBack.forEach(f => f())
  const updates = data.services.filter(s => s.state === 'update' || s.vulnerabilities?.length || kinds(s).some(kind => /^(expir|end)/.test(kind))).length
  document.title = (updates ? `(${updates}) ` : '') + 'ba-inventory'
}

// The notes and the report only change when they are read: what is folded stays so.
let drawnNotes = false
function redrawNotes() {
  drawnNotes = false
  draw()
}

function drawToolbar() {
  toolbar.replaceChildren(search('Filter', 'team="web", or words', get('filter'), value => set('filter', value)))
}

async function refresh() {
  const mine = ++turn
  asking = true
  const failing = failure !== undefined
  try {
    const answer = await within(api(root + 'services'))
    if (mine !== turn) return
    failure = undefined
    failedAt = Date.now()
    const next = JSON.stringify(answer)
    if (next === text && !failing) return
    data = answer
    text = next
  } catch (e) {
    if (mine !== turn) return
    failure = e.message
    failedAt ??= Date.now()
  } finally {
    if (mine === turn) asking = false
  }
  draw()
}

document.querySelector('.skip').addEventListener('click', e => { e.preventDefault(); main.focus() })
const controls = document.getElementById('controls')
controls.append(h('button', { type: 'button', class: 'icon-button', 'aria-label': 'Settings', title: 'Settings', onclick: () => openSettings(draw) }, icon('gear')))
addEventListener('hashchange', () => { params = new URLSearchParams(location.hash.split('?')[1]); drawToolbar(); openNotes(root, notesOf(), redrawNotes); if (isReport()) openReport(root, redrawNotes); if (isFound()) openFound(root, redrawNotes); scrollTo(0, 0) })
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh() })
startTheme()
drawToolbar()
if (notesOf() !== undefined) openNotes(root, notesOf(), redrawNotes)
if (isReport()) openReport(root, redrawNotes)
if (isFound()) openFound(root, redrawNotes)
const account = h('div', { class: 'controls' })
controls.prepend(account)
const showSession = startLogin(root, start)
async function start() {
  refresh()
  try {
    account.replaceChildren(...showSession(await api(root + 'session')))
    showNavigation(root)
  } catch { /* Otherwise the server still knows it. */ }
}
start()
setInterval(() => asking || refresh(), interval) // An answer slower than the interval must still count.
