package test

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/status"
	"github.com/bealerted/bealerted/internal/watch"
)

func TestIncidentPublic(t *testing.T) {
	testIncidentPublic(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`)
}

func (b *board) public(query string) incident.Public {
	b.t.Helper()
	response, body := b.ask("GET", incidentAPI+"public"+query)
	var p incident.Public
	if err := json.Unmarshal([]byte(body), &p); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return p
}

// Keep follow-up tasks in a separate database. The database integration
// suite reuses the public fixture before checking an empty task list.
func TestIncidentPublicFollowUp(t *testing.T) {
	server := newFakeServer(t, "[]")
	b := startProgram(t, incident.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
database: {path: "`+filepath.Join(t.TempDir(), "follow.db")+`"}
`)
	one := b.must("POST", "incidents", incident.Change{Title: "secret-title", Text: "Investigating", Public: true, PublicTitle: "Slow shop"})
	b.must("POST", "incidents/"+strconv.FormatInt(one.ID, 10)+"/messages", incident.Change{Status: "resolved"})
	// The team can read the follow-up on a published incident. Its details
	// must stay out of both the public API and the customer exports below.
	if status, _, answer := b.review("PUT", one.ID, incident.Change{Summary: "secret-summary", Cause: "secret-root", Next: "secret-next"}); status != 200 {
		t.Fatalf("review: status %d: %s", status, answer)
	}
	tasks := "incidents/" + strconv.FormatInt(one.ID, 10) + "/tasks"
	if status, _, answer := b.task("POST", tasks, incident.Change{Title: "secret-task", Person: "secret-owner", Due: "2199-01-31"}); status != 200 {
		t.Fatalf("task: status %d: %s", status, answer)
	}
	if status, review, _ := b.review("GET", one.ID, incident.Change{}); status != 200 || review.Cause != "secret-root" || len(review.Incident.Tasks) != 1 || review.Incident.Tasks[0].Person != "secret-owner" {
		t.Fatalf("missing team follow-up: status %d, review %+v", status, review)
	}
	page := startProgram(t, status.Run, statusWith(server, b.url, ""))
	waitFor(t, "the public incidents", func() bool { return !page.products().IncidentsUnknown })
	for path, source := range map[string]*board{incidentAPI + "public": b, statusAPI + "status": page, feedPath: page} {
		response, body := source.ask("GET", path)
		if response.StatusCode != 200 || !strings.Contains(body, "Slow shop") || strings.Contains(body, "secret-") {
			t.Errorf("%s: status %d: %s", path, response.StatusCode, body)
		}
	}
}

// publicLog writes an incident on a line, such as "Slow (monitoring): investigating a, monitoring b".
func publicLog(p incident.Public, title string) string {
	for _, i := range p.Incidents {
		if i.Title != title {
			continue
		}
		var messages []string
		for _, m := range i.Messages {
			messages = append(messages, m.Status+" "+m.Text)
		}
		line := i.Title + " (" + i.Status
		if !i.ResolvedAt.IsZero() {
			line += ", over"
		}
		return line + "): " + strings.Join(messages, ", ")
	}
	return ""
}

