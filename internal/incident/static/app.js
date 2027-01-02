import { auditButton } from './auditlog.js'
import { answered, approvalCards, approvalNotices } from './approval.js'
import { annotated, api, badge, button, count, dialog, duration, facts, field, fold, fromAPI, h, icon, keepFocus, labelChips, labelFilter, link, matcherChips, matcherText, openSettings, runbook, search, select, selecting, settings, since, startTheme, svg, time, tip, toast, zone, within, withMatcher } from './lib.js'
import { startLogin } from './login.js'
import { showNavigation } from './navigation.js'
import { silenceForm } from './silenceform.js'

const main = document.getElementById('main'), nav = document.getElementById('nav')
const root = 'api/ba-incident/v1/'
// How often the page asks for the changes, in ms.
const interval = 5000

const levels = ['critical', 'high', 'medium', 'low']
const levelNames = { critical: 'Critical', high: 'High', medium: 'Medium', low: 'Low', '': 'No level' }
const statuses = { investigating: 'Investigating', identified: 'Identified', monitoring: 'Monitoring', resolved: 'Resolved' }
const statusColors = { investigating: 'firing', identified: 'pending', monitoring: 'ok', resolved: 'inactive' }
const statusBadge = status => badge(statuses[status] ?? status, statusColors[status])
const levelBadge = level => badge(levelNames[level] ?? level, 'level-badge ' + (level || 'other'))
const levelClass = level => level || 'other'
const levelOptions = [...levels, ''].map(level => [level, levelNames[level]])
const nameOf = labels => labels.alertname || '(no name)'

const notices = h('div', { role: 'status' }), toolbar = h('div', { class: 'block toolbar' }), content = h('div', {})
main.replaceChildren(notices, toolbar, content)

const page = { opened: new Set(), draw }
const chosen = new Set() // The alerts chosen for an incident.
const frames = new Map() // The incidents that were shown, with the messages not sent yet.
let params, view, id
let state // The alerts and the servers.
let data // What only the view needs.
let text, failedAt, session = {}
let turn = 0 // Of the last request: an older answer must not replace a newer one.
let asking = false // Whether the last request is still waiting for its answer.

const canEdit = () => session.canEdit === true
const get = name => params.get(name) ?? ''
function set(values, reload = false) {
  for (const [name, value] of Object.entries(values)) value ? params.set(name, value) : params.delete(name)
  const query = params.toString()
  history.replaceState(null, '', view.path + (query ? '?' + query : ''))
  if (reload) refresh()
  else draw()
}

// send changes something, and returns the incident.
const send = (method, path, change) => api(root + path, { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(change) })

// show takes the incident that a change returned.
function show(incident) {
  turn++
  if (view === incidentView && incident.id === id) data = { ...incident, actions: data?.actions }
  text = undefined
  draw()
  refresh()
}

// lasted tells how long an incident was open.
const lasted = i => duration((new Date(i.resolvedAt) - new Date(i.createdAt)) / 1000)

// The API writes its errors without a capital.
const sentence = text => text.charAt(0).toUpperCase() + text.slice(1)

// The similar incidents are read again when the alerts change, after a minute, or on another
// page.
const suggestions = new Map()
// suggest returns what an address of the API last answered, or nothing, and draws again once it is
// there. A failure must not look like no similar incident: it is an Error.
function suggest(name, path, alerts) {
  const known = suggestions.get(name), wanted = alerts.join()
  if (known && known.alerts === wanted && Date.now() - known.at < 60000) return known.answer
  const next = { alerts: wanted, at: Date.now(), answer: known?.answer }
  suggestions.set(name, next)
  api(root + path).catch(e => e).then(answer => {
    if (suggestions.get(name) !== next) return
    next.answer = answer
    if (answer instanceof Error) next.at -= 55000 // Try again after 5 s.
    draw()
  })
  return next.answer
}

// reason tells why an incident is similar.
const reason = r => {
  const labels = Object.entries(r.labels).sort(([a], [b]) => a < b ? -1 : 1).map(([name, value]) => `${name}: ${value}`).join(', ')
  return h('li', {}, h('b', {}, r.name), r.same ? ', the same alert' : labels ? `, also with ${labels}` : ', only the name is the same')
}
const similarLine = i => h('div', { class: 'similar ' + levelClass(i.level) },
  h('div', { class: 'meta' }, h('a', { href: '#/incidents/' + i.id }, `#${i.id} ${i.title}`), statusBadge(i.status),
    h('span', {}, i.resolvedAt ? `${time(i.createdAt)}, lasted ${lasted(i)}` : `open for ${since(i.createdAt)}`)),
  h('ul', {}, i.reasons.map(reason)),
  i.lastMessage && h('p', {}, h('b', {}, 'Last message: '), annotated(i.lastMessage)))
const similarList = answer => answer instanceof Error ? h('p', { class: 'failure' }, 'The similar incidents are unknown: ' + answer.message) : (answer ?? []).map(similarLine)

// authorField returns nothing for who is logged in: the server knows the name.
const authorField = () => session.user ? undefined : h('input', { value: settings.get('author', ''), required: true, maxlength: 100, autocomplete: 'name' })
function authorOf(input) {
  if (!input) return ''
  settings.set('author', input.value)
  return input.value
}

// ask opens a form, which stays open with the error if the change is refused.
function ask(title, fields, action, run) {
  const author = authorField(), failure = h('p', { class: 'failure', role: 'alert' })
  const submit = h('button', { type: 'submit', class: 'button filled' }, action)
  dialog(title, box => h('form', {
    class: 'form', oninput: () => { failure.textContent = '' },
    onsubmit: async e => {
      e.preventDefault()
      submit.disabled = true
      failure.textContent = ''
      try {
        const done = await run(authorOf(author))
        box.close()
        done()
      } catch (e) {
        failure.textContent = sentence(e.message)
      } finally {
        submit.disabled = false
      }
    },
  }, fields, author && field('Your name', author), failure, h('div', { class: 'actions' }, button('Cancel', () => box.close(), 'plain'), submit)))
  document.querySelector('dialog .form').querySelector('input, textarea, select, .actions button').focus()
}

// publicFields asks who a message is for and, if it is public, where to send it. It returns its
// elements, and:
// - read(): what to add to the change;
// - title(text): proposes the public title of before, unless one is typed. The one of the team is
//   never proposed: it may tell what the customers must not know;
// - reset(): for the team only again, as each public message is a choice.
function publicFields(changed = () => {}) {
  const who = h('select', { onchange: () => update() }, h('option', { value: '' }, 'The team only'), h('option', { value: 'public' }, 'Everyone (public)'))
  let typed = false, wanted, shown, only
  const receivers = () => only ?? state.receivers
  const title = h('input', { maxlength: 200, autocomplete: 'off', placeholder: 'What the customers can know', oninput: () => { typed = true } })
  const list = h('div', { class: 'receivers', role: 'group', 'aria-label': 'Send to' })
  const more = h('div', { class: 'form public-fields', hidden: true }, field('Title for the public', title), list)
  const boxes = () => [...list.querySelectorAll('input')]
  const chosen = () => who.value === 'public' ? boxes().filter(box => box.checked).map(box => box.value) : []
  function choose() {
    title.required = who.value === 'public'
    changed(chosen().length)
  }
  function update() {
    more.hidden = who.value !== 'public'
    const text = JSON.stringify(receivers())
    if (text !== shown) { // Nobody loses a choice because a server stops.
      const unchecked = new Set(boxes().filter(box => !box.checked).map(box => box.value))
      list.replaceChildren(h('b', {}, receivers().length ? 'Send to' : 'The configuration has no public_receivers: the message is not sent. ba-status shows it, if it reads this ba-incident.'), ...receivers().map(r => {
        const box = h('input', { type: 'checkbox', value: r.name, onchange: choose })
        box.checked = !unchecked.has(r.name)
        return h('label', {}, box, h('span', {}, r.name, r.problem && h('small', { class: 'failure' }, ' ' + r.problem)))
      }))
      shown = text
    }
    choose()
  }
  update()
  return {
    who, more, update,
    only(list) { only = list; who.value = 'public'; update() },
    read: () => who.value === 'public' ? { public: true, publicTitle: title.value, destinations: chosen() } : { public: false },
    title(text) { if (!typed && text !== wanted) title.value = wanted = text },
    reset() { who.value = ''; typed = false; wanted = undefined; update() },
  }
}
const addText = n => n ? `Add and send to ${count(n, 'receiver')}` : 'Add'

