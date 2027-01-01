package test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/watch"
)

// closed never opens, open always is, both in the format of Alertmanager.
const closed, open = `hours: [{years: ["2000"]}]`, `hours: [{years: ["2000"]}, {times: [{start_time: "00:00", end_time: "24:00"}]}]`

func TestActionHours(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	users := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	config := func(hours string) string {
		return users + s.config(`  - {name: a, when: [{matchers: [alertname=QueueStuck]}], `+hours+`, command: [`+path+`]}
  - {name: b, approval: true, when: [{matchers: [alertname=QueueStuck]}], `+hours+`, command: [`+path+`]}
  - {name: trial, dry_run: true, when: [{matchers: [alertname=QueueStuck]}], `+hours+`, command: [`+path+"]}\n")
	}
	b := startAction(t, config(closed))
	b.user, b.passwd = "ann", "one"
	for _, name := range []string{"a", "b", "trial"} {
		if got := b.waitAction(name, "held 0/1"); got.Hold != "it is outside its hours" || !got.NextAt.IsZero() || got.Approval != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	b.waitMetric(`ba_action_held{action="a"} 1`)
	time.Sleep(1200 * time.Millisecond)
	if runs() != 0 {
		t.Fatalf("%d runs", runs())
	}
	// The conditions have been met for long enough: it runs as soon as its hours start.
	b.configure(config(open))
	b.reload()
	b.waitAction("a", "stopped 1/1 success")
	b.waitAction("trial", "stopped 1/1 trial")
	b.waitMetric(`ba_action_held{action="a"} 0`)
	first := b.waitAction("b", "approval 0/1").Approval
	// The end of the hours takes the request away, and the next one is another one.
	b.configure(config(closed))
	b.reload()
	b.waitAction("b", "held 0/1")
	if status, text := b.answer(first.ID, true, ""); status != 409 {
		t.Errorf("outside the hours: %d %s", status, text)
	}
	b.waitAction("a", "stopped 1/1 success")     // New hours do not give new runs.
	b.waitMetric(`ba_action_held{action="a"} 0`) // Without a run left, nothing holds it.
	b.configure(config(open))
	b.reload()
	second := b.waitAction("b", "approval 0/1").Approval
	if second.ID == first.ID {
		t.Error("the old request is still there")
	}
	if status, text := b.answer(second.ID, true, ""); status != 200 {
		t.Errorf("in the hours: %d %s", status, text)
	}
	b.waitAction("b", "stopped 1/1 success")
	if runs() != 2 {
		t.Errorf("%d runs", runs())
	}
}

// A reload that changes nothing for an action keeps what holds it: the page does not tell that it is about to
// run, and the log does not tell again why it does not.
func TestActionHoldReload(t *testing.T) {
	s := newSite(t, stuck)
	path, _ := script(t, "")
	config := func(title string) string {
		return s.config(`  - {name: a, title: ` + title + `, ` + whenStuck + closed + `, command: [` + path + "]}\n")
	}
	b := startAction(t, config("One"))
	b.waitAction("a", "held 0/1")
	for _, title := range []string{"Two", "Three", "Four"} {
		b.configure(config(title))
		b.reload()
		waitFor(t, "the new title", func() bool { return b.actions()["a"].Title == title })
		if got := b.waitAction("a", "held 0/1"); got.Hold != "it is outside its hours" {
			t.Errorf("%s: %+v", title, got)
		}
	}
	time.Sleep(1200 * time.Millisecond) // Until the next look at the conditions.
	if n := strings.Count(b.logs.String(), "the action does not run now"); n != 1 {
		t.Errorf("the log tells %d times why it does not run, want once: %s", n, b.logs)
	}
}

func TestActionMaintenanceTimes(t *testing.T) {
	s := newSite(t, stuck)
	path, _ := script(t, "")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"maintenances":[{"id":7,"title":"Work","startsAt":"2026-01-01T10:00:00Z"}]}`)
	}))
	t.Cleanup(fake.Close)
	b := startAction(t, fmt.Sprintf("incidents: {url: %q}\n", fake.URL)+s.config(`  - {name: a, dry_run: true, when: [{matchers: [alertname=QueueStuck]}], command: [`+path+"]}\n"))
	waitFor(t, "a maintenance without an end", func() bool {
		got := b.actions()["a"]
		return got.Runs > 0 || strings.Contains(got.Hold, "the maintenance #7 has an invalid time interval")
	})
	if got := b.actions()["a"]; got.State != "held" || got.Runs != 0 {
		t.Errorf("incomplete maintenance: %+v", got)
	}
}

// With a real ba-incident.
func TestActionMaintenance(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	tickets := startProgram(t, incident.Run, fmt.Sprintf("servers: [{name: main, url: %q}]\ndatabase: {path: %q}\n", startReceiver(t).url, filepath.Join(t.TempDir(), "a.db")))
	plan := func(title, start string, matchers ...watch.Matcher) int64 {
		t.Helper()
		at := time.Now()
		if start != "" {
			at = at.Add(time.Hour)
		}
		body, err := json.Marshal(incident.Change{Title: title, Author: "ann", Servers: []string{"main"}, Matchers: matchers, StartsAt: at, EndsAt: at.Add(2 * time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		status, answer := tickets.post(incidentAPI+"maintenances", string(body))
		var made incident.Maintenance
		if err := json.Unmarshal([]byte(answer), &made); err != nil || status != 200 {
			t.Fatalf("status %d: %s", status, answer)
		}
		return made.ID
	}
	different := false
	plan("Later", "later", watch.Matcher{Name: "instance", Value: "node-1"})
	plan("Another machine", "", watch.Matcher{Name: "instance", Value: "node-2"})
	plan("All but this one", "", watch.Matcher{Name: "instance", Value: "node-1", IsEqual: &different}, watch.Matcher{Name: "team", Value: "db"})
	plan("Another name", "", watch.Matcher{Name: "instance", Value: "q:[2-9]", IsRegex: true})
	id := plan("Work on it", "", watch.Matcher{Name: "instance", Value: "node-1"}, watch.Matcher{Name: "unknown-label", Value: "x"})
	b := startAction(t, fmt.Sprintf("incidents: {url: %q}\n", tickets.url)+s.config(`  - {name: a, title: A, when: [{matchers: [alertname=QueueStuck]}], for: 1s, command: [`+path+`]}
  - {name: always, during_maintenance: true, when: [{matchers: [alertname=QueueStuck]}], command: [`+path+`]}
`))
	b.waitAction("always", "stopped 1/1 success")
	want := fmt.Sprintf("the maintenance #%d is in progress: Work on it", id)
	waitFor(t, "the maintenance", func() bool { return b.actions()["a"].Hold == want })
	b.waitMetric("ba_action_incident_up 1")
	time.Sleep(2200 * time.Millisecond) // Longer than for.
	if runs() != 1 {
		t.Fatalf("%d runs", runs())
	}
	// Once the work is over, for starts again, then it runs.
	if status, answer := tickets.post(fmt.Sprintf("%smaintenances/%d/end", incidentAPI, id), `{"author":"ann"}`); status != 200 {
		t.Fatalf("status %d: %s", status, answer)
	}
	b.waitAction("a", "stopped 1/1 success") // The others are not about this machine.
	if runs() != 2 {
		t.Errorf("%d runs", runs())
	}
}

// What cannot be known holds the actions.
func TestActionMaintenanceDoubt(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	var answer atomic.Value
	answer.Store("500")
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch text := answer.Load().(string); text {
		case "500", "401", "404":
			http.Error(w, "x", map[string]int{"500": 500, "401": 401, "404": 404}[text])
		default:
			_, _ = io.WriteString(w, text)
		}
	}))
	t.Cleanup(fake.Close)
	b := startAction(t, fmt.Sprintf("incidents: {url: %q}\n", fake.URL)+s.config(`  - {name: a, when: [{matchers: [alertname=QueueStuck]}], command: [`+path+`]}
  - {name: sum, when: [{query: sum}], command: [`+path+"]}\n"))
	now := func(matchers string) string {
		return fmt.Sprintf(`{"maintenances":[{"id":7,"title":"W\u001b","matchers":[%s],"startsAt":%q,"endsAt":%q}]}`, matchers, before(time.Minute), before(-time.Hour))
	}
	for _, test := range []struct{ answer, want string }{
		{"500", "ba-incident does not answer: HTTP status 500"}, {"401", "check basic_auth"}, {"404", "check its address"}, {"{}", "check its address"}, {"x", "check its address"},
		{now(`{"name":"a","value":"(","isRegex":true}`), "the maintenance #7 has an invalid label"},
	} {
		answer.Store(test.answer)
		waitFor(t, test.want, func() bool {
			got := b.actions()["a"]
			return got.State == "held" && strings.HasPrefix(got.Hold, "nobody knows whether a maintenance is in progress") && strings.Contains(got.Hold, test.want)
		})
	}
	b.waitMetric("ba_action_incident_up 0")
	// A sum has no label: it may be a part of any maintenance.
	s.change(func() { s.query = strings.Replace(oneSeries, `"instance":"q:1"`, "", 1) })
	answer.Store(now(`{"name":"instance","value":"node-2"}`))
	b.waitAction("a", "stopped 1/1 success")
	// Both responses hold sum. Wait until it has seen the valid maintenance.
	waitFor(t, "sum held by maintenance #7", func() bool {
		got := b.actions()["sum"]
		if !strings.HasPrefix(got.Hold, "the maintenance #7 is in progress: W") {
			return false
		}
		if got.State != "held" || got.Runs != 0 || got.MaxRuns != 1 || len(got.History) != 0 || strings.Contains(got.Hold, "\x1b") {
			t.Errorf("unexpected maintenance hold: %+v", got)
		}
		return true
	})
	answer.Store(`{"maintenances":[]}`)
	b.waitAction("sum", "stopped 1/1 success")
	if runs() != 2 {
		t.Errorf("%d runs", runs())
	}
}

func TestActionMaintenanceDelay(t *testing.T) {
	s := newSite(t, stuck)
	path, _ := script(t, "")
	end := time.Now().Add(4 * time.Second)
	data := fmt.Sprintf(`{"maintenances":[{"id":7,"title":"Work","matchers":[{"name":"instance","value":"node-1"}],"startsAt":%q,"endsAt":%q}]}`, before(time.Minute), end.Format(time.RFC3339Nano))
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, data) }))
	t.Cleanup(fake.Close)
	config := func(hours string) string {
		return fmt.Sprintf("incidents: {url: %q}\n", fake.URL) + s.config(`  - {name: a, dry_run: true, when: [{matchers: [alertname=QueueStuck]}], for: 10s, command: [`+path+`]}
  - {name: b, dry_run: true, when: [{matchers: [alertname=QueueStuck]}], for: 10s, `+hours+`, command: [`+path+"]}\n")
	}
	b := startAction(t, config(closed))
	waitFor(t, "maintenance #7", func() bool { return strings.Contains(b.actions()["a"].Hold, "maintenance #7") })
	if got := b.waitAction("a", "waiting 0/1"); got.NextAt.Before(end.Add(10 * time.Second)) {
		t.Errorf("next run %s, want at least 10s after %s", got.NextAt, end)
	}
	// The same work also took place outside the hours of b.
	b.configure(config(open))
	b.reload()
	if got := b.waitAction("b", "waiting 0/1"); got.NextAt.Before(end.Add(10 * time.Second)) {
		t.Errorf("after reopening: next run %s, want at least 10s after %s", got.NextAt, end)
	}
}
