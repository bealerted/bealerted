package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"

	"github.com/bealerted/bealerted/internal/incident"
)

const incidentAPI = "/api/ba-incident/v1/"

func baIncident(ctx context.Context, stderr io.Writer, args ...string) (code int, stdout string) {
	var out bytes.Buffer
	code = incident.Run(ctx, args, "1.2.3", &out, stderr)
	return code, out.String()
}

// call sends a request to ba-incident, and returns the status and the incident, or the error.
func (b *board) call(method, path string, change incident.Change) (int, incident.Incident, string) {
	b.t.Helper()
	if change.Author == "" {
		change.Author = "alex"
	}
	body, err := json.Marshal(change)
	if err != nil {
		b.t.Fatal(err)
	}
	response, answer := b.logged(nil, method, incidentAPI+path, string(body))
	var i incident.Incident
	if err := json.Unmarshal([]byte(answer), &i); err != nil {
		b.t.Fatalf("%s %s: status %d: %s", method, path, response.StatusCode, answer)
	}
	return response.StatusCode, i, answer
}

func (b *board) must(method, path string, change incident.Change) incident.Incident {
	b.t.Helper()
	status, i, answer := b.call(method, path, change)
	if status != 200 {
		b.t.Fatalf("%s %s: status %d: %s", method, path, status, answer)
	}
	return i
}

func (b *board) incidentAlerts() incident.Page {
	b.t.Helper()
	response, body := b.ask("GET", incidentAPI+"alerts")
	var page incident.Page
	if err := json.Unmarshal([]byte(body), &page); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	return page
}

func (b *board) incidents(query string) incident.List {
	b.t.Helper()
	response, body := b.ask("GET", incidentAPI+"incidents?"+query)
	var list incident.List
	if err := json.Unmarshal([]byte(body), &list); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	return list
}

// incidentLog writes the log of an incident, a line for each entry.
func incidentLog(i incident.Incident) string {
	lines := make([]string, len(i.Entries))
	for n, e := range i.Entries {
		line := e.Kind + " by " + e.Author
		if e.Status != "" {
			line += " " + e.Status
		}
		if e.Public {
			line += " public"
		}
		if !e.EditedAt.IsZero() {
			line += " edited"
		}
		if e.Text != "" {
			line += ": " + e.Text
		}
		lines[n] = line
	}
	return strings.Join(lines, "\n")
}

func TestIncident(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a b?#%", "incidents.db")
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	testIncident(t, `{path: "`+path+`"}`)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}
}

// The databases must be empty, and used for nothing else.
func TestIntegrationIncident(t *testing.T) {
	for kind, variable := range map[string]string{"mysql": "BEALERTED_TEST_MYSQL_ADDRESS", "postgresql": "BEALERTED_TEST_POSTGRESQL_ADDRESS"} {
		t.Run(kind, func(t *testing.T) {
			address := os.Getenv(variable)
			if address == "" {
				t.Skipf("%s is not set", variable)
			}
			database := fmt.Sprintf(`{type: %s, address: %q, name: bealerted, username: bealerted, password: bealerted}`, kind, address)
			if kind == "postgresql" {
				t.Run("lost answer", func(t *testing.T) { testIncidentLostAnswer(t, address) })
				emptyDatabase(t, kind, address)
				t.Run("lost issue", func(t *testing.T) { testIncidentLostIssue(t, address) })
				emptyDatabase(t, kind, address)
			}
			// Each one stops its programs before the next one: a database is only for one.
			if kind == "mysql" { // PostgreSQL and SQLite undo the changes of an interrupted start.
				t.Run("interrupted", func(t *testing.T) { testIncidentInterrupted(t, address) })
			}
			t.Run("incident", func(t *testing.T) { testIncident(t, database) })
			t.Run("send", func(t *testing.T) { testIncidentSend(t, database) })
			t.Run("similar", func(t *testing.T) { testIncidentSimilar(t, database) })
			t.Run("maintenance", func(t *testing.T) { testMaintenance(t, database, startReceiver(t).url) })
			t.Run("public", func(t *testing.T) { testIncidentPublic(t, database) })
			t.Run("review", func(t *testing.T) { testIncidentReview(t, database) })
			t.Run("tasks", func(t *testing.T) { testIncidentTasks(t, database) })
			t.Run("statistics", func(t *testing.T) {
				testIncidentStatistics(t, database, func(q string) { useDatabase(t, kind, address, q) })
			})
			t.Run("issue", func(t *testing.T) { testIncidentIssue(t, database) })
			t.Run("audit", func(t *testing.T) { testIncidentAudit(t, database) })
			// From this database to SQLite, and the other way round.
			sqlite := func(t *testing.T) string { return `{path: "` + filepath.Join(t.TempDir(), "b.db") + `"}` }
			t.Run("backup", func(t *testing.T) { testIncidentBackup(t, database, sqlite) })
			t.Run("restore", func(t *testing.T) {
				testIncidentBackup(t, sqlite(t), func(t *testing.T) string { emptyDatabase(t, kind, address); return database })
			})
		})
	}
}

