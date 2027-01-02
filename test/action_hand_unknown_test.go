package test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// What is not known may be a part of the maintenance.
func TestActionHandMaintenanceUnknown(t *testing.T) {
	t.Parallel()
	answer := `{"maintenances":[{"id":7,"title":"Cables","matchers":[{"name":"instance","value":"node-1"}],"startsAt":"2020-01-01T00:00:00Z","endsAt":"2999-01-01T00:00:00Z"}]}`
	incidents := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	t.Cleanup(incidents.Close)
	s := newSite(t, stuck)
	path, runs := script(t, "")
	b := startByHand(t, s.config("  - {name: a, by_hand: true, "+whenStuck+"command: ["+path+"]}\n")+"incidents: {url: '"+incidents.URL+"'}\n")
	waitFor(t, "the maintenance", func() bool { return strings.Contains(b.actions()["a"].ByHand.Refused, "#7") })
	s.change(func() { s.alerts = "503" })
	waitFor(t, "the outage", func() bool { return b.actions()["a"].State == "unknown" })
	status, text := b.runNow(b.actions()["a"].ByHand.ID)
	time.Sleep(300 * time.Millisecond)
	if status != 409 || runs() != 0 {
		t.Errorf("status %d %s, %d runs during the maintenance, refused: %q", status, text, runs(), b.actions()["a"].ByHand.Refused)
	}
}