function askIncident(alerts) {
  const names = [...new Set(alerts.map(a => nameOf(a.labels)))]
  const similar = h('div', { class: 'similars' })
  if (alerts.length) {
    api(root + 'similar?' + new URLSearchParams(alerts.map(a => ['alert', a.id]))).catch(e => e).then(answer => {
      const list = [similarList(answer)].flat()
      if (list.length) similar.replaceChildren(h('b', {}, 'Similar incidents'), ...list)
      for (const link of similar.querySelectorAll('a')) { // Keep what is typed here.
        link.target = '_blank'
        link.rel = 'noopener'
      }
    })
  }
  const title = h('input', { required: true, maxlength: 200, autocomplete: 'off', value: names.length === 1 && alerts[0].annotations.summary && alerts.length === 1 ? alerts[0].annotations.summary.slice(0, 200) : names.slice(0, 3).join(', ').slice(0, 200) })
  const level = h('select', { value: levels.find(one => alerts.some(a => a.level === one)) ?? '' }, levelOptions.map(([key, name]) => h('option', { value: key }, name)))
  const message = h('textarea', { maxlength: 20000 }), open = publicFields(n => {
    const submit = document.querySelector('dialog button[type=submit]')
    if (submit) submit.textContent = n ? `Create and send to ${count(n, 'receiver')}` : 'Create'
  })
  ask('New incident', [
    field('Title', title), field('Level', level), field('First message (optional)', message), field('For', open.who), open.more,
    alerts.length > 0 && h('div', {}, h('b', {}, count(alerts.length, 'alert')), chosenList(alerts)), similar,
  ], 'Create', async author => {
    const made = await send('POST', 'incidents', { title: title.value, level: level.value, text: message.value, ...open.read(), alerts: alerts.map(a => a.id), author })
    return () => {
      chosen.clear()
      toast(`The incident #${made.id} is created.`)
      location.hash = '#/incidents/' + made.id
    }
  })
}

const chosenList = alerts => h('ul', { class: 'chosen' }, alerts.slice(0, 8).map(a => h('li', {}, a.annotations.summary || nameOf(a.labels))), alerts.length > 8 && h('li', {}, `and ${alerts.length - 8} more`))

async function askAdd(alerts) {
  let open
  try {
    open = (await api(root + 'incidents')).incidents
    const to = Number(get('to'))
    if (to && !open.some(i => i.id === to)) open.push(await api(root + 'incidents/' + to)) // An old one.
  } catch (e) {
    return toast(e.message)
  }
  if (!open.length) return toast('No incident is open: create one.')
  const into = h('select', { value: get('to') || String(open[0].id) }, open.map(i => h('option', { value: i.id }, `#${i.id} ${i.title}`)))
  ask('Add to an incident', [field('Incident', into), h('div', {}, h('b', {}, count(alerts.length, 'alert')), chosenList(alerts))], 'Add', async author => {
    const changed = await send('POST', `incidents/${into.value}/alerts`, { alerts: alerts.map(a => a.id), author })
    return () => {
      chosen.clear()
      toast(`Added to the incident #${changed.id}.`)
      location.hash = '#/incidents/' + changed.id
    }
  })
}

// The incidents

const isResolved = () => get('state') === 'resolved'
const incidentsView = {
  title: 'Incidents', path: '#/',
  load: signal => api(root + 'incidents?' + new URLSearchParams({ resolved: isResolved(), search: get('search'), before: get('before') || 0 }), { signal }),
  toolbar: () => [
    select('State', [['', 'Open'], ['resolved', 'Resolved']], isResolved() ? 'resolved' : '', v => set({ state: v, before: '' }, true)),
    search('Search', 'Words of the title, or #12', get('search'), v => { set({ search: v, before: '' }); clearTimeout(page.typing); page.typing = setTimeout(refresh, 250) }),
    canEdit() && button('New incident', () => askIncident([]), 'filled', 'plus'),
  ],
  draw() {
    const { incidents, more } = data
    return [
      incidents.length === 0 && h('p', { class: 'block empty' }, get('search') || get('before') ? 'No incident matches.' : isResolved() ? 'No resolved incident.' : 'No open incident.'),
      h('ul', { class: 'rows' }, incidents.map(i => h('li', { class: 'block ' + levelClass(i.level) }, h('a', { class: 'line', href: '#/incidents/' + i.id, 'data-key': 'incident ' + i.id },
        h('span', { class: 'name' }, h('b', {}, `#${i.id} ${i.title}`),
          h('small', {}, `Opened by ${i.createdBy}, ${time(i.createdAt)}. `, i.resolvedAt ? `Lasted ${lasted(i)}.` : `Last change ${since(i.updatedAt)} ago.`)),
        i.alertCount > 0 && h('span', {}, i.firingCount ? `${i.firingCount} of ${count(i.alertCount, 'alert')} firing` : `${count(i.alertCount, 'alert')}, all over`),
        i.openTasks > 0 && h('span', {}, `${i.openTasks} to do`), i.reviewed && badge('Reviewed', 'ok'), levelBadge(i.level), statusBadge(i.status))))),
      (more || get('before')) && h('div', { class: 'pager' },
        get('before') && button('First page', () => set({ before: '' }, true)),
        more && button('Older', () => { set({ before: String(incidents.at(-1).id) }, true); scrollTo(0, 0) })),
    ]
  },
}

// The alerts

const alertsView = {
  title: 'Alerts', path: '#/alerts', load: () => undefined,
  toolbar: () => [
    select('Show', [['', 'Without an incident'], ['all', 'All']], get('show'), v => set({ show: v })),
    search('Filter', 'team="db", severity=~"page|high" or any text', get('filter'), v => set({ filter: v })),
  ],
  draw() {
    const matches = labelFilter(get('filter'))
    const list = state.alerts.filter(a => (get('show') === 'all' || !a.incident) && matches(a.labels, ...Object.values(a.annotations)))
    const free = list.filter(a => !a.incident)
    for (const key of chosen) if (!state.alerts.some(a => a.id === key && !a.incident)) chosen.delete(key)
    const selected = state.alerts.filter(a => chosen.has(a.id))
    const everything = h('input', {
      type: 'checkbox', 'data-key': 'everything',
      onchange: e => { free.forEach(a => e.target.checked ? chosen.add(a.id) : chosen.delete(a.id)); draw() },
    })
    const shown = free.filter(a => chosen.has(a.id)).length
    everything.checked = shown > 0 && shown === free.length
    everything.indeterminate = shown > 0 && shown < free.length
    const similar = free.length ? suggest('alerts', 'alerts/similar', state.alerts.filter(a => !a.incident).map(a => a.id)) : undefined
    const complete = state.servers.every(s => s.state === 'up')
    return [
      similar instanceof Error && similarList(similar),
      canEdit() && (free.length > 0 || selected.length > 0) && h('div', { class: 'block selection' },
        h('label', {}, everything, selected.length ? count(selected.length, 'alert') + ' chosen' : 'Choose the alerts of an incident'),
        ...[button('Create an incident', () => askIncident(selected), 'filled', 'plus'), button(get('to') ? `Add to #${get('to')}` : 'Add to an incident', () => askAdd(selected))].map(b => { b.disabled = !selected.length; return b })),
      list.length === 0 && h('p', { class: 'block empty' }, !complete ? 'No known alert, but some servers do not answer.' : !state.alerts.length ? 'No alert. All is well.' : get('filter') ? 'No alert matches the filter.' : 'All the alerts are in an incident.'),
      h('ul', { class: 'rows' }, list.map(a => h('li', { class: 'block ' + levelClass(a.level) }, h('div', { class: 'alert-row' },
        canEdit() && !a.incident && h('label', {}, checkbox(a)),
        alertLine(a, [a.outdated && badge('outdated', 'pending'), a.state !== 'firing' && badge(a.state), a.incident > 0 && badge('#' + a.incident), !a.incident && similar?.[a.id] && badge('Like #' + similar[a.id].id, 'ok')],
          a.incident > 0 ? h('div', { class: 'actions' }, h('a', { class: 'button', href: '#/incidents/' + a.incident }, `Open the incident #${a.incident}`)) : similar?.[a.id] && similarLine(similar[a.id]), a.servers.map(s => s.name)))))),
    ]
  },
}

function checkbox(a) {
  const input = h('input', { type: 'checkbox', 'data-key': 'choose ' + a.id, 'aria-label': 'Choose ' + (a.annotations.summary || nameOf(a.labels)), onchange: e => { e.target.checked ? chosen.add(a.id) : chosen.delete(a.id); draw() } })
  input.checked = chosen.has(a.id)
  return input
}

