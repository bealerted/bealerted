import { api, badge, button, count, dialog, duration, facts, fold, h, link, select, search, since, time } from './lib.js'

const states = { sent: 'inactive', skipped: 'muted', logged: 'muted', running: 'pending', error: 'firing' }
const titles = { sent: 'sent', skipped: 'nothing to send', logged: 'only logged', running: 'being sent', error: 'in error', none: 'not sent yet' }
const stateOf = r => r.last?.state ?? 'none'
const until = value => duration(Math.max(0, new Date(value) - Date.now()) / 1000)
const documentation = 'https://bealerted.github.io/docs/digests.html'

export default {
  title: 'Digests',
  load: (_, page, signal) => api('api/ui/v1/digests', { signal }),
  toolbar: page => [
    select('State', [['', 'All'], ['error', 'In error'], ['sent', 'Sent'], ['skipped', 'Nothing to send'], ['none', 'Not sent yet']], page.get('state'), v => page.set({ state: v })),
    search('Search', 'Filter by name or receiver', page.get('search'), v => page.set({ search: v })),
  ],
  draw(page, digests) {
    const state = page.get('state'), words = page.get('search').toLowerCase().split(/\s+/).filter(Boolean)
    const kept = digests.filter(r => (!state || stateOf(r) === state) && words.every(word => `${r.name}\n${r.receiver}`.toLowerCase().includes(word)))
    if (!digests.length) {
      return [h('p', { class: 'block empty' }, 'No digest yet. A digest sends the alerts of the last hours or days to a receiver, at the times that you choose. Add ', h('b', {}, 'digests'), ' to the configuration: ', link(documentation))]
    }
    return [
      page.status.logNotifications && h('p', { class: 'notice' }, 'This bealerted only logs its notifications: nobody receives the digests.'),
      h('p', { class: 'totals' }, h('span', {}, 'Digests in error: ', h('b', {}, `${digests.filter(r => stateOf(r) === 'error').length} / ${digests.length}`))),
      kept.length === 0 && h('p', { class: 'block empty' }, 'No digest matches the filters.'),
      page.limit(kept, r => digestItem(page, r)),
    ]
  },
}

const errorsOf = last => last ? [last.error && ['', last.error], ...last.channels.filter(c => c.error).map(c => [c.name + ': ', c.error])].filter(Boolean) : []

function digestItem(page, r) {
  const state = stateOf(r), { last } = r
  return h('div', { class: 'block source ' + (states[state] ?? 'muted') }, fold(page, 'digest ' + r.name, {
    state: states[state] ?? 'muted',
    name: [r.name, h('small', {}, `The last ${duration(r.period)}, to ${r.receiver}`), errorsOf(last).map(([name, error]) => h('small', { class: 'failure' }, name + error))],
    badges: [h('span', {}, `next in ${until(r.next)}`), badge(titles[state], states[state] ?? 'muted')],
    content: () => h('div', { class: 'details' },
      h('div', { class: 'actions' }, button('Preview', () => preview(r)), page.canEdit && !page.status.logNotifications && [
        !page.status.disabled.includes('receiver_tests') && button('Send a test', () => testForm(r)), button('Send now', () => sendForm(r))]),
      facts([
        ['Next', `${time(r.next)}, in ${until(r.next)}`],
        ['Schedule', h('code', {}, r.schedule), ` ${r.timezone === 'Local' ? 'time zone of the server' : r.timezone}`],
        ['Period', `the last ${duration(r.period)}`],
        ['Receiver', `${r.receiver}: ${r.channels.join(', ')}`],
        ['Alerts', r.matchers.length ? h('span', { class: 'chips' }, r.matchers.map(m => h('span', { class: 'chip' }, m))) : 'all'],
        ['Grouped by', r.groupBy.join(', ')],
        ['Without alert', r.sendEmpty ? 'sent' : 'not sent'],
      ]),
      last && [h('h3', {}, 'Last digest'), facts([
        ['Due', `${time(last.at)}, ${since(last.at)} ago`],
        ['Result', badge(titles[last.state], states[last.state]), ' ' + count(last.alerts, 'alert')],
        last.error && ['Error', h('span', { class: 'failure' }, last.error)],
        ...last.channels.map(result),
      ])]),
  }))
}

const result = c => [c.name, c.error ? h('span', { class: 'failure' }, c.error) : `sent ${time(c.sentAt)}`]

function preview(r) {
  const content = h('div', { 'aria-live': 'polite' }, h('p', {}, 'Reading the history…'))
  dialog('Preview of ' + r.name, box => h('div', { class: 'form' }, content, h('div', { class: 'actions' }, button('Close', () => box.close(), 'plain'))))
  api('api/ui/v1/digests/preview?' + new URLSearchParams({ name: r.name })).then(
    m => content.replaceChildren(facts([['Title', m.title], ['Text', h('pre', {}, m.text)]]),
      !m.alerts && !r.sendEmpty ? h('p', { class: 'note' }, 'There is no alert: this digest would not be sent.') : ''),
    e => content.replaceChildren(h('p', { class: 'failure' }, e.message)))
}

const sendForm = r => sendDialog(r, 'Send ' + r.name, 'send', {}, h('p', {},
  `The people of ${r.receiver} get the digest of the last ${duration(r.period)} now, even if there was no alert. The next one is still sent.`))

// testForm sends the same digest, marked as a test, to one channel or all of them.
function testForm(r) {
  const more = { channel: '' }
  sendDialog(r, 'Test ' + r.name, 'test', more,
    h('p', {}, `The people of ${r.receiver} get the digest of the last ${duration(r.period)} now. Its title starts with [TEST]. The next one is still sent.`),
    select('Channel', [['', 'All'], ...r.channels.map(c => [c, c])], '', v => { more.channel = v }))
}

function sendDialog(r, title, action, more, ...content) {
  const results = h('div', { 'aria-live': 'polite' })
  dialog(title, box => {
    const send = button('Send', async () => {
      send.disabled = true
      results.replaceChildren(h('p', {}, 'Sending…'))
      try {
        results.replaceChildren(facts((await api('api/ui/v1/digests/' + action, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name: r.name, ...more }) })).map(result)))
      } catch (e) {
        results.replaceChildren(h('p', { class: 'failure' }, e.message))
      }
      send.disabled = false
    }, 'filled')
    return h('div', { class: 'form' }, content,
      results, h('div', { class: 'actions' }, button('Close', () => box.close(), 'plain'), send))
  })
}
