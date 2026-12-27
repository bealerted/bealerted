---
applyTo: "**/*.go"
---

- Read a configuration with `document.Parser`: `Fields`, `Required`, `Errorf` on the node, so that the error has its line.
- Connect to a server with `internal/httpclient`, never with `http.DefaultClient`.
- Give a `context.Context` to what waits, and stop each goroutine before the function that started it returns.
- Check every error. Log with the `slog.Logger` that is given, never with a global one.
- A new address of the API needs the passwords and accounts, like the others. A `GET` changes nothing.
- A state that must survive a restart also needs the reload, and the reading of its previous format.
