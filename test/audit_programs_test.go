package test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/action"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/status"
	"github.com/bealerted/bealerted/internal/watch"
)

// audited reads the audit log of a program, with the password of the board.
func (b *board) audited(program, query string) audit.Page {
	b.t.Helper()
	response, body := b.ask("GET", "/api/"+program+"/v1/audit"+query)
	var page audit.Page
	if err := json.Unmarshal([]byte(body), &page); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return page
}

// told writes the events in short, the most recent first.
func told(page audit.Page, details ...string) string {
	var lines []string
	for _, e := range page.Events {
		line := e.Action + " [" + e.User + "|" + e.Author + "] " + e.Target
		for _, name := range details {
			if value := e.Details[name]; value != "" {
				line += "; " + name + "=" + value
			}
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func checkTold(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("events:\n%s\nwant:\n%s", got, want)
	}
}

func TestDashboardAudit(t *testing.T) {
	paris, lyon := startReceiver(t), startReceiver(t)
	directory := filepath.Join(t.TempDir(), "kept")
	settings := `servers: [{name: paris, url: "` + paris.url + `"}, {name: lyon, url: "` + lyon.url + `"}, {name: gone, url: "http://127.0.0.1:1"}]` + "\n"
	b := startBoard(t, settings+"storage_path: "+directory+"\n", `, basic_auth_users: {robin: "`+hashed(t, "hello")+`"}`)
	b.user, b.passwd = "robin", "hello"
	waitFor(t, "the first answer", func() bool { return strings.Contains(b.states(), "paris=up lyon=up") })
	if page := b.audited("ba-dashboard", ""); len(page.Events) != 0 || !page.Stored || page.Retention != 365*86400 {
		t.Errorf("page = %+v", page)
	}

	results := b.silence("one", watch.Target{Server: "paris"}, watch.Target{Server: "lyon"}, watch.Target{Server: "gone"})
	b.silence("two", results[0].Target, results[1].Target)
	b.end(b.page().Silences[0].Targets...)
	// What changes nothing is not there.
	b.end(watch.Target{Server: "paris", ID: "00000000-0000-0000-0000-000000000000"})
	b.silence("x", watch.Target{Server: "gone"})
	const what = `] {alertname="A"}`
	checkTold(t, told(b.audited("ba-dashboard", ""), "servers", "failed on", "comment", "previous comment", "previous target", "result"),
		"silence ended [robin|"+what+"; servers=paris, lyon; comment=two\n"+
			"silence changed [robin|"+what+"; servers=paris, lyon; comment=two; previous comment=one\n"+
			"silence created [robin|"+what+"; servers=paris, lyon; failed on=gone; comment=one")
	if e := b.audited("ba-dashboard", "?action=silence+created").Events; len(e) != 1 || e[0].TargetID != results[0].ID+", "+results[1].ID || e[0].Details["end"] == "" {
		t.Errorf("events = %+v", e)
	}
	b.waitMetric("ba_dashboard_audit_log_last_write_successful 1")

	// Only with the password.
	b.user = ""
	if code := b.status(nil, "GET", "/api/ba-dashboard/v1/audit", ""); code != 401 {
		t.Errorf("without a password: status %d", code)
	}
	b.user = "robin"

	// A restart keeps it, a reload can empty it, and the directory cannot change.
	b.stop()
	b = startBoard(t, settings+"storage_path: "+directory+"\n")
	if n := len(b.audited("ba-dashboard", "").Events); n != 3 {
		t.Errorf("%d events after a restart", n)
	}
	b.configure(settings + "storage_path: " + directory + "x\n")
	b.reloadFails("a restart is needed to change storage_path")
	b.configure(settings + "storage_path: " + directory + "\naudit_retention: 0\n")
	b.reload()
	waitFor(t, "no audit log", func() bool {
		response, body := b.ask("GET", "/api/ba-dashboard/v1/audit")
		return response.StatusCode == 404 && strings.Contains(body, "disabled")
	})
	if content, err := os.ReadFile(filepath.Join(directory, "audit.jsonl")); err != nil || strings.Contains(string(content), "robin") {
		t.Errorf("file: %v: %s", err, content)
	}
	if _, body := b.ask("GET", "/api/ba-dashboard/v1/session"); !strings.Contains(body, `"audit":false`) {
		t.Errorf("session = %s", body)
	}
}

// Without a directory, the log is in memory, and a name that a page gives is not a proof.
func TestDashboardAuditMemory(t *testing.T) {
	r := startReceiver(t)
	b := startBoard(t, `servers: [{name: a, url: "`+r.url+`"}]`)
	waitFor(t, "the first answer", func() bool { return b.states() == "a=up" })
	b.silence("x", watch.Target{Server: "a"})
	page := b.audited("ba-dashboard", "")
	checkTold(t, told(page), `silence created [|alex] {alertname="A"}`)
	if page.Stored {
		t.Error("it is stored")
	}
}

// A server that receives a silence, then cuts the connection, may have it.
func TestDashboardAuditLost(t *testing.T) {
	r := startReceiver(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodGet {
			panic(http.ErrAbortHandler)
		}
		again, err := http.NewRequestWithContext(request.Context(), request.Method, r.url+request.URL.RequestURI(), nil)
		if err != nil {
			t.Error(err)
			return
		}
		response, err := http.DefaultClient.Do(again)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer func() { _ = response.Body.Close() }()
		w.Header().Set("Content-Type", response.Header.Get("Content-Type"))
		w.WriteHeader(response.StatusCode)
		_, _ = io.Copy(w, response.Body)
	}))
	t.Cleanup(proxy.Close)
	b := startBoard(t, `servers: [{name: a, url: "`+proxy.URL+`"}]`)
	waitFor(t, "the first answer", func() bool { return b.states() == "a=up" })
	if results := b.silence("x", watch.Target{Server: "a"}); results[0].Error == "" {
		t.Fatalf("results = %+v", results)
	}
	checkTold(t, told(b.audited("ba-dashboard", ""), "servers", "failed on", "unknown on"), `silence created [|alex] {alertname="A"}; unknown on=a`)
}

