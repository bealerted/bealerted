// Tools for the pages. All the texts of the API go through text nodes, never HTML.

export function h(tag, props = {}, ...children) {
  const element = document.createElement(tag)
  for (const [name, value] of Object.entries(props)) {
    if (value === undefined || value === null || value === false) continue
    if (name.startsWith('on')) element.addEventListener(name.slice(2), value)
    else if (name === 'value') element.value = value
    else element.setAttribute(name, value === true ? '' : value)
  }
  element.append(...children.flat(Infinity).filter(c => c !== undefined && c !== null && c !== false && c !== ''))
  if (tag === 'select' && props.value !== undefined) element.value = props.value // Its options are here now.
  return element
}

// svg is h for the parts of a drawing.
export function svg(tag, props = {}, ...children) {
  const element = document.createElementNS('http://www.w3.org/2000/svg', tag)
  for (const [name, value] of Object.entries(props)) {
    if (value === undefined || value === false) continue
    if (name.startsWith('on')) element.addEventListener(name.slice(2), value)
    else element.setAttribute(name, value)
  }
  element.append(...children.flat(Infinity).filter(Boolean))
  return element
}

const icons = {
  audit: 'M9 4h6v3H9zM9 5H5v16h14V5h-4M8 12h8M8 16h5',
  down: 'M6 9l6 6 6-6', refresh: 'M20 11a8 8 0 1 0-2 6M20 4v7h-7', gear: 'M12 9a3 3 0 1 0 0 6 3 3 0 0 0 0-6zM12 2v4M12 18v4M2 12h4M18 12h4M5 5l3 3M16 16l3 3M19 5l-3 3M8 16l-3 3',
  close: 'M5 5l14 14M19 5L5 19', plus: 'M12 5v14M5 12h14', flag: 'M5 21V4M5 4h12l-2 4.5L17 13H5', menu: 'M3 6h18M3 12h18M3 18h18', mute: 'M11 5L6 9H3v6h3l5 4zM16 9l5 6M21 9l-5 6',
  book: 'M4 5c3-1 6-1 8 1 2-2 5-2 8-1v14c-3-1-6-1-8 1-2-2-5-2-8-1zM12 6v14',
}
export const icon = name => svg('svg', { viewBox: '0 0 24 24', class: 'icon', 'aria-hidden': 'true' }, svg('path', { d: icons[name] }))

// The settings stay in the browser.
export const settings = {
  get(name, fallback) {
    try { return localStorage.getItem('ba-ui.' + name) ?? fallback } catch { return fallback }
  },
  set(name, value) {
    try { localStorage.setItem('ba-ui.' + name, value) } catch { /* It only lasts for this page. */ }
  },
}

// The program that serves the page has its name in the address, before the one of the page.
export const program = location.pathname.split('/').slice(0, -1).findLast(part => part.startsWith('ba-'))?.replace('ba-ui', 'bealerted') ?? 'The server'

// The addresses are relative, as a proxy may add a prefix. A browser refuses them if the one
// of the page has a password, so it is left out.
// With seen, an object that the caller keeps, an answer that has not changed is not sent again, and never
// comes from the cache of the browser.
export async function api(path, options, seen) {
  let response
  if (seen) options = { ...options, cache: 'no-store', headers: seen.etag ? { 'If-None-Match': seen.etag } : {} }
  try {
    response = await fetch(new URL('../' + path, location.origin + location.pathname), options)
  } catch {
    throw new Error(program + ' does not answer.')
  }
  if (response.status === 304 && seen?.etag) return seen.body
  let text
  try {
    text = await response.text()
  } catch {
    throw new Error(program + ' does not answer.') // It stopped in the middle.
  }
  let body = text
  try { body = JSON.parse(text) } catch { /* It is a text. */ }
  if (response.status === 401 && body?.login) dispatchEvent(new Event('login-needed')) // See login.js.
  if (!response.ok) {
    throw new Error((typeof body === 'string' ? body : body?.error ?? body?.message)?.trim() || `Error ${response.status}`)
  }
  if (seen) Object.assign(seen, { etag: response.headers.get('ETag'), body })
  return body
}