func testIncident(t *testing.T, database string) {
	const at = "2026-01-01T10:00:00Z"
	disk1, disk2 := fakeAlert(`{"alertname":"Disk","host":"é '1' 🔥","level":"critical"}`, at, free), fakeAlert(`{"alertname":"Disk","host":"2","level":"critical"}`, at, free)
	slow, quiet := fakeAlert(`{"alertname":"Slow","level":"medium"}`, at, free), fakeAlert(`{"alertname":"Quiet","level":"low"}`, at, oneSilence)
	server := newFakeServer(t, "["+fakeGroup("ops", disk1, disk2, slow, quiet)+"]")
	configuration := `servers: [{name: a, url: "` + server.URL + `/prefix"}]` + "\ndatabase: " + database + "\n"
	run := func(t *testing.T) *board { return startProgram(t, incident.Run, configuration) }
	var id int64
	t.Run("life", func(t *testing.T) {
		b := run(t)
		waitFor(t, "the alerts", func() bool { return len(b.incidentAlerts().Alerts) == 4 })
		keys := map[string]string{}
		for _, a := range b.incidentAlerts().Alerts {
			keys[a.Labels["alertname"]+a.Labels["host"]] = a.ID
			if a.Incident != 0 {
				t.Errorf("%s is in the incident %d", a.ID, a.Incident)
			}
		}
		if list := b.incidents(""); list.Incidents == nil || len(list.Incidents) != 0 || list.More {
			t.Fatalf("incidents = %+v: the database must be empty", list)
		}
		first := b.must("POST", "incidents", incident.Change{
			Title: "  Disks are full: 100% É\n", Level: "critical", Text: "We look at it <b>\nnow é 🔥\x00", Public: true, Alerts: []string{keys["Disk2"], keys["Diské '1' 🔥"]},
		})
		id = first.ID
		if first.Title != "Disks are full: 100% É" || first.Level != "critical" || first.Status != "investigating" || first.CreatedBy != "alex" || first.AlertCount != 2 || first.FiringCount != 2 ||
			time.Since(first.CreatedAt).Abs() > time.Minute || !first.ResolvedAt.IsZero() {
			t.Errorf("incident = %+v", first)
		}
		if a := first.Alerts; len(a) != 2 || a[1].Name != "Disk" || a[1].Labels["host"] != "é '1' 🔥" || a[1].StartsAt.Format(time.RFC3339) != at || !a[1].EndsAt.IsZero() || !slices.Equal(a[1].Servers, []string{"a"}) || a[1].Key != keys["Diské '1' 🔥"] {
			t.Errorf("alerts = %+v", a)
		}
		if got := incidentLog(first); got != "created by alex investigating\nmessage by alex public: We look at it <b>\nnow é 🔥" {
			t.Errorf("log = %s", got)
		}
		at := fmt.Sprintf("incidents/%d", id)

		// An alert is in one open incident at most, and a refusal changes nothing.
		for _, path := range []string{"incidents", at + "/alerts"} {
			if status, _, answer := b.call("POST", path, incident.Change{Title: "x", Alerts: []string{keys["Slow"], keys["Disk2"]}}); status != 409 || !strings.Contains(answer, fmt.Sprintf("the alert Disk is already in the incident #%d", id)) {
				t.Errorf("%s: status %d: %s", path, status, answer)
			}
		}
		if n := len(b.incidents("").Incidents); n != 1 {
			t.Errorf("%d incidents", n)
		}
		b.must("POST", at+"/alerts", incident.Change{Alerts: []string{keys["Slow"], keys["Quiet"]}})
		for _, a := range b.incidentAlerts().Alerts {
			if a.Incident != id {
				t.Errorf("%v is in the incident %d", a.Labels, a.Incident)
			}
		}
		i := b.must("POST", at+"/messages", incident.Change{Text: "Found", Status: "identified", Author: "robin"})
		message := i.Entries[len(i.Entries)-1].ID
		b.must("PUT", fmt.Sprintf("%s/messages/%d", at, message), incident.Change{Text: "Found it"})
		b.must("PUT", at, incident.Change{Title: "Full disks É", Level: ""})
		b.must("PUT", at, incident.Change{Title: "Full disks É", Level: ""}) // Nothing changes.
		quietID := i.Alerts[3].ID
		i = b.must("DELETE", fmt.Sprintf("%s/alerts/%d", at, quietID), incident.Change{})
		if got := incidentLog(i); !strings.HasSuffix(got, "\nalert-added by alex: Slow, Quiet\nmessage by robin identified edited: Found it\nchanged by alex: Title: Disks are full: 100% É → Full disks É\nLevel: critical → none\nalert-removed by alex: Quiet") || i.AlertCount != 3 {
			t.Errorf("log = %s", got)
		}

		// An alert is over only if the server says so.
		firing := func() int { return b.incidents("").Incidents[0].FiringCount }
		server.status.Store(500)
		waitFor(t, "the outage", func() bool { return b.incidentAlerts().Servers[0].State == "down" })
		time.Sleep(200 * time.Millisecond)
		if n := firing(); n != 3 {
			t.Errorf("%d alerts fire during the outage", n)
		}
		only := "[" + fakeGroup("ops", disk1) + "]"
		server.groups.Store(&only)
		server.status.Store(200)
		waitFor(t, "the end of two alerts", func() bool { return firing() == 1 })
		both := "[" + fakeGroup("ops", disk1, disk2, fakeAlert(`{"alertname":"Fresh"}`, "2026-01-01T10:00:00Z", free)) + "]"
		server.groups.Store(&both)
		waitFor(t, "the alert again", func() bool { return firing() == 2 })
		for _, a := range b.incidentAlerts().Alerts {
			keys[a.Labels["alertname"]+a.Labels["host"]] = a.ID
		}
		if status, _, answer := b.call("POST", "incidents", incident.Change{Title: "x", Alerts: []string{keys["Slow"]}}); status != 409 || !strings.Contains(answer, "no longer fires") {
			t.Errorf("status %d: %s", status, answer)
		}

		// Two people take the same alert at the same time: only one has it.
		taken := make(chan int, 10)
		for range 10 {
			go func() {
				response, err := b.client.Post(b.url+incidentAPI+"incidents", "application/json", strings.NewReader(`{"author":"a","title":"taken","status":"identified","alerts":["`+keys["Fresh"]+`"]}`))
				if err != nil {
					taken <- 0
					return
				}
				_ = response.Body.Close()
				taken <- response.StatusCode
			}()
		}
		results := map[int]int{}
		for range 10 {
			results[<-taken]++
		}
		if results[200] != 1 || results[409] != 9 {
			t.Errorf("same alert: %v", results)
		}
		freshID := b.incidents("search=taken").Incidents[0].ID
		b.must("POST", fmt.Sprintf("incidents/%d/messages", freshID), incident.Change{Status: "resolved"})

		// Resolved, then open again.
		if i := b.must("POST", at+"/messages", incident.Change{Status: "resolved"}); i.Status != "resolved" || i.ResolvedAt.IsZero() {
			t.Errorf("incident = %+v", i)
		}
		if a, c := b.incidents(""), b.incidents("resolved=true"); len(a.Incidents) != 0 || len(c.Incidents) != 2 {
			t.Errorf("open: %+v, resolved: %+v", a, c)
		}
		if status, _, answer := b.call("POST", at+"/alerts", incident.Change{Alerts: []string{keys["Fresh"]}}); status != 409 || !strings.Contains(answer, "this incident is resolved") {
			t.Errorf("resolved: status %d: %s", status, answer)
		}
		second := b.must("POST", "incidents", incident.Change{Title: "Again_x", Status: "monitoring", Alerts: []string{keys["Disk2"]}})
		// An alert is in one open incident at most.
		if status, _, answer := b.call("POST", at+"/messages", incident.Change{Status: "monitoring", Text: "No"}); status != 409 || !strings.Contains(answer, fmt.Sprintf("the alert Disk is now in the open incident #%d", second.ID)) {
			t.Errorf("opened again: status %d: %s", status, answer)
		}
		b.must("DELETE", fmt.Sprintf("incidents/%d/alerts/%d", second.ID, second.Alerts[0].ID), incident.Change{})
		if i := b.must("POST", at+"/messages", incident.Change{Status: "monitoring", Text: "No"}); i.Status != "monitoring" || !i.ResolvedAt.IsZero() {
			t.Errorf("incident = %+v", i)
		}
		// What the other programs read: one has no alert.
		created := func(id int64) string {
			text, _ := json.Marshal(b.must("GET", fmt.Sprintf("incidents/%d", id), incident.Change{}).CreatedAt)
			return string(text)
		}
		want := fmt.Sprintf(`{"incidents":[{"id":%d,"title":"Again_x","level":"","status":"monitoring","createdAt":%s,"alerts":[]},{"id":%d,"title":"Full disks É","level":"","status":"monitoring","createdAt":%s,"alerts":["%s","%s","%s"]}]}`,
			second.ID, created(second.ID), id, created(id), keys["Disk2"], keys["Diské '1' 🔥"], keys["Slow"])
		if _, got := b.ask("GET", incidentAPI+"incidents/open"); strings.TrimSpace(got) != want {
			t.Errorf("open incidents = %s, want %s", got, want)
		}
		for query, want := range map[string]int{
			"search=full": 1, "search=%C3%A9+disks": 1, "search=%C3%89": 1, "search=DISKS+full": 1, "search=again_X": 1, "search=a%25n": 0, "search=again!x": 0, "search=": 2, fmt.Sprintf("search=%%23%d", second.ID): 1,
			fmt.Sprintf("before=%d", second.ID): 1, "resolved=true": 1, "search=%27": 0,
		} {
			if list := b.incidents(query); len(list.Incidents) != want {
				t.Errorf("%s: %d incidents, want %d", query, len(list.Incidents), want)
			}
		}

		for request, want := range map[string]string{
			`POST incidents {"title":" "}`:                                                            "400 a title is required",
			`POST incidents {"title":"` + strings.Repeat("é", 201) + `"}`:                             "400 the title must have 200 characters at most",
			`POST incidents {"title":"a","level":"page"}`:                                             "400 unknown level",
			`POST incidents {"title":"a","status":"closed"}`:                                          "400 unknown status",
			`POST incidents {"title":"a","author":" "}`:                                               "400 an author is required",
			`POST incidents {"title":"a","alerts":["` + keys["Disk2"] + `","unknown"]}`:               "409 an alert no longer fires",
			`POST incidents {"title":"a","alerts":["` + keys["Fresh"] + `","` + keys["Fresh"] + `"]}`: "400 an alert is given twice",
			`POST incidents {`:                                                             "400 invalid request",
			`GET incidents/999999 `:                                                        "404 this incident does not exist",
			`GET incidents/abc `:                                                           "404 this incident does not exist",
			`GET incidents?before=x `:                                                      "400 before",
			`GET incidents?resolved=x `:                                                    "400 resolved",
			`PUT incidents/999999 {"title":"a"}`:                                           "404 this incident does not exist",
			`POST incidents/999999/messages {"text":"a"}`:                                  "404 this incident does not exist",
			`POST ` + at + `/messages {}`:                                                  "400 write a message",
			`POST ` + at + `/messages {"status":"monitoring"}`:                             "400 write a message",
			`POST ` + at + `/messages {"status":"resolved","public":true}`:                 "400 a public message needs a text",
			`POST ` + at + `/alerts {}`:                                                    "400 choose at least one alert",
			`PUT ` + at + ` {}`:                                                            "400 a title is required",
			`PUT ` + at + `/messages/1 {"text":""}`:                                        "400 the message must not be empty",
			fmt.Sprintf(`PUT %s/messages/%d {"text":"a"}`, at, first.Entries[0].ID):        "404 this message does not exist",
			fmt.Sprintf(`PUT incidents/%d/messages/%d {"text":"a"}`, second.ID, message):   "404 this message does not exist",
			fmt.Sprintf(`DELETE incidents/%d/alerts/%d {}`, second.ID, first.Alerts[0].ID): "404 this alert is not in the incident",
		} {
			parts := strings.SplitN(request, " ", 3)
			body := parts[2]
			if strings.HasPrefix(body, "{") && !strings.Contains(body, "author") && len(body) > 1 {
				body = strings.Replace(`{"author":"a",`+body[1:], ",}", "}", 1)
			}
			response, answer := b.logged(nil, parts[0], incidentAPI+parts[1], body)
			if got := fmt.Sprintf("%d %s", response.StatusCode, answer); !strings.HasPrefix(got, want[:4]) || !strings.Contains(answer, `{"error":"`+want[4:]) {
				t.Errorf("%.80s: %s, want %s", request, got, want)
			}
		}
		if response, body := b.ask("GET", "/metrics"); response.StatusCode != 200 || !strings.Contains(body, "ba_incident_open_incidents 2\n") || !strings.Contains(body, "ba_incident_database_up 1\n") || !strings.Contains(body, `ba_incident_server_up{server="a"} 1`) {
			t.Errorf("metrics = %s", body)
		}
		if logs := b.logs.String(); !strings.Contains(logs, `request="POST /api/ba-incident/v1/incidents/{id}/messages" by=robin`) {
			t.Errorf("logs = %s", logs)
		}
		if logs := b.logs.String(); strings.Contains(logs, "does not answer\"") && strings.Contains(logs, "the database") {
			t.Errorf("logs = %s", logs)
		}
	})
	t.Run("restart", func(t *testing.T) {
		// During an outage: the alerts are unknown, which does not mean that they are over.
		server.status.Store(500)
		b := run(t)
		waitFor(t, "the outage", func() bool { return b.incidentAlerts().Servers[0].State == "down" })
		time.Sleep(200 * time.Millisecond)
		_, body := b.ask("GET", fmt.Sprintf("%sincidents/%d", incidentAPI, id))
		var i incident.Incident
		if err := json.Unmarshal([]byte(body), &i); err != nil || i.Title != "Full disks É" || len(i.Entries) != 8 || i.FiringCount != 2 {
			t.Errorf("%v: %s", err, body)
		}
		// Several pages, each incident once.
		for n := range 60 {
			b.must("POST", "incidents", incident.Change{Title: fmt.Sprintf("many %d", n)})
		}
		one := b.incidents("search=many")
		if len(one.Incidents) != 50 || !one.More || one.Incidents[0].Title != "many 59" {
			t.Fatalf("page: %d incidents, %t", len(one.Incidents), one.More)
		}
		two := b.incidents(fmt.Sprintf("search=many&before=%d", one.Incidents[49].ID))
		if len(two.Incidents) != 10 || two.More || two.Incidents[0].Title != "many 9" {
			t.Errorf("second page: %d incidents, %t", len(two.Incidents), two.More)
		}
		// Many people at the same time: nothing is lost.
		results := make(chan int, 40)
		for n := range 40 {
			go func() {
				response, err := b.client.Post(fmt.Sprintf("%s%sincidents/%d/messages", b.url, incidentAPI, id), "application/json", strings.NewReader(fmt.Sprintf(`{"author":"a","text":"m%d"}`, n)))
				if err != nil {
					results <- 0
					return
				}
				_ = response.Body.Close()
				results <- response.StatusCode
			}()
		}
		for range 40 {
			if status := <-results; status != 200 {
				t.Errorf("status %d", status)
			}
		}
		b.client.CloseIdleConnections() // The server waits for those that it never used.
		_, body = b.ask("GET", fmt.Sprintf("%sincidents/%d", incidentAPI, id))
		if n := strings.Count(body, `"text":"m`); n != 40 {
			t.Errorf("%d messages", n)
		}
	})
}

