package incident

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/audit"
)

// auditInterval is how often the old events are removed.
const auditInterval = time.Hour

// event describes a change of an incident for the audit log.
func (i *Incident) event(action string) audit.Event {
	return audit.Event{Action: action, Target: i.Title, TargetID: strconv.FormatInt(i.ID, 10), Details: map[string]string{}}
}

// record adds a change to the audit log, in the same transaction: there is never one without the other.
func (s *store) record(ctx context.Context, q querier, c *Change, e audit.Event) error {
	if s.retention.Load() <= 0 {
		return nil
	}
	e.User, e.Author = c.user, c.person
	e = e.Clean()
	details, err := json.Marshal(e.Details)
	if err != nil {
		return err
	}
	_, err = s.db.insert(ctx, q, "INSERT INTO audit_events (at, account, author, action, target, target_id, details, search_text) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		millis(time.Now()), cleanText(e.User), cleanText(e.Author), e.Action, cleanText(e.Target), e.TargetID, string(details), cleanText(e.Words()))
	return err
}

// forgetAudit removes the events that are too old, and all of them without retention.
func (s *store) forgetAudit(ctx context.Context) error {
	return s.write(ctx, func(q querier) error {
		if retention := time.Duration(s.retention.Load()); retention > 0 {
			_, err := q.ExecContext(ctx, s.db.query("DELETE FROM audit_events WHERE at <= ?"), millis(time.Now().Add(-retention)))
			return err
		}
		_, err := q.ExecContext(ctx, "DELETE FROM audit_events")
		return err
	})
}

// audited returns a page of the audit log, as audit.Journal does.
func (s *store) audited(ctx context.Context, q audit.Query) (audit.Page, error) {
	page := audit.Page{Events: []audit.Event{}, Actions: []string{}, Retention: time.Duration(s.retention.Load()).Seconds(), Stored: true}
	where, args := []string{"1 = 1"}, []any{}
	add := func(condition string, values ...any) { where, args = append(where, condition), append(args, values...) }
	if q.Cursor != "" {
		before, err := strconv.ParseInt(q.Cursor, 10, 64)
		if err != nil {
			return page, invalid("%s", audit.ErrCursor)
		}
		add("id < ?", before)
	}
	if !q.From.IsZero() {
		add("at >= ?", millis(q.From))
	}
	if !q.To.IsZero() {
		add("at <= ?", millis(q.To))
	}
	if q.User != "" {
		add("(account = ? OR author = ?)", cleanText(q.User), cleanText(q.User))
	}
	if q.Action != "" {
		add("action = ?", cleanText(q.Action))
	}
	for _, word := range q.Words {
		add("search_text LIKE ? ESCAPE '!'", "%"+escape.Replace(cleanText(strings.ToLower(word)))+"%")
	}
	err := s.each(ctx, s.db, func(scan func(...any) error) error {
		var e audit.Event
		var at int64
		var details string
		if err := scan(&e.ID, &at, &e.User, &e.Author, &e.Action, &e.Target, &e.TargetID, &details); err != nil {
			return err
		}
		e.At = fromMillis(at)
		page.Events = append(page.Events, e)
		return json.Unmarshal([]byte(details), &page.Events[len(page.Events)-1].Details)
	}, "SELECT id, at, account, author, action, target, target_id, details FROM audit_events WHERE "+strings.Join(where, " AND ")+" ORDER BY id DESC LIMIT "+strconv.Itoa(q.Limit+1), args...)
	if err != nil {
		return page, err
	}
	if len(page.Events) > q.Limit {
		page.Events = page.Events[:q.Limit]
		page.Next = page.Events[q.Limit-1].ID
	}
	err = s.each(ctx, s.db, func(scan func(...any) error) error {
		var action string
		err := scan(&action)
		page.Actions = append(page.Actions, action)
		return err
	}, "SELECT DISTINCT action FROM audit_events")
	slices.Sort(page.Actions)
	if err != nil {
		return page, err
	}
	var oldest sql.NullInt64
	err = s.db.QueryRowContext(ctx, "SELECT MIN(at) FROM audit_events").Scan(&oldest)
	page.Oldest = fromMillis(oldest.Int64)
	return page, err
}

func (s *service) audit(ctx context.Context, r *http.Request) (any, error) {
	if s.store.retention.Load() <= 0 {
		return nil, refusal{http.StatusNotFound, "the audit log is disabled"}
	}
	q, err := audit.NewQuery(r.URL.Query())
	if err != nil {
		return nil, invalid("%s", err)
	}
	return s.store.audited(ctx, q)
}

// cleanAudit removes the old events again and again.
func (s *service) cleanAudit(ctx context.Context) {
	ticker := time.NewTicker(auditInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-s.cleaning:
		case <-ctx.Done():
			return
		}
		_ = s.use(ctx, s.store.forgetAudit)
	}
}
