package test

import (
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"

	"github.com/bealerted/bealerted/internal/dispatch"
)

// An instance that starts again learns that an alert is over just after it read the alerts of the group: it
// does not notify that this alert fires.
func TestClusterStaleAlerts(t *testing.T) {
	for name, tt := range map[string]struct {
		alerts []string
		// at is the alert, counted from the start, whose silences are read when the news arrive.
		at int32
		// other tells that the other instance notified that B fires.
		other bool
	}{
		"nothing to notify":    {[]string{"A"}, 2, false},
		"a new alert too":      {[]string{"A", "B"}, 3, true},
		"before the decision":  {[]string{"A"}, 1, false},
		"before the turn ends": {[]string{"A", "B"}, 2, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := newGrouping(t, routing(""))
				before.fire("A")
				before.want(time.Minute, "30s ops A: first notification")
				known, _ := before.dispatcher.Since(0)

				all := newGrouping(t, routing(""))
				all.fire(tt.alerts...)
				alerts, _ := all.dispatcher.Snapshot()
				all.dispatcher.Close()
				var firing []string
				for _, a := range alerts {
					if tt.other && a.Labels["alertname"] == "B" {
						firing = append(firing, a.Fingerprint().String())
					}
				}
				g := &grouping{t: t, start: time.Now(), logs: &safeBuffer{}}
				var calls atomic.Int32
				g.dispatcher = dispatch.New(parseRouting(t, routing("")), g.record, func(*alert.Alert) bool {
					if calls.Add(1) == tt.at {
						ended := known[0]
						ended.At, ended.Firing = time.Now(), firing
						g.dispatcher.Merge([]dispatch.Sent{ended})
					}
					return false
				}, slog.New(slog.NewTextHandler(g.logs, nil)))
				defer g.dispatcher.Close()
				apart := true
				g.dispatcher.Join(turns{0, g, nil, &apart})
				g.dispatcher.Merge(known)
				g.dispatcher.Resume(alerts)
				g.want(50 * time.Minute)
				if calls.Load() < tt.at {
					t.Error("the news never came")
				}
			})
		})
	}
}
