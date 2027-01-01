import { button, dialog, field, fromField, h, icon, operators, settings, toAPI, toast, toField } from './lib.js'

const durations = [['30m', 30], ['1h', 60], ['2h', 120], ['4h', 240], ['8h', 480], ['1d', 1440], ['1w', 10080]]

// silenceForm asks for a silence. Its values are those of a silence to change, or what is known of
// a new one. The options are:
// - save(silence): sends it, and throws an error to show;
// - preview(matchers): returns an element with the alerts that match;
// - live: shows the preview at once, and after each change;
// - extra: an element to add, or nothing;
// - before: the same, at the top;
// - when: { fields, read } replaces the start and the end by other fields, whose values read returns;
// - texts: other words than those of a silence;
// - author: who is logged in, if it cannot be chosen.
export function silenceForm(values, { save, preview, live, extra, before, when, texts = {}, author: user }) {
  const now = new Date()
  const starts = new Date(values.startsAt ?? now), ends = new Date(values.endsAt ?? now.getTime() + 2 * 3600000)
  const input = (value, props = {}) => h('input', { value, required: true, autocomplete: 'off', ...props })
  const [start, end] = [input(toField(starts), { type: 'datetime-local' }), input(toField(ends), { type: 'datetime-local' })]
  const author = input(user || (values.createdBy ?? settings.get('author', '')), { readonly: Boolean(user) })
  const comment = h('textarea', { required: !texts.comment }, values.comment ?? '')
  const rows = h('div'), previewed = h('div'), failure = h('p', { class: 'failure', role: 'alert' })
  // A field removes the line breaks of its value: as long as nobody changes it, the exact value is kept.
  const exactly = new WeakMap()
  const addRow = (m = { name: '', op: '=', value: '' }) => {
    const row = h('div', { class: 'matcher' },
      field('Label', input(m.name, { class: 'label-name', spellcheck: 'false' })),
      field('Operator', h('select', { value: m.op }, operators.map(op => h('option', { value: op }, op)))),
      field('Value', input(m.value, { required: false, class: 'label-value', spellcheck: 'false' }), 'value'),
      h('button', { type: 'button', 'aria-label': 'Remove the matcher', onclick: () => { row.remove(); if (!rows.children.length) addRow(); if (live) show(); else previewed.replaceChildren() } }, icon('close')))
    rows.append(row)
    const value = row.querySelector('.label-value')
    exactly.set(value, { shown: value.value, value: m.value })
  }
  ;(values.matchers?.length ? values.matchers : [undefined]).forEach(m => addRow(m))
  const valueOf = field => field.value === exactly.get(field).shown ? exactly.get(field).value : field.value
  const read = () => [...rows.children].map(row => ({ name: row.querySelector('.label-name').value.trim(), op: row.querySelector('select').value, value: valueOf(row.querySelector('.label-value')) }))
  const show = () => {
    const next = preview(read())
    if (previewed.firstChild !== next) previewed.replaceChildren(next) // The same one is not read aloud again.
  }
  // The seconds are not in the fields: without a change, keep the exact time.
  const exact = (field, original, given) => given && field.value === toField(original) ? given : fromField(field.value).toISOString()

  // When the clocks go back, two times have the same text: a duration gives the right one.
  let chosenEnd
  const endOf = () => chosenEnd && end.value === toField(chosenEnd) ? chosenEnd.toISOString() : exact(end, ends, values.endsAt ?? ends.toISOString())

  dialog(values.id ? texts.edit ?? 'Edit the silence' : texts.create ?? 'New silence', box => {
    const submit = h('button', { type: 'submit', class: 'button filled' }, values.id ? 'Save' : 'Create')
    return h('form', {
      class: 'form', oninput: e => { if (live) show(); else if (rows.contains(e.target)) previewed.replaceChildren() }, // The old one is for other labels.
      onsubmit: async e => {
        e.preventDefault()
        submit.disabled = true
        failure.textContent = ''
        if (!user) settings.set('author', author.value)
        try {
          await save({
            matchers: read().map(toAPI), createdBy: author.value, comment: comment.value, ...when ? when.read() : {
              annotations: values.annotations,
              startsAt: values.startsAt || start.value !== toField(starts) ? exact(start, starts, values.startsAt) : new Date().toISOString(), endsAt: endOf(),
            },
          })
          box.close()
          toast(values.id ? texts.changed ?? 'The silence is changed.' : texts.created ?? 'The silence is created.')
        } catch (error) {
          failure.textContent = error.message
          submit.disabled = false
        }
      },
    },
    before,
    when ? when.fields : [h('div', { class: 'row' }, field('Start', start), field('End', end)),
    h('div', { class: 'chips', role: 'group', 'aria-label': 'Duration' }, durations.map(([text, minutes]) => h('button', {
      type: 'button', class: 'chip', onclick: () => { chosenEnd = new Date(fromField(start.value).getTime() + minutes * 60000); end.value = toField(chosenEnd) },
    }, text)))],
    h('fieldset', {}, h('legend', {}, 'Alerts to mute: those that match all these labels'), rows, button('Add a label', () => addRow(), 'plain', 'plus')),
    h('div', { class: 'row' }, field(texts.author ?? 'Created by', author)),
    field(texts.comment ?? 'Comment', comment),
    extra, previewed, failure,
    h('div', { class: 'actions' }, !live && button('Preview the alerts', show, 'plain'), button('Cancel', () => box.close()), submit))
  })
  if (live) show()
}
