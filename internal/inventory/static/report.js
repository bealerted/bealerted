import { api, badge, button, duration, h, since, time } from './lib.js'

// The report as it would be now: people see what they will receive, before the first one is sent.
let answer, failure, asked = 0

export const reportAddress = '#/report'
export const isReport = () => location.hash.split('?')[0] === reportAddress

export function openReport(root, draw) {
  const mine = ++asked
  ;[answer, failure] = [undefined, undefined]
  draw()
  if (!isReport()) return
  api(root + 'report').then(got => [got], e => [undefined, e.message]).then(result => {
    if (mine !== asked) return
    ;[answer, failure] = result
    draw()
  })
}

const states = { sending: ['Being sent', 'pending'], sent: ['Sent', 'ok'], failed: ['Not sent', 'firing'], unknown: ['Maybe sent', 'pending'] }

// reportProblem tells why people may wait for a report that does not come, or nothing.
export function reportProblem(report) {
  if (report?.problem) return `The next report cannot be sent: ${report.problem}`
  if (report?.last?.state === 'failed') return `The report of ${time(report.last.due)} was not sent to everyone: ${report.last.error}`
  if (report?.last?.state === 'unknown') return `Nobody knows whether everyone has the report of ${time(report.last.due)}: ${report.last.error}`
}

export const reportLink = report => {
  const left = (new Date(report.next) - Date.now()) / 1000
  return h('a', { href: reportAddress, title: time(report.next) }, left > 0 ? `Next report in ${duration(left)}` : 'Report')
}

export function drawReport(root, draw) {
  const back = h('a', { href: '#/' }, 'All the services')
  if (failure) return h('div', {}, h('p', {}, back), h('p', { class: 'notice error' }, failure), button('Try again', () => openReport(root, draw)))
  if (!answer) return h('div', {}, h('p', {}, back), h('p', { class: 'block empty' }, 'Writing the report…'))
  const { title, text, server, receiver, next, last } = answer
  document.title = 'Report - ba-inventory'
  return h('div', { class: 'notes report' }, h('p', {}, back),
    h('section', { class: 'block notes-head' }, h('h1', {}, 'Report'),
      h('p', {}, 'The next one is sent on ', h('b', {}, time(next)), ' to the receiver ', h('b', {}, receiver), ' of ', h('b', {}, server), '.'),
      last && h('p', {}, 'The one of ', time(last.due), ': ', badge(...(states[last.state] ?? [last.state, 'muted'])), ` ${since(last.at)} ago`),
      last?.channels?.length > 0 && h('ul', { class: 'vulnerabilities' }, last.channels.map(c => h('li', {}, `${c.channel}: ${c.sent ? 'sent' : c.unknown ? 'maybe sent' : 'not sent'}`, c.error && h('small', {}, ' ' + c.error))))),
    h('section', { class: 'block notes-head' }, h('p', {}, 'If it was sent now:'), h('h2', {}, title),
      // It has names written by others: only a text.
      h('div', { class: 'note' }, text)))
}
