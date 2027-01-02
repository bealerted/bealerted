package test

import (
	"testing"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertstore"
)

// The clock was 2 hours in advance when an alert came: its end must still count.
func TestReceivedClock(t *testing.T) {
	now := time.Now().Round(0)
	s := alertstore.New(nil)
	a := model.Alert{Labels: model.LabelSet{"alertname": "A"}, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(2*time.Hour + 4*time.Minute)}
	s.Restore([]*alert.Alert{alert.New(a, now.Add(2*time.Hour), false)}, nil, now.Add(2*time.Hour))
	a.EndsAt = now.Add(-time.Second)
	if errs := s.Receive([]model.Alert{a}, 5*time.Minute); len(errs) > 0 {
		t.Fatal(errs)
	}
	if active := s.Active(); len(active) > 0 {
		t.Errorf("still active after its end, until %s", active[0].EndsAt.Sub(now))
	}
}
