import { api, button, field, h } from './lib.js'

// refusals are the reasons that the program gives when someone comes back from the provider.
const refusals = {
  refused: 'Your account cannot open this page: ask to be added to one of its groups.',
  unavailable: 'The login server does not answer. Try again later.',
  failed: 'The login failed. Try again, or ask to look at the log of this program.',
}
const other = 'ba-login' // The name of the window that logs in for this page.
const place = 'login-from'

// comeBack restores what the page showed before the provider, and returns why it refused.
function comeBack() {
  const asked = new URLSearchParams(location.search), reason = asked.get('login')
  if (reason) {
    asked.delete('login')
    history.replaceState(null, '', location.pathname + (asked.size ? '?' + asked : '') + location.hash)
    return Object.hasOwn(refusals, reason) ? reason : ''
  }
  const from = sessionStorage.getItem(place)
  sessionStorage.removeItem(place)
  if (from && !location.hash) location.replace(from)
  return ''
}

// startLogin shows a form each time that the server asks for a login. What the page showed is
// hidden until then. It calls again once the same person is back; for someone else, the page
// starts again. The path is the one of the API of the program.
export function startLogin(path, again) {
  let user, box
  let reason = comeBack()
  // The program may be behind a prefix: see api.
  const root = new URL('../', location.origin + location.pathname), page = location.pathname.slice(root.pathname.length)
  const back = who => {
    if (user !== undefined && user !== who) return location.reload()
    const dialog = box
    box = undefined
    dialog.close()
    document.body.classList.remove('logged-out')
    again()
  }

  // provider opens the page of the provider. In another window if this one shows something, as
  // someone may have started to write there.
  const provider = name => h('a', {
    class: 'button filled',
    href: new URL(path + 'provider-login?' + new URLSearchParams({ page, ...reason === 'refused' && { other: 1 } }), root).href,
    onclick: e => {
      if (user !== undefined && open(e.currentTarget.href, other, 'popup,width=520,height=720')) return e.preventDefault()
      if (location.hash) sessionStorage.setItem(place, location.hash)
    },
  }, 'Log in with ' + name)

  const passwordForm = failure => {
    const input = props => h('input', { required: true, ...props })
    const name = input({ autocomplete: 'username', autocapitalize: 'none', spellcheck: 'false', value: user ?? '' })
    const password = input({ type: 'password', autocomplete: 'current-password' })
    const submit = h('button', { type: 'submit', class: 'button filled' }, 'Log in')
    const form = h('form', {
      class: 'form',
      onsubmit: async e => {
        e.preventDefault()
        submit.disabled = true
        failure.textContent = ''
        try {
          const answer = await api(path + 'login', {
            method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ user: name.value, password: password.value, page: new URL('./', location).pathname }),
          })
          back(answer.user)
        } catch (e) {
          failure.textContent = e.message
          password.select()
        } finally {
          submit.disabled = false
        }
      },
    }, field('Name', name), field('Password', password), !failure.parentNode && failure, h('div', { class: 'actions' }, submit))
    return [form, user ? password : name]
  }

  addEventListener('login-needed', async () => {
    document.body.classList.add('logged-out')
    if (box) return
    // Nothing else can be done on the page: the Escape key brings the form back.
    const dialog = h('dialog', { class: 'small', 'aria-labelledby': 'login-title', onclose: () => box === dialog ? dialog.showModal() : dialog.remove() },
      h('div', { class: 'dialog-title' }, h('h2', { id: 'login-title' }, 'Log in')))
    box = dialog
    let ways = { password: true }
    try { ways = await api(path + 'login') } catch { /* The form tells what is wrong. */ }
    const failure = h('p', { class: 'failure', role: 'alert' })
    const link = ways.provider && provider(ways.provider)
    if (link) dialog.append(h('div', { class: 'form' }, failure, link, ways.password && h('p', { class: 'or' }, 'Or with a password')))
    const [form, first] = ways.password ? passwordForm(failure) : []
    if (form) dialog.append(form)
    document.body.append(dialog)
    dialog.showModal()
    failure.textContent = refusals[reason] ?? ''
    ;(link || first).focus()
  })

  // The other window may have logged in.
  addEventListener('focus', async () => {
    if (!box || user === undefined) return
    try {
      const { user: who } = await api(path + 'login')
      if (who && box) back(who)
    } catch { /* The next focus tries again. */ }
  })

  // session tells who is logged in, and returns what the header shows of it.
  return session => {
    if (window.name === other && opener) close() // The other page goes on.
    user = session.user
    reason = ''
    return session.accounts ? [
      h('span', { class: 'user', title: session.canEdit ? 'Logged in' : 'Logged in, can only read' }, user),
      button('Log out', async () => {
        try { await api(path + 'logout', { method: 'POST' }) } finally { location.reload() }
      }, 'plain'),
    ] : []
  }
}
