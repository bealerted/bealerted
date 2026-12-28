// A picture with places. The names and the numbers go where there is room around each place, so that nothing hides
// an alert. The level is written: nobody needs the colors.
import { h, svg } from './lib.js'
import { levels } from './view.js'

const plan = h('div', { class: 'plan' }), cards = h('div', { class: 'cards' }), elsewhere = h('p', { class: 'elsewhere' })
const side = h('div', { class: 'side' }, elsewhere, cards)
const words = Object.fromEntries(levels)
// The sizes of the texts of the alerts, and the distances of a text from its place, in rem.
const sizes = [2, 1.7, 1.4, 1.2, 1], distances = [0.4, 1.5, 3, 5, 8, 12, 17, 23, 30]
const pictures = {}
let drawn, pointer

// picture is the same element at each second. Its state is loading, ready or failed, also if it takes too long:
// the places do not wait for it. One that failed is asked again from time to time, and stays failed until it comes.
function picture(address) {
  const known = pictures[address]
  if (!known || known.over && Date.now() - known.at > 10000) {
    const one = pictures[address] = { image: h('img', { alt: '' }), state: known ? 'failed' : 'loading', at: Date.now() }
    one.image.onload = () => { one.state = 'ready' }
    one.image.onerror = () => { [one.state, one.over, one.at] = ['failed', true, Date.now()] }
    one.image.src = address
  }
  const { image, state, at } = pictures[address]
  return { image, state: state === 'loading' && Date.now() - at > 3000 ? 'failed' : state }
}

// told is the level of a count, with its number if there are several alerts.
const told = one => [h('b', {}, words[one.level] ?? one.level), one.alerts > 1 && ` · ${one.alerts} alerts`, one.outdated && ' (outdated)']
const color = one => one.level === 'none' ? 'other' : one.level

// mapped draws the map in main, and returns the element of the cards. sure tells whether a place without
// any alert is quiet: during an outage, nobody knows.
export function mapped(main, data, sure) {
  main.classList.add('mapped')
  main.style.cssText = ''
  if (plan.parentNode !== main) {
    main.replaceChildren(plan, side)
    drawn = undefined
  }
  const { places, elsewhere: rest } = data.map
  elsewhere.hidden = !rest.alerts
  elsewhere.className = 'elsewhere ' + color(rest)
  elsewhere.replaceChildren('Not on the map: ', ...told(rest).filter(Boolean))
  const one = picture(data.map.pictures[document.documentElement.dataset.theme] ?? data.map.pictures.light)
  const { width, height } = plan.getBoundingClientRect()
  const rem = parseFloat(getComputedStyle(document.documentElement).fontSize)
  const grid = new URLSearchParams(location.search).has('grid')
  document.body.classList.toggle('placing', grid)
  const key = JSON.stringify([places, sure, one.image.src, one.state, width, height, rem, grid])
  if (key !== drawn) {
    drawn = key
    draw(one, places, sure, width, height, rem, grid)
  }
  return cards
}

// unmapped gives main back to a screen without any map.
export function unmapped(main) {
  if (!main.classList.contains('mapped')) return
  main.classList.remove('mapped')
  main.replaceChildren()
}

const apart = (a, b) => a.x + a.w <= b.x || b.x + b.w <= a.x || a.y + a.h <= b.y || b.y + b.h <= a.y

// around are the boxes of a size beside a point, the best ones first.
function* around(point, w, h, distance) {
  const { x, y, r } = point, d = r + distance, near = d * 0.7
  yield { x: x + d, y: y - h / 2, w, h }
  yield { x: x - d - w, y: y - h / 2, w, h }
  yield { x: x - w / 2, y: y - d - h, w, h }
  yield { x: x - w / 2, y: y + d, w, h }
  yield { x: x + near, y: y - near - h, w, h }
  yield { x: x + near, y: y + near, w, h }
  yield { x: x - near - w, y: y - near - h, w, h }
  yield { x: x - near - w, y: y + near, w, h }
}

