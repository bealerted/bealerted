package test

import (
	"fmt"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/watch"
)

// An instance that ba-incident cannot reach for a while keeps the silence of a maintenance that is over.
func TestMaintenanceOtherInstance(t *testing.T) {
	instances := [2]*running{}
	relays := [2]*relay{}
	for i := range instances {
		r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
		r.write("am.yml", "route: {receiver: a}\nreceivers: [{name: a}]\n")
		startStored(t, r)
		instances[i], relays[i] = r, newRelay(t, r.url)
	}
	b := startProgram(t, incident.Run, fmt.Sprintf("servers: [{name: a, urls: [%q, %q]}]\ndatabase: {path: %q}\n", relays[0].URL, relays[1].URL, t.TempDir()+"/a.db"))
	m := b.maintain("POST", "maintenances", incident.Change{Title: "Work", Matchers: []watch.Matcher{{Name: "db", Value: "1"}}, Servers: []string{"a"}, StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour)})
	b.waitMuting(m.ID, "active a=set")
	relays[0].down.Store(true)
	b.maintain("POST", fmt.Sprintf("maintenances/%d/end", m.ID), incident.Change{})
	b.waitMuting(m.ID, "over a=removed")
	relays[0].down.Store(false)
	relays[1].down.Store(true)
	waitForLong(t, "the end on the first instance", func() bool { return len(silencesOf(t, instances[0].url, "Work")) == 0 })
	if got := b.muting(m.ID); got != "over a=removed" {
		t.Error(got)
	}
}
