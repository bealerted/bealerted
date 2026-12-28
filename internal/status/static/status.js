// The server writes the whole page. This keeps it up to date, and tells when it no longer is.
const interval = 30000
const lost = document.getElementById('lost')
const parts = ['summary', 'incidents', 'products', 'planned', 'history']
let updatedAt = new Date()

// The times are those of the customer.
const format = new Intl.DateTimeFormat(document.documentElement.lang, { dateStyle: 'medium', timeStyle: 'short' })
// A day is the one of the products, not of the customer.
const dayFormat = new Intl.DateTimeFormat(document.documentElement.lang, { dateStyle: 'medium', timeZone: 'UTC' })
const percentFormat = new Intl.NumberFormat(document.documentElement.lang, { style: 'percent', maximumFractionDigits: 2 })
const compactFormat = new Intl.NumberFormat(document.documentElement.lang, { maximumSignificantDigits: 4, notation: 'compact' })
// The number of a measure. A very small one is unreadable without an exponent.
function number({ value, dataset: { decimals } }) {
  const n = Number(value)
  if (decimals) return n.toLocaleString(document.documentElement.lang, { minimumFractionDigits: decimals, maximumFractionDigits: decimals })
  return n !== 0 && Math.abs(n) < 0.0001 ? n.toExponential(2) : compactFormat.format(n)
}
const setLost = yes => { lost.hidden = !yes; document.body.classList.toggle('lost', yes) }
const localize = inside => {
  inside.querySelectorAll('time[datetime]').forEach(t => { t.textContent = (t.dateTime.length === 10 ? dayFormat : format).format(new Date(t.dateTime)) })
  inside.querySelectorAll('data').forEach(d => { d.textContent = d.classList.contains('number') ? number(d) : percentFormat.format(d.value / 100) })
}

async function refresh() {
  try {
    // Without the password that the address may have, which fetch refuses.
    const response = await fetch(location.origin + location.pathname, { signal: AbortSignal.timeout(15000) })
    const next = new DOMParser().parseFromString(await response.text(), 'text/html')
    // A proxy may answer with its own page.
    if (!response.ok || parts.some(id => !next.getElementById(id))) throw new Error('not the page')
    localize(next)
    for (const id of parts) {
      const [now, then] = [document.getElementById(id), next.getElementById(id)]
      // What the customer opened stays open.
      const opened = new Set([...now.querySelectorAll('details[open]')].map(e => e.dataset.id))
      then.querySelectorAll('details').forEach(e => { e.open = opened.has(e.dataset.id) })
      if (now.innerHTML === then.innerHTML) continue
      const focused = now.contains(document.activeElement) && document.activeElement.closest('summary')?.parentElement.dataset.id
      now.replaceChildren(...then.childNodes)
      if (focused) [...now.querySelectorAll('details')].find(e => e.dataset.id === focused)?.querySelector('summary').focus({ preventScroll: true })
    }
    document.title = next.title
    updatedAt = new Date()
    setLost(false)
  } catch {
    lost.querySelector('time').textContent = format.format(updatedAt)
    setLost(true)
  }
}

localize(document)
setInterval(refresh, interval)
// A browser stops the pages that nobody looks at.
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh() })
