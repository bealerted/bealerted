// What a page shows of the runs of ba-action that wait for someone: common to ba-dashboard and
// ba-incident.
import { button, confirm, count, h, labelChips, since, time } from './lib.js'

// Of the alerts of a run, as one condition can match hundreds of them.
const shown = 5

// The buttons say what they are about, as several runs can wait.
function press(text, one, style, run) {
  const element = button(text, run, style)
  element.setAttribute('aria-label', `${text} ${one.title}`)
  element.dataset.key = `${text} ${one.server} ${one.id}`
  return element
}

// agreed shows the approvals of a run that needs several ones.
export const agreed = one => one.needed > 1 && [
  h('p', { class: 'agreed' }, `${one.agreed.length} of ${one.needed} approvals`),
  one.agreed.length > 0 && h('ul', { class: 'agreed' }, one.agreed.map(a => h('li', {}, a.name + (a.through ? `, through ${a.through}` : '') + ', ', h('span', { title: time(a.at) }, since(a.at)), ' ago'))),
]

// hasAgreed tells whether this user already approved: someone else must now agree.
export const hasAgreed = (one, user) => (one.agreed ?? []).some(a => a.name.trim().toLowerCase() === (user ?? '').trim().toLowerCase())

// askApproval asks before it gives an approval, and tells what it does.
export function askApproval(one, title, what, run) {
  const missing = (one.needed ?? 1) - (one.agreed ?? []).length - 1
  if (missing > 0) confirm(`Approve ${title}?`, `It runs ${what} once ${missing === 1 ? 'someone else agrees' : `${missing} other people agree`} too.`, 'Approve', run)
  else confirm(`Run ${title}?`, `It runs ${what} now.`, 'Run', run)
}

// answered is the message after an answer.
export const answered = (title, approve, missing) => !approve ? `${title} is refused.` : missing > 0 ? `Your approval of ${title} is given. ${count(missing, 'more is', 'more are')} needed.` : `${title} is approved.`

// approvalCards returns nothing if nothing waits. servers are all the ba-action, answer(one, approve)
// gives the answer of who can approve, and more(one) returns what else the page shows of a run.
export function approvalCards({ waiting, servers, canApprove, user, answer, more }) {
  return waiting.length > 0 && h('div', { class: 'approvals', role: 'group', 'aria-label': 'Actions that wait for an approval' }, waiting.map(one => {
    const where = servers.length > 1 ? ` on ${one.server}` : ''
    return h('section', { class: 'block approval' },
      h('div', {},
        h('h2', {}, one.title),
        h('p', {}, `It would run ${one.does}${where}. It has waited for `, h('span', { title: time(one.since) }, since(one.since)), '.'),
        agreed(one),
        one.reasons.map(text => h('small', {}, text)),
        one.alerts.slice(0, shown).map(labels => labelChips(labels)),
        one.alerts.length > shown && h('p', {}, `And ${one.alerts.length - shown} more alerts.`),
        more?.(one)),
      canApprove && h('div', { class: 'actions' },
        press('Refuse', one, 'plain', () => confirm(`Refuse ${one.title}?`, 'It does not ask again until its conditions have not been met for a while.', 'Refuse', () => answer(one, false))),
        hasAgreed(one, user) ? h('p', {}, 'You approved it') : press('Approve', one, 'filled', () => askApproval(one, one.title, one.does + where, () => answer(one, true)))))
  }))
}

// approvalNotices tell which ba-action do not answer: what waits there is unknown.
export const approvalNotices = servers => servers.filter(s => s.error).map(s => h('p', { class: 'notice error' },
  h('b', {}, `The ba-action ${s.name} does not answer. `), 'Its actions may wait for an approval that is not shown here. ', h('span', { class: 'cause' }, s.error)))
