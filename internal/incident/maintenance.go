package incident

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/pattern"
	"github.com/bealerted/bealerted/internal/watch"
)

// The states of a maintenance.
const (
	planned  = "planned"
	active   = "active"
	over     = "over"
	canceled = "canceled"
)

// The states of the silence of a maintenance on a server.
const (
	setting = "setting"
	set     = "set"
	// ended is when someone ended it on the server: it is not created again without a person.
	ended    = "ended"
	removing = "removing"
	removed  = "removed"
	// missed is when it could not be created before the end of the maintenance.
	missed = "missed"
)

const (
	// silenceInterval is how often the silences are checked, and tried again.
	silenceInterval = 10 * time.Second
	maxMatchers     = 50
)

// Maintenance is a planned work, whose alerts are muted.
type Maintenance struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
	// PublicTitle and PublicText are for the customers. Without a title, they do not see it.
	PublicTitle string          `json:"publicTitle"`
	PublicText  string          `json:"publicText"`
	Matchers    []watch.Matcher `json:"matchers"`
	StartsAt    time.Time       `json:"startsAt"`
	EndsAt      time.Time       `json:"endsAt"`
	State       string          `json:"state"`
	// UpdatedBy is who made the last change.
	CreatedAt time.Time            `json:"createdAt"`
	CreatedBy string               `json:"createdBy"`
	UpdatedAt time.Time            `json:"updatedAt"`
	UpdatedBy string               `json:"updatedBy"`
	Silences  []MaintenanceSilence `json:"silences"`

	// token makes its silences different from those of another ba-incident.
	token string
}

// MaintenanceSilence is the silence of a maintenance on a server.
type MaintenanceSilence struct {
	Server string `json:"server"`
	State  string `json:"state"`
	// Error is why the last attempt failed, or empty.
	Error string `json:"error"`
}

// mark is in the comment of the silences: it finds them again, even if the answer to their
// creation is lost, or if someone changes them on the server.
func (m *Maintenance) mark() string { return fmt.Sprintf("[maintenance #%d, %s]", m.ID, m.token) }

func (m *Maintenance) comment() string { return m.Title + " " + m.mark() }

// checkMaintenance refuses what a server would refuse, or what mutes everything.
func (c *Change) checkMaintenance(now time.Time) error {
	switch {
	case c.Title == "":
		return invalid("a title is required")
	case c.StartsAt.IsZero() || c.EndsAt.IsZero():
		return invalid("a start and an end are required")
	case !c.EndsAt.After(now):
		return invalid("the end must be in the future")
	case !c.EndsAt.After(c.StartsAt):
		return invalid("the end must be after the start")
	case c.EndsAt.UTC().Year() > 9999:
		return invalid("the end is too far")
	case len(c.Matchers) == 0 || len(c.Matchers) > maxMatchers:
		return invalid("want from 1 to %d labels", maxMatchers)
	case len(c.Servers) == 0:
		return invalid("choose at least one server")
	case c.PublicText != "" && c.PublicTitle == "":
		return invalid("a public title is required: without it, the customers do not see the text for them")
	}
	precise := false
	budget := pattern.Budget{Filters: true}
	for i := range c.Matchers {
		m := &c.Matchers[i]
		m.Name, m.Value = strings.ToValidUTF8(m.Name, ""), strings.ToValidUTF8(m.Value, "")
		if m.Name == "" {
			return invalid("the name of a label is required")
		}
		equal := m.IsEqual == nil || *m.IsEqual
		m.IsEqual = &equal
		matches := m.Value == ""
		if m.IsRegex {
			if err := budget.Add("^(?:" + m.Value + ")$"); err != nil {
				return invalid("the label %s: %s", watch.OneLine(m.Name), err)
			}
			if _, err := regexp.Compile(m.Value); err != nil {
				return invalid("the label %s has an invalid regular expression: %s", watch.OneLine(m.Name), watch.OneLine(err.Error()))
			}
			matches = regexp.MustCompile("^(?:" + m.Value + ")$").MatchString("")
		}
		precise = precise || matches != equal
	}
	if !precise {
		return invalid("at least one label must have a value: this would match all the alerts without these labels")
	}
	return nil
}