function draw({ image, state }, places, sure, width, height, rem, grid) {
  // The picture keeps its proportions. Without it, the places are still where they are from each other.
  const ratio = state === 'ready' && image.naturalWidth && image.naturalHeight ? image.naturalWidth / image.naturalHeight : 16 / 9
  const margin = 2 * rem // A place can be on the edge.
  const w = Math.min(width - margin, (height - margin) * ratio), left = (width - w) / 2, top = (height - w / ratio) / 2
  const at = (element, box) => {
    for (const [name, value] of Object.entries(box)) element.style[name] = value + 'px'
    return element
  }
  const area = at(h('div', { class: 'picture' }, state === 'ready' && image), { left, top, width: w, height: w / ratio })
  const lines = svg('svg', { width, height })
  plan.replaceChildren(area, lines)
  const missing = state === 'failed' && h('p', { class: 'missing' }, 'The picture cannot be shown.')
  if (missing) plan.append(missing)
  if (state === 'loading') return

  // The most serious alerts choose their room first, then the names of the quiet places.
  const order = levels.map(([level]) => level)
  const points = places.map(p => ({ ...p, x: left + p.x / 100 * w, y: top + p.y / 100 * w / ratio, r: (p.alerts ? 0.8 : 0.55) * rem }))
    .sort((a, b) => (b.alerts > 0) - (a.alerts > 0) || order.indexOf(a.level) - order.indexOf(b.level) || b.alerts - a.alerts)
  for (const p of points) {
    p.dot = at(h('i', { class: 'dot ' + (p.alerts ? color(p) : sure ? 'quiet' : 'unknown') }, p.alerts ? '!' : sure ? '' : '?'), { left: p.x - p.r, top: p.y - p.r, width: 2 * p.r, height: 2 * p.r })
    p.text = h('div', { class: 'place ' + (p.alerts ? color(p) : 'quiet') }, h('strong', {}, p.name), p.alerts > 0 && h('span', {}, told(p)))
    p.zone = { x: p.x - p.r, y: p.y - p.r, w: 2 * p.r, h: 2 * p.r }
  }
  plan.append(...points.map(p => p.dot).reverse(), ...points.map(p => p.text)) // The most serious is over the others.
  const firing = points.filter(p => p.alerts), quiet = points.filter(p => !p.alerts)
  const inside = b => b.x >= 0 && b.y >= 0 && b.x + b.w <= width && b.y + b.h <= height
  let taken
  const find = (p, farthest) => {
    const { width: textWidth, height: textHeight } = p.text.getBoundingClientRect()
    for (const distance of distances) {
      if (distance > farthest) return
      for (const box of around(p, textWidth, textHeight, distance * rem)) {
        if (inside(box) && taken.every(other => apart(box, other)) && points.every(other => apart(box, other.zone))) return { ...box, distance }
      }
    }
  }
  for (const size of sizes) {
    plan.style.setProperty('--size', size + 'rem')
    taken = missing ? [{ x: missing.offsetLeft, y: missing.offsetTop, w: missing.offsetWidth, h: missing.offsetHeight }] : []
    // At the smallest size, a text can be as far as needed.
    const farthest = size === sizes.at(-1) ? Infinity : 3
    if (firing.every(p => (p.box = find(p, farthest)) && taken.push(p.box)) || farthest === Infinity) break
  }
  // Too many alerts for the room: the others are over the quiet places, and the dots remain.
  for (const p of firing.filter(p => !p.box)) {
    const { width: textWidth, height: textHeight } = p.text.getBoundingClientRect()
    p.box = { x: Math.max(0, Math.min(width - textWidth, p.x + p.r)), y: Math.max(0, Math.min(height - textHeight, p.y - textHeight / 2)), w: textWidth, h: textHeight }
    taken.push(p.box)
  }
  for (const p of quiet) if ((p.box = find(p, 0.4))) taken.push(p.box)
  for (const p of points) {
    if (!p.box) {
      p.text.remove()
      continue
    }
    at(p.text, { left: p.box.x, top: p.box.y })
    if (p.box.distance > 0.4) {
      lines.append(svg('line', { class: color(p), x1: p.x, y1: p.y, x2: Math.max(p.box.x, Math.min(p.x, p.box.x + p.box.w)), y2: Math.max(p.box.y, Math.min(p.y, p.box.y + p.box.h)) }))
    }
  }
  if (grid) placing(area)
}

// placing shows a grid and the position of the pointer, to write the configuration: add ?grid to the address.
function placing(area) {
  for (let i = 0; i < 100; i += 10) {
    const [column, row] = [h('span', { class: 'column' }, String(i)), h('span', { class: 'row' }, String(i))]
    column.style.left = row.style.top = i + '%'
    area.append(column, row)
  }
  pointer ??= h('output', { class: 'pointer' })
  pointer.textContent = 'Move the pointer over the picture'
  plan.append(pointer)
  plan.onpointermove = e => {
    const box = area.getBoundingClientRect(), percent = value => Math.round(Math.max(0, Math.min(1, value)) * 1000) / 10
    pointer.textContent = `x: ${percent((e.clientX - box.left) / box.width)}, y: ${percent((e.clientY - box.top) / box.height)}`
  }
}
