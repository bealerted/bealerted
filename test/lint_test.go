package test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/tool"
)

// lintRules runs the command on files and returns the checks that report something, in order.
func lintRules(t *testing.T, files map[string]string, args ...string) (code int, checks []string, stderr string) {
	t.Helper()
	t.Chdir(t.TempDir())
	for name, content := range files {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out, errs strings.Builder
	code = tool.Run(t.Context(), append([]string{"lint-rules", "--output", "json"}, args...), "1", &out, &errs)
	var got struct {
		Rules, Weak int
		Problems    []struct{ Check, Message, Severity string }
	}
	if out.Len() > 0 {
		if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
			t.Fatalf("%v: %s", err, out.String())
		}
	}
	for _, p := range got.Problems {
		if p.Check == "" {
			p.Check = p.Severity + ": " + p.Message
		}
		checks = append(checks, p.Check)
	}
	return code, checks, errs.String()
}

const wellTold = "labels: {severity: page}, annotations: {summary: x}"

func TestLintRules(t *testing.T) {
	metrics := func(expr, more string) string {
		return "groups:\n  - name: g\n    interval: 1m\n    rules:\n      - {alert: A, expr: '" + expr + "', " + more + "}\n"
	}
	for name, c := range map[string]struct {
		rules string
		want  string
	}{
		"good":                  {metrics("up == 0", "for: 5m, "+wellTold), ""},
		"everything":            {metrics("up == 0", "for: 0s"), "for level description"},
		"level":                 {metrics("up == 0", "for: 5m, labels: {level: high}, annotations: {description: x}"), ""},
		"empty texts":           {metrics("up == 0", "for: 5m, labels: {severity: \"\"}, annotations: {summary: \"\"}"), "level description"},
		"labels of the group":   {"groups: [{name: g, labels: {level: low}, rules: [{alert: A, expr: up == 0, for: 5m, annotations: {summary: x}}]}]", ""},
		"recording rule":        {"groups: [{name: g, rules: [{record: a, expr: up}]}]", ""},
		"long range":            {metrics("increase(a[10m]) > 5", wellTold), ""},
		"short range, no for":   {metrics("increase(a[2m]) > 5", wellTold), "for"},
		"one of two is short":   {metrics("increase(a[10m]) > 5 and b > 1", wellTold), "for"},
		"always fires":          {metrics("vector(1)", wellTold), ""},
		"absent":                {metrics("absent(up)", wellTold), "for"},
		"subquery":              {metrics("max_over_time((a > 1)[10m:1m]) > 0", wellTold), ""},
		"irate":                 {metrics("sum(irate(a[5m])) > 5", "for: 5m, "+wellTold), "last_values"},
		"smoothed irate":        {metrics("avg_over_time(irate(a[1m])[10m:1m]) > 5", "for: 5m, "+wellTold), ""},
		"single event":          {metrics("sum by (x) (increase(a[5m])) > 0", wellTold), "single_event"},
		"reversed":              {metrics("0 < rate(a[5m])", wellTold), "single_event"},
		"events that remain":    {metrics("rate(a[5m]) > 0", "for: 5m, "+wellTold), ""},
		"an event, for shorter": {metrics("rate(a[5m]) > 0", "for: 4m, "+wellTold), "single_event"},
		"gauge above zero":      {metrics("a > 0", "for: 5m, "+wellTold), ""},
		"ratio":                 {metrics("sum(rate(e[5m])) / sum(rate(a[5m])) > 0.05", "for: 5m, "+wellTold), "low_traffic"},
		"ratio, no zero":        {metrics("sum(rate(e[5m])) / (sum(rate(a[5m])) > 0) > 0.05", "for: 5m, "+wellTold), "low_traffic"},
		"enough events":         {metrics("sum(rate(e[5m])) / (sum(rate(a[5m])) > 10) > 0.05", "for: 5m, "+wellTold), ""},
		"enough, as 0 or 1":     {metrics("sum(rate(e[5m])) / (sum(rate(a[5m])) > bool 10) > 0.05", "for: 5m, "+wellTold), "low_traffic"},
		"enough, other side":    {metrics("sum(rate(e[5m])) / (10 <= sum(rate(a[5m]))) > 0.05", "for: 5m, "+wellTold), ""},
		"percent":               {metrics("100 * (sum(rate(e[5m])) / sum(rate(a[5m]))) > 5", "for: 5m, "+wellTold), "low_traffic"},
		"availability":          {metrics("1 - sum(rate(e[5m])) / sum(rate(a[5m])) < 0.99", "for: 5m, "+wellTold), "low_traffic"},
		"ratio with traffic":    {metrics("sum(rate(e[5m])) / sum(rate(a[5m])) > 0.05 and sum(rate(a[5m])) > 1", "for: 5m, "+wellTold), ""},
		"ratio of gauges":       {metrics("free / size < 0.1", "for: 5m, "+wellTold), ""},
		"range too short":       {"groups: [{name: g, interval: 5m, rules: [{alert: A, expr: 'rate(a[1m]) > 5', for: 10m, " + wellTold + "}]}]", "short_range"},
		"logs":                  {"groups: [{name: g, type: vlogs, interval: 5m, rules: [{alert: A, expr: 'error | stats count() n | filter n:>0'}]}]", "level description"},
	} {
		t.Run(name, func(t *testing.T) {
			code, got, errs := lintRules(t, map[string]string{"r.yml": c.rules}, "r.yml")
			if strings.Join(got, " ") != c.want || (code == 0) != (c.want == "") {
				t.Errorf("code %d, checks = %q, want %q\n%s", code, got, c.want, errs)
			}
		})
	}
}