function addFilter(name, value) {
  if (view === alertsView) { set({ filter: withMatcher(get('filter'), name, value) }); drawToolbar() }
}

const alertLine = (a, badges, more, servers) => fold(page, 'alert ' + a.id, {
  state: levelClass(a.level),
  name: [a.annotations.summary || nameOf(a.labels), a.annotations.summary && h('small', {}, nameOf(a.labels))],
  badges: [...badges, a.level && levelBadge(a.level), !a.endsAt && h('span', { title: time(a.startsAt) }, since(a.startsAt))],
  content: () => h('div', { class: 'details' }, h('div', { class: 'actions' }, runbook(a.annotations)), more, facts([
    ['Active since', time(a.startsAt)],
    a.endsAt && ['Over since', time(a.endsAt)],
    ['Labels', labelChips(a.labels, view === alertsView ? addFilter : undefined)],
    ...Object.entries(a.annotations).map(([name, value]) => [name, annotated(value)]),
    [servers.length > 1 ? 'Servers' : 'Server', servers.join(', ')],
    a.link && ['Source', link(a.link)],
  ])),
})

// The maintenances

const maintenanceStates = { planned: ['Planned', 'pending'], active: ['In progress', 'ok'], over: ['Over', 'inactive'], canceled: ['Canceled', 'inactive'] }
// What the silence of a server tells, if it is not only there as expected.
const silenceStates = { setting: ['Not muted yet on', 'pending'], ended: ['No longer muted on', 'firing'], removing: ['Still muted on', 'pending'], missed: ['Was not muted on', 'firing'] }
const isPast = () => get('state') === 'past'
const maintenancesView = {
  title: 'Maintenances', path: '#/maintenances',
  load: signal => api(root + 'maintenances?' + new URLSearchParams({ past: isPast(), before: get('before') || 0 }), { signal }),
  toolbar: () => [
    select('State', [['', 'Planned and in progress'], ['past', 'Past']], get('state'), v => set({ state: v, before: '' }, true)),
    canEdit() && button('Plan a maintenance', () => askMaintenance(), 'filled', 'plus'),
  ],
  draw() {
    const { maintenances, more } = data
    return [
      maintenances.length === 0 && h('p', { class: 'block empty' }, isPast() ? 'No past maintenance.' : 'No planned maintenance.'),
      h('ul', { class: 'rows' }, maintenances.map(m => h('li', { class: 'block maintenance ' + m.state }, maintenanceLine(m)))),
      (more || get('before')) && h('div', { class: 'pager' },
        get('before') && button('First page', () => set({ before: '' }, true)),
        more && button('Older', () => { set({ before: String(maintenances.at(-1).id) }, true); scrollTo(0, 0) })),
    ]
  },
}

function maintenanceLine(m) {
  const [state, color] = maintenanceStates[m.state], open = m.state === 'planned' || m.state === 'active'
  const problems = m.silences.filter(s => silenceStates[s.state])
  return fold(page, 'maintenance ' + m.id, {
    name: [h('b', {}, `#${m.id} ${m.title}`), h('small', {}, `${time(m.startsAt)} to ${time(m.endsAt)} (${duration((new Date(m.endsAt) - new Date(m.startsAt)) / 1000)})`)],
    badges: [...problems.map(s => badge(`${silenceStates[s.state][0]} ${s.server}`, s.error ? 'firing' : silenceStates[s.state][1])), badge(state, color)],
    content: () => h('div', { class: 'details' },
      canEdit() && open && h('div', { class: 'actions' },
        problems.some(s => s.state === 'ended') && button('Mute again', () => act(m, 'mute', 'Mute again?', `Someone ended the silence on ${problems.filter(s => s.state === 'ended').map(s => s.server).join(', ')}. It will be created again.`, 'Mute again')),
        button('Edit', () => askMaintenance(m)),
        m.state === 'active' ? button('End now', () => act(m, 'end', 'End the maintenance?', 'Its alerts will be notified again.', 'End now'), 'danger')
          : button('Cancel it', () => act(m, 'end', 'Cancel the maintenance?', 'Its silences will be removed.', 'Cancel it'), 'danger')),
      problems.filter(s => s.error).map(s => h('p', { class: 'failure' }, `${s.server}: ${s.error}`)),
      facts([
        m.text && ['Description', h('span', { class: 'description' }, annotated(m.text))],
        m.publicTitle && ['For the customers', h('span', { class: 'description' }, [m.publicTitle, m.publicText].filter(Boolean).join('\n'))],
        ['Muted alerts', matcherChips(m.matchers.map(fromAPI))],
        ['On', m.silences.map(s => s.server).join(', ')],
        ['Planned by', `${m.createdBy}, ${time(m.createdAt)}`],
        m.updatedAt !== m.createdAt && ['Last change by', `${m.updatedBy}, ${time(m.updatedAt)}`],
      ])),
  })
}

const act = (m, path, title, text, action) => ask(title, [h('p', {}, text)], action, async author => {
  await send('POST', `maintenances/${m.id}/${path}`, { author })
  return refresh
})

function previewAlerts(matchers) {
  let alerts
  try {
    const matches = labelFilter(matchers.map(matcherText).join(', '))
    alerts = state.alerts.filter(a => matches(a.labels))
  } catch (e) {
    return h('p', { class: 'failure' }, e.message)
  }
  return h('div', { 'aria-live': 'polite' }, h('b', {}, `${count(alerts.length, 'current alert')} ${alerts.length === 1 ? 'matches' : 'match'}`), chosenList(alerts))
}

function askMaintenance(m) {
  const title = h('input', { value: m?.title ?? '', required: true, maxlength: 200, autocomplete: 'off' })
  const known = m?.silences.map(s => s.server) ?? []
  // A server that is no longer in the configuration cannot be asked anything.
  const names = state.servers.filter(s => s.canSilence || s.state !== 'up' || known.includes(s.name)).map(s => s.name)
  const boxes = names.map(name => h('input', { type: 'checkbox', value: name, checked: !m || known.includes(name) }))
  const publicTitle = h('input', { value: m?.publicTitle ?? '', maxlength: 200, autocomplete: 'off', placeholder: 'Nothing: they do not see it', oninput: () => { publicField.hidden = !publicTitle.value.trim() } })
  const publicText = h('textarea', { maxlength: 20000 }, m?.publicText), publicField = field('Text for the customers (optional)', publicText)
  publicField.hidden = !m?.publicTitle
  silenceForm(m ? { id: m.id, startsAt: m.startsAt, endsAt: m.endsAt, comment: m.text, matchers: m.matchers.map(fromAPI) } : {}, {
    author: session.user, preview: previewAlerts, before: field('Title', title),
    extra: [h('fieldset', {}, h('legend', {}, 'Servers'), h('div', { class: 'targets' }, boxes.map(box => h('label', {}, box, box.value)))),
      h('fieldset', {}, h('legend', {}, 'On ba-status'), h('div', { class: 'form public-fields' }, field('Title for the customers (optional)', publicTitle), publicField))],
    texts: {
      create: 'Plan a maintenance', edit: 'Edit the maintenance', comment: 'Description (optional)', author: 'Your name',
      created: 'The maintenance is planned.', changed: 'The maintenance is changed.',
    },
    async save({ matchers, startsAt, endsAt, createdBy, comment }) {
      const servers = boxes.filter(box => box.checked).map(box => box.value)
      try {
        await send(m ? 'PUT' : 'POST', 'maintenances' + (m ? '/' + m.id : ''), { title: title.value, text: comment, publicTitle: publicTitle.value, publicText: publicField.hidden ? '' : publicText.value, matchers, startsAt, endsAt, servers, author: createdBy, updatedAt: m?.updatedAt })
      } catch (e) {
        throw new Error(sentence(e.message))
      }
      refresh()
    },
  })
  title.focus()
}

// What to do next

