package test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

type labels = map[string]string

func sample(value float64, l labels) datasource.Sample {
	return datasource.Sample{Labels: l, Value: value}
}

func result(samples ...datasource.Sample) datasource.Result {
	return datasource.Result{Samples: samples}
}

var (
	up   = result(sample(1, labels{"host": "a"}))
	none = result()
)

func newRule(t *testing.T, group *rules.Group, rule rules.Rule) *evaluation.AlertingRule {
	t.Helper()
	r, err := evaluation.NewAlertingRule(group, rule, template.External{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// evalRule evaluates a rule whose templates have no query.
func evalRule(rule *evaluation.AlertingRule, at time.Time, r datasource.Result) ([]evaluation.Change, error) {
	outcome, err := rule.Eval(context.Background(), at, r, nil)
	return outcome.Changes, err
}

// step is an evaluation and the state of the alert after it: the first letter of
// the state, or a dot if there is no alert.
type step struct {
	minute int
	result datasource.Result
	want   string
}

func TestAlertStates(t *testing.T) {
	partial := datasource.Result{Partial: true}
	partialUp := datasource.Result{Partial: true, Samples: up.Samples}
	tests := []struct {
		name  string
		rule  rules.Rule
		steps []step
	}{
		{"without for", rules.Rule{}, []step{{0, none, "."}, {1, up, "f"}, {2, up, "f"}, {3, none, "r"}, {4, none, "r"}}},
		{"for", rules.Rule{For: 2 * time.Minute}, []step{{0, up, "p"}, {1, up, "p"}, {2, up, "f"}, {3, none, "r"}}},
		{"pending ends", rules.Rule{For: 2 * time.Minute}, []step{{0, up, "p"}, {1, none, "."}, {2, up, "p"}, {3, up, "p"}, {4, up, "f"}}},
		{"keep firing", rules.Rule{KeepFiringFor: 2 * time.Minute}, []step{{0, up, "f"}, {1, none, "f"}, {2, none, "f"}, {3, none, "r"}}},
		{"keep firing is reset", rules.Rule{KeepFiringFor: 2 * time.Minute}, []step{{0, up, "f"}, {1, none, "f"}, {2, up, "f"}, {3, none, "f"}, {4, none, "f"}, {5, none, "r"}}},
		{"keep firing is not for pending", rules.Rule{For: 5 * time.Minute, KeepFiringFor: 2 * time.Minute}, []step{{0, up, "p"}, {1, none, "."}}},
		{"fires again", rules.Rule{For: time.Minute}, []step{{0, up, "p"}, {1, up, "f"}, {2, none, "r"}, {3, up, "p"}, {4, up, "f"}}},
		{"resolved is forgotten", rules.Rule{}, []step{{0, up, "f"}, {1, none, "r"}, {16, none, "r"}, {17, none, "."}}},
		{"partial result", rules.Rule{For: 2 * time.Minute}, []step{{0, partialUp, "p"}, {1, partial, "p"}, {5, partial, "p"}, {6, up, "f"}, {7, partial, "f"}, {8, none, "r"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.rule.Alert = "A"
			rule := newRule(t, &rules.Group{Name: "g"}, tt.rule)
			for _, s := range tt.steps {
				if _, err := evalRule(rule, evalTime.Add(time.Duration(s.minute)*time.Minute), s.result); err != nil {
					t.Fatal(err)
				}
				got := "."
				if alerts := rule.Alerts(); len(alerts) > 0 {
					got = string(alerts[0].State[0])
				}
				if got != s.want {
					t.Errorf("minute %d: state %s, want %s", s.minute, got, s.want)
				}
			}
		})
	}
}

func TestAlertDetails(t *testing.T) {
	at := func(minute int) time.Time { return evalTime.Add(time.Duration(minute) * time.Minute) }
	rule := newRule(t, &rules.Group{Name: "g"}, rules.Rule{
		Alert: "A", For: time.Minute, KeepFiringFor: time.Minute, Annotations: labels{"summary": "s"},
	})
	want := evaluation.Alert{
		Labels:      labels{"alertname": "A", "alertgroup": "g", "host": "a"},
		Annotations: labels{"summary": "s"},
		State:       evaluation.Pending, Value: 1, ActiveAt: at(0),
	}
	check := func(minute int, r datasource.Result, changes ...evaluation.Change) {
		t.Helper()
		got, err := evalRule(rule, at(minute), r)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, changes) {
			t.Errorf("minute %d: changes = %+v\nwant %+v", minute, got, changes)
		}
		if alerts := rule.Alerts(); !reflect.DeepEqual(alerts, []evaluation.Alert{want}) {
			t.Errorf("minute %d: alerts = %+v\nwant %+v", minute, alerts, want)
		}
	}
	check(0, up, evaluation.Change{Alert: want, To: evaluation.Pending})
	want.State, want.FiredAt, want.Value = evaluation.Firing, at(1), 7
	check(1, result(sample(7, labels{"host": "a"})), evaluation.Change{Alert: want, From: evaluation.Pending, To: evaluation.Firing})
	want.KeepFiringSince = at(2)
	check(2, none)
	want.State, want.ResolvedAt, want.KeepFiringSince = evaluation.Resolved, at(3), time.Time{}
	check(3, none, evaluation.Change{Alert: want, From: evaluation.Firing, To: evaluation.Resolved})
	want = evaluation.Alert{Labels: want.Labels, Annotations: want.Annotations, State: evaluation.Pending, Value: 1, ActiveAt: at(4)}
	check(4, up, evaluation.Change{Alert: want, To: evaluation.Pending})

	changes, err := evalRule(rule, at(5), none)
	if err != nil || len(changes) != 1 || changes[0].From != evaluation.Pending || changes[0].To != "" {
		t.Errorf("end of a pending alert: %+v, %v", changes, err)
	}
}

func TestAlertLabels(t *testing.T) {
	tests := []struct {
		name                string
		group, rule, series labels
		want                labels
	}{
		{"none", nil, nil, nil, labels{}},
		{"metric name", nil, nil, labels{"__name__": "up", "__type__": "gauge", "__unit__": "s", "a": "1"}, labels{"a": "1"}},
		{"rule over group", labels{"a": "g", "b": "g"}, labels{"b": "r"}, nil, labels{"a": "g", "b": "r"}},
		{"replaced", nil, labels{"a": "r"}, labels{"a": "s"}, labels{"a": "r", "exported_a": "s"}},
		{"same value", nil, labels{"a": "s"}, labels{"a": "s"}, labels{"a": "s"}},
		{"removed", nil, labels{"a": "", "b": ""}, labels{"a": "s", "c": ""}, labels{}},
		{"alertname", labels{"alertgroup": "x"}, labels{"alertname": "x"}, labels{"alertname": "s"}, labels{"exported_alertname": "s"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule := newRule(t, &rules.Group{Name: "g", Labels: tt.group}, rules.Rule{Alert: "A", Labels: tt.rule})
			if _, err := evalRule(rule, evalTime, result(sample(1, tt.series))); err != nil {
				t.Fatal(err)
			}
			tt.want["alertname"], tt.want["alertgroup"] = "A", "g"
			if got := rule.Alerts()[0].Labels; !reflect.DeepEqual(got, tt.want) {
				t.Errorf("labels = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAlertLabelsPerSample(t *testing.T) {
	rule := newRule(t, &rules.Group{Name: "g"}, rules.Rule{
		Alert:       "A",
		Labels:      labels{"node": "{{ $labels.host }}", "host": "shared"},
		Annotations: labels{"summary": "{{ $labels.host }}: {{ $labels.node }}"},
	})
	input := result(sample(1, labels{"host": "a"}), sample(2, labels{"host": "b"}))
	changes, err := evalRule(rule, evalTime, input)
	if err != nil || len(changes) != 2 {
		t.Fatalf("got %d changes: %v", len(changes), err)
	}
	for i, host := range []string{"a", "b"} {
		a := changes[i].Alert
		if a.Labels["node"] != host || a.Labels["exported_host"] != host || a.Annotations["summary"] != host+": "+host {
			t.Errorf("host %s: labels %v, annotations %v", host, a.Labels, a.Annotations)
		}
	}
}

func TestAlertEmptyAnnotations(t *testing.T) {
	rule := newRule(t, &rules.Group{Name: "g"}, rules.Rule{Alert: "A"})
	input := result(sample(1, labels{"host": "a"}), sample(2, labels{"host": "b"}))
	changes, err := evalRule(rule, evalTime, input)
	if err != nil || len(changes) != 2 {
		t.Fatalf("got %d changes: %v", len(changes), err)
	}
	for _, change := range changes {
		if change.Alert.Annotations == nil || len(change.Alert.Annotations) != 0 {
			t.Fatalf("want an empty annotation map, got %#v", change.Alert.Annotations)
		}
	}
	changes[0].Alert.Annotations["summary"] = "first"
	if len(changes[1].Alert.Annotations) != 0 {
		t.Error("alerts share their annotations")
	}
}

func TestExplicitExportedLabel(t *testing.T) {
	for _, value := range []string{"configured", ""} {
		rule := newRule(t, &rules.Group{Name: "g"}, rules.Rule{Alert: "A", Labels: labels{"host": "new", "exported_host": value}})
		// Repeated evaluations of the same input must keep the same alert identity.
		for i := range 64 {
			if _, err := evalRule(rule, evalTime.Add(time.Duration(i)*time.Minute), up); err != nil {
				t.Fatal(err)
			}
			alerts := rule.Alerts()
			if len(alerts) != 1 || alerts[0].Labels["exported_host"] != value {
				t.Fatalf("exported_host = %q in the rule, got %+v", value, alerts)
			}
		}
	}
}

func TestAlertEvalErrorsKeepState(t *testing.T) {
	a, b, c := sample(1, labels{"host": "a"}), sample(1, labels{"host": "b"}), sample(1, labels{"host": "c"})
	rule := newRule(t, &rules.Group{Name: "g", Limit: ptr(2)}, rules.Rule{Alert: "A"})
	if _, err := evalRule(rule, evalTime, result(a, b)); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	before := rule.Alerts()
	for want, r := range map[string]datasource.Result{
		"more than the limit of 2": result(a, b, c),
		"same alert":               result(sample(1, labels{"__name__": "x"}), sample(2, labels{"__name__": "y"})),
	} {
		changes, err := evalRule(rule, evalTime.Add(time.Minute), r)
		if err == nil || !strings.Contains(err.Error(), want) || changes != nil {
			t.Errorf("changes = %v, error = %v, want %q", changes, err, want)
		}
		if after := rule.Alerts(); !reflect.DeepEqual(after, before) {
			t.Errorf("alerts changed: %+v", after)
		}
	}
	// Resolved alerts do not count.
	if _, err := evalRule(rule, evalTime.Add(2*time.Minute), result(c)); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

// fakeQuerier records the queries and gives the answers of a function.
type fakeQuerier struct {
	answer func(ctx context.Context, q datasource.Query) (datasource.Result, error)

	mu      sync.Mutex
	queries []datasource.Query
	times   []time.Time
}

func (f *fakeQuerier) Query(ctx context.Context, q datasource.Query) (datasource.Result, error) {
	f.mu.Lock()
	f.queries = append(f.queries, q)
	f.times = append(f.times, time.Now())
	f.mu.Unlock()
	if f.answer == nil {
		return none, nil
	}
	return f.answer(ctx, q)
}

// runGroup runs a group for a duration of simulated time and returns its logs.
func runGroup(t *testing.T, group rules.Group, options evaluation.Options, querier evaluation.Querier, duration time.Duration) (*evaluation.Group, string) {
	t.Helper()
	var logs bytes.Buffer
	if group.Rules == nil {
		group.Rules = []rules.Rule{{Alert: "A", Expr: "up"}}
	}
	if options.Interval == 0 {
		options.Interval = time.Minute
	}
	g, err := evaluation.NewGroup("rules.yml", group, options, querier, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), duration)
	defer cancel()
	g.Run(ctx)
	return g, logs.String()
}

func TestGroupSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeQuerier{}
		start := time.Now()
		runGroup(t, rules.Group{Name: "g"}, evaluation.Options{}, f, 10*time.Minute)
		if len(f.times) != 10 {
			t.Fatalf("got %d evaluations in 10 minutes, want 10", len(f.times))
		}
		if delay := f.times[0].Sub(start); delay >= time.Minute {
			t.Errorf("first evaluation after %s, want less than the interval", delay)
		}
		for i := range f.times[1:] {
			if gap := f.times[i+1].Sub(f.times[i]); gap != time.Minute {
				t.Errorf("gap %d = %s, want 1m", i, gap)
			}
		}
	})
}

func TestGroupSpread(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		first := map[time.Duration]bool{}
		for _, name := range []string{"a", "b", "c", "d"} {
			f := &fakeQuerier{}
			from := time.Now()
			runGroup(t, rules.Group{Name: name, Interval: time.Hour}, evaluation.Options{}, f, 10*time.Minute)
			if len(f.times) != 1 || f.times[0].Sub(from) > 5*time.Minute {
				t.Fatalf("group %s: evaluations at %v, want one in the first 5 minutes", name, f.times)
			}
			first[f.times[0].Sub(start)%(5*time.Minute)] = true
		}
		if len(first) < 3 {
			t.Errorf("groups start at the same time: %v", first)
		}
	})
}

func TestGroupQueryTime(t *testing.T) {
	delayed := evaluation.Options{Delay: 30 * time.Second, Align: true}
	hour := time.Hour
	tests := []struct {
		name    string
		group   rules.Group
		options evaluation.Options
		// evaluation and query are relative to the beginning of an interval. A
		// negative evaluation time means any.
		interval, evaluation time.Duration
		check                func(at, query time.Time) bool
	}{
		{"as is", rules.Group{}, evaluation.Options{}, time.Minute, -1, func(at, q time.Time) bool { return q.Equal(at) }},
		{"default delay and alignment", rules.Group{}, delayed, time.Minute, -1, func(at, q time.Time) bool { return q.Equal(at.Add(-30 * time.Second).Truncate(time.Minute)) }},
		{"own delay, no alignment", rules.Group{EvalDelay: ptr(10 * time.Second), EvalAlignment: ptr(false)}, delayed, time.Minute, -1, func(at, q time.Time) bool { return q.Equal(at.Add(-10 * time.Second)) }},
		{"offset", rules.Group{Interval: hour, EvalOffset: ptr(10 * time.Minute)}, delayed, hour, 10 * time.Minute, func(at, q time.Time) bool { return q.Equal(at) }},
		{"negative offset", rules.Group{Interval: hour, EvalOffset: ptr(-10 * time.Minute)}, delayed, hour, 50 * time.Minute, func(at, q time.Time) bool { return q.Equal(at) }},
		{"offset of the interval", rules.Group{Interval: hour, EvalOffset: ptr(hour)}, delayed, hour, 0, func(at, q time.Time) bool { return q.Equal(at) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				time.Sleep(90 * time.Second)
				f := &fakeQuerier{}
				tt.group.Name = "g"
				runGroup(t, tt.group, tt.options, f, 3*tt.interval)
				if len(f.times) != 3 {
					t.Fatalf("got %d evaluations, want 3", len(f.times))
				}
				for i, at := range f.times {
					if offset := at.Sub(at.Truncate(tt.interval)); tt.evaluation >= 0 && offset != tt.evaluation {
						t.Errorf("evaluation at %s, want %s in the interval", at, tt.evaluation)
					}
					if q := f.queries[i].Time; !tt.check(at, q) {
						t.Errorf("evaluation at %s: query time = %s", at, q)
					}
				}
			})
		})
	}
}

func TestGroupQueryOptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeQuerier{}
		headers := []rules.Header{{Name: "A", Value: "b"}}
		runGroup(t, rules.Group{
			Name: "g", Interval: 30 * time.Second, Headers: headers, Params: url.Values{"nocache": {"1"}},
			Rules: []rules.Rule{{Record: "r", Expr: "ignored"}, {Alert: "A", Expr: "up == 0"}},
		}, evaluation.Options{}, f, 30*time.Second)
		if len(f.queries) != 1 {
			t.Fatalf("got %d queries, want 1", len(f.queries))
		}
		q := f.queries[0]
		if q.Expr != "up == 0" || q.Interval != 30*time.Second || !reflect.DeepEqual(q.Headers, headers) || q.Params.Get("nocache") != "1" {
			t.Errorf("query = %+v", q)
		}
	})
}