// Both languages give the same result for the same expression.
func TestLintShape(t *testing.T) {
	for _, expr := range []string{
		"up == 0", "sum(rate(a[5m])) > 0", "0 != increase(a[1h])", "irate(a[5m]) > 1", "max_over_time(irate(a[1m])[10m:1m])",
		"100 * sum(rate(a[5m])) / sum(rate(b[1m])) > 5", "(1 - (rate(a[5m]) / rate(b[5m]))) * 100 < 99", "rate(a[5m]) / b > 1",
		"rate(a[5m]) / (rate(b[5m]) > 10) > 1", "rate(a[5m]) / (2 * 5 <= rate(b[5m])) > 1", "rate(a[5m]) / (rate(b[5m]) > bool 10) > 1", "rate(a[5m]) / (rate(b[5m]) > 0) > 1",
		"a > 1 and rate(b[2m]) > 0", "absent(a)", "vector(1)", "topk(3, rate(a[5m])) > 0", "count(rate(a[5m])) > 0", "-a < 1",
	} {
		prom, ok := query.PromQL.Shape(expr)
		metrics, also := query.MetricsQL.Shape(expr)
		if !ok || !also || prom != metrics {
			t.Errorf("%s: %+v in PromQL, %+v in MetricsQL", expr, prom, metrics)
		}
	}
	for _, l := range []query.Language{query.PromQL, query.MetricsQL, query.LogsQL} {
		if _, ok := l.Shape("a b c ("); ok {
			t.Errorf("%s: an invalid expression has a shape", l)
		}
	}
}

func TestLintComments(t *testing.T) {
	const bad = "alert: %, expr: up == 0, annotations: {summary: x}}\n"
	rule := func(name string) string { return "      - {" + strings.Replace(bad, "%", name, 1) }
	group := func(name string) string { return "  - name: " + name + "\n    rules:\n" }
	const both = "for level"
	for name, c := range map[string]struct {
		rules, want string
	}{
		"none":             {"groups:\n" + group("g") + rule("A") + rule("B"), both + " " + both},
		"before a rule":    {"groups:\n" + group("g") + "      # ba-tool: ignore for\n" + rule("A") + rule("B"), "level " + both},
		"before the next":  {"groups:\n" + group("g") + rule("A") + "      # why\n      # ba-tool: ignore for, level\n\n      # more\n" + rule("B"), both},
		"end of the line":  {"groups:\n" + group("g") + strings.TrimRight(rule("A"), "\n") + " # ba-tool: ignore level\n" + rule("B"), "for " + both},
		"inside a rule":    {"groups:\n" + group("g") + "      - alert: A\n        # ba-tool: ignore all\n        expr: up == 0\n" + rule("B"), both},
		"a group":          {"groups:\n  # ba-tool: ignore level\n" + group("g") + rule("A") + rule("B") + group("h") + rule("A"), "for for " + both},
		"after its name":   {"groups:\n  - name: g # ba-tool: ignore level\n    rules:\n" + rule("A") + group("h") + rule("A"), "for " + both},
		"the next group":   {"groups:\n" + group("g") + rule("A") + "  # ba-tool: ignore all\n" + group("h") + rule("A"), both},
		"the file":         {"# ba-tool: ignore for\ngroups:\n" + group("g") + rule("A") + group("h") + rule("A"), "level level"},
		"a reason":         {"# ba-tool: ignore for, level - one is enough\ngroups:\n" + group("g") + rule("A"), ""},
		"Windows":          {strings.ReplaceAll("# ba-tool: ignore for, level\ngroups:\n"+group("g")+rule("A"), "\n", "\r\n"), ""},
		"several":          {"groups:\n" + group("g") + rule("A") + "---\ngroups:\n" + group("h") + "      # ba-tool: ignore all\n" + rule("A"), both},
		"unknown check":    {"# ba-tool: ignore fro, level\ngroups:\n" + group("g") + rule("A"), `error: unknown check "fro", want for, level, description, last_values, single_event, low_traffic, short_range or all for`},
		"without any name": {"# ba-tool: ignore\ngroups:\n" + group("g") + rule("A"), `error: invalid comment, want "# ba-tool: ignore <check>, <check>" ` + both},
		"forgotten comma":  {"# ba-tool: ignore for level\ngroups:\n" + group("g") + rule("A"), `error: invalid comment, want "# ba-tool: ignore <check>, <check>" ` + both},
	} {
		t.Run(name, func(t *testing.T) {
			if _, got, errs := lintRules(t, map[string]string{"r.yml": c.rules}, "r.yml"); strings.Join(got, " ") != c.want {
				t.Errorf("checks = %q, want %q\n%s%s", got, c.want, c.rules, errs)
			}
		})
	}
}

