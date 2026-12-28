import { api, badge, button, count, h, time } from './lib.js'

// What runs and is not followed. The page only shows lines to copy: it never changes the configuration.
let answer, failure, asked = 0

const foundAddress = '#/found'
export const isFound = () => location.hash.split('?')[0] === foundAddress

export function openFound(root, draw) {
  const mine = ++asked
  ;[answer, failure] = [undefined, undefined]
  draw()
  if (!isFound()) return
  api(root + 'found').then(got => [got], e => [undefined, e.message]).then(result => {
    if (mine !== asked) return
    ;[answer, failure] = result
    draw()
  })
}

// foundProblem tells that a new service may be missing, or nothing.
export function foundProblem(found) {
  if (found?.error) return `The search of the services that run fails${found.readAt ? `, this is what it found on ${time(found.readAt)}` : ''}: ${found.error}`
}

export const foundLink = found => found.count === undefined ? 'Looking for the services that run…'
  : h('a', { href: foundAddress }, found.count > 0 ? `${found.count} found and not followed` : 'All that was found is followed')

export function drawFound(root, draw) {
  const back = h('a', { href: '#/' }, 'All the services'), again = text => button(text, () => openFound(root, draw))
  if (failure) return h('div', {}, h('p', {}, back), h('p', { class: 'notice error' }, failure), again('Try again'))
  if (!answer) return h('div', {}, h('p', {}, back), h('p', { class: 'block empty' }, 'Reading what runs…'))
  const { services, unnamed, followed, ignored, readAt } = answer
  document.title = 'Found and not followed - ba-inventory'
  return h('div', { class: 'notes found' }, h('p', {}, back),
    foundProblem(answer) && h('p', { class: 'notice error' }, foundProblem(answer)),
    h('section', { class: 'block notes-head' }, h('h1', {}, 'Found and not followed'),
      readAt ? h('p', {}, `${count(services.length, 'service')} on ${time(readAt)}. ${count(followed, 'other image')} followed, ${ignored} ignored.`) : !answer.error && h('p', {}, 'Not read yet.'),
      services.length > 0 && h('p', {}, 'Nothing is followed until someone adds these lines to ', h('code', {}, 'services'), ' in the configuration, or the image to ', h('code', {}, 'ignore'), ' of ', h('code', {}, 'find'), '.'),
      unnamed.length > 0 && h('p', {}, 'The image has no name, only an identifier, in: ' + unnamed.join(', ')),
      again('Read again')),
    services.map(one => h('section', { class: 'block notes-head' }, h('h2', {}, one.name), badge(one.ready ? 'Ready' : 'To complete', one.ready ? 'ok' : 'pending'),
      // Names written by others: only a text.
      h('pre', { class: 'note', tabindex: '0', 'aria-label': 'Lines for ' + one.name }, one.lines))))
}
