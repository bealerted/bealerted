package test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/service"
)

// mergeRouting reads the configuration of bealerted and the file of an Alertmanager, if any.
func mergeRouting(t *testing.T, own, file string) (*alertmanager.Config, error) {
	t.Helper()
	dir := t.TempDir()
	c, err := config.Parse(filepath.Join(dir, "bealerted.yml"), []byte(own))
	if err != nil {
		t.Fatal(err)
	}
	path := ""
	if file != "" {
		path = writeRules(t, dir, "am.yml", file)
	}
	return alertmanager.Merge(c.Sections, path)
}

// The configuration of bealerted accepts the same content as the file of an Alertmanager.
func TestMainConfigSameAsAlertmanager(t *testing.T) {
	for _, content := range []string{
		routingFile,
		inReceiver("slack_api_url: 'https://a/secret', http_config: {proxy_url: 'http://p'}", "slack_configs: [{channel: '#a'}]"),
		`
route: {receiver: a, routes: [{matchers: [x="y"], mute_time_intervals: [night], active_time_intervals: [day]}]}
receivers: [{name: a, webhook_configs: [{url: 'https://a'}], ntfy_configs: [{topic: t}]}]
inhibit_rules: [{source_matchers: [a="b"], target_matchers: [c="d"], equal: [e]}]
time_intervals: [{name: night, time_intervals: [{times: [{start_time: '20:00', end_time: '24:00'}]}]}]
mute_time_intervals: [{name: day, time_intervals: [{weekdays: ['monday:friday']}]}]
`,
	} {
		own, err := mergeRouting(t, content, "")
		if err != nil {
			t.Fatal(err)
		}
		file := parseAlertmanager(t, content)
		own.Template, file.Template = nil, nil
		if !reflect.DeepEqual(own, file) {
			t.Errorf("own  = %+v\nfile = %+v", own, file)
		}
	}
}

