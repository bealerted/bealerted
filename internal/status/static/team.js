// The page of the team: what the customers see, why, and how to correct it.
import { auditButton } from './auditlog.js'
import { api, badge, button, dialog, field, fromField, h, icon, keepFocus, openSettings, selecting, startTheme, time, toField, toast, within } from './lib.js'
import { startLogin } from './login.js'
import { showNavigation } from './navigation.js'

const path = 'api/ba-status/v1/', interval = 5000
const main = document.getElementById('main'), controls = document.getElementById('controls')
const notices = h('div', { role: 'status' }), content = h('div', {}, h('p', { class: 'empty' }, 'Loading…'))
main.replaceChildren(notices, content)

const names = { operational: 'Operational', degraded: 'Degraded', unavailable: 'Unavailable', unknown: 'Unknown' }
const durations = [['30', '30 minutes'], ['60', '1 hour'], ['240', '4 hours'], ['1440', '1 day'], ['date', 'Until a date'], ['', 'Until someone removes it']]
const starts = [['now', 'Now'], ['date', 'A date in the past']]
let data, session
let turn = 0 // Of the last request: an older answer must not replace a newer one.
let asking = false // Whether the last request is still waiting for its answer.

async function send(product, method, body) {
  await api(path + 'corrections/' + product.name, { method, headers: { 'Content-Type': 'application/json' }, body: body && JSON.stringify(body) })
  await refresh()
}

function ask(product) {
  const old = product.correction
  const state = h('select', { value: old?.state ?? 'operational', onchange: update }, Object.entries(names).filter(([key]) => key !== 'unknown').map(([value, text]) => h('option', { value }, text)), h('option', { value: 'computed' }, 'What the alerts told'))
  const begin = h('select', { onchange: update }, starts.map(([value, text]) => h('option', { value }, text)))
  const from = h('input', { type: 'datetime-local', value: toField(new Date(Date.now() - 3600000)), oninput: update })
  const end = h('select', { value: old ? (old.until ? 'date' : '') : '60', onchange: update }, durations.map(([value, text]) => h('option', { value }, text)))
  const date = h('input', { type: 'datetime-local', oninput: update, value: toField(old?.until ? new Date(old.until) : new Date(Date.now() + 3600000)) })
  const comment = h('textarea', { maxlength: 1000 }, old?.comment)
  const dateField = field('End', date), fromFields = field('Start', from), note = h('p', { class: 'note' }), failure = h('p', { class: 'failure', role: 'alert' })
  const submit = h('button', { type: 'submit', class: 'button filled' }, 'Correct the page')
  function update() {
    fromFields.hidden = begin.value !== 'date'
    from.required = !fromFields.hidden
    // Without the correction, the alerts already decide now.
    const only = from.required && end.value === 'date' && fromField(date.value) <= new Date(), told = state.querySelector('option[value=computed]')
    told.disabled = !only
    if (!only && state.value === 'computed') state.value = 'operational'
    note.textContent = only ? 'Only the last days of the product change, not its state now.' : from.required ? 'The last days of the product change too.' : ''
    // Otherwise a forgotten correction would hide the next problems.
    const forever = end.querySelector('option[value=""]')
    forever.disabled = state.value === 'operational'
    if (forever.disabled && end.value === '') end.value = '60'
    dateField.hidden = end.value !== 'date'
    date.required = !dateField.hidden
  }
  update()
  dialog('Correct ' + product.title, box => h('form', {
    class: 'form',
    onsubmit: async e => {
      e.preventDefault()
      submit.disabled = true
      failure.textContent = ''
      try {
        const until = end.value === 'date' ? fromField(date.value) : end.value && new Date(Date.now() + end.value * 60000)
        await send(product, 'PUT', { state: state.value, from: from.required ? fromField(from.value) : undefined, until: until || undefined, comment: comment.value })
        box.close()
        toast('The page is corrected.')
      } catch (e) {
        failure.textContent = e.message
      } finally {
        submit.disabled = false
      }
    },
  }, h('div', { class: 'row' }, field(product.internal ? 'State' : 'The customers see', state), field('From', begin), fromFields, field('For', end), dateField), note, field('Comment, only for the team', comment), failure,
  h('div', { class: 'actions' }, button('Cancel', () => box.close(), 'plain'), submit)))
}

