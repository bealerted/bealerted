package incident

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/watch"
)

// The statuses of an incident, in their usual order.
const (
	investigating = "investigating"
	identified    = "identified"
	monitoring    = "monitoring"
	resolved      = "resolved"
)

var statuses = []string{investigating, identified, monitoring, resolved}

// The kinds of entries.
const (
	created      = "created"
	message      = "message"
	changed      = "changed"
	alertAdded   = "alert-added"
	alertRemoved = "alert-removed"
	// These have the title of an action of ba-action.
	actionApproved = "action-approved"
	actionRefused  = "action-refused"
	// actionUnknown tells that an answer was perhaps not received.
	actionUnknown = "action-unknown"
	// reviewed tells who wrote the review first.
	reviewed = "reviewed"
)

const (
	maxTitle  = 200
	maxText   = 20000
	maxAuthor = 100
	// maxAlerts is how many alerts one request can add.
	maxAlerts = 500
	pageSize  = 50
)

// Incident is a problem that a team solves. The lists have neither its alerts nor its entries.
type Incident struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	// PublicTitle is the one that the customers read. It is empty until it is needed.
	PublicTitle string `json:"publicTitle"`
	Level       string `json:"level"`
	Status      string `json:"status"`
	// ResolvedAt is zero until the incident is resolved.
	CreatedAt  time.Time `json:"createdAt"`
	CreatedBy  string    `json:"createdBy"`
	UpdatedAt  time.Time `json:"updatedAt"`
	ResolvedAt time.Time `json:"resolvedAt,omitzero"`
	// AlertCount and FiringCount count its alerts.
	AlertCount  int `json:"alertCount"`
	FiringCount int `json:"firingCount"`
	// Reviewed tells whether someone wrote its review.
	Reviewed bool `json:"reviewed"`
	// OpenTasks counts what is still to do.
	OpenTasks int `json:"openTasks"`
	// Tasks are what to do next, those that are open first.
	Tasks []Task `json:"tasks,omitempty"`
	// Issues are those created from it in the tools of the team, the oldest first.
	Issues []Issue `json:"issues,omitempty"`
	Alerts []Alert `json:"alerts,omitempty"`
	// Entries are its log, the oldest first.
	Entries []Entry `json:"entries,omitempty"`
}

