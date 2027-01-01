package test

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/watch"
)

// sendState writes the sends of the last message of an incident.
func sendState(i incident.Incident) string {
	var list []string
	for _, s := range i.Entries[len(i.Entries)-1].Sends {
		one := s.Destination + " " + s.State
		if s.Error != "" {
			one += " (" + s.Error + ")"
		}
		for _, c := range s.Channels {
			one += fmt.Sprintf(" %s:%t", c.Channel, c.Sent)
		}
		list = append(list, one)
	}
	return strings.Join(list, "; ")
}

func (b *board) incident(id int64) incident.Incident {
	b.t.Helper()
	return b.must("GET", fmt.Sprintf("incidents/%d", id), incident.Change{})
}

// sent waits for the end of the sends, and returns their results.
func (b *board) sent(id int64) string {
	b.t.Helper()
	waitFor(b.t, "the end of the sends", func() bool { return !strings.Contains(sendState(b.incident(id)), "sending") })
	return sendState(b.incident(id))
}

func TestIncidentSend(t *testing.T) {
	testIncidentSend(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`)
}

// The messages go through a real bealerted.
func testIncidentSend(t *testing.T, database string) {
	customers, flaky := newChatServer(t), newChatServer(t, chatAnswer(403, "no"), chatAnswer(200, "{}"))
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", `route: {receiver: ops}
receivers:
  - {name: ops}
  - {name: customers, webhook_configs: [{url: "`+customers.URL+`"}]}
  - {name: partners, webhook_configs: [{url: "`+customers.URL+`"}, {url: "`+flaky.URL+`"}]}
`)
	startStored(t, r)
	alertmanager := newFakeServer(t, "[]") // It does not know the messages.
	const receivers = `public_receivers:
  - {server: a, receiver: customers}
  - {server: a, receiver: partners, name: Our partners}
  - {server: a, receiver: absent}
  - {server: a, receiver: ops}
  - {server: other, receiver: customers, name: other}
`
	base := `servers: [{name: a, url: "` + r.url + `"}, {name: other, url: "` + alertmanager.URL + `/prefix"}]
database: ` + database + "\n"
	b := startProgram(t, incident.Run, base+receivers+"public_statuses: {identified: Trouvé, monitoring: ''}\n")

	problems := func() string {
		var list []string
		for _, one := range b.incidentAlerts().Receivers {
			list = append(list, one.Name+"="+one.Problem)
		}
		return strings.Join(list, "; ")
	}
	const want = `customers=; Our partners=; absent=a has no receiver "absent"; ops=the receiver "ops" of a has no channel for a message; other=other cannot send messages: it needs bealerted 0.10.0 or later, with its feature messages`
	waitFor(t, "the check of the receivers", func() bool { return problems() == want })
	waitFor(t, "the log of the receivers", func() bool { // Written just after.
		return strings.Contains(b.logs.String(), "the public messages cannot be sent")
	})

	i := b.must("POST", "incidents", incident.Change{Title: "db-1 secret", Text: "Our payments <b>\nare slow", Public: true, PublicTitle: " Slow payments", Destinations: []string{"customers"}})
	if i.PublicTitle != "Slow payments" || !strings.HasPrefix(sendState(i), "customers s") {
		t.Errorf("incident = %+v", i)
	}
	if got := b.sent(i.ID); got != "customers sent webhook[0]:true" {
		t.Errorf("sent = %s", got)
	}
	if raw := strings.TrimSpace(customers.all()[0].raw); raw != fmt.Sprintf(`{"version":"1","type":"message","title":"Investigating: Slow payments","text":"Our payments \u003cb\u003e\nare slow","url":"","details":{"incident":"%d","status":"investigating","title":"Slow payments"}}`, i.ID) {
		t.Errorf("message = %s", raw)
	}
	at := fmt.Sprintf("incidents/%d", i.ID)

	// Only the channel that failed is tried again, with the status that the message had.
	i = b.must("POST", at+"/messages", incident.Change{Text: "Found", Status: "identified", Public: true, PublicTitle: "Payments", Destinations: []string{"Our partners", "other", "absent"}})
	got := b.sent(i.ID)
	for _, part := range []string{"Our partners failed (webhook[1]: HTTP status 403", "webhook[0]:true webhook[1]:false", "other failed (other cannot send messages", `absent failed (a: HTTP status 400 Bad Request: "unknown receiver`} {
		if !strings.Contains(got, part) {
			t.Errorf("sent = %s, want %s", got, part)
		}
	}
	entry := i.Entries[len(i.Entries)-1].ID
	again := fmt.Sprintf("%s/messages/%d/send", at, entry)
	b.must("POST", at+"/messages", incident.Change{Status: "monitoring"})
	b.must("POST", again, incident.Change{Destinations: []string{"Our partners", "customers"}, Author: "robin"})
	last := func() incident.Entry {
		all := b.incident(i.ID).Entries
		return all[len(all)-2]
	}
	waitFor(t, "the new sends", func() bool {
		all := last().Sends
		return len(all) == 4 && all[0].State == "sent" && all[3].State == "sent"
	})
	if one := last().Sends[0]; one.Author != "robin" || one.Error != "" || len(one.Channels) != 2 || !one.Channels[1].Sent {
		t.Errorf("send = %+v", one)
	}
	sent, retried := customers.all(), flaky.all()
	if len(sent) != 3 || len(retried) != 2 {
		t.Fatalf("%d customer and %d partner requests", len(sent), len(retried))
	}
	// The retry and the new destination get the same public message, without the
	// internal title, the operator who retried it or a later status.
	wantMessage := fmt.Sprintf(`{"version":"1","type":"message","title":"Trouvé: Payments","text":"Found","url":"","details":{"incident":"%d","status":"identified","title":"Payments"}}`, i.ID)
	for _, request := range []chatRequest{sent[1], sent[2], retried[0], retried[1]} {
		if strings.TrimSpace(request.raw) != wantMessage {
			t.Errorf("message = %s, want %s", request.raw, wantMessage)
		}
	}

	for request, want := range map[string]string{
		again + ` {"destinations":["customers"]}`:       "409 the message is already sent to customers",
		again + ` {"destinations":["x"]}`:               "400 unknown public receiver",
		again + ` {"destinations":["absent","absent"]}`: "400 the public receiver",
		again + ` {}`: "400 choose at least one receiver",
		at + `/messages/999/send {"destinations":["customers"]}`:                                     "404 this public message does not exist",
		at + `/messages {"text":"a","destinations":["customers"],"publicTitle":"a"}`:                 "400 only a public message can be sent",
		at + `/messages {"text":"a","public":true,"destinations":["customers"]}`:                     "400 a public title is required",
		at + `/messages {"public":true,"destinations":["customers"],"publicTitle":"a"}`:              "400 write a message",
		`incidents {"title":"a","public":true,"destinations":["customers"]}`:                         "400 a public message needs a text",
		`incidents {"title":"a","text":"b","public":true,"destinations":["customers"]}`:              "400 a public title is required",
		at + `/messages {"text":"a","public":true,"publicTitle":"` + strings.Repeat("é", 201) + `"}`: "400 the public title must have 200",
	} {
		path, body, _ := strings.Cut(request, " ")
		response, answer := b.logged(nil, "POST", incidentAPI+path, strings.Replace(`{"author":"a",`+body[1:], ",}", "}", 1))
		if got := fmt.Sprintf("%d %s", response.StatusCode, answer); !strings.HasPrefix(got, want[:4]) || !strings.Contains(answer, `{"error":"`+want[4:]) {
			t.Errorf("%.90s: %s, want %s", request, got, want)
		}
	}
	// A message of the team is never sent, and a public one is not sent without a receiver.
	private := b.must("POST", at+"/messages", incident.Change{Text: "db-1 is broken"})
	if status, _, _ := b.call("POST", fmt.Sprintf("%s/messages/%d/send", at, private.Entries[len(private.Entries)-1].ID), incident.Change{Destinations: []string{"customers"}}); status != 404 {
		t.Errorf("private: status %d", status)
	}
	noted := b.must("POST", at+"/messages", incident.Change{Text: "Only noted", Public: true})
	if n := len(customers.all()); n != 3 {
		t.Errorf("%d requests", n)
	}
	// Sent later, it has the status of its time, whose name is not for the public here.
	b.must("POST", at+"/messages", incident.Change{Status: "resolved"})
	b.must("POST", fmt.Sprintf("%s/messages/%d/send", at, noted.Entries[len(noted.Entries)-1].ID), incident.Change{Destinations: []string{"customers"}})
	waitFor(t, "the message sent later", func() bool { return len(customers.all()) == 4 })
	if raw := customers.all()[3].raw; !strings.Contains(raw, `"title":"Payments"`) || !strings.Contains(raw, `"status":"monitoring"`) {
		t.Errorf("message = %s", raw)
	}

	// A reload changes the receivers.
	b.configure(base + "public_receivers: [{server: a, receiver: customers, name: New}]\n")
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new receivers", func() bool { return problems() == "New=" })
	if status, _, _ := b.call("POST", again, incident.Change{Destinations: []string{"absent"}}); status != 400 {
		t.Errorf("removed receiver: status %d", status)
	}
}

// If the answer is lost, the message may be sent: nobody sends it again without knowing it.
func TestIncidentSendLost(t *testing.T) {
	var mu sync.Mutex
	posts, answer := 0, func(http.ResponseWriter) {}
	fake := newFakeServer(t, "[]")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			response, err := http.Get(fake.URL + r.URL.String()) //nolint:gosec // It is the fake server.
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = response.Body.Close() }()
			w.WriteHeader(response.StatusCode)
			_, _ = io.Copy(w, response.Body)
			return
		}
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		posts++
		do := answer
		mu.Unlock()
		do(w)
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	configuration := `servers: [{name: a, url: "` + server.URL + `/prefix"}]
database: {path: "` + filepath.Join(dir, "a.db") + `"}
public_receivers: [{receiver: customers}]
`
	b := startProgram(t, incident.Run, configuration)
	change := incident.Change{Title: "a", Text: "b", Public: true, PublicTitle: "c", Destinations: []string{"customers"}}
	for _, tt := range []struct {
		want   string
		answer func(w http.ResponseWriter)
	}{
		{"customers unknown (a did not answer, the message may be sent: ", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }},
		{"customers unknown (a did not answer, the message may be sent: ", func(w http.ResponseWriter) { w.WriteHeader(504) }},
		{"customers unknown (a did not answer, the message may be sent: ", func(w http.ResponseWriter) {
			connection, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = connection.(*net.TCPConn).SetLinger(0) // The connection is reset.
			_ = connection.Close()
		}},
		{"customers failed (a: HTTP status 409", func(w http.ResponseWriter) { w.WriteHeader(409) }},
		{"customers failed (a did not send it to any channel)", func(w http.ResponseWriter) { _, _ = io.WriteString(w, "[]") }},
		{"customers unknown (webhook[1]: the message may be sent: EOF) webhook[0]:true webhook[1]:false", func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `[{"channel":"webhook[0]","sent":true,"unknown":false,"error":""},{"channel":"webhook[1]","sent":false,"unknown":true,"error":"EOF"}]`)
		}},
		{"customers sent webhook[0]:true", func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `[{"channel":"webhook[0]","sent":true,"error":"some did not get it"}]`)
		}},
	} {
		mu.Lock()
		posts, answer = 0, tt.answer
		mu.Unlock()
		i := b.must("POST", "incidents", change)
		got := b.sent(i.ID)
		mu.Lock()
		if !strings.HasPrefix(got, tt.want) || posts != 1 {
			t.Errorf("%d requests, %s, want %s", posts, got, tt.want)
		}
		mu.Unlock()
	}

	// While a message is being sent, it cannot be sent again. A stop waits for the answer.
	free := make(chan struct{})
	mu.Lock()
	answer = func(w http.ResponseWriter) {
		<-free
		_, _ = io.WriteString(w, `[{"channel":"webhook[0]","sent":true,"error":""}]`)
	}
	mu.Unlock()
	i := b.must("POST", "incidents", change)
	path := fmt.Sprintf("incidents/%d/messages/%d/send", i.ID, i.Entries[1].ID)
	if status, _, text := b.call("POST", path, incident.Change{Destinations: []string{"customers"}}); status != 409 || !strings.Contains(text, "already being sent") {
		t.Errorf("twice: status %d: %s", status, text)
	}
	close(free)
	if got := b.sent(i.ID); got != "customers sent webhook[0]:true" {
		t.Errorf("sent = %s", got)
	}
}

