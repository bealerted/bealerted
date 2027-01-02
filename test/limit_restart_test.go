package test

import (
	"testing"
	"testing/synctest"
	"time"
)

// restarted continues a grouping as the service does with its files.
func restarted(t *testing.T, old *grouping, config string) *grouping {
	alerts, sent := old.dispatcher.Snapshot()
	limits, _ := old.dispatcher.LimitsSince(0)
	missed := old.dispatcher.Missed()
	old.dispatcher.Close()
	g := newGrouping(t, config)
	g.start, g.extra = old.start, old.extra
	known, waiting := g.store.Restore(alerts, nil, time.Now())
	g.dispatcher.Restore(sent)
	g.dispatcher.MergeLimits(limits)
	g.dispatcher.RestoreMissed(missed)
	g.dispatcher.Await(waiting)
	g.dispatcher.Resume(known)
	return g
}

// The summary after a restart counts the alerts that started and ended before it.
func TestLimitRestartMissed(t *testing.T) {
	for name, more := range map[string][]string{"another alert waits": {"E"}, "nothing else": nil} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newLimitGrouping(t, "")
				g.fire("A", "B", "C")
				time.Sleep(time.Second)
				g.fire(append(more, "D")...)
				time.Sleep(20 * time.Second)
				g.fire("D!")
				time.Sleep(time.Second)
				g = restarted(t, restarted(t, g, limitRouting("")), limitRouting(""))
				want := "1m22s ops : limit of messages reached messages=0 resolved=0 missed=1"
				if more != nil {
					want = "1m22s ops E: limit of messages reached messages=1 resolved=0 missed=1"
				}
				g.want(20*time.Minute, want)
				g = restarted(t, g, limitRouting(""))
				g.want(time.Hour)
				g.dispatcher.Close()
			})
		})
	}
}