func TestDashboardAuditApprovals(t *testing.T) {
	s := newSite(t, stuck)
	path, _ := script(t, "")
	user := func(name string) string {
		return fmt.Sprintf("accounts: {users: [{name: %s, password_hash: %q, role: editor}]}\n", name, hashed(t, "one"))
	}
	acting := startAction(t, user("board")+s.config(`  - {name: a, title: Restart it, approval: true, runs: 3, wait: 1s, when: [{matchers: [alertname=QueueStuck]}], command: [`+path+"]}\n"))
	acting.user, acting.passwd = "board", "one"
	b := startBoard(t, user("ann")+fmt.Sprintf("servers: [{name: main, url: %q}]\nactions:\n  - {name: web-1, url: %q, basic_auth: {username: board, password: one}}\n", s.URL, acting.url))
	b.user, b.passwd = "ann", "one"
	answer := func(approve bool) {
		t.Helper()
		waitFor(t, "a run that waits", func() bool { return len(b.page().Actions.Waiting) == 1 })
		if code, text := b.post("approvals", fmt.Sprintf(`{"server":"web-1","id":%q,"approve":%t}`, b.page().Actions.Waiting[0].ID, approve)); code != 200 {
			t.Fatalf("status %d: %s", code, text)
		}
	}
	answer(true)
	answer(false)
	b.post("approvals", `{"server":"web-1","id":"old","approve":true}`) // Refused: it is not a change.
	checkTold(t, told(b.audited("ba-dashboard", ""), "ba-action", "runs"),
		"run refused [ann|] Restart it; ba-action=web-1; runs=act.sh\nrun approved [ann|] Restart it; ba-action=web-1; runs=act.sh")

	// ba-action knows the account, and the person that it gives.
	page := acting.audited("ba-action", "")
	checkTold(t, told(page, "runs", "reasons"),
		`run refused [board|ann] Restart it; runs=act.sh; reasons=alertname="QueueStuck": QueueStuck (node-1)`+"\n"+
			`run approved [board|ann] Restart it; runs=act.sh; reasons=alertname="QueueStuck": QueueStuck (node-1)`)
	if page.Events[0].TargetID != "a" || !page.Stored {
		t.Errorf("page = %+v", page)
	}
	acting.waitMetric("ba_action_audit_log_last_write_successful 1")
}

