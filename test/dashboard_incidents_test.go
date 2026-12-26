package test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/incident"
)

// alertKey is the identifier of an alert in all the programs: labels are sorted by name in JSON.
func alertKey(labels string) string {
	sum := sha256.Sum256([]byte(labels))
	return hex.EncodeToString(sum[:8])
}

// newIncident sends an incident to ba-dashboard, and returns the status with the answer.
func (b *board) newIncident(one dashboard.NewIncident) string {
	b.t.Helper()
	body, err := json.Marshal(one)
	if err != nil {
		b.t.Fatal(err)
	}
	status, answer := b.post("incidents", string(body))
	return fmt.Sprintf("%d %s", status, answer)
}

// openIncidents writes the incidents of the page, such as "#1 Title: 2".
func (b *board) openIncidents() string {
	b.t.Helper()
	view := b.page().Incidents
	if view == nil {
		return "none"
	}
	lines := []string{}
	for _, i := range view.Open {
		lines = append(lines, fmt.Sprintf("#%d %s: %d", i.ID, i.Title, len(i.Alerts)))
	}
	return strings.Join(lines, ", ")
}

func TestDashboardIncidents(t *testing.T) {
	const a, c, e = `{"alertname":"A"}`, `{"alertname":"C"}`, `{"alertname":"E"}`
	s := newSite(t, a, c)
	users := func(all ...string) string {
		text := "accounts: {users: ["
		for _, one := range all {
			name, role, _ := strings.Cut(one, " ")
			text += fmt.Sprintf("{name: %s, password_hash: %q, role: %s},", name, hashed(t, "one"), role)
		}
		return text + "]}\n"
	}
	servers := fmt.Sprintf("servers: [{name: main, url: %q}]\n", s.URL)
	tickets := startProgram(t, incident.Run, users("board editor", "reader viewer")+servers+fmt.Sprintf("database: {path: %q}\n", filepath.Join(t.TempDir(), "a.db")))
	tickets.user, tickets.passwd = "board", "one"
	section := func(user, password string) string {
		return fmt.Sprintf("incidents: {url: %q, external_url: 'https://incidents.example.com/x/', basic_auth: {username: %s, password: %s}}\n", tickets.url, user, password)
	}
	accounts := users("ann editor", "bob viewer")
	b := startBoard(t, accounts+servers+section("board", "one"))
	b.user, b.passwd = "ann", "one"
	waitFor(t, "the alerts", func() bool {
		return len(b.page().Alerts) == 2 && b.page().Incidents.Error == "" && len(tickets.incidentAlerts().Alerts) == 2
	})
	if got := b.page().Incidents.ExternalURL; got != "https://incidents.example.com/x" {
		t.Errorf("address: %s", got)
	}

	// One without alert says nothing to this page.
	tickets.must("POST", "incidents", incident.Change{Title: "Elsewhere"})
	one := dashboard.NewIncident{Title: "Slow <b>shop", Level: "high", Text: "I look at it", Alerts: []string{alertKey(a)}, CreatedBy: "someone else"}
	b.user = "bob"
	if got := b.newIncident(one); got != `403 "your account can only read"` {
		t.Errorf("a viewer: %s", got)
	}
	b.user = "ann"
	if got := b.newIncident(one); got != `200 {"id":2}` {
		t.Fatalf("creation: %s", got)
	}
	if got := b.openIncidents(); got != "#2 Slow <b>shop: 1" { // At once.
		t.Errorf("open: %s", got)
	}
	made := tickets.must("GET", "incidents/2", incident.Change{})
	if made.Level != "high" || made.CreatedBy != "ann, through board" || len(made.Alerts) != 1 || made.Alerts[0].Name != "A" ||
		incidentLog(made) != "created by ann, through board investigating\nmessage by ann, through board: I look at it" {
		t.Errorf("incident: %+v\n%s", made, incidentLog(made))
	}

	many := make([]string, 501)
	for i := range many {
		many[i] = fmt.Sprint(i)
	}
	for name, test := range map[string]struct {
		one  dashboard.NewIncident
		want string
	}{
		"in another incident": {dashboard.NewIncident{Title: "x", Alerts: []string{alertKey(c), alertKey(a)}}, `502 "the alert A is already in the incident #2"`},
		"no alert":            {dashboard.NewIncident{Title: "x"}, `400 "invalid request: choose at least one alert"`},
		"no title":            {dashboard.NewIncident{Alerts: []string{alertKey(c)}}, `502 "a title is required"`},
		"a level":             {dashboard.NewIncident{Title: "x", Level: "red", Alerts: []string{alertKey(c)}}, `502 "unknown level, want critical, high, medium, low"`},
		"twice":               {dashboard.NewIncident{Title: "x", Alerts: []string{alertKey(c), alertKey(c)}}, `502 "an alert is given twice"`},
		"too many":            {dashboard.NewIncident{Title: "x", Alerts: many}, `502 "500 alerts at most"`},
		"over":                {dashboard.NewIncident{Title: "x", Alerts: []string{alertKey(e)}}, `502 "an alert no longer fires, or ba-incident does not read its server: look at the alerts again"`},
	} {
		if got := b.newIncident(test.one); got != test.want {
			t.Errorf("%s: %s", name, got)
		}
	}
	if status, answer := b.post("incidents", "{"); status != 400 {
		t.Errorf("not JSON: %d %s", status, answer)
	}

	// ba-dashboard can know an alert before ba-incident, which then reads it.
	s.fire(a, c, e)
	if got := b.newIncident(dashboard.NewIncident{Title: "New", Alerts: []string{alertKey(e)}}); got != `200 {"id":3}` {
		t.Errorf("a new alert: %s", got)
	}

	// A resolved incident no longer has its alerts.
	tickets.must("POST", "incidents/2/messages", incident.Change{Status: "resolved"})
	waitFor(t, "the end", func() bool { return b.openIncidents() == "#3 New: 1" })

	reload := func(content string) {
		t.Helper()
		b.configure(content)
		b.reload()
	}
	last := dashboard.NewIncident{Title: "x", Alerts: []string{alertKey(c)}}
	reload(accounts + servers + "read_only: true\n" + section("board", "one"))
	waitFor(t, "read-only", func() bool { return b.page().ReadOnly })
	if got := b.newIncident(last); got != `403 "this ba-dashboard is read-only"` {
		t.Errorf("read-only: %s", got)
	}
	reload(accounts + servers + section("reader", "one"))
	waitFor(t, "a reader", func() bool { return !b.page().ReadOnly && b.openIncidents() == "#3 New: 1" })
	if got := b.newIncident(last); got != `502 "ba-incident refuses the account of ba-dashboard: it needs the role editor"` {
		t.Errorf("a reader: %s", got)
	}
	reload(accounts + servers + section("board", "wrong"))
	waitFor(t, "a wrong password", func() bool { return strings.Contains(b.page().Incidents.Error, "check basic_auth") })
	reload(accounts + servers)
	waitFor(t, "no ba-incident", func() bool { return b.openIncidents() == "none" })
	if got := b.newIncident(last); got != `502 "the configuration has no incidents"` {
		t.Errorf("without ba-incident: %s", got)
	}
	reload(accounts + servers + section("board", "one"))
	waitFor(t, "ba-incident again", func() bool { return b.openIncidents() == "#3 New: 1" })
	tickets.stop()
	waitFor(t, "an outage", func() bool { return b.page().Incidents.Error != "" })
	if got := b.openIncidents(); got != "#3 New: 1" { // Nothing tells that they are over.
		t.Errorf("during an outage: %s", got)
	}
	reload(accounts + servers + "read_only: true\n" + section("board", "one"))
	waitFor(t, "reload during an outage", func() bool { return b.page().ReadOnly && b.page().Incidents.Error != "" })
	if got := b.openIncidents(); got != "#3 New: 1" {
		t.Errorf("after reload during an outage: %s", got)
	}
	reload(accounts + servers + section("board", "one"))
	waitFor(t, "writable again", func() bool { return !b.page().ReadOnly && b.page().Incidents.Error != "" })
	if got := b.newIncident(last); !strings.HasPrefix(got, "502 ") || strings.Contains(got, "nobody knows") {
		t.Errorf("during an outage: %s", got) // It is certain: there was no connection.
	}
}

