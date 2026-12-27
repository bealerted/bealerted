package test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/ruletest"
)

const testedRules = `groups:
  - name: hosts
    rules:
      - record: job:up:sum
        expr: sum by (job) (up)
      - alert: Down
        expr: up == 0
        for: 2m
        keep_firing_for: 1m
        labels: {severity: page}
        annotations: {summary: "{{ $labels.instance }} is down in {{ $externalLabels.region }}, see {{ $externalURL }}"}
  - name: jobs
    interval: 1h
    rules:
      - alert: JobDown
        expr: job:up:sum == 0
`

// testRuleFile runs a test file next to testedRules, which is rules.yml.
func testRuleFile(t *testing.T, text string, options ruletest.Options, others ...string) (int, error) {
	t.Helper()
	tree := map[string]string{"rules.yml": testedRules, "test.yml": text}
	for i := 0; i < len(others); i += 2 {
		tree[others[i]] = others[i+1]
	}
	dir := writeTree(t, tree)
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	count, err := ruletest.Run(ctx, filepath.Join(dir, "test.yml"), options)
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "bealerted-test-rules-*")); len(left) > 0 {
		t.Errorf("directories left: %v", left)
	}
	return count, err
}

const promtoolTest = `rule_files: [rules.yml]
evaluation_interval: 1m
tests:
  - name: a host stops
    interval: 1m
    external_labels: {region: eu}
    external_url: https://alerts.example.com/a
    input_series:
      - {series: 'up{job="api",instance="a"}', values: '1 1 0x3 1x5'}
      - {series: 'up{job="api",instance="b"}', values: '1x10'}
    alert_rule_test:
      - {eval_time: 3m, alertname: Down, exp_alerts: []}
      - eval_time: 4m30s
        alertname: Down
        exp_alerts:
          - exp_labels: {job: api, instance: a, severity: page}
            exp_annotations: {summary: "a is down in eu, see https://alerts.example.com/a"}
      - eval_time: 6m
        alertname: Down
        exp_alerts:
          - exp_labels: {job: api, instance: a, severity: page}
            exp_annotations: {summary: "a is down in eu, see https://alerts.example.com/a"}
      - {eval_time: 7m, alertname: Down}
    promql_expr_test:
      - {expr: 'job:up:sum', eval_time: 3m, exp_samples: [{labels: 'job:up:sum{job="api"}', value: 1}]}
      - {expr: 'timestamp(vector(1)) - time()', eval_time: 3m, exp_samples: [{labels: '{}', value: 0}]}
      - {expr: 'time()', eval_time: 3m, exp_samples: [{labels: '{}', value: 180}]}
      - {expr: 'missing', eval_time: 3m}
  - name: a job stops
    interval: 1m
    input_series: [{series: 'up{job="api"}', values: '1 _ stale 0'}]
    alert_rule_test:
      # The interval of the group is not used, and it reads what the previous one wrote.
      - {eval_time: 3m, alertname: JobDown, exp_alerts: [{exp_labels: {job: api}}]}
`

func TestRuleTestsPromQL(t *testing.T) {
	count, err := testRuleFile(t, promtoolTest, ruletest.Options{})
	if count != 2 || err != nil {
		t.Errorf("Run() = %d, %v", count, err)
	}
	count, err = testRuleFile(t, promtoolTest, ruletest.Options{Run: regexp.MustCompile("^a job")})
	if count != 1 || err != nil {
		t.Errorf("Run() of one test = %d, %v", count, err)
	}
}

func TestRuleTestsHistograms(t *testing.T) {
	const text = `tests:
  - interval: 1m
    input_series: [{series: requests, values: '{{schema:1 sum:3 count:4 buckets:[1 2 1]}}x3'}]
    promql_expr_test:
      - {expr: requests, eval_time: 2m, exp_samples: [{labels: requests, histogram: '{{schema:1 sum:%s count:4 buckets:[1 2 1]}}'}]}
      - {expr: histogram_count(requests), eval_time: 2m, exp_samples: [{labels: '{}', value: 4}]}
`
	if _, err := testRuleFile(t, strings.Replace(text, "%s", "3", 1), ruletest.Options{}); err != nil {
		t.Error(err)
	}
	if _, err := testRuleFile(t, strings.Replace(text, "%s", "5", 1), ruletest.Options{}); err == nil || !strings.Contains(err.Error(), "expected, not given: {__name__=\"requests\"} {{schema:1 count:4 sum:5") {
		t.Errorf("error = %v", err)
	}
}

