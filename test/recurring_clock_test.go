package test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/recurring"
)

// The clock was a year in advance when someone created the silence.
func TestRecurringClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRepeated(t)
		r.set(recurring.Silence{Schedule: "0 2 * * *", Duration: model.Duration(2 * time.Hour)})
		stored := copied(t, r.All())
		for _, one := range stored {
			one.UpdatedAt, one.RevisedAt = time.Now().Add(365*24*time.Hour), time.Now().Add(365*24*time.Hour)
		}
		r = newRepeated(t)
		r.Merge(stored)
		muted := 0
		for range 10 * 24 * 60 {
			r.Plan(time.Now())
			muted += len(r.silences.MutedBy(model.LabelSet{"team": "db"}, time.Now()))
			time.Sleep(time.Minute)
		}
		if muted != 10*2*60 {
			t.Errorf("muted for %d minutes in 10 days, want 2 hours each day", muted)
		}
	})
}
