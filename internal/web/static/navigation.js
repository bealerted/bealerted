// The bar with the links to the other programs, the same on all the pages for the team.
import { api, h } from './lib.js'

// here tells which link leads to this page: the one with the longest path that it is under, as a proxy
// may give several programs on one name.
function here(links) {
  const page = location.pathname.replace(/\/?$/, '/')
  const under = links.map(link => new URL(link.url)).filter(u => u.origin === location.origin).map(u => u.pathname.replace(/\/?$/, '/')).filter(path => page.startsWith(path))
  const longest = under.sort((a, b) => b.length - a.length)[0]
  return links.findIndex(link => new URL(link.url).origin === location.origin && new URL(link.url).pathname.replace(/\/?$/, '/') === longest)
}

let known = false // The links are only asked once for a page.

// showNavigation asks for the links once the page knows who opened it. The path is the one of the API
// of the program.
export async function showNavigation(path) {
  if (known) return
  let links
  try {
    ({ links } = await api(path + 'navigation'))
  } catch {
    return // The page works without it.
  }
  if (known) return // Asked twice at the same time.
  known = true
  if (!links.length) return
  const current = here(links)
  document.querySelector('.header').before(h('nav', { id: 'programs', 'aria-label': 'Programs' },
    links.map((link, i) => h('a', { href: link.url, 'aria-current': i === current ? 'page' : undefined }, link.title))))
  document.querySelector('#programs [aria-current]')?.scrollIntoView({ block: 'nearest', inline: 'nearest' }) // On a small screen.
}
