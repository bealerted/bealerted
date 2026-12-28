# Contributing to bealerted

Thank you for your help. By taking part, you agree to follow the
[code of conduct](CODE_OF_CONDUCT.md).

## Reporting a bug or proposing a feature

Search the [existing issues](https://github.com/bealerted/bealerted/issues)
first, then [open a new one](https://github.com/bealerted/bealerted/issues/new/choose) in English. The
form asks for what we need:

- **Bug:** give the output of `bealerted version`, your operating system, the
  steps to reproduce, what you expected and what happened. Remove passwords,
  tokens and webhook URLs from configurations and logs.
- **Feature:** describe the problem you want to solve. For a large change, wait
  for an agreement on the approach before writing the code.
- **Vulnerability:** do not open an issue, follow the
  [security policy](SECURITY.md).

## Development

You need Go 1.26.12 or later, `make`, and a C compiler for the race detector.

| Path                  | Content                               |
| --------------------- | ------------------------------------- |
| `cmd/<program>/`      | Entry points, without business logic  |
| `internal/<feature>/` | Code of each feature                  |
| `test/`               | Test suites                           |
| `packaging/`, `deploy/` | Packages, service and Docker files  |

```sh
make fmt    # format the code
make check  # formatting, go.mod, go vet, tests and build
make cover  # test coverage
```

`make test` runs the suite in four processes, each with different top-level tests, so that signals
and environment changes stay local. For a single test, use
`go test -race ./test -run '^TestCLIBuild$'`.

The files of the packages are in `packaging/` and `deploy/`. To build and try them:

```sh
make build licenses package        # Debian and RPM packages, in dist/
make image && test/docker/run.sh   # Docker images, such as bealerted:dev, and their test
make image test-chart              # the Helm chart of charts/, in a Kubernetes of kind
make dist DIST_OS=linux            # what a release has for Linux, in dist/
```

The web interface, in `internal/ui/static`, is plain HTML, CSS and JavaScript, without
dependency or build step. After a change, use it in a real browser with `make test-ui`,
which needs Node.js 20 or later and Firefox. `SHOTS=<directory>` also keeps images of the
pages.

CI also tests the Debian package under a real systemd, with `test/systemd/run.sh`. Do not
run this script on your machine: it installs and removes the package.

### CI and releases

Each step of the CI is a target of the `Makefile` or a script, so you can run it on your machine:
`make help` lists them. The check `CI passed` covers all the jobs of `ci.yml`: add a new one to
its list. [golangci-lint](https://golangci-lint.run/), govulncheck and CodeQL also run.

To publish a version, merge its notes in `CHANGELOG.md`, then push a tag such as `v0.1.0` on this
commit of `main`. The workflow Release runs the whole CI again, then publishes the images and the
very files that it tested. The release appears at the end, complete: if a step fails, there is
none, and the workflow can run again. Started by hand, it does everything but publish.

## Tests

Every feature comes with its test suite in `test/<feature>_test.go`, covering
normal use, errors and edge cases. A bug fix comes with a test that fails
without the fix. Tests use the exported API of the packages.

The integration tests need empty servers that are not used for anything else.
Each one is skipped unless its variable is set:

```sh
BEALERTED_TEST_VICTORIAMETRICS_URL=http://localhost:8428 \
BEALERTED_TEST_VICTORIALOGS_URL=http://localhost:9428 \
BEALERTED_TEST_PROMETHEUS_URL=http://localhost:9090 \
BEALERTED_TEST_LOKI_URL=http://localhost:3100 \
BEALERTED_TEST_ALERTMANAGER_URL=http://localhost:9093 \
BEALERTED_TEST_MYSQL_ADDRESS=localhost:3306 \
BEALERTED_TEST_POSTGRESQL_ADDRESS=localhost:5432 \
go test ./test -run Integration -v
```

The completion of ba-tool is tried in bash, zsh and fish, if they are installed.

For the databases of ba-incident, `make test-databases` starts them with Docker, and removes them.

MySQL, or MariaDB, and PostgreSQL need a database, a user and a password that are all
`bealerted`.

## Use of AI

AI tools are explicitly allowed for any contribution: code, tests,
documentation, issues, reviews and translations. bealerted itself is developed
with the help of AI.

The same rules apply however the work was made:

- you are responsible for what you submit: read it, understand it and be able to
  explain it;
- test it, and check the facts and references it contains;
- the sign-off below is yours: a person certifies the contribution, not a tool;
- do not send secrets or private vulnerability details to a service that you do
  not trust with them.

Saying that you used AI is welcome, for example with a `Co-Authored-By` line,
but not required. Contributions are judged on their quality, not on the tools
used.

### GitHub Copilot

The repository has short instructions for Copilot: `.github/copilot-instructions.md` for everything, and
`.github/instructions/` for the Go code, the tests and the pages. The chat of your editor reads them, also with
Copilot Free. This plan has a small allowance each month, so:

- keep the chat for what needs the rules of the project, such as a test or a review of your change. The
  suggestions while you type have their own limit, but do not read these instructions: open a similar file next to yours;
- start a new chat for each subject, and attach the two or three files that matter instead of the whole
  repository;
- run `make check` yourself: it costs nothing.

These files are sent with the requests: keep them short, and only write there what Copilot gets wrong without them.

## Pull requests

1. Fork the repository and create a branch from `main`.
2. Keep each pull request to one subject, and explain why the change is needed.
3. Update the documentation when behavior changes.
4. Check that `make check` passes.
5. Sign off your commits (see below).

New dependencies must be justified in the pull request and have a license
compatible with the AGPL-3.0.

## License of contributions

Contributions are accepted under the license of the project,
[AGPL-3.0-or-later](LICENSE). You keep your copyright: there is no contributor
license agreement (CLA) to sign.

Instead, certify that you have the right to submit your work under the
[Developer Certificate of Origin](https://developercertificate.org/) by signing
off each commit:

```sh
git commit -s
```

This adds a `Signed-off-by` line with your Git name and email address, which
become public. You can use your
[GitHub noreply address](https://docs.github.com/en/account-and-profile/reference/email-addresses-reference).