func TestMainConfigPriority(t *testing.T) {
	const file = `
global: {resolve_timeout: 7m, slack_api_url: 'https://file/secret', smtp_smarthost: 'file:25', smtp_from: file, smtp_auth_username: u, smtp_auth_password: file-secret}
route: {receiver: a, routes: [{receiver: b}]}
receivers:
  - {name: a, slack_configs: [{channel: file}]}
  - {name: b, slack_configs: [{channel: file}], email_configs: [{to: file}]}
inhibit_rules: [{name: file, source_matchers: [a=b], target_matchers: [c=d]}]
time_intervals: [{name: night, time_intervals: [{months: ['1']}]}, {name: day, time_intervals: [{months: ['1']}]}]
`
	c, err := mergeRouting(t, `
global: {slack_api_url: 'https://own/secret', smtp_smarthost: 'own:25', smtp_from: own}
route: {receiver: a, routes: [{receiver: b}, {receiver: c, mute_time_intervals: [night, day]}]}
receivers:
  - {name: a, slack_configs: [{channel: own}]}
  - {name: c, email_configs: [{to: own}]}
inhibit_rules: []
time_intervals: [{name: night, time_intervals: [{months: ['2']}]}]
`, file)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range c.Receivers {
		names = append(names, r.Name)
	}
	if strings.Join(names, " ") != "a c b" || len(c.Route.Routes) != 2 {
		t.Errorf("receivers %v, routes %+v", names, c.Route)
	}
	if a, b := c.Receiver("a").Slack[0], c.Receiver("b").Slack[0]; a.Channel != "own" || a.APIURL.Host != "own" || b.Channel != "file" || b.APIURL.Host != "file" {
		t.Errorf("a = %+v, b = %+v", a, b)
	}
	// A secret of a file is never sent to a server of the other.
	if own, other := c.Receiver("c").Email[0], c.Receiver("b").Email[0]; own.Smarthost != "own:25" || own.AuthPassword != "" || other.Smarthost != "file:25" || other.AuthPassword != "file-secret" {
		t.Errorf("own = %+v, file = %+v", own, other)
	}
	if len(c.InhibitRules) != 0 || c.ResolveTimeout != 7*time.Minute {
		t.Errorf("inhibition rules %v, resolve timeout %s", c.InhibitRules, c.ResolveTimeout)
	}
	if night, day := c.TimeIntervals["night"], c.TimeIntervals["day"]; night[0].Months[0].Begin != 2 || day[0].Months[0].Begin != 1 {
		t.Errorf("time intervals = %+v", c.TimeIntervals)
	}
	if got := strings.Join(c.Replaced, ", "); got != `receiver "a", time interval "night", inhibit_rules, route` {
		t.Errorf("replaced: %s", got)
	}

	for _, tt := range []struct{ name, own, want string }{
		{"nothing", "features: {}", "a b, 1 routes, 1 rules, 7m0s, "},
		{"a receiver", "receivers: [{name: a}]", `a b, 1 routes, 1 rules, 7m0s, receiver "a"`},
		{"a new receiver", "receivers: [{name: z}]", "z a b, 1 routes, 1 rules, 7m0s, "},
		{"a route", "route: {receiver: b}", "a b, 0 routes, 1 rules, 7m0s, route"},
		{"a null route", "route:\nglobal: {resolve_timeout: 1m}", "a b, 1 routes, 1 rules, 1m0s, "},
		{"rules", "inhibit_rules: [{source_matchers: [a=b], target_matchers: [c=d]}, {source_matchers: [a=b], target_matchers: [c=e]}]", "a b, 1 routes, 2 rules, 7m0s, inhibit_rules"},
	} {
		c, err := mergeRouting(t, tt.own, file)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		names = nil
		for _, r := range c.Receivers {
			names = append(names, r.Name)
		}
		got := strings.Join(names, " ") + ", " + string(rune('0'+len(c.Route.Routes))) + " routes, " + string(rune('0'+len(c.InhibitRules))) + " rules, " + c.ResolveTimeout.String() + ", " + strings.Join(c.Replaced, ", ")
		if got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestMainConfigMergeErrors(t *testing.T) {
	const file = "route: {receiver: a}\nreceivers: [{name: a}]\n"
	for _, tt := range []struct{ name, own, file, want string }{
		{"no route", "receivers: [{name: a}]", "", "bealerted.yml:1:1: route is required"},
		{"no route in both", "receivers: [{name: a}]", "receivers: [{name: b}]", "am.yml:1:1: route is required"},
		{"unknown receiver", "route: {receiver: z}", file, `bealerted.yml:1:19: route: unknown receiver "z"`},
		{"unknown interval", "route: {receiver: a, routes: [{mute_time_intervals: [z]}]}", file, `unknown time interval "z"`},
		{"twice", "receivers: [{name: a}, {name: a}]", file, `bealerted.yml:1:24: receiver "a": the name is used twice`},
		{"twice in the file", "receivers: [{name: a}]", "route: {receiver: a}\nreceivers: [{name: a}, {name: a}]\n", `am.yml:2:24: receiver "a": the name is used twice`},
		{"interval twice", "time_intervals: [{name: a}]\nmute_time_intervals: [{name: a}]", file, "the name is used twice"},
		{"both files", "receivers: [{name: c, slack_configs: [{}]}]", "route: {receiver: a}\nreceivers: [{name: a, ntfy_configs: [{}]}]\n", "bealerted.yml:1:39: receiver \"c\""},
		{"both files", "receivers: [{name: c, slack_configs: [{}]}]", "route: {receiver: a}\nreceivers: [{name: a, ntfy_configs: [{}]}]\n", "am.yml:2:38: receiver \"a\""},
		{"no secret of the other", "receivers: [{name: c, slack_configs: [{channel: a}]}]", "global: {slack_api_url: 'https://a'}\n" + file, "bealerted.yml:1:39: receiver \"c\""},
		{"invalid file", "route: {receiver: a}", "a: [", "am.yml:1"},
		{"unknown field", "route: {receiver: a}\nreceivers: [{name: a}]", "a: 1", `am.yml:1:1: unknown field "a"`},
	} {
		if _, err := mergeRouting(t, tt.own, tt.file); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want %q", tt.name, err, tt.want)
		}
	}
	// What the configuration replaces in the file may even be invalid.
	if _, err := mergeRouting(t, "receivers: [{name: a}]\nroute: {receiver: a}", "route: {receiver: z}\nreceivers: [{name: a, ntfy_configs: [{}]}]\n"); err != nil {
		t.Error(err)
	}
}

func TestMainConfigTemplates(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"own", "file"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeRules(t, dir, "own/a.tmpl", `{{ define "both" }}own{{ end }}{{ define "own" }}own{{ end }}`)
	writeRules(t, dir, "file/a.tmpl", `{{ define "both" }}file{{ end }}{{ define "file" }}file {{ template "own" }}{{ end }}`)
	// The paths start from the directory of each file.
	am := writeRules(t, dir, "file/am.yml", "templates: ['*.tmpl']\nroute: {receiver: a}\nreceivers: [{name: a, webhook_configs: [{url: 'https://a'}]}]\n")
	c, err := config.Parse(filepath.Join(dir, "own", "b.yml"), []byte("templates: [a.tmpl]\nreceivers: [{name: b, ntfy_configs: [{topic: t, message: '{{ template \"file\" }}'}]}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	merged, err := alertmanager.Merge(c.Sections, am)
	if err != nil {
		t.Fatal(err)
	}
	text, err := merged.Template.ExecuteTextString(`{{ template "both" }}, {{ template "file" }}`, nil)
	if err != nil || text != "own, file own" {
		t.Errorf("text = %q, %v", text, err)
	}
	if _, err := alertmanager.Load(am); err == nil || !strings.Contains(err.Error(), `"own", which is not defined`) {
		t.Errorf("error = %v", err)
	}
}

func TestMainConfigSettings(t *testing.T) {
	c, err := config.Parse("/etc/b/b.yml", []byte(inSource()+`
rule_files: [rules/*.yml, /abs/r.yml]
rule_templates: [t.tmpl]
web: {listen: ':1', config_file: web.yml, socket: b.sock, socket_mode: 0600}
storage: {path: state, history_retention: 7d, notifier_retention: 0, audit_retention: 30d}
cluster: {peers: ['http://b:8880/', 'https://c'], token_file: token, peer_timeout: 3s, tls: {ca_file: ca.pem, cert_file: /c.pem, key_file: k.pem}}
log_notifications: true
`))
	if err != nil {
		t.Fatal(err)
	}
	s := c.Settings
	if got := strings.Join(append(c.RuleFiles, c.RuleTemplates...), " "); got != "/etc/b/rules/*.yml /abs/r.yml /etc/b/t.tmpl" {
		t.Errorf("files = %s", got)
	}
	if *s.Listen != ":1" || s.Socket != "/etc/b/b.sock" || s.SocketMode != 0o600 || s.WebFile != "/etc/b/web.yml" || s.WebInline || *s.StoragePath != "state" || *s.HistoryRetention != 7*24*time.Hour || *s.NotifierRetention != 0 || *s.AuditRetention != 30*24*time.Hour || !s.LogNotifications {
		t.Errorf("settings = %+v", s)
	}
	if k := s.Cluster; len(k.Peers) != 2 || k.Peers[0].String() != "http://b:8880" || k.TokenFile != "/etc/b/token" || k.PeerTimeout != 3*time.Second || k.TLS.CAFile != "/etc/b/ca.pem" || k.TLS.CertFile != "/c.pem" || k.TLS.KeyFile != "/etc/b/k.pem" {
		t.Errorf("cluster = %+v", k)
	}
	if names := c.Changed(&config.Config{}); strings.Join(names, " ") != "cluster log_notifications storage.audit_retention storage.history_retention storage.notifier_retention storage.path web.config_file web.listen web.socket web.socket_mode" {
		t.Errorf("changed = %v", names)
	}
	if names := (*config.Config)(nil).Changed(nil); len(names) != 0 {
		t.Errorf("changed = %v", names)
	}

	for content, want := range map[string]string{
		"web: {listen: 1, lisen: a}":                                                     `unknown field "lisen" in web`,
		"web: {config_file: a, basic_auth_users: {a: b}}":                                "basic_auth_users cannot be used with config_file",
		"web: {allowed_hosts: ['http://a']}":                                             `invalid host "http://a" in allowed_hosts`,
		"web: {allowed_hosts: ['a:80']}":                                                 "without scheme or port",
		"web: {allowed_hosts: ['*.a']}":                                                  "invalid host",
		"web: {allowed_hosts: ['']}":                                                     "invalid host",
		"web: {allowed_hosts: a}":                                                        "allowed_hosts",
		"web: {socket_mode: 0660}":                                                       "socket_mode needs socket",
		"web: {socket: a, socket_mode: rw}":                                              "invalid socket_mode",
		"web: {socket: a, socket_mode: 1777}":                                            "invalid socket_mode",
		"web: {socket: a, socket_mode: ''}":                                              "invalid socket_mode",
		"web: {listen: '', config_file: a}":                                              "nothing to protect",
		"storage: {history_retention: -1d}":                                              "history_retention must not be negative",
		"storage: {notifier_retention: a}":                                               `invalid "notifier_retention"`,
		"cluster: {token_file: a}":                                                       "peers is required in cluster",
		"cluster: {peers: ['http://me:secret@b']}":                                       "invalid address in peers",
		"cluster: {peers: ['http://b'], peer_timeout: 10ms}":                             "peer_timeout must be at least 1s",
		"cluster: {peers: ['http://b'], tls: {cert_file: a}}":                            "cert_file and key_file must be set together",
		"rule_files: a.yml\ndatasources: [{name: a, type: prometheus, url: 'http://a'}]": "rule_files must be a list",
		"rule_files: ['']\ndatasources: [{name: a, type: prometheus, url: 'http://a'}]":  "must not have an empty path",
		"rule_files: [a.yml]":                                                            "datasources must have at least one data source",
		"log_notifications: maybe":                                                       `invalid value for "log_notifications"`,
		"route: {receiver: a}\nevent_recorder: {}":                                       `unknown field "event_recorder"`,
	} {
		_, err := config.Parse("b.yml", []byte(content))
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: error = %v, want %q", content, err, want)
		}
	}
}

// One file has all: rules, notifications, protection, storage.
func TestMainConfigAlone(t *testing.T) {
	m, chat := newMetrics(t, map[string][]string{"up": {"a"}}), newChatServer(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "rules"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRules(t, dir, "rules/r.yml", ruleGroup("g", "alert: A, expr: up, annotations: {t: '{{ template \"t\" }}'}"))
	writeRules(t, dir, "t.tmpl", `{{ define "t" }}from a file{{ end }}`)
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()
	_ = free.Close()
	hello, other := hashed(t, "hello"), hashed(t, "other")
	content := source(m.URL) + `
rule_files: [rules/*.yml]
rule_templates: ['*.tmpl']
external_url: https://alerts.example.com
storage: {path: '` + filepath.Join(dir, "state") + `'}
web:
  listen: ` + address + `
  basic_auth_users: {alice: "` + hello + `"}
route: {receiver: ops, group_wait: 0s}
receivers: [{name: ops, webhook_configs: [{url: '` + chat.URL + `'}]}]
`
	conf := writeRules(t, dir, "bealerted.yml", content)
	var stdout, stderr bytes.Buffer
	if code := runProgram(context.Background(), []string{"check", "--config", conf}, "", &stdout, &stderr); code != 0 {
		t.Fatalf("check: code %d: %s", code, &stderr)
	}
	for _, want := range []string{"HTTPS: false, users: 1", "routes: 1, receivers: 1", "data sources: 1", "t.tmpl: valid", "r.yml: valid, groups: 1, rules: 1"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("check does not tell %q: %s", want, &stdout)
		}
	}
	var logs safeBuffer
	stop := runInBackground(func(ctx context.Context) { runCLI(ctx, &logs, "run", "--config", conf) })
	defer stop()
	waitFor(t, "notification", func() bool { return len(chat.all()) > 0 })
	if body := chat.all()[0].body; body["externalURL"] != "https://alerts.example.com" || !strings.Contains(fmt.Sprint(body), "from a file") {
		t.Errorf("notification = %v", body)
	}
	get := func(user, password string) int {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, "http://"+address+"/api/v2/alerts", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		if user != "" {
			request.SetBasicAuth(user, password)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode
	}
	if a, b := get("", ""), get("alice", "hello"); a != 401 || b != 200 {
		t.Errorf("status %d without a password, %d with it", a, b)
	}
	if _, err := os.Stat(filepath.Join(dir, "state", "silences.json")); err != nil && !os.IsNotExist(err) {
		t.Error(err)
	}
	// The passwords follow the file, without a reload.
	writeRules(t, dir, "bealerted.yml", strings.Replace(content, hello, other, 1))
	waitFor(t, "new password", func() bool { return get("alice", "other") == 200 })
	if get("alice", "hello") != 401 {
		t.Error("the old password is still accepted")
	}
	// Other changes of the file are not about the protection.
	before := strings.Count(logs.String(), "web configuration changed")
	writeRules(t, dir, "bealerted.yml", strings.Replace(content, hello, other, 1)+"# comment\n")
	time.Sleep(1100 * time.Millisecond)
	get("alice", "other")
	if after := strings.Count(logs.String(), "web configuration changed"); before != 1 || after != 1 {
		t.Errorf("%d then %d changes are logged", before, after)
	}
	stop()
	if _, err := os.Stat(filepath.Join(dir, "state", "alerts.json")); err != nil {
		t.Error(err)
	}
}

func TestMainConfigReload(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}, signals: make(chan os.Signal)}
	const routes = "route: {receiver: a}\nreceivers: [{name: a}, {name: b}]\n"
	base := source(m.URL) + "rule_files: ['*.rules']\n"
	r.write("b.yml", base+routes)
	r.write("am.yml", "receivers: [{name: a}, {name: c}]\n")
	r.write("a.rules", ruleGroup("g", "alert: A, expr: up"))
	options := service.Options{Config: filepath.Join(r.dir, "b.yml"), Alertmanager: filepath.Join(r.dir, "am.yml"), LogNotifications: true, CommandLine: []string{"log_notifications"}}
	s, err := service.New(options, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	waitFor(t, "alert", func() bool { return r.received("") == "A>a" })
	if !strings.Contains(r.logs.String(), `replaced="[receiver \"a\"]"`) {
		t.Errorf("the logs do not tell what is replaced: %s", r.logs)
	}
	reload := func(content string, status int, want string) {
		t.Helper()
		r.write("b.yml", content)
		if got, body := r.request("POST", "/-/reload"); got != status || !strings.Contains(body, want) {
			t.Errorf("status %d: %s, want %d, %q", got, body, status, want)
		}
	}
	receivers := func() string {
		_, body := r.request("GET", "/api/v2/receivers")
		return body
	}
	reload(base+strings.Replace(routes, "receiver: a", "receiver: c", 1)+"log_notifications: true\n", 200, "")
	waitFor(t, "new route", func() bool { return r.received("") == "A>c" })
	reload(base+strings.Replace(routes, "name: b", "name: z", 1), 200, "")
	if got := receivers(); !strings.Contains(got, `"z"`) || !strings.Contains(got, `"c"`) || strings.Contains(got, `"b"`) {
		t.Errorf("receivers = %s", got)
	}
	r.write("b.rules", ruleGroup("other", "alert: B, expr: up"))
	reload(base+routes, 200, "")
	waitFor(t, "new rule", func() bool { return strings.Contains(r.received(""), "B>a") })

	// What needs a restart changes nothing.
	reload(base+routes+"storage: {path: x}\nweb: {listen: ':1'}\n", 500, "a restart is needed to change storage.path, web.listen")
	reload(base+routes+"web: {basic_auth_users: {a: b}}\n", 500, "a restart is needed to change web")
	reload(source(m.URL)+routes, 500, "no rule file is given")
	reload(routes, 500, "a restart is needed to change whether there are rules")
	reload(base+"route: {receiver: none}\n", 500, "unknown receiver")
	reload(base+routes, 200, "")
}

func TestMainConfigCommandLine(t *testing.T) {
	dir := t.TempDir()
	m := newMetrics(t, nil)
	file := func(name, content string) string { return writeRules(t, dir, name, content) }
	rule, other := file("r.yml", ruleGroup("g", "alert: A, expr: up")), file("other.yml", ruleGroup("other", "alert: B, expr: up"))
	am := file("am.yml", "route: {receiver: a}\nreceivers: [{name: a}]\n")
	partial := file("partial.yml", "receivers: [{name: a}]\n")
	both := file("both.yml", source(m.URL)+"rule_files: [r.yml]\nroute: {receiver: a}\nreceivers: [{name: a}]\nweb: {listen: 'wrong:address:1'}\nstorage: {path: ''}\n")
	broken := file("broken.yml", "resend_delay: x\nroute: {receiver: a}\nreceivers: []\n")
	peers := file("peers.yml", "route: {receiver: a}\nreceivers: [{name: a}]\ncluster: {peers: ['http://localhost:1']}\nlog_notifications: true\n")
	rulesOnly := file("rules.yml", source(m.URL)+"rule_files: [r.yml]\nlog_notifications: true\n")
	for _, tt := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"run", "--config", both}, 1, "too many colons"},
		{[]string{"run", "--config", broken}, 1, `unknown receiver "a"`},
		{[]string{"run", "--config", broken}, 1, `invalid "resend_delay"`},
		{[]string{"run", "--config", peers}, 2, "cannot be used with --log-notifications"},
		{[]string{"run", "--config", rulesOnly}, 2, "needs route and receivers"},
		{[]string{"run", "--alertmanager-config", partial}, 1, "route is required"},
		{[]string{"check", "--config", both, "--alertmanager-config", am}, 0, ""},
		{[]string{"check", "--config", broken}, 1, `unknown receiver "a"`},
		{[]string{"check", "--config", file("web.yml", "web: {basic_auth_users: {a: b}}\n")}, 1, "must be a bcrypt hash"},
		{[]string{"check", "--config", file("missing.yml", source(m.URL)+"rule_files: [none.yml]\n")}, 1, "none.yml: no such file"},
		{[]string{"test-receiver", "--config", both, "a"}, 1, "has no channel"},
		{[]string{"test-receiver", "--config", file("none.conf", inSource()), "a"}, 1, "has no receivers"},
		{[]string{"test-receiver", "--config", filepath.Join(dir, "nothing"), "a"}, 1, "no such file"},
	} {
		var stderr bytes.Buffer
		if code := runProgram(context.Background(), tt.args, "", io.Discard, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%v: code %d: %s, want %d, %q", tt.args, code, &stderr, tt.code, tt.want)
		}
	}
	var stdout bytes.Buffer
	runProgram(context.Background(), []string{"check", "--config", both, "--alertmanager-config", am}, "", &stdout, io.Discard)
	for _, want := range []string{both + " with " + am + ": valid, routes: 1", am + `: receiver "a" is not used, ` + both + " replaces it", am + ": route is not used", rule + ": valid"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("no %q in %s", want, &stdout)
		}
	}

	// The options of the command line win.
	var logs safeBuffer
	stop := runInBackground(func(ctx context.Context) {
		runCLI(ctx, &logs, "run", "--config", both, "--listen", "127.0.0.1:0", "--storage-path", filepath.Join(dir, "state"), other)
	})
	waitFor(t, "start", func() bool { return strings.Contains(logs.String(), "msg=started") })
	stop()
	if _, err := os.Stat(filepath.Join(dir, "state")); err != nil {
		t.Error(err)
	}
	waitFor(t, "end", func() bool { return strings.Contains(logs.String(), "stopped") })
}
