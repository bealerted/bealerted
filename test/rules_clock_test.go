package test

import (
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
)

// The clock was 2 hours in advance, then it is corrected.
func TestRulesClockPending(t *testing.T) {
	r := newRule(t, &rules.Group{Name: "g"}, rules.Rule{Alert: "A", Expr: "x", For: 5 * time.Minute})
	one := result(sample(1, labels{"host": "h"}))
	_, _ = evalRule(r, evalTime.Add(2*time.Hour), one) // The clock is 2 hours in advance, then corrected.
	for m := 1; m <= 60; m++ {
		_, _ = evalRule(r, evalTime.Add(time.Duration(m)*time.Minute), one)
	}
	if a := r.Alerts()[0]; a.State != evaluation.Firing {
		t.Errorf("after 60 minutes with for: 5m: %s", a.State)
	}
}

func TestRulesClockResolved(t *testing.T) {
	r := newRule(t, &rules.Group{Name: "g"}, rules.Rule{Alert: "A", Expr: "x"})
	ahead := evalTime.Add(2 * time.Hour)
	_, _ = evalRule(r, ahead, result(sample(1, labels{"host": "h"})))
	r.Due(ahead, time.Minute, 4*time.Minute)
	_, _ = evalRule(r, ahead.Add(time.Minute), result())
	r.Due(ahead.Add(time.Minute), time.Minute, 4*time.Minute)
	now := evalTime.Add(30 * time.Minute) // Corrected.
	_, _ = evalRule(r, now, result())
	for _, a := range r.Due(now, time.Minute, 4*time.Minute) {
		if a.EndsAt.After(now) {
			t.Errorf("an ended alert is sent as active for %s more", a.EndsAt.Sub(now))
		}
	}
}
