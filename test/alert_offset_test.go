package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An offset of +24:00 can be read, but not written in JSON: one such alert must not hide the others.
func TestAlertOffset(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	r.write("am.yml", "route: {receiver: ops, group_by: [team], group_wait: 0s, group_interval: 1s}\nreceivers: [{name: ops, webhook_configs: [{url: '"+server.URL+"'}]}]\n")
	startStored(t, r)
	r.post(`[{"labels": {"alertname": "Odd", "team": "web"}, "startsAt": "2026-12-30T10:00:00+24:00", "endsAt": "2099-01-01T00:00:00-24:00"}]`)
	waitFor(t, "the odd alert", func() bool { return len(server.all()) == 1 })
	r.post(`[{"labels": {"alertname": "Serious", "team": "web"}}]`)
	waitFor(t, "the other one of its group", func() bool { return len(server.all()) == 2 })
	for _, path := range []string{"/api/v2/alerts", "/api/v2/alerts/groups"} {
		if status, body := r.request("GET", path); status != 200 || !strings.Contains(body, "Serious") || !strings.Contains(body, "2026-12-29T10:00:00Z") || !strings.Contains(body, "2099-01-02T00:00:00Z") {
			t.Errorf("%s: %d %s", path, status, body)
		}
	}
	// Outside of the years of JSON, it is refused alone.
	if _, body := r.send("POST", "/api/v2/alerts", `[{"labels": {"alertname": "Last"}, "endsAt": "9999-12-31T23:30:00-01:00"}, {"labels": {"alertname": "Next"}}]`); !strings.Contains(body, "outside of the years 0 to 9999") {
		t.Errorf("year 10000: %s", body)
	}
	waitFor(t, "the alert sent with it", func() bool { _, body := r.request("GET", "/api/v2/alerts"); return strings.Contains(body, "Next") })
	r.stop()
	if content, err := os.ReadFile(filepath.Join(r.dir, "state", "alerts.json")); err != nil || !strings.Contains(string(content), "Serious") {
		t.Errorf("alerts.json: %v, %s", err, content)
	}
}

// The times of a silence are written in UTC too.
func TestSilenceOffset(t *testing.T) {
	r := storedRunning(t, newChatServer(t).URL)
	startStored(t, r)
	now := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02T15:04:05")
	later := time.Now().UTC().Add(time.Hour).Format("2006-01-02T15:04:05")
	status, body := r.send("POST", "/api/v2/silences", `{"matchers":[{"name":"a","value":"b","isRegex":false}],"startsAt":"`+now+`-24:00","endsAt":"`+later+`-24:00","createdBy":"me","comment":"c"}`)
	if status != 200 {
		t.Fatalf("%d %s", status, body)
	}
	if status, body := r.request("GET", "/api/v2/silences"); status != 200 || !strings.Contains(body, `"createdBy":"me"`) {
		t.Errorf("%d %s", status, body)
	}
}
