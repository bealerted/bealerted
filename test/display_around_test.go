package test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/display"
	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/status"
	"github.com/bealerted/bealerted/internal/watch"
)

// around writes what a screen shows besides the alerts.
func aroundOf(v display.View) string {
	parts := []string{}
	for _, p := range v.Programs {
		parts = append(parts, fmt.Sprintf("%s %s %t", p.Name, p.State, p.Known))
	}
	for _, i := range v.Incidents {
		parts = append(parts, fmt.Sprintf("#%d %q %s %s", i.ID, i.Title, i.Status, i.Level))
	}
	for _, m := range v.Maintenances {
		parts = append(parts, fmt.Sprintf("maintenance %d %q %t", m.ID, m.Title, m.Active))
	}
	for _, p := range v.Products {
		parts = append(parts, p.Title+" "+p.State)
	}
	return strings.Join(parts, "; ")
}

func (b *board) shows(screen, want string) {
	b.t.Helper()
	got := ""
	defer func() {
		if b.t.Failed() {
			b.t.Logf("the screen %s has: %s", screen, got)
		}
	}()
	waitFor(b.t, want, func() bool { got = aroundOf(b.view(screen)); return got == want })
}

// TestDisplayAround uses a real ba-incident and a real ba-status.
func TestDisplayAround(t *testing.T) {
	const a, c = `{"alertname":"A","host":"a"}`, `{"alertname":"C"}`
	s := newSite(t, a, c)
	servers := fmt.Sprintf("servers: [{name: main, url: %q}]\n", s.URL)
	team := startProgram(t, incident.Run, servers+fmt.Sprintf("database: {path: %q}\n", filepath.Join(t.TempDir(), "a.db")))
	customers := startProgram(t, status.Run, servers+`storage_path: ''
products:
  - {name: blog, title: Blog, unavailable: [{matchers: ['alertname="Z"']}]}
  - {name: shop, title: Shop, unavailable: [{matchers: ['alertname="A"']}], delay: 0s}
`)
	config := servers + fmt.Sprintf("incidents: {url: %q}\nstatus: {url: %q}\n", team.url, customers.url) + `screens:
  - name: all
  - {name: team, internal_details: true}
  - {name: alone, show: []}
  - {name: products, show: [products]}
  - {name: work, show: [maintenances]}
widgets: [{name: one, public: true}]
`
	b := startProgram(t, display.Run, config)
	waitFor(t, "the alerts", func() bool { return len(team.incidentAlerts().Alerts) == 2 && b.view("all").Alerts == 2 })
	const up = "ba-incident up true; ba-status up true"
	b.shows("all", up+"; Shop unavailable; Blog operational") // The worst first.

	const person = "someone"
	team.must("POST", "incidents", incident.Change{Title: "secret-disk", Level: "high", Text: "secret-text", Alerts: []string{alertKey(a)}, Author: person})
	team.must("POST", "incidents", incident.Change{Title: "secret-shop", Text: "We look at it", Public: true, PublicTitle: "Slow shop", Author: person})
	team.must("POST", "incidents/2/messages", incident.Change{Status: "identified", Text: "secret-cause", Author: person})
	now := time.Now()
	for _, m := range []incident.Change{
		{Title: "secret-later", PublicTitle: "Later", StartsAt: now.Add(48 * time.Hour), EndsAt: now.Add(49 * time.Hour)},
		{Title: "secret-soon", PublicTitle: "Soon", StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour)},
		{Title: "secret-now", StartsAt: now, EndsAt: now.Add(time.Hour)},
	} {
		m.Author, m.Servers = person, []string{"main"}
		equal := true
		m.Matchers = []watch.Matcher{{Name: "alertname", Value: "Other", IsEqual: &equal}}
		team.maintain("POST", "maintenances", m)
	}
	// The status is the one that was announced.
	const plans = `; maintenance 3 "" true; maintenance 2 "Soon" false`
	b.shows("all", up+`; #2 "Slow shop" investigating ; #1 ""  `+plans+"; Shop unavailable; Blog operational")
	b.shows("team", up+`; #2 "secret-shop" identified ; #1 "secret-disk" investigating high; maintenance 3 "secret-now" true; maintenance 2 "secret-soon" false; Shop unavailable; Blog operational`)
	b.shows("alone", "")
	b.shows("products", "ba-status up true; Shop unavailable; Blog operational")
	b.shows("work", "ba-incident up true"+plans)
	for name, want := range map[string]string{"all": "[1]", "team": "[1]", "alone": "[]", "work": "[]"} {
		if got := fmt.Sprint(b.view(name).Cards[0].Incidents); got != want {
			t.Errorf("incidents of the card on %s: %s, want %s", name, got, want)
		}
	}
	if v := b.view("all"); v.Incidents[1].CreatedAt.IsZero() || v.Products[0].Since.IsZero() {
		t.Errorf("no start: %+v", v)
	}
	for _, path := range []string{"screens/all", "screens/alone", "screens/work", "widgets/one"} {
		if _, body := b.ask("GET", "/api/ba-display/v1/"+path); strings.Contains(body, "secret") || strings.Contains(body, person) {
			t.Errorf("%s has internal details: %s", path, body)
		}
	}
	if _, body := b.ask("GET", "/api/ba-display/v1/widgets/one"); strings.Contains(body, "ba-incident") || strings.Contains(body, "Shop") {
		t.Errorf("a widget has more than its alerts: %s", body)
	}

	// An outage hides nothing, and says since when.
	team.stop()
	customers.stop()
	b.shows("all", `ba-incident down true; ba-status down true; #2 "Slow shop" investigating ; #1 ""  `+plans+"; Shop unavailable; Blog operational")
	if v := b.view("all"); v.Programs[0].Since.IsZero() || v.Programs[1].Since.IsZero() {
		t.Errorf("programs: %+v", v.Programs)
	}
	if _, body := b.ask("GET", "/api/ba-display/v1/screens/all"); strings.Contains(body, "127.0.0.1") || strings.Contains(body, "refused") {
		t.Errorf("the screen has the error: %s", body)
	}

	// A reload keeps what is known of the same programs, and only of them.
	b.configure(config + "images: [{name: new}]\n")
	b.reload()
	b.shows("products", "ba-status down true; Shop unavailable; Blog operational")
	b.configure(strings.Replace(config, customers.url, "http://127.0.0.1:1", 1) + "images: [{name: newer}]\n")
	b.reload()
	b.shows("products", "ba-status down false")
}

