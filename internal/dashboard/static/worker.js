// Works for the page even when it is closed: it shows offline.html when ba-dashboard cannot be reached. It
// never keeps an alert, and never answers instead of the API: an old answer would look like the current one.
const kept = ['offline.html', 'offline.css', 'offline.js', 'logo.svg']
const store = 'ba-dashboard'
// How long the page may take, in ms: a phone often has a network that gives nothing.
const patience = 15000

const addressOf = file => new URL(file, registration.scope).href
const keep = async () => (await caches.open(store)).addAll(kept.map(file => new Request(addressOf(file), { cache: 'no-cache' })))
const fromStore = async file => (await caches.open(store)).match(addressOf(file))

addEventListener('install', event => { skipWaiting(); event.waitUntil(keep()) })
addEventListener('activate', event => event.waitUntil(clients.claim()))

// answer gives what the server has, or else a file of the store.
async function answer(request, file) {
  const late = new Promise((_, reject) => { setTimeout(() => reject(new Error('too late')), patience) })
  try {
    const response = await Promise.race([fetch(request), late])
    // The browser does not ask for a password for what comes from here, so it must do it alone. The page
    // starts this again.
    if (response.status === 401 && request.mode === 'navigate') {
      await registration.unregister()
      return Response.redirect(request.url)
    }
    // A proxy answers these when ba-dashboard is stopped.
    if (![502, 503, 504].includes(response.status)) return response
    return await fromStore(file) ?? response
  } catch (e) {
    const other = await fromStore(file)
    if (!other) throw e
    return other
  }
}

addEventListener('fetch', event => {
  const { request } = event
  const file = request.mode === 'navigate' ? 'offline.html' : kept.find(name => request.url === addressOf(name))
  if (!file) return // The browser does it alone.
  event.respondWith(answer(request, file))
  // An upgrade may have changed them.
  if (request.mode === 'navigate') event.waitUntil(keep().catch(() => {}))
})

// See notify in signals.js.
addEventListener('notificationclick', event => {
  event.notification.close()
  event.waitUntil(clients.matchAll({ type: 'window' }).then(([page]) => page ? page.focus() : clients.openWindow('./')))
})
