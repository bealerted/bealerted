package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/service"
)

const auditPath = "/api/bealerted/v1/audit"

func openAudit(t *testing.T, path string, retention time.Duration) (*audit.Journal, *safeBuffer) {
	t.Helper()
	logs := &safeBuffer{}
	j, err := audit.Open(audit.Options{Path: path, Retention: retention, Log: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return j, logs
}

// actions lists what a query finds.
func auditActions(t *testing.T, j *audit.Journal, q audit.Query) string {
	t.Helper()
	if q.Limit == 0 {
		q.Limit = 100
	}
	page, err := j.List(q)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, e := range page.Events {
		list = append(list, e.Action)
	}
	return strings.Join(list, " ")
}

func TestAuditFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.jsonl")
		j, _ := openAudit(t, path, 30*24*time.Hour)
		j.Add(audit.Event{Action: "one", User: "alice", Author: "alice", Target: strings.Repeat("é", 2000), Details: map[string]string{"comment": "two\nlines", "empty": ""}})
		time.Sleep(10 * 24 * time.Hour)
		j.Add(audit.Event{Action: "two", Author: "bob"})
		checkMode := func() {
			t.Helper()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("audit file permissions = %04o, want 0600", got)
			}
		}
		checkMode()

		// A crash cuts the last line.
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(`{"id":"x","at":"2000`); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
		j, logs := openAudit(t, path, 30*24*time.Hour)
		if !strings.Contains(logs.String(), "cannot be read") {
			t.Errorf("logs = %s", logs)
		}
		page, err := j.List(audit.Query{Limit: 10})
		if err != nil || len(page.Events) != 2 {
			t.Fatalf("page = %+v, %v", page, err)
		}
		first := page.Events[1]
		if first.User != "alice" || first.Author != "" || len(first.Target) > 1010 || !strings.HasSuffix(first.Target, "é…") || len(first.Details) != 1 || first.Details["comment"] != "two\nlines" {
			t.Errorf("event = %+v", first)
		}
		if !slices.Equal(page.Actions, []string{"one", "two"}) || !page.Oldest.Equal(first.At) {
			t.Errorf("page = %+v", page)
		}
		time.Sleep(time.Minute)
		j.Add(audit.Event{Action: "three"}) // On its own line, despite the one that was cut.
		j, logs = openAudit(t, path, 30*24*time.Hour)
		if got := auditActions(t, j, audit.Query{}); got != "three two one" || logs.String() != "" {
			t.Errorf("events = %s, logs = %s", got, logs)
		}

		// A crash only cuts the end of the last line.
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, bytes.TrimSuffix(content, []byte("\n")), 0o600); err != nil {
			t.Fatal(err)
		}
		j, _ = openAudit(t, path, 30*24*time.Hour)
		time.Sleep(time.Minute)
		j.Add(audit.Event{Action: "four"})
		j, logs = openAudit(t, path, 30*24*time.Hour)
		if got := auditActions(t, j, audit.Query{}); got != "four three two one" || logs.String() != "" {
			t.Errorf("events = %s, logs = %s", got, logs)
		}

		// What is too old leaves the memory and the disk.
		time.Sleep(21 * 24 * time.Hour)
		j.Clean()
		checkMode()
		content, err = os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := auditActions(t, j, audit.Query{}); got != "four three two" || strings.Contains(string(content), "alice") {
			t.Errorf("events = %s, file = %s", got, content)
		}
		time.Sleep(21 * 24 * time.Hour)
		if j, _ = openAudit(t, path, 30*24*time.Hour); auditActions(t, j, audit.Query{}) != "" {
			t.Error("old events after a restart")
		}
	})
}