// within gives up after 15 s: a network that loses everything would leave a page as it is, without a word.
// ask gives the signal to its requests, which also ends them: a browser has few connections for a server,
// and those that are lost would prevent the next requests for minutes.
export async function within(ask, limit = 15000) {
  const end = new AbortController(), timer = setTimeout(() => end.abort(), limit)
  try { return await ask(end.signal) } finally { clearTimeout(timer) }
}

export function toast(text) {
  const box = document.getElementById('toast')
  box.textContent = text
  clearTimeout(toast.timer)
  toast.timer = setTimeout(() => { box.textContent = '' }, 6000)
}

// tip shows a value next to a mark of a chart, with the pointer or the keyboard.
const tipBox = h('div', { class: 'tip', 'aria-hidden': 'true', hidden: true })
export const hideTip = () => { tipBox.hidden = true }
export function tip(element, value, label) {
  const show = (x, y) => {
    if (!tipBox.isConnected) document.body.append(tipBox)
    tipBox.replaceChildren(h('b', {}, value), h('span', {}, label))
    tipBox.hidden = false
    const { width, height } = tipBox.getBoundingClientRect()
    tipBox.style.left = Math.max(4, Math.min(x - width / 2, document.documentElement.clientWidth - width - 4)) + 'px'
    tipBox.style.top = (y - height - 12 < 0 ? y + 16 : y - height - 12) + 'px'
  }
  element.setAttribute('aria-label', `${label}: ${value}`)
  element.addEventListener('pointermove', e => show(e.clientX, e.clientY))
  element.addEventListener('pointerleave', hideTip)
  element.addEventListener('focus', () => {
    if (!element.matches(':focus-visible')) return
    const box = element.getBoundingClientRect()
    show(box.x + box.width / 2, box.y)
  })
  element.addEventListener('blur', hideTip)
  return element
}

// Times

const never = value => !value || value.startsWith('0001-')
export const isUTC = () => settings.get('timezone', 'local') === 'UTC'
export const zone = () => isUTC() ? 'UTC' : Intl.DateTimeFormat().resolvedOptions().timeZone
export function time(value) {
  if (never(value)) return 'never'
  return new Intl.DateTimeFormat('en-GB', {
    day: '2-digit', month: 'short', year: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit', timeZone: isUTC() ? 'UTC' : undefined,
  }).format(new Date(value)).replace(',', '')
}
export function duration(seconds) {
  let rest = Math.round(Math.abs(seconds))
  const parts = []
  for (const [unit, size] of [['d', 86400], ['h', 3600], ['m', 60], ['s', 1]]) {
    if (rest >= size && parts.length < 2) parts.push(Math.floor(rest / size) + unit)
    rest %= size
  }
  return parts.join(' ') || '0s'
}
// exactDuration leaves out nothing, for what someone wrote or may use again.
export function exactDuration(seconds) {
  let rest = Math.round(seconds * 1000)
  const parts = []
  for (const [unit, size] of [['d', 86400000], ['h', 3600000], ['m', 60000], ['s', 1000], ['ms', 1]]) {
    if (rest >= size) parts.push(Math.floor(rest / size) + unit)
    rest %= size
  }
  return parts.join(' ') || '0s'
}
export const since = value => duration((Date.now() - new Date(value)) / 1000)
const offset = date => isUTC() ? 0 : date.getTimezoneOffset() * 60000
// Texts of the fields datetime-local, in the chosen time zone.
export const toField = date => new Date(date - offset(date)).toISOString().slice(0, 16)
export const fromField = text => isUTC() ? new Date(text + 'Z') : new Date(text)

// Labels