const vmalertToolTest = `rule_files: [rules.yml]
tests:
  - interval: 1m
    input_series: [{series: 'up{job="api",instance="a"}', values: '1 0x9'}]
    metricsql_expr_test:
      - {expr: 'job:up:sum default 7', eval_time: 1m, exp_samples: [{labels: '{__name__="job:up:sum",job="api"LABELS}', value: 0}]}
      - {expr: 'time()', eval_time: 1m, exp_samples: [{labels: '{}', value: 946684860}]}
      # Without a step, the one of the queries is 5m, as in run.
      - {expr: 'count_over_time(up[5m:])', eval_time: 4m, exp_samples: [{labels: '{job="api",instance="a"}', value: 1}]}
    alert_rule_test:
      - eval_time: 3m
        groupname: hosts
        alertname: Down
        exp_alerts: [{exp_labels: {job: api, instance: a, severity: pageLABEL}, exp_annotations: {summary: "a is down in REGION, see URL"}}]
      - {eval_time: 1m, groupname: jobs, alertname: JobDown, exp_alerts: [{exp_labels: {job: api, alertgroup: jobsLABEL}}]}
`

func TestRuleTestsMetricsQL(t *testing.T) {
	plain := strings.NewReplacer("LABELS", "", "LABEL", "", "REGION", "", "URL", "").Replace(vmalertToolTest)
	if _, err := testRuleFile(t, plain, ruletest.Options{}); err != nil {
		t.Error(err)
	}
	// The labels and the address of the configuration, as with the options of vmalert-tool.
	c, err := config.Parse("c.yml", []byte("external_labels: {region: eu}\nexternal_url: http://b\ndatasources: [{name: m, type: victoriametrics, url: 'http://m'}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	configured := strings.NewReplacer("LABELS", `,region="eu"`, "LABEL", ", region: eu", "REGION", "eu", "URL", "http://b").Replace(vmalertToolTest)
	if _, err := testRuleFile(t, configured, ruletest.Options{Config: c}); err != nil {
		t.Error(err)
	}
}

// Each group has the language of its data source, and each engine has all the series.
func TestRuleTestsLanguages(t *testing.T) {
	c, err := config.Parse("c.yml", []byte(`datasources:
  - {name: vm, type: victoriametrics, url: 'http://m'}
  - {name: prom, type: prometheus, url: 'http://p'}
  - {name: logs, type: victorialogs, url: 'http://l'}
  - {name: loki, type: loki, url: 'http://k'}
remote_write: [{name: w, url: "http://m/api/v1/write"}]
restore_from: vm
`))
	if err != nil {
		t.Fatal(err)
	}
	const mixed = `groups:
  - {name: a, datasource: vm, rules: [{record: from_vm, expr: 'up default 5'}]}
  - {name: b, datasource: prom, rules: [{record: from_prom, expr: 'from_vm + 1'}, {record: next, expr: 'from_prom + 1'}]}
  - {name: c, datasource: vm, rules: [{alert: High, expr: 'next > 6'}]}
  - {name: d, datasource: logs, rules: [{alert: Logs, expr: 'error | stats count() n'}]}
  - {name: e, datasource: loki, rules: [{alert: Loki, expr: 'rate({a="b"}[5m])'}]}
`
	const text = `rule_files: [mixed.yml]
tests:
  - interval: 1m
    input_series: [{series: up, values: '5x3'}]
    alert_rule_test: [{eval_time: 1m, alertname: High, exp_alerts: [{}]}]
    promql_expr_test: [{expr: from_vm, eval_time: 1m, exp_samples: [{labels: from_vm, value: 5}]}]
    metricsql_expr_test: [{expr: 'next', eval_time: 1m, exp_samples: [{labels: next, value: 7}]}]
`
	if _, err := testRuleFile(t, text, ruletest.Options{Config: c}, "mixed.yml", mixed); err != nil {
		t.Error(err)
	}
	for _, name := range []string{"Logs", "Loki"} {
		logs := strings.Replace(text, "alertname: High", "alertname: "+name, 1)
		if _, err := testRuleFile(t, logs, ruletest.Options{Config: c}, "mixed.yml", mixed); err == nil || !strings.Contains(err.Error(), `the alert "`+name+`" cannot be tested: its rule is on logs`) {
			t.Errorf("error = %v", err)
		}
	}
}

func TestRuleTestsOrder(t *testing.T) {
	const ordered = "groups:\n  - {name: second, rules: [{record: b, expr: a}]}\n  - {name: first, rules: [{record: a, expr: x}]}\n"
	const text = `rule_files: [ordered.yml]
ORDER
tests:
  - interval: 1m
    input_series: [{series: x, values: '1+1x5'}]
    promql_expr_test: [{expr: b, eval_time: 2m, exp_samples: [{labels: b, value: VALUE}]}]
`
	for order, value := range map[string]string{"": "2", "group_eval_order: [first, second]": "3"} {
		if _, err := testRuleFile(t, strings.NewReplacer("ORDER", order, "VALUE", value).Replace(text), ruletest.Options{}, "ordered.yml", ordered); err != nil {
			t.Errorf("order %q: %v", order, err)
		}
	}
}

func TestRuleTestsFuzzy(t *testing.T) {
	const text = "tests: [{promql_expr_test: [{expr: '0.1 + 0.2', eval_time: 0, exp_samples: [{labels: '{}', value: 0.3}]}, {expr: '0/0', eval_time: 0, exp_samples: [{labels: '{}', value: .nan}]}]}]\n"
	if _, err := testRuleFile(t, "fuzzy_compare: true\n"+text, ruletest.Options{}); err != nil {
		t.Error(err)
	}
	if _, err := testRuleFile(t, text, ruletest.Options{}); err == nil || strings.Contains(err.Error(), "NaN") {
		t.Errorf("error = %v, want one about 0.3", err)
	}
}

func TestRuleTestsFailures(t *testing.T) {
	alert := func(check string) string {
		return "rule_files: [rules.yml]\ntests:\n  - interval: 1m\n    input_series: [{series: 'up{job=\"api\"}', values: '0x9'}]\n    alert_rule_test:\n      - " + check + "\n"
	}
	expr := func(check string) string {
		return "tests:\n  - input_series: [{series: up, values: '3x9'}]\n    " + check + "\n"
	}
	for name, tt := range map[string]struct {
		text string
		want []string
	}{
		"not firing": {
			alert("{eval_time: 1m, alertname: Down, exp_alerts: [{exp_labels: {job: api}}]}"),
			[]string{`test.yml:6:9: test "#1": alert "Down" at 1m`, `expected, not firing: {alertname="Down", job="api"}, annotations: {}`},
		},
		"not expected": {
			alert("{eval_time: 1m, alertname: JobDown}"),
			[]string{`firing, not expected: {alertname="JobDown", job="api"}, annotations: {}`},
		},
		"annotation":      {alert("{eval_time: 1m, alertname: JobDown, exp_alerts: [{exp_labels: {job: api}, exp_annotations: {a: b}}]}"), []string{`annotations: {a="b"}`, `annotations: {}`}},
		"twice":           {alert("{eval_time: 1m, alertname: JobDown, exp_alerts: [{exp_labels: {job: api}}, {exp_labels: {job: api}}]}"), []string{"expected, not firing"}},
		"unknown alert":   {alert("{eval_time: 1m, alertname: Dwon}"), []string{`no alert "Dwon" in rule_files`}},
		"unknown group":   {alert("{eval_time: 1m, groupname: jobs, alertname: Down}"), []string{`the group "jobs" has no alert "Down" in rule_files`}},
		"value":           {expr("promql_expr_test: [{expr: up, eval_time: 1m, exp_samples: [{labels: up, value: 4}]}]"), []string{`"up" at 1m`, `expected, not given: {__name__="up"} 4`, `given, not expected: {__name__="up"} 3`}},
		"invalid query":   {expr("promql_expr_test: [{expr: 'up default 1', eval_time: 1m}]"), []string{"test.yml:3:31", "parse error"}},
		"early start":     {expr("start_timestamp: 0\n    metricsql_expr_test: [{expr: up, eval_time: 1m}]"), []string{"must not be before 1970-01-02"}},
		"future":          {expr("start_timestamp: 2200-01-01T00:00:00Z\n    metricsql_expr_test: [{expr: up, eval_time: 1m}]"), []string{"does not store samples of the future"}},
		"histogram":       {"tests: [{input_series: [{series: a, values: '{{count:1}}'}], metricsql_expr_test: [{expr: a, eval_time: 1m}]}]", []string{"native histograms cannot be used with VictoriaMetrics"}},
		"repeated series": {"tests: [{input_series: [{series: 'a{b=\"c\"}', values: '1'}, {series: 'a{b=\"c\"}', values: '2'}], promql_expr_test: [{expr: a, eval_time: 0}]}]", []string{"test.yml:1:"}},
		"unknown order":   {"rule_files: [rules.yml]\ngroup_eval_order: [nope]\ntests: [{}]", []string{`unknown group "nope" in group_eval_order`}},
		"no rule file":    {"rule_files: [missing.yml]\ntests: [{}]", []string{"invalid rule_files", "missing.yml"}},
		"unknown field":   {"tests: [{inputs: []}]", []string{"inputs"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := testRuleFile(t, tt.text, ruletest.Options{})
			if err == nil {
				t.Fatal("no error")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v\nwant %q", err, want)
				}
			}
		})
	}
}

// A rule that fails stops its test, not the others.
func TestRuleTestsRuleError(t *testing.T) {
	const rules = "groups: [{name: g, rules: [{record: r, expr: 'a * on(x) b'}]}]\n"
	const text = `rule_files: [many.yml]
tests:
  - name: many
    interval: 1m
    input_series: [{series: 'a{x="1",y="1"}', values: '1x3'}, {series: 'b{x="1",y="1"}', values: '1x3'}, {series: 'b{x="1",y="2"}', values: '1x3'}]
    promql_expr_test: [{expr: r, eval_time: 1m}]
  - name: wrong
    promql_expr_test: [{expr: vector(1), eval_time: 1m}]
`
	count, err := testRuleFile(t, text, ruletest.Options{}, "many.yml", rules)
	if count != 2 || err == nil || !strings.Contains(err.Error(), `group "g": rule "r" failed at 0s`) || strings.Count(err.Error(), "failed at") != 1 || !strings.Contains(err.Error(), `test "wrong": "vector(1)" at 1m`) {
		t.Errorf("Run() = %d, %v", count, err)
	}
}

// Rules of vmalert in a file of promtool: the error tells how to choose the language.
func TestRuleTestsLanguageHint(t *testing.T) {
	_, err := testRuleFile(t, "rule_files: [vm.yml]\ntests: [{}]", ruletest.Options{}, "vm.yml", "groups: [{name: g, rules: [{record: r, expr: 'a default 1'}]}]")
	if err == nil || !strings.Contains(err.Error(), "--config") || !strings.Contains(err.Error(), "PromQL") {
		t.Errorf("error = %v", err)
	}
}

func TestRuleTestsStop(t *testing.T) {
	dir := writeTree(t, map[string]string{"test.yml": "tests: [{input_series: [{series: a, values: '1x9'}], metricsql_expr_test: [{expr: a, eval_time: 90000h}]}]"})
	t.Setenv("TMPDIR", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := ruletest.Run(ctx, filepath.Join(dir, "test.yml"), ruletest.Options{}); err == nil {
		t.Error("no error")
	}
	if left, _ := filepath.Glob(filepath.Join(os.TempDir(), "bealerted-test-rules-*")); len(left) > 0 {
		t.Errorf("directories left: %v", left)
	}
}

func TestCLIRuleTests(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"rules.yml": testedRules, "good.yml": promtoolTest,
		"bad.yml": "tests: [{name: x, promql_expr_test: [{expr: vector(1), eval_time: 0}]}]",
		"c.yml":   "datasources: [{name: p, type: prometheus, url: 'http://p'}]",
	})
	good, bad := filepath.Join(dir, "good.yml"), filepath.Join(dir, "bad.yml")
	for name, tt := range map[string]struct {
		args        []string
		code        int
		out, errors string
	}{
		"overlap":       {[]string{filepath.Join(dir, "g*.yml"), good}, 0, good + ": passed, tests: 2\n", ""},
		"passed":        {[]string{good}, 0, good + ": passed, tests: 2\n", ""},
		"configuration": {[]string{"--config", filepath.Join(dir, "c.yml"), good}, 0, good + ": passed, tests: 2\n", ""},
		"one failure":   {[]string{bad, good}, 1, good + ": passed, tests: 2\n", "given, not expected: {} 1"},
		"chosen":        {[]string{"--run", "job", good}, 0, good + ": passed, tests: 1\n", ""},
		"none":          {[]string{"--run", "zzz", good}, 1, "", "no test has a name that matches"},
		"no file":       {nil, 2, "", "Usage"},
		"missing":       {[]string{filepath.Join(dir, "zzz.yml")}, 1, "", "zzz.yml"},
		"pattern":       {[]string{"--run", "(", good}, 2, "", "run"},
		"no config":     {[]string{"--config", filepath.Join(dir, "zzz.yml"), good}, 1, "", "zzz.yml"},
	} {
		t.Run(name, func(t *testing.T) {
			var output, errors bytes.Buffer
			code := runProgram(context.Background(), append([]string{"test-rules"}, tt.args...), "", &output, &errors)
			stdout, stderr := output.String(), errors.String()
			if code != tt.code || tt.out != "" && stdout != tt.out || !strings.Contains(stderr, tt.errors) || tt.errors == "" && stderr != "" {
				t.Errorf("code = %d, stdout = %s, stderr = %s", code, stdout, stderr)
			}
		})
	}
}
