import { agreed, answered, askApproval, hasAgreed } from './approval.js'
import { auditButton } from './auditlog.js'
import { api, badge, button, confirm, count, h, icon, keepFocus, openSettings, selecting, since, startTheme, time, toast, within } from './lib.js'
import { startLogin } from './login.js'
import { showNavigation } from './navigation.js'

const main = document.getElementById('main')
const root = 'api/ba-action/v1/'
// How often the page asks for the changes, in ms.
const interval = 5000

const names = { approval: 'Waits for an approval', stopped: 'No run left', running: 'Running', checking: 'Checking the effect', waiting: 'Conditions met', held: 'On hold', standby: 'Standby', unknown: 'Unknown', unmet: 'Idle' }
const colors = { approval: 'pending', stopped: 'pending', running: 'pending', checking: 'pending', waiting: 'pending', held: 'pending', standby: 'inactive', unknown: 'error-state', unmet: 'inactive' }
const order = Object.keys(names)
const conditions = { met: ['Met', 'pending'], unmet: ['Not met', 'inactive'], unknown: ['Unknown', 'error-state'] }
const results = { running: ['Running', 'pending'], success: ['Success', 'ok'], failed: ['Failed', 'firing'], unknown: ['Unknown result', 'error-state'], trial: ['Trial', 'muted'], refused: ['Refused', 'muted'], waiting: ['Not run yet', 'muted'], skipped: ['Not run', 'muted'] }
// Whether the problem was over a while after a run.
const effects = { pending: ['Effect not checked yet', 'muted'], solved: ['Problem over', 'ok'], unsolved: ['Not enough', 'firing'], unknown: ['Effect unknown', 'error-state'] }

const notices = h('div', { role: 'status' }), content = h('div', {})
main.replaceChildren(notices, content)

let data, text, failedAt, failure
let canApprove = false, user
let turn = 0 // Of the last request: an older answer must not replace a newer one.
let asking = false // Whether the last request is still waiting for its answer.

const condition = one => h('li', {}, badge(...conditions[one.state]), ' ', h('code', {}, one.text), one.detail && h('small', { class: one.state === 'unknown' ? 'failure' : '' }, one.detail))

const output = (text, name) => h('pre', { tabindex: 0, 'aria-label': name }, text)

const step = one => h('li', {}, badge(...results[one.result] ?? [one.result, 'muted']), ' ', one.title,
  one.detail && h('small', { class: one.result === 'failed' ? 'failure' : '' }, one.detail), one.output && output(one.output, 'Output of ' + one.title))

const run = one => h('li', {}, badge(...results[one.result] ?? [one.result, 'muted']), one.effect && badge(...effects[one.effect] ?? [one.effect, 'muted']), ' ', time(one.startedAt), one.detail && h('small', { class: one.result === 'failed' ? 'failure' : '' }, one.detail), one.by && h('small', {}, (one.byHand ? 'Started by ' : one.result === 'refused' ? 'By ' : 'Approved by ') + one.by),
  one.reasons?.map(reason => h('small', {}, reason)), one.steps && h('ol', { class: 'steps' }, one.steps.map(step)), one.output && output(one.output, 'Output'))

function runs(a) {
  const [last, ...others] = a.history
  return [
    `${a.runs} of ${a.maxRuns}`,
    a.resetAt && h('small', {}, `Counts again from ${time(a.resetAt)}`),
    last ? h('ul', {}, run(last)) : h('small', {}, 'It never ran'),
    others.length > 0 && h('details', { 'data-name': a.name }, h('summary', { 'data-key': 'runs ' + a.name }, count(others.length, 'older run')), h('ul', {}, others.map(run))),
  ]
}

async function answer(a, approve) {
  try {
    const { missing } = await api(root + 'approvals', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: a.approval.id, approve }) })
    toast(answered(a.title, approve, missing))
  } catch (e) {
    toast(e.message)
  }
  refresh()
}

async function startNow(a) {
  try {
    await api(root + 'runs', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ id: a.byHand.id }) })
    toast(`${a.title} is started.`)
  } catch (e) {
    toast(e.message)
  }
  refresh()
}

// What the person must know before: the action would not run now by itself.
const warnings = { unmet: 'Its conditions are not met.', unknown: 'Nobody knows whether its conditions are met.', standby: 'It is not its turn yet.' }

// Nobody needs it while the action runs, or waits for an approval.
function byHand(a) {
  if (!canApprove || !a.byHand || a.approval || a.state === 'running') return false
  if (a.byHand.refused) return h('small', {}, `Cannot be started by hand: ${a.byHand.refused}`)
  const run = () => confirm(`Run ${a.title}?`, [a.conditions.length > 0 && warnings[a.state], a.dryRun ? `This is a trial: ${a.does} does not really run.` : `It runs ${a.does} now.`].filter(Boolean).join(' '), 'Run', () => startNow(a))
  const one = button('Run now', run)
  one.setAttribute('aria-label', `Run ${a.title} now`)
  one.dataset.key = 'run ' + a.name
  return h('div', { class: 'answers' }, one)
}

