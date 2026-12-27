package history

import (
	"context"
	"errors"
	"time"
)

// Recent gives the alerts that fire, then those that ended after a time, the last ended first.
// It stops after a number of alerts that are over, and then returns when the last one that it
// gave ended: all those that ended later were given. Otherwise it returns the zero time.
func (s *Store) Recent(ctx context.Context, since time.Time, most int, use func(Alert)) (time.Time, error) {
	now := time.Now()
	s.flushing.Lock()
	_ = s.flush(now) // As for List.
	s.mu.Lock()
	firing := make([]Alert, 0, len(s.firing))
	for _, a := range s.firing {
		if !a.ResolvedAt(now) {
			firing = append(firing, newAlert(a, time.Time{}))
		}
	}
	s.mu.Unlock()
	end := s.log.written() // An alert that ends from now on was already given.
	s.flushing.Unlock()
	for _, a := range firing {
		use(a)
	}
	var last, reached time.Time
	count := 0
	err := s.log.read(end, since, func(a Alert, _ position) bool {
		if ctx.Err() != nil {
			return false
		}
		if count++; count > most {
			reached = last
			return false
		}
		if last = a.EndsAt; !last.Before(since) {
			use(a)
		}
		return true
	})
	return reached, errors.Join(err, ctx.Err())
}

// written is the position after the last alert that is written now.
func (l *segments) written() position {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.list) == 0 {
		return position{}
	}
	last := l.list[len(l.list)-1]
	return position{last.number, last.size}
}