// Without accounts, the person gives a name, as for the silences.
func TestDashboardIncidentAuthor(t *testing.T) {
	const a = `{"alertname":"A"}`
	s := newSite(t, a)
	servers := fmt.Sprintf("servers: [{name: main, url: %q}]\n", s.URL)
	tickets := startProgram(t, incident.Run, servers+fmt.Sprintf("database: {path: %q}\n", filepath.Join(t.TempDir(), "a.db")))
	b := startBoard(t, servers+fmt.Sprintf("incidents: {url: %q}\n", tickets.url))
	one := dashboard.NewIncident{Title: "x", Alerts: []string{alertKey(a)}, CreatedBy: " "}
	if got := b.newIncident(one); got != `400 "invalid request: createdBy is required"` {
		t.Errorf("no name: %s", got)
	}
	one.CreatedBy = strings.Repeat("é", 101)
	if got := b.newIncident(one); !strings.HasPrefix(got, "502 ") || !strings.Contains(got, "100 characters at most") {
		t.Errorf("a long name: %s", got)
	}
	one.CreatedBy = "alex"
	if got := b.newIncident(one); got != `200 {"id":1}` {
		t.Fatalf("creation: %s", got)
	}
	if got := tickets.must("GET", "incidents/1", incident.Change{}).CreatedBy; got != "alex" {
		t.Errorf("author: %s", got)
	}
}

