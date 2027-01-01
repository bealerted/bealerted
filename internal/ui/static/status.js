import { api, badge, button, facts, h, since, time, toast } from './lib.js'
import { serverTable } from './notifiers.js'

const card = (title, ...content) => h('section', { class: 'block card' }, h('h2', {}, title), content)

export default {
  title: 'Status',
  load: (_, page, signal) => api('api/ui/v1/status', { signal }),
  toolbar: () => [],
  draw(page, s) {
    const reload = async () => {
      try {
        await api('api/ui/v1/reload', { method: 'POST' })
        toast('The configuration is reloaded.')
      } catch (e) { toast('Nothing changed: ' + e.message) }
      page.refresh()
    }
    return [
      s.reloadFailed && h('p', { class: 'notice error' }, 'The last reload failed: the previous configuration is still used. The logs tell why.'),
      card('bealerted',
        page.canEdit && !s.disabled.includes('http_reload') && h('div', { class: 'actions' }, button('Reload the configuration', reload, '', 'refresh')),
        facts([
          ['Version', s.version], ['Started', `${time(s.startedAt)}, ${since(s.startedAt)} ago`], ['Configuration loaded', time(s.reloadedAt)],
          ['Evaluates rules', s.rules ? 'yes' : 'no'], ['Notifies people', !s.notifications ? 'no' : s.logNotifications ? 'no, only logs the notifications' : 'yes'],
          s.audit && ['Audit log', h('a', { href: '#/audit' }, 'What people changed')],
          s.disabled.length > 0 && ['Disabled features', s.disabled.join(', ')],
        ])),
      (s.notifications || s.storage.length > 0) && card('Storage', s.storage.length
        ? facts(s.storage.map(f => [f.name, badge(f.saved ? 'ok' : 'not saved', f.saved ? 'ok' : 'firing'), ` ${f.savedAt ? 'saved ' + time(f.savedAt) : 'not saved since the start'}`]))
        : h('p', {}, 'Nothing is stored: a restart loses the silences and the history.')),
      s.cluster && card('Cluster',
        facts([
          ['State', badge(s.cluster.ready ? 'ready' : 'starting', s.cluster.ready ? 'ok' : 'pending')],
          ['Turn of this instance to notify', String(s.cluster.position + 1)],
          ...s.cluster.peers.map(p => [p.address, badge(p.running ? 'up' : 'down', p.running ? 'ok' : 'firing')]),
        ])),
      s.remoteWrite.length > 0 && card('Remote write', serverTable(s.remoteWrite)),
    ]
  },
}