const taskStates = { open: ['To do', 'pending'], done: ['Done', 'inactive'], dropped: ['Dropped', ''] }
// day writes a date without a time: it is the same one in all the time zones.
const day = due => new Intl.DateTimeFormat('en-GB', { day: '2-digit', month: 'short', year: 'numeric', timeZone: 'UTC' }).format(new Date(due + 'T00:00:00Z'))
const isClosed = () => get('state') === 'closed'
const tasksView = {
  title: 'To do', path: '#/tasks',
  load: signal => api(root + 'tasks?' + new URLSearchParams({ state: isClosed() ? 'closed' : 'open', person: get('person'), before: get('before') || 0 }), { signal }),
  toolbar: () => [
    select('State', [['', 'To do'], ['closed', 'Done or dropped']], get('state'), v => set({ state: v, before: '' }, true)),
    select('Person', ['', ...new Set([...data?.people ?? [], get('person')].filter(Boolean))].map(name => [name, name || 'Everyone']), get('person'), v => set({ person: v, before: '' }, true)),
  ],
  draw() {
    const { tasks, more, people, reminders } = data, late = tasks.filter(t => t.late).length
    if (people.join() !== tasksView.people) { // The choices of the toolbar.
      tasksView.people = people.join()
      if (!toolbar.contains(document.activeElement)) drawToolbar()
      else tasksView.people = undefined // Not while someone uses it: the next time.
    }
    return [
      reminders.filter(r => r.error).map(r => h('p', { class: 'notice error' }, h('b', {}, `${r.name} does not receive the reminders. `), h('span', { class: 'cause' }, r.error))),
      tasks.length === 0 ? h('p', { class: 'block empty' }, get('person') || get('before') ? 'Nothing matches.' : isClosed() ? 'Nothing is done yet.' : 'Nothing to do. What to do next is added in an incident.')
        : !isClosed() && h('p', { class: 'block tasks-count' }, `${more ? 'The first ' : ''}${tasks.length} to do, ${late} late`),
      h('ul', { class: 'rows' }, tasks.map(t => h('li', { class: 'block task-row' + (t.late ? ' late' : '') }, taskLine(t, true)))),
      isClosed() && (more || get('before')) && h('div', { class: 'pager' },
        get('before') && button('First page', () => set({ before: '' }, true)),
        more && button('Older', () => { set({ before: String(tasks.at(-1).id) }, true); scrollTo(0, 0) })),
    ]
  },
}

const taskLine = (t, all) => {
  const act = (text, run, className = 'plain') => {
    const one = button(text, run, className)
    one.setAttribute('aria-label', `${text}: ${t.title}`)
    one.dataset.key = `${text} ${t.id}`
    return one
  }
  return h('div', { class: 'task ' + t.state + (t.late ? ' late' : '') },
    h('div', { class: 'task-text' }, h('b', {}, annotated(t.title)),
      h('small', {}, h('b', {}, t.person), `, by ${day(t.due)}`, t.closedAt && `. ${taskStates[t.state][0]} ${time(t.closedAt)}, by ${t.updatedBy}`,
        all && ['. After ', h('a', { href: '#/incidents/' + t.incident }, `#${t.incident} ${t.incidentTitle}`)])),
    badge(...t.late ? ['Late', 'firing'] : taskStates[t.state]),
    canEdit() && h('div', { class: 'actions' }, t.state === 'open' && act('Done', () => finish(t)), act('Edit', () => askTask(t.incident, t))))
}

const taskOf = t => ({ title: t.title, person: t.person, due: t.due, state: t.state, version: t.version })
async function finish(t) {
  const save = author => send('PUT', 'tasks/' + t.id, { ...taskOf(t), state: 'done', author })
  if (!session.user) return ask('Is it done?', [h('p', {}, t.title)], 'Done', async author => { await save(author); return refresh })
  try {
    await save('')
    toast('Done: ' + t.title)
  } catch (e) {
    toast(sentence(e.message))
  }
  refresh()
}

function askTask(incident, t) {
  const title = h('input', { value: t?.title ?? '', required: true, maxlength: 200, autocomplete: 'off' })
  const names = h('datalist', { id: 'people' })
  api(root + 'tasks').then(list => names.replaceChildren(...list.people.map(name => h('option', { value: name }))), () => {}) // Only a help.
  const person = h('input', { value: t?.person ?? session.user ?? settings.get('author', ''), required: true, maxlength: 100, autocomplete: 'off', list: 'people' })
  const due = h('input', { type: 'date', value: t?.due ?? '', required: true, min: '2000-01-01', max: '2200-12-31' })
  const state = t && h('select', { value: t.state }, Object.entries(taskStates).map(([key, [name]]) => h('option', { value: key }, name)))
  ask(t ? 'Edit what to do' : 'What to do next', [field('What to do', title), field('Person', person), names, field('By', due), state && field('State', state)], t ? 'Save' : 'Add', async author => {
    const change = { title: title.value, person: person.value, due: due.value, author }
    await (t ? send('PUT', 'tasks/' + t.id, { ...change, state: state.value, version: t.version }) : send('POST', `incidents/${incident}/tasks`, change))
    return refresh
  })
}

const tasksOf = i => [
  h('div', { class: 'card-head' }, h('h2', {}, 'What to do next'), canEdit() && button('Add', () => askTask(i.id), '', 'plus')),
  i.tasks?.length ? i.tasks.map(t => taskLine(t)) : h('p', { class: 'cause' }, 'Nothing yet.'),
].flat()

// The statistics

const periods = [['', 'Last 30 days'], ['90', 'Last 90 days'], ['365', 'Last 12 months'], ['dates', 'Other dates']]
const today = () => new Intl.DateTimeFormat('en-CA', { year: 'numeric', month: '2-digit', day: '2-digit', timeZone: zone() }).format()
const daysBefore = (date, days) => new Date(Date.parse(date + 'T00:00Z') - days * 86400000).toISOString().slice(0, 10)
// periodOf returns the days that the address asks for.
function periodOf() {
  const to = today()
  if (get('period') === 'dates') return { from: get('from') || daysBefore(to, 29), to: get('to') || to }
  return { from: daysBefore(to, (Number(get('period')) || 30) - 1), to }
}
let counted // The last statistics. They are read again after a minute, or for another period.
const statisticsView = {
  title: 'Statistics', path: '#/statistics',
  async load(signal) {
    const query = String(new URLSearchParams({ ...periodOf(), zone: zone() }))
    if (counted?.query !== query || Date.now() - counted.at > 60000) counted = { query, at: Date.now(), answer: await api(root + 'statistics?' + query, { signal }) }
    return counted.answer
  },
  toolbar() {
    const { from, to } = periodOf()
    const inputs = Object.entries({ from, to }).map(([name, value]) => h('input', { type: 'date', required: true, name, value, min: '2000-01-01', max: '2200-12-31', onchange: () => {
      // While someone types a year, the date is not the one that they want.
      if (inputs.every(input => input.checkValidity()) && inputs[0].value <= inputs[1].value) set({ from: inputs[0].value, to: inputs[1].value }, true)
    } }))
    return [
      select('Period', periods, periods.some(([key]) => key === get('period')) ? get('period') : '', period => {
        set({ period, ...(period === 'dates' ? { from, to } : { from: '', to: '' }) }, true)
        drawToolbar()
        toolbar.querySelector('select').focus()
      }),
      ...get('period') === 'dates' ? [field('From', inputs[0]), field('To', inputs[1])] : [],
    ]
  },
  draw() {
    const s = data, before = s.previous
    const than = text => before && `${text} in ${s.days === 1 ? 'the day' : `the ${s.days} days`} before`
    const figure = (label, value, ...notes) => h('div', { class: 'figure' }, h('span', {}, label), h('strong', {}, value), notes.filter(Boolean).map(note => h('small', {}, note)))
    const measure = (label, name, of) => figure(label, s[name].count ? duration(s[name].median) : '–', `Median of ${count(s[name].count, 'incident')}${of}`, before?.[name].count > 0 && than(duration(before[name].median)))
    return [
      h('div', { class: 'block figures' },
        figure('Incidents', String(s.incidents), than(before?.incidents)),
        figure('Still open', String(s.open), 'of these incidents'),
        measure('Duration', 'duration', ''),
        measure('Until the cause is known', 'identified', '')),
      s.incidents === 0 ? h('p', { class: 'block empty' }, 'No incident was opened during this period.') : [
        h('section', { class: 'block card' }, h('h2', {}, `Incidents by ${s.step}`), columns(s)),
        h('div', { class: 'charts' }, recurring(s), h('section', { class: 'block card' }, h('h2', {}, 'By level'), h('div', { class: 'scroll' }, h('table', {},
          h('thead', {}, h('tr', {}, h('th', {}, 'Level'), ['Incidents', 'Median duration', 'Longest'].map(name => h('th', { class: 'number' }, name)))),
          h('tbody', {}, s.levels.filter(l => l.incidents).map(l => h('tr', {}, h('td', {}, levelBadge(l.level)), h('td', { class: 'number' }, String(l.incidents)),
            ['median', 'longest'].map(name => h('td', { class: 'number' }, l.duration.count ? duration(l.duration[name]) : '–')))))))
        , s.longest.length > 0 && [h('h2', { class: 'next' }, 'The longest incidents'), h('ol', { class: 'longest' }, s.longest.map(i => h('li', {}, h('a', { href: '#/incidents/' + i.id }, `#${i.id} ${i.title}`), ` ${duration(i.duration)}`)))])),
      ],
      h('p', { class: 'statistics-note' }, 'The incidents opened during the period. The incidents that were already over when someone wrote them have no duration.'),
    ]
  },
}

