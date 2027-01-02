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
	g.dispatcher.Resume(known, nil)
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

// An instance that restarts does not count again what the summary of another one counted.
func TestLimitRestartCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := newLimitGrouping(t, ""), newLimitGrouping(t, "")
		a.dispatcher.Join(limitTurns{turns: turns{0, a, []*grouping{b}, new(bool)}})
		b.dispatcher.Join(limitTurns{turns: turns{1, b, []*grouping{a}, new(bool)}})
		fire := func(alerts ...string) {
			a.fire(alerts...)
			time.Sleep(5 * time.Millisecond)
			b.fire(alerts...)
		}
		fire("A", "B", "C")
		time.Sleep(20 * time.Second)
		a.sent, b.sent = nil, nil
		fire("X")
		time.Sleep(25 * time.Second)
		fire("X!")
		time.Sleep(36 * time.Second) // The first instance sent the summary.
		synctest.Wait()
		if len(a.sent) != 1 || len(b.sent) != 0 {
			t.Fatalf("messages: %v and %v, want one summary", a.sent, b.sent)
		}
		b = restarted(t, b, limitRouting(""))
		b.want(2 * time.Hour)
		a.dispatcher.Close()
		b.dispatcher.Close()
	})
}