func TestDashboardAuditIncidents(t *testing.T) {
	receiver := startReceiver(t)
	if code, body := receiver.send("POST", "/api/v2/alerts", `[{"labels":{"alertname":"A"},"startsAt":"2026-01-01T00:00:00Z"}]`); code != 200 {
		t.Fatalf("status %d: %s", code, body)
	}
	lost := false
	incidents := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `{"incidents":[]}`)
		case lost:
			panic(http.ErrAbortHandler)
		default:
			_, _ = io.WriteString(w, `{"id":7}`)
		}
	}))
	t.Cleanup(incidents.Close)
	b := startBoard(t, `servers: [{name: a, url: "`+receiver.url+`"}]`+"\nincidents: {url: '"+incidents.URL+"'}\n")
	waitFor(t, "the alert", func() bool { return len(b.page().Alerts) == 1 })
	create := func() {
		b.post("incidents", `{"title":"It is down","level":"high","alerts":["`+b.page().Alerts[0].ID+`"],"createdBy":"alex"}`)
	}
	create()
	lost = true
	create()
	page := b.audited("ba-dashboard", "")
	checkTold(t, told(page, "level", "alerts", "result"),
		"incident created [|alex] It is down; level=high; alerts=1; result=unknown, the answer was lost\nincident created [|alex] It is down; level=high; alerts=1")
	if page.Events[0].TargetID != "" || page.Events[1].TargetID != "7" {
		t.Errorf("page = %+v", page)
	}
}