func TestGroupSlowEvaluation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeQuerier{}
		f.answer = func(context.Context, datasource.Query) (datasource.Result, error) {
			if len(f.queries) == 1 {
				time.Sleep(3*time.Minute + 30*time.Second)
			}
			return none, nil
		}
		_, logs := runGroup(t, rules.Group{Name: "g"}, evaluation.Options{}, f, 6*time.Minute)
		var minutes []int
		for _, q := range f.queries {
			minutes = append(minutes, int(q.Time.Sub(f.queries[0].Time).Minutes()))
		}
		// The evaluation due at minute 3 starts late, those of 1 and 2 are missed.
		if want := []int{0, 3, 4, 5}; !reflect.DeepEqual(minutes, want) {
			t.Errorf("evaluations = %v, want %v", minutes, want)
		}
		if !strings.Contains(logs, "missed=2") {
			t.Errorf("logs = %s", logs)
		}
	})
}

func TestGroupConcurrency(t *testing.T) {
	for concurrency, want := range map[int]time.Duration{0: 4 * time.Second, 1: 4 * time.Second, 2: 2 * time.Second, 10: time.Second} {
		synctest.Test(t, func(t *testing.T) {
			f := &fakeQuerier{answer: func(context.Context, datasource.Query) (datasource.Result, error) {
				time.Sleep(time.Second)
				return none, nil
			}}
			group := rules.Group{Name: "g", Concurrency: concurrency, Rules: []rules.Rule{{Alert: "A"}, {Alert: "B"}, {Alert: "C"}, {Alert: "D"}}}
			g, err := evaluation.NewGroup("f", group, evaluation.Options{Interval: time.Minute}, f, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			g.Eval(context.Background(), start)
			if got := time.Since(start); got != want {
				t.Errorf("concurrency %d: %s, want %s", concurrency, got, want)
			}
		})
	}
}

func TestGroupErrorsKeepAlerts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeQuerier{}
		f.answer = func(context.Context, datasource.Query) (datasource.Result, error) {
			switch len(f.queries) {
			case 1:
				return datasource.Result{Samples: up.Samples, Warnings: []string{"slow query"}}, nil
			case 2:
				return none, errors.New("connection refused")
			case 3:
				return datasource.Result{Partial: true}, nil
			}
			return result(sample(1, labels{"__name__": "x"}), sample(1, labels{"__name__": "y"})), nil
		}
		g, logs := runGroup(t, rules.Group{Name: "g", Debug: true}, evaluation.Options{}, f, 4*time.Minute)
		alerts := g.Rules()[0].Alerts()
		if len(alerts) != 1 || alerts[0].State != evaluation.Firing {
			t.Errorf("alerts = %+v, want one still firing", alerts)
		}
		for _, want := range []string{`msg="alert firing"`, "slow query", "connection refused", "partial result", "same alert", "rule evaluated"} {
			if !strings.Contains(logs, want) {
				t.Errorf("no %q in the logs:\n%s", want, logs)
			}
		}
	})
}

func TestGroupLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeQuerier{}
		f.answer = func(context.Context, datasource.Query) (datasource.Result, error) {
			if len(f.queries) == 1 {
				return up, nil
			}
			return none, nil
		}
		_, logs := runGroup(t, rules.Group{Name: "g", Debug: true, Rules: []rules.Rule{{Alert: "A", For: time.Hour, Debug: ptr(false)}}}, evaluation.Options{}, f, 2*time.Minute)
		if !strings.Contains(logs, `msg="alert pending" group=g rule=A`) || !strings.Contains(logs, "pending alert ended before firing") {
			t.Errorf("logs = %s", logs)
		}
		if strings.Contains(logs, "rule evaluated") {
			t.Errorf("the rule disables debug, logs = %s", logs)
		}
	})
}

func TestGroupStopsDuringQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeQuerier{answer: func(ctx context.Context, _ datasource.Query) (datasource.Result, error) {
			<-ctx.Done()
			return none, context.Canceled
		}}
		start := time.Now()
		_, logs := runGroup(t, rules.Group{Name: "g"}, evaluation.Options{}, f, 90*time.Second)
		if got := time.Since(start); got != 90*time.Second {
			t.Errorf("stopped after %s, want 90s", got)
		}
		if logs != "" {
			t.Errorf("logs = %s, want nothing for a normal stop", logs)
		}
	})
}

