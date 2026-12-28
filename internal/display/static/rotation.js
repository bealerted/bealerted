// Several screens in turn. The page has all of them, and chooses one each second.
import { count } from './lib.js'

// rotation returns the function that gives the screen of now, with how long it was shown, in seconds, for its own
// pages, and what the page tells about it.
export function rotation() {
  // Only while there are serious alerts: what is already known of them, by screen, then the screen that is shown.
  let known = {}, shown, startedAt, before = {}

  // By the clock: all the pages of the same rotation show the same screen.
  function inTurn({ turns, screens }) {
    const total = turns.reduce((sum, t) => sum + t.seconds, 0)
    const now = Date.now() / 1000
    let rest = now % total, i = 0
    while (i < turns.length - 1 && rest >= turns[i].seconds) rest -= turns[i++].seconds
    const own = list => list.reduce((sum, t) => sum + (t.screen === turns[i].screen ? t.seconds : 0), 0)
    return {
      view: screens.find(s => s.view.name === turns[i].screen).view,
      seconds: Math.floor(now / total) * own(turns) + own(turns.slice(0, i)) + rest,
      note: `Screen ${i + 1} of ${turns.length}`,
    }
  }

  const at = s => Date.parse(s.seriousAt)

  // Between those that have a serious alert, from the one that has just had a new one.
  function serious(list, { turns }) {
    const now = performance.now() / 1000 // The clock of a television can jump.
    const isNew = s => !known[s.view.name] || s.serious > known[s.view.name].serious || at(s) > at(known[s.view.name])
    const news = list.filter(isNew).sort((a, b) => at(b) - at(a))
    known = Object.fromEntries(list.map(s => [s.view.name, s]))
    const stay = turns.find(t => t.screen === shown)?.seconds ?? 0
    const names = list.map(s => s.view.name)
    if (news.length) {
      shown = news[0].view.name
      startedAt = now
      before[shown] = 0
    } else if (!names.includes(shown) || now - startedAt >= stay) {
      before[shown] = (before[shown] ?? 0) + now - startedAt
      const order = [...new Set(turns.map(t => t.screen))]
      const last = order.indexOf(shown)
      shown = [...order.slice(last + 1), ...order.slice(0, last + 1)].find(name => names.includes(name))
      startedAt = now
    }
    const one = list.find(s => s.view.name === shown)
    return { view: one.view, seconds: (before[shown] ?? 0) + now - startedAt, note: `Stays here: ${count(one.serious, 'serious alert')}` }
  }

  return data => {
    const list = data.screens.filter(s => s.serious)
    if (list.length) return serious(list, data)
    known = {}
    before = {}
    shown = undefined
    return inTurn(data)
  }
}