func TestIncidentAccess(t *testing.T) {
	server := newFakeServer(t, "[]")
	dir := t.TempDir()
	hash := hashed(t, "one")
	configuration := func(file string) string {
		return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
database: {path: "` + filepath.Join(dir, file) + `"}
accounts: {users: [{name: alice, password_hash: "` + hash + `", role: editor}, {name: bob, password_hash: "` + hash + `"}]}
`
	}
	b := startProgram(t, incident.Run, configuration("a.db"))
	// The incidents are not for the other users of the computer.
	files, _ := filepath.Glob(filepath.Join(dir, "a.db*"))
	if len(files) < 2 {
		t.Errorf("files = %v", files)
	}
	for _, file := range files {
		if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, %v", file, info.Mode(), err)
		}
	}
	const body = `{"title":"a","author":"robin"}`
	if response, _ := b.logged(nil, "POST", incidentAPI+"incidents", body); response.StatusCode != 401 {
		t.Errorf("nobody: status %d", response.StatusCode)
	}
	for _, path := range []string{"alerts", "incidents", "incidents/1", "incidents/1/similar", "similar", "alerts/similar", "maintenances", "tasks", "backups", "session"} {
		if response, _ := b.logged(nil, "GET", incidentAPI+path, ""); response.StatusCode != 401 {
			t.Errorf("%s: status %d", path, response.StatusCode)
		}
	}
	send := func(user, method, path string) (int, string) {
		request, err := http.NewRequestWithContext(t.Context(), method, b.url+incidentAPI+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.SetBasicAuth(user, "one")
		response, err := b.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		answer, _ := io.ReadAll(response.Body)
		return response.StatusCode, string(answer)
	}
	if status, answer := send("alice", "POST", "incidents"); status != 200 || !strings.Contains(answer, `"createdBy":"alice"`) || strings.Contains(answer, "robin") {
		t.Errorf("editor: status %d: %s", status, answer)
	}
	for _, request := range []string{"POST incidents", "PUT incidents/1", "POST incidents/1/messages", "PUT incidents/1/messages/1", "POST incidents/1/alerts", "DELETE incidents/1/alerts/1", "POST incidents/1/tasks", "PUT tasks/1", "POST maintenances", "PUT maintenances/1", "POST maintenances/1/end", "POST maintenances/1/mute", "POST backups"} {
		method, path, _ := strings.Cut(request, " ")
		if status, answer := send("bob", method, path); status != 403 || !strings.Contains(answer, "can only read") {
			t.Errorf("viewer, %s: status %d: %s", request, status, answer)
		}
	}
	if status, _ := send("bob", "GET", "incidents/1"); status != 200 {
		t.Errorf("viewer: status %d", status)
	}

	// The database cannot change without a restart, and another program cannot use the file.
	b.configure(configuration("b.db"))
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the refusal", func() bool { return strings.Contains(b.logs.String(), "a restart is needed to change database") })
	other := filepath.Join(t.TempDir(), "other.yml")
	if err := os.WriteFile(other, []byte("web: {listen: 'localhost:0'}\n"+configuration("a.db")), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &safeBuffer{}
	if code, _ := baIncident(t.Context(), logs, "run", "--config", other); code != 1 || !strings.Contains(logs.String(), "the database cannot be used") {
		t.Errorf("same file: code %d, %s", code, logs)
	}
}

func TestIncidentCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "incident.yml")
	if err := os.WriteFile(filepath.Join(dir, "password"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for content, want := range map[string]string{
		"":                       "",
		"database: {path: a.db}": "",
		"database: {type: mysql, address: db, name: a, username: b, password: my-secret}":                         "",
		"database: {type: postgresql, address: 'db:1', name: a, username: b, password_file: password, tls: {}}":   "",
		"database: {type: oracle, password: my-secret}":                                                           "invalid type, want sqlite, mysql or postgresql",
		"database: {path: a, password: my-secret}":                                                                "password is not for sqlite",
		"database: {type: mysql, name: a, username: b}":                                                           "address is required",
		"database: {type: mysql, address: ':1', name: a, username: b}":                                            "invalid address",
		"database: {type: mysql, address: 'a:99999', name: a, username: b}":                                       "invalid address",
		"database: {type: mysql, address: a, username: b}":                                                        "name is required",
		"database: {type: mysql, address: a, name: b}":                                                            "username is required",
		"database: {type: mysql, address: a, name: b, username: c, path: d}":                                      "path is only for sqlite",
		"database: {type: mysql, address: a, name: b, username: c, password: my-secret, password_file: password}": "cannot be used with",
		"database: {type: mysql, address: a, name: b, username: c, password_file: missing}":                       "no such file",
		"database: {type: mysql, address: a, name: b, username: c, tls: {ca_file: missing}}":                      "no such file",
		"database: {type: mysql, address: a, name: b, username: c, tls: {cert_file: x}}":                          "cert_file and key_file must be set together",
		"database: {url: my-secret}":                                                                              `unknown field "url" in database`,
		"actions: [{name: b, url: 'http://b'}]":                                                                   "actions needs accounts, or basic_auth_users in web",
		"actions: [{name: b, url: 'http://my-secret:x@b'}]":                                                       "must not hold credentials",
		"actions: [{name: b}]": "url is required",
		"database: my-secret":  "database must be a mapping",
	} {
		if err := os.WriteFile(path, []byte("servers: [{name: a, url: 'http://a'}]\n"+content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, stdout := baIncident(t.Context(), logs, "check", "--config", path)
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) || strings.Contains(logs.String(), "my-secret") {
			t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "*.db")); len(files) != 0 {
		t.Errorf("check created %v", files)
	}
	// Nothing listens there: the error must not have the password.
	for _, server := range []string{"mysql, address: '127.0.0.1:1'", "postgresql, address: '127.0.0.1:1'"} {
		if err := os.WriteFile(path, []byte("servers: [{name: a, url: 'http://a'}]\nweb: {listen: 'localhost:0'}\ndatabase: {type: "+server+", name: a, username: b, password: my-secret}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		if code, _ := baIncident(t.Context(), logs, "run", "--config", path); code != 1 || !strings.Contains(logs.String(), "the database cannot be used") || strings.Contains(logs.String(), "my-secret") {
			t.Errorf("%s: code %d, %s", server, code, logs)
		}
	}
	if code, stdout := baIncident(t.Context(), io.Discard, "version"); code != 0 || stdout != "ba-incident 1.2.3\n" {
		t.Errorf("version: code %d: %s", code, stdout)
	}
}

func TestIncidentNewerDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := driver.Open("file:" + filepath.Join(dir, "ba-incident.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "CREATE TABLE ba_incident_version (version BIGINT NOT NULL); INSERT INTO ba_incident_version VALUES (1000)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "incident.yml")
	if err := os.WriteFile(path, []byte("servers: [{name: a, url: 'http://a'}]\nweb: {listen: 'localhost:0'}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	logs := &safeBuffer{}
	if code, _ := baIncident(ctx, logs, "run", "--config", path); code != 1 || !strings.Contains(logs.String(), "a newer version of ba-incident has changed it") {
		t.Errorf("code %d, %s", code, logs)
	}
}
