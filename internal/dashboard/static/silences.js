import { annotated, api, badge, button, confirm, count, duration, facts, fold, fromAPI, h, labelChips, labelFilter, matcherChips, matcherText, quoteMeta, search, select, time, toast } from './lib.js'
import { silenceForm } from './silenceform.js'
import { app, canEdit, canSilence } from './state.js'

const states = { active: 'firing', pending: 'pending' }

// change does something on several servers. It throws an error if one of them refuses: done has
// those that did it, which must not do it again.
async function change(path, targets, body, done = new Set()) {
  const results = await api('api/ba-dashboard/v1/' + path, {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ...body, targets }),
  })
  results.filter(r => !r.error).forEach(r => done.add(r.server))
  app.refresh()
  const failed = results.filter(r => r.error)
  if (failed.length) throw new Error(failed.map(r => `${r.server}: ${r.error}`).join('\n') + (done.size ? `\nDone on ${[...done].join(', ')}.` : ''))
}

const matching = matchers => {
  const matches = labelFilter(matchers.map(matcherText).join(', '))
  return app.data.alerts.filter(a => matches(a.labels))
}

function preview(matchers) {
  let alerts
  try {
    alerts = matching(matchers)
  } catch (e) {
    return h('p', { class: 'failure' }, e.message)
  }
  return h('div', { 'aria-live': 'polite' }, h('h3', {}, `${count(alerts.length, 'current alert')} ${alerts.length === 1 ? 'matches' : 'match'}`),
    alerts.slice(0, 20).map(a => h('div', { class: 'item firing' }, h('div', { class: 'details' }, labelChips(a.labels)))),
    alerts.length > 20 && h('p', {}, `And ${alerts.length - 20} more.`))
}

// together returns matchers for several cards, whose labels are given. Those with several values use a
// regular expression, and those that a card does not have are left out.
export function together(cards) {
  return Object.keys(cards[0]).filter(name => cards.every(labels => Object.hasOwn(labels, name))).map(name => {
    const values = [...new Set(cards.map(labels => labels[name]))].sort()
    return values.length === 1 ? { name, op: '=', value: values[0] } : { name, op: '=~', value: values.map(quoteMeta).join('|') }
  })
}

const manyLines = 20
const lines = alerts => [
  alerts.slice(0, manyLines).map(a => h('div', { class: 'item firing' }, h('div', { class: 'details' }, labelChips(a.labels)))),
  alerts.length > manyLines && h('p', {}, `And ${alerts.length - manyLines} more.`),
]

// comparison tells what a silence does to the chosen alerts, and to the others. An alert is only quiet
// if all its servers mute it.
function comparison(chosen, serversOf) {
  const status = h('p', { role: 'status' }), rest = h('div', { class: 'compared' }), box = h('div', {}, status, rest)
  const ids = new Set(chosen.map(a => a.id))
  return rows => {
    const matchers = rows.filter(m => m.name)
    if (!matchers.length) {
      status.textContent = 'Add at least one label: the chosen cards have none in common.'
      rest.replaceChildren()
      return box
    }
    let found
    try {
      found = new Set(matching(matchers).map(a => a.id))
    } catch (e) {
      status.textContent = 'Invalid regular expression: ' + e.message
      rest.replaceChildren()
      return box
    }
    const servers = serversOf()
    const known = app.data.alerts.filter(a => ids.has(a.id))
    const quiet = known.filter(a => found.has(a.id) && a.servers.every(s => s.state !== 'firing' || servers.includes(s.name)))
    const loud = known.filter(a => !quiet.includes(a))
    const others = app.data.alerts.filter(a => !ids.has(a.id) && found.has(a.id) && a.servers.some(s => servers.includes(s.name)))
    const text = `${quiet.length} of the ${count(known.length, 'chosen alert')} will be silenced, and ${others.length ? count(others.length, 'other alert') : 'no other one'}.`
    if (status.textContent !== text) status.textContent = text
    const opened = new Set([...rest.querySelectorAll('details[open]')].map(e => e.dataset.part))
    const part = (name, title, alerts, open) => alerts.length > 0 && h('details', { 'data-part': name, open: open || opened.has(name) }, h('summary', {}, title), lines(alerts))
    rest.replaceChildren(...[
      others.length > 0 && h('p', { class: 'notice' }, 'These labels also match alerts that you did not choose. Change the labels, or choose fewer cards, to leave them out.'),
      part('others', `${count(others.length, 'other alert')} silenced too`, others, !box.isConnected),
      loud.length > 0 && h('p', { class: 'notice' }, 'Some chosen alerts will not be silenced: the labels do not match them, or another server also has them.'),
      part('loud', `${count(loud.length, 'chosen alert')} not silenced`, loud, !box.isConnected),
      part('quiet', `${count(quiet.length, 'chosen alert')} silenced`, quiet, false),
    ].filter(Boolean))
    return box
  }
}

