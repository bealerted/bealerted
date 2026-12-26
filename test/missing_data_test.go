package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
)

// needsOf writes the needs such as "a | b, c[1h0m0s]": a or b is needed, and c.
func needsOf(t *testing.T, language query.Language, expr string) string {
	t.Helper()
	needs, err := language.Needs(expr)
	if err != nil {
		t.Errorf("%s: %v", expr, err)
	}
	var all []string
	for _, need := range needs {
		var some []string
		for _, s := range need {
			text := s.Selector
			if s.Window > 0 {
				text += "[" + s.Window.String() + "]"
			}
			some = append(some, text)
		}
		all = append(all, strings.Join(some, " | "))
	}
	return strings.Join(all, ", ")
}

func TestMissingDataNeeds(t *testing.T) {
	both := map[string]string{
		"up == 0":                              "up",
		`up{job="a"} == 0`:                     `up{job="a"}`,
		"1":                                    "",
		"vector(1)":                            "",
		"time() - max(last_run) > 3600":        "last_run",
		"rate(a[5m]) / rate(b[10m]) > 0.1":     "a[5m0s], b[10m0s]",
		"sum by (x) (rate(a[5m] offset 1d))":   "a[5m0s]",
		"max_over_time(rate(a[5m])[1h:1m])":    "a[1h5m0s]",
		"a and b":                              "a, b",
		"a or b":                               "a | b",
		"a or b or c":                          "a | b | c",
		"(a + b) or c":                         "a | c, b | c",
		"a or vector(0)":                       "",
		"a unless b":                           "a",
		"absent(a)":                            "",
		"absent_over_time(a[5m])":              "",
		"b and absent(a)":                      "b",
		"topk(3, a)":                           "a",
		"histogram_quantile(0.9, rate(a[5m]))": "a[5m0s]",
		"-a > 1":                               "a",
		"ALERTS":                               "",
		`b * on() group_left ALERTS{alertname="x"}`: "b",
	}
	only := map[query.Language]map[string]string{
		query.PromQL: {
			"a @ start() > 1":           "a",
			`{__name__="ALERTS",x="y"}`: "",
			"a + fill(0) b":             "a | b",
			"a + fill_right(0) b":       "a",
			"info(a, {b=\"c\"})":        "a",
		},
		query.MetricsQL: {
			"a default 0":                          "",
			"a default b":                          "a | b",
			"a ifnot b":                            "a",
			"a if b":                               "a, b",
			"union(a, b)":                          "a | b",
			"(a, b)":                               "a | b",
			"rate(a)":                              "a",
			"WITH (x = a{b=\"c\"}) x / sum(x) > 1": `a{b="c"}, a{b="c"}`,
			`{job="a" or job="b"} > 1`:             `{job="a" or job="b"}`,
			"a + fill_left(0) b":                   "b",
			"alias(a, \"x\")":                      "a",
		},
		query.LogsQL: {"error | stats count() as n | filter n:>5": ""},
	}
	for _, language := range []query.Language{query.PromQL, query.MetricsQL} {
		for expr, want := range both {
			if got := needsOf(t, language, expr); got != want {
				t.Errorf("%s: %s needs %q, want %q", language, expr, got, want)
			}
		}
	}
	for language, list := range only {
		for expr, want := range list {
			if got := needsOf(t, language, expr); got != want {
				t.Errorf("%s: %s needs %q, want %q", language, expr, got, want)
			}
		}
	}
	// An expression with too many combinations is not checked, rather than being slow.
	many := "(" + strings.Repeat("a + ", 40) + "a)"
	if got := needsOf(t, query.PromQL, many+" or "+many); got != "" {
		t.Errorf("needs = %s", got)
	}
	if _, err := query.PromQL.Needs("sum("); err == nil {
		t.Error("an invalid expression has needs")
	}
}

