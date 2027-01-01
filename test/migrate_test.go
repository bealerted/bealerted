package test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/bealerted/bealerted/internal/config"
)

// migration is a directory where the commands start.
type migration struct {
	t         *testing.T
	directory string
}

func newMigration(t *testing.T, files map[string]string) *migration {
	t.Helper()
	m := &migration{t, t.TempDir()}
	for name, content := range files {
		path := filepath.Join(m.directory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(m.directory)
	return m
}

// run migrates to the file out.yml of a new directory, and returns its content.
func (m *migration) run(want int, args ...string) (content, stdout, stderr string) {
	m.t.Helper()
	return m.to(filepath.Join(m.t.TempDir(), "out.yml"), want, args...)
}

func (m *migration) to(output string, want int, args ...string) (content, stdout, stderr string) {
	m.t.Helper()
	code, stdout, stderr := baTool(append([]string{"migrate", "--output", output}, args...)...)
	if code != want {
		m.t.Fatalf("%q: code %d, want %d: %s%s", args, code, want, stdout, stderr)
	}
	data, err := os.ReadFile(output)
	if err != nil && want == 0 {
		m.t.Fatal(err)
	}
	return string(data), stdout, stderr
}

const (
	migratedRules = "groups: [{name: a, rules: [{alert: Up, expr: up == 0}, {record: x, expr: up}]}]\n"
	migratedLogs  = "groups: [{name: l, type: vlogs, rules: [{alert: L, expr: 'error | stats count() c | filter c:>0'}]}]\n"
)

func TestMigrateVmalert(t *testing.T) {
	m := newMigration(t, map[string]string{"rules/a.yml": migratedRules, "rules/logs.yml": migratedLogs, "t.tpl": `{{ define "x" }}{{ end }}`, "password": "in-a-file\n"})
	// In the same directory, the paths of the rules and of the templates remain relative.
	content, stdout, _ := m.to("out.yml", 0, "/usr/bin/vmalert-prod", "-rule=rules/*.yml", "--rule.templates", "t.tpl", "-evaluationInterval=90s", "-rule.resendDelay=2m",
		"-external.label=dc=a,b=c", "-external.label", "d=e", "-external.url=https://alerts.example.com/x",
		"-datasource.url=http://bob:hunter1@vm:8428/select?k=v", "-datasource.roundDigits=3", "-datasource.appendTypePrefix", "-datasource.headers=X-A: 1^^X-B: 2",
		"-datasource.queryTimeout=1m30s", "-datasource.tlsCAFile=ca", "-remoteWrite.url=https://vm:8428/", "-remoteWrite.bearerTokenFile=token", "-remoteWrite.tlsInsecureSkipVerify",
		"-remoteRead.url=http://bob:hunter1@vm:8428/select?k=v", "-remoteRead.lookback=1h",
		"-notifier.url=http://am:9093/pre,http://srv+_am.example.com/pre/", "-notifier.basicAuth.username=x", "-notifier.basicAuth.password=hunter2,hunter3", "-notifier.sendTimeout=5s",
		"-httpListenAddr=:8880", "-httpAuth.username=ann", "-httpAuth.password=file://./password", "-loggerLevel=WARN", "-memory.allowedPercent", "60",
		"-rule.evalDelay=1m", "-datasource.oauth2.clientSecret=hunter4", "-new.option=hunter5", "-disableAlertgroupLabel=false")
	hash, after, _ := strings.Cut(content[strings.Index(content, "ann: ")+5:], "\n")
	want := `evaluation_interval: 1m30s
resend_delay: 2m
external_labels:
  dc: a
  b: c
  d: e
rule_files:
  - rules/*.yml
rule_templates:
  - t.tpl
remote_write:
  - name: metrics
    url: https://vm:8428/api/v1/write
    bearer_token_file: token
    tls:
      insecure_skip_verify: true
datasources:
  - name: metrics
    type: victoriametrics
    url: http://vm:8428/select/prometheus?k=v&round_digits=3
    timeout: 1m30s
    basic_auth:
      username: bob
      password: hunter1
    headers:
      - 'X-A: 1'
      - 'X-B: 2'
  - name: logs
    type: victorialogs
    url: http://vm:8428/select?k=v
    timeout: 1m30s
    basic_auth:
      username: bob
      password: hunter1
    headers:
      - 'X-A: 1'
      - 'X-B: 2'
alertmanagers:
  - name: alertmanager-1
    url: http://am:9093/pre
    timeout: 5s
    basic_auth:
      username: x
      password: hunter2
  - name: alertmanager-2
    path_prefix: /pre
    dns_sd_configs:
      - names:
          - _am.example.com
    timeout: 5s
    basic_auth:
      username: x
      password: hunter3
web:
  listen: :8880
  basic_auth_users:
    ann: `
	want = strings.Replace(want, "bearer_token_file: token", "bearer_token_file: "+m.directory+"/token", 1)
	if got := strings.Replace(content, "external_url: https://alerts.example.com/x\n", "", 1); !strings.HasPrefix(got, want) || after != "" {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("in-a-file")); err != nil {
		t.Errorf("hash of the password: %v", err)
	}
	for _, text := range []string{
		"out.yml: written, only you can read it", "It may have secrets", "-rule.evalDelay: write eval_delay", "-datasource.oauth2.clientSecret: ",
		"-new.option: ba-tool does not know this option", "Not needed by bealerted: -loggerLevel, -memory.allowedPercent\n", "TLS options of -datasource.url are not used",
		"out.yml: valid, data sources: 2, Alertmanagers: 2", "rules/logs.yml: valid", "--datasource-type prometheus",
	} {
		if !strings.Contains(stdout, text) {
			t.Errorf("%q is not in:\n%s", text, stdout)
		}
	}
	for _, text := range []string{"hunter", "in-a-file", hash, "lookback", "disableAlertgroupLabel", "-remoteRead.url"} {
		if strings.Contains(stdout, text) {
			t.Errorf("%q is in:\n%s", text, stdout)
		}
	}
	if info, err := os.Stat("out.yml"); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v, %v", info.Mode(), err)
	}
}

func TestMigrateExternalLabels(t *testing.T) {
	m := newMigration(t, map[string]string{"alert.yml": "groups: [{name: a, rules: [{alert: Up, expr: up == 0}]}]\n"})
	base := []string{"vmalert", "-rule=alert.yml", "-datasource.url=http://vm:8428"}
	content, _, _ := m.run(0, append(base, "-external.label=region=", "-external.label=team=a=b")...)
	cfg, err := config.Parse("out.yml", []byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := cfg.External.Labels["region"]; !ok || value != "" || cfg.External.Labels["team"] != "a=b" {
		t.Errorf("labels: %v", cfg.External.Labels)
	}
	for _, value := range []string{"", "a=b,"} {
		content, _, _ := m.run(0, append(base, "-external.label="+value)...)
		cfg, err := config.Parse("out.yml", []byte(content))
		if err != nil {
			t.Fatal(err)
		}
		labels := cfg.External.Labels
		if value == "" && len(labels) != 0 || value != "" && (len(labels) != 1 || labels["a"] != "b") {
			t.Errorf("external.label=%q: %v", value, labels)
		}
	}
	for _, value := range []string{"missing", "=missing"} {
		content, _, stderr := m.run(1, append(base, "-external.label="+value)...)
		if content != "" || !strings.Contains(stderr, "-external.label") {
			t.Errorf("invalid label: %s%s", content, stderr)
		}
	}
}

// The servers, and what the report tells of them.
func TestMigrateServers(t *testing.T) {
	m := newMigration(t, map[string]string{
		"a.yml": migratedRules, "logs.yml": migratedLogs, "none.yml": strings.Replace(migratedLogs, "type: vlogs, ", "", 1),
		"typed.yml": "groups: [{name: a, type: prometheus, rules: [{alert: Up, expr: up == 0}]}]\n",
		"alert.yml": "groups: [{name: a, rules: [{alert: Up, expr: up == 0}]}]\n",
	})
	for name, test := range map[string]struct {
		args         []string
		want, report []string
		not          string
	}{
		"prometheus":   {[]string{"--datasource-type", "prometheus", "vmalert", "-rule=alert.yml", "-datasource.url=http://p:9090"}, []string{"type: prometheus"}, []string{"There is no Alertmanager"}, "--datasource-type"},
		"logs":         {[]string{"vmalert", "-rule=none.yml", "-rule.defaultRuleType=vlogs", "-datasource.url=http://l:9428"}, []string{"name: logs"}, nil, "victoriametrics"},
		"logs, state":  {[]string{"vmalert", "-rule=logs.yml", "-datasource.url=http://l:9428", "-remoteWrite.url=http://vm:8428", "-remoteRead.url=http://vm:8428"}, []string{"name: logs", "name: state\n    type: victoriametrics\n    url: http://vm:8428"}, nil, "remoteRead"},
		"other state":  {[]string{"vmalert", "-rule=a.yml", "-datasource.url=http://vm:8428", "-remoteWrite.url=http://vm:8428/w", "-remoteWrite.disablePathAppend", "-remoteRead.url=http://b:8428"}, []string{"url: http://vm:8428/w\n"}, []string{"-remoteRead.url: "}, "state\n"},
		"whole path":   {[]string{"vmalert", "-rule=alert.yml", "-datasource.url=http://vm:8428/x/api/v1/query", "-remoteRead.disablePathAppend=true"}, []string{"url: http://vm:8428/x\n"}, nil, "disablePathAppend"},
		"discovery":    {[]string{"vmalert", "-rule=alert.yml", "-datasource.url=https://srv+_vm.example.com:1/x", "-notifier.blackhole"}, []string{"scheme: https\n    path_prefix: /x\n    dns_sd_configs:\n      - names:\n          - _vm.example.com"}, nil, "blackhole"},
		"addresses":    {[]string{"vmalert", "-rule=alert.yml", "-rule=https://x/hidden.yml", "-datasource.url=http://vm:8428", "-httpListenAddr=unix:/run/x.sock,:1"}, []string{"socket: /run/x.sock\n  listen: \"\"\n"}, []string{"-rule: an address is not possible", "-httpListenAddr: only the first"}, "hidden"},
		"resend":       {[]string{"vmalert", "-rule=alert.yml", "-rule.resendDelay=0s", "-datasource.url=http://vm:8428"}, nil, []string{"-rule.resendDelay: "}, "resend_delay"},
		"switches":     {[]string{"vmalert", "-rule=alert.yml", "-dryRun", "-rule.validateTemplates=false", "-datasource.url=http://vm:8428"}, nil, []string{"-dryRun: use ba-tool check", "-rule.validateTemplates: "}, "does not know"},
		"alertmanager": {[]string{"vmalert", "-rule=alert.yml", "-datasource.url=http://vm:8428", "-notifier.url=http://am:9093"}, []string{"- name: alertmanager\n"}, nil, "TLS"},
	} {
		content, stdout, stderr := m.run(0, test.args...)
		for _, text := range test.want {
			if !strings.Contains(content, text) {
				t.Errorf("%s: %q is not in:\n%s", name, text, content)
			}
		}
		for _, text := range test.report {
			if !strings.Contains(stdout, text) {
				t.Errorf("%s: %q is not in:\n%s", name, text, stdout)
			}
		}
		if strings.Contains(content+stdout+stderr, test.not) {
			t.Errorf("%s: %q is in:\n%s%s", name, test.not, content, stdout)
		}
	}
	// The groups without type would read the metrics: the person must know it, and the check too.
	_, stdout, stderr := m.run(1, "vmalert", "-rule=none.yml", "-rule=typed.yml", "-rule.defaultRuleType=vlogs", "-datasource.url=http://p:8427")
	if !strings.Contains(stdout, "-rule.defaultRuleType: write type: vlogs") || !strings.Contains(stderr, "none.yml") || !strings.Contains(stderr, "is written, but it has these problems") {
		t.Errorf("mixed types: %s%s", stdout, stderr)
	}
}

func TestMigrateQuerySuffix(t *testing.T) {
	m := newMigration(t, map[string]string{"alert.yml": "groups: [{name: a, rules: [{alert: Up, expr: up == 0}]}]\n", "logs.yml": migratedLogs})
	for file, path := range map[string]string{"alert.yml": "api/v1/query", "logs.yml": "select/logsql/stats_query/"} {
		content, stdout, _ := m.run(0, "vmalert", "-rule="+file, "-datasource.url=http://vm:8428/x/"+path+"?tenant=a%2Fb&zone=west", "-remoteRead.disablePathAppend")
		if !strings.Contains(content, "url: http://vm:8428/x?tenant=a%2Fb&zone=west\n") || strings.Contains(stdout, "disablePathAppend") {
			t.Errorf("%s: %s%s", file, content, stdout)
		}
	}
}

func TestMigrateNotifierConfig(t *testing.T) {
	m := newMigration(t, map[string]string{"a.yml": "groups: [{name: a, rules: [{alert: Up, expr: up == 0}]}]\n", "n/notifier.yml": `
path_prefix: /am
timeout: 5s
basic_auth: &auth {username: u, password_file: pw}
tls_config: {ca_file: /ca, min_version: TLS13}
relabel_configs: [{action: labeldrop, regex: x}]
alert_relabel_configs: [{target_label: one, replacement: a}]
static_configs:
  - targets: [a:9093]
  - targets: [b:9093]
    basic_auth: {username: own, password: hunter1}
    authorization: {credentials: hunter3}
    alert_relabel_configs: [{target_label: two, replacement: b}]
dns_sd_configs: [{names: [_am.example.com]}]
consul_sd_configs: [{server: "consul:8500", services: [am], basic_auth: *auth, tls_config: {key: hunter2}}]
`})
	// The configuration is complete, but the check of the result does not find its certificate here.
	content, stdout, _ := m.run(1, "vmalert", "-rule=a.yml", "-datasource.url=http://vm:8428", "-notifier.config=n/notifier.yml")
	want := strings.ReplaceAll(`alertmanagers:
  - name: alertmanager-1
    path_prefix: /am
    timeout: 5s
    static_configs:
      - targets: ['a:9093']
    consul_sd_configs:
      - server: "consul:8500"
        services: [am]
        basic_auth:
          password_file: PASSWORD
          username: u
    dns_sd_configs:
      - names: [_am.example.com]
    relabel_configs: [{action: labeldrop, regex: x}]
    alert_relabel_configs:
      - {target_label: one, replacement: a}
    basic_auth:
      password_file: PASSWORD
      username: u
    tls:
      ca_file: /ca
  - name: alertmanager-2
    path_prefix: /am
    timeout: 5s
    static_configs:
      - targets: ['b:9093']
    relabel_configs: [{action: labeldrop, regex: x}]
    alert_relabel_configs:
      - {target_label: one, replacement: a}
      - {target_label: two, replacement: b}
    basic_auth:
      password: hunter1
      username: own
    tls:
      ca_file: /ca
`, "PASSWORD", filepath.Join(m.directory, "n", "pw"))
	if !strings.Contains(content, want) {
		t.Errorf("got:\n%s\nwant:\n%s", content, want)
	}
	for _, text := range []string{"min_version of tls_config in notifier.yml", "key of tls_config in notifier.yml", "authorization in notifier.yml: a server has one"} {
		if !strings.Contains(stdout, text) {
			t.Errorf("%q is not in:\n%s", text, stdout)
		}
	}
	if strings.Contains(stdout, "hunter") {
		t.Errorf("a secret is in:\n%s", stdout)
	}
}

const migratedRoutes = `# Kept, as all the comments.
global: {smtp_smarthost: "mail:25", smtp_from: a@example.com, smtp_auth_username: a, smtp_auth_password_file: secrets/smtp}
tracing: {endpoint: x}
templates: [t/*.tmpl, /etc/none/*.tmpl]
route: {receiver: ops, group_by: [alertname]}
receivers:
  - name: ops # The team.
    email_configs: [{to: b@example.com, headers: {my_file: text}}]
    webhook_configs:
      - url: https://hooks.example.com/hunter1
        http_config: {authorization: {credentials_file: token}, http_headers: {X: {files: [h]}}}
    pagerduty_configs: [{routing_key_file: /abs, details: {log_file: text}}]
`

func TestMigrateAlertmanager(t *testing.T) {
	files := map[string]string{"am/alertmanager.yml": migratedRoutes, "am/secrets/smtp": "x", "am/token": "x", "am/h": "x", "am/t/a.tmpl": `{{ define "x" }}{{ end }}`, "web.yml": "{}", "a.yml": "groups: [{name: a, rules: [{alert: Up, expr: up == 0}]}]\n"}
	m := newMigration(t, files)
	content, stdout, _ := m.run(0, "alertmanager", "--config.file", "am/alertmanager.yml", "--web.config.file=web.yml", "--web.listen-address=:9093", "--web.listen-address=:9094",
		"--web.external-url=https://example.com/am", "--cluster.peer=b:9094", "--cluster.listen-address=", "--no-log.silences", "--log.level=debug", "--data.retention=240h", "--new=hunter2")
	am := filepath.Join(m.directory, "am")
	want := fmt.Sprintf("external_url: https://example.com/am\nweb:\n  listen: :9093\n  config_file: %s\n", filepath.Join(m.directory, "web.yml")) +
		strings.NewReplacer("tracing: {endpoint: x}\n", "", "secrets/smtp", am+"/secrets/smtp", "t/*.tmpl, ", am+"/t/*.tmpl, ", "credentials_file: token", "credentials_file: "+am+"/token", "[h]", "["+am+"/h]").Replace(migratedRoutes)
	if content != want {
		t.Errorf("got:\n%s\nwant:\n%s", content, want)
	}
	for _, text := range []string{
		"tracing in alertmanager.yml: ", "--web.listen-address: only the first", "--cluster.peer: ", "--data.retention: ", "--new: ba-tool does not know",
		"Not needed by bealerted: --cluster.listen-address, --log.level, --no-log.silences\n", "external_url has a path",
	} {
		if !strings.Contains(stdout, text) {
			t.Errorf("%q is not in:\n%s", text, stdout)
		}
	}
	if strings.Contains(stdout, "hunter") {
		t.Errorf("a secret is in:\n%s", stdout)
	}

	// Both programs: the routes replace the Alertmanager of the rules. The file of the commands is read as by a shell.
	commands := "# Two services.\nExecStart=/usr/bin/vmalert -rule=a.yml \\\n  -datasource.url='http://vm:8428' -notifier.url=\"http://am:9093\" -external.url=http://x -httpListenAddr=:1\n\nalertmanager --config.file=am/alertmanager.yml\n"
	if err := os.WriteFile("commands", []byte(commands), 0o600); err != nil {
		t.Fatal(err)
	}
	both, stdout, _ := m.run(0, "--command-file", "commands")
	if strings.Contains(both, "am:9093") || !strings.Contains(both, "route: {receiver: ops") || !strings.Contains(both, "url: http://vm:8428") || !strings.Contains(stdout, "-notifier.url and -notifier.config are not used") {
		t.Errorf("both:\n%s%s", both, stdout)
	}
	again, _, _ := m.run(0, "alertmanager", "--config.file=am/alertmanager.yml", "--", "vmalert", "-rule=a.yml", "-datasource.url=http://vm:8428")
	if again != both {
		t.Errorf("in another order:\n%s", again)
	}
	// The command of a process.
	if err := os.WriteFile("cmdline", []byte("alertmanager\x00--config.file=am/alertmanager.yml\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.run(0, "--command-file", "cmdline")
	// Next to the file, nothing changes.
	m.to("am/out.yml", 0, "alertmanager", "--config.file=am/alertmanager.yml")
	if c, err := config.Load("am/out.yml"); err != nil || c.Sections == nil {
		t.Errorf("load: %v", err)
	}
}

func TestMigrateErrors(t *testing.T) {
	m := newMigration(t, map[string]string{
		"a.yml": migratedRules, "exists.yml": "kept", "wrong.yml": "route: [hunter1", "two.yml": "{}\n---\n{}\n", "list.yml": "[]", "twice.yml": "route: {}\nroute: hunter1\n",
		"variable": "vmalert -datasource.url=$HUNTER1", "quote": "vmalert 'hunter1", "other": "docker run hunter1", "bad.yml": "route: {receiver: hunter1}\nreceivers: [{name: b}]\n",
	})
	base := []string{"vmalert", "-rule=a.yml", "-datasource.url=http://vm:8428"}
	for name, test := range map[string]struct {
		args []string
		want string
	}{
		"no address":     {[]string{"vmalert", "-rule=a.yml"}, "-datasource.url is required"},
		"argument":       {append(base, "hunter1"), "the argument 3 is not an option"},
		"no value":       {[]string{"vmalert", "-datasource.url"}, "-datasource.url needs a value"},
		"duration":       {append(base, "-evaluationInterval=hunter1"), "-evaluationInterval is not a duration"},
		"password file":  {append(base, "-httpAuth.username=a", "-httpAuth.password=file://none"), "-httpAuth.password: open "},
		"password":       {append(base, "-httpAuth.username=a", "-httpAuth.password=http://hunter1"), "want the password itself, or a file"},
		"program":        {[]string{"hunter1"}, "a command must start with vmalert or alertmanager"},
		"vmalert-tool":   {[]string{"vmalert-tool", "unittest"}, "a command must start with"},
		"twice":          {append(append(base, "--"), base...), "vmalert is given twice"},
		"missing file":   {[]string{"alertmanager"}, "alertmanager.yml: no such file"},
		"syntax":         {[]string{"alertmanager", "--config.file=wrong.yml"}, "wrong.yml: "},
		"documents":      {[]string{"alertmanager", "--config.file=two.yml"}, "single YAML document"},
		"list":           {[]string{"alertmanager", "--config.file=list.yml"}, "it must be a mapping"},
		"same key":       {[]string{"alertmanager", "--config.file=twice.yml"}, "twice.yml: "},
		"variable":       {[]string{"--command-file=variable"}, "variable of the shell"},
		"quote":          {[]string{"--command-file=quote"}, "quote without end"},
		"other command":  {[]string{"--command-file=other"}, "a command must start with"},
		"no commands":    {[]string{"--command-file=none"}, "none: no such file"},
		"empty commands": {[]string{"--command-file=/dev/null"}, "want the command of vmalert"},
	} {
		content, stdout, stderr := m.run(1, test.args...)
		if !strings.Contains(stderr, test.want) || strings.Contains(stdout+stderr, "hunter1") || content != "" {
			t.Errorf("%s: %q, want %q: %s", name, stderr, test.want, content)
		}
	}
	// An existing file is never changed, even through a link.
	if err := os.Symlink("nowhere", "link.yml"); err != nil {
		t.Fatal(err)
	}
	for _, output := range []string{"exists.yml", "link.yml"} {
		if _, _, stderr := m.to(output, 1, base...); !strings.Contains(stderr, "already exists, and is not changed") {
			t.Errorf("%s: %s", output, stderr)
		}
	}
	if data, _ := os.ReadFile("exists.yml"); string(data) != "kept" {
		t.Errorf("the file has changed: %s", data)
	}
	// What is not valid is written, with its problems.
	content, _, stderr := m.run(1, "alertmanager", "--config.file=bad.yml")
	if !strings.Contains(content, "receivers: [{name: b}]") || !strings.Contains(stderr, "is written, but it has these problems") {
		t.Errorf("invalid routes: %s%s", content, stderr)
	}
	for _, args := range [][]string{{}, {"--output", "x"}, {"vmalert"}, {"--output", "x", "--command-file=quote", "vmalert"}, {"--output", "x", "--datasource-type=graphite", "vmalert"}, {"--wrong"}} {
		if code, _, stderr := baTool(append([]string{"migrate"}, args...)...); code != 2 || stderr == "" {
			t.Errorf("%q: code %d: %s", args, code, stderr)
		}
	}
}

func TestMigrateShellParameters(t *testing.T) {
	const base = "vmalert -rule=a.yml -datasource.url=http://vm:8428 -remoteWrite.url=http://vm:8428 -external.label=region="
	m := newMigration(t, map[string]string{"a.yml": migratedRules, "quoted": base + "'$1'", "escaped": base + "\\$1"})
	for _, file := range []string{"quoted", "escaped"} {
		if content, _, _ := m.run(0, "--command-file", file); !strings.Contains(content, "$1") {
			t.Errorf("literal lost: %s", content)
		}
	}
	for _, value := range []string{"$1", `"$2"`, "$@", "$?", "$$", "$#", "$*", "$!", "$-"} {
		if err := os.WriteFile("args", []byte(base+value), 0600); err != nil {
			t.Fatal(err)
		}
		if content, _, stderr := m.run(1, "--command-file", "args"); content != "" || !strings.Contains(stderr, "variable of the shell") {
			t.Errorf("%q: %s", value, stderr)
		}
	}
}

// bealerted reads these files from the directory where it starts, which is another one for a service.
func TestMigrateSameDirectory(t *testing.T) {
	m := newMigration(t, map[string]string{"rules.yml": "groups: [{name: a, rules: [{alert: Up, expr: up == 0}]}]\n", "pw": "x", "am/pw": "x", "am/notifiers.yml": "static_configs: [{targets: ['127.0.0.1:1']}]\nbasic_auth: {username: u, password_file: pw}\n"})
	content, _, _ := m.to("out.yml", 0, "vmalert", "-rule=rules.yml", "-datasource.url=http://127.0.0.1:1", "-datasource.basicAuth.username=u",
		"-datasource.basicAuth.passwordFile=pw", "-notifier.config=am/notifiers.yml")
	for _, want := range []string{"password_file: " + m.directory + "/pw\n", "password_file: " + m.directory + "/am/pw\n", "- rules.yml\n"} {
		if !strings.Contains(content, want) {
			t.Errorf("no %q in:\n%s", want, content)
		}
	}
}
