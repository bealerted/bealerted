# Security policy

## Supported versions

Only the latest release receives security fixes. While a pre-release such as 1.0.0-rc.1 is newer, the fixes
are in the next pre-release too.

## Reporting a vulnerability

**Do not open a public issue.** Report it privately through GitHub:
[Report a vulnerability](https://github.com/bealerted/bealerted/security/advisories/new).

Please include:

- the output of `bealerted version` and the operating system;
- the relevant configuration, without secrets (passwords, tokens, webhook
  URLs);
- the steps to reproduce, and what an attacker gains.

AI tools are allowed to find vulnerabilities and write reports. Reproduce the
problem yourself before reporting it: unverified reports may be closed.

You should get a first answer within a week. Please keep the vulnerability
private until a fix is available. The advisory is then published with credit to
the reporter, unless they prefer otherwise.

## Scope

In scope, as the corresponding features are added:

- leaks of secrets in logs, API responses or notifications;
- authentication or authorization bypass;
- injection through alert labels, annotations or templates;
- requests to unintended destinations (SSRF);
- ways for an attacker to suppress alerts or exhaust resources.

Out of scope: vulnerabilities in the data sources or notification services
themselves, and attacks that require write access to the configuration.

## Accepted exceptions

The security alerts below are known and accepted. Any other use of what they report must be
fixed.

### SHA-1 in the requests to OVHcloud

- **Where**: `internal/channels/sms.go`, only to send SMS with OVHcloud.
- **Alert**: CodeQL `go/weak-sensitive-data-hashing`, and gosec in golangci-lint.
- **Why**: the API of OVHcloud requires a SHA-1 signature of each request made with
  application keys. It accepts no other algorithm for them.
- **Risk**: low. The signature covers the time of the request, and is only sent to OVHcloud,
  over HTTPS. SHA-1 protects nothing else in bealerted.
- **To limit it**: give the keys only the right `POST` on `/sms/*/jobs`.
- **Until when**: OVHcloud also has OAuth2, without SHA-1, but it is harder to set up. This
  exception ends if OVHcloud accepts a better signature, or if bealerted moves to OAuth2.
