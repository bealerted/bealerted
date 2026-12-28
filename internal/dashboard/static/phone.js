// What makes the page an application on a phone: see manifest.json and worker.js.
import { button, h, settings } from './lib.js'

// installed tells whether the page was opened as an application, without the bars of the browser.
const installed = () => matchMedia('(display-mode: standalone)').matches || navigator.standalone === true

let invitation // What the browser gives to install the page, if it can.
addEventListener('beforeinstallprompt', e => {
  e.preventDefault() // It would ask everyone. The settings have a button.
  invitation = e
})
addEventListener('appinstalled', () => { invitation = undefined })

// startPhone also gives its colors to the bar of the phone, which are those of the header.
export function startPhone() {
  // Without it, the page only has no message of its own when it cannot be opened.
  // The address of the page may have a password, which a browser refuses here.
  navigator.serviceWorker?.register(new URL('worker.js', location.origin + location.pathname)).catch(() => {})
  const color = document.querySelector('meta[name="theme-color"]')
  const draw = () => { color.content = getComputedStyle(document.documentElement).getPropertyValue('--block').trim() }
  new MutationObserver(draw).observe(document.documentElement, { attributeFilter: ['data-theme'] })
  draw()
}

const lastView = settings.get('app_view', '')
export const rememberView = name => { if (installed()) settings.set('app_view', name) }
// openLastView is for an application, which always opens at the same address: a phone often closes it.
export function openLastView() {
  if (installed() && lastView && !location.hash) location.replace('#/?' + new URLSearchParams({ view: lastView }))
}

// phoneSettings are for the window of the settings.
export function phoneSettings() {
  if (installed()) return []
  const text = !window.isSecureContext ? 'This page can be an application on a phone, but only with HTTPS.'
    : invitation ? 'This page can be an application, with its own icon.'
    : 'On a phone, this page can be an application: choose "Add to Home screen" in the menu of the browser.'
  const box = h('div', { class: 'signals', role: 'group', 'aria-label': 'Application' }, h('small', {}, text),
    window.isSecureContext && invitation && button('Install', async () => {
      const asked = invitation
      invitation = undefined // It only works once.
      await asked.prompt()
      box.remove()
    }))
  return [box]
}
