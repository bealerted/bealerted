package test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/service"
)

func TestFeaturesConfig(t *testing.T) {
	for content, want := range map[string]string{
		inSource(): "",
		inSource() + "features: {history: true, metrics: }\n":                            "",
		inSource() + "features: {missing_data: false}\n":                                 "missing_data",
		inSource() + "features: {web_interface: false, metrics: false, history: true}\n": "metrics web_interface",
		"features: {home_page: false}\n":                                                 "home_page",
		"features: {}\n":                                                                 "",
		"features: {ui: false}\n":                                                        `error: unknown field "ui" in features`,
		"features: {history: maybe}\n":                                                   `error: invalid value for "history"`,
		"features: [history]\n":                                                          "error: features must be a mapping",
		"features:\n":                                                                    "error: features must be a mapping",
		"features: {history: false}\nevaluation_interval: 1m\n":                          "error: datasources must have at least one data source",
		"features: {history: false}\ndatasources: []\n":                                  "error: datasources must have at least one data source",
	} {
		c, err := config.Parse("c.yml", []byte(content))
		if message, isError := strings.CutPrefix(want, "error: "); isError {
			if err == nil || !strings.Contains(err.Error(), message) {
				t.Errorf("%q: error %v, want %q", content, err, message)
			}
			continue
		}
		var got []string
		for _, f := range c.Disabled() {
			got = append(got, string(f))
		}
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("%q: disabled %v, %v, want %q", content, got, err, want)
		}
	}
	if c := (*config.Config)(nil); !c.Enabled(config.History) || len(c.Disabled()) != 0 {
		t.Error("without configuration, all is enabled")
	}
}

// Each path answers unless its feature is disabled, and a reload is enough to change it.
func TestFeaturesHTTP(t *testing.T) {
	r := storedRunning(t, newChatServer(t).URL)
	r.write("features.yml", "features: {}\n")
	r.signals = make(chan os.Signal)
	startStored(t, r, withHistory, func(o *service.Options) {
		o.Config, o.AuditRetention = filepath.Join(r.dir, "features.yml"), time.Hour
	})
	paths := map[string][]string{
		"web_interface":      {"GET /", "GET /ba-ui", "GET /ba-ui/", "GET /ba-ui/app.js", "GET /api/ui/v1/status", "GET /api/ui/v1/datasources", "GET /api/ui/v1/home", "GET /api/ui/v1/history", "POST /api/ui/v1/receivers/test", "GET /api/ui/v1/digests", "POST /api/ui/v1/digests/send"},
		"digests":            {"GET /api/ui/v1/digests", "POST /api/ui/v1/digests/send"},
		"home_page":          {"GET /api/ui/v1/home"},
		"route_simulator":    {"GET /api/bealerted/v1/route"},
		"messages":           {"GET /api/bealerted/v1/receivers", "POST /api/bealerted/v1/messages"},
		"recurring_silences": {"GET /api/bealerted/v1/recurring-silences", "POST /api/bealerted/v1/recurring-silences"},
		"receiver_tests":     {"POST /api/ui/v1/receivers/test"},
		"audit_log":          {"GET /api/bealerted/v1/audit"},
		"mcp":                {"POST /mcp"},
		"unstable_alerts":    {"GET /api/bealerted/v1/unstable-alerts"},
		"alert_graphs":       {"GET /api/bealerted/v1/alert-graph"},
		"objectives":         {"GET /api/bealerted/v1/objectives"},
		"rule_trials":        {"POST /api/bealerted/v1/rule-trial"},
		"related_alerts":     {"GET /api/bealerted/v1/related-alerts"},
		"noisy_alerts":       {"GET /api/bealerted/v1/noisy-alerts"},
		"metrics":            {"GET /metrics"},
		"http_reload":        {"POST /-/reload"},
	}
	others := []string{"GET /api/v2/alerts", "GET /api/v2/silences", "GET /api/v1/rules", "GET /-/healthy", "GET /health", "GET /api/bealerted/v1/status", "GET /api/bealerted/v1/datasources"}
	var all []string
	for _, list := range paths {
		all = append(all, list...)
	}
	all = append(all, others...)
	isDisabled := func(path string) bool {
		method, path, _ := strings.Cut(path, " ")
		status, body := r.request(method, path)
		disabled := strings.Contains(body, "is disabled in the configuration")
		if disabled != (status == 404 || status == 403) && !strings.HasSuffix(path, "/test") && !strings.HasSuffix(path, "/send") && !strings.HasSuffix(path, "/messages") && !strings.HasSuffix(path, "/rule-trial") {
			t.Errorf("%s: status %d: %s", path, status, body)
		}
		return disabled
	}
	reload := func(content string) {
		t.Helper()
		before := strings.Count(r.logs.String(), "configuration reloaded")
		r.write("features.yml", content)
		r.signals <- os.Interrupt // Any signal: the caller chooses them.
		waitFor(t, "reload", func() bool { return strings.Count(r.logs.String(), "configuration reloaded") > before })
	}
	for name, list := range paths {
		reload("features: {" + name + ": false}\n")
		for _, path := range all {
			if got, want := isDisabled(path), slices.Contains(list, path); got != want {
				t.Errorf("without %s, %s: disabled = %t", name, path, got)
			}
		}
	}
	reload("features: {}\n")
	for _, path := range all {
		if isDisabled(path) {
			t.Errorf("%s is still disabled", path)
		}
	}
	if !strings.Contains(r.logs.String(), "features disabled by the configuration") {
		t.Error("the logs do not tell what is disabled")
	}

	// The history is only read at the start.
	r.write("features.yml", "features: {history: false, metrics: false}\n")
	if status, body := r.request("POST", "/-/reload"); status != 500 || !strings.Contains(body, "a restart is needed to enable or disable the feature history") {
		t.Errorf("reload: status %d: %s", status, body)
	}
	r.write("features.yml", "features: {notifier_history: false}\n")
	if status, body := r.request("POST", "/-/reload"); status != 500 || !strings.Contains(body, "a restart is needed to enable or disable the feature notifier_history") {
		t.Errorf("reload: status %d: %s", status, body)
	}
	r.write("features.yml", "features: {history: false, metrics: false}\n")
	if isDisabled("GET /metrics") {
		t.Error("an invalid reload changed something")
	}
	r.stop()
	startStored(t, r, withHistory, func(o *service.Options) { o.Config = filepath.Join(r.dir, "features.yml") })
	if status, _ := r.request("GET", "/api/ui/v1/history"); status != 404 {
		t.Errorf("history: status %d", status)
	}
	if _, body := r.uiStatus(); !strings.Contains(body, `"history":null,"notifierHistory":null,"audit":null,"disabled":["history","metrics"]`) || strings.Contains(body, `"name":"history"`) {
		t.Errorf("status = %s", body)
	}
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Errorf("reload: status %d: %s", status, body)
	}
}

