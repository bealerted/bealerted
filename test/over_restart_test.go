package test

import (
	"testing"
	"testing/synctest"
	"time"
)

// resumed continues a grouping as the service does with its files.
func resumed(t *testing.T, old *grouping, config string) *grouping {
	alerts, sent := old.dispatcher.Snapshot()
	over := old.dispatcher.Over()
	old.dispatcher.Close()
	g := newGrouping(t, config)
	g.start, g.extra = old.start, old.extra
	known, waiting := g.store.Restore(alerts, nil, time.Now())
	g.dispatcher.Restore(sent)
	g.dispatcher.Await(waiting)
	g.dispatcher.Resume(known)
	g.dispatcher.ResumeOver(over)
	return g
}

// The end was notified by the other instance while this one was stopped.
func TestOverTwoRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := newGrouping(t, routing("")), newGrouping(t, routing(""))
		a.fire("A")
		a.want(time.Minute, "30s ops A: first notification")
		_, sent := a.dispatcher.Snapshot()
		b.fire("A")
		b.dispatcher.Merge(sent)
		time.Sleep(time.Minute)
		b.fire("A!")
		b.want(5*time.Minute, "6m30s ops A!: all alerts resolved")
		ended, _ := b.dispatcher.Since(0)
		a = resumed(t, a, routing(""))
		a.dispatcher.Merge(ended)
		a.want(time.Minute)
		a = resumed(t, a, routing(""))
		a.dispatcher.Merge(ended)
		a.want(time.Hour)
		a.dispatcher.Close()
		b.dispatcher.Close()
	})
}
