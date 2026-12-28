package test

import (
	"fmt"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
)

func summaryEngine(t testing.TB) *evaluation.Engine {
	t.Helper()
	c, err := config.Parse("c.yml", []byte("evaluation_interval: 10s\n"+inSource()))
	if err != nil {
		t.Fatal(err)
	}
	g := rules.Group{Name: "alerts", Datasource: "a", Rules: []rules.Rule{{Alert: "Down", For: time.Minute}}}
	engine, err := evaluation.New(c, []rules.File{{Groups: []rules.Group{g}}}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestRuleSummary(t *testing.T) {
	engine := summaryEngine(t)
	rule := engine.Groups()[0].Rules()[0]
	a, b, c := sample(1, labels{"host": "a"}), sample(1, labels{"host": "b"}), sample(1, labels{"host": "c"})
	for i, step := range []struct {
		input           datasource.Result
		pending, firing int
		hosts           string
	}{
		{none, 0, 0, ""},
		{result(b, a), 2, 0, "ab"},
		{result(b, a), 0, 2, "ab"},
		{result(c, a), 1, 1, "ac"},
		{none, 0, 0, ""},
	} {
		if _, err := evalRule(rule, evalTime.Add(time.Duration(i)*time.Minute), step.input); err != nil {
			t.Fatal(err)
		}
		status := engine.Status()
		full := status.Groups[0].Rules[0]
		status.Groups = nil
		if got := engine.ServerStatus(); !reflect.DeepEqual(got, status) {
			t.Fatalf("step %d: server status %+v, want %+v", i, got, status)
		}
		summary := engine.Summary().Groups[0].Rules[0]
		var hosts string
		for _, alert := range full.Alerts {
			hosts += alert.Labels["host"]
		}
		if hosts != step.hosts || full.Pending != step.pending || full.Firing != step.firing {
			t.Fatalf("step %d: hosts %q, pending %d, firing %d", i, hosts, full.Pending, full.Firing)
		}
		full.Alerts = nil
		if !reflect.DeepEqual(full, summary) {
			t.Fatalf("step %d: summary %+v, want %+v", i, summary, full)
		}
	}
}

func BenchmarkRuleSummary(b *testing.B) {
	for _, n := range []int{0, 10, 1000, 10000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			engine := summaryEngine(b)
			var input datasource.Result
			for i := range n {
				input.Samples = append(input.Samples, sample(1, labels{"host": fmt.Sprintf("node-%d", i)}))
			}
			if _, err := evalRule(engine.Groups()[0].Rules()[0], evalTime, input); err != nil {
				b.Fatal(err)
			}
			b.Run("summary", func(b *testing.B) {
				for b.Loop() {
					rule := engine.Summary().Groups[0].Rules[0]
					if rule.Pending != n || len(rule.Alerts) != 0 {
						b.Fatal("unexpected pending count")
					}
				}
			})
			b.Run("details", func(b *testing.B) {
				for b.Loop() {
					rule := engine.Status().Groups[0].Rules[0]
					if len(rule.Alerts) != n {
						b.Fatal("unexpected alert count")
					}
				}
			})
			b.Run("servers", func(b *testing.B) {
				for b.Loop() {
					status := engine.ServerStatus()
					if len(status.Sources) != 1 || len(status.Groups) != 0 {
						b.Fatal("unexpected server status")
					}
				}
			})
		})
	}
}
