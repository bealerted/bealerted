package history

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"
)

// maxRead is how many alerts a request reads. If they do not match its filters, the next
// request continues.
const maxRead = 50_000

// maxTime is the same for the regular expressions of the filters, which may be slow.
const maxTime = time.Second

// maxFiringTime is for the alerts that fire, which are all in the same page.
const maxFiringTime = 2 * time.Second

// ErrSlow means that the filters need too much time for each alert.
var ErrSlow = errors.New("the filters take too long, use shorter ones")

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

func (q *Query) matches(a *Alert, all *bytes.Buffer) bool {
	if !q.Matchers.Matches(a.Labels) || !q.To.IsZero() && a.StartsAt.After(q.To) || !q.From.IsZero() && !a.EndsAt.IsZero() && a.EndsAt.Before(q.From) {
		return false
	}
	if len(q.Words) == 0 {
		return true
	}
	all.Reset()
	for name, value := range a.Labels {
		all.WriteString(string(name))
		all.WriteString(": ")
		all.WriteString(string(value))
		all.WriteByte('\n')
	}
	for _, value := range a.Annotations {
		all.WriteString(string(value))
		all.WriteByte('\n')
	}
	// This buffer belongs to the search. Lowercase ASCII in place, but
	// let bytes.ToLower handle Unicode, where the encoded length can change.
	text := all.Bytes()
	for i, c := range text {
		if c >= utf8.RuneSelf {
			text = bytes.ToLower(text)
			break
		}
		if 'A' <= c && c <= 'Z' {
			text[i] = c + ('a' - 'A')
		}
	}
	return !slices.ContainsFunc(q.Words, func(word string) bool { return !bytes.Contains(text, []byte(word)) })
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
	if from.firing {
		// Otherwise an alert that just ended is nowhere: the files are read up to now below. Flush is called again soon, and its error is reported there.
		_ = s.flush(now)
	}
	page := Page{Oldest: s.log.oldest(), Alerts: []Alert{}}
	next := cursor{before: s.log.end()}
	if from.firing {
		if q.Firing {
			list := s.snapshot(from, now)
			unlock() // No alert waits for the filters.
			var more bool
			var err error
			if page.Alerts, more, err = firingPage(ctx, &q, list); err != nil {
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
	var scratch bytes.Buffer
	count, start := 0, time.Now()
	slow := slices.ContainsFunc(q.Matchers, func(m *labels.Matcher) bool { return m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp })
	err := s.log.read(next.before, q.From, func(a Alert, after position) bool {
		// At least one is read each time, or the next request would be the same.
		if count++; count > maxRead || slow && count > 1 && time.Since(start) > maxTime || ctx.Err() != nil {
			page.Next, page.Reached = cursor{before: after}.String(), a.EndsAt
			return false
		}
		if !q.matches(&a, &scratch) {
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

// snapshot copies the alerts that fire after a position, with their current receivers.
func (s *Store) snapshot(from cursor, now time.Time) []occurrence {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]occurrence, 0, len(s.firing))
	for id, a := range s.firing {
		start := a.StartsAt.UnixNano()
		if a.ResolvedAt(now) || start > from.start || start == from.start && id <= from.id {
			continue
		}
		list = append(list, *a)
	}
	return list
}

// firingPage returns those that match, the last started first, and whether there are others.
func firingPage(ctx context.Context, q *Query, list []occurrence) ([]Alert, bool, error) {
	if len(q.Words) > 0 || len(q.Matchers) > 0 || !q.From.IsZero() || !q.To.IsZero() {
		var scratch bytes.Buffer
		start, found := time.Now(), list[:0]
		for i := range list {
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			if time.Since(start) > maxFiringTime {
				return nil, false, ErrSlow
			}
			if one := newAlert(&list[i], time.Time{}); q.matches(&one, &scratch) {
				found = append(found, list[i])
			}
		}
		list = found
	}
	more := len(list) > q.Limit && !q.AllFiring
	if more && q.Limit <= len(list)/4 {
		list = firstFiring(list, q.Limit)
	} else {
		slices.SortFunc(list, firingOrder)
		if more {
			list = list[:q.Limit]
		}
	}
	alerts := make([]Alert, len(list))
	for i := range list {
		alerts[i] = newAlert(&list[i], time.Time{})
	}
	return alerts, more, nil
}

func firingOrder(a, b occurrence) int {
	return cmp.Or(b.StartsAt.Compare(a.StartsAt), cmp.Compare(a.Fingerprint(), b.Fingerprint()))
}

// firstFiring keeps a sorted page and batches candidates that can improve it.
// Reuse the consumed part of the snapshot so unread entries stay intact.
func firstFiring(list []occurrence, limit int) []occurrence {
	page := list[:limit]
	slices.SortFunc(page, firingOrder)
	for _, a := range list[limit:] {
		if firingOrder(a, page[limit-1]) >= 0 {
			continue
		}
		page = append(page, a)
		if len(page) == 2*limit {
			slices.SortFunc(page, firingOrder)
			page = page[:limit]
		}
	}
	if len(page) > limit {
		slices.SortFunc(page, firingOrder)
	}
	return page[:limit]
}