// A shorter retention takes effect on reload. Extending it later must not
// bring the removed events back from disk.
func TestAuditRetentionReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.jsonl")
		const day = 24 * time.Hour
		j, _ := openAudit(t, path, day)
		j.Add(audit.Event{Action: "old"})
		time.Sleep(2 * time.Hour)
		j.Add(audit.Event{Action: "recent"})
		events, _ := j.Since(0)
		if len(events) != 2 {
			t.Fatalf("got %d events before reload", len(events))
		}

		j.Keep(time.Hour)
		if got := auditActions(t, j, audit.Query{}); got != "recent" {
			t.Errorf("after reload: %q", got)
		}
		if j.Merge(events) {
			t.Error("accepted expired or duplicate events from a peer")
		}
		j, _ = openAudit(t, path, day)
		if got := auditActions(t, j, audit.Query{}); got != "recent" {
			t.Errorf("after restart: %q", got)
		}

		j.Keep(0)
		j.Add(audit.Event{Action: "disabled"})
		j.Keep(day)
		j.Add(audit.Event{Action: "new"})
		j, _ = openAudit(t, path, day)
		if got := auditActions(t, j, audit.Query{}); got != "new" {
			t.Errorf("after enabling the journal again: %q", got)
		}
	})
}

func TestAuditOtherFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	for _, content := range []string{"{\"version\":2}\n", "text\n", `{"id":"x"}` + "\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := audit.Open(audit.Options{Path: path, Retention: time.Hour, Log: slog.New(slog.DiscardHandler)}); err == nil || !strings.Contains(err.Error(), "another format") {
			t.Errorf("%q: error %v", content, err)
		}
		if after, _ := os.ReadFile(path); string(after) != content {
			t.Errorf("%q was changed", content)
		}
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	openAudit(t, path, time.Hour) // An empty file has no event.
}

// A disk that refuses a write loses nothing once it works again.
func TestAuditDisk(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "audit.jsonl")
	var results []bool
	j, err := audit.Open(audit.Options{Path: path, Retention: time.Hour, Log: slog.New(slog.DiscardHandler), Saved: func(err error) { results = append(results, err == nil) }})
	if err != nil {
		t.Fatal(err)
	}
	j.Add(audit.Event{Action: "one"})
	j.Add(audit.Event{Action: "two"})
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j.Clean()
	j.Clean() // Nothing is left to write.
	j.Add(audit.Event{Action: "three"})
	if !slices.Equal(results, []bool{false, false, true, true}) {
		t.Errorf("results = %v", results)
	}
	j, _ = openAudit(t, path, time.Hour)
	if got := auditActions(t, j, audit.Query{}); got != "three two one" {
		t.Errorf("events = %s", got)
	}
}

func TestAuditQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		j, _ := openAudit(t, "", time.Hour)
		if j.Stored() {
			t.Error("stored without a path")
		}
		start := time.Now()
		for i := range 5 {
			j.Add(audit.Event{Action: fmt.Sprint("a", i%2), User: []string{"alice", "ba-dashboard"}[i%2], Author: "Bob", Target: fmt.Sprintf(`{host="H%d"}`, i), Details: map[string]string{"comment": "Été"}})
			time.Sleep(time.Minute)
		}
		for want, q := range map[string]audit.Query{
			"a0 a1 a0 a1 a0": {},
			"a1 a1":          {Action: "a1"},
			"a0 a0 a0":       {User: "alice"},
			"a0":             {Words: []string{"h4", "ÉTÉ", "ALICE"}},
			"":               {Words: []string{"h4", "ba-dashboard"}},
			"a0 a1":          {From: start.Add(3 * time.Minute)},
			"a1 a0":          {To: start.Add(time.Minute)},
		} {
			if got := auditActions(t, j, q); got != want {
				t.Errorf("%+v: %s, want %s", q, got, want)
			}
		}
		if got := auditActions(t, j, audit.Query{User: "Bob"}); got != "a0 a1 a0 a1 a0" {
			t.Errorf("author: %s", got)
		}
		// An event that arrives between two pages changes neither of them.
		var targets []string
		q := audit.Query{Limit: 2}
		for range 3 {
			page, err := j.List(q)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range page.Events {
				targets = append(targets, e.Target[7:9])
			}
			q.Cursor = page.Next
			j.Add(audit.Event{Action: "new"})
		}
		if got := strings.Join(targets, " "); got != "H4 H3 H2 H1 H0" || q.Cursor != "" {
			t.Errorf("pages = %s, cursor = %q", got, q.Cursor)
		}
		for _, cursor := range []string{"x", "2000_x", "2000-01-01T00:00:00Z"} {
			if _, err := j.List(audit.Query{Cursor: cursor, Limit: 1}); err == nil {
				t.Errorf("cursor %q is accepted", cursor)
			}
		}
	})
}

func TestAuditMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _ := openAudit(t, "", time.Hour)
		path := filepath.Join(t.TempDir(), "audit.jsonl")
		b, _ := openAudit(t, path, time.Hour)
		a.Add(audit.Event{Action: "a1"})
		time.Sleep(time.Minute)
		b.Add(audit.Event{Action: "b1"})
		time.Sleep(time.Minute)
		a.Add(audit.Event{Action: "a2"})
		events, known := a.Since(0)
		if !b.Merge(events) || b.Merge(events) {
			t.Error("merged once is not enough, or twice is something new")
		}
		if events, _ := a.Since(known); len(events) != 0 {
			t.Errorf("events = %+v", events)
		}
		back, _ := b.Since(0)
		if !a.Merge(back) {
			t.Error("nothing comes back")
		}
		restarted, _ := openAudit(t, path, time.Hour)
		for name, j := range map[string]*audit.Journal{"a": a, "b": b, "restarted": restarted} {
			if got := auditActions(t, j, audit.Query{}); got != "a2 b1 a1" {
				t.Errorf("%s = %s", name, got)
			}
		}
		// What is too old does not come back, nor what is invalid.
		time.Sleep(59 * time.Minute)
		a.Clean()
		old, _ := b.Since(0)
		if a.Merge(append(old, audit.Event{Action: "x"}, audit.Event{ID: "x"})) || auditActions(t, a, audit.Query{}) != "a2" {
			t.Errorf("a = %s", auditActions(t, a, audit.Query{}))
		}
		var none *audit.Journal
		none.Add(audit.Event{})
		none.Clean()
		if events, position := none.Since(3); none.Merge(old) || len(events) != 0 || position != 0 {
			t.Error("a nil journal has something")
		}
	})
}

func TestAuditLimit(t *testing.T) {
	now := time.Now()
	events := make([]audit.Event, audit.MaxEvents+10)
	for i := range events {
		events[i] = audit.Event{ID: fmt.Sprint(i), Action: "x", At: now.Add(time.Duration(i-len(events)) * time.Millisecond)}
	}
	path := filepath.Join(t.TempDir(), "audit.jsonl")
	j, _ := openAudit(t, path, time.Hour)
	if !j.Merge(events) || j.Merge(events[:10]) { // Those that are forgotten do not turn between the instances.
		t.Error("unexpected result")
	}
	j.Clean()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	page, err := j.List(audit.Query{Limit: 1})
	if lines := strings.Count(string(content), "\n"); lines != audit.MaxEvents+1 || err != nil || !page.Oldest.Equal(events[10].At) || page.Events[0].ID != events[len(events)-1].ID {
		t.Errorf("%d lines, page %+v, %v", lines, page, err)
	}
}

type auditPage struct {
	Events []audit.Event
	Next   string
}

// summary tells who did what.
func (p auditPage) summary() string {
	var list []string
	for _, e := range p.Events {
		list = append(list, fmt.Sprintf("%s/%s: %s %s", e.User, e.Author, e.Action, e.Target))
	}
	return strings.Join(list, "\n")
}

