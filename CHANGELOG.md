# Changelog

Versions follow [semantic versioning](https://semver.org). Before 1.0.0, a minor version could
change the configuration or the behavior: read the notes of each one before an upgrade. A version such as
1.0.0-rc.1 is a pre-release, to try before the version itself.

## 1.0.0-rc.4 - 2027-01-02

The fourth pre-release of 1.0.0, with a security fix and the defects found by another review. An upgrade from 1.0.0-rc.3 needs no change,
unless a rule or a search is over the limits below. From 0.18, read the notes of 1.0.0-rc.1 first.

- **Security**: someone with a few rights could delay the alerts, or use far more memory than the limits of 0.18.2 and 1.0.0-rc.3 allow. An
  account that can only read could do the first one, with searches in the history that compare long filters with the active alerts.
  Anyone who can write a `PrometheusRule` object that bealerted reads could do the second one, with the queries of a template or with the
  labels of the alerts. Versions up to 0.18.2 and 1.0.0-rc.1 to 1.0.0-rc.3 have the problem: see
  [GHSA-8c43-3vrj-xhcc](https://github.com/bealerted/bealerted/security/advisories/GHSA-8c43-3vrj-xhcc).

A search no longer makes the alerts wait. The fix also adds limits, far above what is usually needed:

- a search in the history has 20 words at most, and 2 seconds to compare its filters with the active alerts. Above, it is refused;
- the queries in the labels and annotations of a rule can give 50 MB at most in one evaluation. Above, the text has the error instead.
  If it is a label, the evaluation fails and the alerts of the rule do not change.

With `kubernetes_rules`, two more limits only concern the rules of these objects:

- an answer to a query has 32 MB at most. Above, the evaluation of the rule fails and its alerts do not change, if it is the query of the
  rule or of a label. If it is the query of an annotation, the alert leaves with the error instead of this text;
- the labels of the alerts of each namespace take 100 MB at most together. Above, the evaluation of the rule fails and its alerts do not
  change.

Know before the upgrade that the tool `list_views` of ba-dashboard, for AI assistants, now answers with an object (`total`, `items`,
`problems`) instead of a list: it also tells which servers do not answer.

Fixed in bealerted:

- A clock in advance, then corrected, had effects until the wrong date: rules that waited, notifications that were not repeated, recurring
  silences that muted nothing, and received alerts that did not end.
- After a restart, the alerts of a previous run did not end if one of their labels has a template. If the previous state could only be read
  late, a new alert could take the start of an old one and fire at once.
- An alert that started and ended while a receiver waits for its `limit` was forgotten by a restart, and counted twice in a cluster.
- In a cluster, an alert whose end another instance notified was active again after a second restart.
- An alert with the offset `+24:00` broke the lists of alerts, the storage and the notifications of its group.
- The message about a regular expression that is too slow was about something else.
- In ba-ui, the trial of a rule changed a duration such as `26h30m5s` to `1d2h`.

Fixed in the programs:

- bealerted, ba-dashboard, ba-status, ba-action: after a stop in the middle of a write, the next event of the audit log was lost.
- ba-action: an approval could count for another problem that started during an outage. The second action of a `check` could also run for
  a problem that the first one had not tried to solve, and a run by hand could ignore a maintenance during an outage.
- ba-incident: a public message stayed in progress until a restart if the database lost its answer. It can now be sent again, and
  the new metric `ba_incident_unsaved_results` counts these cases. Two people who changed the same incident or message lost the first
  change. The page now tells that the customers read the new text of a public message. A clock in advance, then corrected, no longer stops the
  backups.
- ba-status: a start with a clock that is late removed the last days of the history, and a correction of one hour counted 61 minutes. In a
  cluster, someone who subscribed again during the previous message was forgotten.
- ba-inventory now sees the new releases that only change a suffix, such as `1.33.1+k3s2` or `12.4.3+security-01`.
- ba-tool `check` tells what `bealerted run` needs besides the files, such as rules or an address to listen on.

## 1.0.0-rc.3 - 2027-01-02

The third pre-release of 1.0.0, with a security fix and the defects found by another review. There is nothing new, and an upgrade
from 1.0.0-rc.2 needs no change, unless a rule is over the limits below. From 0.18, read the notes of 1.0.0-rc.1 first.

- **Security**: a short text could use all the memory, or stop the evaluation of all the rules. It can be an expression with `WITH` templates,
  despite the limit of 0.18.1 and 1.0.0-rc.2, a template in an annotation, a regular expression, or a long expression. Anyone who can write a
  `PrometheusRule` object that bealerted reads, or send a request to the API, even with an account that can only read, could do it.
  Versions up to 0.18.1, 1.0.0-rc.1 and 1.0.0-rc.2 have the problem: see
  [GHSA-x7p3-m6p4-f5f6](https://github.com/bealerted/bealerted/security/advisories/GHSA-x7p3-m6p4-f5f6).

The fix adds limits, far above what rules usually need. Such a text is now refused when the configuration is read, or its alert leaves with
the error instead of the text:

- an expression with more than 5,000 words and signs, or whose `WITH` templates make it much longer, and the expressions of a
  `PrometheusRule` object that take too long to read together;
- a label or an annotation of more than 64 KB, or whose template loops for too long, or calls a template with more than 100 arguments;
- a regular expression of more than 128 KB, or with too many repetitions such as `x{1000}`. In a request, for a filter or a silence, the
  limit is lower: a list of 300 servers after a prefix, or of more than 1,000 alone, is accepted. A request has 200 filters at most.

With `kubernetes_rules`, the labels and annotations of each namespace may also use a quarter of a processor and 100 MB together. Above,
only the rules of this namespace have an error.

Fixed in bealerted:

- A receiver with a `limit` whose destination is a template, such as `topic: "alerts-{{ .GroupLabels.team }}"`, sent its summary to a wrong
  place. This channel now has no limit, and the log tells it at the start.
- An alert that started and ended just before a reload was missing in the summary of a `limit`. After a reload that repairs a receiver, its
  fallback still received the new alerts.
- After a start with a clock far in advance, a receiver with a `limit` and the digests stayed silent until the wrong date, and an alert
  could remain unstable.
- An SMS of OVHcloud or a message of Apprise was sent twice when the end of the answer was lost. A public message could arrive several times by
  Telegram or Slack after an error of their servers.
- Gotify and ntfy refused a digest, a summary or a public message when the priority comes from the labels.
- With Kubernetes, a pattern such as `rules/**/*.yml` loaded the rules of a ConfigMap three times.
- An alert was twice in the history after a cut between Prometheus and bealerted.
- The trial of a rule forgot an alert that `keep_firing_for` holds at the start of the period, and Ctrl+Enter used the previous value of a field.
- ba-ui showed old alerts as current ones when the network lost everything without closing the connections.

Fixed in the forms and the pages:

- A silence for a label with a line break never muted its alert, and a silence made during the night when the clocks go back ended one hour
  too early.
- The preview of a silence remained when its labels changed, and a link at the end of a sentence had the full stop in its address.
- After one failed request, ba-action told an editor that their account can only read.
- ba-dashboard never showed a history that takes more than one minute to arrive.

Fixed in the programs:

- ba-incident: a backup with a date in the future stopped the backups. The alert about the backups did not end when its labels changed. Two
  people who changed the same maintenance lost the first change.
- ba-status: enabling the history by a reload erased the corrections of the past.
- ba-tool `migrate` writes absolute paths for the files of passwords and certificates of the data sources and of the other servers, because the
  service starts in another directory. Paths that start with `%{…}` are kept. `lint-rules` accepts `--disable all`.

## 1.0.0-rc.2 - 2027-01-01

The second pre-release of 1.0.0, with a security fix and the defects found by another review. There is nothing new, and an upgrade
from 1.0.0-rc.1 needs no change. From 0.18.0, read the notes of 1.0.0-rc.1 first.

- **Security**: a short MetricsQL expression with `WITH` templates could use all the memory and stop bealerted. Anyone who can
  try a rule in ba-ui, or write a `PrometheusRule` object that bealerted reads, could send it. Such an expression is now refused when its
  templates make it longer than 100,000 bytes. Versions 0.17.0 to 1.0.0-rc.1 have the problem: see
  [GHSA-vg4h-g2p5-gmj7](https://github.com/bealerted/bealerted/security/advisories/GHSA-vg4h-g2p5-gmj7). If you cannot upgrade now,
  `features: {rule_trials: false}` closes the first way.

Fixed in bealerted:

- A notification was sent again if the server accepted it with an answer that is cut or very slow.
- Telegram: a long message of a `fallback` lost the mark that tells so, and an error of a proxy was not read as one.
- SNS: an empty attribute made AWS refuse the message, and with a FIFO topic, a second summary of a `limit` could be lost.
- SMS with OVHcloud: a number that is refused was not reported.
- The test of a receiver tells when one of several recipients is refused.
- With several instances that have their own `external_labels` and one storage, an instance that started wrote the end of the alerts of the
  others: after their own restart, they waited for the whole `for` again.
- A date without quotes in the payload of a webhook was changed.
- LogQL: numbers with underscores, such as `1_000`, were refused.
- The trial of a rule without a group read the last seconds too early with VictoriaMetrics, and could show an alert as over while it
  still fires.
- In ba-ui and ba-dashboard, a click on a label did nothing if the filter had another label with a similar name.

Fixed in the programs:

- ba-action, ba-incident: when a reload turned off their alerts, those already sent stayed until they expired.
- ba-incident: two people could create the same issue twice. The alert about a failing backup ended during a long backup.
- ba-status: changing a correction lost the start of the problem. The days that start at 1:00 or have two midnights, in some
  countries, are also right in the history.
- ba-dashboard gave a sound for old alerts when a server answered for the first time.
- ba-inventory: the report did not tell which certificates are not trusted, and `ignore` in `find` could hide the images of other registries.
- ba-tool `lint-rules` no longer reports a ratio whose rule already asks for enough traffic.

## 1.0.0-rc.1 - 2027-01-01

The first pre-release of 1.0.0: service level objectives, alerts grouped by what they have in common, status pages with
your colors for each customer, and the defects found by a long review of the code.

This version is there to be tried before 1.0.0: tell us
[what does not work](https://github.com/bealerted/bealerted/issues). You only get it if you ask for it: the tag `latest` of the
Docker images and the Helm chart without `--version` remain at 0.18.0.

An upgrade from 0.18.0 needs no change of the configurations, and the instances of a cluster can be upgraded one after
the other. Before the upgrade, know that:

- **ba-incident cannot go back to 0.18.0**: its database gets a new table at the start, and an older version then
  refuses to start. Make a backup before the upgrade. The other programs can go back to 0.18.0 with their data, once the new
  settings are removed from their configurations.
- **The warnings of Thanos and of remote storages now count**: with a data source of type `prometheus`, an answer that tells that
  something is missing no longer ends an alert. The rule reports an error instead, and its alerts remain as they are.
- **With the Helm chart, ba-inventory gets a volume** of 1 Gi, as the other programs have, to remember its last report.
  `persistence: {enabled: false}` in its section removes it.

New in bealerted:

- [Service level objectives](https://bealerted.github.io/docs/rules.html#objectives): write an objective in the format of Sloth, and bealerted has its
  rules. [A page](https://bealerted.github.io/docs/web-interface.html#objectives) shows the error budget that is left.
- [Related alerts](https://bealerted.github.io/docs/web-interface.html#related): the page Alerts can group those that started together, and tells
  why: the same server, a rare label, an inhibition rule or the past. The notifications do not change.
  `features: {related_alerts: false}` turns this off.

New in the programs:

- ba-status can have [your logo and your colors](https://bealerted.github.io/docs/ba-status.html#brand), [a page for each
  customer](https://bealerted.github.io/docs/ba-status.html#pages), and [numbers with a small graph](https://bealerted.github.io/docs/ba-status.html#measures), such
  as a response time.
- ba-display shows [numbers from your metrics](https://bealerted.github.io/docs/ba-display.html#values), the alerts
  [on a map or a plan](https://bealerted.github.io/docs/ba-display.html#map), [several screens in turn](https://bealerted.github.io/docs/ba-display.html#rotations)
  on one television, and [your logo and your colors](https://bealerted.github.io/docs/ba-display.html#brand).
- ba-dashboard has a page [History](https://bealerted.github.io/docs/ba-dashboard.html#history), with what started and ended on all the servers,
  and can be [an application on a phone](https://bealerted.github.io/docs/ba-dashboard.html#phone).
- ba-incident creates [an issue in GitHub, GitLab or Jira](https://bealerted.github.io/docs/ba-incident.html#issues), and shows
  [statistics](https://bealerted.github.io/docs/ba-incident.html#statistics): how many incidents, how long they last, and which alerts come back.
- ba-action runs [several steps](https://bealerted.github.io/docs/ba-action.html#steps) in one action, and a user can
  [start an action by hand](https://bealerted.github.io/docs/ba-action.html#by-hand) if its configuration allows it.
- ba-inventory [finds what runs](https://bealerted.github.io/docs/ba-inventory.html#find) in Docker or Kubernetes and is not followed, and sends
  [a report](https://bealerted.github.io/docs/ba-inventory.html#report) at the times that you choose.
- ba-tool [completes its commands](https://bealerted.github.io/docs/ba-tool.html#completion) in bash, zsh and fish.

Fixed in bealerted:

- In a cluster, an instance that started again could announce an alert whose end was already notified.
- The message of a `fallback` was refused by Telegram with `parse_mode: MarkdownV2`, and with `Markdown` for some names.
- An alert sent with an end but without a start could not be ended earlier.
- The history could have the same alert several times after a restart or with a full disk.
- A silence that ends after the year 9999 in UTC made the list of silences unreadable. It is now refused, and such a maintenance in
  ba-incident too.

Fixed in the programs:

- The restart of a bealerted that only evaluates rules looked like the end of all its alerts in the other programs, until their
  next evaluation.
- ba-incident: with MySQL or MariaDB, it never started again if it was stopped while it created its tables. A server that lost the
  silence of a maintenance did not get it again. A reload ended the alert about a failing backup.
- ba-action could judge a run, or run again, with alerts read before the end of this run. After a reload, it forgot for a moment what
  holds an action.
- ba-status lost its history when `history_days` was 0 at the start, then enabled by a reload.
- The pages of ba-action, ba-incident, ba-inventory and the team page of ba-status never showed an answer that takes more than 5 s.

Faster:

- The pages and the lists of alerts are compressed: with 10,000 alerts, ba-dashboard sends 0.4 MB instead of 5.8.
- The texts of the alerts are written three times faster, with less memory.

Good to know:

- The creation of an issue was tried with a real Gitea, whose API is the one of GitHub, and with servers made for the tests, not with
  the real GitHub, GitLab and Jira.
- The application of ba-dashboard was tried in Firefox and Chrome on a computer, not on a real phone.

Better, thanks to GautDlpr:

- The evaluations, the history, the metrics, ba-dashboard, the digests and the noisy alerts use less memory and processor time.
- More tests of the permissions, of the approvals, of the sessions, of the exports and of what the customers must never see.


## 0.18.3 - 2027-01-02

A security fix: upgrade if other people can reach ba-ui or the API, or if you use `kubernetes_rules`. Nothing else changes, and the
configurations and the data remain the same, unless a rule or a search is over the limits below. The fix is also in 1.0.0-rc.4.

- **Security**: someone with a few rights could delay the alerts, or use far more memory than the limits of 0.18.2 and 1.0.0-rc.3 allow. An
  account that can only read could do the first one, with searches in the history that compare long filters with the active alerts.
  Anyone who can write a `PrometheusRule` object that bealerted reads could do the second one, with the queries of a template or with the
  labels of the alerts. Versions up to 0.18.2 and 1.0.0-rc.1 to 1.0.0-rc.3 have the problem: see
  [GHSA-8c43-3vrj-xhcc](https://github.com/bealerted/bealerted/security/advisories/GHSA-8c43-3vrj-xhcc).

A search no longer makes the alerts wait. The fix also adds limits, far above what is usually needed:

- a search in the history has 20 words at most, and 2 seconds to compare its filters with the active alerts. Above, it is refused;
- the queries in the labels and annotations of a rule can give 50 MB at most in one evaluation. Above, the text has the error instead.
  If it is a label, the evaluation fails and the alerts of the rule do not change.

With `kubernetes_rules`, two more limits only concern the rules of these objects:

- an answer to a query has 32 MB at most. Above, the evaluation of the rule fails and its alerts do not change, if it is the query of the
  rule or of a label. If it is the query of an annotation, the alert leaves with the error instead of this text;
- the labels of the alerts of each namespace take 100 MB at most together. Above, the evaluation of the rule fails and its alerts do not
  change.

## 0.18.2 - 2027-01-02

A security fix: upgrade if other people can reach ba-ui or the API, or if you use `kubernetes_rules`. Nothing else changes, and the
configurations and the data remain the same, unless a rule is over the limits below. The fix is also in 1.0.0-rc.3.

- **Security**: a short text could use all the memory, or stop the evaluation of all the rules. It can be an expression with `WITH` templates,
  despite the limit of 0.18.1 and 1.0.0-rc.2, a template in an annotation, a regular expression, or a long expression. Anyone who can write a
  `PrometheusRule` object that bealerted reads, or send a request to the API, even with an account that can only read, could do it.
  Versions up to 0.18.1, 1.0.0-rc.1 and 1.0.0-rc.2 have the problem: see
  [GHSA-x7p3-m6p4-f5f6](https://github.com/bealerted/bealerted/security/advisories/GHSA-x7p3-m6p4-f5f6).

The fix adds limits, far above what rules usually need. Such a text is now refused when the configuration is read, or its alert leaves with
the error instead of the text:

- an expression with more than 5,000 words and signs, or whose `WITH` templates make it much longer, and the expressions of a
  `PrometheusRule` object that take too long to read together;
- a label or an annotation of more than 64 KB, or whose template loops for too long, or calls a template with more than 100 arguments;
- a regular expression of more than 128 KB, or with too many repetitions such as `x{1000}`. In a request, for a filter or a silence, the
  limit is lower: a list of 300 servers after a prefix, or of more than 1,000 alone, is accepted. A request has 200 filters at most.

With `kubernetes_rules`, the labels and annotations of each namespace may also use a quarter of a processor and 100 MB together. Above,
only the rules of this namespace have an error.

## 0.18.1 - 2027-01-01

A security fix: upgrade if other people can reach ba-ui or the API, or if you use `kubernetes_rules`. Nothing else changes, and the
configurations and the data remain the same. The fix is also in 1.0.0-rc.2.

- **Security**: a short MetricsQL expression with `WITH` templates could use all the memory and stop bealerted. Anyone who can
  try a rule in ba-ui, or write a `PrometheusRule` object that bealerted reads, could send it. Such an expression is now refused when its
  templates make it longer than 100,000 bytes. Versions 0.17.0 to 1.0.0-rc.1 have the problem: see
  [GHSA-vg4h-g2p5-gmj7](https://github.com/bealerted/bealerted/security/advisories/GHSA-vg4h-g2p5-gmj7). If you cannot upgrade now,
  `features: {rule_trials: false}` closes the first way.

## 0.18.0 - 2026-12-27

Rules on the logs of Loki, a rule that you can try on the past before you deploy it, and what was decided after an incident no longer forgotten.

An upgrade needs no change of the configurations, and the instances of a cluster can be upgraded one after
the other. Before the upgrade, know that:

- **ba-incident cannot go back to 0.17.0**: its database gets a new table at the start, and an older version then
  refuses to start. Make a backup before the upgrade. With MySQL or MariaDB, let the first start finish: if it is stopped
  while it changes the database, the next start can fail. The other programs can go back to 0.17.0 with their data, once the
  new settings are removed from their configurations.
- **ba-inventory reads the release notes** of the services that have an update, and shows them in its page. With GitHub, it reads
  them in advance only if you gave a token. `release_notes: false` turns this off.
- **Editors can run any query on your data sources** in ba-ui, to try a rule. Without `accounts`, this is everyone who can open
  ba-ui. `features: {rule_trials: false}` turns this off.

New in bealerted:

- [Loki](https://bealerted.github.io/docs/rules.html#loki): the rule files of its ruler work as they are, in LogQL. An error or a partial
  answer never ends an alert.
- [Try a rule](https://bealerted.github.io/docs/web-interface.html#try) in ba-ui: when it would have fired in the last days, for how
  many alerts, and how many of them its `for` would have avoided. Nothing is sent or written.

New in the programs:

- ba-incident lists [what to do next](https://bealerted.github.io/docs/ba-incident.html#tasks) after an incident, with a person and a last
  day. An alert reminds the team of what is late.
- ba-action can ask [several people](https://bealerted.github.io/docs/ba-action.html#people) to approve a run, with `approval: 2`. They can
  answer in ba-action, ba-dashboard or ba-incident.
- ba-inventory shows [the release notes](https://bealerted.github.io/docs/ba-inventory.html#notes) of all the versions between yours and
  the latest one, on one page. It also names the versions without notes.
- [`ba-tool history`](https://bealerted.github.io/docs/ba-tool-server.html#history) searches the past alerts and exports them, in CSV for a
  spreadsheet or in JSON. An export is complete, or there is none.

Fixed:

- With more alerts firing than one page holds, an alert that ended while the history was read page by page could be missing from it.

Good to know:

- Loki was tested with version 3.7. `variants`, which is experimental there, is refused. `ba-tool test-rules` does not test rules in LogQL.
- With `approval: 2`, name the accounts of ba-dashboard and ba-incident in `on_behalf_of`, and upgrade these two programs too: an
  older one does not show that other people are needed.
- With VictoriaMetrics, VictoriaLogs and Loki, a long trial evaluates the rule less often than in reality, and tells it: short problems may be missed.

Better, thanks to GautDlpr:

- The documentation tells from which directory the relative path of a `ca_file` starts.
- More tests of the permissions of files, of the backups, of the audit logs, of the public messages and of the feeds of ba-status.

## 0.17.0 - 2026-12-27

bealerted at home in Kubernetes, a dashboard that each team can make its own, and ba-tool that reads all your files before you use them.

An upgrade needs no change of the configurations, and the instances of a cluster can be upgraded one after
the other. All the programs can go back to 0.16.0 with their data, once the new settings are removed from their
configurations. Before the upgrade, know that:

- **`ba-tool check` is stricter**: it now opens the certificates of the data sources, of the Alertmanagers and of `remote_write`,
  as bealerted does at its start. In a CI that does not have these files, it fails: use `ba-tool check-all --allow-missing` there.
- **The page of ba-status has an RSS feed and a calendar** if it shows the incidents of ba-incident. They have nothing more than the
  page. Their two names, `feed` and `calendar`, are in English until you translate them. `page: {feeds: false}` removes them.

New in bealerted:

- [Kubernetes](https://bealerted.github.io/docs/kubernetes.html): bealerted reads its rules in the `PrometheusRule` objects, and
  finds its data sources and Alertmanagers. An invalid object does not stop the others.
- [A Helm chart](https://bealerted.github.io/docs/helm.html) installs bealerted, and each program only if you want it.

New in the programs:

- [One bar](https://bealerted.github.io/docs/configuration.html#navigation) in the pages for the team, to go from one program to another,
  with the links that you give in `web: {navigation: …}`.
- ba-dashboard has [named views](https://bealerted.github.io/docs/ba-dashboard.html#views), such as one for each team,
  [a sound or a notification](https://bealerted.github.io/docs/ba-dashboard.html#signals) of the browser for the new serious alerts, and
  [one silence for several cards](https://bealerted.github.io/docs/ba-dashboard.html#several-cards), which shows what it will mute.
- ba-display shows [the open incidents, the maintenances and the products](https://bealerted.github.io/docs/ba-display.html#around)
  next to the alerts.
- ba-status has [an RSS feed and a calendar](https://bealerted.github.io/docs/ba-status.html#feeds) of the incidents and maintenances.
- ba-inventory warns [before a version is no longer maintained](https://bealerted.github.io/docs/ba-inventory.html#support), and finds
  [the latest versions](https://bealerted.github.io/docs/ba-inventory-configuration.html#latest) in GitLab, Gitea, Forgejo and the
  registries of Docker images.
- [`ba-tool check-all`](https://bealerted.github.io/docs/ba-tool-files.html#check-all) finds and checks the files of all the programs, with
  reports for GitHub and GitLab. [`ba-tool lint-rules`](https://bealerted.github.io/docs/ba-tool-files.html#lint-rules) finds the
  rules that are valid, but that would wake someone up for nothing.
- `--listen` gives the address of any program on its command line, as for bealerted.

Good to know:

- The `VMRule` objects of VictoriaMetrics are not read, only `PrometheusRule`.
- The chart was tested in a small Kubernetes made for tests (kind), not at a cloud provider.
- The sound and the notifications of ba-dashboard were tried in Firefox, not in Chrome nor Safari. A browser slows down a hidden tab: a
  signal can then be a minute late.
- `support` sends the name of the product to endoflife.date, and nothing else. It is only used if you ask for it.
- ba-tool is larger: 44 MB instead of 31, as it knows the files of all the programs.

Better, thanks to GautDlpr:

- The writes to VictoriaMetrics and Prometheus, the clusters, the inhibition, the history, ba-dashboard and ba-status use less memory
  and processor time.
- The README tells how to check the origin of the Debian packages before their installation.
- More tests of the services, of the images, of the Helm chart and of the backups.

## 0.16.0 - 2026-12-27

Fewer useless messages, a record of who changed what, and AI assistants that can read your alerts if you connect them.

An upgrade needs no change of the configurations, and the instances of a cluster can be upgraded one after
the other. Before it, know that:

- **ba-incident cannot go back to 0.15.0**: its database gets a new table at the start, and an older version then
  refuses to start. Make a backup before the upgrade.
- **An alert that keeps starting and ending sends fewer messages**: one when it becomes unstable, one when it is stable
  again. Its end is then notified up to 30 minutes later. `features: {unstable_alerts: false}` keeps the previous behavior.
- **The page of ba-status shows the last 90 days** of each product and its availability, for your customers too. They
  start with this version. Three new texts, `availability`, `problem_days` and `no_data`, are in English until you translate
  them. `page: {history_days: 0}` removes it all.
- All the programs except ba-display have a new address for AI assistants, `/mcp`, with the same passwords and accounts
  as the rest. An assistant can only read, unless you allow more. `features: {mcp: false}` in bealerted, and
  `mcp: {enabled: false}` in the others, disable it.
- The changes that people make are now recorded, for one year. Whoever can read a program can read them; in ba-status, only
  the team. `features: {audit_log: false}` in bealerted, and `audit_retention: 0` in the others, stop it.
- ba-dashboard stored nothing until now. In a container, give it a volume for `/var/lib/ba-dashboard`: without it,
  the record is lost with the container.

New in bealerted:

- [Unstable alerts](https://bealerted.github.io/docs/alertmanager.html#unstable): one message instead of dozens for an alert that
  starts 5 times in one hour.
- [A limit of messages](https://bealerted.github.io/docs/alertmanager.html#limit) for a receiver. Past it, one summary replaces
  the next messages. There is no limit by default.
- [Noisy alerts](https://bealerted.github.io/docs/web-interface.html#noisy), a page of ba-ui: those that fire the most, end at once or
  remain for weeks, and what to change in their rules, such as a longer `for`, with the number of alerts that it would have avoided.
- [The graph of an alert](https://bealerted.github.io/docs/web-interface.html#graph) in ba-ui: the values that its rule saw before,
  during and after it, with the threshold.

New in the programs:

- [An audit log](https://bealerted.github.io/docs/web-interface.html#audit) in bealerted, ba-dashboard, ba-incident, ba-status and
  ba-action: who created a silence, approved an action or changed an incident, and when.
- [AI assistants](https://bealerted.github.io/docs/ai-assistants.html) can use bealerted and its programs, with the Model Context
  Protocol. The configuration names each change that they may make, such as a silence of 24 hours at most.
- ba-action checks [the effect of an action](https://bealerted.github.io/docs/ba-action.html#effect), and can run another one if the first
  was not enough.
- ba-status shows [the last 90 days](https://bealerted.github.io/docs/ba-status.html#history). The team can correct the past, for
  example after a false alert.

Good to know:

- While a cluster is being upgraded, an instance in version 0.15.0 may still notify the end of an unstable alert.
- With a limit, even a serious alert may wait for the next summary: use another receiver for those that cannot wait.
- The text of an alert can be written by anyone, and an assistant reads it. Allow it only the changes that you would
  accept by mistake.
- The audit log helps a team to know what happened. It proves nothing against someone who can write on the disk of the server.

Fixed, thanks to GautDlpr:

- `ba-tool migrate` keeps the external labels with an empty value, and refuses those that are malformed.
- ba-tool shows all the time intervals that mute an alert, when several groups are muted.
- bealerted no longer starts to send another batch of alerts while it stops.
- The rules, the digests, the history, the groups of alerts and ba-inventory use less memory and processor time.

## 0.15.0 - 2026-12-26

bealerted tells when a rule can no longer fire because its data disappeared, and ba-tool shows what a new
configuration would change before you use it.

An upgrade needs no change of the configurations, and the instances of a cluster can be upgraded one after
the other. Before it, know that:

- **ba-incident cannot go back to 0.14.0**: its database gets a new table at the start, and an older version then
  refuses to start. Make a backup before the upgrade.
- bealerted sends a few more queries to the data sources: one small query every 5 minutes for each selector of a group.
  `features: {missing_data: false}` stops them.
- ba-inventory now connects to the `https` addresses of `link`, which it only showed before, to read their certificates.
  If it sends alerts, it can send a new one, `ServiceCertificateExpiring`. `certificates: {enabled: false}` stops both.

New in bealerted:

- [Rules that no longer find their data](https://bealerted.github.io/docs/evaluation.html#missing-data). If a metric gets another name
  or an exporter stops, a rule stays silent as if all was well. ba-ui, the API, the log and a metric now tell it.
  No alert is created: the documentation has a rule for that.
- The history of the alerts has an address in the API, `/api/bealerted/v1/history`.

New in the programs:

- [`ba-tool compare`](https://bealerted.github.io/docs/ba-tool-routes.html#compare) tells which alerts would go to other receivers with
  another configuration, from the current alerts or those of the last days. It also reads the files of Alertmanager,
  to compare before a migration.
- ba-inventory shows when [the TLS certificates](https://bealerted.github.io/docs/ba-inventory.html#certificates) of the services expire,
  and warns 14 days before.
- ba-incident helps to write [the review](https://bealerted.github.io/docs/ba-incident.html#review) of a resolved incident: the dates, the
  people and the timeline are already there. It can be exported to Markdown.
- In ba-status, a product can [depend on others](https://bealerted.github.io/docs/ba-status.html#depends): a problem of the database is
  declared once, and all the products that need it show it. The database itself can stay hidden from the customers.

Good to know:

- Missing data is searched only for the rules on metrics, and only for data seen in the last 7 days.
  `missing_data: false` in a rule or a group is for data that comes and goes.
- `ba-tool compare` compares the receivers, not the settings of their channels, such as an address.
- `ba-tool compare --history` needs a server in version 0.15.0. The rest also works with an Alertmanager.

Fixed, thanks to GautDlpr:

- Writing the schedule of a recurring silence in another way, such as `@weekly` instead of `0 0 * * 0`, no longer brings back
  the periods that someone ended.
- ba-dashboard and the other programs keep the last known alerts if a server answers without a list of alerts.
- The digests always show the groups in the same order.
- `ba-tool migrate` keeps the parameters in the address of a data source given with its full path, and refuses a
  command that still has shell parameters such as `$1`.
- The server commands of ba-tool accept `--` as the value of an option, and no longer end with 0 if they could not
  write their result.
- `ba-tool test-rules` runs a file once, even if several patterns find it, and `ba-tool import-silences` refuses a file
  that has `null` instead of a list.
- A directory given instead of a rule or template file has a clear error.
- Searches in the history, imports of silences and patterns that find the same template files several times are faster.

## 0.14.0 - 2026-12-26

People log in with the accounts of their organization, silences come back every week, and another receiver
takes over when a channel fails.

An upgrade needs nothing: the configurations and the stored data do not change, and the instances of
a cluster can be upgraded one after the other. Two things may look different:

- The default texts of the notifications have a link to the runbook of an alert, if it has the annotation
  `runbook_url` or `runbook`. Your own texts do not change.
- With a pattern such as `templates/**/*.tmpl`, the files are now read in the order of their paths. If two files
  define a template with the same name, another one may be used: the last file wins.

New in bealerted:

- [Accounts and roles](https://bealerted.github.io/docs/security.html#accounts) in ba-ui and the API. A `viewer` reads everything
  and changes nothing, an `editor` can do everything. The author of a silence created in ba-ui is the person who
  logged in. `basic_auth_users` still works, but not with `accounts`.
- [Recurring silences](https://bealerted.github.io/docs/web-interface.html#recurring), such as every Sunday from 2:00 to 4:00. Each
  period is an ordinary silence, which `amtool` and Grafana also see.
- [A fallback receiver](https://bealerted.github.io/docs/alertmanager.html#fallback), used only when a channel fails. Its messages
  say which receiver they replace.
- A button to open the runbook of an alert, in ba-ui, ba-dashboard and ba-incident, and a link in the notifications.

New in the programs:

- People can log in with [OpenID Connect](https://bealerted.github.io/docs/ba-dashboard-configuration.html#oidc) or
  [SAML 2.0](https://bealerted.github.io/docs/ba-dashboard-configuration.html#saml), in ba-ui, ba-dashboard, ba-incident, ba-status,
  ba-inventory and ba-action. Their groups give their role. The users of the configuration still work, for when the
  provider is down. Tried with Keycloak and Dex.
- ba-dashboard [creates an incident](https://bealerted.github.io/docs/ba-dashboard.html#incidents) in ba-incident from the alerts
  that you choose, and shows the one of each alert. Both programs must have this version.
- ba-action [waits for the right time](https://bealerted.github.io/docs/ba-action.html#hold): an action can have hours, and does
  not run during a maintenance of ba-incident. Several actions can share
  [a limit](https://bealerted.github.io/docs/ba-action.html#shared), to never restart two machines at once.
- [`ba-tool migrate`](https://bealerted.github.io/docs/migration.html) writes the configuration of bealerted from the command that
  starts vmalert or Alertmanager, and lists what has no equivalent.

Good to know:

- With `accounts`, the programs that send alerts to bealerted or create silences need an account with the role
  `editor`.
- The groups of a person are read when they log in. Someone removed from the provider keeps their session
  until its end, 12 hours at most by default. A restart ends all the sessions.
- With SAML, a login that starts from the page of the provider is refused, and "Log out" only ends the session of
  the program.
- In a cluster, each instance has its own sessions: the load balancer must always send a person to the same one.

Fixed, thanks to GautDlpr, who also corrected the new features before this release:

- The order of the files that a pattern with `**` finds no longer depends on the directories: see above.
- `ba-tool import-silences` is much faster when the server already has many silences.
- A request for the history stops at once when its page is closed, even with many firing alerts.

## 0.13.2 - 2026-12-26

Corrections in bealerted and in its programs. Thank you to GautDlpr, who reported and fixed all of them.

An upgrade needs nothing: the configurations and the stored data do not change, and the instances of
a cluster can be upgraded one after the other.

Fixed:

- An active silence keeps its exact start when it is changed. Before, it lost the fraction of a second.
- `labelmap_all` no longer loses a value when a new name of a label is also the old name of another one.
- ba-dashboard no longer shows as one silence those that have not started yet and start at different
  times.
- ba-status uses the start of an alert on the servers of the product. When another server had the same
  alert for longer, the product could change its state too early.
- `ba-tool import-silences` sees a change of the annotations of a silence, and no longer skips it. A
  file with several versions of the same silence is also imported correctly.

Improved:

- `ba-tool replay` stops at once after an error or an interruption, even for a long period.
- The silences of a large cluster are merged faster, and so are the lists of alerts of `ba-tool` and the
  similar incidents of ba-incident.

## 0.13.1 - 2026-12-26

Corrections, most of them in bealerted. Thank you to GautDlpr, who reported and fixed all of them.

An upgrade needs nothing: the configurations and the stored data do not change, and the instances of
a cluster can be upgraded one after the other.

Fixed:

- An alert keeps the same labels at each evaluation when its rule replaces a label and also sets the one
  with `exported_`, such as `host` and `exported_host`. Before, it could end and start again without
  reason. The label of the rule now always wins.
- The late end of a previous alert no longer ends the current one, which sent a false resolution.
  Alertmanager does it.
- An Alertmanager that is discovered with an address that ends with `/`, such as
  `/api/v2/alerts/`, no longer counts as another one, with a wrong address.
- A digest of 29 February that was missed during a long stop is sent, and a digest is no longer skipped
  when the clocks change by half an hour.
- The home page of ba-ui has the current day when its period starts on a day without midnight, because
  of a clock change.
- `ba-tool replay` respects the size of a request for a very long series.

Improved:

- Less memory is used to restore the alerts after a stop, to sort the changes of a rule with many
  alerts, to match alerts in the programs, and when the queue of a `remote_write` is full. A long queue
  of alerts is sent faster.

## 0.13.0 - 2026-12-26

`ba-action`, the seventh of the
[programs around bealerted](https://bealerted.github.io/docs/programs.html), and the last one planned:
your own actions, when alerts and metrics meet several conditions.

An upgrade needs nothing: the configurations and the stored data do not change, and the instances of
a cluster can be upgraded one after the other. bealerted never needs `ba-action`, whose service does
not start by itself.

New:

- [`ba-action`](https://bealerted.github.io/docs/ba-action.html) runs a command, or sends an HTTP
  request, when alerts and metrics meet all your conditions. Its actions are only in its configuration.
- An action runs once by default, and never without end. If a server or a data source does not answer,
  nothing runs.
- An alert tells when an action failed, or did not help.
- An action can wait for the approval of someone, which only covers what they saw. `dry_run` only tells what would have run.
- It is in the package and the archive `ba-utils`, with a systemd service, and has a Docker image,
  `ghcr.io/bealerted/ba-action`. The image has no shell: to run your commands, build your own from it.
- `ba-dashboard` and `ba-incident`: with the new setting `actions`, people can approve the runs of
  `ba-action` there. An incident only shows those that have an alert similar to its own ones. To go
  back to 0.12.0, remove this setting first.

## 0.12.0 - 2026-12-26

`ba-inventory`, the sixth of the
[programs around bealerted](https://bealerted.github.io/docs/programs.html): the versions of your
services, with their updates and their known vulnerabilities.

An upgrade needs nothing: the configurations and the stored data do not change, and the instances of
a cluster can be upgraded one after the other. bealerted never needs `ba-inventory`, whose service
does not start by itself.

New:

- [`ba-inventory`](https://bealerted.github.io/docs/ba-inventory.html) shows the version of each service
  that you declare, read at an address or in the metrics, and the latest one of its project, on GitHub
  or at another address.
- It shows the known vulnerabilities of the versions that run, from OSV and from the advisories of the
  projects on GitHub. Only the names of the projects are sent, never your versions.
- An update is an alert of a low level in bealerted, and a known vulnerability one of a high level. You
  can choose other ones, for all the services or for one, or no alert.
- A version that cannot be read or compared is shown as unknown, never as up to date or safe.
- It is in the package and the archive `ba-utils`, with a systemd service, and has a Docker image,
  `ghcr.io/bealerted/ba-inventory`.

Changed:

- An alert of `ba-incident` about its backups goes to all the instances of a cluster.

## 0.11.0 - 2026-12-26

`ba-status`, the fifth of the
[programs around bealerted](https://bealerted.github.io/docs/programs.html): the status page of your
products, for your customers.

**Before an upgrade of `ba-incident`:** make a backup. Its first start updates the database, and 0.10.0
can no longer use it. The other programs need nothing, the configuration does not change, and the
instances of a cluster can be upgraded one after the other. bealerted never needs `ba-status`, whose
service does not start by itself.

New:

- [`ba-status`](https://bealerted.github.io/docs/ba-status.html) shows whether each product is
  operational, degraded or unavailable, from the alerts of one or several bealerted, or Alertmanager.
  You choose which alerts say so, and for how long. The page never shows an alert, a label or a
  server, and says when a state is unknown. All its texts can be translated.
- Your team can correct a state by hand, with a comment and an end.
- With `ba-incident`, the page also has its public messages and the maintenances with a title for the
  customers.
- A customer can ask to be told that a product works again, by
  [email or by the browser](https://bealerted.github.io/docs/ba-status-subscriptions.html). They get
  one message, and their address is then removed.
- Several instances can share the corrections and the subscriptions.
- It is in the package and the archive `ba-utils`, with a systemd service, and has a Docker image,
  `ghcr.io/bealerted/ba-status`.
- `ba-incident`: a maintenance can have a title and a text for the customers, and
  `/api/ba-incident/v1/public` gives all that is written for them.

Changed:

- `ba-incident`: a public message always needs a public title, even if it is not sent anywhere.

## 0.10.0 - 2026-12-25

`ba-incident`, the fourth of the
[programs around bealerted](https://bealerted.github.io/docs/programs.html): the log of the response
to each incident. `ba-dashboard` has accounts.

An upgrade needs no change of the configuration, and the instances of a cluster can be upgraded one
after the other. bealerted never needs `ba-incident`, whose service does not start by itself.

New:

- [`ba-incident`](https://bealerted.github.io/docs/ba-incident.html) turns alerts into an incident,
  with the messages of the team, its status, and who did what, until someone resolves it. It suggests
  the similar incidents of the past, with the reason and their last message.
- Its public messages are sent by the receivers of bealerted that you choose. The title of the team
  is never sent, and the log tells who got each message.
- Its planned maintenances create the silences in bealerted or Alertmanager, change them and remove
  them.
- All is in SQLite, MySQL, MariaDB or PostgreSQL, with
  [scheduled backups](https://bealerted.github.io/docs/ba-incident-backups.html) to a directory or to
  S3, an alert if they fail, and a command to restore one into any of these databases.
- It is in the package and the archive `ba-utils`, with a systemd service, and has a Docker image,
  `ghcr.io/bealerted/ba-incident`.
- `ba-dashboard`: `accounts` lists who can log in, with a form on the page instead of the window of the
  browser. An `editor` changes the silences, a `viewer` only reads. The `basic_auth_users` of `web`
  still work.
- `POST /api/bealerted/v1/messages` sends a text to the channels of a receiver, without any alert, and
  `GET /api/bealerted/v1/receivers` tells which channels can have one. Whoever can use the API can use
  it, as for the tests of the receivers: `features: {messages: false}` disables it.

## 0.9.0 - 2026-12-25

`ba-display`, the third of the
[programs around bealerted](https://bealerted.github.io/docs/programs.html): the alerts where nobody
can click or scroll.

An upgrade needs no change of the configuration, and the instances of a cluster can be upgraded one
after the other. bealerted never needs `ba-display`, whose service does not start by itself. The
programs `bealerted`, `ba-tool` and `ba-dashboard` work as in 0.8.0.

New:

- [`ba-display`](https://bealerted.github.io/docs/ba-display.html) shows the alerts of one or several
  bealerted, or Alertmanager, on screens. The cards are as large as they can be while all of them
  fit. If there are too many, the most serious ones stay, or the pages turn. A screen says when a
  server, or ba-display itself, no longer answers.
- Its widgets show alerts in the `iframe` of another page, only for the sites that you choose if you
  set `sites`.
- Its images tell in a README whether some alerts fire. They are `unknown`, never `ok`, when no alert
  fires but a server does not answer.
- With passwords, everything asks for one, except the widgets and the images that are `public`.
- It is in the package and the archive `ba-utils`, with a systemd service, and has a Docker image,
  `ghcr.io/bealerted/ba-display`.

## 0.8.0 - 2026-12-25

`ba-dashboard`, the second of the
[programs around bealerted](https://bealerted.github.io/docs/programs.html): a web page with the
alerts of several bealerted, and their silences.

An upgrade needs no change of the configuration, and the instances of a cluster can be upgraded one
after the other. bealerted never needs `ba-dashboard`, whose service does not start by itself.

New:

- [`ba-dashboard`](https://bealerted.github.io/docs/ba-dashboard.html) shows the alerts of one or
  several bealerted, or Alertmanager, each one only once. It groups them in cards by label, filters
  them, tells why some are muted, and shows which server no longer answers.
- It creates, changes and ends silences on several servers at once, unless `read_only` is set.
- It is in the package and the archive `ba-utils`, with a systemd service, and has a Docker image,
  `ghcr.io/bealerted/ba-dashboard`.

Fixed:

- ba-ui: while a text was selected, the page did not show the changes. Now they wait for 10 seconds
  at most.

## 0.7.0 - 2026-12-25

`ba-tool`, the first of the [programs around bealerted](https://bealerted.github.io/docs/programs.html):
it checks your files, manages the alerts and the silences, and tells who is notified.

**Before an upgrade:** the commands `check`, `replay`, `test-rules` and `test-receiver` of
`bealerted` are now in `ba-tool`, with the same options. Install the package `ba-utils`, or
download the archive `ba-utils`, and replace `bealerted check` with `ba-tool check` in your
scripts. The Docker image has both: add `--entrypoint ba-tool`. The configuration does not change,
and the instances of a cluster can be upgraded one after the other. To go back to 0.6.1, first
remove `route_simulator` from `features` if you use it.

New:

- The package and the archive `ba-utils`, with `ba-tool`. The next programs will be there too, with
  the same version as bealerted, which never needs them.
- `ba-tool alerts` lists the current alerts, and `ba-tool send-alert` sends one, or its end.
- `ba-tool silences`, `add-silence`, `update-silence`, `end-silence`, and `import-silences` to
  restore the silences or copy them to another server. These commands and those of the alerts also
  work with an Alertmanager.
- `ba-tool route` and the page **Routes** of ba-ui tell who would be notified of an alert, and what
  mutes it: a silence, another alert or a time interval. Nothing is sent. With `--config`, the
  command reads the files instead of asking a server, and `--expect` makes it a test for a CI
  pipeline. The feature `route_simulator` disables it on a server.
- `ba-tool status` shows the state of bealerted, and fails if a data source, a channel, an
  Alertmanager, a `remote_write` or another instance has a problem.
- API: `/api/bealerted/v1/route`, `/api/bealerted/v1/status` and `/api/bealerted/v1/datasources`.

Changed:

- The program `bealerted` is smaller, as it only has the commands `run` and `version`.
- The menu of ba-ui folds below a width of 1272 pixels, instead of 1184.

## 0.6.1 - 2026-12-25

Fixes found by a review of all the code, mostly about restarts, a test of the digests, and
`allowed_hosts`.

**Before an upgrade:** `gotify_token` in `global` is now only for the server of `gotify_url`. A
receiver with another `url` needs its own token: without one, the configuration is refused. Run
`bealerted check` first. A channel whose address redirects with the status 301, 302 or 303 now
fails with a clear error: replace it by the final address. The instances of a cluster can be
upgraded one after the other. To go back to 0.6.0, first remove `allowed_hosts` if you use it.

New:

- The page Digests of ba-ui has **Send a test**: it sends a digest to one channel or all of them,
  with a title that starts with `[TEST]`.
- `allowed_hosts` in the section `web` only accepts the requests for the names that you give. It
  protects an instance without a password from the pages of other sites (DNS rebinding). Without
  it, nothing changes.

Fixed:

- After a restart, a rule could end the state of the active alerts of another rule with the same
  name, in the same group or in one with the same name, for example `warning` and `critical`.
  They were pending again.
- After a restart, an alert whose labels are changed by `alert_relabel_configs` waited for its
  `for` again, without `remote_write`.
- After a stop of several minutes, a group could be notified as resolved although one of its
  alerts was only waiting for news.
- The end of an alert was never notified if `repeat_interval` was at most half of
  `group_interval`.
- The global token of Gotify was sent to the other servers of the receivers, and the one of ntfy
  could be sent without encryption.
- A notification was lost, but counted as sent, if the server answered with a redirect that drops
  the message, for example from HTTP to HTTPS. A webhook still accepts 302 and 303: some programs
  answer so once they have the message.
- With Signal, LINE and Twilio, a recipient that kept failing made the others receive the same
  message at each `group_interval`.
- In a cluster, an instance without alerts in its history could cancel a digest for all the
  others, with `send_empty: false`.
- Many groups at once are notified much faster: 30,000 took 10 seconds, and now take less than
  one.
- A reload during the start of the program could block it.
- A reload in the middle of the evaluation of a group no longer gives two values to a series at
  the same time, which Prometheus refuses.
- If a reload removes a rule and changes another one with the same name, each alert keeps the
  state of its own rule.
- The token of Gotify or Rocket.Chat does not follow a redirect to another server.
- Slack: `api_url_file` of a receiver is used even if `global` has a token. With
  `update_message`, a new message replaces the first one if someone deleted it, instead of a
  failure for each notification.
- ntfy: a token replaces the authentication of the global `http_config`, as for the other
  channels.
- The address of `http_sd_configs` and `remote_write` keeps its last slash.
- `bealerted check` also reads the certificates of the receivers, and the token and certificates
  of the cluster.
- A digest does not count twice an alert that ends while it is written. A digest that a reload
  adds is also sent later if it was missed because of a crash.
- With a full disk, the old files of the history are still removed.
- In a cluster, an incomplete silence sent by another instance is ignored: it stopped the
  program. An address written twice in `peers` no longer breaks `/metrics`.
- The data sources are still checked every 30 seconds if the clock of the system goes back.
- ba-ui keeps the focus of the keyboard on the same button after a refresh.

## 0.6.0 - 2026-12-25

A single configuration file for everything, a Unix socket, and digests of the alerts.

**Before an upgrade:** nothing needs a change. `--alertmanager-config` still works, and the
packages keep the options that you have, even if you never changed them. The instances of a
cluster can be upgraded one after the other. To go back to 0.5.0, first remove the new sections
from the configuration: it refuses them.

New:

- The configuration of bealerted has all the settings, and `--alertmanager-config` is
  optional. `route`, `receivers`, `inhibit_rules`, `time_intervals`, `templates` and `global`
  have the format of Alertmanager. With both files, the configuration has priority: its route
  and its inhibition rules replace those of the Alertmanager file, as do its receivers, time
  intervals and templates with the same name. `global` only applies to the receivers of its own
  file.
- What only the command line had can also be in the configuration: `rule_files`,
  `rule_templates`, `web` (address, HTTPS and passwords), `storage`, `cluster` and
  `log_notifications`. An option of the command line wins over the configuration.
- Digests: `digests` in the configuration sends the alerts of the last hours or days to a
  receiver, at the times of a cron expression. Each digest can filter the alerts, group them,
  have its own templates, and be sent or not if there was no alert. The new page Digests of
  ba-ui shows their results, previews them and sends them at once. They need the history, and
  `digests: false` in `features` disables them.
- Metrics of the digests: `bealerted_digest_last_run_timestamp_seconds` and
  `bealerted_digest_last_run_successful`.
- The API, ba-ui and the metrics can also use a Unix socket, in addition to the TCP address or
  instead of it: `socket` and `socket_mode` in `web`, or `--socket`. The passwords and HTTPS
  also apply to it.

Changed:

- `check`, `replay` and `test-receiver` use what the configuration has, without other options.
- Packages: a new installation starts with `/etc/bealerted/bealerted.yml`. The service has the
  directory `/run/bealerted` for its socket.

## 0.5.0 - 2026-12-24

See what happened: a home page, the history of the alerts and the results of the notifications.

**Before an upgrade:** with `--alertmanager-config`, bealerted now keeps the alerts that are
over in its storage directory, for 90 days and up to 1 GB. Check the free space, or change the
duration with `--history-retention`; `0` disables the history. Nothing else needs a change, and
the instances of a cluster can be upgraded one after the other. Each instance has its own
history and its own results of the notifications.

New in ba-ui:

- Home page, which is now the first one: firing alerts with and without the silenced ones,
  firing rules, alerts of each level (label `level`: `critical`, `high`, `medium` or `low`),
  alerts of each day, alerts and notifications of each receiver, and share of each data source.
- History of the alerts: their start, their end, their labels and their annotations. The page
  loads 50 alerts at a time, and searches by period, state, label or text.
- Notifiers: each receiver opens to show its channels. A channel whose last attempt failed is
  in red, with its error, without opening anything, and a filter shows only those.

New in bealerted:

- Results of the notifications of each channel, kept for 30 days in the storage directory:
  their number sent and lost by hour, and the last 100 failures with their error and their
  alerts. A restart no longer hides a channel in error. `--notifier-retention` changes the
  duration, and `0` disables it.
- Metrics of the channels, which a restart does not reset: `bealerted_receiver_in_error`,
  `bealerted_receiver_recent_notifications`, `bealerted_receiver_last_success_timestamp_seconds`
  and `bealerted_receiver_last_failure_timestamp_seconds`.
- `features` in the configuration disables the parts that the alerts do not need: web
  interface, home page, history, tests of the receivers, checks of the data sources, metrics,
  reload over HTTP and results of the notifications. All of them are enabled by default. With
  `--alertmanager-config`, `--config` no longer needs rules if its file only has `features`.
- `--storage-path` works without `--alertmanager-config`, to keep the history of the rules.
  By default, it is then only in memory.

Fixed:

- A `.json` file of `file_sd_configs` that was empty for a moment, while another program was
  writing it, removed all its servers. It is now an error, as in Prometheus, and the known
  servers remain.

## 0.4.0 - 2026-12-24

Test the rules and the notifications before relying on them.

**Before an upgrade:** with VictoriaMetrics, the queries of the rules now look back over 5
minutes instead of the interval of the group, as with vmalert. This fixes alerts that ended
between two samples when the samples were less frequent than the evaluations. It also changes
the result of functions without a window, such as `rate(x)`, and of subqueries without a step,
such as `x[1h:]`. To keep the previous behavior in a group, set its `params`, for example
`params: {step: [30s]}` with an interval of 30 seconds.

New:

- Unit tests of rules: `bealerted test-rules` runs the files of `promtool test rules` and
  `vmalert-tool unittest`, without any server. The expressions are evaluated by the code of
  Prometheus and VictoriaMetrics, in the language of each data source with `--config`.
- Test of the channels of a receiver: `bealerted test-receiver`, or **Send a test** on the
  page Notifiers of ba-ui, sends a test alert, then its end, and shows the result of each
  channel.

Fixed:

- Alerts on VictoriaMetrics that ended between two samples, as explained above.
- `bealerted replay` sends one query for each evaluation to VictoriaMetrics, because its range
  queries do not give the same results as those of `run`.

## 0.3.0 - 2026-12-24

Passwords and HTTPS, and the features of vmalert that were missing to replace it.

Security:

- Passwords, HTTPS and client certificates for the API and ba-ui: `--web-config-file` takes
  the same file as the `--web.config.file` of Prometheus and Alertmanager. Changes of the
  passwords and certificates apply without a restart, and an invalid file changes nothing.
- The instances of a cluster can use HTTPS with a private authority, and show a certificate:
  `--cluster-ca-file`, `--cluster-cert-file` and `--cluster-key-file`.
- bealerted warns when it starts if anyone on the network can use its API.

Rules and alerts:

- Service discovery of the data sources and of the Alertmanagers, with the settings of
  Prometheus: `dns_sd_configs`, `consul_sd_configs`, `file_sd_configs`, `http_sd_configs`,
  `static_configs` and `relabel_configs`. An Alertmanager that appears receives the current
  alerts at once. If a data source has several servers, another one is used when the first
  one is down.
- Relabeling of the alerts before they are sent: `alert_relabel_configs`, for all of them or
  for an Alertmanager. It accepts the rules of Prometheus and those of vmalert (`if`,
  `replace_all`, `drop_if_equal`...). If relabeling makes several alerts identical, their end
  is only sent when all of them ended.
- Template files for the rules: `--templates`, for `run` and `check`, accepts the files of
  `-rule.templates` in vmalert. A reload reads them again.
- `bealerted replay` evaluates rules in the past, like `-replay.timeFrom` in vmalert: it
  writes the series of the recording rules and the states of the alerts that `run` would
  have written.
- The patterns of files accept `**` for any number of directories, and `{a,b}`, as in vmalert.

To upgrade from 0.2.0, there is nothing to change in the configuration, and the state is
kept. The instances of a cluster can be upgraded one after the other. Only check your
patterns with `**`: `rules/**/*.yml` matched exactly one level of directories, and now also
matches the files of `rules` and of deeper directories.

The [documentation](https://bealerted.github.io/docs/) describes these features, and
[Migration](https://bealerted.github.io/docs/migration.html) how to replace vmalert.

## 0.2.0 - 2026-12-24

Nineteen new channels, 29 in total:

- All the channels of Alertmanager 0.35 are available. The new ones are Amazon SNS,
  incident.io, Jira, Mattermost, Opsgenie, PagerDuty, Pushover, Splunk On-Call (VictorOps),
  Webex and WeChat.
- Nine channels that Alertmanager does not have: Apprise, DingTalk, Lark / Feishu, LINE,
  Matrix, Nextcloud Talk, Signal, SMS (Free Mobile, OVHcloud and Twilio) and Zulip.

The [documentation](https://bealerted.github.io/docs/channels.html) describes each of them.
Matrix, Nextcloud Talk and Apprise were tried with real servers, the other new ones only with
fake servers: [tell us](https://github.com/bealerted/bealerted/issues) if one does not work.

There is nothing to change in the configuration of 0.1.0, and its state is kept. A file with
the global settings of these channels, which 0.1.0 ignored, is now checked.

SMS with OVHcloud are signed with SHA-1, which its API requires. The
[security policy](SECURITY.md#accepted-exceptions) explains this exception.

## 0.1.0 - 2026-12-24

First version. It can replace vmalert, Prometheus Alertmanager, or both:

- evaluation of alerting and recording rules written for Prometheus or vmalert, on
  VictoriaMetrics, VictoriaLogs and Prometheus;
- alerts sent to an existing Alertmanager, or routed, grouped and notified directly with
  the configuration file of an Alertmanager;
- ten channels: Discord, email, Google Chat, Gotify, Microsoft Teams, ntfy, Rocket.Chat,
  Slack, Telegram and webhooks;
- silences and inhibition, with the API of Alertmanager, which `amtool` can use;
- ba-ui, a web interface to see the alerts, the rules, the health of the data sources and
  the notifiers, and to manage the silences;
- several instances that share the silences and notify only once;
- state kept across restarts, reload without interruption, metrics;
- binaries, Debian and RPM packages, and a Docker image.

Known limits:

- the API and the web interface have no authentication and no TLS: bealerted only listens on
  `localhost` by default, put a reverse proxy in front of it to open it to other machines;
- the channels that are not in the list above, such as PagerDuty or Opsgenie, give an error;
- from vmalert, template files, relabeling of the alerts, replay and discovery of the
  Alertmanagers are not supported.

bealerted is young: do not rely on it alone for monitoring. The
[migration guide](https://bealerted.github.io/docs/migration.html) explains how to try it next
to your current tools.
