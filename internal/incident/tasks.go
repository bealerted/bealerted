package incident

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/watch"
)

// The states of a task. Those that are not open are closed.
const (
	taskOpen    = "open"
	taskDone    = "done"
	taskDropped = "dropped"
)

var taskStates = []string{taskOpen, taskDone, taskDropped}

// The kinds of entries about the tasks. They are not in the timeline of a review, which they often follow.
const (
	taskKind         = "task-"
	taskAdded        = taskKind + "added"
	taskFinished     = taskKind + "done"
	taskGivenUp      = taskKind + "dropped"
	taskReopened     = taskKind + "reopened"
	lateAlert        = "BaIncidentTaskLate"
	defaultRemindAt  = "09:00"
	defaultTaskLevel = "low"
	noAlert          = "none"
	// maxOpenTasks limits the list of what is open, which has no pages, and maxLateAlerts the reminders.
	maxOpenTasks  = 1000
	maxLateAlerts = 100
	maxPeople     = 200
)

// Task is something to do after an incident.
type Task struct {
	ID       int64 `json:"id"`
	Incident int64 `json:"incident"`
	// IncidentTitle is only in the lists of the tasks of all the incidents.
	IncidentTitle string `json:"incidentTitle,omitempty"`
	// Version changes each time that someone changes the task.
	Version int64  `json:"version"`
	Title   string `json:"title"`
	Person  string `json:"person"`
	// Due is the last day to do it, such as 2027-01-31.
	Due string `json:"due"`
	// Late tells that this day has passed, and that the task is still open.
	Late  bool   `json:"late"`
	State string `json:"state"`

	CreatedAt time.Time `json:"createdAt"`
	CreatedBy string    `json:"createdBy"`
	UpdatedAt time.Time `json:"updatedAt"`
	UpdatedBy string    `json:"updatedBy"`
	// ClosedAt is zero while the task is open.
	ClosedAt time.Time `json:"closedAt,omitzero"`
}

// Tasks is the answer with those of all the incidents.
type Tasks struct {
	Tasks []Task `json:"tasks"`
	More  bool   `json:"more"`
	// People are those who have or had something to do.
	People []string `json:"people"`
	// Reminders are the servers that receive the alerts about the late ones. It is empty if there are none.
	Reminders []watch.Receiver `json:"reminders"`
}

// Reminders are the alerts about the tasks that are late.
type Reminders struct {
	// Level is empty without reminders.
	Level  string
	Labels map[string]string
	// At is the time of the day after the last one, when the alert starts.
	At       time.Duration
	Location *time.Location
}

// Today is the current day where the team is, and LastDay the last day whose tasks have a reminder.
func (r *Reminders) Today(now time.Time) string { return now.In(r.Location).Format(time.DateOnly) }