// Alert is an alert of an incident, as it was when it was added.
type Alert struct {
	ID int64 `json:"id"`
	// Key is the identifier of the alert, the same each time that it fires.
	Key         string            `json:"key"`
	Name        string            `json:"name"`
	Level       string            `json:"level"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	Servers     []string          `json:"servers"`
	Link        string            `json:"link"`
	StartsAt    time.Time         `json:"startsAt"`
	// EndsAt is zero while the alert fires.
	EndsAt time.Time `json:"endsAt,omitzero"`
}

// Entry is a line of the log of an incident.
type Entry struct {
	ID     int64     `json:"id"`
	At     time.Time `json:"at"`
	Author string    `json:"author"`
	Kind   string    `json:"kind"`
	Text   string    `json:"text"`
	// Public tells that the message is also for the customers.
	Public bool `json:"public"`
	// Status is the new one, or empty if it did not change.
	Status   string    `json:"status"`
	EditedAt time.Time `json:"editedAt,omitzero"`
	// Sends tell where a public message was sent.
	Sends []Send `json:"sends,omitempty"`
}

// Change is what a person sends. Each request uses a part of it.
type Change struct {
	Title  string `json:"title"`
	Level  string `json:"level"`
	Status string `json:"status"`
	Text   string `json:"text"`
	Public bool   `json:"public"`
	// PublicTitle and Destinations are for a public message.
	PublicTitle  string   `json:"publicTitle"`
	Destinations []string `json:"destinations"`
	// Alerts are the keys of current alerts.
	Alerts []string `json:"alerts"`
	// The others are for a maintenance: which alerts it mutes, where and when.
	Matchers []watch.Matcher `json:"matchers"`
	Servers  []string        `json:"servers"`
	StartsAt time.Time       `json:"startsAt,omitzero"`
	EndsAt   time.Time       `json:"endsAt,omitzero"`
	// UpdatedAt is the one of the maintenance that the person changes: if someone else changed it since,
	// nothing is replaced. It may be zero.
	UpdatedAt time.Time `json:"updatedAt,omitzero"`
	// Previous is what the person read before they changed an incident or a message, in the same way. It may be nil.
	Previous *Previous `json:"previous,omitempty"`
	// PublicText is what the customers read about it, with PublicTitle.
	PublicText string `json:"publicText"`
	// The next ones are for a review. Version is the one that the person changes.
	Summary string `json:"summary"`
	Cause   string `json:"cause"`
	Next    string `json:"next"`
	Version int64  `json:"version"`
	// The next ones are for a task, with Title and Version.
	Person string `json:"person"`
	Due    string `json:"due"`
	State  string `json:"state"`
	// Tracker is for an issue, with Title and Text.
	Tracker string `json:"tracker"`
	// Author is ignored if the person is logged in.
	Author string `json:"author"`
	// OnBehalfOf is the person, when another program sends the change with its own account.
	OnBehalfOf string `json:"onBehalfOf"`
	// user and person are for the audit log: the account, and the name that nobody checked.
	user, person string
}

// Previous has the title and the level of an incident, or the text of a message.
type Previous struct {
	Title string `json:"title"`
	Level string `json:"level"`
	Text  string `json:"text"`
}

// refusal is an error that the person can understand.
type refusal struct {
	status int
	text   string
}

func (r refusal) Error() string { return r.text }

func invalid(format string, args ...any) error { return refusal{400, fmt.Sprintf(format, args...)} }

var errNotFound = refusal{404, "this incident does not exist"}

// clean checks the texts, and removes what a database or a page could not show.
func (c *Change) clean() error {
	c.Title = strings.TrimSpace(watch.OneLine(strings.ToValidUTF8(c.Title, "")))
	c.PublicTitle = strings.TrimSpace(watch.OneLine(strings.ToValidUTF8(c.PublicTitle, "")))
	c.Person = strings.TrimSpace(watch.OneLine(strings.ToValidUTF8(c.Person, "")))
	c.Author = strings.TrimSpace(watch.OneLine(strings.ToValidUTF8(c.Author, "")))
	c.OnBehalfOf = strings.TrimSpace(watch.OneLine(strings.ToValidUTF8(c.OnBehalfOf, "")))
	for _, text := range []*string{&c.Text, &c.PublicText, &c.Summary, &c.Cause, &c.Next} {
		*text = cleanText(*text)
	}
	for _, one := range []struct {
		name, text string
		most       int
	}{{"title", c.Title, maxTitle}, {"public title", c.PublicTitle, maxTitle}, {"message", c.Text, maxText}, {"public text", c.PublicText, maxText}, {"summary", c.Summary, maxText}, {"cause", c.Cause, maxText}, {"next steps", c.Next, maxText}, {"person", c.Person, maxAuthor}, {"author", c.Author, maxAuthor}, {"onBehalfOf", c.OnBehalfOf, maxAuthor}} {
		if utf8.RuneCountInString(one.text) > one.most {
			return invalid("the %s must have %d characters at most", one.name, one.most)
		}
	}
	switch {
	case c.Author == "":
		return invalid("an author is required")
	case c.Level != "" && !slices.Contains(watch.Levels, c.Level):
		return invalid("unknown level, want %s", strings.Join(watch.Levels, ", "))
	case c.Status != "" && !slices.Contains(statuses, c.Status):
		return invalid("unknown status, want %s", strings.Join(statuses, ", "))
	case len(c.Alerts) > maxAlerts:
		return invalid("%d alerts at most", maxAlerts)
	}
	return nil
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// store reads and changes the incidents.
type store struct {
	db *database
	// writing makes the changes follow each other: an alert must not enter two incidents at the
	// same time.
	writing sync.Mutex
	// outcomes has the true state of the jobs that are in progress in the database, and not here: their result
	// could not be saved, or they did not start. The keys are jobKey, the values outcome.
	outcomes sync.Map
	// starting are the jobs of the current change. Only write and what it calls use them.
	starting []starting
	// retention is how long the audit log is kept, a time.Duration.
	retention atomic.Int64
	// reminders tells which day it is, and which tasks are late.
	reminders atomic.Pointer[Reminders]
}

func (s *store) write(ctx context.Context, do func(q querier) error) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	s.starting = nil
	err := s.db.transaction(ctx, do)
	if err != nil {
		lost := errors.As(err, new(commitError))
		for _, one := range s.starting {
			if one.known {
				s.outcomes.Store(one.key, one.before)
			} else if lost {
				s.outcomes.Store(one.key, one.otherwise)
			}
		}
	}
	return err
}

// jobKey is a send or an issue.
type jobKey struct {
	issue bool
	id    int64
}

type outcome struct{ state, problem string }

type starting struct {
	key jobKey
	// before is the outcome that it had, if it is known.
	before outcome
	known  bool
	// otherwise is the one if nobody knows whether the database has the change: the job does not start.
	otherwise outcome
}

// begins tells that a job starts once the change is done. Last is its previous outcome, or is empty.
func (s *store) begins(key jobKey, last outcome) {
	one := starting{key: key, otherwise: outcome{failed, "nothing was sent: the connection to the database was lost"}}
	if last.state == unknown {
		one.otherwise = last // The one before may have arrived.
	}
	if before, known := s.outcomes.LoadAndDelete(key); known {
		one.before, one.known = before.(outcome), true
	}
	s.starting = append(s.starting, one)
}

// outcome replaces the state and the problem of a job in progress, if it is not.
func (s *store) outcome(key jobKey, state, problem *string) {
	if one, known := s.outcomes.Load(key); known {
		*state, *problem = one.(outcome).state, one.(outcome).problem
	}
}

// unsaved is for a job whose result cannot be saved.
func (s *store) unsaved(key jobKey) {
	s.outcomes.Store(key, outcome{unknown, "the database did not save the result"})
}

func (s *store) countOutcomes() (n int) {
	s.outcomes.Range(func(any, any) bool { n++; return true })
	return n
}

const columns = `i.id, i.title, i.public_title, i.level, i.status, i.created_at, i.created_by, i.updated_at, i.resolved_at,
	(SELECT COUNT(*) FROM alerts a WHERE a.incident_id = i.id), (SELECT COUNT(*) FROM alerts a WHERE a.incident_id = i.id AND a.ends_at = 0),
	(SELECT COUNT(*) FROM reviews r WHERE r.incident_id = i.id), (SELECT COUNT(*) FROM tasks t WHERE t.incident_id = i.id AND t.state = 'open')`

func scanIncident(scan func(...any) error) (Incident, error) {
	var i Incident
	var createdAt, updatedAt, resolvedAt, reviews int64
	err := scan(&i.ID, &i.Title, &i.PublicTitle, &i.Level, &i.Status, &createdAt, &i.CreatedBy, &updatedAt, &resolvedAt, &i.AlertCount, &i.FiringCount, &reviews, &i.OpenTasks)
	i.Reviewed = reviews > 0
	i.CreatedAt, i.UpdatedAt, i.ResolvedAt = fromMillis(createdAt), fromMillis(updatedAt), fromMillis(resolvedAt)
	return i, err
}

// each calls a function for each line of a query, with what reads it.
func (s *store) each(ctx context.Context, q querier, line func(scan func(...any) error) error, text string, args ...any) error {
	rows, err := q.QueryContext(ctx, s.db.query(text), args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		if err := line(rows.Scan); err != nil {
			return err
		}
	}
	return rows.Err()
}

// escape makes a text match itself with LIKE.
var escape = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// list returns a page of incidents, the newest first: those that are resolved or not, whose title
// has all the words, before another one. More tells that there are others.
func (s *store) list(ctx context.Context, isResolved bool, search string, before int64) (list []Incident, more bool, err error) {
	where, args := "i.status <> ?", []any{resolved}
	if isResolved {
		where = "i.status = ?"
	}
	if before > 0 {
		where, args = where+" AND i.id < ?", append(args, before)
	}
	for _, word := range strings.Fields(strings.ToLower(search)) {
		if id, err := strconv.ParseInt(strings.TrimPrefix(word, "#"), 10, 64); err == nil && strings.HasPrefix(word, "#") {
			where, args = where+" AND i.id = ?", append(args, id)
			continue
		}
		where, args = where+" AND i.search_text LIKE ? ESCAPE '!'", append(args, "%"+escape.Replace(word)+"%")
	}
	list = []Incident{}
	err = s.each(ctx, s.db, func(scan func(...any) error) error {
		i, err := scanIncident(scan)
		list = append(list, i)
		return err
	}, "SELECT "+columns+" FROM incidents i WHERE "+where+" ORDER BY i.id DESC LIMIT "+strconv.Itoa(pageSize+1), args...)
	if len(list) > pageSize {
		list, more = list[:pageSize], true
	}
	return list, more, err
}

// get returns an incident with its alerts and its log.
func (s *store) get(ctx context.Context, id int64) (i Incident, err error) {
	err = s.db.transaction(ctx, func(q querier) (err error) {
		i, err = s.read(ctx, q, id)
		return err
	})
	return i, err
}

func (s *store) read(ctx context.Context, q querier, id int64) (Incident, error) {
	i, err := s.head(ctx, q, id)
	if err != nil {
		return i, err
	}
	err = s.each(ctx, q, func(scan func(...any) error) error {
		var a Alert
		var labels, annotations, servers string
		var startsAt, endsAt int64
		if err := scan(&a.ID, &a.Key, &a.Name, &a.Level, &labels, &annotations, &servers, &a.Link, &startsAt, &endsAt); err != nil {
			return err
		}
		a.StartsAt, a.EndsAt = fromMillis(startsAt), fromMillis(endsAt)
		i.Alerts = append(i.Alerts, a)
		last := &i.Alerts[len(i.Alerts)-1]
		return errors.Join(json.Unmarshal([]byte(labels), &last.Labels), json.Unmarshal([]byte(annotations), &last.Annotations), json.Unmarshal([]byte(servers), &last.Servers))
	}, "SELECT id, alert_key, name, level, labels, annotations, servers, link, starts_at, ends_at FROM alerts WHERE incident_id = ? ORDER BY id", id)
	if err != nil {
		return i, err
	}
	if i.Tasks, err = s.tasksOf(ctx, q, id); err != nil {
		return i, err
	}
	if i.Issues, err = s.issuesOf(ctx, q, id); err != nil {
		return i, err
	}
	places := map[int64]int{}
	err = s.each(ctx, q, func(scan func(...any) error) error {
		var e Entry
		var at, editedAt int64
		var public int
		err := scan(&e.ID, &at, &e.Author, &e.Kind, &e.Text, &public, &e.Status, &editedAt)
		e.At, e.EditedAt, e.Public = fromMillis(at), fromMillis(editedAt), public != 0
		places[e.ID] = len(i.Entries)
		i.Entries = append(i.Entries, e)
		return err
	}, "SELECT id, at, author, kind, content, public, status, edited_at FROM entries WHERE incident_id = ? ORDER BY id", id)
	if err != nil {
		return i, err
	}
	err = s.sends(ctx, q, func(entry int64, one Send) {
		if place, exists := places[entry]; exists { // Not one that was added since.
			i.Entries[place].Sends = append(i.Entries[place].Sends, one)
		}
	}, "e.incident_id = ?", id)
	return i, err
}

func (s *store) head(ctx context.Context, q querier, id int64) (Incident, error) {
	i, err := scanIncident(q.QueryRowContext(ctx, s.db.query("SELECT "+columns+" FROM incidents i WHERE i.id = ?"), id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return i, errNotFound
	}
	return i, err
}

// create returns the identifier of a new incident.
func (s *store) create(ctx context.Context, c *Change, alerts []*watch.Alert) (id int64, jobs []job, err error) {
	if c.Title == "" {
		return 0, nil, invalid("a title is required")
	}
	if c.Status == "" {
		c.Status = investigating
	}
	now := millis(time.Now())
	err = s.write(ctx, func(q querier) error {
		resolvedAt := int64(0)
		if c.Status == resolved {
			resolvedAt = now
		}
		id, err = s.db.insert(ctx, q, "INSERT INTO incidents (title, search_text, level, status, created_at, created_by, updated_at, resolved_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
			c.Title, strings.ToLower(c.Title), c.Level, c.Status, now, c.Author, now, resolvedAt)
		if err != nil {
			return err
		}
		if err := s.addEntry(ctx, q, id, now, Entry{Author: c.Author, Kind: created, Status: c.Status}); err != nil {
			return err
		}
		if err := s.insertAlerts(ctx, q, id, alerts); err != nil {
			return err
		}
		if err := s.record(ctx, q, c, audit.Event{Action: "incident created", Target: c.Title, TargetID: strconv.FormatInt(id, 10), Details: map[string]string{
			"level": c.Level, "status": c.Status, "alerts": alertNames(alerts), "sent to": strings.Join(c.Destinations, ", "),
		}}); err != nil {
			return err
		}
		if c.Text == "" {
			return c.checkPublic()
		}
		jobs, err = s.message(ctx, q, id, now, c, c.Status, "")
		return err
	})
	return id, jobs, err
}

func (s *store) addEntry(ctx context.Context, q querier, id, now int64, e Entry) error {
	_, err := s.insertEntry(ctx, q, id, now, e)
	return err
}

func (s *store) insertEntry(ctx context.Context, q querier, id, now int64, e Entry) (int64, error) {
	public := 0
	if e.Public {
		public = 1
	}
	return s.db.insert(ctx, q, "INSERT INTO entries (incident_id, at, author, kind, content, public, status, edited_at) VALUES (?, ?, ?, ?, ?, ?, ?, 0)",
		id, now, e.Author, e.Kind, e.Text, public, e.Status)
}

// insertAlerts refuses an alert that another open incident has: two teams would solve it.
func (s *store) insertAlerts(ctx context.Context, q querier, id int64, alerts []*watch.Alert) error {
	for _, a := range alerts {
		name := alertName(a.Labels)
		var other int64
		err := q.QueryRowContext(ctx, s.db.query("SELECT MAX(i.id) FROM alerts a JOIN incidents i ON i.id = a.incident_id WHERE a.alert_key = ? AND (i.status <> ? OR i.id = ?) HAVING MAX(i.id) IS NOT NULL"), a.ID, resolved, id).Scan(&other)
		switch {
		case err == nil:
			return refusal{409, fmt.Sprintf("the alert %s is already in the incident #%d", name, other)}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		servers := []string{}
		for _, one := range a.Servers {
			servers = append(servers, one.Name)
		}
		var texts [3]string
		for i, value := range []any{a.Labels, a.Annotations, servers} {
			data, err := json.Marshal(value)
			if err != nil {
				return err
			}
			texts[i] = string(data)
		}
		_, err = s.db.insert(ctx, q, "INSERT INTO alerts (incident_id, alert_key, name, level, labels, annotations, servers, link, starts_at, ends_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)",
			id, a.ID, name, a.Level, texts[0], texts[1], texts[2], watch.OneLine(a.Link), millis(a.StartsAt))
		if err != nil {
			return err
		}
	}
	return nil
}

func alertName(labels map[string]string) string {
	if name := watch.OneLine(labels["alertname"]); name != "" {
		return name
	}
	return "(no name)"
}

// change does something on an incident that exists, and tells that it changed.
func (s *store) change(ctx context.Context, id int64, do func(q querier, i Incident, now int64) error) error {
	return s.write(ctx, func(q querier) error {
		now := millis(time.Now())
		if _, err := q.ExecContext(ctx, s.db.query("UPDATE incidents SET updated_at = ? WHERE id = ?"), now, id); err != nil {
			return err
		}
		i, err := s.head(ctx, q, id)
		if err != nil {
			return err
		}
		return do(q, i, now)
	})
}

// addMessage adds a message, a new status, or both.
func (s *store) addMessage(ctx context.Context, id int64, c *Change) (jobs []job, err error) {
	err = s.change(ctx, id, func(q querier, i Incident, now int64) error {
		if c.Status == i.Status {
			c.Status = ""
		}
		if c.Text == "" && c.Status == "" {
			return invalid("write a message, or choose another status")
		}
		if c.Status != "" && i.Status == resolved {
			if err := s.checkReopen(ctx, q, id); err != nil {
				return err
			}
		}
		if c.Status != "" {
			resolvedAt := int64(0)
			if c.Status == resolved {
				resolvedAt = now
			}
			if _, err := q.ExecContext(ctx, s.db.query("UPDATE incidents SET status = ?, resolved_at = ? WHERE id = ?"), c.Status, resolvedAt, id); err != nil {
				return err
			}
		}
		if jobs, err = s.message(ctx, q, id, now, c, cmp.Or(c.Status, i.Status), c.Status); err != nil {
			return err
		}
		e := i.event("message written")
		if c.Text == "" {
			e.Action = "status changed"
		}
		if c.Status != "" {
			e.Details["status"], e.Details["previous status"] = c.Status, i.Status
		}
		if c.Public {
			e.Details["public"] = "yes"
		}
		e.Details["sent to"] = strings.Join(c.Destinations, ", ")
		return s.record(ctx, q, c, e)
	})
	return jobs, err
}

// checkReopen refuses to open an incident again if another open one has one of its alerts.
func (s *store) checkReopen(ctx context.Context, q querier, id int64) error {
	var name string
	var other int64
	err := q.QueryRowContext(ctx, s.db.query("SELECT a.name, o.incident_id FROM alerts a JOIN alerts o ON o.alert_key = a.alert_key AND o.incident_id <> a.incident_id JOIN incidents i ON i.id = o.incident_id WHERE a.incident_id = ? AND i.status <> ? ORDER BY o.incident_id DESC, a.id LIMIT 1"), id, resolved).Scan(&name, &other)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return refusal{409, fmt.Sprintf("the alert %s is now in the open incident #%d: remove it from one of the two first", name, other)}
}

// editMessage corrects the text of a message. Its date does not change.
func (s *store) editMessage(ctx context.Context, id, entry int64, c *Change) error {
	if c.Text == "" {
		return invalid("the message must not be empty")
	}
	const missing = "this message does not exist"
	return s.change(ctx, id, func(q querier, i Incident, now int64) error {
		e := i.event("message changed")
		var before string
		err := q.QueryRowContext(ctx, s.db.query("SELECT content FROM entries WHERE id = ? AND incident_id = ? AND kind = ?"), entry, id, message).Scan(&before)
		if errors.Is(err, sql.ErrNoRows) {
			return refusal{404, missing}
		} else if err != nil {
			return err
		}
		if c.Previous != nil && c.Previous.Text != before {
			return refusal{http.StatusConflict, "someone changed this message since you read it: open it again"}
		}
		result, err := q.ExecContext(ctx, s.db.query("UPDATE entries SET content = ?, edited_at = ? WHERE id = ? AND incident_id = ? AND kind = ? AND content <> ''"), c.Text, now, entry, id, message)
		if err := one(result, err, missing); err != nil || before == c.Text {
			return err
		}
		// The incident only has the new text.
		e.Details["message"], e.Details["previous message"] = c.Text, before
		return s.record(ctx, q, c, e)
	})
}

func one(result sql.Result, err error, missing string) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, refusal{404, missing})
	}
	return nil
}

// edit changes the title and the level.
func (s *store) edit(ctx context.Context, id int64, c *Change) error {
	if c.Title == "" {
		return invalid("a title is required")
	}
	return s.change(ctx, id, func(q querier, i Incident, now int64) error {
		if p := c.Previous; p != nil && (p.Title != i.Title || p.Level != i.Level) {
			return refusal{http.StatusConflict, "someone changed this incident since you read it: open it again"}
		}
		var changes []string
		if c.Title != i.Title {
			changes = append(changes, fmt.Sprintf("Title: %s → %s", i.Title, c.Title))
		}
		if c.Level != i.Level {
			name := func(level string) string {
				if level == "" {
					return "none"
				}
				return level
			}
			changes = append(changes, fmt.Sprintf("Level: %s → %s", name(i.Level), name(c.Level)))
		}
		if len(changes) == 0 {
			return nil
		}
		if _, err := q.ExecContext(ctx, s.db.query("UPDATE incidents SET title = ?, search_text = ?, level = ? WHERE id = ?"), c.Title, strings.ToLower(c.Title), c.Level, id); err != nil {
			return err
		}
		e := i.event("incident changed")
		e.Target, e.Details["level"] = c.Title, c.Level
		if err := s.record(ctx, q, c, e.ChangedFrom(audit.Event{Target: i.Title, TargetID: e.TargetID, Details: map[string]string{"level": i.Level}})); err != nil {
			return err
		}
		return s.addEntry(ctx, q, id, now, Entry{Author: c.Author, Kind: changed, Text: strings.Join(changes, "\n")})
	})
}

func (s *store) addAlerts(ctx context.Context, id int64, c *Change, alerts []*watch.Alert) error {
	if len(alerts) == 0 {
		return invalid("choose at least one alert")
	}
	return s.change(ctx, id, func(q querier, i Incident, now int64) error {
		if i.Status == resolved {
			return refusal{409, "this incident is resolved: change its status first"}
		}
		if err := s.insertAlerts(ctx, q, id, alerts); err != nil {
			return err
		}
		names := alertNames(alerts)
		e := i.event("alerts added")
		e.Details["alerts"] = names
		if err := s.record(ctx, q, c, e); err != nil {
			return err
		}
		return s.addEntry(ctx, q, id, now, Entry{Author: c.Author, Kind: alertAdded, Text: names})
	})
}

func alertNames(alerts []*watch.Alert) string {
	names := make([]string, len(alerts))
	for n, a := range alerts {
		names[n] = alertName(a.Labels)
	}
	return summary(names)
}

// summary writes names on a line, such as "A (3), B".
func summary(names []string) string {
	counts := map[string]int{}
	var order []string
	for _, name := range names {
		if counts[name]++; counts[name] == 1 {
			order = append(order, name)
		}
	}
	for i, name := range order {
		if counts[name] > 1 {
			order[i] = fmt.Sprintf("%s (%d)", name, counts[name])
		}
	}
	return strings.Join(order, ", ")
}

func (s *store) removeAlert(ctx context.Context, id, alert int64, c *Change) error {
	return s.change(ctx, id, func(q querier, i Incident, now int64) error {
		missing := "this alert is not in the incident"
		var name, labels string
		err := q.QueryRowContext(ctx, s.db.query("SELECT name, labels FROM alerts WHERE id = ? AND incident_id = ?"), alert, id).Scan(&name, &labels)
		if errors.Is(err, sql.ErrNoRows) {
			return refusal{404, missing}
		} else if err != nil {
			return err
		}
		result, err := q.ExecContext(ctx, s.db.query("DELETE FROM alerts WHERE id = ? AND incident_id = ?"), alert, id)
		if err := one(result, err, missing); err != nil {
			return err
		}
		e := i.event("alert removed")
		e.Details["alert"], e.Details["labels"] = name, labels // The incident no longer has them.
		if err := s.record(ctx, q, c, e); err != nil {
			return err
		}
		return s.addEntry(ctx, q, id, now, Entry{Author: c.Author, Kind: alertRemoved, Text: name})
	})
}

// opened returns the open incident of each alert that has one, by the key of the alert.
func (s *store) opened(ctx context.Context) (map[string]int64, error) {
	found := map[string]int64{}
	return found, s.each(ctx, s.db, func(scan func(...any) error) error {
		var key string
		var id int64
		err := scan(&key, &id)
		found[key] = id
		return err
	}, "SELECT a.alert_key, a.incident_id FROM alerts a JOIN incidents i ON i.id = a.incident_id WHERE i.status <> ?", resolved)
}

// OpenIncident is an incident that is not resolved, for the other programs.
type OpenIncident struct {
	ID     int64  `json:"id"`
	Title  string `json:"title"`
	Level  string `json:"level"`
	Status string `json:"status"`
	// CreatedAt is there from version 0.17.0.
	CreatedAt time.Time `json:"createdAt"`
	// Alerts are the keys of its alerts, even those that are over.
	Alerts []string `json:"alerts"`
}

// openIncidents returns all the incidents that are not resolved, the newest first.
func (s *store) openIncidents(ctx context.Context) ([]OpenIncident, error) {
	list := []OpenIncident{}
	return list, s.each(ctx, s.db, func(scan func(...any) error) error {
		one := OpenIncident{Alerts: []string{}}
		var key sql.NullString
		var createdAt int64
		if err := scan(&one.ID, &one.Title, &one.Level, &one.Status, &createdAt, &key); err != nil {
			return err
		}
		one.CreatedAt = fromMillis(createdAt)
		if len(list) == 0 || list[len(list)-1].ID != one.ID {
			list = append(list, one)
		}
		if last := &list[len(list)-1]; key.Valid {
			last.Alerts = append(last.Alerts, key.String)
		}
		return nil
	}, "SELECT i.id, i.title, i.level, i.status, i.created_at, a.alert_key FROM incidents i LEFT JOIN alerts a ON a.incident_id = i.id WHERE i.status <> ? ORDER BY i.id DESC, a.id", resolved)
}

func (s *store) countOpen(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, s.db.query("SELECT COUNT(*) FROM incidents WHERE status <> ?"), resolved).Scan(&n)
	return n, err
}

// follow notes which alerts of the incidents are over, or fire again. An alert is only over if
// all its servers answer and none has it: an outage tells nothing.
func (s *store) follow(ctx context.Context, read func() watch.State) error {
	return s.write(ctx, func(q querier) error {
		state := read() // Now: an alert may have been added during the wait.
		up := map[string]bool{}
		all := true
		for _, one := range state.Servers {
			up[one.Name] = one.State == "up"
			all = all && up[one.Name]
		}
		current := map[string]bool{} // Whether the alert fires, and not only did before an outage.
		for _, a := range state.Alerts {
			current[a.ID] = !a.Outdated
		}
		over := func(servers []string) bool {
			known := false
			for _, name := range servers {
				answers, exists := up[name]
				if exists && !answers {
					return false
				}
				known = known || exists
			}
			return known || all // Its servers may have another name since a reload.
		}
		ends := map[int64]int64{}
		now := millis(time.Now())
		err := s.each(ctx, q, func(scan func(...any) error) error {
			var id, endsAt int64
			var key, servers, status string
			if err := scan(&id, &key, &servers, &endsAt, &status); err != nil {
				return err
			}
			fires, exists := current[key]
			switch {
			case endsAt == 0 && !exists:
				var names []string
				if err := json.Unmarshal([]byte(servers), &names); err != nil {
					return err
				}
				if over(names) {
					ends[id] = now
				}
			case endsAt != 0 && fires && status != resolved:
				ends[id] = 0
			}
			return nil
		}, "SELECT a.id, a.alert_key, a.servers, a.ends_at, i.status FROM alerts a JOIN incidents i ON i.id = a.incident_id WHERE a.ends_at = 0 OR i.status <> ?", resolved)
		if err != nil {
			return err
		}
		for id, at := range ends {
			if _, err := q.ExecContext(ctx, s.db.query("UPDATE alerts SET ends_at = ? WHERE id = ?"), at, id); err != nil {
				return err
			}
		}
		return nil
	})
}
