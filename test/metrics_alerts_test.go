package test

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertstore"
	"github.com/bealerted/bealerted/internal/unstable"
)

func TestAlertMetricCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := alertstore.New(nil)
		tracker := unstable.New(threeStarts)
		check := func(active, unstableCount int) {
			t.Helper()
			if got, list := store.ActiveCount(), store.Active(); got != active || got != len(list) {
				t.Errorf("active: count %d, list %d, want %d", got, len(list), active)
			}
			list, _ := tracker.List()
			if got := tracker.Count(); got != unstableCount || got != len(list) {
				t.Errorf("unstable: count %d, list %d, want %d", got, len(list), unstableCount)
			}
		}
		check(0, 0)
		now := time.Now()
		a := model.LabelSet{"alertname": "A"}
		b := model.LabelSet{"alertname": "B"}
		if errs := store.Receive([]model.Alert{{Labels: a}, {Labels: b, EndsAt: now.Add(time.Hour)}}, time.Minute); len(errs) != 0 {
			t.Fatal(errs)
		}
		tracker.Restore([]unstable.Saved{
			{Labels: a, Since: now, ChangedAt: now},
			{Labels: b, ChangedAt: now},
		}, nil)
		check(2, 1)
		time.Sleep(time.Minute)
		check(1, 1)
		time.Sleep(threeStarts.Calm - time.Minute)
		check(1, 0)
		time.Sleep(time.Hour - threeStarts.Calm)
		check(0, 0)
	})
}

func BenchmarkAlertMetricCounts(b *testing.B) {
	for _, n := range []int{10, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			store := alertstore.New(nil)
			tracker := unstable.New(threeStarts)
			now := time.Now()
			saved := make([]unstable.Saved, n)
			alerts := make([]model.Alert, n)
			for i := range alerts {
				labels := model.LabelSet{"alertname": "Down", "instance": model.LabelValue(fmt.Sprint(i))}
				alerts[i].Labels = labels
				saved[i] = unstable.Saved{Labels: labels, ChangedAt: now, Since: now}
			}
			if errs := store.Receive(alerts, time.Hour); len(errs) != 0 {
				b.Fatal(errs)
			}
			tracker.Restore(saved, nil)
			for b.Loop() {
				if store.ActiveCount() != n || tracker.Count() != n {
					b.Fatal("unexpected alert count")
				}
			}
		})
	}
}