func TestAuditService(t *testing.T) {
	r := storedRunning(t, newChatServer(t).URL)
	keep := func(o *service.Options) { o.AuditRetention = time.Hour }
	startStored(t, r, keep, withHistory)
	silence := func(id, end, comment string) string {
		return `{"id":"` + id + `","matchers":[{"name":"a","value":"b","isRegex":false}],"startsAt":"2099-01-01T00:00:00Z","endsAt":"` + end + `","createdBy":"carol","comment":"` + comment + `"}`
	}
	var created struct{ SilenceID, ID string }
	send := func(method, path, body string) {
		t.Helper()
		status, answer := r.send(method, path, body)
		if status != 200 {
			t.Fatalf("%s %s: status %d: %s", method, path, status, answer)
		}
		_ = json.Unmarshal([]byte(answer), &created)
	}
	send("POST", "/api/v2/silences", silence("", "2100-01-01T00:00:00Z", "first"))
	id := created.SilenceID
	send("POST", "/api/v2/silences", silence(id, "2101-01-01T00:00:00Z", "first"))
	if created.SilenceID != id {
		t.Fatal("the silence is replaced")
	}
	send("DELETE", "/api/v2/silence/"+id, "")
	const recurringPath = "/api/bealerted/v1/recurring-silences"
	send("POST", recurringPath, recurringBody)
	repeated := created.ID
	send("POST", recurringPath, strings.Replace(strings.Replace(recurringBody, `{"matchers"`, `{"id":"`+repeated+`","matchers"`, 1), "0 2 *", "0 3 *", 1))
	send("DELETE", recurringPath+"/"+repeated, "")
	send("POST", "/api/ui/v1/receivers/test", `{"receiver":"ops"}`)
	send("POST", "/api/v2/alerts", `[{"labels":{"alertname":"A"}}]`) // Nobody changes something.
	send("POST", "/-/reload", "")

	want := `/: configuration reloaded 
/: receiver tested ops
/: recurring silence deleted {a="b"}
/someone: recurring silence changed {a="b"}
/someone: recurring silence created {a="b"}
/: silence ended {a="b"}
/carol: silence changed {a="b"}
/carol: silence created {a="b"}`
	var page auditPage
	r.getJSON(auditPath, &page)
	if got := page.summary(); got != want {
		t.Fatalf("audit log:\n%s\nwant:\n%s", got, want)
	}
	if d := page.Events[6].Details; page.Events[6].TargetID != id || d["end"] != "2101-01-01T00:00:00Z" || d["previous end"] != "2100-01-01T00:00:00Z" || d["comment"] != "first" || d["previous comment"] != "" {
		t.Errorf("change = %+v", page.Events[6])
	}
	if d := page.Events[3].Details; d["schedule"] != "0 3 * * *" || d["previous schedule"] != "0 2 * * *" || d["previous duration"] != "" {
		t.Errorf("recurring change = %+v", d)
	}
	r.getJSON(auditPath+"?user=carol&limit=1&action="+url.QueryEscape("silence created"), &page)
	if len(page.Events) != 1 || page.Next != "" {
		t.Errorf("page = %+v", page)
	}
	for _, query := range []string{"limit=0", "limit=1001", "limit=x", "from=x", "to=2020", "cursor=x"} {
		if status, body := r.request("GET", auditPath+"?"+query); status != 400 || !strings.Contains(body, "invalid") {
			t.Errorf("%s: status %d: %s", query, status, body)
		}
	}
	// What is refused changes nothing.
	if status, _ := r.send("POST", "/api/v2/silences", "{}"); status != 400 {
		t.Errorf("status %d", status)
	}
	if status, _ := r.request("DELETE", "/api/v2/silence/none"); status != 404 {
		t.Errorf("status %d", status)
	}
	if !r.metric(`bealerted_storage_last_save_successful{file="audit"} 1`) {
		t.Error("no metric of the file")
	}

	r.stop()
	startStored(t, r, keep, withHistory)
	r.getJSON(auditPath, &page)
	if got := page.summary(); got != want {
		t.Errorf("after a restart:\n%s", got)
	}
	r.stop()
	startStored(t, r, withHistory)
	if status, _ := r.request("GET", auditPath); status != 404 {
		t.Errorf("without retention: status %d", status)
	}
	if status, _ := r.send("POST", "/api/v2/silences", silence("", "2100-01-01T00:00:00Z", "x")); status != 200 {
		t.Errorf("silence without audit log: status %d", status)
	}
}

