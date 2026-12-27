---
applyTo: "test/**/*.go"
---

- Tests are in the package `test` and only use exported names. Never put a `_test.go` next to the code.
- Cover the normal use, the errors and the limits. The test of a bug fails without its fix.
- Reuse the helpers, such as `waitFor`, `freeAddress`, `startReceiver`, `newChatServer` and `startBoard`.
- Wait for a condition with `waitFor`, not for a time. For schedules, use `testing/synctest`.
- Tests run in several processes at once: do not count on a port that was closed to remain free.
