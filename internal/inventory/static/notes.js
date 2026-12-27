import { annotated, api, badge, button, count, h, link, since, time } from './lib.js'

// The release notes of the versions between the one that runs and the latest one. They are read once,
// when the page opens: each time is a request to the server of the project.
let shown, answer, failure

export const notesAddress = name => '#/notes?' + new URLSearchParams({ service: name })
export const notesOf = () => location.hash.startsWith('#/notes?') ? new URLSearchParams(location.hash.split('?')[1]).get('service') : undefined

export function openNotes(root, name, draw) {
  shown = name
  ;[answer, failure] = [undefined, undefined]
  draw()
  if (name === undefined) return
  api(root + 'notes?' + new URLSearchParams({ service: name })).then(got => [got], e => [undefined, e.message]).then(result => {
    if (shown !== name) return
    ;[answer, failure] = result
    draw()
  })
}

const names = list => list.map(v => v.version).join(', ')

export function drawNotes(root, draw) {
  const back = h('a', { href: '#/' }, 'All the services')
  if (failure) return h('div', {}, h('p', {}, back), h('p', { class: 'notice error' }, failure), button('Try again', () => openNotes(root, shown, draw)))
  if (!answer) return h('div', {}, h('p', {}, back), h('p', { class: 'block empty' }, 'Reading the notes of the project…'))
  const { title, running, latest, versions, warning, readAt, error } = answer
  const none = versions.filter(v => v.missing === 'none'), unread = versions.filter(v => v.missing === 'unread')
  document.title = `Release notes of ${title} - ba-inventory`
  return h('div', { class: 'notes' }, h('p', {}, back),
    h('section', { class: 'block notes-head' }, h('h1', {}, 'Release notes of ' + title),
      h('p', {}, versions.length ? [count(versions.length, 'version'), ' after ', h('b', {}, running), ', which runs, up to ', h('b', {}, latest), '. The newest is first.'] : [h('b', {}, running), ' is the latest version.'])),
    error && h('p', { class: 'notice error' }, h('b', {}, `These are the notes of ${time(readAt)}, and some versions may be missing. `), error),
    none.length > 0 && h('p', { class: 'notice' }, h('b', {}, `The project wrote no notes for ${count(none.length, 'version')}: `), names(none)),
    unread.length > 0 && h('p', { class: 'notice error' }, h('b', {}, `The notes of ${count(unread.length, 'version')} are not here, as there are too many: `), names(unread)),
    warning && h('p', { class: 'notice' }, warning),
    versions.filter(v => !v.missing).map(v => h('details', { class: 'block', open: true },
      h('summary', {}, h('h2', {}, v.version), v.publishedAt && h('span', { title: time(v.publishedAt) }, `${since(v.publishedAt)} ago`)),
      v.link && h('p', {}, link(v.link)),
      // It is written by others: only a text.
      h('div', { class: 'note' }, annotated(v.text)),
      v.cut && h('p', {}, badge('The rest is too long', 'pending')))))
}
