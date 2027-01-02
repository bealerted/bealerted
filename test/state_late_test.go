package test

import (
	"context"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// lateState answers as last_over_time(ALERTS_FOR_STATE[1h]).
func lateState(storage *memory) *fakeQuerier {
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

func lateGroup(t *testing.T, group, rule, external labels, storage *memory, restorer evaluation.Querier, active *bool, series labels) *evaluation.Group {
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

// A problem that started while the previous state could not be read does not get its start.
func TestStateReadLate(t *testing.T) {
	storage := &memory{}
	storage.Write(remotewrite.Series{Labels: labels{"__name__": "ALERTS_FOR_STATE", "alertname": "A", "alertgroup": "g", "host": "h"},
		Samples: []remotewrite.Sample{{Time: evalTime, Value: float64(evalTime.Add(-5 * time.Minute).Unix())}}})
	down, active := true, false
	state := lateState(storage)
	restorer := &fakeQuerier{answer: func(ctx context.Context, q datasource.Query) (datasource.Result, error) {
		if down {
			return datasource.Result{}, context.DeadlineExceeded
		}
		return state.Query(ctx, q)
	}}
	g := lateGroup(t, nil, nil, nil, storage, restorer, &active, labels{"host": "h"})
	for m := 1; m <= 20; m++ { // Twenty complete evaluations say that there is no problem.
		g.Eval(context.Background(), evalTime.Add(time.Duration(m)*time.Minute))
	}
	active = true
	g.Eval(context.Background(), evalTime.Add(21*time.Minute))
	down = false
	g.Eval(context.Background(), evalTime.Add(22*time.Minute))
	a := g.Rules()[0].Alerts()[0]
	if a.State != evaluation.Pending {
		t.Errorf("problem for 1 minute, for: 10m: %s since %s", a.State, a.ActiveAt.Sub(evalTime))
	}
}