// The buttons say what they are about, as several actions can wait.
const approval = a => [
  h('small', {}, `Since ${time(a.approval.since)}`),
  agreed(a.approval),
  canApprove && hasAgreed(a.approval, user) && h('small', {}, 'You approved it'),
  canApprove ? h('div', { class: 'answers' }, [
    ...hasAgreed(a.approval, user) ? [] : [['Approve', () => askApproval(a.approval, a.title, a.does, () => answer(a, true)), 'filled']],
    ['Refuse', () => confirm(`Refuse ${a.title}?`, 'It does not ask again until its conditions have not been met for a while.', 'Refuse', () => answer(a, false)), 'plain'],
  ].map(([text, run, style]) => {
    const one = button(text, run, style)
    one.setAttribute('aria-label', `${text} ${a.title}`)
    one.dataset.key = text + ' ' + a.name
    return one
  })) : h('small', {}, 'Your account can only read'),
]

const row = a => h('tr', {},
  h('td', {}, h('span', { class: 'name' }, a.title), a.title !== a.name && h('small', {}, a.name), a.steps ? h('ol', { class: 'steps' }, a.steps.map(s => h('li', {}, s.title, s.title !== s.does && h('small', {}, s.does)))) : h('small', {}, a.does),
    a.follows && h('small', {}, `Runs if ${a.follows} is not enough`), a.otherwise && h('small', {}, `Then, if it is not enough: ${a.otherwise}`)),
  h('td', { 'data-label': 'Conditions' }, a.conditions.length > 0 ? h('ul', {}, a.conditions.map(condition)) : 'Only by hand'),
  h('td', { 'data-label': 'Runs' }, runs(a)),
  h('td', { 'data-label': 'State' }, badge(names[a.state] ?? a.state, a.problem ? 'firing' : colors[a.state]), a.dryRun && badge('Trial', 'muted'), a.approval && approval(a),
    a.hold && h('small', {}, a.hold.charAt(0).toUpperCase() + a.hold.slice(1)),
    a.checkAt && h('small', {}, `Effect checked from ${time(a.checkAt)}`),
    a.nextAt && h('small', {}, `Runs from ${time(a.nextAt)}`), a.problem && h('small', { class: 'failure' }, `Needs someone: ${a.problem}`), byHand(a)))

function draw() {
  const errors = data ? [
    ...data.servers.filter(s => s.state === 'down').map(s => `${s.name} does not answer: ${s.error}`),
    ...data.receivers.filter(s => s.error).map(s => `${s.name} does not receive the alerts of ba-action: ${s.error}`),
    ...data.maintenances?.error ? [`The maintenances are unknown, so the actions do not run: ${data.maintenances.error}`] : [],
  ] : []
  if (failure) errors.unshift(`${failure} ${data ? `This is what it said ${since(failedAt)} ago.` : ''}`)
  notices.replaceChildren(...errors.map(e => h('p', { class: 'notice error' }, e)))
  if (!data || selecting(content)) return
  const opened = new Set([...content.querySelectorAll('details[open]')].map(e => e.dataset.name))
  const giveBack = keepFocus(content)
  const urgent = a => a.approval ? -2 : a.problem ? -1 : order.indexOf(a.state)
  content.replaceChildren(
    h('p', { class: 'totals' }, count(data.actions.length, 'action')),
    h('div', { class: 'block scroll' }, h('table', { class: 'what' },
      h('thead', {}, h('tr', {}, ['Action', 'Conditions', 'Runs', 'State'].map(name => h('th', { scope: 'col' }, name)))),
      h('tbody', {}, [...data.actions].sort((a, b) => urgent(a) - urgent(b)).map(row)))))
  for (const e of content.querySelectorAll('details')) e.open = opened.has(e.dataset.name)
  giveBack()
  document.getElementById('version').textContent = 'ba-action ' + data.version
  const problems = data.actions.filter(a => a.problem || a.approval).length
  document.title = (problems ? `(${problems}) ` : '') + 'ba-action'
}

async function refresh() {
  const mine = ++turn
  asking = true
  const failing = failure !== undefined
  try {
    const answer = await within(signal => api(root + 'actions', { signal }))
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
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh() })
startTheme()
const account = h('div', { class: 'controls' })
controls.prepend(account)
const showSession = startLogin(root, start)
let started = false // It has the session.
async function start() {
  refresh()
  try {
    const session = await api(root + 'session')
    showNavigation(root)
    account.replaceChildren(...showSession(session), ...(session.audit ? [auditButton(root)] : []))
    ;({ canApprove, user } = session)
    draw()
    started = true
  } catch { /* It is asked again below. */ }
}
start()
setInterval(() => asking || (started ? refresh() : start()), interval) // An answer slower than the interval must still count.