func TestAuditAccounts(t *testing.T) {
	b := startBealerted(t, freeAddress(t), localAccounts(t))
	alice, bob := b.loginAt(ownAPI, "alice", "one"), b.loginAt(ownAPI, "bob", "two")
	if response, body := b.logged(alice, "POST", "/api/v2/silences", silenceBody); response.StatusCode != 200 {
		t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	if response, _ := b.logged(bob, "POST", "/api/v2/silences", silenceBody); response.StatusCode != 403 {
		t.Errorf("viewer: status %d", response.StatusCode)
	}
	b.user, b.passwd = "alice", "one" // A program, for someone.
	if response, body := b.logged(nil, "POST", "/api/v2/silences", silenceBody); response.StatusCode != 200 {
		t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	b.user = ""
	if response, _ := b.logged(nil, "GET", auditPath, ""); response.StatusCode != 401 {
		t.Errorf("nobody: status %d", response.StatusCode)
	}
	_, body := b.logged(bob, "GET", auditPath, "")
	var page auditPage
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatal(err)
	}
	if got := page.summary(); got != "alice/someone: silence created {a=\"b\"}\nalice/: silence created {a=\"b\"}" {
		t.Errorf("audit log:\n%s", got)
	}
}

// With basic_auth_users too, the name is the one that the password proves.
func TestAuditBasicAuth(t *testing.T) {
	b := startProgramAt(t, bealertedProgram, freeAddress(t), ownRoutes, `, basic_auth_users: {dave: "`+hashed(t, "four")+`"}`)
	b.user, b.passwd = "dave", "four"
	if response, body := b.logged(nil, "POST", "/api/v2/silences", silenceBody); response.StatusCode != 200 {
		t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	if _, body := b.logged(nil, "GET", auditPath, ""); !strings.Contains(body, `"user":"dave","author":"someone"`) {
		t.Errorf("audit log: %s", body)
	}
	// Without any password, a name proves nothing.
	open := startBealerted(t, freeAddress(t), "")
	open.user, open.passwd = "mallory", "x"
	if response, body := open.logged(nil, "POST", "/api/v2/silences", silenceBody); response.StatusCode != 200 {
		t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	if _, body := open.logged(nil, "GET", auditPath, ""); !strings.Contains(body, `"user":"","author":"someone"`) {
		t.Errorf("audit log: %s", body)
	}
}

func TestAuditCluster(t *testing.T) {
	m := newMembers(t, 2, func(_ int, o *service.Options) { o.AuditRetention = time.Hour })
	a, b := m.list[0], m.list[1]
	count := func(r *running, want int) func() bool {
		return func() bool {
			var page auditPage
			r.getJSON(auditPath, &page)
			return len(page.Events) == want
		}
	}
	for i, r := range []*running{a, b} {
		if status, body := r.send("POST", "/api/v2/silences", silenceBody); status != 200 {
			t.Fatalf("status %d: %s", status, body)
		}
		waitFor(t, "the event on the first one", count(a, i+1))
		waitFor(t, "the event on the second one", count(b, i+1))
	}
	var one, two auditPage
	a.getJSON(auditPath, &one)
	b.getJSON(auditPath, &two)
	if one.summary() != two.summary() || one.Events[0].ID != two.Events[0].ID {
		t.Errorf("different: %+v, %+v", one, two)
	}
	// An older instance does not know the audit log: it must not be told that something changed.
	var answer struct {
		Position map[string]any
		Changes  map[string]any
	}
	a.getJSON("/api/cluster/v1/changes?silences=0&notifications=0", &answer)
	if answer.Position["audit"] != 0.0 || answer.Changes["audit"] != nil {
		t.Errorf("answer to an old instance: %+v", answer)
	}
}

func BenchmarkAuditFullJournal(b *testing.B) {
	j, err := audit.Open(audit.Options{Retention: time.Hour, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		b.Fatal(err)
	}
	e := audit.Event{Action: "silence created", User: "alice"}
	for range audit.MaxEvents {
		j.Add(e)
	}
	b.Run("list", func(b *testing.B) {
		for b.Loop() {
			page, err := j.List(audit.Query{Limit: 50})
			if err != nil || len(page.Events) != 50 || page.Next == "" {
				b.Fatal("incomplete page", err)
			}
		}
	})
	b.Run("add", func(b *testing.B) {
		for b.Loop() {
			j.Add(e)
		}
	})
}