func testIncidentPublic(t *testing.T, database string) {
	server := newFakeServer(t, "[]")
	b := startProgram(t, incident.Run, `servers: [{name: secret-server, url: "`+server.URL+`/prefix"}]
database: `+database+"\n")
	const a = "alex"
	path := func(id int64) string { return "incidents/" + strconv.FormatInt(id, 10) + "/messages" }
	expect := func(title, want string) {
		t.Helper()
		if got := publicLog(b.public(""), title); got != want {
			t.Errorf("public = %q, want %q", got, want)
		}
	}

	hidden := b.must("POST", "incidents", incident.Change{Title: "secret-title", Text: "secret-text", Author: a})
	one := b.must("POST", "incidents", incident.Change{Title: "secret-disk", Text: "We look at it", Public: true, PublicTitle: "Slow shop", Author: a})
	expect("Slow shop", "Slow shop (investigating): investigating We look at it")

	// A change that was not announced is not told.
	b.must("POST", path(one.ID), incident.Change{Status: "identified", Text: "secret-cause", Author: a})
	expect("Slow shop", "Slow shop (investigating): investigating We look at it")
	b.must("POST", path(one.ID), incident.Change{Text: "Found", Public: true, PublicTitle: "Slow online shop", Author: a})
	expect("Slow online shop", "Slow online shop (identified): investigating We look at it, identified Found")

	// The end is.
	b.must("POST", path(one.ID), incident.Change{Status: "resolved", Author: a})
	expect("Slow online shop", "Slow online shop (resolved, over): investigating We look at it, identified Found")
	// Opened again without a public message: the customers know of the last one.
	b.must("POST", path(one.ID), incident.Change{Status: "monitoring", Author: a})
	expect("Slow online shop", "Slow online shop (identified): investigating We look at it, identified Found")
	b.must("POST", path(one.ID), incident.Change{Status: "resolved", Text: "Done", Public: true, PublicTitle: "Slow online shop", Author: a})
	b.must("POST", path(one.ID), incident.Change{Status: "monitoring", Author: a})
	expect("Slow online shop", "Slow online shop (resolved, over): investigating We look at it, identified Found, resolved Done")
	b.must("POST", path(one.ID), incident.Change{Status: "resolved", Author: a})
	if got := publicLog(b.public("?since="+url.QueryEscape(in(time.Hour))), "Slow online shop"); got != "" {
		t.Errorf("resolved before: %s", got)
	}
	if response, _ := b.ask("GET", incidentAPI+"public?since=yesterday"); response.StatusCode != 400 {
		t.Errorf("since: status %d", response.StatusCode)
	}
	// Without a public title, there is nothing to call it: the one of the team is never told.
	b.must("POST", path(hidden.ID), incident.Change{Text: "Public, without a title", Public: true, Author: a})
	if _, body := b.ask("GET", incidentAPI+"public"); strings.Contains(body, "Public, without a title") {
		t.Errorf("without a public title: %s", body)
	}

	yes := true
	plan := incident.Change{
		Title: "secret-work", Text: "secret-plan", PublicTitle: "New payments", PublicText: "Payments\nstop", Servers: []string{"secret-server"},
		Matchers: []watch.Matcher{{Name: "secret-label", Value: "x", IsEqual: &yes}}, StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(2 * time.Hour),
	}
	m := b.maintain("POST", "maintenances", plan)
	private := plan
	private.PublicTitle, private.PublicText = "", ""
	b.maintain("POST", "maintenances", private)
	p := b.public("")
	if len(p.Maintenances) != 1 || p.Maintenances[0].Title != "New payments" || p.Maintenances[0].Text != "Payments\nstop" || !p.Maintenances[0].StartsAt.Equal(m.StartsAt) || !p.Maintenances[0].EndsAt.Equal(m.EndsAt) {
		t.Errorf("maintenances = %+v", p.Maintenances)
	}
	if m.PublicTitle != "New payments" || m.PublicText != "Payments\nstop" {
		t.Errorf("maintenance = %+v", m)
	}
	if response, body := b.ask("GET", incidentAPI+"public"); response.StatusCode != 200 || !strings.Contains(body, "Slow online shop") || strings.Contains(body, "secret") || strings.Contains(body, `"`+a+`"`) {
		t.Errorf("the customers see what is for the team: %s", body)
	}
	// Check the complete exports too, including fields outside the public JSON model.
	t.Run("customer feeds", func(t *testing.T) {
		page := startProgram(t, status.Run, statusWith(server, b.url, ""))
		waitFor(t, "the public incidents", func() bool { return !page.products().IncidentsUnknown })
		for path, want := range map[string][]string{
			statusAPI + "status": {"Slow online shop", "New payments"},
			feedPath:             {"Slow online shop", "We look at it", "New payments"},
			calendarPath:         {"SUMMARY:New payments", `DESCRIPTION:Payments\nstop`},
		} {
			response, body := page.ask("GET", path)
			if response.StatusCode != 200 {
				t.Fatalf("%s: status %d", path, response.StatusCode)
			}
			for _, text := range want {
				if !strings.Contains(body, text) {
					t.Errorf("%s: missing %q", path, text)
				}
			}
			for _, text := range []string{"secret-", a, "Public, without a title"} {
				if strings.Contains(body, text) {
					t.Errorf("%s: unexpected team content %q", path, text)
				}
			}
		}
	})
	plan.PublicTitle = "Payments"
	b.maintain("PUT", "maintenances/"+strconv.FormatInt(m.ID, 10), plan)
	if p := b.public(""); len(p.Maintenances) != 1 || p.Maintenances[0].Title != "Payments" {
		t.Errorf("changed: %+v", p.Maintenances)
	}
	b.maintain("POST", "maintenances/"+strconv.FormatInt(m.ID, 10)+"/end", incident.Change{})
	if p := b.public(""); len(p.Maintenances) != 0 {
		t.Errorf("canceled: %+v", p.Maintenances)
	}
	private.PublicText = "a"
	body, err := json.Marshal(private)
	if err != nil {
		t.Fatal(err)
	}
	if response, answer := b.logged(nil, "POST", incidentAPI+"maintenances", strings.Replace(string(body), `"author":""`, `"author":"a"`, 1)); response.StatusCode != 400 || !strings.Contains(answer, "a public title is required") {
		t.Errorf("a text without a title: status %d: %s", response.StatusCode, answer)
	}
}