func (r *Reminders) LastDay(now time.Time) string {
	now = now.In(r.Location)
	clock := time.Duration(now.Hour())*time.Hour + time.Duration(now.Minute())*time.Minute
	days := -1
	if clock < r.At {
		days = -2
	}
	year, month, day := now.Date()
	return time.Date(year, month, day+days, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
}

func parseReminders(p *document.Parser, n *yaml.Node) Reminders {
	r := Reminders{Level: defaultTaskLevel, Location: time.Local}
	at, timezone := defaultRemindAt, ""
	var labels *yaml.Node
	var found map[string]*yaml.Node
	if !document.IsNull(document.Resolve(n)) {
		found = p.Fields(n, "tasks", map[string]any{"level": &r.Level, "labels": &labels, "remind_at": &at, "timezone": &timezone})
	}
	switch {
	case r.Level == noAlert:
		r.Level = ""
	case !slices.Contains(watch.Levels, r.Level):
		p.Errorf(found["level"], "invalid level, want %s or %s", strings.Join(watch.Levels, ", "), noAlert)
	}
	clock, err := time.Parse("15:04", at)
	if err != nil {
		p.Errorf(found["remind_at"], "invalid remind_at, want a time such as \"09:00\"")
	}
	r.At = time.Duration(clock.Hour())*time.Hour + time.Duration(clock.Minute())*time.Minute
	if timezone != "" {
		if r.Location, err = time.LoadLocation(timezone); err != nil {
			p.Errorf(found["timezone"], "unknown timezone %q, want a name such as Europe/Paris", timezone)
			r.Location = time.UTC
		}
	}
	r.Labels = p.Names(labels, "label", nil)
	for _, name := range []string{"alertname", "level", "task", "incident", "person"} {
		if _, exists := r.Labels[name]; exists {
			p.Errorf(labels, "the label %s is the one of ba-incident: choose another name", name)
		}
	}
	return r
}

const taskColumns = "t.id, t.incident_id, t.version, t.title, t.person, t.due_on, t.state, t.created_at, t.created_by, t.updated_at, t.updated_by, t.closed_at"

func (s *store) scanTask(scan func(...any) error, more ...any) (Task, error) {
	var t Task
	var createdAt, updatedAt, closedAt int64
	err := scan(append([]any{&t.ID, &t.Incident, &t.Version, &t.Title, &t.Person, &t.Due, &t.State, &createdAt, &t.CreatedBy, &updatedAt, &t.UpdatedBy, &closedAt}, more...)...)
	t.CreatedAt, t.UpdatedAt, t.ClosedAt = fromMillis(createdAt), fromMillis(updatedAt), fromMillis(closedAt)
	t.Late = t.State == taskOpen && t.Due < s.today()
	return t, err
}

// today is the current day for the tasks.
func (s *store) today() string { return s.reminders.Load().Today(time.Now()) }

// tasksOf returns the tasks of an incident: those that are open first, the most urgent at the top.
func (s *store) tasksOf(ctx context.Context, q querier, id int64) ([]Task, error) {
	list := []Task{}
	err := s.each(ctx, q, func(scan func(...any) error) error {
		t, err := s.scanTask(scan)
		list = append(list, t)
		return err
	}, "SELECT "+taskColumns+" FROM tasks t WHERE t.incident_id = ? ORDER BY CASE WHEN t.state = ? THEN 0 ELSE 1 END, t.due_on, t.id", id, taskOpen)
	return list, err
}

// tasks returns those of all the incidents that are open, the most urgent first, or a page of the others,
// the newest first.
func (s *store) tasks(ctx context.Context, isClosed bool, person string, before int64) (Tasks, error) {
	list := Tasks{Tasks: []Task{}, People: []string{}, Reminders: []watch.Receiver{}}
	where, order, args, limit := "t.state = ?", "t.due_on, t.id", []any{taskOpen}, maxOpenTasks
	if isClosed {
		where, order, limit = "t.state <> ?", "t.id DESC", pageSize
		if before > 0 {
			where, args = where+" AND t.id < ?", append(args, before)
		}
	}
	if person != "" {
		where, args = where+" AND t.person = ?", append(args, person)
	}
	err := s.each(ctx, s.db, func(scan func(...any) error) error {
		title := ""
		t, err := s.scanTask(scan, &title)
		t.IncidentTitle = title
		list.Tasks = append(list.Tasks, t)
		return err
	}, "SELECT "+taskColumns+", i.title FROM tasks t JOIN incidents i ON i.id = t.incident_id WHERE "+where+" ORDER BY "+order+" LIMIT "+strconv.Itoa(limit+1), args...)
	if err != nil {
		return list, err
	}
	if len(list.Tasks) > limit {
		list.Tasks, list.More = list.Tasks[:limit], true
	}
	err = s.each(ctx, s.db, func(scan func(...any) error) error {
		var name string
		err := scan(&name)
		list.People = append(list.People, name)
		return err
	}, "SELECT DISTINCT person FROM tasks ORDER BY person LIMIT "+strconv.Itoa(maxPeople))
	return list, err
}

// lateTasks returns the open tasks whose day is not after another one, the oldest first.
func (s *store) lateTasks(ctx context.Context, day string) ([]Task, error) {
	var list []Task
	err := s.each(ctx, s.db, func(scan func(...any) error) error {
		title := ""
		t, err := s.scanTask(scan, &title)
		t.IncidentTitle = title
		list = append(list, t)
		return err
	}, "SELECT "+taskColumns+", i.title FROM tasks t JOIN incidents i ON i.id = t.incident_id WHERE t.state = ? AND t.due_on <= ? ORDER BY t.due_on, t.id LIMIT "+strconv.Itoa(maxLateAlerts), taskOpen, day)
	return list, err
}

// countTasks counts those that are open, and those of them that are late.
func (s *store) countTasks(ctx context.Context) (open, late int, err error) {
	err = s.db.QueryRowContext(ctx, s.db.query("SELECT COUNT(*), COALESCE(SUM(CASE WHEN due_on < ? THEN 1 ELSE 0 END), 0) FROM tasks WHERE state = ?"), s.today(), taskOpen).Scan(&open, &late)
	return open, late, err
}

// checkTask checks what a person wants to do.
func (c *Change) checkTask() error {
	due, err := time.Parse(time.DateOnly, c.Due)
	switch {
	case c.Title == "":
		return invalid("write what to do")
	case c.Person == "":
		return invalid("a person is required")
	case err != nil || due.Year() < 2000 || due.Year() > 2200:
		return invalid("a date such as 2027-01-31 is required")
	case !slices.Contains(taskStates, c.State):
		return invalid("unknown state, want %s", strings.Join(taskStates, ", "))
	}
	return nil
}

func (t *Task) event(action string, i *Incident) audit.Event {
	return audit.Event{Action: action, Target: t.Title, TargetID: strconv.FormatInt(t.Incident, 10), Details: map[string]string{
		"incident": i.Title, "person": t.Person, "due": t.Due, "state": t.State,
	}}
}

func (t *Task) summary() string { return fmt.Sprintf("%s (%s, by %s)", t.Title, t.Person, t.Due) }

func (s *store) addTask(ctx context.Context, incident int64, c *Change) (t Task, err error) {
	c.State = cmp.Or(c.State, taskOpen)
	if err := c.checkTask(); err != nil {
		return t, err
	}
	err = s.change(ctx, incident, func(q querier, i Incident, now int64) error {
		closedAt := int64(0)
		if c.State != taskOpen {
			closedAt = now
		}
		id, err := s.db.insert(ctx, q, "INSERT INTO tasks (incident_id, version, title, person, due_on, state, created_at, created_by, updated_at, updated_by, closed_at) VALUES (?, 1, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			incident, c.Title, c.Person, c.Due, c.State, now, c.Author, now, c.Author, closedAt)
		if err != nil {
			return err
		}
		if t, err = s.task(ctx, q, id); err != nil {
			return err
		}
		if err := s.record(ctx, q, c, t.event("task added", &i)); err != nil {
			return err
		}
		return s.addEntry(ctx, q, incident, now, Entry{Author: c.Author, Kind: taskAdded, Text: t.summary()})
	})
	return t, err
}

func (s *store) task(ctx context.Context, q querier, id int64) (Task, error) {
	t, err := s.scanTask(q.QueryRowContext(ctx, s.db.query("SELECT "+taskColumns+" FROM tasks t WHERE t.id = ?"), id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return t, refusal{404, "this task does not exist"}
	}
	return t, err
}

// editTask replaces a task. The version is the one that the person saw.
func (s *store) editTask(ctx context.Context, id int64, c *Change) (t Task, err error) {
	if err := c.checkTask(); err != nil {
		return t, err
	}
	before, err := s.task(ctx, s.db, id)
	if err != nil {
		return t, err
	}
	err = s.change(ctx, before.Incident, func(q querier, i Incident, now int64) error {
		if before, err = s.task(ctx, q, id); err != nil {
			return err
		}
		if before.Version != c.Version {
			return refusal{409, before.UpdatedBy + " changed this task since you read it"}
		}
		closedAt := millis(before.ClosedAt)
		kind, action := "", "task changed"
		if c.State != before.State {
			closedAt = now
			switch c.State {
			case taskOpen:
				closedAt, kind, action = 0, taskReopened, "task reopened"
			case taskDone:
				kind, action = taskFinished, "task done"
			case taskDropped:
				kind, action = taskGivenUp, "task dropped"
			}
		}
		if _, err := q.ExecContext(ctx, s.db.query("UPDATE tasks SET version = version + 1, title = ?, person = ?, due_on = ?, state = ?, updated_at = ?, updated_by = ?, closed_at = ? WHERE id = ?"),
			c.Title, c.Person, c.Due, c.State, now, c.Author, closedAt, id); err != nil {
			return err
		}
		if t, err = s.task(ctx, q, id); err != nil {
			return err
		}
		if err := s.record(ctx, q, c, t.event(action, &i).ChangedFrom(before.event(action, &i))); err != nil {
			return err
		}
		if kind == "" { // The rest is only in the audit log.
			return nil
		}
		return s.addEntry(ctx, q, before.Incident, now, Entry{Author: c.Author, Kind: kind, Text: t.Title})
	})
	return t, err
}

func (s *service) readTasks(ctx context.Context, r *http.Request) (any, error) {
	query := r.URL.Query()
	state := cmp.Or(query.Get("state"), taskOpen)
	before, err := strconv.ParseInt(cmp.Or(query.Get("before"), "0"), 10, 64)
	if err != nil || state != taskOpen && state != "closed" {
		return nil, invalid("state must be open or closed, and before the number of a task")
	}
	list, err := s.store.tasks(ctx, state != taskOpen, cleanText(query.Get("person")), before)
	if s.store.reminders.Load().Level != "" {
		list.Reminders = s.reminder.Receivers()
	}
	return list, err
}

// writeTask answers with the task that is added or changed.
func (s *service) writeTask(do func(ctx context.Context, id int64, c *Change) (Task, error)) http.HandlerFunc {
	return s.change("task changed", func(ctx context.Context, r *http.Request, c *Change) (any, int64, error) {
		t, err := do(ctx, number(r, "id"), c)
		s.reminder.Wake()
		return t, t.ID, err
	})
}

// lateNotices are the alerts about the tasks that are late. During an outage of the database, they
// remain as they are.
func (s *service) lateNotices() map[string]watch.Finding {
	found := map[string]watch.Finding{}
	r := s.store.reminders.Load()
	var late []Task
	err := s.use(context.Background(), func(ctx context.Context) (err error) {
		late, err = s.store.lateTasks(ctx, r.LastDay(time.Now()))
		return err
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		for name := range s.late {
			found[name] = watch.Finding{}
		}
		return found
	}
	s.late = map[string]bool{}
	for _, t := range late {
		labels := map[string]string{"alertname": lateAlert, "level": r.Level, "task": strconv.FormatInt(t.ID, 10), "incident": strconv.FormatInt(t.Incident, 10), "person": t.Person}
		maps.Copy(labels, r.Labels)
		name := labels["task"]
		s.late[name] = true
		link := ""
		if u := s.config.ExternalURL; u != nil {
			link = strings.TrimSuffix(u.String(), "/") + Path + "#/incidents/" + labels["incident"]
		}
		found[name] = watch.Finding{Known: true, Notice: &watch.Notice{Labels: labels, Link: link, Annotations: map[string]string{
			"summary":     "Late: " + t.Title,
			"description": fmt.Sprintf("%s had to do it by %s, after the incident #%d: %s", t.Person, t.Due, t.Incident, t.IncidentTitle),
		}}}
	}
	return found
}

// remind sends the alerts of a configuration until the next one.
func (s *service) remind(ctx context.Context, c *Config) error {
	var sources []*watch.Source
	var servers []watch.Server
	if c.Reminders.Level != "" {
		servers = c.Servers
	}
	for _, server := range servers {
		source, err := watch.NewSource(server)
		if err != nil {
			return err
		}
		sources = append(sources, source)
	}
	if s.stopReminder != nil {
		s.stopReminder()
		s.reminding.Wait()
	}
	s.store.reminders.Store(&c.Reminders)
	s.reminder.Use(servers)
	ctx, s.stopReminder = context.WithCancel(ctx)
	if len(sources) > 0 {
		s.reminding.Go(func() { s.reminder.Run(ctx, sources) })
		s.reminder.Wake()
	}
	return nil
}

// checklist writes the tasks in the Markdown file of a review.
func checklist(tasks []Task) string {
	var b strings.Builder
	for _, t := range tasks {
		box, more := "[ ]", ""
		switch {
		case t.State == taskDone:
			box = "[x]"
		case t.State == taskDropped:
			box, more = "[x]", ", dropped"
		case t.Late:
			more = ", late"
		}
		fmt.Fprintf(&b, "- %s %s: %s, by %s%s\n", box, plain(t.Title), plain(t.Person), t.Due, more)
	}
	return b.String()
}