// recurring shows the alerts that are in the most incidents.
function recurring(s) {
  const most = s.alerts[0]?.incidents
  return h('section', { class: 'block card bars recurring' }, h('h2', {}, 'The alerts of the most incidents'),
    s.alerts.length ? h('ul', {}, s.alerts.map(a => {
      const bar = h('i', { class: 'bar' })
      bar.style.width = 100 * a.incidents / most + '%'
      return h('li', {}, h('span', { class: 'bar-name', title: a.name }, a.name), h('div', {}, h('span', { class: 'track' }, bar, h('b', {}, String(a.incidents))),
        h('small', {}, count(a.alerts, 'alert') + ', in ', a.last.map((id, i) => [i > 0 && ', ', h('a', { href: '#/incidents/' + id }, '#' + id)]), a.incidents > a.last.length && ` and ${a.incidents - a.last.length} more`)))
    })) : h('p', { class: 'note' }, 'These incidents have no alert.'),
    s.alertNames > s.alerts.length && h('p', { class: 'note' }, `The first ${s.alerts.length} of ${s.alertNames}.`))
}

// columns draws the number of incidents of each day, week or month.
function columns(s) {
  const width = 760, height = 200, left = 30, top = 10, bottom = 24, n = s.parts.length
  const most = Math.max(...s.parts.map(p => p.incidents))
  const step = [1, 2, 5].flatMap((_, i, list) => [1, 10, 100, 1000, 10000].map(power => list[i] * power)).sort((a, b) => a - b).find(one => most / one <= 4)
  const highest = Math.ceil(most / step) * step, pitch = (width - left) / n, y = v => top + (height - top - bottom) * (1 - v / highest)
  const text = (from, options) => new Intl.DateTimeFormat('en-GB', { ...options, timeZone: 'UTC' }).format(new Date(from + 'T12:00Z'))
  const short = s.step === 'month' ? { month: 'short', year: '2-digit' } : { day: 'numeric', month: 'short' }
  const long = from => s.step === 'month' ? text(from, { month: 'long', year: 'numeric' }) : (s.step === 'week' ? 'Week from ' : '') + text(from, { weekday: 'short', day: 'numeric', month: 'long', year: 'numeric' })
  const every = Math.ceil(n / Math.min(10, n))
  const parts = s.parts.map((p, i) => {
    const x = left + i * pitch, wide = Math.min(pitch - 2, 36), from = x + (pitch - wide) / 2, up = y(p.incidents), round = Math.min(4, wide / 2, y(0) - up)
    return tip(svg('g', { class: 'column', tabindex: i === n - 1 ? 0 : -1, role: 'img', 'data-key': 'part ' + p.from },
      svg('rect', { class: 'room', x, y: top, width: pitch, height: height - top - bottom }),
      p.incidents > 0 && svg('path', { class: 'series-1', d: `M${from} ${y(0)}V${up + round}q0 ${-round} ${round} ${-round}H${from + wide - round}q${round} 0 ${round} ${round}V${y(0)}Z` })),
    count(p.incidents, 'incident'), long(p.from))
  })
  const move = e => { // One stop for the keyboard, then the arrows.
    const i = parts.indexOf(document.activeElement), next = { ArrowLeft: i - 1, ArrowRight: i + 1, Home: 0, End: n - 1 }[e.key]
    if (i < 0 || !parts[next]) return
    e.preventDefault()
    parts[i].setAttribute('tabindex', -1)
    parts[next].setAttribute('tabindex', 0)
    parts[next].focus()
  }
  return h('div', { class: 'scroll' }, svg('svg', { class: 'chart graph-chart', viewBox: `0 0 ${width} ${height}`, role: 'group', 'aria-label': `Incidents by ${s.step}`, onkeydown: move },
    Array.from({ length: highest / step + 1 }, (_, i) => [svg('path', { class: 'rule', d: `M${left} ${y(i * step)}H${width}` }), svg('text', { x: left - 8, y: y(i * step) + 4, 'text-anchor': 'end' }, String(i * step))]),
    s.parts.map((p, i) => i % every === 0 && svg('text', { x: left + (i + 0.5) * pitch, y: height - 7, 'text-anchor': 'middle' }, text(p.from, short))), parts))
}

// The backups

const placeNames = { directory: 'Directory', s3: 'S3' }
const size = bytes => bytes < 1e6 ? `${Math.max(1, Math.round(bytes / 1e3))} kB` : bytes < 1e9 ? `${(bytes / 1e6).toFixed(1)} MB` : `${(bytes / 1e9).toFixed(1)} GB`
const backupsView = {
  title: 'Backups', path: '#/backups', load: signal => api(root + 'backups', { signal }),
  toolbar: () => [
    canEdit() && button('Back up now', () => ask('Back up now?', [h('p', {}, 'The database is copied to all the destinations.')], 'Back up now', async author => {
      await send('POST', 'backups', { author })
      return refresh
    }), 'filled'),
  ],
  draw: () => [
    h('p', { class: 'block backup-next' }, data.running ? 'A backup is in progress…' : `Next backup: ${time(data.next)}.`),
    data.places.map(p => h('section', { class: 'block backup' + (p.error ? ' failing' : '') },
      h('div', { class: 'card-head' }, h('h2', {}, placeNames[p.name] ?? p.name), badge(p.error ? 'Failing' : p.lastSuccess ? 'Ok' : 'No backup yet', p.error ? 'firing' : p.lastSuccess ? 'ok' : 'pending')),
      p.error && h('p', { class: 'failure' }, `Since ${time(p.failedAt)}: ${p.error}`),
      p.lastSuccess && h('p', {}, `Last backup ${since(p.lastSuccess)} ago.`),
      p.warning && h('p', { class: 'notice' }, sentence(p.warning)),
      p.backups?.length > 0 && h('details', { ontoggle: e => { e.target.open ? page.opened.add('place ' + p.name) : page.opened.delete('place ' + p.name) }, open: page.opened.has('place ' + p.name) },
        h('summary', { 'data-key': 'place ' + p.name }, count(p.backups.length, 'backup')),
        h('ul', { class: 'files' }, p.backups.map(b => h('li', {}, h('code', {}, b.name), ` ${size(b.size)}`)))))),
  ],
}

// An incident

const incidentView = {
  title: 'Incident',
  load: async signal => {
    const [incident, actions] = await Promise.all(['', '/actions'].map(path => api(root + 'incidents/' + id + path, { signal })))
    return { ...incident, actions }
  },
  toolbar: () => [],
  draw() {
    const i = data, alerts = i.alerts ?? []
    const uncertain = alerts.some(a => !a.endsAt && a.servers.some(name => state.servers.some(s => s.name === name && s.state !== 'up')))
    const { shell, parts } = frame(i)
    parts.head.replaceChildren(
      h('section', { class: 'block incident-head ' + levelClass(i.level) },
        h('div', { class: 'title' }, h('h1', {}, h('span', {}, `#${i.id} `), i.title),
          (i.reviewed || i.status === 'resolved') && h('a', { class: 'button', href: `#/incidents/${i.id}/review` }, i.reviewed || !canEdit() ? 'Review' : 'Write the review'), canEdit() && button('Edit', () => askEdit(i))),
        h('div', { class: 'meta' }, statusBadge(i.status), levelBadge(i.level), h('span', {}, `Opened by ${i.createdBy}, ${time(i.createdAt)}`),
          h('span', {}, i.resolvedAt ? `Resolved ${time(i.resolvedAt)}, after ${lasted(i)}` : `Open for ${since(i.createdAt)}`))),
      i.status !== 'resolved' && i.alertCount > 0 && i.firingCount === 0 ? h('p', { class: 'notice' }, 'All its alerts are over. If the problem is solved, change the status to Resolved.') : '')
    parts.actions.replaceChildren(actionsOf(i) || '')
    parts.side.replaceChildren(
      h('div', { class: 'card-head' }, h('h2', {}, alerts.length ? `${count(alerts.length, 'alert')}, ${i.firingCount} firing${uncertain ? ' when their server last answered' : ''}` : 'No alert'),
        canEdit() && i.status !== 'resolved' && h('a', { class: 'button', href: '#/alerts?to=' + i.id }, icon('plus'), 'Add alerts') || ''),
      ...alerts.map(a => alertLine(a, [badge(a.endsAt ? 'over' : 'firing', a.endsAt ? 'inactive' : 'firing')],
        canEdit() && h('div', { class: 'actions' }, button('Remove from the incident', () => remove(i, a), 'danger')), a.servers)))
    parts.tasks.replaceChildren(...tasksOf(i))
    parts.issues.hidden = !i.issues && !(canEdit() && state.trackers.length)
    parts.issues.replaceChildren(...issuesOf(i))
    const similar = [alerts.length ? similarList(suggest('incident ' + i.id, `incidents/${i.id}/similar`, alerts.map(a => a.id))) : []].flat()
    parts.similar.hidden = !similar.length
    parts.similar.replaceChildren(h('div', { class: 'card-head' }, h('h2', {}, 'Similar incidents')), ...similar)
    parts.log.replaceChildren(...[...i.entries].reverse().map(e => entry(i, e)))
    return [shell]
  },
}