// ba-status shows what a real ba-incident gives, and keeps it when it stops.
func TestStatusIncidents(t *testing.T) {
	server := newFakeServer(t, "[]")
	hash := hashed(t, "hello")
	own := startProgram(t, incident.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]
database: {path: "`+filepath.Join(t.TempDir(), "a.db")+`"}
accounts: {users: [{name: sam, password_hash: "`+hash+`"}, {name: alex, password_hash: "`+hash+`", role: editor}]}
`)
	relay := newRelay(t, own.url)
	config := func(password, more string) string {
		return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
products: [{name: shop, degraded: [{matchers: [a=b]}]}]
incidents: {url: "` + relay.URL + `", basic_auth: {username: sam, password: ` + password + `}` + more + "}\n"
	}
	b := startProgram(t, status.Run, config("wrong", ""))
	waitFor(t, "the refusal", func() bool { return strings.Contains(b.logs.String(), "it refuses the password") })
	if v := b.products(); !v.IncidentsUnknown || v.Incidents == nil {
		t.Errorf("never read: %+v", v)
	}
	b.configure(config("hello", ""))
	b.reload()
	waitFor(t, "the first answer", func() bool { return !b.products().IncidentsUnknown })
	if v := b.products(); len(v.Incidents) != 0 || len(v.Maintenances) != 0 {
		t.Errorf("empty: %+v", v)
	}

	login, answer := own.logged(nil, "POST", incidentAPI+"login", `{"user":"alex","password":"hello"}`)
	if login.StatusCode != 200 {
		t.Fatalf("login: %s", answer)
	}
	cookie := login.Cookies()[0]
	send := func(method, path string, c incident.Change) {
		t.Helper()
		body, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if response, answer := own.logged(cookie, method, incidentAPI+path, string(body)); response.StatusCode != 200 {
			t.Fatalf("%s: status %d: %s", path, response.StatusCode, answer)
		}
	}
	yes := true
	send("POST", "incidents", incident.Change{Title: "team only", Text: "We look at <it>", Public: true, PublicTitle: "Slow & shop"})
	send("POST", "incidents/1/messages", incident.Change{Text: "Found", Public: true, PublicTitle: "Slow & shop", Status: "identified"})
	send("POST", "maintenances", incident.Change{
		Title: "team only", PublicTitle: "Payments", PublicText: "They stop", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "a", Value: "x", IsEqual: &yes}},
		StartsAt: time.Now(), EndsAt: time.Now().Add(5 * time.Second),
	})
	waitFor(t, "the incident", func() bool { v := b.products(); return len(v.Incidents) == 1 && len(v.Maintenances) == 1 })
	v := b.products()
	if i := v.Incidents[0]; i.Title != "Slow & shop" || i.Status != "identified" || len(i.Messages) != 2 || i.Messages[0].Text != "Found" || i.Messages[1].Status != "investigating" {
		t.Errorf("incident = %+v", i)
	}
	if m := v.Maintenances[0]; !m.Active || m.Title != "Payments" || m.Text != "They stop" {
		t.Errorf("maintenance = %+v", m)
	}
	_, page := b.ask("GET", "/ba-status/")
	for _, want := range []string{"<h2>Incidents</h2>", "<h3>Slow &amp; shop</h3>", "We look at &lt;it&gt;", "<b>Identified</b>", "<h2>Planned maintenances</h2>", "<b>In progress</b>", "All products are operational"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %q:\n%s", want, page)
		}
	}
	if strings.Contains(page, "team only") || strings.Contains(page, "alex") || strings.Contains(page, "Resolved incidents") {
		t.Errorf("page:\n%s", page)
	}

	// An outage of ba-incident: its messages remain, and a maintenance still ends.
	relay.down.Store(true)
	waitFor(t, "the end of the maintenance", func() bool { return len(b.products().Maintenances) == 0 })
	if v := b.products(); len(v.Incidents) != 1 || v.IncidentsUnknown {
		t.Errorf("short outage: %+v", v)
	}
	if _, body := b.logged(nil, "GET", "/metrics", ""); !strings.Contains(body, "\nba_status_incidents_up 0\n") {
		t.Error("the metrics do not tell the outage")
	}
	relay.down.Store(false)
	send("POST", "incidents/1/messages", incident.Change{Status: "resolved"})
	waitFor(t, "the end", func() bool { v := b.products(); return len(v.Incidents) == 1 && !v.Incidents[0].ResolvedAt.IsZero() })
	if _, page = b.ask("GET", "/ba-status/"); !strings.Contains(page, "<h2>Resolved incidents</h2>") || strings.Contains(page, "<h2>Incidents</h2>") {
		t.Errorf("resolved:\n%s", page)
	}

	// Nothing of the past, then no ba-incident at all.
	b.configure(config("hello", ", history: 0"))
	b.reload()
	waitFor(t, "no history", func() bool { v := b.products(); return len(v.Incidents) == 0 && !v.IncidentsUnknown })
	b.configure(strings.Split(config("hello", ""), "incidents:")[0])
	b.reload()
	if v := b.products(); v.IncidentsUnknown || v.Incidents == nil || v.Maintenances == nil {
		t.Errorf("without ba-incident: %+v", v)
	}
	// Another program.
	b.configure(strings.Replace(config("hello", ""), relay.URL, server.URL, 1))
	b.reload()
	waitFor(t, "the refusal", func() bool { return strings.Contains(b.logs.String(), "it has no public content") })
}

// Many incidents that are over do not hide an older one that is not.
func TestIncidentPublicOpenFirst(t *testing.T) {
	server := newFakeServer(t, "[]")
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]`+"\n")
	create := func(title string) int64 {
		return b.must("POST", "incidents", incident.Change{Title: "x", Text: "Seen", Public: true, PublicTitle: title, Author: "alex"}).ID
	}
	create("Still there")
	for range 100 {
		b.must("POST", "incidents/"+strconv.FormatInt(create("Over"), 10)+"/messages", incident.Change{Status: "resolved", Author: "alex"})
	}
	p := b.public("")
	if len(p.Incidents) != 100 || p.Incidents[99].Title != "Still there" || p.Incidents[0].ID != 101 {
		t.Errorf("%d incidents", len(p.Incidents))
	}
	if got, want := publicLog(p, "Still there"), "Still there (investigating): investigating Seen"; got != want {
		t.Errorf("public = %q, want %q", got, want)
	}
	if got, want := publicLog(p, "Over"), "Over (resolved, over): investigating Seen"; got != want {
		t.Errorf("public = %q, want %q", got, want)
	}
}