func TestStatusAudit(t *testing.T) {
	server := newFakeServer(t, "[]")
	products := "servers: [{name: a, url: '" + server.URL + "/prefix'}]\nproducts: [{name: shop, title: The shop, degraded: [{matchers: [alertname=X]}]}]\n"
	users := `accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}, {name: bob, password_hash: "` + hashed(t, "two") + `"}]}` + "\n"
	b := startProgram(t, status.Run, products+users+"storage_path: "+filepath.Join(t.TempDir(), "kept")+"\n")
	alice, bob := b.statusLogin("alice", "one"), b.statusLogin("bob", "two")
	const shop = statusAPI + "corrections/shop"
	until := in(time.Hour)
	for _, c := range []struct{ method, path, body string }{
		{"DELETE", shop, ""}, // There is none: nothing changes.
		{"PUT", shop, `{"state":"degraded","comment":"it is slow"}`},
		{"PUT", shop, `{"state":"operational","until":"` + until + `","comment":"it is slow"}`},
		{"PUT", shop, `{"state":"x"}`},
		{"PUT", statusAPI + "corrections/gone", `{"state":"degraded"}`},
		{"DELETE", shop, ""},
	} {
		b.logged(alice, c.method, c.path, c.body)
	}
	// Those who can only read the page of the team can read it too, but not the customers.
	response, body := b.logged(bob, "GET", statusAPI+"audit", "")
	var page audit.Page
	if err := json.Unmarshal([]byte(body), &page); err != nil || response.StatusCode != 200 {
		t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	checkTold(t, told(page, "state", "previous state", "previous end", "comment"),
		"correction removed [alice|] The shop; state=operational; comment=it is slow\n"+
			"correction changed [alice|] The shop; state=operational; previous state=degraded; previous end=until someone removes it; comment=it is slow\n"+
			"correction set [alice|] The shop; state=degraded; comment=it is slow")
	if code := b.status(nil, "GET", statusAPI+"audit", ""); code != 401 {
		t.Errorf("a customer: status %d", code)
	}

	// Without accounts, the page is only for the customers.
	open := startProgram(t, status.Run, products+"storage_path: "+filepath.Join(t.TempDir(), "kept")+"\n")
	if code := open.status(nil, "GET", statusAPI+"audit", ""); code != 403 {
		t.Errorf("without accounts: status %d", code)
	}
}

func TestStatusClusterAudit(t *testing.T) {
	server := newFakeServer(t, "[]")
	c := newStatusCluster(t, 2, func(int) string {
		return "servers: [{name: a, url: '" + server.URL + "/prefix'}]\nproducts: [{name: shop, degraded: [{matchers: [alertname=X]}]}]\n" +
			`accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	})
	for _, b := range c.boards {
		b.user, b.passwd = "alice", "one" // For the metrics.
	}
	c.connected()
	events := func(i int) string {
		b := c.boards[i]
		_, body := b.logged(b.statusLogin("alice", "one"), "GET", statusAPI+"audit", "")
		var page audit.Page
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			t.Fatalf("%v: %s", err, body)
		}
		return told(page)
	}
	correct := func(i int, method, body string) {
		t.Helper()
		b := c.boards[i]
		if response, text := b.logged(b.statusLogin("alice", "one"), method, statusAPI+"corrections/shop", body); response.StatusCode != 200 {
			t.Fatalf("status %d: %s", response.StatusCode, text)
		}
	}
	correct(0, "PUT", `{"state":"degraded"}`)
	const first = "correction set [alice|] shop"
	waitForLong(t, "the event on the other one", func() bool { return events(1) == first })

	// An instance that was stopped learns what it missed.
	c.boards[0].stop()
	correct(1, "DELETE", "")
	c.start(0)
	const both = "correction removed [alice|] shop\n" + first
	waitForLong(t, "both events", func() bool { return events(0) == both && events(1) == both })

	// An instance of an older version does not know the audit log. Its position is never a change: it
	// must not ask again and again.
	ask := func(query string) (answer struct {
		ID       string
		Position struct{ Seq uint64 }
	}, body string) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), "GET", c.boards[0].url+"/api/cluster/v1/changes?program=ba-status&"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer cluster-secret")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		content, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != 200 || json.Unmarshal(content, &answer) != nil {
			t.Fatalf("status %d, %v: %s", response.StatusCode, err, content)
		}
		return answer, string(content)
	}
	old, body := ask("")
	if strings.Contains(body, "correction set") || old.ID == "" {
		t.Errorf("an old instance receives %s", body)
	}
	// The correction itself may come just after its event: this is a change, but the only one.
	var waited time.Duration
	for range 3 {
		started := time.Now()
		old, _ = ask(fmt.Sprintf("known=%s&seq=%d&wait=1s", old.ID, old.Position.Seq))
		if waited = time.Since(started); waited >= 900*time.Millisecond {
			return
		}
	}
	t.Errorf("an old instance only waits %s", waited)
}

func TestAuditRetentionCheck(t *testing.T) {
	config := filepath.Join(t.TempDir(), "c.yml")
	if err := os.WriteFile(config, []byte("servers: [{name: a, url: 'http://127.0.0.1:1'}]\naudit_retention: -1d\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for program, run := range map[string]command.Runner{"ba-dashboard": dashboard.Run, "ba-status": status.Run, "ba-action": action.Run, "ba-incident": incident.Run} {
		var out strings.Builder
		if code := run(t.Context(), []string{"check", "--config", config}, "dev", &out, &out); code == 0 || !strings.Contains(out.String(), "audit_retention must") {
			t.Errorf("%s: code %d: %s", program, code, out.String())
		}
	}
}
