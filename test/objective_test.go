package test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/ruletest"
	"github.com/bealerted/bealerted/internal/service"
)

const objectivesPath = "/api/bealerted/v1/objectives"

// objectiveFile is a small file, whose parts can be replaced.
const objectiveFile = `version: prometheus/v1
service: shop
labels: {team: web}
slos:
  - name: orders
    objective: 99.9
    description: Orders that work
    sli:
      events:
        error_query: sum(rate(orders_total{code="500"}[{{.window}}]))
        total_query: sum(rate(orders_total[{{ .window }}]))
    alerting:
      name: OrdersFail
      page_alert: {labels: {severity: page}}
`

var (
	spaces     = regexp.MustCompile(`\s+`)
	numbers    = regexp.MustCompile(`\d+\.\d{9,}`)
	averages   = regexp.MustCompile(`^sum_over_time\((.*)\) / ignoring \(sloth_window\) count_over_time\(.*\)$`)
	joins      = regexp.MustCompile(` / on\(sloth_id, sloth_slo, sloth_service\) group_left slo:error_budget:ratio\{[^}]*\}`)
	difference = regexp.MustCompile(`^vector\(1-(.*)\)$`)
)

func rounded(text string) string {
	f, _ := strconv.ParseFloat(text, 64)
	f, _ = strconv.ParseFloat(strconv.FormatFloat(f, 'g', 12, 64), 64)
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// asOurs changes a rule of Sloth where bealerted is different on purpose.
func asOurs(r *rules.Rule, budget string) string {
	expr := numbers.ReplaceAllStringFunc(strings.TrimSpace(spaces.ReplaceAllString(r.Expr, " ")), rounded)
	if m := difference.FindStringSubmatch(expr); m != nil {
		f, _ := strconv.ParseFloat(m[1], 64)
		return "vector(" + rounded(fmt.Sprint(1-f)) + ")"
	}
	if m := averages.FindStringSubmatch(expr); m != nil {
		return "avg without (sloth_window) (avg_over_time(" + m[1] + "))"
	}
	if strings.HasPrefix(r.Record, "slo:sli_error:") {
		if before, after, ok := strings.Cut(expr, " / "); ok {
			return before + " / (" + after + " > 0)"
		}
		return expr + " > -Inf"
	}
	return joins.ReplaceAllString(expr, " / "+budget)
}

// The files of test/sloth were written by Sloth from the same objectives.
func TestObjectivesLikeSloth(t *testing.T) {
	data, err := os.ReadFile("sloth/objectives.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, period := range []string{"30d", "28d"} {
		ours, err := rules.Parse("ours", []byte(strings.Replace(string(data), "slos:", "period: "+period+"\nslos:", 1)), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		written, err := os.ReadFile("sloth/rules-" + period + ".yml")
		if err != nil {
			t.Fatal(err)
		}
		theirs, err := rules.Parse("theirs", written, nil, nil)
		if err != nil || len(theirs) != len(ours) {
			t.Fatalf("%s: %d groups, want %d: %v", period, len(ours), len(theirs), err)
		}
		for i, group := range theirs {
			if ours[i].Name != group.Name || len(ours[i].Rules) != len(group.Rules) {
				t.Fatalf("%s: group %s with %d rules, want %s with %d", period, ours[i].Name, len(ours[i].Rules), group.Name, len(group.Rules))
			}
			budget := map[bool]string{true: "0.05", false: "0.001"}[strings.HasSuffix(group.Name, "-raw")]
			for j, want := range group.Rules {
				got := ours[i].Rules[j]
				for _, labels := range []map[string]string{got.Labels, want.Labels} {
					delete(labels, "sloth_mode")
					delete(labels, "sloth_version")
				}
				delete(want.Annotations, "x") // Sloth reads YAML 1.1, where y is true.
				delete(got.Annotations, "x")
				if got.Name() != want.Name() || !maps.Equal(got.Labels, want.Labels) || !maps.Equal(got.Annotations, want.Annotations) {
					t.Errorf("%s: %+v, want %+v", period, got, want)
				}
				if expr := spaces.ReplaceAllString(got.Expr, " "); expr != asOurs(&want, budget) {
					t.Errorf("%s: %s:\n%s\nwant\n%s", period, got.Name(), expr, asOurs(&want, budget))
				}
			}
		}
	}
}

func TestObjectiveSettings(t *testing.T) {
	groups, err := rules.Parse("f", []byte("groups: [{name: g, rules: [{alert: A, expr: up}]}]\n---\ndatasource: m\ninterval: 2m\n"+objectiveFile+"---\n"+strings.Replace(objectiveFile, "service: shop", "service: bank", 1)), nil, nil)
	if err != nil || len(groups) != 7 {
		t.Fatalf("%d groups, %v", len(groups), err)
	}
	if groups[0].Objective != nil {
		t.Error("an ordinary group has an objective")
	}
	g := groups[1]
	if o := g.Objective; g.Datasource != "m" || g.Interval != 2*time.Minute || o.ID != "shop-orders" || o.Target != 99.9 || o.Period != 30*24*time.Hour || o.Labels["team"] != "web" || o.Description != "Orders that work" {
		t.Errorf("group = %+v, objective = %+v", g, o)
	}
	if groups[4].Objective.ID != "bank-orders" || groups[4].Interval != 0 {
		t.Errorf("second document: %+v", groups[4])
	}
	// One alert, or none.
	for change, want := range map[string]int{"page_alert: {disable: true}": 3, "page_alert: {disable: true}\n      ticket_alert: {disable: true}": 2} {
		groups, err := rules.Parse("f", []byte(strings.Replace(objectiveFile, "page_alert: {labels: {severity: page}}", change, 1)), nil, nil)
		if err != nil || len(groups) != want || want == 3 && len(groups[2].Rules) != 1 {
			t.Errorf("%s: %d groups, %v", change, len(groups), err)
		}
	}
}

func TestObjectiveErrors(t *testing.T) {
	for name, c := range map[string]struct{ old, new, want string }{
		"version":             {"prometheus/v1", "prometheus/v2", `f:1:10: unsupported version "prometheus/v2" of the objectives, want prometheus/v1`},
		"no version":          {"version: prometheus/v1\n", "", "version is required"},
		"no service":          {"service: shop\n", "", "service is required"},
		"empty service":       {"service: shop", "service: ''", "f:2:10: service is required"},
		"service":             {"service: shop", "service: 'my shop'", `invalid service "my shop"`},
		"no name":             {"name: orders\n    objective", "objective", "name is required"},
		"name":                {"name: orders", "name: orders-", `invalid name "orders-"`},
		"period":              {"service: shop", "service: shop\nperiod: 7d", "period must be 30d or 28d"},
		"interval":            {"service: shop", "service: shop\ninterval: -1m", "interval must not be negative"},
		"unknown field":       {"service: shop", "service: shop\nowner: x", `unknown field "owner" in objectives`},
		"unknown field below": {"objective: 99.9", "objective: 99.9\n    window: 1h", `unknown field "window" in objective`},
		"no objective":        {"    objective: 99.9\n", "", `objective "orders": objective is required`},
		"objective of 100":    {"99.9", "100", "at 100, there is no error budget"},
		"objective of 0":      {"99.9", "0", "above 0 and below 100"},
		"not a number":        {"99.9", ".nan", "above 0 and below 100"},
		"text":                {"99.9", "high", `invalid value for "objective"`},
		"reserved label":      {"team: web", "sloth_id: x", `the label "sloth_id" is reserved`},
		"reserved alert":      {"severity: page", "sloth_severity: x", `the label "sloth_severity" is reserved`},
		"template":            {"severity: page", "severity: '{{ .No '", "invalid template in label"},
		"no window":           {"[{{.window}}]", "[5m]", "error_query must have {{.window}}"},
		"other variable":      {"{{.window}}", "{{.range}}", "only {{.window}} is known"},
		"broken variable":     {"{{.window}}", "{{.window", "invalid error_query"},
		"query":               {"sum(rate(orders_total[", "sum(rate(orders_total)[", "invalid total_query"},
		"same queries":        {`{code="500"}`, "", "error_query and total_query are the same"},
		"no query":            {"        total_query: sum(rate(orders_total[{{ .window }}]))\n", "", "total_query is required"},
		"no sli":              {"sli:\n      events:\n", "sli: \n    labels:\n", "sli is required"},
		"two kinds":           {"      events:", "      raw: {error_ratio_query: 'a[{{.window}}]'}\n      events:", "sli must have either events or raw"},
		"plugin":              {"service: shop", "service: shop\nslo_plugins: {chain: []}", "the plugins of Sloth are not supported"},
		"plugin of the sli":   {"      events:", "      plugin: {id: x}\n      events:", "the plugins of Sloth are not supported"},
		"no name of alert":    {"      name: OrdersFail\n", "", "alerting.name is required"},
		"never fires":         {"99.9", "80", "with an objective of 80, page_alert can never fire"},
		"twice":               {"slos:", "slos:\n  - &a {name: orders, objective: 99, sli: {raw: {error_ratio_query: 'sum(rate(a[{{.window}}]))'}}, alerting: {name: X}}", `the objective "shop-orders" is defined twice`},
		"no list":             {objectiveFile[strings.Index(objectiveFile, "slos:"):], "slos: []", "slos must have at least one objective"},
		"source":              {"service: shop", "service: shop\ndatasource: [a]", `invalid value for "datasource"`},
	} {
		text := strings.Replace(objectiveFile, c.old, c.new, 1)
		if text == objectiveFile {
			t.Fatalf("%s: nothing changes", name)
		}
		if _, err := rules.Parse("f", []byte(text), nil, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", name, err, c.want)
		}
	}
	// An objective so low that only the quick condition is impossible is accepted.
	if _, err := rules.Parse("f", []byte(strings.Replace(objectiveFile, "99.9", "90", 1)), nil, nil); err != nil {
		t.Error(err)
	}
	// Logs have no objective, nor do the objects of Kubernetes.
	loki, err := config.Parse("c", []byte("datasources: [{name: l, type: loki, url: 'http://a'}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rules.Parse("f", []byte(objectiveFile), loki.Resolve, nil); err == nil || !strings.Contains(err.Error(), "no data source") {
		t.Errorf("logs: %v", err)
	}
	if _, err := rules.ParseObject("o", []byte(objectiveFile), nil, nil); err == nil || !strings.Contains(err.Error(), `unknown field "slos"`) {
		t.Errorf("object: %v", err)
	}
	// Two files with the same objective would write the same series.
	dir := writeTree(t, map[string]string{"a.yml": objectiveFile, "b.yml": objectiveFile})
	if _, err := rules.Load(nil, nil, filepath.Join(dir, "*.yml")); err == nil || !strings.Contains(err.Error(), `b.yml: the objective "shop-orders" is also in `) {
		t.Errorf("two files: %v", err)
	}
	if _, err := rules.Parse("f", []byte(strings.Replace(objectiveFile, "service: shop", "service: shop\nslo_plugins: {}", 1)), nil, nil); !errors.Is(err, rules.ErrObjectivePlugin) {
		t.Errorf("plugin: %v", err)
	}
}

// The real engines evaluate the rules, as in the unit tests of the users.
func TestObjectiveRulesFire(t *testing.T) {
	file := objectiveFile + `
  - name: probes
    objective: 90
    sli: {raw: {error_ratio_query: 'sum(rate(probes_failed_total[{{.window}}])) / sum(rate(probes_total[{{.window}}]))'}}
    alerting: {name: Probes, page_alert: {disable: true}}
`
	const window = `sloth_id="shop-orders",sloth_service="shop",sloth_slo="orders",team="web"`
	// 2 errors for 100 orders: 20 times the budget. The probes stop after 30 minutes, then rate is 0/0.
	text := `rule_files: [rules.yml]
evaluation_interval: 1m
tests:
  - interval: 1m
    input_series:
      - {series: 'orders_total{code="200"}', values: '0+98x180'}
      - {series: 'orders_total{code="500"}', values: '0+2x180'}
      - {series: 'probes_total', values: '0+10x30 300x150'}
      - {series: 'probes_failed_total', values: '0+1x30 30x150'}
    alert_rule_test:
      - eval_time: 2h
        alertname: OrdersFail
        exp_alerts:
          - exp_labels: {severity: page, team: web, sloth_severity: page, sloth_id: shop-orders, sloth_service: shop, sloth_slo: orders}
            exp_annotations: {title: "(page) shop orders SLO error budget burn rate is too fast.", summary: "shop orders SLO error budget burn rate is over expected."}
          - exp_labels: {team: web, sloth_severity: ticket, sloth_id: shop-orders, sloth_service: shop, sloth_slo: orders}
            exp_annotations: {title: "(ticket) shop orders SLO error budget burn rate is too fast.", summary: "shop orders SLO error budget burn rate is over expected."}
      - {eval_time: 2h, alertname: Probes, exp_alerts: []}
    promql_expr_test:
      - {expr: 'round(slo:current_burn_rate:ratio{sloth_id="shop-orders"}, 0.001)', eval_time: 2h, exp_samples: [{labels: '{WINDOW,sloth_window="5m"}', value: 20}]}
      - {expr: 'round(slo:period_error_budget_remaining:ratio{sloth_id="shop-orders"}, 0.001)', eval_time: 2h, exp_samples: [{labels: '{WINDOW,sloth_window="30d"}', value: -19}]}
      - {expr: 'round(slo:period_error_budget_remaining:ratio{sloth_id="shop-probes"}, 0.001)', eval_time: 2h, exp_samples: [{labels: '{sloth_id="shop-probes",sloth_service="shop",sloth_slo="probes",team="web",sloth_window="30d"}', value: 0}]}
      - {expr: 'slo:sli_error:ratio_rate5m{sloth_id="shop-probes"}', eval_time: 2h, exp_samples: []}
`
	text = strings.ReplaceAll(text, "WINDOW", window)
	if _, err := testRuleFile(t, text, ruletest.Options{}, "rules.yml", file); err != nil {
		t.Error(err)
	}
}

type apiObjective struct {
	ID, Service, Name, Unknown, Datasource string
	Objective, Period                      float64
	Alerts                                 []struct{ Name, Severity, State string }
	Budgets                                []struct {
		Labels              map[string]string
		Remaining, Measured float64
		BurnRate            *float64
	}
}

func (r *running) objectives() []apiObjective {
	r.t.Helper()
	var answer struct{ Objectives []apiObjective }
	if status, body := r.request("GET", objectivesPath); status != 200 {
		r.t.Fatalf("status %d: %s", status, body)
	} else if err := json.Unmarshal([]byte(body), &answer); err != nil {
		r.t.Fatal(err)
	}
	return answer.Objectives
}

// budgetServer answers to the queries of the rules and of the budgets.
type budgetServer struct {
	*httptest.Server
	remaining, ratio atomic.Pointer[string]
	broken           atomic.Bool
	asked            atomic.Int32
}

func newBudgetServer(t *testing.T) *budgetServer {
	s := &budgetServer{}
	none := ""
	s.remaining.Store(&none)
	s.ratio.Store(&none)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/w" {
			return
		}
		sample := func(labels, value string) string {
			return `{"metric":{` + labels + `},"value":[1,"` + value + `"]}`
		}
		id := `"sloth_id":"shop-orders","sloth_service":"shop","sloth_slo":"orders","team":"web"`
		var result []string
		remaining := *s.remaining.Load()
		switch query := r.FormValue("query"); {
		case strings.HasPrefix(query, "slo:period_error_budget_remaining:ratio{sloth_id=~"):
			s.asked.Add(1)
			if s.broken.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"status":"error","error":"s3cret"}`)
				return
			}
			for i, value := range strings.Fields(remaining) {
				result = append(result, sample(id+`,"__name__":"a","sloth_window":"30d","region":"`+strconv.Itoa(i)+`"`, value), sample(`"sloth_id":"other"`, "1"))
			}
		case strings.HasPrefix(query, "slo:current_burn_rate:ratio{sloth_id=~") && remaining != "":
			result = append(result, sample(id+`,"__name__":"b","sloth_window":"5m","region":"0"`, "2.5"))
		case strings.HasPrefix(query, "count_over_time("):
			result = append(result, sample(id+`,"sloth_window":"5m","region":"0"`, "12960000"), sample(id+`,"sloth_window":"5m","region":"1"`, "1e12"))
		case strings.Contains(query, "[5m]") && strings.Contains(query, "orders_total") && *s.ratio.Load() != "":
			result = append(result, sample("", *s.ratio.Load()))
		case strings.HasPrefix(query, "(\n"):
			result = append(result, sample(id, "1"))
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[`+strings.Join(result, ",")+`]}}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestObjectivesHTTP(t *testing.T) {
	m := newBudgetServer(t)
	conf := source(m.URL) + "remote_write: [{name: w, url: '" + m.URL + "/w'}]\n"
	r := startService(t, conf, map[string]string{"r.yml": objectiveFile})
	wait := func(what string, matches func(o apiObjective) bool) apiObjective {
		t.Helper()
		var last apiObjective
		waitFor(t, what, func() bool {
			list := r.objectives()
			if len(list) != 1 {
				t.Fatalf("objectives = %+v", list)
			}
			last = list[0]
			return matches(last)
		})
		return last
	}
	because := func(reason string) func(o apiObjective) bool {
		return func(o apiObjective) bool { return len(o.Budgets) == 0 && strings.Contains(o.Unknown, reason) }
	}
	wait("nothing found", because("the queries find nothing in the last 5 minutes"))
	value := func(text string) *string { return &text }
	m.ratio.Store(value("0.001"))
	wait("nothing read", because("check that remote_write writes to the same storage"))
	m.remaining.Store(value("0.25 -1.5 NaN"))
	o := wait("budgets", func(o apiObjective) bool { return len(o.Budgets) == 2 })
	if o.ID != "shop-orders" || o.Objective != 99.9 || o.Period != 30*86400 || o.Datasource != "m" || o.Unknown != "" {
		t.Errorf("objective = %+v", o)
	}
	first, second := o.Budgets[0], o.Budgets[1]
	if first.Remaining != 0.25 || first.BurnRate == nil || *first.BurnRate != 2.5 || first.Measured != 0.25 || !maps.Equal(first.Labels, labels{"region": "0"}) {
		t.Errorf("first budget = %+v", first)
	}
	if second.Remaining != -1.5 || second.BurnRate != nil || second.Measured != 1 {
		t.Errorf("second budget = %+v", second)
	}
	wait("alerts", func(o apiObjective) bool {
		return len(o.Alerts) == 2 && o.Alerts[0].Severity == "page" && o.Alerts[0].State == "firing" && o.Alerts[1].Severity == "ticket"
	})
	if status, body := r.request("GET", "/api/bealerted/v1/status"); status != 200 || !strings.Contains(body, `"objectives":true`) {
		t.Errorf("status %d: %s", status, body)
	}
	// An outage never leaves the last values, and its error is only in the logs.
	m.broken.Store(true)
	if o := wait("outage", because("the data source m does not give the values, see the logs")); strings.Contains(o.Unknown, "s3cret") {
		t.Errorf("the error is shown: %s", o.Unknown)
	}
	waitFor(t, "logs", func() bool { return strings.Contains(r.logs.String(), "the error budgets cannot be read") })
	m.broken.Store(false)
	wait("recovery", func(o apiObjective) bool { return len(o.Budgets) == 2 })

	// A reload changes the objectives at once, and the feature only hides the page.
	r.write("r.yml", strings.Replace(objectiveFile, "99.9", "99", 1))
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Fatalf("reload: %s", body)
	}
	if list := r.objectives(); list[0].Objective != 99 {
		t.Errorf("after the reload: %+v", list)
	}
	r.write("bealerted.conf", conf+"features: {objectives: false}\n")
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Fatalf("reload: %s", body)
	}
	if status, _ := r.request("GET", objectivesPath); status != 404 {
		t.Errorf("disabled: status %d", status)
	}
	if _, body := r.request("GET", "/api/v1/rules"); !strings.Contains(body, "sloth-slo-alerts-shop-orders") {
		t.Error("without the page, the rules must remain")
	}
}

func TestObjectivesNeedRemoteWrite(t *testing.T) {
	dir := writeTree(t, map[string]string{"r.yml": objectiveFile, "c.conf": source("http://127.0.0.1:1")})
	_, err := service.New(service.Options{Config: filepath.Join(dir, "c.conf"), Rules: []string{filepath.Join(dir, "r.yml")}}, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "objectives require remote_write") {
		t.Errorf("error = %v", err)
	}
}

func TestObjectivesTool(t *testing.T) {
	dir := writeTree(t, map[string]string{"o.yml": "interval: 90s\n" + objectiveFile, "r.yml": oneRule, "bad.yml": "version: prometheus/v1\n"})
	path := func(name string) string { return filepath.Join(dir, name) }
	code, out, stderr := baTool("objective-rules", path("o.yml"), path("r.yml"))
	if code != 0 || stderr != "" {
		t.Fatalf("code %d: %s", code, stderr)
	}
	// What it writes gives the same rules again.
	got, err := rules.Parse("out", []byte(out), nil, nil)
	want, _ := rules.Parse("o", []byte("interval: 90s\n"+objectiveFile), nil, nil)
	if err != nil || len(got) != 3 {
		t.Fatalf("%d groups, %v:\n%s", len(got), err, out)
	}
	for i := range want {
		if got[i].Name != want[i].Name || got[i].Interval != 90*time.Second || !slices.EqualFunc(got[i].Rules, want[i].Rules, func(a, b rules.Rule) bool {
			return a.Name() == b.Name() && a.Expr == b.Expr && maps.Equal(a.Labels, b.Labels) && maps.Equal(a.Annotations, b.Annotations)
		}) {
			t.Errorf("group %+v, want %+v", got[i], want[i])
		}
	}
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{path("r.yml")}, 1, "no objective"},
		{[]string{path("bad.yml")}, 1, "service is required"},
		{[]string{path("none.yml")}, 1, "none.yml"},
		{nil, 2, "Usage"},
		{[]string{"--no"}, 2, "Usage"},
	} {
		if code, _, stderr := baTool(append([]string{"objective-rules"}, c.args...)...); code != c.code || !strings.Contains(stderr, c.want) {
			t.Errorf("%v: code %d: %s", c.args, code, stderr)
		}
	}
	// The alerts of the objectives are not weak rules, and those next to them are still at their place.
	code, checks, stderr := lintRules(t, map[string]string{"a.yml": objectiveFile + "---\ngroups: [{name: g, rules: [{alert: A, expr: up == 0}]}]\n---\n" + strings.Replace(objectiveFile, "shop", "bank", 1)}, "a.yml")
	if code != 1 || strings.Join(checks, " ") != "for level description" {
		t.Errorf("lint: code %d: %v: %s", code, checks, stderr)
	}
}

func TestIntegrationObjectives(t *testing.T) {
	for kind, variable := range map[datasource.Type]string{datasource.VictoriaMetrics: "BEALERTED_TEST_VICTORIAMETRICS_URL", datasource.Prometheus: "BEALERTED_TEST_PROMETHEUS_URL"} {
		t.Run(string(kind), func(t *testing.T) {
			address := serverURL(t, variable)
			name := fmt.Sprintf("orders_%d", time.Now().UnixNano())
			var series []remotewrite.Series
			for _, code := range []string{"200", "500", "quiet"} {
				one := remotewrite.Series{Labels: labels{"__name__": name, "code": code}}
				for i := range 60 {
					value := map[string]float64{"200": 9995, "500": 5, "quiet": 0}[code] * float64(i)
					one.Samples = append(one.Samples, remotewrite.Sample{Time: time.Now().Add(time.Duration(i-59) * 10 * time.Second), Value: value})
				}
				series = append(series, one)
			}
			if err := newWriter(t, slog.New(slog.DiscardHandler), address+"/api/v1/write").Push(t.Context(), series); err != nil {
				t.Fatal(err)
			}
			service := strings.ReplaceAll(name, "_", "-")
			file := strings.NewReplacer("orders_total", name, "service: shop", "service: "+service).Replace(objectiveFile) + `
  - name: quiet
    objective: 99
    sli: {raw: {error_ratio_query: 'sum(rate(` + name + `{code="quiet"}[{{.window}}])) / sum(rate(` + name + `{code="quiet"}[{{.window}}]))'}}
    alerting: {name: Quiet}
`
			// Two instances with their own labels, as for a high availability.
			var all []*running
			for _, replica := range []string{"a", "b"} {
				all = append(all, startService(t, "evaluation_interval: 1s\nexternal_labels: {replica: "+replica+"}\ndatasources: [{name: m, type: "+string(kind)+", url: '"+address+"'}]\nremote_write: [{name: w, url: '"+address+"/api/v1/write'}]\n", map[string]string{"r.yml": file}))
			}
			for _, r := range all {
				// Each rule reads what the previous one wrote, a few seconds later in VictoriaMetrics.
				var list []apiObjective
				for range 120 {
					if list = r.objectives(); len(list[0].Budgets) == 2 && list[0].Budgets[0].BurnRate != nil {
						break
					}
					time.Sleep(500 * time.Millisecond)
				}
				if len(list[0].Budgets) != 2 {
					t.Fatalf("budgets of %+v", list[0])
				}
				for _, b := range list[0].Budgets {
					if b.Remaining < 0.45 || b.Remaining > 0.55 || b.Measured <= 0 || b.Measured > 0.01 {
						t.Errorf("budget = %+v", b)
					}
				}
				if len(list[1].Budgets) != 0 || !strings.Contains(list[1].Unknown, "find nothing") {
					t.Errorf("without traffic: %+v", list[1])
				}
				_, body := r.request("GET", "/api/v1/rules")
				if strings.Contains(body, `"health":"err"`) {
					t.Errorf("a rule fails: %s", body)
				}
			}
		})
	}
}