func TestLintConfiguration(t *testing.T) {
	const rule = "groups: [{name: g, rules: [{alert: A, expr: 'rate(a[1m]) > 5', for: 5m, annotations: {summary: x}}]}]\n"
	files := map[string]string{
		"b.yml":    "evaluation_interval: 2m\nexternal_labels: {level: low}\n" + oneSource + "rule_files: [r.yml]\n",
		"r.yml":    rule,
		"no.yml":   oneSource,
		"bad.yml":  "x: 1\n",
		"not.yml":  wrongRule,
		"log.yml":  "datasources: [{name: vl, type: victorialogs, url: \"http://x\"}]\nrule_files: [l.yml]\n",
		"loki.yml": "groups: [{name: g, type: loki, rules: [{alert: A, expr: 'rate({a=\"b\"}[1m]) > 5', for: 5m, annotations: {summary: x}}]}]\n",
		"l.yml":    "groups: [{name: g, rules: [{alert: A, expr: 'error | stats count() n', " + wellTold + "}]}]\n",
	}
	for name, c := range map[string]struct {
		args []string
		code int
		want string
	}{
		"alone":             {[]string{"r.yml"}, 1, "level"},
		"configuration":     {[]string{"--config", "b.yml"}, 1, "short_range"},
		"disabled":          {[]string{"--config", "b.yml", "--disable", "for, short_range"}, 0, ""},
		"all":               {[]string{"--disable", "all", "r.yml"}, 0, ""},
		"repeated":          {[]string{"--disable", "for", "--disable", "level", "r.yml"}, 0, ""},
		"language":          {[]string{"--config", "log.yml"}, 0, ""},
		"type of a group":   {[]string{"loki.yml"}, 1, "level"},
		"no rule file":      {[]string{"--config", "no.yml"}, 1, "error: it names no rule file: give them after the options"},
		"invalid rule":      {[]string{"not.yml"}, 1, `error: group "g": rule "Down": invalid "for": invalid duration "5x"`},
		"unknown check":     {[]string{"--disable", "fro", "r.yml"}, 2, ""},
		"nothing":           {nil, 2, ""},
		"no such file":      {[]string{"z.yml"}, 1, "error: z.yml: no such file"},
		"bad configuration": {[]string{"--config", "bad.yml"}, 1, ""},
		"unknown output":    {[]string{"--output", "xml", "r.yml"}, 2, ""},
	} {
		t.Run(name, func(t *testing.T) {
			code, got, errs := lintRules(t, files, c.args...)
			if code != c.code || name != "bad configuration" && strings.Join(got, " ") != c.want {
				t.Errorf("code %d, checks = %q, want %d and %q\n%s", code, got, c.code, c.want, errs)
			}
		})
	}
}

func TestLintOutputs(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("r.yml", []byte("groups:\n  - name: g\n    rules:\n      - {alert: A, expr: up == 0, for: 5m, annotations: {summary: x}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for output, want := range map[string][]string{
		"text":   {"r.yml:4:9: warning: group \"g\": rule \"A\": it has no label level or severity", "(level)\n", "alerting rules: 1, to improve: 1\n"},
		"github": {"::warning file=r.yml,line=4,col=9::r.yml:4:9: warning: group"},
		"gitlab": {`"check_name": "ba-tool level"`, `"severity": "minor"`},
	} {
		var out strings.Builder
		if code := tool.Run(t.Context(), []string{"lint-rules", "--output", output, "r.yml"}, "1", &out, &out); code != 1 || slices.ContainsFunc(want, func(text string) bool { return !strings.Contains(out.String(), text) }) {
			t.Errorf("%s: code %d\n%s", output, code, out.String())
		}
	}
}