// TestDisplayAroundTime uses false programs, for what the real ones do rarely.
func TestDisplayAroundTime(t *testing.T) {
	var mu sync.Mutex
	answers := map[string]string{}
	set := func(path, answer string) { mu.Lock(); defer mu.Unlock(); answers[path] = answer }
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		user, password, _ := r.BasicAuth()
		answer, exists := answers[strings.TrimPrefix(r.URL.Path, "/x/api/")]
		switch {
		case user != "screen" || password != "secret":
			w.WriteHeader(http.StatusUnauthorized)
		case !exists:
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(answer))
		}
	}))
	t.Cleanup(other.Close)
	s := newSite(t)
	section := func(name, password string) string {
		return fmt.Sprintf("%s: {url: '%s/x', basic_auth: {username: screen, password: %s}}\n", name, other.URL, password)
	}
	b := startProgram(t, display.Run, fmt.Sprintf("servers: [{name: main, url: %q}]\n", s.URL)+section("incidents", "secret")+section("status", "wrong"))
	// Neither is what it must be. Without screens, the only one shows all.
	b.shows("main", "ba-incident down false; ba-status down false")
	if logs := b.logs.String(); !strings.Contains(logs, "check its address and its version") || !strings.Contains(logs, "check basic_auth") || strings.Contains(logs, "secret") {
		t.Errorf("logs: %s", logs)
	}
	// An older ba-incident has no createdAt. The maintenance ends while it no longer answers.
	set("ba-incident/v1/incidents/open", `{"incidents":[{"id":1,"title":"a","alerts":[]}]}`)
	set("ba-incident/v1/public", `{"incidents":[]}`)
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(time.RFC3339Nano) }
	set("ba-incident/v1/maintenances", fmt.Sprintf(`{"maintenances":[{"id":1,"publicTitle":"P","startsAt":%q,"endsAt":%q}]}`, at(-time.Hour), at(4*time.Second)))
	b.shows("main", `ba-incident up true; ba-status down false; #1 ""  ; maintenance 1 "P" true`)
	set("ba-incident/v1/public", `{}`)
	b.shows("main", `ba-incident down true; ba-status down false; #1 ""  ; maintenance 1 "P" true`)
	b.shows("main", `ba-incident down true; ba-status down false; #1 ""  `)
}
