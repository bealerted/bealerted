// The logo and the colors of a screen, which are only around its alerts.
const root = document.documentElement
const images = {}
let worn = [], current

// dress gives its colors to the page. A screen without any has those of its theme.
export function dress(look, theme) {
  root.dataset.theme = look?.theme ?? theme
  const colors = look?.colors ?? {}
  for (const name of worn) if (!(name in colors)) root.style.removeProperty(name)
  for (const [name, color] of Object.entries(colors)) root.style.setProperty(name, color)
  worn = Object.keys(colors)
  document.body.classList.toggle('band', '--header' in colors)
  current = look?.logo
}

// logo is the same element at each second, so that it is only loaded once.
export function logo() {
  if (!current) return ''
  const address = current
  if (!images[address]) {
    const image = images[address] = document.createElement('img')
    image.className = 'logo'
    image.alt = ''
    image.src = address
    // Nobody loads the page of a screen again.
    image.onerror = () => setTimeout(() => { if (images[address] === image) delete images[address] }, 10000)
  }
  return images[address]
}