export const operators = ['=', '!=', '=~', '!~']
const plainName = /^[a-zA-Z_][a-zA-Z0-9_]*$/
export const matcherText = m => (plainName.test(m.name) ? m.name : JSON.stringify(m.name)) + m.op + JSON.stringify(m.value)
export const fromAPI = m => ({ name: m.name, value: m.value, op: m.isRegex ? (m.isEqual === false ? '!~' : '=~') : (m.isEqual === false ? '!=' : '=') })
export const toAPI = m => ({ name: m.name, value: m.value, isRegex: m.op.endsWith('~'), isEqual: !m.op.startsWith('!') })
// quoteMeta makes a regular expression that only matches a text.
export const quoteMeta = text => text.replace(/[\\.+*?()|[\]{}^$]/g, '\\$&')
const unquote = text => {
  if (!text.startsWith('"')) return text
  try { return JSON.parse(text) } catch { return text.slice(1, -1) }
}
// parseFilter reads matchers, such as team="db", severity=~"page|high", in braces or not. The
// rest is words to search.
export function parseFilter(text) {
  const matchers = []
  const rest = text.replace(/("(?:[^"\\]|\\.)*"|[^\s=!~,{}"]+)\s*(=~|!~|!=|=)\s*("(?:[^"\\]|\\.)*"|[^\s,{}"]*)/g, (_, name, op, value) => {
    matchers.push({ name: unquote(name), op, value: unquote(value) })
    return ' '
  })
  const plain = rest.split(/[\s,{}]+/).filter(Boolean)
  return { matchers, plain, words: plain.map(word => word.toLowerCase()) }
}
// withMatcher adds a label to a filter that does not have it yet.
export function withMatcher(text, name, value) {
  const filter = text.trim()
  if (parseFilter(filter).matchers.some(m => m.name === name && m.op === '=' && m.value === value)) return filter
  return (filter && filter + ', ') + matcherText({ name, op: '=', value })
}
// labelFilter returns a function that tells whether labels match, and throws if a regular
// expression is invalid.
export function labelFilter(text) {
  const { matchers, words } = parseFilter(text)
  const tests = matchers.map(({ name, op, value }) => {
    if (!op.endsWith('~')) return labels => ((labels[name] ?? '') === value) === (op === '=')
    const insensitive = value.startsWith('(?i)')
    const expression = new RegExp(`^(?:${insensitive ? value.slice(4) : value})$`, insensitive ? 'i' : '')
    return labels => expression.test(labels[name] ?? '') === (op === '=~')
  })
  return (labels, ...others) => tests.every(test => test(labels)) && (words.length === 0 || (() => {
    const all = [...Object.entries(labels).map(([name, value]) => `${name}: ${value}`), ...others].join('\n').toLowerCase()
    return words.every(word => all.includes(word))
  })())
}

// Parts of the pages

export const field = (label, input, className = '') => h('label', { class: 'field ' + className }, h('span', {}, label), input)
export const select = (label, options, value, onchange) => field(label, h('select', { value, onchange: e => onchange(e.target.value) },
  options.map(([key, text]) => h('option', { value: key }, text))))
export const search = (label, placeholder, value, oninput) => field(label, h('input', {
  type: 'search', value, placeholder, spellcheck: 'false', autocomplete: 'off', oninput: e => oninput(e.target.value),
}), 'grow')
export const button = (text, onclick, className = '', iconName) => h('button', { type: 'button', class: 'button ' + className, onclick }, iconName && icon(iconName), text)
export const badge = (text, state = '') => h('span', { class: 'badge ' + state }, text)
export const facts = rows => h('dl', { class: 'facts' }, rows.filter(row => row && row[1] !== undefined).map(([name, ...value]) => [h('dt', {}, name), h('dd', {}, value)]))
export const labelChips = (labels, onclick) => h('div', { class: 'chips' }, Object.entries(labels).sort(([a], [b]) => a < b ? -1 : 1).map(([name, value]) => onclick
  ? h('button', { type: 'button', class: 'chip', title: 'Add to the filter', onclick: () => onclick(name, value) }, `${name}: ${value}`)
  : h('span', { class: 'chip' }, `${name}: ${value}`)))
