package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
)

func TestIncidentReview(t *testing.T) {
	testIncidentReview(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`)
}

// review sends a request about the review of an incident, and returns the answer or the error.
func (b *board) review(method string, id int64, c incident.Change) (status int, r incident.Review, answer string) {
	b.t.Helper()
	path := fmt.Sprintf("incidents/%d/review", id)
	if method == "GET" {
		var response *http.Response
		response, answer = b.ask(method, incidentAPI+path)
		status = response.StatusCode
	} else {
		status, _, answer = b.call(method, path, c)
	}
	if err := json.Unmarshal([]byte(answer), &r); err != nil {
		b.t.Fatalf("%v: %s", err, answer)
	}
	return status, r, answer
}

func timeline(r incident.Review) string {
	var lines []string
	for _, one := range r.Timeline {
		lines = append(lines, strings.TrimSpace(fmt.Sprintf("%s %s %s: %s", one.Kind, one.Author, one.Status, one.Text)))
	}
	return strings.Join(lines, "\n")
}

func testIncidentReview(t *testing.T, database string) {
	start := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339) }
	disk := fakeAlert(`{"alertname":"Disk","host":"1"}`, start(2*time.Hour), free)
	server := newFakeServer(t, "["+fakeGroup("ops", disk, fakeAlert(`{"alertname":"Disk","host":"2"}`, start(2*time.Hour-50*time.Second), free), fakeAlert(`{"alertname":"Slow_[x](y)"}`, start(time.Hour), free))+"]")
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]`+"\ndatabase: "+database+"\n")
	waitFor(t, "the alerts", func() bool { return len(b.incidentAlerts().Alerts) == 3 })
	var keys []string
	for _, a := range b.incidentAlerts().Alerts {
		keys = append(keys, a.ID)
	}
	i := b.must("POST", "incidents", incident.Change{Title: "Full *disks*", Level: "high", Text: "# We look\n- at <b>it</b>\n1. https://example.com/a_b?c=*d", Public: true, Alerts: keys, Author: "robin"})
	at := fmt.Sprintf("incidents/%d", i.ID)

	// Before the end, the facts are there, but nobody writes.
	status, r, _ := b.review("GET", i.ID, incident.Change{})
	if status != 200 || r.Version != 0 || r.Incident.Title != i.Title || !r.IdentifiedAt.IsZero() || r.Incident.Reviewed || time.Since(r.FirstAlertAt).Round(time.Hour) != 2*time.Hour {
		t.Errorf("status %d: %+v", status, r)
	}
	if status, _, answer := b.review("PUT", i.ID, incident.Change{Cause: "a"}); status != 409 || !strings.Contains(answer, "not resolved") {
		t.Errorf("status %d: %s", status, answer)
	}
	only := "[" + fakeGroup("ops", disk) + "]"
	server.groups.Store(&only)
	waitFor(t, "the end of two alerts", func() bool { return b.incident(i.ID).FiringCount == 1 })
	b.must("POST", at+"/messages", incident.Change{Text: "Found", Status: "identified"})
	b.must("POST", at+"/messages", incident.Change{Status: "resolved"})
	if status, _, answer := b.review("PUT", i.ID, incident.Change{Summary: " \n"}); status != 400 || !strings.Contains(answer, "at least one text") {
		t.Errorf("status %d: %s", status, answer)
	}
	if b.incident(i.ID).Reviewed {
		t.Error("a refused review is kept")
	}

	status, r, answer := b.review("PUT", i.ID, incident.Change{Cause: " The logs\nare **big** ", Next: "- [ ] rotate them"})
	if status != 200 || r.Version != 1 || r.Cause != "The logs\nare **big**" || r.Summary != "" || r.Next != "- [ ] rotate them" || r.CreatedBy != "alex" || r.UpdatedBy != "alex" || time.Since(r.UpdatedAt).Abs() > time.Minute || !r.Incident.Reviewed {
		t.Errorf("status %d: %s", status, answer)
	}
	if strings.Join(r.People, " ") != "robin alex" || r.IdentifiedAt.IsZero() {
		t.Errorf("review = %+v", r)
	}
	// Two people write at the same time: the second one is told.
	if status, r, answer = b.review("PUT", i.ID, incident.Change{Version: 1, Cause: "Logs", Summary: "A stop", Author: "robin"}); status != 200 || r.Version != 2 || r.CreatedBy != "alex" || r.UpdatedBy != "robin" || r.Next != "" {
		t.Errorf("status %d: %s", status, answer)
	}
	for _, version := range []int64{0, 1, 3} {
		if status, _, answer := b.review("PUT", i.ID, incident.Change{Version: version, Cause: "Mine"}); status != 409 || !strings.Contains(answer, "robin changed this review since you read it") {
			t.Errorf("version %d: status %d: %s", version, status, answer)
		}
	}
	if _, again, _ := b.review("GET", i.ID, incident.Change{}); !equalJSON(t, again, r) {
		t.Errorf("review = %+v, want %+v", again, r)
	}
	// The log tells it once, and the timeline does not.
	if got := incidentLog(b.incident(i.ID)); strings.Count(got, "reviewed by alex") != 1 || strings.Contains(got, "reviewed by robin") {
		t.Errorf("log = %s", got)
	}
	// The alerts have the time of the first one of their minute, so they are over after the opening.
	want := `alerts-started  : Disk (2)
alerts-started  : Slow_[x](y)
created robin investigating:
message robin : # We look
- at <b>it</b>
1. https://example.com/a_b?c=*d
alerts-over  : Disk, Slow_[x](y)
message alex identified: Found
message alex resolved:`
	if got := timeline(r); got != want {
		t.Errorf("timeline = %s", got)
	}
	if !r.Timeline[0].At.Equal(r.FirstAlertAt) || r.FirstAlertAt.After(r.Timeline[1].At) {
		t.Errorf("first alert at %v, timeline = %+v", r.FirstAlertAt, r.Timeline)
	}

	// The file has the same, and the texts of others cannot change it.
	response, file := b.ask("GET", incidentAPI+at+"/review.md?zone=Asia/Tokyo")
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/markdown; charset=utf-8" || response.Header.Get("Content-Disposition") != fmt.Sprintf(`attachment; filename="incident-%d.md"`, i.ID) {
		t.Errorf("status %d, %v", response.StatusCode, response.Header)
	}
	tokyo, err := time.LoadLocation("Asia/Tokyo")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		fmt.Sprintf("# Review of the incident #%d: Full \\*disks\\*\n\n- **Level:** high\n- **First alert:** %s\n", i.ID, r.FirstAlertAt.In(tokyo).Format("2006-01-02 15:04")),
		"- **People:** robin, alex\n- **Time zone:** Asia/Tokyo\n\n## What happened\n\nA stop\n\n## Cause\n\nLogs\n\n## What to do next\n\n_Not written yet._\n\n## Timeline\n\n",
		"** Alerts started: Slow\\_\\[x\\](y)\n",
		"** robin (public): \\# We look\\\n  \\- at \\<b\\>it\\</b\\>\\\n  1\\. <https://example.com/a_b?c=*d>\n",
		"** alex, status identified: Found\n", "** alex, status resolved\n",
	} {
		if !strings.Contains(file, want) {
			t.Errorf("no %q in\n%s", want, file)
		}
	}
	if response, body := b.ask("GET", incidentAPI+at+"/review.md?zone=Mars"); response.StatusCode != 400 || !strings.Contains(body, "invalid zone") {
		t.Errorf("status %d: %s", response.StatusCode, body)
	}
	for _, path := range []string{"incidents/999999/review", "incidents/999999/review.md"} {
		if response, body := b.ask("GET", incidentAPI+path); response.StatusCode != 404 || !strings.Contains(body, "does not exist") {
			t.Errorf("%s: status %d: %s", path, response.StatusCode, body)
		}
	}
	if status, _, answer := b.review("PUT", 999999, incident.Change{Cause: "a"}); status != 404 {
		t.Errorf("status %d: %s", status, answer)
	}
	if status, _, answer := b.review("PUT", i.ID, incident.Change{Version: 2, Cause: strings.Repeat("é", 20001)}); status != 400 || !strings.Contains(answer, "the cause must have 20000 characters at most") {
		t.Errorf("status %d: %s", status, answer)
	}

	// An incident that is open again keeps its review, which can still change.
	b.must("POST", at+"/messages", incident.Change{Status: "monitoring"})
	if status, r, answer := b.review("PUT", i.ID, incident.Change{Version: 2, Cause: "Logs, again"}); status != 200 || r.Version != 3 || !r.Incident.ResolvedAt.IsZero() {
		t.Errorf("status %d: %s", status, answer)
	}
	if _, file := b.ask("GET", incidentAPI+at+"/review.md"); !strings.Contains(file, "- **Resolved:** not yet\n- **People:**") || !strings.Contains(file, "**Time zone:** UTC\n") {
		t.Errorf("file = %s", file)
	}
	// Nothing of it goes to ba-status.
	if _, body := b.ask("GET", incidentAPI+"public"); strings.Contains(body, "Logs") || strings.Contains(body, "review") {
		t.Errorf("public = %s", body)
	}
	if list := b.incidents(""); list.Incidents[0].ID != i.ID || !list.Incidents[0].Reviewed {
		t.Errorf("incident = %+v", list.Incidents[0])
	}
}