// actionsOf shows the runs of ba-action that wait, and are about alerts like those of the incident.
const actionsOf = i => i.actions && approvalCards({
  ...i.actions, canApprove: canEdit(), user: session?.user,
  more: one => [h('p', {}, 'Like the alerts of this incident:'), h('ul', {}, one.common.map(reason))],
  answer: async (one, approve) => {
    try {
      const changed = await send('POST', `incidents/${i.id}/actions`, { server: one.server, id: one.id, approve })
      const partly = approve && one.needed > 1
      toast(partly ? `Your approval of ${one.title} is given.` : answered(one.title, approve, 0))
      if (partly) refresh() // Others must maybe agree too.
      else if (view === incidentView && data?.id === i.id) data.actions = { ...data.actions, waiting: data.actions.waiting.filter(a => a.id !== one.id) }
      show(changed)
    } catch (e) {
      toast(sentence(e.message))
      refresh()
    }
  },
})

const events = { 'issue-created': 'created an issue', 'issue-unknown': 'tried to create an issue, and nobody knows if it exists', reviewed: 'wrote the review', 'task-added': 'added something to do', 'task-done': 'did', 'task-dropped': 'dropped', 'task-reopened': 'reopened', created: 'opened the incident', changed: 'changed the incident', 'alert-added': 'added alerts', 'alert-removed': 'removed an alert', 'action-approved': 'approved an action', 'action-refused': 'refused an action', 'action-unknown': 'answered an action, but maybe it did not receive it' }
function entry(i, e) {
  const when = h('time', { datetime: e.at }, time(e.at))
  if (e.kind !== 'message') return h('li', { class: 'entry event' }, h('p', {}, h('b', {}, e.author), ` ${events[e.kind] ?? e.kind}, `, when, e.text && ['\n', annotated(e.text)]))
  return h('li', { class: 'block entry message' + (e.public ? ' public' : '') },
    h('div', { class: 'meta' }, h('b', {}, e.author), when, e.public && badge('Public', 'ok'), e.status && ['Status:', statusBadge(e.status)],
      e.editedAt && h('span', { title: time(e.editedAt) }, 'edited'),
      canEdit() && e.text && button('Edit', () => askCorrection(i, e), 'plain')),
    e.text && h('p', {}, annotated(e.text)),
    e.public && sends(i, e))
}

// The issues created from an incident in the tools of the team

const issueStates = { creating: ['Being created', 'pending'], created: ['Created', 'ok'], failed: ['Not created', 'firing'], unknown: ['Maybe not created', 'pending'] }
const issuesOf = i => [
  h('div', { class: 'card-head' }, h('h2', {}, 'Issues'), canEdit() && state.trackers.length > 0 && button('Create an issue', () => askIssue(i), '', 'plus') || ''),
  ...(i.issues ?? []).map(one => {
    const [text, color] = issueStates[one.state] ?? [one.state, '']
    const again = canEdit() && state.trackers.length > 0 && ['failed', 'unknown'].includes(one.state) && button('Try again', () => askIssue(i, one), 'plain')
    if (again) again.setAttribute('aria-label', 'Try again: ' + one.title)
    return h('div', { class: 'task' }, h('div', { class: 'task-text' }, h('b', {}, one.title),
      h('small', {}, one.link ? h('a', { href: one.link, target: '_blank', rel: 'noopener noreferrer' }, one.reference) : one.reference || one.tracker, `, by ${one.author}, ${time(one.at)}`),
      one.error && h('small', { class: 'failure' }, sentence(one.error))), badge(text, color), again && h('div', { class: 'actions' }, again))
  }),
]

const readers = { public: 'Everyone can read this project, not only your team. Check each word below.', internal: 'Everyone who has an account on this server can read this project.', private: 'Only the members of this project can read it.' }

// askIssue proposes a text, which depends on who can read the project. What is typed is never replaced.
function askIssue(i, before) {
  const tracker = h('select', { onchange: () => look() }, state.trackers.map(t => h('option', { value: t.name }, t.name === t.project ? t.name : `${t.name} (${t.project})`)))
  if (before && state.trackers.some(t => t.name === before.tracker)) tracker.value = before.tracker
  let typed = before?.tracker // The project that the text was last typed for.
  const typing = () => { typed = tracker.value }
  const title = h('input', { required: true, maxlength: 200, autocomplete: 'off', value: before?.title ?? '', oninput: typing })
  const message = h('textarea', { maxlength: 20000, rows: 14, oninput: typing }, before?.text)
  const about = h('div', { role: 'status' })
  let last = 0
  async function look() {
    const turn = ++last, submit = document.querySelector('dialog button[type=submit]')
    submit.disabled = true
    about.replaceChildren(h('p', {}, `Asking ${tracker.value} who can read it…`))
    if (!typed) title.value = message.value = '' // The one of a private project must not stay for a public one.
    try {
      const draft = await api(root + `incidents/${i.id}/issues/draft?` + new URLSearchParams({ tracker: tracker.value, zone: zone() }))
      if (turn !== last) return
      if (!typed) [title.value, message.value] = [draft.title, draft.text]
      about.replaceChildren(h('p', { class: draft.visibility === 'public' ? 'notice error' : 'notice' }, readers[draft.visibility] ?? 'Everyone who has access to this project can read it.',
        typed && typed !== tracker.value && draft.visibility === 'public' && ' The text was written for another project.',
        draft.link && [' ', h('a', { href: draft.link, target: '_blank', rel: 'noopener noreferrer' }, 'Open its issues')]))
      submit.disabled = false
    } catch (e) {
      if (turn === last) about.replaceChildren(h('p', { class: 'notice error' }, sentence(e.message), ' ', button('Ask again', look, 'plain')))
    }
  }
  ask(before ? 'Create the issue again' : 'New issue', [
    before?.state === 'unknown' && h('p', { class: 'notice error' }, `Nobody knows whether ${before.tracker} already created it: look there first, or it may exist twice.`),
    field('Project', tracker), about, field('Title', title), field('Text', message),
  ], 'Create the issue', async author => {
    const changed = await send('POST', `incidents/${i.id}/issues` + (before ? '/' + before.id : ''), { tracker: tracker.value, title: title.value, text: message.value, author })
    return () => {
      show(changed)
      setTimeout(refresh, 1000)
    }
  })
  look()
}

const sendStates = { sending: ['Sending to', 'pending'], sent: ['Sent to', 'ok'], failed: ['Not sent to', 'firing'], unknown: ['Maybe not sent to', 'pending'] }

// sends tells where a public message went, and proposes to send it where it did not.
function sends(i, e) {
  const list = e.sends ?? []
  const left = state.receivers.filter(r => !list.some(s => s.destination === r.name && ['sent', 'sending'].includes(s.state)))
  return h('div', { class: 'sends' }, list.map(s => {
    const [text, color] = sendStates[s.state] ?? [s.state, '']
    const got = (s.channels ?? []).filter(c => c.sent), missed = got.filter(c => c.error)
    return h('div', { title: time(s.at) }, badge(`${text} ${s.destination}`, color), s.error && h('span', { class: 'failure' }, s.error),
      s.state !== 'sent' && got.length > 0 && h('span', {}, `Sent by ${got.map(c => c.channel).join(', ')}.`), missed.map(c => h('span', { class: 'failure' }, `${c.channel}: some people did not get it: ${c.error}`)))
  }), !list.length && h('span', {}, 'Not sent to anyone.'),
  canEdit() && left.length > 0 && button(list.some(s => ['failed', 'unknown'].includes(s.state)) ? 'Send again' : 'Send', () => askSend(i, e, left)))
}