// askSilence creates a silence. The servers are chosen at first, and shown is how many alerts
// the person looks at: the labels may match others. With chosen, the alerts of several cards, the form
// always tells which ones will be silenced. created is called at the end.
export function askSilence({ matchers = [], servers, shown, chosen, created }) {
  const all = app.data.servers.filter(s => s.canSilence).map(s => s.name)
  const done = new Set()
  const boxes = all.map(name => h('input', { type: 'checkbox', value: name, checked: !servers || servers.includes(name) }))
  const total = matchers.length ? matching(matchers).length : 0
  silenceForm({ matchers }, {
    author: app.user, live: Boolean(chosen),
    preview: chosen ? comparison(chosen, () => boxes.filter(box => box.checked).map(box => box.value)) : preview,
    extra: [
      shown && total > shown && h('p', { class: 'notice' }, `These labels match ${count(total, 'current alert')}, not only the ${shown} of the card.`),
      all.length > 1 && h('fieldset', {}, h('legend', {}, 'Servers'), h('div', { class: 'targets' }, boxes.map(box => h('label', {}, box, box.value)))),
    ],
    async save(silence) {
      const targets = boxes.filter(box => box.checked && !done.has(box.value)).map(box => ({ server: box.value, id: '' }))
      if (!targets.length) throw new Error('Choose at least one server.')
      try {
        await change('silences', targets, silence, done)
        created?.()
      } finally {
        boxes.forEach(box => { if (done.has(box.value)) box.disabled = true })
      }
    },
  })
}

function editSilence(s) {
  const done = new Set()
  silenceForm({ ...s, id: s.targets[0].id, matchers: s.matchers.map(fromAPI) }, {
    author: app.user, preview,
    extra: s.targets.length > 1 && h('p', {}, 'Servers: ' + s.targets.map(t => t.server).join(', ')),
    save: silence => change('silences', s.targets.filter(t => !done.has(t.server)), silence, done),
  })
}

const endSilence = s => confirm('End the silence', `The alerts that it mutes will be notified again${s.targets.length > 1 ? ' by ' + s.targets.map(t => t.server).join(', ') : ''}.`, 'End now', async () => {
  try {
    await change('silences/end', s.targets, { createdBy: app.user })
    toast('The silence is ended.')
  } catch (e) { toast(e.message) }
})

export const newSilenceButton = () => canSilence() && button('New silence', () => askSilence({}), 'filled', 'mute')

export const silencesView = {
  title: 'Silences',
  path: 'silences',
  toolbar: () => [
    select('State', [['', 'All'], ['active', 'Active'], ['pending', 'Pending']], app.get('state'), v => app.set({ state: v })),
    app.data?.servers.length > 1 && select('Server', [['', 'All'], ...app.data.servers.map(s => [s.name, s.name])], app.get('server'), v => app.set({ server: v })),
    search('Search', 'Filter by matcher, author or comment', app.get('search'), v => app.set({ search: v })),
    app.data && newSilenceButton(),
  ],
  draw() {
    const { silences, alerts, servers } = app.data
    const [id, state, server] = [app.get('id'), app.get('state'), app.get('server')]
    const words = app.get('search').toLowerCase().split(/\s+/).filter(Boolean)
    const kept = silences.filter(s => {
      if (id) return s.targets.some(t => t.id === id)
      const all = [s.createdBy, s.comment, ...s.matchers.map(m => matcherText(fromAPI(m))), ...s.targets.map(t => t.id)].join('\n').toLowerCase()
      return (!state || s.state === state) && (!server || s.targets.some(t => t.server === server)) && words.every(word => all.includes(word))
    })
    const muted = new Map()
    for (const a of alerts) for (const one of new Set(a.servers.flatMap(s => s.silences.map(x => x.id)))) muted.set(one, (muted.get(one) ?? new Set()).add(a.id))
    return [
      id && h('p', { class: 'notice' }, 'Only one silence. ', h('a', { href: '#/silences' }, 'Show all the silences')),
      h('p', { class: 'totals' }, h('b', {}, count(kept.length, 'silence'))),
      kept.length === 0 && h('p', { class: 'block empty' }, id ? 'This silence is over.' : silences.length ? 'No silence matches the filters.' : 'No silence.'),
      kept.map(s => {
        const n = new Set(s.targets.flatMap(t => [...muted.get(t.id) ?? []])).size
        const away = value => duration((new Date(value) - Date.now()) / 1000)
        return fold(app.page, 'silence ' + (id || s.targets[0].id), {
          block: true,
          name: [matcherChips(s.matchers.map(fromAPI)), h('small', {}, `${s.createdBy}: ${s.comment}`), servers.length > 1 && h('small', { class: 'servers' }, s.targets.map(t => t.server).join(', '))],
          badges: [h('span', {}, s.state === 'pending' ? 'starts in ' + away(s.startsAt) : 'ends in ' + away(s.endsAt)), n > 0 && badge(count(n, 'alert') + ' muted'), badge(s.state, states[s.state])],
          content: () => h('div', { class: 'details' },
            canEdit() && h('div', { class: 'actions' }, button('Edit', () => editSilence(s)), button('End now', () => endSilence(s), 'danger')),
            facts([['Starts', time(s.startsAt)], ['Ends', time(s.endsAt)], ['Created by', s.createdBy], ['Comment', annotated(s.comment)],
              ...s.targets.map(t => [servers.length > 1 ? 'Identifier on ' + t.server : 'Identifier', t.id])])),
        })
      }),
    ]
  },
}