func TestEngineNew(t *testing.T) {
	c, err := config.Parse("c.yml", []byte("evaluation_interval: 10s\n"+inSource()))
	if err != nil {
		t.Fatal(err)
	}
	if c.EvaluationInterval != 10*time.Second {
		t.Errorf("evaluation interval = %s", c.EvaluationInterval)
	}
	alert := rules.Group{Name: "alerts", Datasource: "a", Rules: []rules.Rule{{Alert: "A"}}}
	record := rules.Group{Name: "records", Datasource: "a", Rules: []rules.Rule{{Record: "r"}}}
	empty := rules.Group{Name: "empty", Datasource: "a"}

	var logs bytes.Buffer
	engine, err := evaluation.New(c, []rules.File{{Groups: []rules.Group{alert, empty}}}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if groups := engine.Groups(); len(groups) != 1 || len(groups[0].Rules()) != 1 || groups[0].Rules()[0].Name() != "A" {
		t.Errorf("groups = %+v, want the one with an alert", groups)
	}
	for _, want := range []string{"no Alertmanager", "no remote_write"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %q in the logs: %s", want, &logs)
		}
	}

	discard := slog.New(slog.DiscardHandler)
	if _, err := evaluation.New(c, []rules.File{{Path: "f", Groups: []rules.Group{alert, record}}}, discard); err == nil || !strings.Contains(err.Error(), "f: recording rules require remote_write") {
		t.Errorf("error = %v", err)
	}
	if _, err := evaluation.New(c, []rules.File{{Groups: []rules.Group{empty}}}, discard); err == nil || !strings.Contains(err.Error(), "no rule to evaluate") {
		t.Errorf("error = %v", err)
	}
	if _, err := evaluation.New(c, []rules.File{{Path: "f", Groups: []rules.Group{{Name: "g"}}}}, discard); err == nil || !strings.Contains(err.Error(), "unknown data source") {
		t.Errorf("error = %v", err)
	}
	c.Datasources[0].TLS.CAFile = "/does/not/exist"
	if _, err := evaluation.New(c, nil, discard); err == nil {
		t.Error("no error for a missing CA")
	}
}