const maintenanceColumns = "id, token, title, content, matchers, starts_at, ends_at, canceled, created_at, created_by, updated_at, updated_by, public_title, public_text"

func scanMaintenance(scan func(...any) error, now time.Time) (*Maintenance, error) {
	m := &Maintenance{Silences: []MaintenanceSilence{}}
	var matchers string
	var startsAt, endsAt, createdAt, updatedAt int64
	var isCanceled int
	err := scan(&m.ID, &m.token, &m.Title, &m.Text, &matchers, &startsAt, &endsAt, &isCanceled, &createdAt, &m.CreatedBy, &updatedAt, &m.UpdatedBy, &m.PublicTitle, &m.PublicText)
	if err != nil {
		return nil, err
	}
	m.StartsAt, m.EndsAt, m.CreatedAt, m.UpdatedAt = fromMillis(startsAt), fromMillis(endsAt), fromMillis(createdAt), fromMillis(updatedAt)
	switch {
	case isCanceled != 0:
		m.State = canceled
	case !m.EndsAt.After(now):
		m.State = over
	case m.StartsAt.After(now):
		m.State = planned
	default:
		m.State = active
	}
	return m, json.Unmarshal([]byte(matchers), &m.Matchers)
}

// maintenances returns those that are not over, the first to start first, or a page of the others,
// the newest first.
func (s *store) maintenances(ctx context.Context, past bool, before int64) (list []*Maintenance, more bool, err error) {
	now := time.Now()
	where, args := "canceled = 0 AND ends_at > ? ORDER BY starts_at, id", []any{millis(now)}
	if past {
		where = "(canceled = 1 OR ends_at <= ?)"
		if before > 0 {
			where, args = where+" AND id < ?", append(args, before)
		}
		where += " ORDER BY id DESC LIMIT " + strconv.Itoa(pageSize+1)
	}
	list = []*Maintenance{}
	err = s.db.transaction(ctx, func(q querier) error {
		err := s.each(ctx, q, func(scan func(...any) error) error {
			m, err := scanMaintenance(scan, now)
			list = append(list, m)
			return err
		}, "SELECT "+maintenanceColumns+" FROM maintenances WHERE "+where, args...)
		if err != nil {
			return err
		}
		if past && len(list) > pageSize {
			list, more = list[:pageSize], true
		}
		for _, m := range list {
			if err := s.silencesOf(ctx, q, m); err != nil {
				return err
			}
		}
		return nil
	})
	return list, more, err
}

func (s *store) silencesOf(ctx context.Context, q querier, m *Maintenance) error {
	return s.each(ctx, q, func(scan func(...any) error) error {
		var one MaintenanceSilence
		err := scan(&one.Server, &one.State, &one.Error)
		m.Silences = append(m.Silences, one)
		return err
	}, "SELECT server, state, error FROM maintenance_silences WHERE maintenance_id = ? ORDER BY id", m.ID)
}

func (s *store) maintenance(ctx context.Context, q querier, id int64) (*Maintenance, error) {
	m, err := scanMaintenance(q.QueryRowContext(ctx, s.db.query("SELECT "+maintenanceColumns+" FROM maintenances WHERE id = ?"), id).Scan, time.Now())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, refusal{http.StatusNotFound, "this maintenance does not exist"}
	}
	if err != nil {
		return nil, err
	}
	return m, s.silencesOf(ctx, q, m)
}

