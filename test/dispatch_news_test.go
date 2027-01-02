package test

import (
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/alertstore"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/prometheus/alertmanager/alert"
)

// After a restart, A has no news yet and B is over. The news that A fires come just after the alerts of the
// group are read: everything would seem over.
func TestDispatchNewsDuringFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := newGrouping(t, routing(""))
		before.fire("A", "B")
		before.want(time.Minute, "30s ops A,B: first notification")
		alerts, sent := before.dispatcher.Snapshot()
		before.dispatcher.Close()
		now := time.Now()
		for i, a := range alerts { // A ends in 4 minutes without news, and B is over.
			changed := *a
			changed.EndsAt = now
			if a.Labels["alertname"] == "A" {
				changed.EndsAt = now.Add(4 * time.Minute)
			}
			alerts[i] = &changed
		}
		time.Sleep(10 * time.Minute)

		g := &grouping{t: t, start: time.Now(), logs: &safeBuffer{}}
		var news sync.Once
		g.dispatcher = dispatch.New(parseRouting(t, routing("")), g.record, func(*alert.Alert) bool {
			news.Do(func() { g.fire("A") })
			return false
		}, slog.New(slog.DiscardHandler))
		t.Cleanup(g.dispatcher.Close)
		g.store = alertstore.New(g.dispatcher.Add)
		known, waiting := g.store.Restore(alerts, nil, now)
		if len(known) != 1 || len(waiting) != 1 {
			t.Fatal(known, waiting)
		}
		g.dispatcher.Restore(sent)
		g.dispatcher.Await(waiting)
		g.dispatcher.Resume(known, nil)
		g.want(20*time.Minute, "5m0s ops A,B!: some alerts resolved")
	})
}
