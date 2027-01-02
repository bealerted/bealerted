package test

import (
	"testing"
	"testing/synctest"
	"time"
)

// C ends, and an instance stops before this end is notified. C fires again in the meantime, which the other instance
// tells. When the first one starts again, its files say that C is over: it must wait for news, but not for hours.
func TestClusterRestartFiresAgain(t *testing.T) {
	t.Run("news", func(t *testing.T) { testFiresAgain(t, true) })
	t.Run("no news", func(t *testing.T) { testFiresAgain(t, false) })
}

func testFiresAgain(t *testing.T, news bool) {
	synctest.Test(t, func(t *testing.T) {
		first, second, _ := newPair(t, "")
		first.fire("C")
		second.fire("C")
		first.want(time.Minute, "30s ops C: first notification")
		first.fire("C!")
		second.fire("C!")
		alerts, sent := first.dispatcher.Snapshot()
		at := time.Now()
		first.dispatcher.Close()
		second.want(10*time.Minute, "5m45s ops C!: all alerts resolved")
		second.fire("C")
		second.want(10*time.Minute, "11m45s ops C: first notification")

		again := newGrouping(t, routing(""))
		again.start = first.start
		again.dispatcher.Join(turns{0, again, []*grouping{second}, new(bool)})
		known, waiting := again.store.Restore(alerts, nil, at)
		again.dispatcher.Restore(sent)
		again.dispatcher.Await(waiting)
		again.dispatcher.Resume(known, nil)
		told, _ := second.dispatcher.Since(0)
		again.dispatcher.Merge(told)
		time.Sleep(30 * time.Second) // Then the source sends again the alert that fires.
		if !news {
			again.want(14 * time.Minute)
			again.want(10*time.Minute, "36m0s ops C!: all alerts resolved")
			return
		}
		again.fire("C")
		again.want(20 * time.Minute)
		second.want(0)
	})
}