// A database of the first version keeps its incidents. A send that a crash stopped is unknown.
func TestIncidentUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	configuration := `servers: [{name: a, url: "` + newFakeServer(t, "[]").URL + `/prefix"}]
public_receivers: [{receiver: customers}]
database: {path: "` + path + `"}
`
	change := func(statements string) {
		t.Helper()
		db, err := driver.Open("file:" + path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), statements); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("first", func(t *testing.T) {
		startProgram(t, incident.Run, configuration).must("POST", "incidents", incident.Change{Title: "old", Text: "message", Public: true})
	})
	change("DROP INDEX alerts_key; DROP TABLE audit_events; DROP TABLE issues; DROP TABLE tasks; DROP TABLE reviews; DROP TABLE maintenance_silences; DROP TABLE maintenances; DROP TABLE sends; ALTER TABLE incidents DROP COLUMN public_title; DELETE FROM ba_incident_version WHERE version > 1")
	t.Run("upgraded", func(t *testing.T) {
		if i := startProgram(t, incident.Run, configuration).incident(1); i.Title != "old" || i.PublicTitle != "" || len(i.Entries) != 2 || len(i.Entries[1].Sends) != 0 {
			t.Errorf("incident = %+v", i)
		}
	})
	change("INSERT INTO sends (entry_id, destination, state, error, channels, author, at) VALUES (2, 'customers', 'sending', '', '[]', 'a', 1)")
	t.Run("crashed", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		if got := sendState(b.incident(1)); got != "customers unknown (ba-incident stopped before the answer)" {
			t.Errorf("sends = %s", got)
		}
		b.must("POST", "incidents/1/messages/2/send", incident.Change{Destinations: []string{"customers"}, PublicTitle: "a"})
		if got := b.sent(1); !strings.HasPrefix(got, "customers failed (a cannot send messages") {
			t.Errorf("sends = %s", got)
		}
		b.maintain("POST", "maintenances", incident.Change{
			Title: "kept", PublicTitle: "a", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "a", Value: "b"}}, StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(2 * time.Hour),
		})
	})
	// The one of 0.10.0.
	change("DROP TABLE audit_events; DROP TABLE issues; DROP TABLE tasks; DROP TABLE reviews; ALTER TABLE maintenances DROP COLUMN public_title; ALTER TABLE maintenances DROP COLUMN public_text; DELETE FROM ba_incident_version WHERE version > 4")
	t.Run("maintenances", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		if list := b.maintenances("").Maintenances; len(list) != 1 || list[0].Title != "kept" || list[0].PublicTitle != "" || list[0].PublicText != "" {
			t.Errorf("maintenances = %+v", list)
		}
	})
}

func TestIncidentReceiversCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "incident.yml")
	two := "servers: [{name: a, url: 'http://a'}, {name: b, url: 'http://b'}]\n"
	for content, want := range map[string]string{
		two + "public_receivers: [{server: a, receiver: x}, {server: b, receiver: x, name: y}]":      "",
		"servers: [{name: a, url: 'http://a'}]\npublic_receivers: [{receiver: x}]":                   "",
		two + "public_receivers:\npublic_statuses:":                                                  "",
		two + "public_receivers: [{receiver: x}]":                                                    "server is required",
		two + "public_receivers: [{server: c, receiver: x}]":                                         `unknown server "c"`,
		two + "public_receivers: [{server: a}]":                                                      "receiver is required",
		two + "public_receivers: [{server: a, receiver: x}, {server: b, receiver: x}]":               `the public receiver "x" is defined twice`,
		two + "public_receivers: [{server: a, receiver: x, name: " + strings.Repeat("n", 101) + "}]": "100 characters at most",
		two + "public_receivers: [{server: a, receiver: x, channel: y}]":                             `unknown field "channel"`,
		two + "public_statuses: {closed: x}":                                                         `unknown field "closed"`,
	} {
		if err := os.WriteFile(path, []byte(content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		if code, _ := baIncident(t.Context(), logs, "check", "--config", path); want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) {
			t.Errorf("%s: code %d, %s", content, code, logs)
		}
	}
}