func TestCLIRun(t *testing.T) {
	address := answer(t, 200, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"host":"a"},"value":[1,"3"]}]}}`)
	dir := t.TempDir()
	conf := writeRules(t, dir, "c.yml", "evaluation_interval: 50ms\ndatasources: [{name: a, type: prometheus, url: '"+address+"'}]\n")
	file := writeRules(t, dir, "r.yml", inRule("alert: A", "expr: up"))
	bad := writeRules(t, dir, "bad.yml", inRule("alert: A", "expr: sum("))
	record := writeRules(t, dir, "record.yml", inRule("record: a", "expr: up"))

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var stderr bytes.Buffer
	if code := runCLI(ctx, &stderr, "run", "--listen", "", "--config", conf, file); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	for _, want := range []string{"started", `msg="alert firing"`, "host:a", "stopped"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("no %q in the logs:\n%s", want, &stderr)
		}
	}
	for name, tt := range map[string]struct {
		code int
		args []string
	}{
		"no configuration": {2, []string{"run", file}},
		"no rule":          {1, []string{"run", "--listen", "", "--config", conf}},
		"invalid config":   {1, []string{"run", "--listen", "", "--config", bad, file}},
		"invalid rules":    {1, []string{"run", "--listen", "", "--config", conf, bad}},
		"no alert":         {1, []string{"run", "--listen", "", "--config", conf, record}},
	} {
		if code := runCLI(context.Background(), io.Discard, tt.args...); code != tt.code {
			t.Errorf("%s: exit code = %d, want %d", name, code, tt.code)
		}
	}
}

// A reload stops a group in the middle: the rules that are done do not run twice for the same
// time, as their series would have two values.
func TestGroupInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	querier := &fakeQuerier{answer: func(ctx context.Context, q datasource.Query) (datasource.Result, error) {
		if q.Expr == "second" && ctx.Done() != nil {
			cancel()
			return datasource.Result{}, ctx.Err()
		}
		return up, nil
	}}
	storage := &memory{}
	group := rules.Group{Name: "g", Rules: []rules.Rule{{Record: "r", Expr: "first"}, {Alert: "A", Expr: "second"}}}
	g, err := evaluation.NewGroup("f", group, evaluation.Options{Interval: time.Minute, Writer: storage}, querier, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	g.Eval(ctx, evalTime)
	if got := storage.texts(); len(got) != 1 {
		t.Errorf("series = %q, want only the first rule", got)
	}
	g.Eval(context.Background(), evalTime)
	if got := storage.texts(); len(got) != 3 || len(querier.queries) != 3 {
		t.Errorf("series = %q after %d queries, want each rule once", got, len(querier.queries))
	}
	g.Eval(context.Background(), evalTime.Add(time.Minute))
	if len(querier.queries) != 5 {
		t.Errorf("%d queries, want 5", len(querier.queries))
	}
}

func BenchmarkAlertChanges(b *testing.B) {
	var input datasource.Result
	for i := range 1000 {
		input.Samples = append(input.Samples, sample(1, labels{"host": fmt.Sprintf("node-%04d", i), "region": "west", "service": "api"}))
	}
	b.ReportAllocs()
	for b.Loop() {
		rule, err := evaluation.NewAlertingRule(&rules.Group{Name: "g"}, rules.Rule{Alert: "Down"}, template.External{})
		if err != nil {
			b.Fatal(err)
		}
		changes, err := evalRule(rule, evalTime, input)
		if err != nil || len(changes) != len(input.Samples) {
			b.Fatalf("got %d changes: %v", len(changes), err)
		}
		for i, change := range changes {
			if change.Alert.Labels["host"] != input.Samples[i].Labels["host"] {
				b.Fatalf("out of order at %d", i)
			}
		}
	}
}

func BenchmarkAlertSteady(b *testing.B) {
	var input datasource.Result
	for i := range 1000 {
		input.Samples = append(input.Samples, sample(1, labels{"host": fmt.Sprintf("node-%04d", i), "region": "west", "service": "api"}))
	}
	rule, err := evaluation.NewAlertingRule(&rules.Group{Name: "g"}, rules.Rule{Alert: "Down"}, template.External{})
	if err != nil {
		b.Fatal(err)
	}
	if _, err := evalRule(rule, evalTime, input); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	at := evalTime
	for b.Loop() {
		at = at.Add(time.Minute)
		changes, err := evalRule(rule, at, input)
		if err != nil || len(changes) != 0 {
			b.Fatalf("got %d changes: %v", len(changes), err)
		}
	}
}
