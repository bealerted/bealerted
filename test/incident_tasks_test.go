package test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
)

func TestIncidentTasks(t *testing.T) {
	testIncidentTasks(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`)
}

// task adds or changes a task, and returns the answer or the error.
func (b *board) task(method, path string, c incident.Change) (int, incident.Task, string) {
	b.t.Helper()
	status, _, answer := b.call(method, path, c)
	var one incident.Task
	if err := json.Unmarshal([]byte(answer), &one); err != nil {
		b.t.Fatalf("%v: %s", err, answer)
	}
	return status, one, answer
}

func (b *board) tasks(query string) incident.Tasks {
	b.t.Helper()
	var list incident.Tasks
	if response, body := b.ask("GET", incidentAPI+"tasks"+query); response.StatusCode != 200 || json.Unmarshal([]byte(body), &list) != nil {
		b.t.Fatalf("status %d: %s", response.StatusCode, body)
	}
	return list
}

func taskNames(list []incident.Task) string {
	var names []string
	for _, one := range list {
		name := one.Title + ":" + one.State
		if one.Late {
			name += ":late"
		}
		names = append(names, name)
	}
	return strings.Join(names, " ")
}

// reminders returns the alerts about the tasks that are late.
func (b *board) reminders() string {
	var list []string
	for _, a := range b.incidentAlerts().Alerts {
		if a.Labels["alertname"] == "BaIncidentTaskLate" && a.State == "firing" {
			list = append(list, fmt.Sprintf("%s %s %s %s: %s", a.Labels["task"], a.Labels["person"], a.Labels["level"], a.Annotations["summary"], a.Annotations["description"]))
		}
	}
	return strings.Join(list, "\n")
}

func testIncidentTasks(t *testing.T, database string) {
	r := startReceiver(t)
	config := `servers: [{name: a, url: "` + r.url + `"}]` + "\nexternal_url: https://incidents.example.com/x/\ndatabase: " + database + "\n"
	b := startProgram(t, incident.Run, config)
	i := b.must("POST", "incidents", incident.Change{Title: "Full disks", Text: "a", Public: true, PublicTitle: "Slow"})
	other := b.must("POST", "incidents", incident.Change{Title: "Other"})
	at := fmt.Sprintf("incidents/%d/tasks", i.ID)
	if i.Tasks != nil || taskNames(b.tasks("").Tasks) != "" {
		t.Errorf("tasks = %+v", i.Tasks)
	}

	for want, c := range map[string]incident.Change{
		"write what to do":         {Title: " \n", Person: "robin", Due: "2199-01-31"},
		"a person is required":     {Title: "a", Person: " ", Due: "2199-01-31"},
		"a date such as":           {Title: "a", Person: "robin", Due: "2199-02-31"},
		"a date such as 2027-01":   {Title: "a", Person: "robin", Due: "20270-1-1"},
		"unknown state":            {Title: "a", Person: "robin", Due: "2199-01-31", State: "lost"},
		"the person must have 100": {Title: "a", Person: strings.Repeat("é", 101), Due: "2199-01-31"},
	} {
		if status, _, answer := b.task("POST", at, c); status != 400 || !strings.Contains(answer, want) {
			t.Errorf("%s: status %d: %s", want, status, answer)
		}
	}
	if status, _, answer := b.task("POST", "incidents/999999/tasks", incident.Change{Title: "a", Person: "robin", Due: "2199-01-31"}); status != 404 {
		t.Errorf("status %d: %s", status, answer)
	}
	if status, _, answer := b.task("PUT", "tasks/999999", incident.Change{Title: "a", Person: "robin", Due: "2199-01-31", State: "open"}); status != 404 || !strings.Contains(answer, "this task does not exist") {
		t.Errorf("status %d: %s", status, answer)
	}

	// The incident is still open: nobody has to wait for its end.
	_, later, _ := b.task("POST", at, incident.Change{Title: "later", Person: " sam ", Due: "2199-01-31"})
	if later.Version != 1 || later.Person != "sam" || later.Due != "2199-01-31" || later.State != "open" || later.Late || later.CreatedBy != "alex" || later.Incident != i.ID || !later.ClosedAt.IsZero() || time.Since(later.CreatedAt).Abs() > time.Minute {
		t.Errorf("task = %+v", later)
	}
	b.task("POST", fmt.Sprintf("incidents/%d/tasks", other.ID), incident.Change{Title: "soon", Person: "robin", Due: "2199-01-01"})
	_, late, _ := b.task("POST", at, incident.Change{Title: "[late] é", Person: "robin", Due: "2026-01-31"})
	list := b.tasks("")
	if got := taskNames(list.Tasks); got != "[late] é:open:late soon:open later:open" || list.More || strings.Join(list.People, " ") != "robin sam" || list.Tasks[0].IncidentTitle != "Full disks" || len(list.Reminders) != 1 {
		t.Errorf("tasks = %s: %+v", got, list)
	}
	if got := taskNames(b.tasks("?person=robin").Tasks); got != "[late] é:open:late soon:open" {
		t.Errorf("tasks of robin = %s", got)
	}
	if got := b.incident(i.ID); taskNames(got.Tasks) != "[late] é:open:late later:open" || got.OpenTasks != 2 {
		t.Errorf("tasks = %+v", got.Tasks)
	}
	if _, metrics := b.ask("GET", "/metrics"); !strings.Contains(metrics, "\nba_incident_open_tasks 3\n") || !strings.Contains(metrics, "\nba_incident_late_tasks 1\n") {
		t.Errorf("metrics = %s", metrics)
	}

	want := fmt.Sprintf("%d robin low Late: [late] é: robin had to do it by 2026-01-31, after the incident #%d: Full disks", late.ID, i.ID)
	waitForLong(t, "the reminder", func() bool { return b.reminders() == want })
	for _, a := range b.incidentAlerts().Alerts {
		if a.Link != fmt.Sprintf("https://incidents.example.com/x/ba-incident/#/incidents/%d", i.ID) {
			t.Errorf("link = %s", a.Link)
		}
	}

	// Another date ends the reminder. Two people change it at the same time: the second one is told.
	path := fmt.Sprintf("tasks/%d", late.ID)
	c := incident.Change{Title: "[late] é", Person: "robin", Due: "2199-03-01", State: "open", Version: 1}
	if status, one, answer := b.task("PUT", path, c); status != 200 || one.Version != 2 || one.Late {
		t.Errorf("status %d: %s", status, answer)
	}
	if status, _, answer := b.task("PUT", path, c); status != 409 || !strings.Contains(answer, "alex changed this task since you read it") {
		t.Errorf("status %d: %s", status, answer)
	}
	waitForLong(t, "the end of the reminder", func() bool { return b.reminders() == "" })
	c.Version, c.Due = 2, "2026-01-31"
	b.task("PUT", path, c)
	waitForLong(t, "the reminder again", func() bool { return b.reminders() == want })
	c.Version, c.State = 3, "done"
	if status, one, answer := b.task("PUT", path, c); status != 200 || one.Late || one.State != "done" || time.Since(one.ClosedAt).Abs() > time.Minute {
		t.Errorf("status %d: %s", status, answer)
	}
	waitForLong(t, "the end once it is done", func() bool { return b.reminders() == "" })
	c.Version, c.State = 4, "open"
	if _, one, _ := b.task("PUT", path, c); !one.ClosedAt.IsZero() || !one.Late {
		t.Errorf("task = %+v", one)
	}
	c.Version, c.State = 5, "dropped"
	b.task("PUT", path, c)
	if got := taskNames(b.tasks("").Tasks) + ", " + taskNames(b.tasks("?state=closed").Tasks) + "," + taskNames(b.tasks(fmt.Sprintf("?state=closed&before=%d", late.ID)).Tasks); got != "soon:open later:open, [late] é:dropped," {
		t.Errorf("tasks = %s", got)
	}
	for _, query := range []string{"?state=all", "?before=a"} {
		if response, _ := b.ask("GET", incidentAPI+"tasks"+query); response.StatusCode != 400 {
			t.Errorf("%s: status %d", query, response.StatusCode)
		}
	}

	// A change of the date is only in the audit log.
	if got := incidentLog(b.incident(i.ID)); strings.Count(got, "task-") != 5 || !strings.Contains(got, "task-reopened by alex") {
		t.Errorf("log = %s", got)
	}
	if got := told(b.audited("ba-incident", ""), "due", "previous due"); strings.Count(got, "task ") != 8 || !strings.Contains(got, "2199-03-01") {
		t.Errorf("audit = %s", got)
	}

	// The review has them, and nothing is for the customers.
	b.must("POST", fmt.Sprintf("incidents/%d/messages", i.ID), incident.Change{Status: "resolved"})
	_, review, _ := b.review("GET", i.ID, incident.Change{})
	if taskNames(review.Incident.Tasks) != "later:open [late] é:dropped" || strings.Contains(timeline(review), "task-") {
		t.Errorf("review = %+v", review)
	}
	if _, file := b.ask("GET", incidentAPI+fmt.Sprintf("incidents/%d/review.md", i.ID)); !strings.Contains(file, "- [ ] later: sam, by 2199-01-31\n- [x] \\[late\\] é: robin, by 2026-01-31, dropped\n") {
		t.Errorf("file = %s", file)
	}
	if _, body := b.ask("GET", incidentAPI+"public"); strings.Contains(body, "later") || strings.Contains(body, "robin") {
		t.Errorf("public = %s", body)
	}
}

// Without reminders, no alert is sent, and a reload changes that.
func TestIncidentTaskReminders(t *testing.T) {
	r := startReceiver(t)
	config := `servers: [{name: a, url: "` + r.url + `"}]` + "\ndatabase: {path: \"" + filepath.Join(t.TempDir(), "a.db") + "\"}\n"
	b := startProgram(t, incident.Run, config+"tasks: {level: none}\n")
	i := b.must("POST", "incidents", incident.Change{Title: "a"})
	b.task("POST", fmt.Sprintf("incidents/%d/tasks", i.ID), incident.Change{Title: "late", Person: "robin", Due: "2026-01-31"})
	time.Sleep(2 * time.Second)
	if list := b.tasks(""); b.reminders() != "" || len(list.Reminders) != 0 || !list.Tasks[0].Late {
		t.Errorf("reminders = %q, %+v", b.reminders(), list)
	}
	b.configure(config + "tasks: {level: high, labels: {team: infra}}\n")
	b.reload()
	waitForLong(t, "the reminder", func() bool { return strings.Contains(b.reminders(), "robin high Late: late") })
	if got := b.incidentAlerts().Alerts[0].Labels["team"]; got != "infra" {
		t.Errorf("team = %q", got)
	}
	b.configure(config + "tasks: {level: none}\n")
	b.reload()
	waitForLong(t, "the end of the reminder", func() bool { return b.reminders() == "" })
	if list := b.tasks(""); len(list.Reminders) != 0 {
		t.Errorf("reminders = %+v", list.Reminders)
	}
}

func TestIncidentTaskSettings(t *testing.T) {
	database := "database: {path: \"" + filepath.Join(t.TempDir(), "a.db") + "\"}\n"
	for settings, want := range map[string]string{
		"{level: urgent}":        "invalid level, want critical, high, medium, low or none",
		"{remind_at: 25:00}":     "invalid remind_at, want a time such as",
		"{timezone: Mars}":       `unknown timezone "Mars"`,
		"{labels: {person: a}}":  "the label person is the one of ba-incident",
		"{remind: true}":         "unknown field",
		"{timezone: Asia/Tokyo}": "",
	} {
		if code, out := useIncident(t, database+"tasks: "+settings+"\n", "check"); (code == 0) != (want == "") || !strings.Contains(out, want) {
			t.Errorf("%s: code %d: %s", settings, code, out)
		}
	}
}

func TestIncidentTaskDays(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Fatal(err)
	}
	r := incident.Reminders{At: 9 * time.Hour, Location: paris}
	for _, test := range []struct{ now, today, last string }{
		{"2027-03-28T06:59:00Z", "2027-03-28", "2027-03-26"}, // Summer time starts: 08:59 in Paris.
		{"2027-03-28T07:00:00Z", "2027-03-28", "2027-03-27"},
		{"2026-12-31T22:59:00Z", "2026-12-31", "2026-12-30"},
		{"2026-12-31T23:30:00Z", "2027-01-01", "2026-12-30"},
		{"2027-01-01T08:00:00Z", "2027-01-01", "2026-12-31"},
	} {
		now, err := time.Parse(time.RFC3339, test.now)
		if err != nil {
			t.Fatal(err)
		}
		if today, last := r.Today(now), r.LastDay(now); today != test.today || last != test.last {
			t.Errorf("%s: %s, %s", test.now, today, last)
		}
	}
}

func TestIncidentTaskRoleReload(t *testing.T) {
	server := newFakeServer(t, "[]")
	config := `servers: [{name: a, url: "` + server.URL + `/prefix"}]
database: {path: "` + filepath.Join(t.TempDir(), "tasks.db") + `"}
`
	accounts := localAccounts(t)
	var id int64
	t.Run("role change", func(t *testing.T) {
		b := startProgram(t, incident.Run, config+accounts)
		b.user, b.passwd = "alice", "one"
		id = b.must("POST", "incidents", incident.Change{Title: "Storage"}).ID
		b.user, b.passwd = "", ""
		session := b.loginAt(incidentAPI, "alice", "one")
		path := fmt.Sprintf("%sincidents/%d/tasks", incidentAPI, id)
		const body = `{"title":"Check capacity","person":"sam","due":"2199-01-31"}`
		if response, text := b.logged(session, "POST", path, body); response.StatusCode != 200 {
			t.Fatalf("editor: status %d: %s", response.StatusCode, text)
		}

		// The same session can still read the task after the role change.
		b.configure(config + strings.Replace(accounts, "role: editor", "role: viewer", 1))
		b.reload()
		if response, text := b.logged(session, "GET", incidentAPI+"tasks", ""); response.StatusCode != 200 || !strings.Contains(text, "Check capacity") {
			t.Errorf("viewer: status %d: %s", response.StatusCode, text)
		}
		if status := b.status(session, "POST", path, body); status != 403 {
			t.Errorf("viewer adding a task: status %d", status)
		}
		b.configure(config + strings.Replace(accounts, "name: alice", "name: charlie", 1))
		b.reload()
		if status := b.status(session, "GET", incidentAPI+"tasks", ""); status != 401 {
			t.Errorf("removed user: status %d", status)
		}
	})
	if t.Failed() {
		return
	}
	// The task and its audit event survive together, exactly once.
	b := startProgram(t, incident.Run, config+accounts)
	b.user, b.passwd = "alice", "one"
	tasks := b.incident(id).Tasks
	if len(tasks) != 1 || tasks[0].CreatedBy != "alice" || tasks[0].Person != "sam" || tasks[0].Title != "Check capacity" {
		t.Fatalf("tasks after restart: %+v", tasks)
	}
	page := b.audited("ba-incident", "?action=task+added")
	checkTold(t, told(page, "person"), "task added [alice|] Check capacity; person=sam")
}
