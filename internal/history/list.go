package history

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"
)

// maxRead is how many alerts a request reads. If they do not match its filters, the next
// request continues.
const maxRead = 50_000

// ErrCursor means that a cursor does not come from a previous page.
var ErrCursor = errors.New("invalid cursor")

// Query chooses alerts.
type Query struct {
	// Matchers are about the labels.
	Matchers labels.Matchers
	// Words must all be in the labels or in the annotations, whatever the case.
	Words []string
	// From and To are a period during which the alert fired at some time. They may be zero.
	From, To time.Time
	// Firing and Resolved are the states to give.
	Firing, Resolved bool
	// Cursor is the Next of the previous page, or empty.
	Cursor string
	Limit  int // Must be positive.
	// AllFiring gives all the alerts that fire in the first page, even above the limit. None is
	// then given twice if it ends before the next page.
	AllFiring bool
}

// Page is a part of the history.
type Page struct {
	// Alerts has the alerts that fire, the last started first, then those that are over, the
	// last ended first.
	Alerts []Alert
	// Next gives the next page. It is empty after the last one.
	Next string
	// Reached is when the last alert read ended, if the page is not full because too many
	// alerts do not match.
	Reached time.Time
	// Oldest is the beginning of the history, or zero if it is empty.
	Oldest time.Time
}

type cursor struct {
	// firing tells that the previous page ended in the alerts that fire, at this one.
	firing bool
	start  int64
	id     model.Fingerprint
	before position
}

func (c cursor) String() string {
	if c.firing {
		return fmt.Sprintf("f.%d.%d", c.start, uint64(c.id))
	}
	return fmt.Sprintf("r.%d.%d", c.before.segment, c.before.offset)
}

func parseCursor(text string) (cursor, error) {
	var c cursor
	var id uint64
	var err error
	if strings.HasPrefix(text, "f.") {
		c.firing = true
		_, err = fmt.Sscanf(text, "f.%d.%d", &c.start, &id)
		c.id = model.Fingerprint(id)
	} else {
		_, err = fmt.Sscanf(text, "r.%d.%d", &c.before.segment, &c.before.offset)
	}
	// It must be exactly what String gives.
	if err != nil || c.String() != text {
		return c, ErrCursor
	}
	return c, nil
}

func (q *Query) matches(a *Alert) bool {
	if !q.Matchers.Matches(a.Labels) || !q.To.IsZero() && a.StartsAt.After(q.To) || !q.From.IsZero() && !a.EndsAt.IsZero() && a.EndsAt.Before(q.From) {
		return false
	}
	if len(q.Words) == 0 {
		return true
	}
	var all strings.Builder
	for name, value := range a.Labels {
		all.WriteString(string(name) + ": " + string(value) + "\n")
	}
	for _, value := range a.Annotations {
		all.WriteString(string(value) + "\n")
	}
	text := strings.ToLower(all.String())
	return !slices.ContainsFunc(q.Words, func(word string) bool { return !strings.Contains(text, word) })
}

// List gives a page of the history.
func (s *Store) List(ctx context.Context, q Query) (Page, error) {
	if q.Limit < 1 {
		return Page{}, errors.New("history page limit must be positive")
	}
	from := cursor{firing: true, start: 1<<63 - 1}
	if q.Cursor != "" {
		var err error
		if from, err = parseCursor(q.Cursor); err != nil {
			return Page{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Page{}, err
	}
	// Normalize the search terms once per page, leaving the caller's slice intact.
	q.Words = slices.Clone(q.Words)
	for i, word := range q.Words {
		q.Words[i] = strings.ToLower(word)
	}
	now := time.Now()
	unlock := sync.OnceFunc(s.flushing.Unlock)
	s.flushing.Lock()
	defer unlock()
	if q.Cursor == "" {
		// Otherwise an alert that just ended is nowhere. Flush is called again soon, and its error is reported there.
		_ = s.flush(now)
	}
	page := Page{Oldest: s.log.oldest(), Alerts: []Alert{}}
	next := cursor{before: s.log.end()}
	if from.firing {
		if q.Firing {
			var more bool
			page.Alerts, more = s.listFiring(ctx, &q, from, now)
			if err := ctx.Err(); err != nil {
				return Page{}, err
			}
			if more {
				last := page.Alerts[len(page.Alerts)-1]
				page.Next = cursor{firing: true, start: last.StartsAt.UnixNano(), id: last.Labels.Fingerprint()}.String()
				return page, nil
			}
		}
	} else {
		next = from
	}
	unlock()
	if !q.Resolved {
		return page, nil
	}
	count := 0
	err := s.log.read(next.before, q.From, func(a Alert, after position) bool {
		if count++; count > maxRead || ctx.Err() != nil {
			page.Next, page.Reached = cursor{before: after}.String(), a.EndsAt
			return false
		}
		if !q.matches(&a) {
			return true
		}
		if len(page.Alerts) >= q.Limit {
			page.Next = cursor{before: after}.String()
			return false
		}
		page.Alerts = append(page.Alerts, a)
		return true
	})
	return page, errors.Join(err, ctx.Err())
}

// listFiring returns the alerts that fire after a position, and whether there are others.
func (s *Store) listFiring(ctx context.Context, q *Query, from cursor, now time.Time) ([]Alert, bool) {
	// Snapshot each occurrence, including its current receivers, before unlocking.
	// Only materialize the full API records for the requested page.
	var list []occurrence
	unfiltered := len(q.Words) == 0 && len(q.Matchers) == 0 && q.From.IsZero() && q.To.IsZero()
	s.mu.Lock()
	if unfiltered && q.Cursor == "" {
		list = make([]occurrence, 0, len(s.firing))
	}
	for id, a := range s.firing {
		if ctx.Err() != nil {
			s.mu.Unlock()
			return nil, false
		}
		start := a.StartsAt.UnixNano()
		if a.ResolvedAt(now) || start > from.start || start == from.start && id <= from.id {
			continue
		}
		if !unfiltered {
			one := newAlert(a, time.Time{})
			if !q.matches(&one) {
				continue
			}
		}
		list = append(list, *a)
	}
	s.mu.Unlock()
	slices.SortFunc(list, func(a, b occurrence) int {
		return cmp.Or(b.StartsAt.Compare(a.StartsAt), cmp.Compare(a.Fingerprint(), b.Fingerprint()))
	})
	more := len(list) > q.Limit && !q.AllFiring
	if more {
		list = list[:q.Limit]
	}
	alerts := make([]Alert, len(list))
	for i := range list {
		alerts[i] = newAlert(&list[i], time.Time{})
	}
	return alerts, more
}
