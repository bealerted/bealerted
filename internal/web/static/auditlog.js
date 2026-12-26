// The audit log: what people changed. ba-ui has a page for it, the other programs a window.
import { api, button, dialog, duration, facts, fold, h, icon, search, select, time } from './lib.js'

// who tells the account, and the name given with the change, which nobody checked.
function who(e) {
  if (e.user) return e.author ? `${e.author}, with the account ${e.user}` : e.user
  return e.author ? `${e.author} (not checked)` : 'Unknown'
}

// The names of the programs stay as they are.
export const capital = text => text.startsWith('ba-') ? text : text.charAt(0).toUpperCase() + text.slice(1)
const isTime = text => /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d/.test(text)

// change is a line that opens.
export function change(page, e) {
  return fold(page, e.id, {
    state: 'inactive',
    name: [capital(e.action), h('small', {}, [e.target, e.details.comment].filter(Boolean).join(', '))],
    badges: [h('span', {}, who(e)), h('span', {}, time(e.at))],
    content: () => h('div', { class: 'details' }, facts([
      ['When', time(e.at)],
      ['Who', who(e)],
      e.target && ['What', e.target],
      e.targetId && ['Identifier', e.targetId],
      ...Object.entries(e.details).sort(([a], [b]) => a.localeCompare(b)).map(([name, value]) => [capital(name), isTime(value) ? time(value) : value]),
    ])),
  })
}

export const summary = ({ retention, stored, oldest }) => h('p', { class: 'totals' }, h('span', {}, `What people change is kept for ${duration(retention)}.`),
  !stored && h('span', {}, 'In memory only: a restart clears it.'), oldest && h('span', {}, 'First change: ' + time(oldest)))

// openAudit shows the log of a program in a window. The path is the one of its API.
export function openAudit(path) {
  const totals = h('div'), content = h('div', { class: 'block source' }), more = h('div', { class: 'actions' })
  const failure = h('p', { class: 'notice error', role: 'alert', hidden: true })
  const page = { opened: new Set(), draw }
  let events = [], answer, words = '', action = '', turn = 0, timer
  const actions = select('Action', [['', 'All']], '', value => { action = value; load() })

  function draw() {
    const key = content.contains(document.activeElement) && document.activeElement.dataset.key
    content.replaceChildren(...events.length ? events.map(e => change(page, e)) : [h('p', { class: 'empty' }, words || action ? 'No change matches the filters.' : 'No change yet.')])
    if (key) [...content.querySelectorAll('[data-key]')].find(e => e.dataset.key === key)?.focus({ preventScroll: true })
    totals.replaceChildren(summary(answer))
    more.hidden = !answer.next
  }

  async function load(cursor = '') {
    const mine = ++turn
    const query = new URLSearchParams([['limit', 50], ...words.split(/\s+/).filter(Boolean).map(word => ['word', word])])
    if (action) query.set('action', action)
    if (cursor) query.set('cursor', cursor)
    try {
      const next = await api(path + 'audit?' + query)
      if (mine !== turn) return // Another filter was chosen meanwhile.
      answer = next
      events = cursor ? [...events, ...next.events] : next.events
      const known = [...new Set([...next.actions, ...(action ? [action] : [])])].sort()
      const list = actions.querySelector('select')
      list.replaceChildren(h('option', { value: '' }, 'All'), ...known.map(a => h('option', { value: a }, capital(a))))
      list.value = action
      failure.hidden = true
      draw()
    } catch (e) {
      if (mine !== turn) return
      failure.textContent = e.message
      failure.hidden = false
    }
  }

  more.append(button('Older', () => load(answer.next)))
  more.hidden = true
  dialog('Audit log', () => h('div', { class: 'form audit' },
    h('div', { class: 'row' }, search('Search', 'A person, a comment…', '', value => { words = value.trim(); clearTimeout(timer); timer = setTimeout(load, 300) }), actions),
    failure, totals, content, more))
  load()
}

// auditButton opens it from the header.
export const auditButton = path => h('button', { type: 'button', class: 'icon-button', 'aria-label': 'Audit log', title: 'Audit log', onclick: () => openAudit(path) }, icon('audit'))