// changeMaintenance does something on a maintenance that is not over, and returns the new one. The event
// is given the one before and the one after.
func (s *store) changeMaintenance(ctx context.Context, id int64, c *Change, event func(before, after *Maintenance) audit.Event, do func(q querier, m *Maintenance, now time.Time) error) (m *Maintenance, err error) {
	err = s.write(ctx, func(q querier) error {
		now := time.Now()
		if m, err = s.maintenance(ctx, q, id); err != nil {
			return err
		}
		if m.State == over || m.State == canceled {
			return refusal{http.StatusConflict, "this maintenance is " + m.State}
		}
		if err := do(q, m, now); err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, s.db.query("UPDATE maintenances SET updated_at = ?, updated_by = ? WHERE id = ?"), millis(now), c.Author, id); err != nil {
			return err
		}
		before := m
		if m, err = s.maintenance(ctx, q, id); err != nil {
			return err
		}
		return s.record(ctx, q, c, event(before, m))
	})
	return m, err
}

func (s *store) plan(ctx context.Context, c *Change) (m *Maintenance, err error) {
	now := time.Now()
	if err := c.checkMaintenance(now); err != nil {
		return nil, err
	}
	if c.StartsAt.Before(now) {
		c.StartsAt = now
	}
	matchers, err := json.Marshal(c.Matchers)
	if err != nil {
		return nil, err
	}
	token := make([]byte, 4)
	_, _ = rand.Read(token) // It never fails.
	err = s.write(ctx, func(q querier) error {
		id, err := s.db.insert(ctx, q, "INSERT INTO maintenances (token, title, content, matchers, starts_at, ends_at, canceled, created_at, created_by, updated_at, updated_by, public_title, public_text) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?)",
			hex.EncodeToString(token), c.Title, c.Text, string(matchers), millis(c.StartsAt), millis(c.EndsAt), millis(now), c.Author, millis(now), c.Author, c.PublicTitle, c.PublicText)
		if err != nil {
			return err
		}
		for _, server := range c.Servers {
			if err := s.addSilence(ctx, q, id, server, c.EndsAt); err != nil {
				return err
			}
		}
		if m, err = s.maintenance(ctx, q, id); err != nil {
			return err
		}
		return s.record(ctx, q, c, m.event("maintenance planned"))
	})
	return m, err
}

// event describes a maintenance for the audit log.
func (m *Maintenance) event(action string) audit.Event {
	var servers []string
	for _, one := range m.Silences {
		if one.State != removing && one.State != removed {
			servers = append(servers, one.Server)
		}
	}
	return audit.Event{Action: action, Target: m.Title, TargetID: strconv.FormatInt(m.ID, 10), Details: map[string]string{
		"start": m.StartsAt.Format(time.RFC3339), "end": m.EndsAt.Format(time.RFC3339), "labels": watch.MatchersText(m.Matchers), "servers": strings.Join(servers, ", "),
		"text": m.Text, "public title": m.PublicTitle, "public text": m.PublicText,
	}}
}

// short is for a change that is not in the maintenance itself.
func (m *Maintenance) short(action string) audit.Event {
	return audit.Event{Action: action, Target: m.Title, TargetID: strconv.FormatInt(m.ID, 10), Details: map[string]string{}}
}

func (s *store) addSilence(ctx context.Context, q querier, id int64, server string, end time.Time) error {
	_, err := s.db.insert(ctx, q, "INSERT INTO maintenance_silences (maintenance_id, server, state, error, silence_end, dropped, version) VALUES (?, ?, ?, '', ?, 0, 1)", id, server, setting, millis(end))
	return err
}

// ask notes what the silences must become. A version tells an attempt in progress that it is late.
func (s *store) ask(ctx context.Context, q querier, id int64, state string, dropped int, end time.Time, server string) error {
	where, args := "maintenance_id = ?", []any{state, dropped, millis(end), millis(end), id}
	if server != "" {
		where, args = where+" AND server = ?", append(args, server)
	}
	_, err := q.ExecContext(ctx, s.db.query("UPDATE maintenance_silences SET state = ?, error = '', dropped = ?, silence_end = CASE WHEN silence_end > ? THEN silence_end ELSE ? END, version = version + 1 WHERE "+where), args...)
	return err
}

