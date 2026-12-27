package test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/rules"
)

func ptr[T any](v T) *T { return &v }

// inGroup returns a rule file with a group that has the given extra lines.
func inGroup(lines ...string) string {
	return "groups:\n  - name: g\n    " + strings.Join(lines, "\n    ") + "\n"
}

// inRule returns a rule file with a single rule made of the given lines.
func inRule(lines ...string) string {
	return "groups:\n  - name: g\n    rules:\n      - " + strings.Join(lines, "\n        ") + "\n"
}

func parseOne(t *testing.T, content string) rules.Group {
	t.Helper()
	groups, err := rules.Parse("rules.yml", []byte(content), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("got %d groups, want 1", len(groups))
	}
	return groups[0]
}

func TestRulesParseAllFields(t *testing.T) {
	got := parseOne(t, `
groups:
  - name: api
    type: prometheus
    interval: 1m
    eval_delay: 30s
    eval_alignment: false
    limit: 10
    concurrency: 2
    labels:
      team: web
    params:
      nocache: ["1"]
    headers:
      - "Authorization: Bearer a:b"
    notifier_headers:
      - "X-Tenant: 1"
    debug: true
    rules:
      - alert: HighLatency
        expr: latency_seconds > 0.5
        for: 5m
        keep_firing_for: 1h30m
        labels:
          severity: page
          level: 1
        annotations:
          summary: "Slow: {{ $value }}"
        debug: false
        update_entries_limit: 5
      - record: job:latency:avg
        expr: avg by (job) (latency_seconds)
        metadata:
          help: Average latency
          type: gauge
          unit: seconds
`)
	want := rules.Group{
		Name:            "api",
		Type:            "prometheus",
		Interval:        time.Minute,
		EvalDelay:       ptr(30 * time.Second),
		EvalAlignment:   ptr(false),
		Limit:           ptr(10),
		Concurrency:     2,
		Labels:          map[string]string{"team": "web"},
		Params:          map[string][]string{"nocache": {"1"}},
		Headers:         []rules.Header{{Name: "Authorization", Value: "Bearer a:b"}},
		NotifierHeaders: []rules.Header{{Name: "X-Tenant", Value: "1"}},
		Debug:           true,
		Rules: []rules.Rule{
			{
				Alert:              "HighLatency",
				Expr:               "latency_seconds > 0.5",
				For:                5 * time.Minute,
				KeepFiringFor:      90 * time.Minute,
				Labels:             map[string]string{"severity": "page", "level": "1"},
				Annotations:        map[string]string{"summary": "Slow: {{ $value }}"},
				Debug:              ptr(false),
				UpdateEntriesLimit: ptr(5),
			},
			{
				Record:   "job:latency:avg",
				Expr:     "avg by (job) (latency_seconds)",
				Metadata: rules.Metadata{Help: "Average latency", Type: "gauge", Unit: "seconds"},
			},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if name := got.Rules[0].Name(); name != "HighLatency" {
		t.Errorf("name of the alert = %q", name)
	}
	if name := got.Rules[1].Name(); name != "job:latency:avg" {
		t.Errorf("name of the recording rule = %q", name)
	}
}

func TestRulesParseOffsets(t *testing.T) {
	if got := parseOne(t, inGroup("query_offset: 1m")).EvalDelay; got == nil || *got != time.Minute {
		t.Errorf("query_offset gives EvalDelay = %v, want 1m", got)
	}
	if got := parseOne(t, inGroup("query_offset: 0s")).EvalDelay; got == nil || *got != 0 {
		t.Errorf("an explicit zero gives EvalDelay = %v, want 0s", got)
	}
	if got := parseOne(t, inGroup("interval: 5m", "eval_offset: -5m")).EvalOffset; got == nil || *got != -5*time.Minute {
		t.Errorf("EvalOffset = %v, want -5m", got)
	}
	g := parseOne(t, inGroup("interval: 5m"))
	if g.EvalDelay != nil || g.EvalOffset != nil || g.Limit != nil || g.EvalAlignment != nil {
		t.Errorf("unset options must be nil: %+v", g)
	}
}

func TestRulesParseDurations(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"250ms": 250 * time.Millisecond,
		"30":    30 * time.Second,
		"1.5h":  90 * time.Minute,
		"1h30m": 90 * time.Minute,
		"2d":    48 * time.Hour,
		"1w":    7 * 24 * time.Hour,
		"0":     0,
	} {
		if got := parseOne(t, inGroup("interval: "+text)).Interval; got != want {
			t.Errorf("interval %s = %v, want %v", text, got, want)
		}
	}
}

func TestRulesParseAccepted(t *testing.T) {
	tests := []struct {
		name, content string
		groups        int
	}{
		{"empty file", "", 0},
		{"comment only", "# nothing\n", 0},
		{"no group", "groups:\n", 0},
		{"group without rules", inGroup("rules:"), 1},
		{"null options", inGroup("interval:", "limit:", "labels:", "headers:"), 1},
		{"several documents", "groups:\n  - name: a\n---\n---\ngroups:\n  - name: b\n", 2},
		{"UTF-8 names", inRule("record: métrique.été", "expr: up", "labels: {équipe: web}"), 1},
		{"negative update_entries_limit, as in vmalert", inRule("alert: A", "expr: up", "update_entries_limit: -1"), 1},
		{"MetricsQL", inRule("alert: A", "expr: rate(errors_total) default 0 > 0"), 1},
		{"LogsQL", inGroup("type: vlogs", "rules: [{alert: A, expr: 'error | stats count() n | filter n:>5'}]"), 1},
		{"same name, other expression", inGroup("rules:", "  - {alert: A, expr: up == 0}", "  - {alert: A, expr: up == 1}"), 1},
		{"same name, other labels", inGroup("rules:", "  - {alert: A, expr: up}", "  - {alert: A, expr: up, labels: {a: b}}"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			groups, err := rules.Parse("rules.yml", []byte(tt.content), nil, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(groups) != tt.groups {
				t.Errorf("got %d groups, want %d", len(groups), tt.groups)
			}
		})
	}
}

func TestRulesParseAnchors(t *testing.T) {
	got := parseOne(t, `
groups:
  - name: g
    interval: &delay 5m
    rules:
      - &base
        alert: A
        expr: up == 0
        for: *delay
        labels: &labels {severity: page}
      - <<: *base
        alert: B
      - <<: [{alert: C, expr: up == 1}, *base]
        labels:
          <<: *labels
          team: web
`)
	want := []rules.Rule{
		{Alert: "A", Expr: "up == 0", For: 5 * time.Minute, Labels: map[string]string{"severity": "page"}},
		{Alert: "B", Expr: "up == 0", For: 5 * time.Minute, Labels: map[string]string{"severity": "page"}},
		{Alert: "C", Expr: "up == 1", For: 5 * time.Minute, Labels: map[string]string{"severity": "page", "team": "web"}},
	}
	if !reflect.DeepEqual(got.Rules, want) {
		t.Errorf("got  %+v\nwant %+v", got.Rules, want)
	}
}

func TestRulesParseEnvironment(t *testing.T) {
	t.Setenv("BEALERTED_TEST_LIMIT", "42")
	got := parseOne(t, inRule("alert: A", "expr: up > %{BEALERTED_TEST_LIMIT}", "annotations: {summary: '%{BEALERTED_TEST_UNSET}'}"))
	if expr := got.Rules[0].Expr; expr != "up > 42" {
		t.Errorf("expr = %q, want the variable replaced", expr)
	}
	if summary := got.Rules[0].Annotations["summary"]; summary != "%{BEALERTED_TEST_UNSET}" {
		t.Errorf("summary = %q, want an unknown variable left as is", summary)
	}
}

func TestRulesParseErrors(t *testing.T) {
	tests := []struct {
		name, content, want string
	}{
		{"YAML syntax", "groups:\n  - name: [\n", "rules.yml:"},
		{"not a mapping", "- a\n", `rules.yml:1:1: rule file must be a mapping`},
		{"unknown top field", "group: []\n", `rules.yml:1:1: unknown field "group" in rule file`},
		{"duplicate key", inGroup("limit: 1", "limit: 2"), `rules.yml:4: mapping key "limit" already defined`},
		{"recursive alias", "groups: &a [*a]\n", "contains itself"},
		{"groups not a list", "groups: {}\n", `rules.yml:1:9: groups must be a list`},
		{"group not a mapping", "groups: [a]\n", `rules.yml:1:10: group must be a mapping`},
		{"group without name", "groups:\n  - rules: []\n", `rules.yml:2:5: the group has no name`},
		{"empty group name", "groups:\n  - name: ''\n", `rules.yml:2:11: the name of the group is empty`},
		{"duplicate group", "groups:\n  - name: a\n  - name: a\n", `rules.yml:3:5: group "a" is defined twice in the file`},
		{"duplicate group in another document", "groups:\n  - name: a\n---\ngroups:\n  - name: a\n", `group "a" is defined twice in the file`},
		{"unknown group field", inGroup("intervall: 1m"), `rules.yml:3:5: group "g": unknown field "intervall" in group`},
		{"unsupported type", inGroup("type: graphite", "rules: [{alert: A, expr: 'a b c'}]"), `rules.yml:3:11: group "g": unsupported group type "graphite", want prometheus, vlogs or loki`},
		{"LogsQL without stats", inGroup("type: vlogs", "rules: [{alert: A, expr: error}]"), "missing `| stats ...` pipe"},
		{"invalid duration", inGroup("interval: 5x"), `rules.yml:3:15: group "g": invalid "interval": invalid duration "5x"`},
		{"duration in steps", inGroup("interval: 5i"), `invalid duration "5i"`},
		{"duration not a text", inGroup("interval: [5m]"), `invalid "interval": a duration such as`},
		{"duration too long", inGroup("interval: 999y"), `duration "999y" is too long`},
		{"duration out of range", inGroup("interval: 1e300"), `is too long`},
		{"negative interval", inGroup("interval: -1m"), "interval must not be negative"},
		{"negative limit", inGroup("limit: -1"), "limit must not be negative"},
		{"negative concurrency", inGroup("concurrency: -1"), "concurrency must not be negative"},
		{"negative query_offset", inGroup("query_offset: -1m"), "query_offset must not be negative"},
		{"limit not a number", inGroup("limit: many"), `invalid value for "limit"`},
		{"eval_offset without interval", inGroup("eval_offset: 1m"), "eval_offset must not be greater than the interval"},
		{"eval_offset too long", inGroup("interval: 1m", "eval_offset: -2m"), "eval_offset must not be greater than the interval"},
		{"eval_offset and eval_delay", inGroup("interval: 1m", "eval_offset: 1s", "eval_delay: 1s"), "eval_delay cannot be used with eval_offset"},
		{"query_offset and eval_delay", inGroup("query_offset: 1s", "eval_delay: 1s"), "query_offset cannot be used with"},
		{"group label name", inGroup("labels: {__name__: a}"), `invalid label name "__name__"`},
		{"labels not a mapping", inGroup("labels: [a]"), `invalid value for "labels"`},
		{"header without a name", inGroup("headers: [': a']"), "invalid header in headers"},
		{"header not a text", inGroup("headers: [{a: b}]"), `invalid value for "headers"`},
		{"rules not a list", inGroup("rules: {}"), "rules must be a list"},
		{"rule not a mapping", inGroup("rules: [a]"), "rule must be a mapping"},
		{"unknown rule field", inRule("alert: A", "expr: up", "severity: page"), `rules.yml:6:9: group "g": rule "A": unknown field "severity" in rule`},
		{"neither alert nor record", inRule("expr: up"), "a rule must have either alert or record"},
		{"alert and record", inRule("alert: A", "record: b", "expr: up"), "a rule cannot have both alert and record"},
		{"alert not a text", inRule("alert: [A]", "expr: up"), `invalid value for "alert"`},
		{"no expr", inRule("alert: A"), `rule "A": the rule has no expr`},
		{"blank expr", inRule("alert: A", "expr: ' '"), "the rule has no expr"},
		{"invalid expr", inRule("alert: A", "expr: sum("), `rules.yml:5:15: group "g": rule "A": invalid expr`},
		{"negative for", inRule("alert: A", "expr: up", "for: -5m"), "for must not be negative"},
		{"negative keep_firing_for", inRule("alert: A", "expr: up", "keep_firing_for: -5m"), "keep_firing_for must not be negative"},
		{"for in a recording rule", inRule("record: a", "expr: up", "for: 5m"), "for is not allowed in a recording rule"},
		{"annotations in a recording rule", inRule("record: a", "expr: up", "annotations: {a: b}"), "annotations is not allowed in a recording rule"},
		{"selector as a metric name", inRule("record: 'a{b=\"c\"}'", "expr: up"), "invalid metric name"},
		{"label name", inRule("alert: A", "expr: up", "labels: {'': a}"), `invalid label name ""`},
		{"annotation name", inRule("alert: A", "expr: up", "annotations: {'': a}"), `invalid annotation name ""`},
		{"metadata in an alert", inRule("alert: A", "expr: up", "metadata: {help: a}"), "metadata is not allowed in an alerting rule"},
		{"metric type", inRule("record: a", "expr: up", "metadata: {type: number}"), `unknown metric type "number"`},
		{"unknown metadata field", inRule("record: a", "expr: up", "metadata: {name: a}"), `unknown field "name" in metadata`},
		{"duplicate rule", inGroup("rules:", "  - {alert: A, expr: up}", "  - {alert: A, expr: up, for: 5m}"), `rules.yml:5:9: group "g": rule "A" is defined twice`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			groups, err := rules.Parse("rules.yml", []byte(tt.content), nil, nil)
			if err == nil {
				t.Fatalf("no error, want %q", tt.want)
			}
			if groups != nil {
				t.Error("groups returned with an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want %q", err, tt.want)
			}
			if lines := strings.Count(err.Error(), "\n") + 1; lines != 1 {
				t.Errorf("got %d errors, want 1:\n%v", lines, err)
			}
			var ruleError *rules.Error
			if !errors.As(err, &ruleError) || ruleError.File != "rules.yml" {
				t.Errorf("error %v is not a *rules.Error of the file", err)
			}
		})
	}
}

func TestRulesParseReportsEveryError(t *testing.T) {
	_, err := rules.Parse("r", []byte(inGroup("interval: 5x", "foo: 1", "rules:", "  - {alert: A, expr: 'sum('}", "  - {alert: B}")), nil, nil)
	if err == nil {
		t.Fatal("no error")
	}
	lines := strings.Split(err.Error(), "\n")
	want := []string{"r:3:", "r:4:", "r:6:", "r:7:"}
	if len(lines) != len(want) {
		t.Fatalf("got %d errors, want %d:\n%v", len(lines), len(want), err)
	}
	for i, prefix := range want {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Errorf("error %d = %q, want it at %s", i, lines[i], prefix)
		}
	}
}