function askSend(i, e, receivers) {
  const open = publicFields()
  open.only(receivers)
  open.title(i.publicTitle)
  const uncertain = (e.sends ?? []).filter(s => s.state === 'unknown' && receivers.some(r => r.name === s.destination)).map(s => s.destination)
  ask('Send the message', [h('p', { class: 'sent-text' }, e.text), open.more,
    uncertain.length > 0 && h('p', { class: 'notice' }, `Nobody knows whether ${uncertain.join(', ')} already had it: it may come twice.`)], 'Send', async author => {
    const { publicTitle, destinations } = open.read()
    const changed = await send('POST', `incidents/${i.id}/messages/${e.id}/send`, { publicTitle, destinations, author })
    return () => show(changed)
  })
}

// frame returns the place of each part of an incident. It is the same each time, and so is the form:
// a change of the incident takes nothing away from who is typing.
function frame(i) {
  const key = `${i.id} ${canEdit()} ${session.user ?? ''}`
  if (!frames.has(key)) {
    const parts = { head: h('div'), actions: h('div'), side: h('section', { class: 'block side' }), tasks: h('section', { class: 'block side tasks' }), issues: h('section', { class: 'block side tasks', hidden: true }), similar: h('section', { class: 'block side', hidden: true }), log: h('ol', { class: 'log', reversed: true, 'aria-label': 'Log, the most recent first' }) }
    const form = canEdit() && composer(i.id)
    frames.set(key, { parts, form, shell: h('div', {}, parts.head, parts.actions, h('div', { class: 'incident' }, h('div', {}, form && form.element, parts.log), h('div', {}, parts.side, parts.tasks, parts.issues, parts.similar))) })
  }
  const one = frames.get(key)
  if (one.form) one.form.update(i)
  return one
}

function composer(id) {
  const message = h('textarea', { maxlength: 20000 }), status = h('select'), author = authorField()
  const failure = h('p', { class: 'failure', role: 'alert' }), submit = h('button', { type: 'submit', class: 'button filled' }, 'Add')
  const open = publicFields(n => { submit.textContent = addText(n) })
  const element = h('section', { class: 'block composer' }, h('h2', {}, 'Add to the log'), h('form', {
    class: 'form', oninput: () => { failure.textContent = '' },
    onsubmit: async e => {
      e.preventDefault()
      submit.disabled = true
      failure.textContent = ''
      try {
        const sent = message.value
        const changed = await send('POST', `incidents/${id}/messages`, { text: sent, status: status.value, ...open.read(), author: authorOf(author) })
        if (message.value === sent) message.value = '' // Otherwise someone already writes the next one.
        status.value = ''
        open.reset()
        show(changed)
      } catch (e) {
        failure.textContent = sentence(e.message)
      } finally {
        submit.disabled = false
      }
    },
  }, field('Message', message), h('div', { class: 'row' }, field('For', open.who), field('Status', status), author && field('Your name', author)), open.more, failure, h('div', { class: 'actions' }, submit)))
  let current
  const update = i => {
    open.update()
    open.title(i.publicTitle)
    const next = i.status
    if (next === current) return
    const before = status.value
    status.replaceChildren(h('option', { value: '' }, `No change (${statuses[next]})`), ...Object.entries(statuses).filter(([key]) => key !== next).map(([key, name]) => h('option', { value: key }, name)))
    status.value = before === next ? '' : before
    current = next
  }
  return { element, update }
}

function askEdit(i) {
  const title = h('input', { value: i.title, required: true, maxlength: 200, autocomplete: 'off' })
  const level = h('select', { value: i.level }, levelOptions.map(([key, name]) => h('option', { value: key }, name)))
  ask('Edit the incident', [field('Title', title), field('Level', level)], 'Save', async author => {
    const changed = await send('PUT', 'incidents/' + i.id, { title: title.value, level: level.value, previous: { title: i.title, level: i.level }, author })
    return () => show(changed)
  })
}

function askCorrection(i, e) {
  const message = h('textarea', { required: true, maxlength: 20000 }, e.text)
  const gone = (e.sends ?? []).some(s => s.state !== 'failed')
  ask('Edit the message', [field('Message', message), e.public && h('p', { class: 'notice' }, 'The customers can read this message: ba-status shows the new text.', gone && ' Those who already received it keep the old one: to correct it for them, add another message.')], 'Save', async author => {
    const changed = await send('PUT', `incidents/${i.id}/messages/${e.id}`, { text: message.value, previous: { text: e.text }, author })
    return () => show(changed)
  })
}

function remove(i, a) {
  const run = async author => {
    const changed = await send('DELETE', `incidents/${i.id}/alerts/${a.id}`, { author })
    return () => show(changed)
  }
  ask('Remove the alert?', [h('p', {}, `${nameOf(a.labels)} will no longer be in this incident. The log keeps its name.`)], 'Remove', run)
}

// The review of an incident

const reviews = new Map() // The forms of the reviews that were shown, with what is not saved yet.
const parts = { summary: ['What happened', 'What the users saw, and how it was solved'], cause: ['Cause', 'Why it happened'], next: ['What to do next', 'So that it does not happen again, or is seen sooner. Each thing to do can also have a person and a date'] }
const reviewView = {
  title: 'Review',
  load: signal => api(root + `incidents/${id}/review`, { signal }),
  toolbar: () => [],
  draw() {
    const r = data, i = r.incident
    if (!reviews.has(i.id)) reviews.set(i.id, { head: h('div'), texts: h('div'), tasks: h('section', { class: 'block side tasks' }), timeline: h('section', { class: 'block side' }) })
    const one = reviews.get(i.id)
    one.shell ??= h('div', {}, one.head, h('div', { class: 'incident' }, one.texts, h('div', {}, one.tasks, one.timeline)))
    const file = new URL(`../${root}incidents/${i.id}/review.md?` + new URLSearchParams({ zone: zone() }), location.origin + location.pathname)
    one.head.replaceChildren(h('section', { class: 'block incident-head ' + levelClass(i.level) },
      h('div', { class: 'title' }, h('h1', {}, 'Review of ', h('a', { href: '#/incidents/' + i.id }, `#${i.id} ${i.title}`)), h('a', { class: 'button', href: file.href, download: `incident-${i.id}.md` }, 'Export to Markdown')),
      h('div', { class: 'meta' }, statusBadge(i.status), levelBadge(i.level), r.version > 0 && h('span', {}, `Last change by ${r.updatedBy}, ${time(r.updatedAt)}`)),
      facts([
        r.firstAlertAt && ['First alert', time(r.firstAlertAt)],
        ['Opened', `${time(i.createdAt)}, by ${i.createdBy}`],
        r.identifiedAt && ['Cause identified', `${time(r.identifiedAt)}, after ${duration((new Date(r.identifiedAt) - new Date(i.createdAt)) / 1000)}`],
        ['Resolved', i.resolvedAt ? time(i.resolvedAt) : 'Not yet'],
        i.resolvedAt && ['Duration', lasted(i)],
        ['People', r.people.join(', ')],
      ])))
    if (canEdit() && (r.version > 0 || i.status === 'resolved')) {
      if (one.author !== session.user) [one.form, one.author] = [reviewForm(i.id), session.user] // Someone else logged in.
      one.form.update(r)
      if (one.texts.firstChild !== one.form.element) one.texts.replaceChildren(one.form.element)
    } else {
      one.texts.replaceChildren(h('section', { class: 'block composer review' }, r.version === 0 ? h('p', {}, i.status === 'resolved' ? 'Nobody wrote it yet.' : 'It can be written once the incident is resolved.')
        : Object.entries(parts).map(([name, [title]]) => [h('h2', {}, title), h('p', {}, r[name] ? annotated(r[name]) : 'Not written yet.')])))
    }
    one.tasks.replaceChildren(...tasksOf(i))
    one.timeline.replaceChildren(h('div', { class: 'card-head' }, h('h2', {}, 'Timeline')), h('ol', { class: 'log timeline' }, r.timeline.map(step)))
    return [one.shell]
  },
}

const step = s => h('li', { class: 'entry' + (s.public ? ' public' : '') },
  h('div', { class: 'meta' }, h('time', { datetime: s.at }, time(s.at)), s.author && h('b', {}, s.author), s.public && badge('Public', 'ok'), s.kind === 'message' && s.status && statusBadge(s.status)),
  s.kind === 'alerts-started' ? h('p', {}, 'Alerts started: ' + s.text) : s.kind === 'alerts-over' ? h('p', {}, 'Alerts over: ' + s.text)
    : s.kind === 'message' ? s.text && h('p', {}, annotated(s.text)) : h('p', {}, (events[s.kind] ?? s.kind) + (s.text ? ': ' + s.text : '')))