// Without the checks, the data sources only receive the queries of the rules.
func TestFeaturesChecks(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	conf := source(m.URL)
	r := startService(t, conf+"features: {datasource_checks: false}\n", map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	r.waitAlerts("A/a:firing")
	state := func(want string) bool {
		_, body := r.request("GET", "/api/ui/v1/datasources")
		return strings.Contains(body, `"state":"`+want+`"`)
	}
	quiet := func() {
		t.Helper()
		if m.count("1") != 0 || !state("unknown") || r.metric(`bealerted_datasource_up{datasource="m"} 1`) {
			t.Error("the data source is checked")
		}
	}
	quiet()
	r.write("bealerted.conf", conf)
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Fatalf("reload: status %d: %s", status, body)
	}
	waitFor(t, "check", func() bool { return state("up") && m.count("1") == 1 })
	r.write("bealerted.conf", conf+"features: {datasource_checks: false}\n")
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Fatalf("reload: status %d: %s", status, body)
	}
	if !state("unknown") || r.metric(`bealerted_datasource_up{datasource="m"} 1`) {
		t.Error("the old result remains")
	}
	r.waitAlerts("A/a:firing")
}

func TestFeaturesCommand(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	am := write("am.yml", "route: {receiver: a}\nreceivers: [{name: a}]\n")
	only, full := write("features.yml", "features: {metrics: false}\n"), write("full.yml", inSource())
	rules := write("rules.yml", ruleGroup("g", "alert: A, expr: up"))
	for _, tt := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"check", "--config", only}, 0, ""},
		{[]string{"check", "--config", only, rules}, 1, "no data source of the configuration matches this group"},
		{[]string{"run", "--config", only}, 1, "has nothing to do: set rule_files"},
		{[]string{"run", "--alertmanager-config", am, rules}, 2, "Usage"},
		{[]string{"run", "--alertmanager-config", am, "--config", full, "--listen", "127.0.0.1:0", "--storage-path", ""}, 1, "has data sources, but no rule file is given"},
		{[]string{"run", "--alertmanager-config", am, "--config", only, "--listen", ""}, 1, "--listen must have an address"},
	} {
		var stderr bytes.Buffer
		if code := runProgram(context.Background(), tt.args, "", io.Discard, &stderr); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%v: code %d: %s", tt.args, code, stderr.String())
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	logs := &safeBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- runCLI(ctx, logs, "run", "--alertmanager-config", am, "--config", only, "--listen", "127.0.0.1:0", "--storage-path", "")
	}()
	waitFor(t, "start", func() bool { return strings.Contains(logs.String(), "listening") })
	cancel()
	if code := <-done; code != 0 || !strings.Contains(logs.String(), "features=[metrics]") {
		t.Errorf("code %d: %s", code, logs)
	}
}