func TestRulesParseHidesHeaders(t *testing.T) {
	_, err := rules.Parse("r", []byte(inGroup("headers: [s3cret]", "notifier_headers: [': s3cret', {s3cret: a}]")), nil, nil)
	if err == nil {
		t.Fatal("no error")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("the error shows the header: %v", err)
	}
}

func writeRules(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRulesLoad(t *testing.T) {
	dir := t.TempDir()
	b := writeRules(t, dir, "b.yml", "groups:\n  - name: b\n")
	a := writeRules(t, dir, "a.yml", "groups:\n  - name: a\n")
	special := writeRules(t, dir, "[c].yaml", "groups:\n  - name: c\n")

	files, err := rules.Load(nil, nil, filepath.Join(dir, "*.yml"), b, special)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var paths []string
	for _, file := range files {
		paths = append(paths, file.Path)
	}
	if want := []string{special, a, b}; !reflect.DeepEqual(paths, want) {
		t.Errorf("files = %v, want each one once, sorted: %v", paths, want)
	}
}

func TestRulesLoadErrors(t *testing.T) {
	dir := t.TempDir()
	good := writeRules(t, dir, "good.yml", "groups:\n  - name: a\n")
	bad := writeRules(t, dir, "bad.yml", "foo: 1\n")

	files, err := rules.Load(nil, nil, filepath.Join(dir, "*.yml"), filepath.Join(dir, "none*"), "[", dir)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{bad + ":1:1: unknown field", "none*: no such file", "[: syntax error in pattern", "is a directory"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q", err, want)
		}
	}
	if len(files) != 1 || files[0].Path != good {
		t.Errorf("files = %v, want only the valid one", files)
	}
}

func FuzzRulesParse(f *testing.F) {
	f.Add([]byte(inRule("alert: A", "expr: up == 0", "for: 5m", "labels: {a: b}")))
	f.Add([]byte(inGroup("interval: 1m", "eval_offset: 5s", "headers: ['a: b']", "<<: {limit: 1}")))
	f.Add([]byte("groups: &a\n  - &b {name: *a, <<: *b}\n"))
	f.Add([]byte("groups:\n  - <<: [a, [b]]\n    name: ~\n"))
	f.Add([]byte("<<: a\n? [b]\n: c\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		groups, err := rules.Parse("fuzz", data, nil, nil)
		if err != nil && groups != nil {
			t.Error("groups returned with an error")
		}
	})
}
