# BeAlerted

Open source alerting in Go for Prometheus, VictoriaMetrics and VictoriaLogs. `bealerted` replaces vmalert and
Alertmanager. The `ba-*` programs around it only need `bealerted`, never each other.

- `cmd/<program>`: entry points, without logic. `internal/<feature>`: the code. `test/`: all the tests.
- Shared code to reuse: `internal/program` (service of a `ba-*` program), `internal/watch` (servers and alerts),
  `internal/httpclient` (connections and secrets), `internal/document` (reading YAML), `internal/web` (pages).

## Rules

- Write code, comments and documentation in simple English. Comments tell why, not what.
- Make the smallest change that works. Add no dependency without asking.
- When in doubt about a behavior, do what Prometheus and Alertmanager do.
- An error or a partial answer never means that an alert is over, or that all is well.
- Never put a password, a token or the address of a notification channel in a log, an error or a test.
- An invalid configuration changes nothing, and its error names the field.
- A new setting goes to the configuration file first, and to `README.md`.

## Commands

- One test: `go test ./test -run 'TestName'`. All the checks, a few minutes: `make check`.
- Format with `make fmt`. Commit with `git commit -s`.