export const matcherChips = matchers => h('span', { class: 'chips' }, matchers.map(m => h('span', { class: 'chip' }, matcherText(m))))
// An address of an alert may be anything: only follow web pages.
export const link = address => /^https?:\/\//i.test(address) ? h('a', { href: address, rel: 'noreferrer' }, address) : address
// runbook is a clear link to what helps to solve an alert. A rule may still have a template in it.
export function runbook(annotations = {}) {
  const address = [annotations.runbook_url, annotations.runbook].map(text => String(text ?? '').trim()).find(text => /^https?:\/\/[^\s<>"{}]+$/i.test(text))
  return address && h('a', { class: 'button filled', href: address, target: '_blank', rel: 'noopener noreferrer' }, icon('book'), 'Runbook')
}
export const annotated = text => h('span', {}, String(text).split(/(https?:\/\/[^\s<>"]+)/i).map((part, i) => {
  if (i % 2 === 0) return part
  const address = withoutEnd(part)
  return [link(address), part.slice(address.length)]
}))
// withoutEnd removes what belongs to the sentence around an address, and not to it.
function withoutEnd(address) {
  for (;;) {
    const last = address.at(-1)
    if (!'.,;:!?\''.includes(last) && !(last === ')' && address.split(')').length > address.split('(').length)) return address
    address = address.slice(0, -1)
  }
}

// fold is a line that opens. The opened ones are kept by the page.
export function fold(page, key, { name, badges = [], state, content, block = false }) {
  const open = page.opened.has(key)
  const head = h('button', {
    type: 'button', class: 'fold', 'aria-expanded': String(open), 'data-key': key,
    onclick: () => { open ? page.opened.delete(key) : page.opened.add(key); page.draw() },
  }, h('span', { class: 'name' }, name), badges, icon('down'))
  return h('div', { class: (block ? 'block ' : `item ${state ?? ''} `) + (open ? 'open' : '') }, head, open && content())
}

export function dialog(title, content, className = '') {
  const box = h('dialog', { class: className, 'aria-labelledby': 'dialog-title', onclose: () => box.remove() })
  box.append(h('div', { class: 'dialog-title' }, h('h2', { id: 'dialog-title' }, title),
    h('button', { type: 'button', 'aria-label': 'Close', onclick: () => box.close() }, icon('close'))), content(box))
  document.body.append(box)
  box.showModal()
  return box
}

export function confirm(title, text, action, run) {
  dialog(title, box => h('div', { class: 'form' }, h('p', {}, text), h('div', { class: 'actions' },
    button('Cancel', () => box.close(), 'plain'), button(action, () => { box.close(); run() }, 'danger'))), 'small')
}

export const count = (n, one, many = one + 's') => `${n} ${n === 1 ? one : many}`

// selecting tells whether a text of an element is selected, to not take it away. It is only true
// for a while: a forgotten selection must not hide the changes.
let selectedSince
export function selecting(element) {
  const selection = getSelection()
  const now = Date.now()
  if (selection.isCollapsed || !element.contains(selection.anchorNode)) selectedSince = undefined
  else if (now - (selectedSince ??= now) < 10000) return true
  selectedSince = undefined
  return false
}

// keepFocus returns a function that gives the focus back to the same control, once the content is
// new: the one with its key, or else at the same place of the same opened line.
export function keepFocus(content) {
  const active = document.activeElement
  if (!active || !content.contains(active)) return () => {}
  const byKey = key => [...content.querySelectorAll('[data-key]')].find(e => e.dataset.key === key)
  const controls = area => [...area.querySelectorAll('a[href], button, input, select, textarea, [tabindex]')]
  const { key } = active.dataset
  const line = key ? undefined : active.closest('.open')
  const lineKey = line?.querySelector('[data-key]')?.dataset.key
  const place = controls(line ?? content).indexOf(active), text = active.textContent
  return () => {
    let next = key && byKey(key)
    if (!key) {
      const head = lineKey && byKey(lineKey)
      const all = controls(head?.parentElement ?? content)
      next = all[place]?.textContent === text ? all[place] : all.find(e => text && e.textContent === text) ?? head
    }
    next?.focus({ preventScroll: true })
  }
}

// The theme and the time zone

const systemTheme = matchMedia('(prefers-color-scheme: dark)')
function applyTheme() {
  const theme = settings.get('theme', 'system')
  document.documentElement.dataset.theme = theme === 'system' ? (systemTheme.matches ? 'dark' : 'light') : theme
}
export function startTheme() {
  systemTheme.addEventListener('change', applyTheme)
  applyTheme()
}
export function openSettings(changed) {
  dialog('Settings', () => h('div', { class: 'form' },
    select('Theme', [['system', 'Same as the system'], ['light', 'Light'], ['dark', 'Dark']], settings.get('theme', 'system'), v => { settings.set('theme', v); applyTheme() }),
    select('Time zone', [['local', 'This browser: ' + Intl.DateTimeFormat().resolvedOptions().timeZone], ['UTC', 'UTC']], settings.get('timezone', 'local'), v => { settings.set('timezone', v); changed() })), 'small')
}
