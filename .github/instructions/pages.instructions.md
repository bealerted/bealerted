---
applyTo: "internal/**/static/**"
---

- Plain HTML, CSS and JavaScript modules: no framework, no dependency, no build step.
- Create elements with `h()` of `lib.js`. Never write to `innerHTML`: the text of an alert comes from anyone.
- The security policy refuses scripts and styles written in the page.
- Use relative addresses: a proxy may add a path.
- Use the colors of `style.css`, for the light and dark themes. A color never carries a meaning alone.
- A page works with the keyboard and at a width of 320 pixels. Its test is in `test/ui/`.
