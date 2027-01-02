package test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/dispatch"
)

// The alert that the fallback knows has no news yet after a restart: nobody knows whether it is over.
func TestFallbackRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		before := newGrouping(t, fallbackRouting)
		before.send = func(_ context.Context, n dispatch.Notification) error {
			if n.Receiver == "ops" {
				return errors.New("refused")
			}
			return nil
		}
		before.fire("A")
		before.want(time.Minute, "30s ops A: first notification", "30s spare A: first notification")
		alerts, sent := before.dispatcher.Snapshot()
		before.dispatcher.Close()

		g := newGrouping(t, fallbackRouting)
		g.dispatcher.Restore(sent)
		g.dispatcher.Await(alerts)
		g.fire("B")
		g.want(10*time.Minute, "30s ops B: first notification")
		g.fire("A!")
		g.want(5*time.Minute, "10m30s ops A!,B: some alerts resolved", "10m30s spare A!: all alerts resolved")
	})
}