// reviewForm keeps what is typed, even if someone else saves the same review: the person then chooses.
function reviewForm(id) {
  const inputs = Object.fromEntries(Object.entries(parts).map(([name, [, help]]) => [name, h('textarea', { maxlength: 20000, placeholder: help })]))
  const author = authorField(), failure = h('p', { class: 'failure', role: 'alert' }), submit = h('button', { type: 'submit', class: 'button filled' }, 'Save')
  const conflict = h('div', { role: 'alert' }), left = h('span', {})
  let known, theirs
  const changed = () => known && Object.entries(inputs).some(([name, input]) => input.value !== known[name])
  const show = () => { left.textContent = changed() ? 'Not saved yet' : '' }
  const take = r => {
    for (const [name, input] of Object.entries(inputs)) input.value = r[name]
    keep(r)
  }
  const keep = r => {
    known = r
    theirs = undefined
    conflict.replaceChildren()
    failure.textContent = ''
    show()
  }
  const update = r => {
    if (known?.version === r.version || theirs?.version === r.version) return
    if (!changed()) return take(r)
    theirs = r
    conflict.replaceChildren(h('div', { class: 'notice' }, h('p', {}, `${r.updatedBy} changed this review. What you typed is not saved.`),
      h('details', {}, h('summary', {}, 'Their text'), Object.entries(parts).map(([name, [title]]) => [h('b', {}, title), h('p', {}, r[name] || 'Nothing')])),
      h('div', { class: 'actions' }, button('Use theirs, and lose mine', () => take(r)), button('Keep mine, to replace theirs', () => keep(r)))))
  }
  const element = h('section', { class: 'block composer review' }, h('form', {
    class: 'form', oninput: () => { failure.textContent = ''; show() },
    onsubmit: async e => {
      e.preventDefault()
      submit.disabled = true
      failure.textContent = ''
      const sent = Object.fromEntries(Object.entries(inputs).map(([name, input]) => [name, input.value]))
      try {
        const saved = await send('PUT', `incidents/${id}/review`, { ...sent, version: known.version, author: authorOf(author) })
        // The server removes the spaces around a text. What was typed since then remains.
        for (const [name, input] of Object.entries(inputs)) if (input.value === sent[name]) input.value = saved[name]
        keep(saved)
        toast('The review is saved.')
        if (view === reviewView && data?.incident.id === id) { turn++; data = saved; text = undefined; draw() }
      } catch (e) {
        failure.textContent = sentence(e.message)
        refresh() // It may be a change of someone else.
      } finally {
        submit.disabled = false
      }
    },
  }, conflict, Object.entries(parts).map(([name, [title]]) => field(title, inputs[name])), author && field('Your name', author), failure, h('div', { class: 'actions' }, left, submit)))
  return { element, update, changed }
}
addEventListener('beforeunload', e => { if ([...reviews.values()].some(one => one.form?.changed())) e.preventDefault() })

// The page

function readAddress() {
  const [path, query] = location.hash.replace(/^#\/?/, '').split(/\?(.*)/s)
  params = new URLSearchParams(query ?? '')
  const one = path.match(/^incidents\/(\d+)(\/review)?$/)
  view = one ? one[2] ? reviewView : incidentView : path === 'alerts' ? alertsView : path === 'maintenances' ? maintenancesView : path === 'tasks' ? tasksView : path === 'statistics' ? statisticsView : path === 'backups' ? backupsView : incidentsView
  id = one ? Number(one[1]) : undefined
  incidentView.path = '#/incidents/' + id
  reviewView.path = incidentView.path + '/review'
  drawNav()
  ;[data, text] = [undefined, undefined]
  for (const one of suggestions.values()) one.at = 0 // Read them again, and show the known ones until then.
  document.querySelector('dialog')?.close()
  content.replaceChildren(h('p', { class: 'empty' }, 'Loading…'))
  drawToolbar()
  refresh()
}

// The backups are only there if the configuration has some.
function drawNav() {
  const views = [incidentsView, alertsView, tasksView, maintenancesView, statisticsView, typeof state?.failingBackups === 'string' && backupsView].filter(Boolean)
  if (nav.children.length !== views.length) nav.replaceChildren(...views.map(v => h('a', { href: v.path }, v.title)))
  views.forEach((v, i) => v === view || v === incidentsView && [incidentView, reviewView].includes(view) ? nav.children[i].setAttribute('aria-current', 'page') : nav.children[i].removeAttribute('aria-current'))
}

function drawToolbar() {
  const parts = view.toolbar().filter(Boolean)
  toolbar.replaceChildren(...parts)
  toolbar.hidden = !parts.length
}

async function refresh() {
  const mine = ++turn, from = view
  asking = true
  try {
    const [nextState, nextData] = await within(signal => Promise.all([api(root + 'alerts', { signal }), view.load(signal)]))
    if (mine !== turn || from !== view) return
    failedAt = undefined
    // The minute is there for the durations, such as "since 2h".
    const next = Math.floor(Date.now() / 60000) + JSON.stringify([nextState, nextData])
    if (next === text || text && selecting(content)) return drawNotices()
    ;[state, data, text] = [nextState, nextData, next]
    draw()
  } catch (e) {
    if (mine !== turn) return
    failedAt ??= { at: Date.now() }
    failedAt.text = e.message
    if (!text) content.replaceChildren()
    drawNotices()
  } finally {
    if (mine === turn) asking = false
  }
}

// An outage must never look like a quiet day.
function drawNotices() {
  const list = []
  if (failedAt) list.push(h('p', { class: 'notice error' }, `${failedAt.text} ${text ? `This page is not up to date since ${duration((Date.now() - failedAt.at) / 1000)}.` : ''}`))
  for (const s of state?.servers ?? []) {
    if (s.state === 'down') {
      list.push(h('p', { class: 'notice error' }, h('b', {}, `${s.name} does not answer since ${time(s.failedAt)}. `), 'Its alerts may be over, and new ones are missing. ', h('span', { class: 'cause' }, s.error)))
    } else if (s.state === 'unknown') {
      list.push(h('p', { class: 'notice' }, `Waiting for the first answer of ${s.name}…`))
    }
  }
  list.push(...approvalNotices(view === incidentView && data?.actions?.servers || []))
  if (state?.failingBackups) list.push(h('p', { class: 'notice error' }, h('b', {}, 'The backups fail. '), h('span', { class: 'cause' }, state.failingBackups)))
  const next = h('div', {}, list)
  if (next.textContent !== notices.textContent) notices.replaceChildren(...next.childNodes) // Otherwise it would be read aloud again.
}

function draw() {
  drawNotices()
  drawNav()
  if (!state || view !== alertsView && !data) return
  document.getElementById('version').textContent = 'ba-incident ' + state.version
  document.title = (view === incidentView ? `#${data.id} ${data.title}` : view === reviewView ? `Review of #${data.incident.id}` : view.title) + ' - ba-incident'
  const restore = keepFocus(content)
  let next
  try {
    next = view.draw()
  } catch (e) {
    if (!(e instanceof SyntaxError)) throw e
    next = [h('p', { class: 'notice error', role: 'alert' }, 'Invalid filter: ' + e.message)]
  }
  const parts = next.flat(Infinity).filter(Boolean)
  if (parts.length !== 1 || parts[0] !== content.firstChild || content.childNodes.length > 1) content.replaceChildren(...parts)
  if (document.activeElement === document.body) restore()
}

document.querySelector('.skip').addEventListener('click', e => { e.preventDefault(); main.focus() })
const account = h('div', { class: 'controls' })
document.getElementById('controls').append(account, h('button', { type: 'button', class: 'icon-button', 'aria-label': 'Settings', title: 'Settings', onclick: () => openSettings(draw) }, icon('gear')))
addEventListener('hashchange', readAddress)
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh() })
startTheme()
const showSession = startLogin(root, start)
async function start() {
  refresh()
  try {
    session = await api(root + 'session')
    showNavigation(root)
    account.replaceChildren(...showSession(session), ...(session.audit ? [auditButton(root)] : []))
    drawToolbar()
    draw()
  } catch { /* It is asked again below. */ }
}
readAddress()
start()
// An answer slower than the interval must still count.
setInterval(() => asking || (session.canEdit === undefined ? start() : refresh()), interval)
