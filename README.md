# <img src="internal/web/static/logo.svg" width="36" height="36" alt=""> BeAlerted

[![CI](https://github.com/bealerted/bealerted/actions/workflows/ci.yml/badge.svg)](https://github.com/bealerted/bealerted/actions/workflows/ci.yml)
[![License: AGPL v3](https://img.shields.io/badge/license-AGPL--3.0--or--later-blue.svg)](LICENSE)

[Website](https://bealerted.github.io) · [Documentation](https://bealerted.github.io/docs/)

Open source alerting for Prometheus, VictoriaMetrics, VictoriaLogs and Loki. bealerted evaluates
your rules, then groups the alerts and notifies the right people. It replaces
[vmalert](https://docs.victoriametrics.com/victoriametrics/vmalert/),
[Prometheus Alertmanager](https://github.com/prometheus/alertmanager), or both, with the
files you already have.

> [!WARNING]
> **bealerted is young.** Do not rely on it alone for monitoring.

## Status

| Feature | State |
| ------- | ----- |
| Check rule files written for Prometheus or vmalert | Available |
| Query VictoriaMetrics, VictoriaLogs, Prometheus and, from version 0.18.0, [Loki](https://bealerted.github.io/docs/rules.html#loki) | Available |
| Evaluate alerting rules | Available |
| Templates in labels and annotations, and template files | Available |
| [Unit tests of rules](https://bealerted.github.io/docs/unit-tests.html), with the files of promtool and vmalert-tool | Available |
| [Replay](https://bealerted.github.io/docs/replay.html): evaluate new rules in the past | Available |
| Send alerts to an existing Alertmanager | Available |
| [Service discovery](https://bealerted.github.io/docs/configuration.html#discovery) of the data sources and of the Alertmanagers: DNS, Consul, files, HTTP | Available |
| Recording rules, and alert state kept across restarts | Available |
| [Missing data](https://bealerted.github.io/docs/evaluation.html#missing-data): a warning when a rule no longer finds the series that it had | Available |
| [Limit of messages](https://bealerted.github.io/docs/alertmanager.html#limit) for a receiver: past it, one summary replaces the messages | Available |
| [Unstable alerts](https://bealerted.github.io/docs/alertmanager.html#unstable): one message when an alert keeps starting and ending, then one when it is stable again | Available |
| [Noisy alerts](https://bealerted.github.io/docs/web-interface.html#noisy): those that fire the most, end at once or remain for weeks, and what to change in their rules | Available |
| [Related alerts](https://bealerted.github.io/docs/web-interface.html#related): what the alerts that fire together have in common, such as 12 alerts because of `db-1`, and why | Available |
| [Graph of an alert](https://bealerted.github.io/docs/web-interface.html#graph): the values that its rule saw when it fired, and its threshold | Available |
| [Service level objectives](https://bealerted.github.io/docs/rules.html#objectives): give the objective and its queries, in the format of Sloth, and bealerted has the rules and shows the error budget that is left | From version 0.19.0 |
| [Try a rule](https://bealerted.github.io/docs/web-interface.html#try): its graph, and when it would have fired in the last 7 days, before you deploy it | Available |
| [Audit log](https://bealerted.github.io/docs/web-interface.html#audit): who created a silence, changed an incident, corrected the status page, approved an action or reloaded the configuration, and when | Available |
| [AI assistants](#ai-assistants): they read the alerts, the silences, the rules, the incidents and the versions with the Model Context Protocol, and change only what you allow | Available |
| Configuration reload, metrics and API | Available |
| Check an Alertmanager configuration file | Available |
| Receive alerts like Alertmanager, from Prometheus or vmalert | Available |
| Routing, grouping, time intervals and deduplication, like Alertmanager | Available |
| [Notifications](https://bealerted.github.io/docs/channels.html): all the channels of Alertmanager, such as email, Slack, Microsoft Teams, PagerDuty or Jira, and twelve more, such as Matrix, SMS, Signal, Google Chat or ntfy | Available |
| [Test of a receiver](https://bealerted.github.io/docs/channels.html#test), with a command or in ba-ui | Available |
| Silences, with `ba-tool`, `amtool` or the API, and inhibition | Available |
| Silences, alerts and notifications kept across restarts | Available |
| [Debian and RPM packages, Docker image](https://bealerted.github.io/docs/installation.html) | Available |
| [Helm chart](#kubernetes): bealerted and the programs that you choose, in Kubernetes | Available from 0.17.0 |
| [High availability](https://bealerted.github.io/docs/high-availability.html): instances that share silences and notify once | Available |
| [Web interface](https://bealerted.github.io/docs/web-interface.html), ba-ui: overview, alerts and their history, rules, silences, data sources and notifiers | Available |
| [Digests](https://bealerted.github.io/docs/digests.html): the alerts of the last days, sent to a receiver at the times of a cron expression | Available |

bealerted also aims to go beyond what vmalert and Alertmanager offer. The list
is still open: [share your ideas](https://github.com/bealerted/bealerted/issues).

## AI assistants

From version 0.16.0, an assistant that speaks the
[Model Context Protocol](https://modelcontextprotocol.io) can use bealerted, at the address `/mcp`
([documentation](https://bealerted.github.io/docs/ai-assistants.html)):

```sh
claude mcp add --transport http bealerted https://alerts.example.com/mcp \
  --header "Authorization: Basic $(printf '%s' 'alice:password' | base64)"
```

It has the rights of the account that it uses: give it its own, with the role `viewer` if it only reads.
Without accounts nor passwords, no header is needed.

- It reads the alerts and what mutes them, their history, the related and the noisy ones, the silences, the rules, the audit
  log and the state of bealerted, and it can ask who would be notified of an alert.
- It changes nothing by default. The configuration names each change that it can do:

  ```yaml
  mcp:
    allow: [create_silence, end_silence]
  ```

  A silence lasts 24 hours at most, and has at least one exact value, such as `alertname="DiskFull"`. The
  audit log has these changes, under the name of the account.
- Anyone can write the text of an alert, and try to give orders to an assistant. bealerted tells the assistant that
  these texts are only data, and removes the characters that nobody sees. No assistant is safe from such a text:
  allow only the changes that you accept, and keep the confirmation that your assistant asks for.
- What an assistant reads goes to the company that runs its model, unless you run it yourself.

`features: {mcp: false}` disables it.

The other programs answer at `/mcp` too, each one with its own accounts:

| Program | What an assistant reads | Changes that `mcp.allow` can name |
| ------- | ----------------------- | --------------------------------- |
| `ba-dashboard` | The alerts, their history, the views and the silences of all the servers, the state of the servers, the audit log | `create_silence`, `end_silence` |
| `ba-incident` | The alerts, the incidents, those that look alike, the reviews, what to do next, the maintenances, the audit log | `create_incident`, `add_message` (for the team only) |
| `ba-inventory` | The versions, the updates, the vulnerabilities, the certificates, the end of the maintenance, the release notes and the report | None |
| `ba-status` | The products as the team and the customers see them, the audit log. Only with accounts or passwords | None |
| `ba-action` | The actions, their conditions and their runs, the audit log | None: a person approves a run |

No assistant writes to your customers, closes an incident or runs an action. In these programs,
`mcp: {enabled: false}` disables it.

## ba-utils

bealerted works alone. The package `ba-utils` has the programs around it, like `vmutils` for
VictoriaMetrics: same repository, same version, and each one only needs bealerted, never
another program of the package.

| Program | What it does | State |
| ------- | ------------ | ----- |
| `ba-tool` | Command line: check and test your files, replay rules, manage the alerts and the silences, tell who is notified | Available from 0.7.0 |
| `ba-dashboard` | The alerts of one or several bealerted on a single page | [Available from 0.8.0](#ba-dashboard) |
| `ba-display` | Alerts for a wall screen, without scrolling nor clicks, with web widgets and images | [Available from 0.9.0](#ba-display) |
| `ba-incident` | Log of the response to incidents, which suggests the similar ones of the past | [Available from 0.10.0](#ba-incident) |
| `ba-status` | Public status page of your products, driven by the alerts | [Available from 0.11.0](#ba-status) |
| `ba-inventory` | Versions of your services, with alerts for the updates and the vulnerabilities | [Available from 0.12.0](#ba-inventory) |
| `ba-action` | Runs the actions that you define when alerts and metrics meet your conditions | [Available from 0.13.0](#ba-action) |

[Read more about each program](https://bealerted.github.io/docs/programs.html). They come as a
Debian or RPM package and as an archive, both named `ba-utils`. The Docker image of bealerted
also has `ba-tool`. The other programs have their own, such as
`ghcr.io/bealerted/ba-dashboard`.

### ba-dashboard

A web page with the alerts that fire now on several bealerted, each one only once, and their
silences. [Its documentation](https://bealerted.github.io/docs/ba-dashboard.html) has all the
settings.

From version 0.17.0, *Choose cards* silences several cards with one form. Before you create the silence, it shows
which alerts will be silenced, and the others that its labels also match.

```yaml
# ba-dashboard.yml
servers:
  - name: paris
    url: http://localhost:8880 # or unix:///run/bealerted/bealerted.sock
    external_url: https://alerts.example.com # optional: for the links to ba-ui
  - name: lyon # the instances of a cluster: another one answers if the first one stops
    urls: [https://lyon-1.example.com:8880, https://lyon-2.example.com:8880]
    basic_auth: { username: dashboard, password_file: password.txt }
refresh_interval: 15s
group_by: [alertname] # the labels that make a card
views: # optional, from 0.17.0: choices of alerts, such as one for each team
  - name: database # its address: /ba-dashboard/#/?view=database
    title: Database team
    matchers: [team="db"]
    min_level: medium # optional: neither the less serious alerts, nor those without a level
    servers: [paris] # optional: all of them by default
    group_by: [alertname, cluster] # optional
read_only: false # true refuses to change the silences, to create incidents, and to approve anything
storage_path: ba-dashboard-data # optional: for the audit log, which is only in memory without it
audit_retention: 365d # by default; 0 records nothing
actions: # optional: the ba-action whose runs can be approved here; it needs accounts
  - name: main
    url: http://localhost:8886
    basic_auth: { username: dashboard, password_file: action.txt } # an account of ba-action, with the role editor
incidents: # optional: the ba-incident where alerts become incidents
  url: http://localhost:8883
  external_url: https://incidents.example.com # optional: for the links to its incidents
  basic_auth: { username: dashboard, password_file: incident.txt } # an account of ba-incident, with the role editor
accounts: # optional: who can log in
  session_duration: 7d
  users:
    - name: alice
      password_hash: HASH_OF_ALICE # htpasswd -nBC 10 alice
      role: editor # changes the silences, creates incidents and approves; a viewer, the default, only reads
web:
  listen: localhost:8881
```

```sh
ba-dashboard check --config ba-dashboard.yml
ba-dashboard run --config ba-dashboard.yml # then open http://localhost:8881
```

The package has a service, which reads `/etc/ba-dashboard/ba-dashboard.yml`. This file must be
readable by the user `ba-dashboard`, and only by it if it has passwords:

```sh
sudo install -m 0640 -g ba-dashboard ba-dashboard.yml /etc/ba-dashboard/
sudo systemctl enable --now ba-dashboard
sudo usermod -aG bealerted ba-dashboard # only to use the Unix socket of bealerted, then restart
```

With a configuration in this directory, the audit log is in `/var/lib/ba-dashboard` by default, the only
directory where the service can write.

In the image, the file has the same path, and needs `listen: ":8881"`. The volume `/var/lib/ba-dashboard`
keeps the audit log: see the [example for Docker Compose](deploy/docker/ba-dashboard.yml).

- An Alertmanager works too, and a bealerted that only evaluates rules.
- If a server no longer answers, the page says it and keeps its last alerts: an outage never looks
  like a quiet day.
- From version 0.19.0, the page can be an application on a phone, without an application store: open it with HTTPS, then
  choose *Add to Home screen* in the menu of the browser. On a small screen, the filters are behind a button and the
  pages at the bottom. Without a network, the alerts of the page turn grey, with the time when they were read. If the
  page is opened then, it says that the alerts are unknown: none is kept on the phone. The application does not
  wake anyone up, this is for the receivers of bealerted.
- A silence is created, changed or ended on one or several servers at once. The page tells which one
  refused, and only asks this one again. If the page has accounts or passwords, the author is the person who is
  logged in.
- With `actions`, the runs of `ba-action` that wait for an approval are above the alerts, with a button to
  approve and another to refuse, for the users with the role `editor`. `ba-action` writes who did it, such as
  `alice, through dashboard`. A run that needs several people shows who already agreed. If it does not answer, the page says it, and the rest works as before.
- The audit log, a button at the top of the page, tells who changed a silence, answered `ba-action` or created an
  incident, and when. It only has what was done from this page: the other programs have their own.
  Without accounts nor passwords, the name is the one that the person wrote, and the log says that nobody checked it.
- With `accounts`, the page has a form to log in, and a button to log out. The sessions are only in
  memory: a restart asks to log in again. Programs, such as the Prometheus that reads `/metrics`,
  send the name and the password of an account with HTTP basic authentication. Use HTTPS, here or on
  a proxy. The `basic_auth_users` of `web` remain possible instead: everyone can then change the
  silences, and the browser asks for the password. Two `ba-dashboard` with accounts need two host names: on the same
  one, even with another port, logging in to one logs out of the other.
- People can also log in with the accounts of your organization, in each program that has `accounts`. With an
  OpenID Connect provider, such as Keycloak, Authentik, Dex or Microsoft Entra ID:

  ```yaml
  accounts:
    oidc:
      name: Example # what the button says
      issuer: https://id.example.com/realms/main # exactly as the provider writes it
      client_id: ba-dashboard
      client_secret_file: /etc/ba-dashboard/oidc-secret # or client_secret; none for a public client
      # The address of the program that people open, then this path. Declare it in the provider.
      redirect_url: https://alerts.example.com/api/ba-dashboard/v1/oidc-callback
      editors: [ops] # groups of the provider that can change things
      viewers: ["*"] # those that can only read, or "*" for everyone that the provider accepts
      # Default values:
      # scopes: [openid, profile, email] # some providers need groups too
      # groups_claim: groups # or a path, such as realm_access.roles
      # name_claim: preferred_username # then email
      # session_duration: 12h
      # tls: {ca_file: ca.pem}
    users: [] # optional: those who can log in when the provider is down, and the programs
  ```

  Or with a provider of SAML 2.0, such as Keycloak, Microsoft Entra ID, Okta or AD FS:

  ```yaml
  accounts:
    saml:
      name: Example
      metadata_url: https://id.example.com/realms/main/protocol/saml/descriptor # or metadata_file
      # The address of the program that people open, then this path. Declare it in the provider.
      acs_url: https://alerts.example.com/api/ba-dashboard/v1/saml-callback
      editors: [ops]
      viewers: ["*"]
      # Default values:
      # entity_id: https://alerts.example.com/api/ba-dashboard/v1/saml-metadata # describes the program to the provider
      # name_attribute: "" # the NameID; an attribute is needed if the provider makes a new one at each login
      # groups_attribute: groups
      # certificate_file: saml.pem # with key_file: signs the requests, and decrypts the answers
      # session_duration: 12h
      # tls: {ca_file: ca.pem}
  ```

  The provider must sign its answers with SHA-256 or better, and people start from the program: a login that starts
  from the page of the provider is refused.

  Someone without any of these groups cannot log in. The groups are read at the login: a person removed from
  the provider keeps their session until its end, 12 hours at most by default. A restart ends all of them.
  The program starts even if the provider is down.
- The filters are in the address of the page, so that each team has its own link.
- `views` gives a name to the filters that a team always uses. They are links above the alerts, with the number of alerts that
  fire, and other filters can be added inside a view. A view is not a protection: everyone still has all the alerts.
- From version 0.19.0, the page History shows what started and ended on all the servers during the last 24 hours, 3 days
  or 7 days, the last event first, with the same filters and views. It reads the history of each bealerted (0.15.0 or
  newer), so there is nothing to configure. An Alertmanager has none. The page tells which servers have no history, do not
  answer, or only have a part of the period.
- From version 0.17.0, a page left open can give a signal when a serious alert comes: a sound, a notification of the browser,
  or both. Each person chooses it in the settings of the page, with the level, and it is off by default. Several
  alerts at the same time give one signal, and so does a server that does not answer for a minute. The browser
  needs HTTPS for the notifications, except on `localhost`, and a click on the page for the sound: the page says what is missing.
- The level of a card comes from the label `level`, or else `severity`: `critical` or `page`,
  `high` or `error`, `medium` or `warning`, `low` or `info`.
- `web` has the same settings as in bealerted: passwords, HTTPS, a Unix socket, `allowed_hosts`.
  From version 0.17.0, `navigation` has the links of a bar to go from one program to another:
  `navigation: [{title: Incidents, url: "https://incidents.example.com/"}]`, the same in all of them.
  `SIGHUP` reloads the file, and `/metrics` tells whether each server answers.

### ba-display

The same alerts for the screens where nobody can click or scroll, and small widgets and images for
other web pages. [Its documentation](https://bealerted.github.io/docs/ba-display.html) has all the
settings.

```yaml
# ba-display.yml
servers: # as for ba-dashboard
  - { name: paris, url: "http://localhost:8880" }
screens: # without screens, widgets and images, a single screen has all the alerts
  - name: office # http://localhost:8882/ba-display/office
    title: Office
  - name: web
    title: Web team
    matchers: ['team="web"']
    min_level: medium # hides the low ones, and those without a level
    group_by: [alertname, service] # the labels that make a card
    turn_pages: 20s # shows all the cards, one page after the other
    theme: light # or dark, the default, or system
    show: [incidents, maintenances] # and products: all of them by default, from version 0.17.0
    internal_details: true # the titles of the team, and not those of the customers
    values: [orders] # all of them by default, 8 at most, and [] for none
datasources: # optional, for the values: victoriametrics or prometheus, with the settings of a server
  - { name: metrics, type: victoriametrics, url: "http://localhost:8428" }
values: # numbers above the alerts, from version 0.19.0
  - name: orders
    title: Orders
    query: sum(rate(orders_total[5m])) * 60 # must give a single series
    unit: per minute
    decimals: 0 # by default, a short number such as 1.235M
    thresholds: { critical: "< 10", high: "< 40" } # or medium, low, with <, <=, > or >=
    graph: 3h # a small graph of this duration, from 10m to 31d
rotations: # several screens in turn on one television, from version 0.19.0
  - name: wall # http://localhost:8882/ba-display/wall
    alert_level: critical # goes at once to the screen with such an alert; the default, or none
    screens:
      - { name: office, for: 1m } # 30s by default
      - { name: web }
widgets: # small pages for an iframe, with the settings of a screen, except turn_pages
  - name: shop # http://localhost:8882/ba-display/widgets/shop
    title: Shop
    matchers: ['service="shop"']
    sites: ["https://wiki.example.com"] # that can show it; all of them by default
images: # small images for a README
  - name: shop # http://localhost:8882/ba-display/images/shop.svg
    label: shop # on the left; on the right: ok, 2 alerts, or unknown
    matchers: ['service="shop"']
    ok_text: up # optional, as firing_text
    public: true # no password for this one
incidents: # optional: a ba-incident, with the settings of a server
  url: http://localhost:8883
status: # optional: a ba-status
  url: http://localhost:8884
web:
  listen: localhost:8882
```

The package has a service, which reads `/etc/ba-display/ba-display.yml`. As for ba-dashboard, this
file must be readable by the user of the service:

```sh
sudo install -m 0640 -g ba-display ba-display.yml /etc/ba-display/
sudo systemctl enable --now ba-display
sudo usermod -aG bealerted ba-display # only to use the Unix socket of bealerted, then restart
```

The image `ghcr.io/bealerted/ba-display` reads the same file. There is an
[example for Docker Compose](deploy/docker/ba-display.yml).

To use a widget and an image in another page:

```html
<iframe src="https://display.example.com/ba-display/widgets/shop" width="420" height="300"></iframe>
<img src="https://display.example.com/ba-display/images/shop.svg" alt="State of the shop">
```

- The cards are as large as they can be while all of them fit. If there are too many, the most
  serious ones stay and a number tells how many others there are, unless `turn_pages` is set.
- A rotation shows its screens in turn, each one with its own settings. An alert of `alert_level`, or more
  serious, brings its screen at once, and the television stays there until the alert ends. If several screens
  have one, only they turn, and a new alert brings its screen first. Muted alerts do not count.
- A value has its unit, and the level that it reaches in words, such as *critical: < 10*. The number leaves as
  soon as its data source does not answer, and the screen tells since when: an old number never looks like a
  current one. The errors are only in the log. A threshold sends no alert: this is for the rules of bealerted.
- The screen says when a server, or ba-display itself, no longer answers. It never shows an address.
- With `incidents` and `status`, from version 0.17.0, a screen also has the open incidents, the maintenances
  in progress or that start in the next 24 hours, and the state of the products. The cards have the number
  of the incident of their alerts. `show` chooses the parts, and `show: []` removes them.
- People who pass by only see what was written for the customers: an incident or a maintenance without a
  public title only has its number. `internal_details` shows the titles, the levels and the status of the team.
- If ba-incident or ba-status no longer answers, the screen keeps what it told and says that it may be old.
- From version 0.19.0, `brand` gives your logo and your colors to the screens, as in [ba-status](#ba-status), but without
  `icon` nor `accent`:

  ```yaml
  brand:
    logo: logo.svg # the path starts at the directory of this file
    logo_dark: logo-dark.svg # for the dark theme, the one of a screen by default
    light: { background: "#eef2fa", text: "#10203c" }
    dark: { background: "#0b1220", header: "#0b3d91" }
  screens:
    - { name: hall, title: Welcome }
    - { name: operations, brand: {} } # the usual look, or another logo and other colors
  ```

  The logo is before the title and takes no room from the alerts: it becomes smaller if the line is full. The colors of
  the levels cannot change, and `ba-display check` warns if yours hide one of them. The widgets and the images do not change.
- From version 0.19.0, `map` shows the alerts at their place on a picture of yours, such as the plan of a server room or a map of
  your sites. The cards are beside it, or under it on a high screen:

  ```yaml
  screens:
    - name: room
      map:
        image: plan.svg # SVG, PNG, JPEG or WebP, 5 MiB at most; the path starts at the directory of this file
        image_dark: plan-dark.svg # optional: for the dark theme, the one of a screen by default
        places: # x and y are percentages of the picture, from the left and from the top
          - { name: Rack A, x: 25, y: 40, matchers: ['rack="a"'] }
          - { name: Cooling, x: 80.5, y: 12, matchers: ['job="cooling"'] }
  ```

  Add `?grid` to the address of the screen to read the position of the pointer. An alert without a place is counted above the
  cards, in `Not on the map`. The level is always written, and nothing comes from the internet.
- A screen stays open for months: after an upgrade, it loads its new files by itself.
- An image is `unknown`, never `ok`, when no alert fires but a server does not answer.
- Only what the configuration declares can be reached. If `web` has passwords, the widgets and the
  images ask for them too, unless they are `public`. GitHub can only show a public image that it can
  reach from the internet. Everyone can then read what a public widget shows: the names of the
  servers, the labels and the summaries of its alerts, and the version of ba-display.

### ba-incident

The log of the response to incidents, with public messages and planned maintenances.
[Its documentation](https://bealerted.github.io/docs/ba-incident.html) has all the settings.

```yaml
# ba-incident.yml
servers: # as for ba-dashboard
  - { name: paris, url: "http://localhost:8880" }
database: # optional: by default, the file ba-incident.db next to this one
  type: postgresql # or mysql, also for MariaDB, or sqlite, which only has a path
  address: db.example.com:5432
  name: incidents
  username: ba-incident
  password_file: password.txt
  tls: {} # connects with TLS; has ca_file, cert_file, key_file and server_name
accounts: # optional: an editor writes, a viewer only reads
  users:
    - { name: alice, password_hash: "$2y$10$...", role: editor }
public_receivers: # optional: where the public messages can be sent
  - receiver: customers # one of the receivers of bealerted
    name: Customers # optional, for the page
    server: paris # only needed if there are several servers
public_statuses: # optional: the names of the statuses in the public messages
  investigating: Investigating # an empty name is not sent
issue_trackers: # optional: where an issue can be created from an incident, from version 0.19.0
  - type: github # or gitlab, or jira
    project: example/backend # or group/project for gitlab, or the key of the project for jira, such as OPS
    name: Backend # optional, for the page
    labels: [incident]
    bearer_token_file: github.txt # a token that can only write the issues of this project
  - type: jira
    url: https://example.atlassian.net # required for jira; the others have their public address by default
    project: OPS
    issue_type: Task # by default
    basic_auth: { username: bot@example.com, password_file: jira.txt } # an API token of Jira Cloud
audit_retention: 365d # by default: how long the audit log is kept; 0 records nothing
tasks: # optional: the reminder of what is late, sent to the servers
  level: low # by default, or none for no reminder
  labels: { team: infra }
  remind_at: "09:00" # by default: the time of the next day
  timezone: Europe/Paris # by default, the one of the machine
external_url: https://incidents.example.com # optional: for the link of these alerts to the incident
backups: # optional
  schedule: "0 3 * * *" # a cron expression, this one by default, in timezone if it is given
  retention: 30d # by default; 0 keeps them all
  directory: /var/backups/ba-incident # an existing directory, only for this ba-incident
  s3: # or this, or both
    bucket: backups
    prefix: ba-incident
    region: eu-west-3
    endpoint: https://s3.example.com # only if it is not Amazon
    access_key: "..." # without a key, those of the machine are used, as the tools of AWS do
    secret_key_file: s3.txt
  alert_labels: {team: infra} # added to those of the alert of a failure
actions: # optional: the ba-action whose runs can be approved here; it needs accounts
  - name: main
    url: http://localhost:8886
    basic_auth: { username: incidents, password_file: action.txt } # an account of ba-action, with the role editor
web:
  listen: localhost:8883
```

```sh
ba-incident check --config ba-incident.yml
ba-incident run --config ba-incident.yml # then open http://localhost:8883
```

- Choose one or several alerts to open an incident, or open one without any. An alert is in one open
  incident at most.
- The log has the messages of the team, the status (investigating, identified, monitoring, resolved)
  and each change with its author. A message is for the team only, or public.
- A public message is sent by the receivers of bealerted that you choose among `public_receivers`:
  e-mail, Slack, SMS, webhook... It has its own title, as the one of the incident is for the team, and
  the status. The log tells where it was sent, and it can be sent again where it failed, only by the
  channels that failed. If the answer of a server is lost, the log says that the message may be sent,
  and nothing is sent again without you: it may come twice.
- These receivers are checked every minute, and the page tells which ones cannot work. This needs
  bealerted 0.10.0 or later, not an Alertmanager. The channels that open an incident for each message,
  such as PagerDuty, are left out.
- The incident tells which of its alerts still fire. Its end is your decision: it stays open when all
  of them are over. While a server does not answer, none of its alerts is considered over.
- The resolved incidents are kept, and can be searched.
- A resolved incident can have a review: what happened, the cause, and what to do next. The page fills
  the timeline, the durations and the people. If two people write it at the same time, the second one
  sees the text of the first one, and chooses. It can be exported to Markdown, and is only for the
  team: `ba-status` never gets it.
- From version 0.18.0, *What to do next*, in the incident and in its review, lists things to do. Each one has a
  person, the last day to do it, and a state: to do, done or dropped. The page *To do* has what is open for all
  the incidents, the most urgent first. The day after the last one, at `remind_at`, `ba-incident` sends the alert
  `BaIncidentTaskLate` to its servers, with the label `person`, until the thing is done or has another date: your
  routes notify it. The metrics are `ba_incident_open_tasks` and `ba_incident_late_tasks`. They are
  only for the team.
- With `issue_trackers`, *Create an issue* sends an incident to GitHub, GitLab or Jira. The page proposes a title and
  a text, and tells who can read the project: you change them before anything is sent. If GitHub or GitLab says that
  the project is public, it only proposes the public title and the times. The log keeps the link of the issue.
- If the answer of the tracker is lost, the page says *Maybe not created*, and nothing is sent again without you. A
  refused text is kept, for another try. For GitHub Enterprise, `url` ends with `/api/v3`; for Gitea and Forgejo,
  use the type `github`, a `url` that ends with `/api/v1`, and no labels.
- From version 0.19.0, the page *Statistics* has, for the period that you choose, the number of incidents, how long
  they lasted, how long it took to know their cause, and the alerts that are in the most of them. It compares with
  the same time just before. The durations are medians, so one very long incident does not hide the others. It has
  no ranking of people. The same figures are at `/api/ba-incident/v1/statistics?from=2027-01-01&to=2027-01-31&zone=Europe/Paris`.
- The audit log, a button at the top of the page, tells who changed an incident, a message, a review, a thing to
  do or a maintenance, and when. It has what the incident no longer shows: the previous text of a message or of a review, and
  the alerts that were removed. It is in the database, and in its backups.
- Similar incidents are suggested for each alert without an incident, when you open an incident, and on
  its page: those that had an alert of the same name with at least one other common label. The page tells
  why they are similar, and shows their last message. The alerts of the past are compared up to the
  5000 most recent ones that have these names.
- With `actions`, an open incident shows the runs of `ba-action` that wait for an approval, if one of
  their alerts is like one of its own: the same name, and at least one other common label. An editor
  approves or refuses there, and the log of the incident keeps the answer. If `ba-action` does not
  answer, the page says it, and the rest works as before.
- A maintenance is planned with a start, an end, and the labels of the alerts to mute. Its silence is
  created at once in each server that you choose, a bealerted or an Alertmanager, so it works even if
  `ba-incident` is stopped that day. A change of the maintenance changes the silence, and its end or
  its cancellation removes it.
- A server that does not answer gets the silence as soon as it does. If someone ends the silence on
  the server, it is not created again without you: the page tells it. The metric
  `ba_incident_failing_maintenance_silences` counts the silences that could not be created or removed.
- A backup is a file with all the data, the same for SQLite, MySQL and PostgreSQL. It has the messages
  of the team and is not encrypted: protect its destination. The three most recent ones are never
  removed. A backup that was missed during a stop is done at the start.
- If a backup fails, the page tells it, and it is tried again every 5 minutes. From the second failure,
  `ba-incident` sends the alert `BaIncidentBackupFailed` to its servers, until a backup succeeds. If
  `ba-incident` itself is stopped, only a rule can tell it: on
  `ba_incident_backup_last_success_timestamp_seconds`, for example.

```sh
ba-incident backups --config ba-incident.yml # lists them
# Into a new database, of any type, with ba-incident stopped: a file, or a name of the list
ba-incident restore --config ba-incident.yml ba-incident-20261225T030000Z.jsonl.gz
```

The service of the package reads `/etc/ba-incident/ba-incident.yml`, which its user must be able to
read. With a configuration in this directory, the SQLite database is
`/var/lib/ba-incident/ba-incident.db` by default.

```sh
sudo install -m 0640 -g ba-incident ba-incident.yml /etc/ba-incident/
sudo install -d -o ba-incident -g ba-incident -m 0700 /var/backups/ba-incident # only for backups there
sudo systemctl enable --now ba-incident
sudo usermod -aG bealerted ba-incident # only to use the Unix socket of bealerted, then restart
```

- The service can only write in `/var/lib/ba-incident` and `/var/backups/ba-incident`. For backups in
  another directory, run `sudo systemctl edit ba-incident` and add `[Service]` and
  `ReadWritePaths=/mnt/backups`, then restart it.
- Run the commands `backups` and `restore` as its user, so that the service can use the database:
  `sudo -u ba-incident ba-incident restore --config /etc/ba-incident/ba-incident.yml <backup>`.
- Only one ba-incident at a time can use a database.

The image `ghcr.io/bealerted/ba-incident` reads the same file, and keeps the SQLite database in the
volume `/var/lib/ba-incident`. There is an [example for Docker Compose](deploy/docker/ba-incident.yml),
which also has the directory of the backups. To restore one, choose a new database in the
configuration, such as `database: {path: /var/lib/ba-incident/restored.db}`, then:

```sh
docker compose -f ba-incident.yml stop ba-incident
docker compose -f ba-incident.yml run --rm ba-incident backups --config /etc/ba-incident/ba-incident.yml
docker compose -f ba-incident.yml run --rm ba-incident restore --config /etc/ba-incident/ba-incident.yml <backup>
docker compose -f ba-incident.yml up -d
```

### ba-status

A page for your customers, on the internet or on your own network, with the state of your products.
[Its documentation](https://bealerted.github.io/docs/ba-status.html) has all the settings.

```yaml
# ba-status.yml
servers: # as for ba-dashboard
  - { name: paris, url: "http://localhost:8880" }
products:
  - name: shop # for the API and the logs
    title: Online shop # for the customers
    description: Orders and payments # optional
    delay: 5m # how long an alert must last to change the state, 5m by default
    unavailable: # one element is enough, and all its matchers must match
      - matchers: [alertname="ShopDown"]
      - matchers: [alertname="NetworkDown", 'site=~"paris|lyon"']
    degraded:
      - matchers: [alertname="ShopSlow"]
    servers: [paris] # optional: only these ones know the product
    depends_on: # optional: the products that this one needs
      - product: database
        if_unavailable: unavailable # or degraded: what a problem of the database does to the shop
        if_degraded: degraded # or unavailable, or operational if it changes nothing
    measures: # optional: numbers for the customers, from version 0.19.0, 4 at most for a product
      - title: Response time
        query: 1000 * sum(rate(http_seconds_sum[5m])) / sum(rate(http_seconds_count[5m])) # must give a single series
        unit: ms
        decimals: 0 # by default, a short number such as 1.235M
        graph: 24h # by default, from 10m to 31d; 0 for the number only
        interval: 1m # by default: how often the query is sent
  - name: database
    internal: true # the customers do not see it, only its effect on the shop
    unavailable:
      - matchers: [alertname="DatabaseDown"]
datasources: # optional, for the measures: victoriametrics or prometheus, with the settings of a server
  - { name: metrics, type: victoriametrics, url: "http://localhost:8428" }
page: # optional
  title: Example status
  public: true # by default: no password for the page, even if web has some
  language: fr # for the dates; the texts below are in English by default
  history_days: 90 # by default, from version 0.16.0: the last days of each product; 0 for none
  time_zone: Europe/Paris # when these days start, UTC by default
  url: https://status.example.com/ # its public address, for the feeds; by default, the one of subscriptions or of the request
  feeds: true # by default, from version 0.17.0, with ba-incident: the RSS feed and the calendar
  texts:
    operational: Opérationnel
    degraded: Dégradé
    unavailable: Indisponible
    unknown: Inconnu
    all_operational: Tous les services fonctionnent
    some_degraded: Certains services sont dégradés
    some_unavailable: Certains services sont indisponibles
    some_unknown: L'état de certains services est inconnu
    since: depuis le {time}
    outdated: Cette page n'est plus à jour depuis le {time}.
    # only with history_days, and no_data also with measures:
    availability: "Disponibilité : {percent}"
    problem_days: Jours avec un problème
    no_data: Aucune donnée
    # only with measures:
    lowest: Minimum
    highest: Maximum
    # only with ba-incident:
    incidents: Incidents
    maintenances: Maintenances prévues
    history: Incidents résolus
    investigating: Analyse en cours
    identified: Cause trouvée
    monitoring: Sous surveillance
    resolved: Résolu
    in_progress: En cours
    incidents_unknown: Les incidents et les maintenances ne peuvent pas être affichés.
    feed: Flux RSS
    calendar: Agenda des maintenances
    # only with subscriptions:
    subscribe: Me prévenir quand ça remarche
    subscribe_email: Adresse e-mail
    subscribe_send: M'envoyer un e-mail
    subscribe_browser: Me prévenir dans ce navigateur
    subscribe_privacy: Vous recevez un seul message, puis nous vous oublions.
    subscribed: Vous saurez quand {product} remarche.
    subscribe_failed: Cela ne marche pas pour le moment, réessayez plus tard.
    subscribe_refused: Votre navigateur refuse les notifications de ce site.
    close: Fermer
    works_again: "{product} remarche"
    message: Vous avez demandé ce message sur notre page d'état. Votre adresse est maintenant effacée.
# pages: # optional: other pages, such as one for each customer, from version 0.19.0; see below
incidents: # optional: the public messages of a ba-incident, 0.11.0 or later
  url: http://localhost:8883
  basic_auth: { username: ba-status, password_file: password.txt } # a viewer of ba-incident
  history: 7d # how long a resolved incident stays, 7d by default
subscriptions: # optional: tells the customers who ask for it that a product works again
  url: https://status.example.com/ # the public address of the page
  browser: true # notifications of the browser, which need https
  email:
    smarthost: mail.example.com:587 # 465 for TLS from the start
    from: Example <status@example.com>
    username: status
    password_file: smtp-password.txt
    require_tls: true # by default
  max: 1000 # who can wait for each product, 1000 by default
accounts: # optional: who can correct the page
  users:
    - { name: alice, password_hash: "$2y$10$...", role: editor }
    - { name: bob, password_hash: "$2y$10$..." } # a viewer only reads
cluster: # optional: the other instances of ba-status
  peers: [http://ba-status-1:8884, http://ba-status-2:8884] # this one may be in the list
  token_file: cluster-token.txt # required, the same for all
storage_path: ba-status-data # by default, next to this file: the corrections, the last days, the subscriptions and the audit log
audit_retention: 365d # by default: how long the corrections of the team are in the audit log; 0 records nothing
web:
  listen: localhost:8884
```

```sh
ba-status check --config ba-status.yml # also counts the texts that are still in English
ba-status run --config ba-status.yml # then open http://localhost:8884
```

- The customers never see the alerts, their labels, the names of the servers or an error. The log of
  ba-status tells which alert changed the state of a product.
- Muted alerts count: a silence stops the notifications, not the problem of the customers.
- The page never says that all is well when a server does not answer. After the delay of the product,
  its state is unknown, unless an alert that was there before the outage tells more.
- The delay starts when the alert does. For a bealerted that only evaluates rules, without a `route`,
  that is when the condition became true, so the `for` of the rule is a part of it.
- The page works without JavaScript, which only keeps it up to date every 30 seconds and shows the
  times of the customer. `/api/ba-status/v1/status` gives the same as JSON.
- From version 0.16.0, the page shows the last 90 days of each product and its availability: the part of
  the known time when it was not unavailable, rounded down. Time when nobody knows the state is shown as
  unknown and never counts as available. A problem counts from its start, not from the end of the delay. A
  lower bar is a worse day, and a list has each day with a problem, so that nobody needs the colors.
  `/api/ba-status/v1/history` gives the same as JSON.
- The last days start with the version 0.16.0. They need `storage_path`: without a directory where it can
  write, ba-status starts, warns, and forgets them at each restart.
- From version 0.19.0, `measures` shows numbers under a product, each with a small graph. The customers read the title, the number and
  the unit, never the query, the labels, the data source or an error. As soon as the data source does not answer, the number leaves
  and the page says *No data*: an old number never looks like a current one. The log tells why, and
  `ba_status_measure_up` is 0. Where nothing is known, the line has a hole. Data that comes late fills it after 10 minutes.
- A measure never changes the state of the product: this is for the alerts. Everyone who opens the page reads it, and all the
  pages that show the product have it. `/api/ba-status/v1/status` has the numbers too, with the digits of the page only.
- With `depends_on`, a product also follows the state of others, as it is shown: after the delay of the
  other product, and with the corrections of your team. The worst state wins. The customers never know
  which product is the cause, the page of the team and the log do. A loop is refused.
- `/ba-status/team` is for your team: it tells which alert explains each state, and an `editor` can
  correct what the customers see, with a comment that they do not see. A correction to operational always
  has an end, so that a forgotten one does not hide the next problem. The others can also last until
  someone removes them. They remain after a restart. The audit log of this page tells who corrected what,
  and when. It never has anything about the customers, who cannot read it, and a cluster shares it.
- From version 0.16.0, a correction can start in the past, and also end there: it then changes the last days,
  such as to remove a false alarm, and not the state of now. Correct each product: those that depend on it
  keep their own last days.
- Without `accounts`, nor `basic_auth_users` in `web`, nobody can correct the page nor open the one of the
  team, and `/metrics` is open to everyone: it has the names of the servers.
- On the internet, the customers only need `/ba-status/`, `/api/ba-status/v1/status` and
  `/api/ba-status/v1/history`. Your proxy can
  keep `/ba-status/team` and the rest of `/api/ba-status/` for your own network.
- From version 0.19.0, one ba-status can have several pages, each with its products, its texts and its address:

  ```yaml
  page: # what the pages have in common, and the page /ba-status/
    title: Example status
    products: [blog] # required with pages; [] for no page there
    language: en
  pages:
    - name: acme # its address is /ba-status/acme/
      title: Status for Acme
      products: [shop, blog]
      url: https://status.acme.example/ # required with subscriptions
      incidents: true # false by default: ba-incident does not know which customer a message is for
      texts: { all_operational: All is well at Acme }
    - { name: globex, title: Status for Globex, products: [shop], language: fr, public: false }
  ```

  A page never tells that the others exist, and neither do its answers: a name that does not exist answers like a
  page that has a password, if there is one. `/api/ba-status/v1/pages/acme/status` and `history` give the same as JSON.
- Someone who knows the name of a page can open it. Names of customers are easy to guess: use one that is not, or a
  proxy that only gives each customer their own page. `public: false` asks for an account of the team, so it is
  not for a customer.
- Each page has its own subscriptions, with its title and its `url` in the messages. A correction is about a product,
  so it changes all its pages.
- From version 0.19.0, `brand` in `page` or in one of the `pages` has a logo and colors:

  ```yaml
  page:
    brand:
      logo: logo.svg # SVG, PNG, JPEG or WebP, 512 KiB at most; the path starts at the directory of this file
      logo_dark: logo-dark.svg # optional: for the dark theme
      icon: icon.png # optional: SVG or PNG, for the tab of the browser
      light: # everything is optional; keep the quotes, as # starts a comment in YAML
        background: "#eef2fa"
        block: "#ffffff" # behind the products
        text: "#10203c"
        accent: "#0b3d91" # the links and the buttons
        header: "#0b3d91" # behind the logo and the title
      dark: { background: "#0b1220", accent: "#8ab4ff" }
  ```

  What you leave out follows the rest. `ba-status check` warns if the contrast is too low to read. The colors of
  the states cannot change, and there is no free HTML nor CSS. One of the `pages` without `brand` has the one of `page`.
- With `incidents`, the page also shows the incidents of ba-incident that have a public message, and its
  maintenances that have a title for the customers. Only what is written for them leaves ba-incident,
  never the title of the team, the alerts or a name. Without ba-incident, the rest of the page is the same.
- The status of an incident is the one of its last public message. A later change without one is not
  shown, except the end of the incident.
- If ba-incident does not answer, its last messages remain, and the page says it after 5 minutes.
- From version 0.17.0, the page also has an RSS feed, `/ba-status/feed.xml`, and a calendar of the maintenances to subscribe to,
  `/ba-status/maintenances.ics`. They have what the page shows, and nothing else. Each public message is a new item of the feed. If a maintenance
  moves, the calendar follows, and the feed has a new item. If it is canceled, it leaves both, but a reader may keep the old item.
- Until ba-incident has answered once, the feed and the calendar answer 503: an empty calendar would remove the maintenances of the customers.
- With `subscriptions`, a product that does not work has a button to be told once it does, by email or by
  the browser, even closed. Each person receives one message and is then removed from the storage, which
  only the user of ba-status can read. The log never has an address.
- They are told once nothing points to a problem during the delay of the product, or once your team
  corrected it to operational for that long. If it breaks again before, they wait for the next end.
- A message that fails is sent again for 24 hours, and
  `ba_status_subscription_messages_total{result="failed"}` counts the failures. An email that may have
  arrived, as the mail server had all of it but did not answer, is not sent again: it is `unknown`.
- Anyone can write the address of someone else, who then gets one message for each product that they chose.
  Limit the requests to `/ba-status/subscriptions` in your proxy.
- For the browsers, ba-status only connects to the push services of Google, Mozilla, Microsoft and Apple.
  They cannot read the messages. Do not lose `subscriptions.json`: it has the key that the browsers know.
- With `cluster`, several instances behind a load balancer show the same page. Each one reads the
  servers and has its own storage; they share the corrections, the last days and the subscriptions. Only one instance
  tells a subscriber, and the next one does it if the first one stops or cannot. If the instances cannot
  talk to each other, or if one stops while it sends, a subscriber may be told twice rather than never.
- What the instances share has the addresses of the subscribers: use `https` or a private network
  between them, and do not open `/api/cluster/` to the internet. The team page logs in to one instance: a
  load balancer must keep each member of the team on the same one.
- With `public: false`, the page of the customers asks for one of these accounts too. Log in on the page of the team first: its
  links then open the private pages. With `oidc` or `saml`, a private page sends the browser there.

The service of the package reads `/etc/ba-status/ba-status.yml`, which its user must be able to read.
With a configuration in this directory, the storage is `/var/lib/ba-status` by default, the only
directory where the service can write.

```sh
sudo install -m 0640 -g ba-status ba-status.yml /etc/ba-status/
sudo systemctl enable --now ba-status
sudo usermod -aG bealerted ba-status # only to use the Unix socket of bealerted, then restart
```

The image `ghcr.io/bealerted/ba-status` reads the same file, and keeps its storage in the volume
`/var/lib/ba-status`. There is an [example for Docker Compose](deploy/docker/ba-status.yml).

### ba-inventory

The services that you run, with the version of each one and the latest version of its project.

```yaml
# ba-inventory.yml
services:
  - name: grafana
    title: Grafana # optional
    link: https://grafana.example.com # optional, for the people
    labels: { team: infra } # optional, to filter the page
    version: # the one that runs, at an address
      url: https://grafana.example.com/api/health
      json: version # where it is in the answer
    latest:
      github: grafana/grafana # its releases, or its tags if it has none
    vulnerabilities: { package: grafana, github: grafana/grafana } # optional: the known ones
    support: { product: grafana } # optional: until when each version is maintained
  - name: prometheus
    version: { query: prometheus_build_info } # the one of each instance, in the label version
    latest: { github: prometheus/prometheus, pattern: '^v(3\.5\..*)' } # only a branch
    vulnerabilities:
      ecosystem: Bitnami # by default
      package: prometheus
      github: prometheus/prometheus
      min_severity: medium # optional: critical, high, medium or low
      ignore: [CVE-2026-1234] # optional: those that do not matter for you
    alerts: { minor: high } # optional: other levels for this service
    certificates: # optional: by default, those of link and of the address of version
      addresses: [prometheus.example.com:443, "ldap.example.com:636"]
      warn_before: 30d
  - name: runner
    version: { query: gitlab_runner_version_info }
    latest: { gitlab: gitlab-org/gitlab-runner } # or https://gitlab.example.com/group/project
  - name: forgejo
    version: { url: "https://git.example.com/api/v1/version", json: version }
    latest: { gitea: "https://codeberg.org/forgejo/forgejo" } # a server with Gitea or Forgejo
  - name: redis
    version: { query: redis_instance_info, label: redis_version }
    latest: { image: redis } # the tags of an image, also such as quay.io/prometheus/prometheus
  - name: valkey
    version: { image: valkey/valkey } # the tag of the image that runs, in Kubernetes or Docker
    latest: { github: valkey-io/valkey }
  - name: billing
    version: { url: "http://billing:8080/version" } # an answer that is only the version
    latest: { url: "https://downloads.example.com/billing/", pattern: 'billing-([0-9.]+)\.tar' }
    support:
      dates: { 4: 2028-06-30, 4.2: 2028-12-31 } # your own dates: the first day without maintenance
      warn_before: 180d
datasources: # only for query, image and find, with the settings of those of bealerted
  - { name: main, type: victoriametrics, url: "http://localhost:8428" } # or prometheus
github: # optional
  bearer_token_file: token.txt # without a token, GitHub accepts 60 requests per hour
sources: # optional: the other servers that need a token, a password or their own certificates
  - { url: "https://gitlab.example.com", bearer_token_file: gitlab-token.txt }
  - url: https://registry.example.com # for the images; https://docker.io is Docker Hub
    basic_auth: { username: reader, password_file: registry-password.txt }
    token_server: gitlab.example.com # only if another host gives the tokens
refresh_interval: 5m # for the versions that run, by default
latest_interval: 6h # for the latest ones, by default
release_notes: true # by default; false removes them
certificates: # optional
  enabled: true # by default
  warn_before: 21d # 14d by default, or a quarter of the life of the certificate if it is shorter
support: # optional
  warn_before: 60d # 90d by default, or a quarter of the life of the release if it is shorter
servers: # optional: the bealerted, or the Alertmanagers, that receive the alerts, as for ba-dashboard
  - { name: main, url: "http://localhost:8880" }
alerts: # optional: the levels, critical, high, medium, low, or none for no alert
  major: medium # low by default, as the others
  patch: none
  vulnerability: critical # high by default
  certificate: critical # high by default
  support: high # medium by default
  labels: { env: prod } # added to all the alerts
report: # optional: a message about all the services
  schedule: "0 9 * * 1" # a cron expression: here, every Monday at 9:00
  timezone: Europe/Paris # the one of the machine by default
  receiver: team # of bealerted, or of the one that server names if there are several
  url: https://versions.example.com # optional: the address of the page, for the link of the message
find: # optional: look for the services that run and are not above
  ignore: [busybox, "registry.example.com/shop/*"] # optional: images that nobody wants to follow
web:
  listen: localhost:8885
```

```sh
ba-inventory check --config ba-inventory.yml
ba-inventory run --config ba-inventory.yml # then open http://localhost:8885
```

- The page has the vulnerable services first, then the major updates, the minor ones and the patches. With several instances, or
  an address that gives several versions, the oldest one decides. An instance that is no longer in the metrics counts for one more hour: it
  may only be down.
- The services are only declared in the file. A page cannot add one.
- `url` accepts the settings of a server of ba-dashboard, such as `basic_auth`, `headers` or `tls`. `json` is a path,
  such as `data.version`, `0.tag_name` or `*.version` for all the elements of a list. `pattern` is a
  regular expression, whose group is the version.
- For `latest`, the highest final version is the one that counts, even if the project published an older one since.
  `prereleases: true` also takes the others, such as `2.0.0-rc.1`.
- From version 0.17.0, `latest` also reads the releases of GitLab, Gitea and Forgejo, or their tags if there is none, and the tags of an
  image. Without `pattern`, only the tags that are a whole version count, such as `1.2.3`, and neither `1.2.3-alpine`, `20261227` nor `1`. If an
  old tag has a higher number than the current versions, `pattern` leaves it out.
- A token or a password of `sources` only goes to its own server. Some registries want the password at another host: ba-inventory
  refuses, and tells which one to write in `token_server`. A server that refuses for a while, as it received too many requests, is left alone until then.
- From version 0.18.0, *Release notes*, under the latest version, shows on one page those of all the versions between the oldest one that
  runs and the latest one. This needs `github`, `gitlab` or `gitea` in `latest`: an image and an address have none. The page names the versions for
  which the project wrote no notes, even those that only have a tag. The texts are never taken as HTML.
- They are read in advance when a version changes and once a day, and kept in memory while the service has an update. If the project does not answer, the
  last ones remain, with the error. For GitHub this needs a token: without one, it accepts 60 requests per hour, so the notes are only read
  when someone opens them.
- `1.2` is the same as `v1.2.0`, and what a package adds, such as `-1.el9`, does not count. A text
  that is not a version is `Unknown`, never up to date.
- If something does not answer, the last known versions remain, with the error and since when.
- `vulnerabilities` finds those of the versions that run. `package` is the name in [OSV](https://osv.dev), a
  public database. Its ecosystem `Bitnami` has many programs for servers, such as `postgresql`, `redis` or
  `nginx`, with their own versions: prefer it for a program. The others are `Go`, `npm`, `PyPI`, `crates.io`, `RubyGems`, `Packagist`, `NuGet`, `Maven`, `Hex` and
  `Pub`. `github` reads the advisories that the project publishes on GitHub: OSV can have them weeks
  later, so use both if you can.
- OSV and GitHub only receive the names: the versions are compared here. `osv: { url: … }` uses a copy of OSV.
- If one of them does not answer, if OSV does not know the package, or if a version cannot be compared, the page says it
  and never `None`. But `None` only means that they know nothing about this version: it is not a proof.
- The projects write the versions of their advisories by hand. One that does not tell where it ends counts for all the
  versions that follow: `ignore` is for it, with its CVE or its GHSA.
- The page tells when the TLS certificates of a service expire: those of `link` and of the address of `version`, if they
  use `https`, or those of `addresses`, for any server that starts with TLS. They are read as often as the versions that run,
  without sending any request. `enabled: false`, for a service or for all, reads none.
- A certificate that cannot be read is unknown, never valid. If ba-inventory does not trust it, for its name or its authority, the page
  tells why, but this is not an alert: it uses the authorities of the system, and `tls` for the address of `version`.
- With several servers behind an address, only the one that answers is checked: give the address of each one.
- From version 0.17.0, `support` tells until when each version that runs is maintained. `product` is the name of its page on
  [endoflife.date](https://endoflife.date), which only receives this name. `dates` are your own ones, by start of the version, and
  come first. `extended: true` uses the end of the extended support, if you have it. `endoflife: { url: … }` uses a copy of the site.
- Without a date, a version is never told as maintained for long. *Maintained, end not known* is for the projects that maintain a release
  until the next one, such as Traefik or Argo CD: there can be no warning before the end. *Unknown* is for a version that is not in the list, or whose
  variants, such as an LTS, have several dates: write yours in `dates`.
- With `servers`, each update is an alert, `ServiceUpdateAvailable`, with the labels `service` and `level`, those of the
  service, and the versions in its texts. The routes of bealerted, which it needs, decide who is told. A
  newer version changes the texts, not the alert, so nobody is notified again before the time to repeat, unless its
  size has another level.
- The known vulnerabilities of a service are another alert, `ServiceVulnerable`, of a high level by
  default. There is one for the service, not one for each vulnerability: the texts name the most serious ones.
- `ServiceCertificateExpiring`, also `high` by default, starts before the end of a certificate and remains after it. There is one
  for the service, about the certificate that expires first.
- `ServiceSupportEnding`, `medium` by default, starts before the end of the maintenance and remains after it.
- The alert ends once the service is up to date, has no known vulnerability, has its next certificates, or runs a maintained version. If ba-inventory stops, it remains for one hour. If a
  service does not answer, it remains too, until a restart of ba-inventory, which does not store the versions for this.
- From version 0.19.0, `report` sends a message at the times that you choose, such as every week: which versions changed since the last one, the known
  vulnerabilities, the services that are late, those at the end of their maintenance, the certificates to renew, and what is not known. The title has all the
  numbers, as some channels cut a long text. The page shows the report as it would be now, and when the next one is due.
- The report goes through a receiver of bealerted, 0.10.0 or later, without its routes and its silences; Alertmanager cannot send it. If it is certain that a channel does not have
  it, ba-inventory tries this channel again every 5 minutes, for 24 hours. If the answer is lost, it is not sent again: people may have it. What
  nobody received is in the next one. The page and `ba_inventory_report_problem` tell when something is wrong, even before the next report.
- What the last report told is in `storage_path`, `ba-inventory-data` next to the configuration by default. A report that was due while ba-inventory was stopped is sent at
  its start. With several ba-inventory, give `report` to only one of them.
- From version 0.19.0, ba-inventory finds the services that you forgot. `ba-inventory find` writes the lines to add to the file:

  ```sh
  docker ps --format json | ba-inventory find -
  kubectl get pods -A -o json | ba-inventory find --config ba-inventory.yml - # only those that are not in the file
  ```

  With `find` in the configuration, the page also has them, always up to date, and `ba_inventory_services_not_followed` has their number. Nothing is followed
  before someone adds the lines.
- ba-inventory never uses the socket of Docker, which gives full control of the machine, nor the API of Kubernetes. It reads the metrics that you already have:
  `kube_pod_container_info` and `kube_pod_status_phase` of kube-state-metrics, or `container_last_seen` of cAdvisor. With the command, it only reads what you give to it.
- `version: { image: … }` uses the same metrics: the version is the tag of the image. A tag such as `latest`, `8` or `8.2` does not tell which version runs: this is
  an error, never a guess, and `find` then writes its lines as comments, to complete. For a tag with two numbers that never moves, add `pattern: '.+'`.
- For 33 well-known projects, such as PostgreSQL, Redis, Grafana or Traefik, the lines also have the vulnerabilities and the end of the maintenance, if they are published.
- `/metrics` has `ba_inventory_update_available`, `ba_inventory_vulnerabilities`, `ba_inventory_certificate_expiry_timestamp_seconds` and `ba_inventory_support_end_timestamp_seconds`, for your own rules, and `ba_inventory_check_up`, which
  is 0 when a version cannot be read. `/api/ba-inventory/v1/services` has all the page as JSON.
- `accounts` works as in ba-dashboard.

The service of the package reads `/etc/ba-inventory/ba-inventory.yml`, which its user must be able to
read, like the files of the tokens. It only writes in `/var/lib/ba-inventory`, for the report.

```sh
sudo install -m 0640 -g ba-inventory ba-inventory.yml /etc/ba-inventory/
sudo systemctl enable --now ba-inventory
sudo usermod -aG bealerted ba-inventory # only to use the Unix socket of bealerted, then restart
```

The image `ghcr.io/bealerted/ba-inventory` reads the same file. There is an
[example for Docker Compose](deploy/docker/ba-inventory.yml).

### ba-action

Runs what you define when several conditions are met together, such as an alert that fires and a metric
above a limit. [Its documentation](https://bealerted.github.io/docs/ba-action.html) has all the settings.

```yaml
# ba-action.yml
servers: # the bealerted, or the Alertmanagers, whose alerts are read, as for ba-dashboard
  - { name: main, url: "http://localhost:8880" }
datasources: # only for query, with the settings of those of bealerted
  - { name: main, type: victoriametrics, url: "http://localhost:8428" } # or prometheus
dry_run: true # start with it: nothing runs, the page and the log tell what would
actions:
  - name: restart-worker
    title: Restart the worker of the mails # optional
    when: # all of them
      - matchers: ['alertname="QueueStuck"', 'queue="mails"'] # one alert that fires is enough
      - query: queue_length{queue="mails"} > 9000 # met if it finds something, as in a rule
    for: 2m # optional: how long they must be met before
    command: [/usr/local/bin/restart-worker, mails] # no shell: a program, then its arguments
    timeout: 1m # 30s by default
    runs: 2 # 1 by default: at most, until the conditions have not been met for reset_after
    wait: 10m # 5m by default: between two runs, and before the action is said to be useless
    reset_after: 2h # 1h by default
    limits: [machines] # optional: the limits that it shares with other actions
    check: # optional, from version 0.16.0: are the conditions still met after a run?
      after: 10m # 5m by default
      otherwise: move-queue # optional: the action that runs then, after the last run of this one
  - name: move-queue # it has the conditions of restart-worker, and never runs alone
    command: [/usr/local/bin/move-queue, mails]
    approval: true # its own approval, hours and limits apply
  - name: scale
    when:
      - matchers: ['alertname="TooManyRequests"']
    request: # instead of command
      url: https://ci.example.com/hooks/scale
      method: POST # by default
      bearer_token_file: token.txt # or the other settings of a server of ba-dashboard
      body: '{"replicas": 5}' # optional
    approval: true # someone must agree before each run; or how many people, such as 2
    hours: # optional: when it can run, as the time_intervals of Alertmanager
      - weekdays: [monday:friday]
        times: [{ start_time: "20:00", end_time: "24:00" }, { start_time: "00:00", end_time: "06:00" }]
        location: Europe/Paris # UTC by default
    during_maintenance: false # true to run even during a maintenance of ba-incident
  - name: restart-machine
    when:
      - matchers: ['alertname="KernelStuck"']
    steps: # instead of command or request, from version 0.19.0: in this order, up to the first one that does not work
      - title: Empty the machine # optional
        command: [/usr/local/bin/drain, node-1]
        timeout: 10m # the one of each command
      - title: Restart it
        request: { url: "https://machines.example.com/node-1/restart", bearer_token_file: token.txt }
      - title: Check it
        command: [/usr/local/bin/wait-for, node-1]
        timeout: 15m
  - name: empty-cache
    by_hand: true # from version 0.19.0: a user can start it on the page. With it, when is optional
    command: [/usr/local/bin/empty-cache]
    runs: 10 # it also limits the runs by hand
    wait: 10s
limits: # optional: common to the actions that have their name
  - name: machines
    at_once: 1 # at the same time
    runs: 3 # and at most 3 runs that ended less than 1h ago, all actions together
    per: 1h
incidents: # optional: a ba-incident, whose maintenances hold the actions about the same labels
  url: http://localhost:8883
  basic_auth: { username: actions, password_file: incident.txt } # an account of ba-incident; viewer is enough
refresh_interval: 15s # how often the conditions are evaluated, by default
audit_retention: 365d # by default: how long the answers of people are in the audit log; 0 records nothing
alerts: # optional: about the actions that need someone
  level: high # by default, or none for no alert
  labels: { team: infra }
external_url: https://actions.example.com # optional: the page, for the link of these alerts
accounts: # as for ba-dashboard: approval and by_hand need them, or basic_auth_users in web
  users:
    - { name: alice, password_hash: "$2b$12$…", role: editor }
    - { name: dashboard, password_hash: "$2b$12$…", role: editor }
on_behalf_of: [dashboard] # the accounts of ba-dashboard and ba-incident, which give the answers of people
web:
  listen: localhost:8886
```

```sh
ba-action check --config ba-action.yml # runs nothing
ba-action run --config ba-action.yml # then open http://localhost:8886
```

The service of the package reads `/etc/ba-action/ba-action.yml`, which its user must be able to read,
and keeps the runs in `/var/lib/ba-action`:

```sh
sudo install -m 0640 -g ba-action ba-action.yml /etc/ba-action/
sudo systemctl enable --now ba-action
sudo usermod -aG bealerted ba-action # only to use the Unix socket of bealerted, then restart
```

The commands have the rights of the user `ba-action`: they can read the system, write in
`/var/lib/ba-action`, and become nobody else, so `sudo` does not work. To let them restart a service, with
`command: [/usr/bin/systemctl, restart, worker.service]`, write this rule in
`/etc/polkit-1/rules.d/50-ba-action.rules`:

```js
polkit.addRule(function (action, subject) {
  if (subject.user == "ba-action" && action.id == "org.freedesktop.systemd1.manage-units" &&
      action.lookup("unit") == "worker.service" && action.lookup("verb") == "restart") {
    return polkit.Result.YES;
  }
});
```

The image `ghcr.io/bealerted/ba-action` reads the same file, and keeps the runs in the volume
`/var/lib/ba-action`. There is an [example for Docker Compose](deploy/docker/ba-action.yml). It has no shell
and no other program: it is enough for the requests. For the commands, build your own image, with what they need:

```dockerfile
FROM docker.io/library/alpine:3
RUN apk add --no-cache ca-certificates curl
COPY --from=ghcr.io/bealerted/ba-action:latest /usr/bin/ba-action /usr/bin/
COPY --from=ghcr.io/bealerted/ba-action:latest --chown=65532:65532 /var/lib/ba-action /var/lib/ba-action
COPY --chmod=0755 restart-worker /usr/local/bin/
USER 65532:65532
WORKDIR /var/lib/ba-action
ENTRYPOINT ["/usr/bin/ba-action"]
CMD ["run", "--config", "/etc/ba-action/ba-action.yml"]
```

- With systemd, to write elsewhere, run `sudo systemctl edit ba-action` and add `[Service]` and `ReadWritePaths=/srv/shop`,
  then restart it.
- A stop or an upgrade waits for the end of the commands that run, up to 5 minutes. After it, they are
  killed: for longer ones, set `TimeoutStopSec` in the same way, or `stop_grace_period` in Docker Compose.
- The actions are only declared in the file. The page shows them, with their conditions and their last runs.
- If a server or a data source does not answer, or only in part, its conditions are `Unknown`, and nothing runs.
- An alert that is silenced or inhibited does not count, as someone knows about it: `muted: true` next to
  `matchers` takes it too.
- An action never runs without end. After `runs` runs, it waits until its conditions have not been
  met for `reset_after`, even if they come and go. If the last run failed, or if the conditions are still met
  after `wait`, bealerted receives the alert `ActionFailed`, with the label `action`. This alert never starts an action.
- With `approval`, the action waits for a user with the role `editor`, who approves or refuses on the page, or on
  the one of `ba-dashboard` or `ba-incident`. bealerted receives the
  alert `ActionToApprove` until then. The conditions must still be met at this time, and an answer never covers an alert, or a series, that came after. After a refusal, the action does not
  ask again until its conditions have not been met for `reset_after`.
- From version 0.18.0, `approval: 2` asks two different people, or more: 10 at most. One refusal stops the run, and
  the approvals start again if something else is found, or if ba-action restarts. The conditions are
  looked at again with the last approval. To approve from `ba-dashboard` or `ba-incident` too, name their accounts in
  `on_behalf_of`: any other account that gives the name of someone else is refused, or one person could agree
  several times. A person is known by their name, in any case: use the same one in all the programs, and no shared account.
- From version 0.19.0, `by_hand: true` adds a button to the action, for the users with the role `editor`. They can start it even if its
  conditions are not met or not known, or before its turn. All its limits apply: `runs`, `wait`, `limits`, `hours` and the maintenances, even once the silence of a maintenance mutes the alerts of `when`. Such a run
  counts as the others. It needs no other approval, so it is refused with `approval: 2`. An action without `when` never runs alone. The program receives the name of the person in `startedBy`.
- The audit log, a button at the top of the page, tells who approved, refused or started what, and when, even once
  the last runs of the action no longer show it.
- From version 0.19.0, an action can have `steps`, 10 at most, instead of a script. They run in order, and the first one
  that fails, or whose result is unknown, stops the others. The page shows the result and the output of each one. All of them are a single run,
  with one approval, for `runs`, `limits` and `check`. The conditions are not looked at between two steps.
  If ba-action is killed during a step, the result is unknown, and nothing continues alone.
- Outside its `hours`, and during a maintenance about the same labels, an action is `On hold`. If `ba-incident` does not
  answer, or if an alert or a series does not have a label of the maintenance, it waits too, in doubt. After the
  maintenance, `for` starts again. A run that waited for an approval is taken away, and asked again later.
- An action whose limit is reached is `On hold`, and runs once the limit allows it, if its conditions are still met. The
  runs are counted on the disk, so neither a restart nor the removal of an action forgets them. A trial
  (`dry_run`) does not count for the other actions. A run ends with its command: one that asks a machine to restart
  ends long before the machine is back, so use `runs: 1` and `per: 10m` rather than `at_once`.
- `wait` must be long enough for the metrics and the alerts to show the effect of the action.
- The runs are written in `ba-action-data`, next to the file (`storage_path`), before they start: an action
  that restarts the machine does not run in a loop. If the disk refuses, nothing runs.
- A program receives the reasons in JSON, on its standard input, and a server as the body, unless you write another `body` or use `GET`: `action`,
  `time`, `alerts` with their labels, and `queries` with their series. Others may choose the values of the labels: check them
  before you use them in a command.
- A program has the rights of ba-action, and starts in the directory of the file. It only has the variables `PATH`,
  `HOME`, `USER`, `LANG`, `TZ` and `BA_ACTION`, the name of the action. The page shows the end of its output: do not
  write secrets there.
- A request is sent only once. If the answer is lost, the result is `Unknown`, and it counts as a run.
- After a reload, an action whose conditions, command, request, approval or `dry_run` changed can run again at once.
- If ba-action stops, it first waits for the end of the runs, with all their steps.
- `/metrics` has `ba_action_needs_attention` and `ba_action_runs_total`. `/api/ba-action/v1/actions` has all the page as
  JSON.

## Fully open source

bealerted is open source, not open core: there is no paid edition, and no
feature or program is held back for one.

## Quick start

Download the package or the archive of your system from the
[latest release](https://github.com/bealerted/bealerted/releases/latest), or use the image
`ghcr.io/bealerted/bealerted`. The
[installation guide](https://bealerted.github.io/docs/installation.html) describes each one.
For example, on Debian or Ubuntu:

```sh
sudo apt install ./bealerted_*_amd64.deb ./ba-utils_*_amd64.deb
bealerted --version
```

<details>
<summary>Optional: verify the downloads before installing</summary>

To check that the release workflow built a file for the tag you chose, sign in to a GitHub
account with `gh auth login`. For example, from the directory with the two Debian packages
for AMD64, replace `0.16.0` with the version you downloaded.

```sh
version=0.16.0
verify_package() {
  gh attestation verify "$1" --repo bealerted/bealerted \
    --signer-workflow bealerted/bealerted/.github/workflows/release.yml \
    --source-ref "refs/tags/v$version"
}
verify_package "bealerted_${version}_amd64.deb" &&
  verify_package "ba-utils_${version}_amd64.deb"
```

Without a GitHub account, download `sha256sums.txt` from the same release into the same
directory. This detects a damaged download. It cannot prove who built the files.

```sh
sha256sum --check --ignore-missing sha256sums.txt
```

Check that every file you intend to install passed verification.

</details>

[`ba-utils`](#ba-utils) is optional: it has `ba-tool`, which the next commands use. Up to 0.6.1,
there is no such package, and `check` is a command of `bealerted`.

For Kubernetes, see [the Helm chart](#kubernetes).

To build from source instead, you need Go 1.26.12 or later, `make` and `git`:

```sh
git clone https://github.com/bealerted/bealerted.git
cd bealerted
make build # bin/bealerted and the programs of ba-utils
```

Describe your servers in `bealerted.yml`:

```yaml
datasources:
  - name: metrics
    type: victoriametrics # or prometheus, victorialogs, loki
    url: http://localhost:8428
rule_files: [rules.yml]
remote_write: # optional: for recording rules, and to keep the state of the alerts
  - name: metrics
    url: http://localhost:8428/api/v1/write
route:
  receiver: team
  group_by: [alertname]
receivers:
  - name: team
    slack_configs:
      - api_url: https://hooks.slack.com/services/...
        channel: "#alerts"
```

This file has all the settings: rules, routes, receivers, inhibition rules, storage,
passwords, cluster. To keep your Alertmanager, replace `route` and `receivers` with
`alertmanagers: [{name: main, url: "http://localhost:9093"}]`.

Use your existing rule files, or write `rules.yml`:

```yaml
groups:
  - name: api
    interval: 1m
    rules:
      - alert: HighLatency
        expr: latency_seconds > 0.5
        for: 5m
        labels:
          severity: page
        annotations:
          summary: "{{ $labels.host }} answers in {{ $value | humanizeDuration }}"
```

Check both files, then evaluate the rules:

```sh
ba-tool check --config bealerted.yml
bealerted run --config bealerted.yml
```

For example, if you run `ba-tool check --config config/bealerted.yml` with `ca_file: ca.pem`,
a data source looks for `ca.pem` in the working directory. The cluster looks for `config/ca.pem`.
Use an absolute path for the data source if the service starts in another directory.

If you already use vmalert or Alertmanager, `ba-tool` writes this file from their command, and tells what has no
equivalent. Run it where the command starts. It never changes an existing file, nor shows a secret:

```sh
ba-tool migrate --output bealerted.yml vmalert -rule='rules/*.yml' -datasource.url=http://localhost:8428
ba-tool migrate --output bealerted.yml alertmanager --config.file=alertmanager.yml
```

To replace both with a single bealerted, write `--` between the two commands. With `--command-file`, they are read in a
file, such as `/proc/<pid>/cmdline`, so that a password is not typed.

With a route, bealerted also receives the alerts of Prometheus and vmalert, groups them,
applies your inhibition rules and silences, and notifies the receivers, like Alertmanager. It
keeps its state in the directory `data`, or the one of `path` in `storage`.

`route`, `receivers`, `inhibit_rules`, `time_intervals`, `templates` and `global` have the
format of Alertmanager: copy them from your file. Or give this file as it is, alone or next to
the configuration, whose content has priority. Try it first next to your Alertmanager:
`--log-notifications` logs the notifications instead of sending them.

A receiver can also name another one, used only when one of its channels fails, as the server is
down or refuses the message:

```yaml
receivers:
  - name: team
    fallback: phone
    slack_configs: [{api_url: https://hooks.slack.com/services/..., channel: "#alerts"}]
  - name: phone
    sms_configs: [{freemobile: {user: "12345678", password_file: sms.key}}]
```

- The fallback is used at once if the message is refused, and after one minute of failed attempts
  otherwise. The first receiver is still tried, so that both may get the alert.
- Its message starts with `[Fallback for team]`, even with your own texts. A webhook has the label
  `fallback_for` in `routeLabels`, which is `.RouteLabels.fallback_for` in a template.
- When the first receiver works again, the fallback is only told that the alerts it knows are over.
- A fallback may have its own. `ba-tool check` refuses a loop. This is not an escalation: nothing
  happens if nobody answers.

```sh
ba-tool check --alertmanager-config alertmanager.yml
bealerted run --alertmanager-config alertmanager.yml --log-notifications
curl http://localhost:8880/api/v2/alerts/groups
```

The annotation `runbook_url` of an alert, or `runbook`, is a button in the web interfaces and a line
or a button of the default notifications, if it is an `http` or `https` address. Your own templates
do not change.

`ba-tool check` reports every problem with its line and column, and exits with 1 if there
is one, so that it can run in CI. `run` logs when an alert becomes pending, firing
or resolved, and sends it to every Alertmanager, until you stop it with Ctrl+C.

From version 0.17.0, `ba-tool check-all` finds the files of bealerted, of its companion programs and of
Alertmanager in a repository, and checks all of them. It calls no server and shows no secret:

```sh
ba-tool check-all                                    # the current directory
ba-tool check-all --allow-missing --output github    # annotations in GitHub Actions
ba-tool check-all --output gitlab > codequality.json # a Code Quality report for GitLab
ba-tool check-all ba-status=customers.yml config/    # tells whose file it is
```

- A configuration is known by its name, such as `ba-status.yml`, `ba-status-prod.yml` or `ba-status/config.yml`, or by its
  content. The rules, their unit tests and the web configurations are known by their content. If a file could be for
  several programs, a warning tells it.
- The rules that a configuration names are checked with it, in the language of their data source. The unit tests are
  only read: `ba-tool test-rules` runs them.
- A CI often has no secret: `--allow-missing` only warns about the certificates and the other files that a configuration
  names and that are not there. A pattern of `rule_files` without any file is still an error.
- It exits with 1 if there is an error, or if it finds nothing to check. `--output json` is for your own scripts.

`ba-tool objective-rules objectives.yml`, from version 0.19.0, shows the rules that bealerted makes for
[service level objectives](https://bealerted.github.io/docs/rules.html#objectives), in the format of Prometheus.

`ba-tool lint-rules`, also from version 0.17.0, finds the alerting rules that are valid, but that wake someone up for
nothing or without telling enough:

```sh
ba-tool lint-rules --config bealerted.yml
ba-tool lint-rules --disable level,for 'rules/*.yml'
```

| Check | An alert |
|---|---|
| `for` | without `for`, unless its expression always looks at 5 minutes or more |
| `level` | without the label `level` or `severity`, also in its group and in `external_labels` |
| `description` | without the annotation `summary` or `description` |
| `last_values` | with `irate`, `idelta` or `ideriv`, that one jump is enough to move |
| `single_event` | for a single event, such as `rate(errors_total[5m]) > 0` with a shorter `for` |
| `low_traffic` | for a ratio alone, such as errors / requests: with one request, it can be 100% |
| `short_range` | whose range is shorter than the interval: it misses what happens in between |

A comment turns some off for a rule, a group or a file, just before it or on one of its lines. Prometheus and vmalert do not see it:

```yaml
      # ba-tool: ignore for, single_event - each lost backup needs someone
      - alert: BackupFailed
```

It exits with 1 if there is something to improve, and has the same `--output` as `check-all`. These are only advice: a
rule without any remark can still be a bad one. In LogsQL and LogQL, only `level` and `description` are looked for.

From version 0.19.0, bash, zsh and fish complete the commands of `ba-tool`, their options and the files. The package `ba-utils`
installs it, and a new shell has it. bash also needs the package `bash-completion`. Without the package:

```sh
source <(ba-tool completion bash)   # in ~/.bashrc
source <(ba-tool completion zsh)    # in ~/.zshrc, after compinit
ba-tool completion fish | source    # in ~/.config/fish/config.fish
```

`ba-tool` also manages the alerts and the silences while it runs, and tells who would be
notified of an alert, without sending it:

```sh
ba-tool alerts
ba-tool add-silence team=db --for 2h --comment "Maintenance"
ba-tool route HighLatency severity=page
ba-tool compare --old-config bealerted.yml --config new.yml # which alerts would go to other receivers
ba-tool status
```

`compare` uses the current alerts, those of the history with `--history 7d`, those of a file made by `ba-tool alerts --output json`,
or the labels of one alert. It fails if a receiver changes, for a CI. It compares the names of the receivers and their kinds of channels, not
their other settings.

From version 0.18.0, `ba-tool history` searches the alerts of the past, by period, labels and receiver, and writes them for a
script or a spreadsheet:

```sh
ba-tool history --last 7d team=db
ba-tool history --from 2026-01-01T00:00:00Z --to 2026-02-01T00:00:00Z --output csv --columns team,severity > january.csv
```

The period is the last 24 hours by default. If the history cannot be read to its end, nothing is written and the exit code is 1: a
part never looks like the whole. In the CSV, a text of an alert never becomes a formula. It also works with a bealerted from 0.15.0.

While it runs, open <http://localhost:8880> to see ba-ui, its web interface.
<http://localhost:8880/metrics> has the metrics of bealerted. After a change of the
files, reload them with `SIGHUP` or `curl -X POST http://localhost:8880/-/reload`.

A silence can come back, such as every Sunday from 2:00 to 4:00: see "New recurring silence" in the
page Silences of ba-ui. Each period is an ordinary silence, created up to 7 days before its start,
that `amtool` sees and can end.

## Kubernetes

From version 0.17.0, a Helm chart installs bealerted, and each program only if you want it
([documentation](https://bealerted.github.io/docs/helm.html)). The configurations are those of the documentation:

```yaml
# values.yaml
bealerted:
  config: |
    datasources:
      - { name: metrics, type: prometheus, url: "http://prometheus.monitoring:9090" }
    rule_files: [rules/*.yml]
    route: { receiver: team }
    receivers:
      - name: team
        slack_configs: [{ api_url_file: /secrets/slack/url, channel: "#alerts" }]
  files:
    rules/shop.yml: |
      groups:
        - name: shop
          rules:
            - alert: ShopDown
              expr: up{job="shop"} == 0
  secrets: [slack] # secrets that exist: the key "url" of "slack" is /secrets/slack/url
ba-dashboard:
  enabled: true
  config: |
    servers: [{ name: main, url: "http://bealerted:8880" }]
```

```sh
helm install bealerted oci://ghcr.io/bealerted/charts/bealerted --values values.yaml
```

- The programs run without root, on a read-only file system, and pass the level `restricted` of Kubernetes.
- They have no access to the API of Kubernetes, unless `bealerted.kubernetes` asks for it.
- Without accounts or passwords in their configurations, all the pods of the cluster can use them.
- [charts/bealerted/values.yaml](charts/bealerted/values.yaml) has all the settings.

## Good to know

- An unavailable data source never resolves an alert: when a query fails, alerts
  stay as they are, and Alertmanager keeps them active.
- Each data source is checked every 30 seconds with a very small query, even if no rule
  uses it: ba-ui and the metric `bealerted_datasource_up` tell when it is down.
- An Alertmanager that is down receives the last state of each alert when it is
  back.
- With `remote_write`, alerts keep their state after a restart: those that were
  firing fire again at the first evaluation. With a `route`, this is also
  true without `remote_write`, but pending alerts start again.
- A notification that fails is tried again, and is due again at the next
  `group_interval` if it still fails.
- A reload keeps the state of the alerts. If a file is invalid, bealerted continues
  with the previous configuration and rules.
- With a `route`, a restart repeats no notification, and loses neither a
  silence nor the end of an alert. After a crash, the notifications of the last 5 seconds
  may be repeated.
- An alert that expired while bealerted was stopped is only considered resolved if there
  is no news of it for 5 minutes: its source could not say that it continues.
- bealerted only listens on `localhost` by default. Before you open it to others, protect
  the API and ba-ui with passwords and HTTPS: `web` in the configuration has the settings of
  the `--web.config.file` of Prometheus and Alertmanager.
- `accounts` in the configuration asks people to log in to ba-ui instead, with a password or with the
  [OpenID Connect or SAML provider](#ba-dashboard) of your organization. The settings are those of ba-dashboard, but
  the addresses for the provider are `/api/oidc-callback`, or `/api/saml-callback` and `/api/saml-metadata`:

  ```yaml
  accounts:
    oidc:
      issuer: https://id.example.com/realms/main
      client_id: bealerted
      client_secret_file: oidc-secret
      redirect_url: https://alerts.example.com/api/oidc-callback
      editors: [ops]
      viewers: ["*"]
    users:
      - {name: prometheus, password_hash: HASH, role: editor} # a program that sends alerts
  ```

  A `viewer` reads everything and changes nothing, with the API too. An `editor` can do everything: the programs that
  send alerts or create silences need this role. The author of a silence created in ba-ui is the person who
  logged in. In a cluster, each instance has its own sessions: the load balancer must always send a person to the
  same one.
- `socket: /run/bealerted/bealerted.sock` in `web` also gives them on a Unix socket, for a local
  proxy or script. With `listen: ""`, there is no TCP port.
- `alert_relabel_configs` changes the labels of the alerts, or drops some, with the rules
  of Prometheus or vmalert.
- `dns_sd_configs`, `consul_sd_configs`, `file_sd_configs`, `http_sd_configs` or
  `static_configs` can replace the `url` of a data source or of an Alertmanager. If the
  discovery fails, the servers already found are kept.
- From version 0.17.0, `kubernetes_sd_configs` finds them in Kubernetes, with the settings and the labels of
  Prometheus, and `kubernetes_rules` evaluates the rules of the `PrometheusRule` objects:

  ```yaml
  kubernetes_rules:
    - selector: team=shop # optional, as the next one
      namespaces: {names: [shop, payment]}
  ```

  The changes are followed. An invalid object does not stop the others, and keeps its last valid rules as long as
  bealerted runs: ba-ui shows it. If the API of Kubernetes does not answer, the rules and the servers already known stay.
  bealerted only needs the rights `list` and `watch` on
  [what it reads](https://bealerted.github.io/docs/kubernetes.html#rights). `ba-tool check` and `ba-tool replay` do
  not read these objects.
- `rule_templates` gives template files that the labels and annotations of
  the rules can call, as `-rule.templates` in vmalert.
- `features` in the configuration disables what you do not use, such as ba-ui or the history:
  all is enabled by default, see the
  [list](https://bealerted.github.io/docs/configuration.html#features).
- A few files accepted by Prometheus or vmalert are
  [refused](https://bealerted.github.io/docs/rules.html#differences), because a
  part of them would be ignored.

## Documentation

- [Get started](https://bealerted.github.io/docs/)
- [Installation](https://bealerted.github.io/docs/installation.html): packages, Docker
  image, binaries, service
- [Helm chart](https://bealerted.github.io/docs/helm.html): install them in Kubernetes
- [Migration](https://bealerted.github.io/docs/migration.html): from vmalert,
  Prometheus or Alertmanager
- [Configuration](https://bealerted.github.io/docs/configuration.html): data
  sources, Alertmanagers, remote write, authentication, TLS and secrets
- [Rules](https://bealerted.github.io/docs/rules.html): settings of the groups and
  rules, rules on logs
- [Templates](https://bealerted.github.io/docs/templates.html): variables and
  functions in labels and annotations
- [Evaluation](https://bealerted.github.io/docs/evaluation.html): states and labels
  of an alert, sending, failures, time of the queries
- [Passwords and HTTPS](https://bealerted.github.io/docs/security.html): protect the API
  and ba-ui
- [Command line](https://bealerted.github.io/docs/command-line.html): commands and
  exit codes
- [Alertmanager configuration](https://bealerted.github.io/docs/alertmanager.html):
  what is supported in an existing file, how to receive alerts, group them and silence them
- [Notification channels](https://bealerted.github.io/docs/channels.html): settings of
  each channel, templates of the messages, test, failures
- [High availability](https://bealerted.github.io/docs/high-availability.html): several
  instances that work together
- [Other programs](https://bealerted.github.io/docs/programs.html): what `ba-utils` has and
  will have
- [Web interface](https://bealerted.github.io/docs/web-interface.html): the pages of
  ba-ui, and how to open it to other machines
- [HTTP API and metrics](https://bealerted.github.io/docs/api.html): rules, alerts,
  health, reload and metrics

## Contributing

Contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md) and the
[code of conduct](CODE_OF_CONDUCT.md). AI-assisted contributions are explicitly
[allowed](CONTRIBUTING.md#use-of-ai). To report a vulnerability, follow the
[security policy](SECURITY.md) instead of opening an issue.

## License

bealerted is free software, licensed under the
[GNU Affero General Public License](LICENSE), version 3 or (at your option)
any later version.

bealerted is an independent project, not affiliated with Prometheus or
VictoriaMetrics.