async function remove(product) {
  try {
    await send(product, 'DELETE')
    toast('The alerts decide again.')
  } catch (e) {
    toast(e.message)
  }
}

// Two pages may have the same title.
const titleOf = name => {
  const page = data.pages.find(p => p.name === name)
  return page.name ? `${page.title} (${page.name})` : page.title
}

const linkOf = page => h('a', { href: './' + page.path }, titleOf(page.name))

const pages = () => data.pages.length === 1
  ? h('p', { class: 'note' }, 'What the customers see on ', h('a', { href: './' + data.pages[0].path }, 'the status page'), '. The alerts give the state, unless you correct it.')
  : h('div', {}, h('p', { class: 'note' }, 'Each page has its own customers, who do not know the others. A correction changes all the pages of the product.'),
    h('ul', { class: 'pages' }, data.pages.map(page => h('li', {}, linkOf(page), !page.public && badge('Password'), badge(names[page.state], page.state)))))

const line = product => {
  const { correction, computed, cause } = product
  const told = names[computed].toLowerCase() + (cause ? ` (${cause})` : '')
  return h('section', { class: 'block product' },
    h('div', {}, h('h2', {}, product.title),
      h('p', {}, correction ? `Without the correction: ${told}` : cause ? 'Because of: ' + cause : 'No alert changes its state.'),
      data.pages.length > 1 && !product.internal && h('p', {}, product.pages.length ? 'On ' + product.pages.map(titleOf).join(', ') : 'On no page.'),
      product.internal && h('p', {}, 'The customers do not see it, only its effect on the products that need it.'),
      correction && h('p', {}, `Corrected by ${correction.by}, ${time(correction.at)}, ${correction.until ? 'until ' + time(correction.until) : 'until someone removes it'}`),
      correction?.comment && h('p', {}, correction.comment)),
    product.internal && badge('Internal'), correction && badge('Corrected'), badge(names[product.state], product.state),
    session?.canEdit && h('div', { class: 'actions' },
      correction && button('Remove the correction', () => remove(product)),
      h('button', { type: 'button', class: 'button', 'data-key': 'correct ' + product.name, 'aria-label': (correction ? 'Change the correction of ' : 'Correct ') + product.title, onclick: () => ask(product) }, correction ? 'Change' : 'Correct')))
}

function draw() {
  if (!data) return
  const focus = keepFocus(content)
  content.replaceChildren(h('h1', {}, data.title), pages(), ...data.products.map(line))
  focus()
}

async function refresh() {
  const mine = ++turn
  asking = true
  try {
    const next = await within(signal => api(path + 'team', { signal }))
    if (mine !== turn) return
    notices.replaceChildren()
    if (data && data.version !== next.version) return location.reload()
    if (JSON.stringify(next) === JSON.stringify(data) || data && selecting(content)) return
    data = next
    document.getElementById('version').textContent = 'ba-status ' + data.version
    draw()
  } catch (e) {
    if (mine !== turn) return
    notices.replaceChildren(h('p', { class: 'notice error' }, e.message + (data ? ' What follows may be old.' : '')))
    if (!data) content.replaceChildren()
  } finally {
    if (mine === turn) asking = false
  }
}

async function start() {
  try {
    session = await api(path + 'session')
    showNavigation(path)
    controls.replaceChildren(...[...account(session), session.audit && auditButton(path), h('button', { type: 'button', class: 'icon-button', 'aria-label': 'Settings', onclick: () => openSettings(draw) }, icon('gear'))].filter(Boolean))
    draw()
  } catch { /* refresh tells why. */ }
  await refresh()
}

startTheme()
const account = startLogin(path, start)
start()
// An answer slower than the interval must still count.
setInterval(() => asking || (session ? refresh() : start()), interval)
