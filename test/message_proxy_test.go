package test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/inventory"
)

// Envoy answers this when the server closed the connection after it received the request, or may have.
const envoy503 = "upstream connect error or disconnect/reset before headers. reset reason: connection termination"

// Nobody knows whether the report arrived: it is never sent again.
func TestInventoryReportBehindEnvoy(t *testing.T) {
	server, project, p := newCourier(t), newProjects(t, map[string]string{"/a": "1.1"}), newReportPlan(t)
	server.set(503, envoy503)
	p.change(func(state map[string]any) { state["versions"] = map[string][]string{"a": {"1.0"}} })
	config := p.configuration(server.URL, `services: [{name: a, version: {url: "`+project.URL+`/a"}}]`, "")
	for range 4 {
		b := startProgram(t, inventory.Run, config)
		waitFor(t, "a report", func() bool { l := b.report().Last; return l != nil && l.State != inventory.Sending })
		time.Sleep(1500 * time.Millisecond)
		b.stop()
		p.later(6 * time.Minute)
	}
	if n := len(server.received()); n != 1 {
		t.Errorf("bealerted received the same report %d times", n)
	}
}

// An unknown result is told, except when no server received the message.
func TestIncidentMessageBehindEnvoy(t *testing.T) {
	c := newCourier(t)
	b := startProgram(t, incident.Run, fmt.Sprintf("servers: [{name: a, url: %q}]\ndatabase: {path: %q}\npublic_receivers: [{receiver: team}]\n", c.URL, filepath.Join(t.TempDir(), "a.db")))
	for answer, want := range map[string]string{
		envoy503: "unknown",
		"upstream connect error or disconnect/reset before headers. reset reason: connection failure": "failed",
		"no healthy upstream": "failed",
	} {
		c.set(503, answer)
		i := b.must("POST", "incidents", incident.Change{Title: "a", Text: "b", Public: true, PublicTitle: "c", Destinations: []string{"team"}})
		if got := b.sent(i.ID); !strings.Contains(got, want) {
			t.Errorf("%s: the page tells %s, want %s", answer, got, want)
		}
	}
}
