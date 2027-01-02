import { chart, legend } from './graph.js'
import { api, button, count, duration, exactDuration, facts, field, h, labelChips, time } from './lib.js'

// A rule to try in the past: nothing is created nor sent.

export const canTry = status => status.rules && status.session.canEdit && !status.disabled.includes('rule_trials')

const groupKey = (file, name) => 'group ' + JSON.stringify([file, name])
const seconds = n => n ? exactDuration(n).replaceAll(' ', '') : ''

// tryLink opens this page with a rule.
export const tryLink = (g, r) => '#/try?' + new URLSearchParams(Object.entries({
  expr: r.query, for: seconds(r.duration), keep: seconds(r.keepFiringFor), like: groupKey(g.file, g.name),
}).filter(([, value]) => value))

const ranges = [['1d', 'Last 24 hours'], ['3d', 'Last 3 days'], ['7d', 'Last 7 days']]

export default {
  title: 'Try a rule',
  // The form is only drawn once: nobody loses what they write.
  toolbar(page) {
    const input = (name, props = {}) => h('input', { value: page.get(name), spellcheck: 'false', autocomplete: 'off', ...props, oninput: e => page.params.set(name, e.target.value.trim()) })
    page.expr = h('textarea', { required: true, spellcheck: 'false', placeholder: 'rate(http_errors_total[5m]) > 0.5', oninput: e => page.params.set('expr', e.target.value) })
    page.expr.value = page.get('expr')
    page.like = h('select', { required: true, onchange: e => page.params.set('like', e.target.value) })
    const submit = e => { e.preventDefault(); run(page) }
    return [h('form', { class: 'trial', onsubmit: submit, onkeydown: e => { if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) { e.preventDefault(); e.currentTarget.requestSubmit() } } },
      field('Expression', page.expr),
      h('div', { class: 'trial-settings' },
        field('For', input('for', { placeholder: '0s' })),
        field('Keep firing for', input('keep', { placeholder: '0s' })),
        field('Data source or group', page.like),
        field('Period', h('select', { value: page.get('range') || '7d', onchange: e => page.params.set('range', e.target.value) }, ranges.map(([value, text]) => h('option', { value }, text)))),
        page.submit = h('button', { type: 'submit', class: 'button filled' }, 'Try')))]
  },
  async load(_, page, signal) {
    if (page.choices) return page.choices
    const [sources, rules] = await Promise.all([api('api/bealerted/v1/datasources', { signal }), api('api/v1/rules', { signal })])
    const option = (value, text) => h('option', { value }, text)
    const names = sources.map(s => s.name), groups = rules.data.groups
    const part = (label, list) => list.length > 0 && h('optgroup', { label }, list)
    page.like.append(...[
      part('Data sources', names.map(name => option('source ' + name, name))),
      // Two files can have a group with the same name.
      part('Groups, with their interval and headers', groups.map(g => option(groupKey(g.file, g.name), groups.some(o => o !== g && o.name === g.name) ? `${g.name} (${g.file})` : g.name))),
    ].filter(Boolean))
    if (page.get('like')) page.like.value = page.get('like')
    return page.choices = { ready: true }
  },
  draw(page) {
    const { running, error, result } = page.trial ?? {}
    if (running) return [h('p', { class: 'block empty', 'aria-busy': 'true' }, 'The past is evaluated, for a minute at most… ', button('Stop', () => page.trial.stop(), 'plain'))]
    if (error) return [h('p', { class: 'notice error', role: 'alert' }, error)]
    if (!result) return [h('p', { class: 'block empty' }, 'Write an expression to know when it would have fired. It creates no alert and sends nothing.')]
    return shown(page, result)
  },
}

async function run(page) {
  page.trial?.stop?.()
  const controller = new AbortController()
  const like = page.like.value, group = like.startsWith('group ') ? JSON.parse(like.slice(6)) : undefined
  const range = page.get('range') || '7d'
  const mine = page.trial = { running: true, stop() { controller.abort(); if (page.trial === mine) { page.trial = undefined; page.draw() } } }
  // Another page also stops it.
  addEventListener('hashchange', () => controller.abort(), { signal: controller.signal })
  page.set({ like, range }) // The address has the rule: it can be shared.
  try {
    const body = { expr: page.expr.value, for: page.get('for'), keepFiringFor: page.get('keep'), range, ...group ? { file: group[0], group: group[1] } : { datasource: like.slice(7) } }
    mine.result = await api('api/bealerted/v1/rule-trial', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body), signal: controller.signal })
  } catch (e) {
    mine.error = e.message
  }
  mine.running = false
  mine.range = ranges.find(([value]) => value === range)?.[1].toLowerCase() ?? range
  if (page.trial === mine) page.draw()
}

const lasts = p => (Date.parse(p.endsAt) - Date.parse(p.startsAt)) / 1000

function shown(page, r) {
  const drawn = r.series.some(s => s.values.some(v => v !== null))
  const exact = r.every === r.interval
  return [
    h('p', { class: 'trial-answer', role: 'status' }, r.fired
      ? [`It would have fired `, h('b', {}, count(r.fired, 'time')), ` in the ${page.trial.range}`, r.alerts > 1 && `, for ${r.alerts} different alerts`, '.']
      : `It would not have fired in the ${page.trial.range}.`,
    r.short > 0 && ` ${count(r.short, 'other time', 'other times')}, the expression matched for less than ${exactDuration(r.for)}.`),
    r.partial && h('p', { class: 'notice' }, 'The data source only has a part of the data now.'),
    !exact && h('p', { class: 'notice' }, `This looks at the rule every ${duration(r.every)}, instead of every ${duration(r.interval)}, to not send too many queries. It may miss short problems: a shorter period is more precise.`),
    r.failed > 0 && h('p', { class: 'notice error' }, `${count(r.failed, 'evaluation')} would have failed: ${r.lastError}`),
    h('section', { class: 'block graph trial-graph', 'aria-label': 'Graph' },
      r.graphError ? h('p', { class: 'notice error' }, 'No graph: ' + r.graphError)
        : drawn ? [h('div', { class: 'scroll' }, chart(r.periods, r)), legend(r, r.periods.length > 0 && 'Would fire'),
          h('p', { class: 'note' }, `One value every ${duration(r.step)}, from ${r.datasource}.`,
            r.total > r.series.length && ` Only ${r.series.length} of the ${r.total} series are here, those that would fire first.`,
            r.threshold?.others && ' The rule also has other conditions, which are not in the graph.')]
          : h('p', { class: 'empty' }, 'The expression has no value in this period. Is the name of the metric right?')),
    r.firings.length > 0 && h('div', { class: 'block scroll' }, h('table', {},
      h('thead', {}, h('tr', {}, ['Start', 'Duration', 'Labels'].map(t => h('th', { scope: 'col' }, t)))),
      h('tbody', {}, r.firings.map(f => h('tr', {},
        h('td', {}, f.before ? 'Before ' : '', time(f.startsAt)),
        h('td', {}, f.endsAt ? (f.before ? 'More than ' : '') + duration(lasts(f)) : 'Still fires'),
        h('td', {}, labelChips(f.labels))))))),
    r.fired > r.firings.length && h('p', { class: 'note' }, `Only the last ${r.firings.length} are in this list.`),
  ]
}