func TestDashboardIncidentLost(t *testing.T) {
	s := newSite(t, `{"alertname":"A"}`)
	var received atomic.Int32
	var mode atomic.Value
	mode.Store("lost")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if mode.Load() == "old" { // As ba-incident 0.13.
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"error":"this incident does not exist"}`)
				return
			}
			_, _ = io.WriteString(w, `{"incidents":[]}`)
			return
		}
		received.Add(1)
		switch mode.Load() {
		case "lost":
			panic(http.ErrAbortHandler)
		case "proxy":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "<html>")
		case "negative":
			_, _ = io.WriteString(w, `{"id":-1}`)
		case "other":
			_, _ = io.WriteString(w, `{}`)
		case "saved":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"your change is saved, but\u001b"}`)
		}
	}))
	t.Cleanup(fake.Close)
	b := startBoard(t, fmt.Sprintf("servers: [{name: main, url: %q}]\nincidents: {url: %q}\n", s.URL, fake.URL))
	waitFor(t, "the first read", func() bool { return b.page().Incidents.Error == "" })
	for i, test := range []struct{ mode, want string }{
		{"lost", "nobody knows whether the incident is created"}, {"proxy", "nobody knows whether the incident is created"},
		{"negative", "nobody knows whether the incident is created"}, {"other", "nobody knows whether the incident is created"}, {"saved", "your change is saved, but"},
	} {
		mode.Store(test.mode)
		got := b.newIncident(dashboard.NewIncident{Title: "x", Alerts: []string{"a"}, CreatedBy: "alex"})
		if !strings.HasPrefix(got, "502 ") || !strings.Contains(got, test.want) || strings.Contains(got, `\u001b`) || int(received.Load()) != i+1 {
			t.Errorf("%s: %s, received %d times", test.mode, got, received.Load())
		}
	}
	mode.Store("old")
	waitFor(t, "an old version", func() bool { return strings.Contains(b.page().Incidents.Error, "0.14.0 or later") })
}

func TestDashboardIncidentInvalid(t *testing.T) {
	s := newSite(t, `{"alertname":"A"}`)
	var invalid atomic.Bool
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if invalid.Load() {
			_, _ = io.WriteString(w, `{"incidents":[null]}`)
			return
		}
		_, _ = io.WriteString(w, `{"incidents":[{"id":1,"title":"Slow","alerts":["a"]}]}`)
	}))
	t.Cleanup(fake.Close)
	b := startBoard(t, fmt.Sprintf("servers: [{name: main, url: %q}]\nincidents: {url: %q}\n", s.URL, fake.URL))
	waitFor(t, "the first incident", func() bool { return b.openIncidents() == "#1 Slow: 1" })
	invalid.Store(true)
	waitFor(t, "a malformed incident", func() bool { return b.page().Incidents.Error != "" || b.openIncidents() == "" })
	if got := b.openIncidents(); got != "#1 Slow: 1" {
		t.Errorf("after a malformed reply: %s", got)
	}
}
