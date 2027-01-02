package test

import (
	"testing"
	"testing/synctest"
	"time"
)

// The clock was in advance for the last notifications: the next ones must not wait until this date.
func TestRepeatClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(24 * time.Hour)
		old := newGrouping(t, routing(""))
		old.fire("A")
		old.want(time.Minute, "30s ops A: first notification")
		_, sent := old.dispatcher.Snapshot()
		old.dispatcher.Close()
		for i := range sent {
			sent[i].At, sent[i].ExpiresAt = sent[i].At.Add(30*24*time.Hour), sent[i].ExpiresAt.Add(30*24*time.Hour)
		}
		g := newGrouping(t, routing(""))
		g.dispatcher.Restore(sent)
		g.fire("A")
		for range 20 { // Another instance may give the same notifications again at any time.
			time.Sleep(30 * time.Minute)
			if g.dispatcher.Merge(sent) {
				t.Error("the same notification is new again")
			}
		}
		synctest.Wait()
		if len(g.sent) < 8 || len(g.sent) > 10 { // repeat_interval is 1h.
			t.Errorf("repeated %d times in 10 hours: %v", len(g.sent), g.sent)
		}
		// It notified again, and its clock is still in advance.
		sent[0].At, sent[0].ExpiresAt = sent[0].At.Add(time.Hour), sent[0].ExpiresAt.Add(time.Hour)
		if !g.dispatcher.Merge(sent) || g.dispatcher.Merge(sent) {
			t.Error("a new notification counts once")
		}
		other, _ := g.dispatcher.Since(0)
		for _, one := range other {
			if one.At.After(time.Now()) {
				t.Errorf("a notification of the future: %s", one.At)
			}
		}
		g.dispatcher.Close()
	})
}
