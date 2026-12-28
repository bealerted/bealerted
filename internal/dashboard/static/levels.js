// The level of the alerts, as a filter above a list.
import { h } from './lib.js'
import { app, levelNames } from './state.js'

export const levels = Object.keys(levelNames)
export const levelOf = a => a.level || 'none'

// levelBoard counts the alerts of each level. Each number is a filter, which is in the address.
export function levelBoard(alerts) {
  const level = app.get('level')
  return h('div', { class: 'levels board', role: 'group', 'aria-label': 'Alerts by level' }, levels.map(name => {
    const n = alerts.filter(a => levelOf(a) === name).length
    return (name !== 'none' || n > 0 || level === name) && h('button', {
      type: 'button', class: `figure level ${name === 'none' ? 'other' : name} ${n ? '' : 'none'}`, 'data-key': 'level ' + name, 'aria-pressed': String(level === name),
      onclick: () => app.set({ level: level === name ? '' : name }),
    }, h('strong', {}, String(n)), h('span', {}, levelNames[name]))
  }))
}
