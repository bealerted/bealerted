import { api, badge, button, count, dialog, duration, facts, fold, h, labelChips, search, select, since, time } from './lib.js'

export const table = (heads, rows) => h('div', { class: 'scroll' }, h('table', {},
  h('thead', {}, h('tr', {}, heads.map((t, i) => h('th', { scope: 'col', class: i ? 'number' : undefined }, t)))),
  h('tbody', {}, rows.map(row => h('tr', {}, row.map((c, i) => h('td', { class: i ? 'number' : undefined }, typeof c === 'number' ? c.toLocaleString('en') : c)))))))

export const serverTable = servers => table(['Name', 'Sent', 'Waiting', 'Refused', 'Lost', 'Failed requests'],
  servers.map(s => [s.name, s.sent, s.pending, s.refused, s.dropped, s.failedRequests]))

const states = { error: 'firing', ok: 'inactive', unused: 'muted' }
const titles = { error: 'in error', ok: 'ok', unused: 'not used yet' }
const limited = r => r.channels.filter(c => c.limit?.reached)
const inError = r => r.channels.filter(c => c.state === 'error')
// A receiver is in error as soon as one of its channels is.
const stateOf = r => ['error', 'ok'].find(state => r.channels.some(c => c.state === state)) ?? 'unused'

export default {
  title: 'Notifiers',
  load: (_, page, signal) => api('api/ui/v1/status', { signal }),
  toolbar: page => page.status.receivers.length > 0 && !page.status.logNotifications ? [
    select('State', [['', 'All'], ['error', 'In error'], ['ok', 'Ok'], ['unused', 'Not used yet'], ['limited', 'Limit reached']], page.get('state'), v => page.set({ state: v })),
    search('Search', 'Filter by receiver, channel or error', page.get('search'), v => page.set({ search: v })),
  ] : [],
  draw(page, status) {
    const state = page.get('state'), words = page.get('search').toLowerCase().split(/\s+/).filter(Boolean)
    const kept = status.receivers.filter(r => {
      const all = [r.name, r.fallback ?? '', ...r.channels.flatMap(c => [c.name, c.lastError])].join('\n').toLowerCase()
      return (!state || (state === 'limited' ? limited(r).length > 0 : stateOf(r) === state)) && words.every(word => all.includes(word))
    })
    const failing = status.receivers.flatMap(inError).length, channels = status.receivers.flatMap(r => r.channels).length
    return [
      status.logNotifications && h('p', { class: 'notice' }, 'This bealerted only logs its notifications: nobody receives them.'),
      status.receivers.length > 0 && !status.logNotifications && h('p', { class: 'totals' }, h('span', {}, 'Channels in error: ', h('b', {}, `${failing} / ${channels}`)), h('span', {}, 'Receivers: ', h('b', {}, `${kept.length} / ${status.receivers.length}`))),
      status.receivers.length > 0 && kept.length === 0 && h('p', { class: 'block empty' }, 'No receiver matches the filters.'),
      page.limit(kept, r => receiverItem(page, status, r)),
      status.alertmanagers.length > 0 && h('section', { class: 'block card' }, h('h2', {}, count(status.alertmanagers.length, 'Alertmanager')), serverTable(status.alertmanagers)),
      status.discoveries.length > 0 && h('section', { class: 'block card' }, h('h2', {}, 'Discovery of the Alertmanagers'), h('div', { class: 'details' }, facts(status.discoveries.map(d =>
        [d.name, count(d.servers, 'Alertmanager'), d.error && h('div', { class: 'failure' }, d.error)])))),
      status.receivers.length + status.alertmanagers.length + status.discoveries.length === 0 && h('p', { class: 'block empty' }, 'This bealerted notifies nobody: its alerts are only logged.'),
      h('p', { class: 'totals' }, 'The other numbers are counted since bealerted started.'),
    ]
  },
}

function receiverItem(page, status, r) {
  const state = stateOf(r), failing = inError(r), shown = !status.logNotifications && r.channels.length > 0
  return h('div', { class: 'block source ' + states[state] }, fold(page, 'receiver ' + r.name, {
    state: states[state],
    name: [r.name, h('small', {}, r.channels.length ? r.channels.map(c => c.name).join(', ') : 'No channel: its alerts are not notified'),
      r.fallback && h('small', {}, 'If a channel fails: ' + r.fallback),
      failing.map(c => h('small', { class: 'failure' }, `${c.name}: ${c.lastError}`)),
      limited(r).map(c => h('small', {}, `${c.name}: ${limitText(c.limit)}`))],
    badges: [r.channels.length > 0 && h('span', {}, count(r.channels.length, 'channel')),
      limited(r).length > 0 && badge('limit reached', 'pending'),
      shown && badge(failing.length ? `in error: ${failing.length}` : titles[state], states[state])],
    content: () => [
      h('div', { class: 'items' }, r.channels.map(c => channelItem(page, status, r, c))),
      shown && page.canEdit && !status.disabled.includes('receiver_tests') && h('div', { class: 'details' }, h('div', { class: 'actions' }, button('Send a test', () => testForm(r)))),
    ],
  }))
}

