// Waits for ba-dashboard, for a page that worker.js gives while it cannot be reached.
const interval = 5000
const cause = document.getElementById('cause'), tried = document.getElementById('tried')

let asking = false
async function again() {
  if (asking) return
  asking = true
  cause.textContent = navigator.onLine ? 'ba-dashboard does not answer.' : 'This device has no network.'
  try {
    const { status } = await fetch(location.pathname, { cache: 'no-store', signal: AbortSignal.timeout(15000) })
    if (![502, 503, 504].includes(status)) return location.reload() // Also if it asks for a password.
  } catch { /* It is tried again. */ }
  asking = false
  tried.textContent = 'Last try at ' + new Date().toLocaleTimeString('en-GB')
}

document.getElementById('again').addEventListener('click', again)
addEventListener('online', again)
addEventListener('offline', again)
document.addEventListener('visibilitychange', () => { if (!document.hidden) again() })
setInterval(again, interval)