func (s *store) editMaintenance(ctx context.Context, id int64, c *Change) (*Maintenance, error) {
	if err := c.checkMaintenance(time.Now()); err != nil {
		return nil, err
	}
	changes := func(before, after *Maintenance) audit.Event {
		return after.event("maintenance changed").ChangedFrom(before.event(""))
	}
	return s.changeMaintenance(ctx, id, c, changes, func(q querier, m *Maintenance, now time.Time) error {
		if !c.UpdatedAt.IsZero() && millis(c.UpdatedAt) != millis(m.UpdatedAt) {
			return refusal{http.StatusConflict, m.UpdatedBy + " changed this maintenance since you read it"}
		}
		if c.StartsAt.Before(now) && millis(c.StartsAt) != millis(m.StartsAt) {
			c.StartsAt = now
		}
		matchers, err := json.Marshal(c.Matchers)
		if err != nil {
			return err
		}
		if _, err := q.ExecContext(ctx, s.db.query("UPDATE maintenances SET title = ?, content = ?, matchers = ?, starts_at = ?, ends_at = ?, public_title = ?, public_text = ? WHERE id = ?"),
			c.Title, c.Text, string(matchers), millis(c.StartsAt), millis(c.EndsAt), c.PublicTitle, c.PublicText, id); err != nil {
			return err
		}
		same := millis(c.StartsAt) == millis(m.StartsAt) && millis(c.EndsAt) == millis(m.EndsAt) && reflect.DeepEqual(c.Matchers, m.Matchers)
		known := map[string]bool{}
		for _, one := range m.Silences {
			known[one.Server] = true
			switch wanted := slices.Contains(c.Servers, one.Server); {
			case !wanted:
				err = s.ask(ctx, q, id, removing, 1, c.EndsAt, one.Server)
			case one.State != ended || !same: // A new title does not mute what someone wants to hear.
				err = s.ask(ctx, q, id, setting, 0, c.EndsAt, one.Server)
			}
			if err != nil {
				return err
			}
		}
		for _, server := range c.Servers {
			if !known[server] {
				if err := s.addSilence(ctx, q, id, server, c.EndsAt); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// endMaintenance ends a maintenance now, or cancels it if it did not start.
func (s *store) endMaintenance(ctx context.Context, id int64, c *Change) (*Maintenance, error) {
	event := func(_, after *Maintenance) audit.Event {
		if after.State == canceled {
			return after.short("maintenance canceled")
		}
		return after.short("maintenance ended")
	}
	return s.changeMaintenance(ctx, id, c, event, func(q querier, m *Maintenance, now time.Time) error {
		var err error
		if m.State == planned {
			_, err = q.ExecContext(ctx, s.db.query("UPDATE maintenances SET canceled = 1 WHERE id = ?"), id)
		} else {
			_, err = q.ExecContext(ctx, s.db.query("UPDATE maintenances SET ends_at = ? WHERE id = ?"), millis(now), id)
		}
		if err != nil {
			return err
		}
		return s.ask(ctx, q, id, removing, 0, m.EndsAt, "")
	})
}

// muteAgain creates the silences that someone ended.
func (s *store) muteAgain(ctx context.Context, id int64, c *Change) (*Maintenance, error) {
	var servers []string
	event := func(_, after *Maintenance) audit.Event {
		e := after.short("maintenance muted again")
		e.Details["servers"] = strings.Join(servers, ", ")
		return e
	}
	return s.changeMaintenance(ctx, id, c, event, func(q querier, m *Maintenance, _ time.Time) error {
		for _, one := range m.Silences {
			if one.State == ended {
				servers = append(servers, one.Server)
				if err := s.ask(ctx, q, id, setting, 0, m.EndsAt, one.Server); err != nil {
					return err
				}
			}
		}
		if len(servers) == 0 {
			return refusal{http.StatusConflict, "no silence of this maintenance was ended on its server"}
		}
		return nil
	})
}

// silenceWork is a silence to create, to remove or to check.
type silenceWork struct {
	Maintenance
	silence     MaintenanceSilence
	id, version int64
	dropped     bool
	silenceEnd  time.Time
}

func (s *store) silenceWork(ctx context.Context, now time.Time) (list []*silenceWork, err error) {
	return list, s.each(ctx, s.db, func(scan func(...any) error) error {
		one := &silenceWork{}
		var end int64
		var dropped int
		m, err := scanMaintenance(func(values ...any) error {
			return scan(append([]any{&one.id, &one.version, &one.silence.Server, &one.silence.State, &one.silence.Error, &end, &dropped}, values...)...)
		}, now)
		if err != nil {
			return err
		}
		one.Maintenance, one.silenceEnd, one.dropped = *m, fromMillis(end), dropped != 0
		list = append(list, one)
		return nil
	}, "SELECT s.id, s.version, s.server, s.state, s.error, s.silence_end, s.dropped, m."+strings.ReplaceAll(maintenanceColumns, ", ", ", m.")+
		" FROM maintenance_silences s JOIN maintenances m ON m.id = s.maintenance_id WHERE s.state IN (?, ?) OR (s.state IN (?, ?) AND s.silence_end > ?) ORDER BY s.id", setting, removing, set, removed, millis(now))
}

// saveSilence notes the result of an attempt, except if a person changed the maintenance since.
func (s *store) saveSilence(ctx context.Context, w *silenceWork, state, problem string) error {
	return s.write(ctx, func(q querier) error {
		if state == removed && w.dropped {
			_, err := q.ExecContext(ctx, s.db.query("DELETE FROM maintenance_silences WHERE id = ? AND version = ?"), w.id, w.version)
			return err
		}
		_, err := q.ExecContext(ctx, s.db.query("UPDATE maintenance_silences SET state = ?, error = ? WHERE id = ? AND version = ?"), state, problem, w.id, w.version)
		return err
	})
}

// countFailing counts the silences whose last attempt failed.
func (s *store) countFailing(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, s.db.query("SELECT COUNT(*) FROM maintenance_silences WHERE state IN (?, ?) AND error <> ''"), setting, removing).Scan(&n)
	return n, err
}

// wakeSilences makes the loop look at the silences now.
func (s *service) wakeSilences() {
	select {
	case s.silences <- struct{}{}:
	default:
	}
}

// followSilences makes the silences of the servers those of the maintenances. A single loop does
// it, so that two attempts never create the same one.
func (s *service) followSilences(ctx context.Context) {
	now := time.Now()
	byServer := map[string][]*silenceWork{}
	err := s.use(ctx, func(ctx context.Context) error {
		list, err := s.store.silenceWork(ctx, now)
		for _, w := range list {
			byServer[w.silence.Server] = append(byServer[w.silence.Server], w)
		}
		return err
	})
	if err != nil {
		return // It is in the log.
	}
	state := s.current()
	var wg sync.WaitGroup
	for name, list := range byServer {
		wg.Go(func() {
			source, changed := s.watcher.Source(name), false
			for _, w := range list {
				next, err := s.follow(ctx, source, w, state, now)
				if ctx.Err() != nil {
					return
				}
				problem := ""
				if err != nil {
					problem = watch.OneLine(err.Error())
				}
				before := w.silence.State
				if next == before && problem == w.silence.Error {
					continue
				}
				changed = changed || next != before
				log := s.Log.With("maintenance", w.ID, "server", name)
				switch {
				case problem != "":
					log.Error("the silence of a maintenance is not changed: it is tried again until the end", "error", problem)
				case next == ended:
					log.Warn("someone ended the silence of a maintenance")
				case next == missed:
					log.Error("the silence of a maintenance was not created before its end")
				default:
					log.Info("silence of a maintenance", "state", next)
				}
				// If this fails, the silence is found again the next time.
				_ = s.use(ctx, func(ctx context.Context) error { return s.store.saveSilence(ctx, w, next, problem) })
			}
			if changed && source != nil {
				source.Refresh(ctx) // For the alerts that are muted, or not.
			}
		})
	}
	wg.Wait()
}

// follow does what is needed for a silence, and returns its new state.
func (s *service) follow(ctx context.Context, source *watch.Source, w *silenceWork, state watch.State, now time.Time) (string, error) {
	before := w.silence.State
	late := before == setting && !w.EndsAt.After(now)
	if late && w.silenceEnd.After(now) {
		before = removing // The server may have the silence of before a change, which ends later.
	}
	switch {
	case before == removed && !slices.ContainsFunc(marked(state, w), func(one *watch.MergedSilence) bool { return w.forgotten(one.StartsAt, one.EndsAt) }):
		return removed, nil
	case before == removed && source == nil:
		return removed, nil
	case before == removing && !w.silenceEnd.After(now):
		return removed, nil // It is over by itself.
	case late && before == setting:
		return missed, nil
	case source == nil && before == set:
		return before, nil
	case source == nil:
		return before, errors.New("this server is no longer in the configuration")
	case before == set && known(state, w):
		return before, nil
	}
	var all []watch.ServerSilence
	if err := source.Get(ctx, "/api/v2/silences", &all); err != nil {
		if before == set || before == removed {
			return before, nil // Nobody knows.
		}
		if errors.Is(err, watch.ErrNotFound) {
			return before, errors.New("this server has no silences: it only evaluates rules")
		}
		return before, err
	}
	own := slices.DeleteFunc(all, func(one watch.ServerSilence) bool { return !strings.Contains(one.Comment, w.mark()) })
	exists := len(own) > 0
	own = slices.DeleteFunc(own, func(one watch.ServerSilence) bool { return one.Status.State == "expired" })
	switch before {
	case removed:
		// An instance of a cluster did not know that it was over, and came back.
		own = slices.DeleteFunc(own, func(one watch.ServerSilence) bool { return !w.forgotten(one.StartsAt, one.EndsAt) })
		if len(own) > 0 {
			s.Log.Warn("a server still had the silence of a maintenance that is over: it is removed", "maintenance", w.ID, "server", w.silence.Server)
		}
		return removed, removeAll(ctx, source, own)
	case set:
		if i := slices.IndexFunc(own, func(one watch.ServerSilence) bool { return w.same(one, now) }); i >= 0 {
			return set, removeAll(ctx, source, slices.Delete(own, i, i+1)) // Those of before a change.
		}
		// The clock of the server may be a little ahead.
		if len(own) > 0 || !w.EndsAt.After(now.Add(time.Minute)) {
			return set, nil
		}
		if exists {
			return ended, nil
		}
		// A server keeps the silences that someone ended: this one lost its data.
		s.Log.Warn("a server has lost the silence of a maintenance: it is created again", "maintenance", w.ID, "server", w.silence.Server)
		before = setting
	case removing:
		if err := removeAll(ctx, source, own); err != nil {
			return before, err
		}
		if late && len(own) == 0 {
			return missed, nil
		}
		return removed, nil
	}
	i := slices.IndexFunc(own, func(one watch.ServerSilence) bool { return w.same(one, now) })
	if i < 0 {
		one := watch.ServerSilence{Matchers: w.Matchers, StartsAt: w.StartsAt, EndsAt: w.EndsAt, CreatedBy: w.UpdatedBy, Comment: w.comment()}
		if len(own) > 0 {
			one.ID = own[0].ID // The server replaces it.
			i = 0
		}
		body, err := json.Marshal(one)
		if err != nil {
			return before, err
		}
		err = source.Send(ctx, httpclient.Request{Method: http.MethodPost, Path: "/api/v2/silences", ContentType: "application/json", Body: body, Once: true}, nil)
		if errors.Is(err, watch.ErrNotFound) {
			err = errors.New("the silence to change has just ended")
		}
		if err != nil {
			return before, err
		}
	}
	if i >= 0 {
		own = slices.Delete(own, i, i+1)
	}
	if err := removeAll(ctx, source, own); err != nil {
		return before, err
	}
	return set, nil
}

// removeAll ends silences.
func removeAll(ctx context.Context, source *watch.Source, list []watch.ServerSilence) error {
	for _, one := range list {
		err := source.Send(ctx, httpclient.Request{Method: http.MethodDelete, Path: "/api/v2/silence/" + url.PathEscape(one.ID)}, nil)
		if err != nil && !errors.Is(err, watch.ErrNotFound) {
			return err
		}
	}
	return nil
}

// known tells whether the last read of a server has the silence, or if the server does not answer.
func known(state watch.State, w *silenceWork) bool {
	if !slices.ContainsFunc(state.Servers, func(one watch.ServerStatus) bool { return one.Name == w.silence.Server && one.State == "up" }) {
		return true
	}
	return len(marked(state, w)) == 1 // Another one would be there since before a change.
}

// marked returns the silences of a maintenance that the last read of a server has.
func marked(state watch.State, w *silenceWork) []*watch.MergedSilence {
	var list []*watch.MergedSilence
	for _, one := range state.Silences {
		if strings.Contains(one.Comment, w.mark()) && slices.ContainsFunc(one.Targets, func(t watch.Target) bool { return t.Server == w.silence.Server }) {
			list = append(list, one)
		}
	}
	return list
}

// forgotten tells whether a silence is from before the end of the maintenance. Someone may have created it again
// since, with the same comment.
func (w *silenceWork) forgotten(starts, ends time.Time) bool {
	return starts.Before(w.UpdatedAt) || starts.After(time.Now()) && millis(ends) == millis(w.silenceEnd)
}

// same tells whether a silence of a server is what the maintenance wants.
func (w *silenceWork) same(one watch.ServerSilence, now time.Time) bool {
	starts := millis(one.StartsAt) == millis(w.StartsAt) || !w.StartsAt.After(now) && !one.StartsAt.After(now)
	return starts && millis(one.EndsAt) == millis(w.EndsAt) && one.Comment == w.comment() && slices.Equal(texts(one.Matchers), texts(w.Matchers))
}

// texts writes matchers in the same order, whatever the one of the server.
func texts(matchers []watch.Matcher) []string {
	list := make([]string, len(matchers))
	for i, m := range matchers {
		list[i] = fmt.Sprintf("%q %q %t %t", m.Name, m.Value, m.IsRegex, m.IsEqual == nil || *m.IsEqual)
	}
	slices.Sort(list)
	return list
}

// Maintenances is a page of maintenances.
type Maintenances struct {
	Maintenances []*Maintenance `json:"maintenances"`
	More         bool           `json:"more"`
}

func (s *service) maintenances(ctx context.Context, r *http.Request) (any, error) {
	before, err := strconv.ParseInt(cmp.Or(r.URL.Query().Get("before"), "0"), 10, 64)
	if err != nil {
		return nil, invalid("before must be the number of a maintenance")
	}
	past, err := strconv.ParseBool(cmp.Or(r.URL.Query().Get("past"), "false"))
	if err != nil {
		return nil, invalid("past must be true or false")
	}
	var list Maintenances
	list.Maintenances, list.More, err = s.store.maintenances(ctx, past, before)
	return list, err
}

// checkServers refuses those that the configuration does not have.
func (s *service) checkServers(names []string) error {
	for i, name := range names {
		if s.watcher.Source(name) == nil {
			return invalid("unknown server %q", watch.OneLine(name))
		}
		if slices.Index(names, name) != i {
			return invalid("the server %q is given twice", name)
		}
	}
	return nil
}

// writeMaintenance answers a change of a maintenance. The loop changes the silences.
func (s *service) writeMaintenance(do func(ctx context.Context, id int64, c *Change) (*Maintenance, error)) http.HandlerFunc {
	return s.change("maintenance changed", func(ctx context.Context, r *http.Request, c *Change) (any, int64, error) {
		if err := s.checkServers(c.Servers); err != nil {
			return nil, 0, err
		}
		m, err := do(ctx, number(r, "id"), c)
		if err != nil {
			return nil, 0, err
		}
		s.wakeSilences()
		return m, m.ID, nil
	})
}