func TestMissingDataQueries(t *testing.T) {
	for _, language := range []query.Language{query.PromQL, query.MetricsQL} {
		for expr, want := range map[string]string{
			"up": `count(last_over_time({__name__="up",job=~"x\\.y|z"}[900s]))`,
			// The code is not what makes the exporter.
			`a{job="b",code=~"5..",instance!="c"}`: `count(last_over_time({__name__="a",job="b",instance!="c"}[900s]))`,
			`{code="1"}`:                           `count(last_over_time({code="1",job=~"x\\.y|z"}[900s]))`,
		} {
			needs, err := language.Needs(expr)
			if err != nil {
				t.Fatal(err)
			}
			parts := func(q string) []string { // The parsers do not keep the same order.
				list := strings.Split(strings.TrimSuffix(strings.TrimPrefix(q, "count(last_over_time({"), "}[900s]))"), ",")
				slices.Sort(list)
				return list
			}
			got := needs[0][0].Exporter([]string{"x.y", "z"}, 15*time.Minute)
			if !slices.Equal(parts(got), parts(want)) {
				t.Errorf("%s: %s: %s, want %s", language, expr, got, want)
			}
			for _, q := range []string{got, needs[0][0].Now(), needs[0][0].Any(90 * time.Second), needs[0][0].Jobs(time.Hour)} {
				if err := language.Check(q); err != nil {
					t.Errorf("%s: %s: %v", language, q, err)
				}
			}
		}
	}
	needs, err := query.MetricsQL.Needs(`{__name__="a",x="1" or __name__="b",job="c"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := needs[0][0].Exporter([]string{"j"}, time.Minute); got != `count(last_over_time({__name__="a",job=~"j" or __name__="b",job="c"}[60s]))` || query.MetricsQL.Check(got) != nil {
		t.Error(got)
	}
}

// formerSeries answers to the queries of the checks as if a metric "a" had stopped at a time.
type formerSeries struct {
	mu sync.Mutex
	// now, exporter and before tell whether the series exist, whether their exporter still gives
	// the metric, and whether they existed.
	now, exporter, before bool
	err                   error
	partial               bool
	asked                 []string
}

func (p *formerSeries) Query(_ context.Context, q datasource.Query) (datasource.Result, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, q.Expr)
	found := p.now
	switch {
	case p.err != nil:
		return none, p.err
	case strings.HasPrefix(q.Expr, "count by"):
		found = p.before
	case strings.Contains(q.Expr, "job=~"):
		found = p.exporter
	}
	r := datasource.Result{Partial: p.partial}
	if found {
		r.Samples = []datasource.Sample{{Labels: labels{"job": "shop"}, Value: 1}}
	}
	return r, nil
}

func TestMissingData(t *testing.T) {
	logs := &safeBuffer{}
	p := &formerSeries{now: true, before: true, exporter: true}
	off, on := false, true
	group := func(ignore bool, more ...rules.Rule) *evaluation.Group {
		list := append([]rules.Rule{{Alert: "Errors", Expr: `rate(a{code="500"}[1h]) > 5`}, {Alert: "Off", Expr: "a > 1", MissingData: &off}, {Alert: "Constant", Expr: "vector(1)"}}, more...)
		g, err := evaluation.NewGroup("f", rules.Group{Name: "g", IgnoreMissingData: ignore, Rules: list}, evaluation.Options{Interval: time.Minute, MissingData: query.PromQL, DataQuerier: p}, nil, slog.New(slog.NewTextHandler(logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := group(false)
	now := evalTime
	check := func(what, want string, queries int) {
		t.Helper()
		p.asked = nil
		g.CheckData(t.Context(), now)
		now = now.Add(5 * time.Minute)
		status := g.Status().Rules
		if got := strings.Join(status[0].MissingData, " "); got != want || status[1].MissingData != nil || status[2].MissingData != nil {
			t.Errorf("%s: missing %q, want %q", what, got, want)
		}
		if len(p.asked) != queries {
			t.Errorf("%s: %d queries: %q", what, len(p.asked), p.asked)
		}
	}
	const gone = `a{code="500"}`
	if s := g.Status().Rules; !s[0].Checked || s[1].Checked || s[2].Checked {
		t.Errorf("rules = %+v", s)
	}
	check("all is there", "", 1)
	p.now = false
	check("the exporter still has the metric: no more errors", "", 4)
	check("the past is only asked once per hour", "", 3)
	p.exporter = false
	check("not twice yet", "", 3)
	check("twice", gone, 3)
	if !strings.Contains(p.asked[1], "[3600s]") || strings.Contains(logs.String(), "rule=Off") || strings.Count(logs.String(), "no longer finds data that it had") != 1 {
		t.Errorf("queries = %q, logs = %s", p.asked, logs)
	}
	// Nothing is known during an outage, so nothing changes.
	p.err = errors.New("connection refused")
	check("an outage", gone, 1)
	p.err, p.partial = nil, true
	check("a partial result", gone, 1)
	p.partial = false
	// The past is forgotten by the server, not by bealerted.
	p.before = false
	now = now.Add(30 * 24 * time.Hour)
	check("a month later", gone, 3)
	p.exporter = true
	check("the exporter is back", "", 3)
	if !strings.Contains(logs.String(), "finds its data again") {
		t.Errorf("logs = %s", logs)
	}

	// An outage of the server between two checks: they do not follow each other.
	p.before, p.exporter = true, false
	now = now.Add(2 * time.Hour)
	check("first", "", 4)
	p.err = errors.New("connection refused")
	check("outage", "", 1)
	p.err = nil
	check("first again", "", 3)
	check("second", gone, 3)
	p.now = true
	check("the series are back", "", 1)

	// What never existed is not missing.
	p.now, p.before = false, false
	for range 3 {
		now = now.Add(2 * time.Hour)
		check("never seen", "", 3)
	}

	// The setting of the group, that a rule can change. The same series are only asked once.
	g = group(true, rules.Rule{Alert: "On", Expr: "a", MissingData: &on}, rules.Rule{Alert: "Too", Expr: "a < 1", MissingData: &on})
	var checked []string
	for _, r := range g.Status().Rules {
		checked = append(checked, strconv.FormatBool(r.Checked))
	}
	if got := strings.Join(checked, " "); got != "false false false true true" {
		t.Errorf("checked = %s", got)
	}
	p.asked, p.now = nil, true
	if g.CheckData(t.Context(), now); len(p.asked) != 1 || p.asked[0] != "count(a)" {
		t.Errorf("queries = %q", p.asked)
	}
}

// A check starts by itself, on the server of the configuration, and a reload keeps what is known.
func TestMissingDataEngine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &formerSeries{now: true, before: true}
		simulateServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Tenant") != "one" || r.FormValue("extra") != "yes" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			list := ""
			if found, _ := p.Query(r.Context(), datasource.Query{Expr: r.FormValue("query")}); len(found.Samples) > 0 {
				list = `{"metric":{"job":"shop"},"value":[1,"1"]}`
			}
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[`+list+`]}}`)
		})
		load := func(more, expr string) (*config.Config, []rules.File) {
			c, err := config.Parse("c.yml", []byte("datasources: [{name: a, type: prometheus, url: 'http://a'}]\nfeatures: {datasource_checks: false"+more+"}\n"))
			if err != nil {
				t.Fatal(err)
			}
			return c, []rules.File{{Path: "r.yml", Groups: []rules.Group{{
				Name: "g", Datasource: "a", Interval: 1000 * time.Hour, Headers: []rules.Header{{Name: "X-Tenant", Value: "one"}}, Params: url.Values{"extra": {"yes"}},
				Rules: []rules.Rule{{Alert: "A", Expr: expr}},
			}}}}
		}
		logs := &safeBuffer{}
		c, files := load("", "a > 1")
		engine, err := evaluation.New(c, files, slog.New(slog.NewTextHandler(logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { engine.Run(ctx); close(done) }()
		missing := func(want bool) {
			t.Helper()
			synctest.Wait()
			if got := len(engine.Status().Groups[0].Rules[0].MissingData) > 0; got != want {
				t.Errorf("missing = %t, want %t: %s", got, want, logs)
			}
		}
		update := func(more, expr string) {
			t.Helper()
			c, files := load(more, expr)
			if err := engine.Update(ctx, c, files); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(6 * time.Minute)
		missing(false)
		if s := engine.Status().Sources[0]; s.Queries != 1 || len(p.asked) != 2 { // The rule is evaluated once.
			t.Errorf("%d queries of rules, asked %q", s.Queries, p.asked)
		}
		p.mu.Lock()
		p.now = false
		p.mu.Unlock()
		// A reload between the two checks changes nothing.
		time.Sleep(5 * time.Minute)
		missing(false)
		update("", "a > 1")
		time.Sleep(5 * time.Minute)
		missing(true)
		update("", "a > 1")
		missing(true)
		// Another expression, then without the feature.
		update("", "b > 1")
		missing(false)
		time.Sleep(11 * time.Minute)
		missing(true)
		update(", missing_data: false", "b > 1")
		missing(false)
		cancel()
		<-done
	})
}

func TestMissingDataRules(t *testing.T) {
	groups, err := rules.Parse("r.yml", []byte("groups: [{name: g, missing_data: false, rules: [{alert: A, expr: a, missing_data: true}, {alert: B, expr: b}]}, {name: h, rules: [{alert: A, expr: a}]}]"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if g := groups[0]; !g.IgnoreMissingData || g.Rules[0].MissingData == nil || !*g.Rules[0].MissingData || g.Rules[1].MissingData != nil || groups[1].IgnoreMissingData {
		t.Errorf("groups = %+v", groups)
	}
	if _, err := rules.Parse("r.yml", []byte("groups: [{name: g, rules: [{alert: A, expr: a, missing_data: maybe}]}]"), nil, nil); err == nil || !strings.Contains(err.Error(), "missing_data") {
		t.Errorf("error = %v", err)
	}
}

// The queries give what is expected on real servers, with samples of half an hour ago.
func TestIntegrationMissingData(t *testing.T) {
	for kind, variable := range map[datasource.Type]string{datasource.VictoriaMetrics: "BEALERTED_TEST_VICTORIAMETRICS_URL", datasource.Prometheus: "BEALERTED_TEST_PROMETHEUS_URL"} {
		t.Run(string(kind), func(t *testing.T) {
			address := serverURL(t, variable)
			client := newClient(t, kind, address, nil)
			metric := fmt.Sprintf("missing_%d", time.Now().UnixNano())
			now := time.Now()
			old, recent := now.Add(-30*time.Minute), now.Add(-31*time.Second)
			err := newWriter(t, slog.New(slog.DiscardHandler), address+"/api/v1/write").Push(t.Context(), []remotewrite.Series{
				sampleAt(metric+"_gone", labels{"job": "shop"}, old),
				sampleAt(metric+"_total", labels{"job": "shop", "code": "500"}, old), sampleAt(metric+"_total", labels{"job": "shop", "code": "200"}, recent),
				sampleAt(metric+"_moved", labels{"job": "old"}, old), sampleAt(metric+"_moved", labels{"job": "new"}, recent),
				sampleAt(metric+"_here", labels{"job": "shop"}, recent),
			})
			if err != nil {
				t.Fatal(err)
			}
			eventually(t, client, datasource.Query{Expr: metric + "_here", Time: time.Now(), Interval: time.Minute})
			want := map[string]bool{
				metric + "_gone > 5": true, metric + `_total{code="500"} > 5`: false, metric + `_moved{job="old"} > 5`: true, metric + "_moved > 5": false,
				metric + "_here > 5": false, metric + "_never > 5": false, metric + "_here / " + metric + "_gone": true, metric + "_here or " + metric + "_gone": false,
				"rate(" + metric + "_gone[1h])": false,
			}
			g := rules.Group{Name: "g"}
			for expr := range want {
				g.Rules = append(g.Rules, rules.Rule{Alert: "A", Expr: expr, Labels: labels{"expr": strconv.Itoa(len(g.Rules))}})
			}
			logs := &safeBuffer{}
			group, err := evaluation.NewGroup("f", g, evaluation.Options{Interval: time.Minute, MissingData: kind.Language()}, client, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			if err != nil {
				t.Fatal(err)
			}
			group.CheckData(t.Context(), time.Now())
			group.CheckData(t.Context(), time.Now())
			for _, r := range group.Status().Rules {
				if got := len(r.MissingData) > 0; got != want[r.Config.Expr] {
					t.Errorf("%s: missing %t, want %t", r.Config.Expr, got, want[r.Config.Expr])
				}
			}
			if strings.Contains(logs.String(), "cannot be checked") {
				t.Error(logs)
			}
		})
	}
}

func sampleAt(metric string, l labels, at time.Time) remotewrite.Series {
	l["__name__"] = metric
	return remotewrite.Series{Labels: l, Samples: []remotewrite.Sample{{Time: at, Value: 1}}}
}
