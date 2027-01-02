package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/watch"
)

// An instance that ba-incident cannot reach for a while keeps the silence of a maintenance that is over.
func TestMaintenanceOtherInstance(t *testing.T) {
	t.Run("ended", func(t *testing.T) { t.Parallel(); testOtherInstance(t, 0) })
	// It comes back after the planned start.
	t.Run("canceled", func(t *testing.T) { t.Parallel(); testOtherInstance(t, 6*time.Second) })
}

func testOtherInstance(t *testing.T, startsIn time.Duration) {
	instances := [2]*running{}
	relays := [2]*relay{}
	for i := range instances {
		r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
		r.write("am.yml", "route: {receiver: a}\nreceivers: [{name: a}]\n")
		startStored(t, r)
		instances[i], relays[i] = r, newRelay(t, r.url)
	}
	b := startProgram(t, incident.Run, fmt.Sprintf("servers: [{name: a, urls: [%q, %q]}]\ndatabase: {path: %q}\n", relays[0].URL, relays[1].URL, t.TempDir()+"/a.db"))
	starts, active, over := time.Now().Add(startsIn), "active", "over"
	if startsIn > 0 {
		active, over = "planned", "canceled"
	}
	m := b.maintain("POST", "maintenances", incident.Change{Title: "Work", Matchers: []watch.Matcher{{Name: "db", Value: "1"}}, Servers: []string{"a"}, StartsAt: starts, EndsAt: time.Now().Add(time.Hour)})
	b.waitMuting(m.ID, active+" a=set")
	relays[0].down.Store(true)
	b.maintain("POST", fmt.Sprintf("maintenances/%d/end", m.ID), incident.Change{})
	b.waitMuting(m.ID, over+" a=removed")
	// Someone mutes the same alerts again, with the same comment: this one stays.
	again := silencesOf(t, instances[0].url, "Work")[0]
	again.ID, again.StartsAt, again.EndsAt = "", starts, time.Now().Add(2*time.Hour)
	createOn(t, instances[0].url, again)
	if startsIn > 0 {
		time.Sleep(time.Until(starts) + time.Second)
	}
	relays[0].down.Store(false)
	relays[1].down.Store(true)
	waitForLong(t, "the end on the first instance", func() bool { return len(silencesOf(t, instances[0].url, "Work")) == 1 })
	time.Sleep(2 * time.Second)
	if list := silencesOf(t, instances[0].url, "Work"); len(list) != 1 || !list[0].EndsAt.After(time.Now().Add(90*time.Minute)) {
		t.Errorf("the new silence does not stay: %+v", list)
	}
	if got := b.muting(m.ID); got != over+" a=removed" {
		t.Error(got)
	}
}

func createOn(t *testing.T, server string, s watch.ServerSilence) {
	t.Helper()
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Post(server+"/api/v2/silences", "application/json", bytes.NewReader(body)) //nolint:gosec,noctx // A server of the test.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != 200 {
		t.Fatal(response.Status)
	}
}