// limitText tells what happens to the next messages.
const limitText = l => !l.reached ? `${l.sent} of ${count(l.messages, 'message')} in ${duration(l.within)}`
  : `limit of ${count(l.messages, 'message')} in ${duration(l.within)} reached, ` + (l.waiting ? `${count(l.waiting, 'message')} waiting for a summary at ${time(l.summaryAt)}` : 'a summary replaces the next ones')

function channelItem(page, status, r, c) {
  return fold(page, `channel ${r.name} ${c.name}`, {
    state: states[c.state],
    name: [c.name, c.lastError && h('small', { class: 'failure' }, c.lastError)],
    badges: [c.lastSent && h('span', {}, `sent ${since(c.lastSent)} ago`), c.limit?.reached && badge('limit reached', 'pending'), !status.logNotifications && badge(titles[c.state], states[c.state])],
    content: () => h('div', { class: 'details' }, facts([
      ['Last notification sent', c.lastSent ? `${time(c.lastSent)}, ${since(c.lastSent)} ago` : 'none yet'],
      c.lastError && ['Last error', `${time(c.lastErrorAt)}, ${since(c.lastErrorAt)} ago`, h('div', { class: 'failure' }, c.lastError)],
      status.notifierHistory && [`Last ${duration(status.notifierHistory.retention)}`, `${c.recentlySent.toLocaleString('en')} sent, ${c.recentlyLost.toLocaleString('en')} lost`],
      ['Sent since the start', c.sent.toLocaleString('en')],
      ['Lost since the start', c.failed.toLocaleString('en')],
      ['Failed attempts since the start', c.failedRequests.toLocaleString('en')],
      c.limit && ['Limit', limitText(c.limit), h('div', { class: 'note' }, `One summary every ${duration(c.limit.summary)} at most.`)],
      ['Notifies resolved alerts', c.sendResolved ? 'yes' : 'no'],
    ]), status.notifierHistory && c.failures.length > 0 && [
      h('h3', {}, 'Recent failures'),
      page.limit(c.failures.toReversed(), f => h('div', { class: 'failed-notification' },
        h('div', {}, time(f.at), badge(f.lost ? 'lost' : 'sent later', f.lost ? 'firing' : 'pending'), count(f.alerts, 'alert') + (f.attempts > 1 ? `, ${f.attempts} attempts` : '')),
        h('div', { class: 'failure' }, f.error), labelChips(f.labels)), `failures ${r.name} ${c.name}`),
      h('p', { class: 'note' }, `Kept for ${duration(status.notifierHistory.retention)}${status.notifierHistory.stored ? '' : ', a restart clears them'}. At most the last 100.`),
    ]),
  })
}

// testForm sends an alert that is not real, and shows what each channel answered.
function testForm(receiver) {
  let channel = ''
  const results = h('div', { 'aria-live': 'polite' })
  const show = r => [r.channel, r.error ? h('span', { class: 'failure' }, r.error) : r.resolved ? 'Sent, with the end of the alert' : 'Sent']
  dialog('Test ' + receiver.name, box => {
    const send = button('Send', async () => {
      send.disabled = true
      results.replaceChildren(h('p', {}, 'Sending…'))
      try {
        const list = await api('api/ui/v1/receivers/test', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ receiver: receiver.name, channel }) })
        results.replaceChildren(facts(list.map(show)))
      } catch (e) {
        results.replaceChildren(h('p', { class: 'failure' }, e.message))
      }
      send.disabled = false
    }, 'filled')
    return h('div', { class: 'form' },
      h('p', {}, 'The people of this receiver get the alert BealertedTest, then its end if the channel sends resolved alerts. An on-call service may call someone.'),
      select('Channel', [['', 'All'], ...receiver.channels.map(c => [c.name, c.name])], channel, v => { channel = v }),
      results,
      h('div', { class: 'actions' }, button('Close', () => box.close(), 'plain'), send))
  })
}
