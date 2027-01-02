package test

import (
	"context"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// storedState answers as last_over_time(ALERTS_FOR_STATE[1h]).
func storedState(storage *memory) *fakeQuerier {
	return &fakeQuerier{answer: func(context.Context, datasource.Query) (datasource.Result, error) {
		storage.mu.Lock()
		defer storage.mu.Unlock()
		last := map[string]datasource.Sample{}
		for _, s := range storage.series {
			if s.Labels["__name__"] != "ALERTS_FOR_STATE" {
				continue
			}
			for _, one := range s.Samples {
				if !math.IsNaN(one.Value) {
					last[s.Labels["host"]] = sample(one.Value, s.Labels)
				}
			}
		}
		var all []datasource.Sample
		for _, one := range last {
			all = append(all, one)
		}
		return result(all...), nil
	}}
}

func storedGroup(t *testing.T, group, rule, external labels, storage *memory, restorer evaluation.Querier, active *bool, series labels) *evaluation.Group {
	g, err := evaluation.NewGroup("f", rules.Group{Name: "g", Labels: group, Rules: []rules.Rule{{Alert: "A", Expr: "x", For: 10 * time.Minute, Labels: rule}}},
		evaluation.Options{Interval: time.Minute, Writer: storage, Restorer: restorer, External: template.External{Labels: external}},
		&fakeQuerier{answer: func(context.Context, datasource.Query) (datasource.Result, error) {
			if !*active {
				return result(), nil
			}
			return result(sample(1, series)), nil
		}}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// The state of an alert that ended while bealerted was stopped is closed, also if a label of its group
// or of its rule has the name of an external label.
func TestStateEndedLabels(t *testing.T) {
	for name, c := range map[string]struct{ group, rule, series labels }{
		"rule label":  {nil, labels{"env": "prod"}, labels{"host": "h"}},
		"group label": {labels{"env": "prod"}, nil, labels{"host": "h"}},
	} {
		t.Run(name, func(t *testing.T) {
			storage, external := &memory{}, labels{"env": "global"}
			active := true
			run := func(at time.Time) *evaluation.Group {
				g := storedGroup(t, c.group, c.rule, external, storage, storedState(storage), &active, c.series)
				g.Eval(context.Background(), at)
				return g
			}
			run(evalTime) // Active, then the program stops and the problem ends.
			active = false
			run(evalTime.Add(5 * time.Minute)) // First restart: the alert has ended.
			active = true
			g := run(evalTime.Add(40 * time.Minute)) // Second restart: a new problem.
			a := g.Rules()[0].Alerts()[0]
			if a.State != evaluation.Pending {
				t.Errorf("new problem, for: 10m, first evaluation: %s, active since %s ago", a.State, evalTime.Add(40*time.Minute).Sub(a.ActiveAt))
			}
		})
	}
}
