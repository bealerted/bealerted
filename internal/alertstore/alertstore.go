// Package alertstore keeps the alerts received from the rules and from other servers,
// like Alertmanager.
package alertstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"
)

// cleanupInterval is how often the resolved alerts are forgotten.
const cleanupInterval = time.Minute

// An alert whose end passed while bealerted was stopped is only over if there is no news
// of it for some time: its source could not say that it continues.
const (
	minGrace = 5 * time.Minute
	maxGrace = time.Hour
)

// Store holds the last state of each alert, identified by its labels.
type Store struct {
	changed func([]*alert.Alert)

	mu     sync.RWMutex
	alerts map[model.Fingerprint]*alert.Alert
	// waiting has the alerts of a previous run without news yet.
	waiting map[model.Fingerprint]*alert.Alert
}

// New returns an empty store. The function, if any, is given the new state of the alerts
// received, in order. It must not use the store.
func New(changed func([]*alert.Alert)) *Store {
	return &Store{changed: changed, alerts: map[model.Fingerprint]*alert.Alert{}, waiting: map[model.Fingerprint]*alert.Alert{}}
}

// Run forgets the resolved alerts until the context is done.
func (s *Store) Run(ctx context.Context) {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanup(time.Now())
		}
	}
}

func (s *Store) cleanup(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	maps.DeleteFunc(s.alerts, func(_ model.Fingerprint, a *alert.Alert) bool { return a.ResolvedAt(now) })
	var ended []*alert.Alert
	maps.DeleteFunc(s.waiting, func(_ model.Fingerprint, a *alert.Alert) bool {
		if a.ResolvedAt(now) {
			ended = append(ended, a)
			return true
		}
		return false
	})
	if s.changed != nil && len(ended) > 0 {
		s.changed(ended)
	}
}

// Restore adds the alerts of a previous run, stored at the given time, with those that
// were already waiting. It returns them, without giving them to the function of the
// store: known ones are as they were, and there must be news of the waiting ones before
// notifying about them. If there is none, the function will receive them once they are
// over.
func (s *Store) Restore(alerts, alreadyWaiting []*alert.Alert, storedAt time.Time) (known, waiting []*alert.Alert) {
	now := time.Now().Round(0)
	ended := func(a *alert.Alert) bool { return a.ResolvedAt(now) && !a.ResolvedAt(storedAt) }
	alreadyWaiting = slices.Clip(alreadyWaiting) // Do not append into the caller's backing array.
	for _, a := range alerts {
		if ended(a) {
			alreadyWaiting = append(alreadyWaiting, a)
		} else {
			known = append(known, a)
		}
	}
	for _, a := range alreadyWaiting {
		if ended(a) {
			extended := *a
			extended.EndsAt = now.Add(min(max(a.EndsAt.Sub(storedAt), minGrace), maxGrace))
			a = &extended
		}
		waiting = append(waiting, a)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range known {
		s.alerts[a.Fingerprint()] = a
	}
	for _, a := range waiting {
		s.alerts[a.Fingerprint()], s.waiting[a.Fingerprint()] = a, a
	}
	return known, waiting
}

// Waiting returns the alerts of a previous run without news yet.
func (s *Store) Waiting() []*alert.Alert {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Collect(maps.Values(s.waiting))
}

// StartedAt returns when an alert started, if it is active.
func (s *Store) StartedAt(labels model.LabelSet) (time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	a := s.alerts[labels.Fingerprint()]
	if a == nil || a.ResolvedAt(time.Now()) {
		return time.Time{}, false
	}
	return a.StartsAt, true
}

// Receive stores alerts. An alert without an end is resolved after the timeout, if it is
// not received again. The valid alerts are stored even if others are not: there is an
// error for each of these.
func (s *Store) Receive(alerts []model.Alert, timeout time.Duration) []error {
	now := time.Now().Round(0)
	valid := make([]*alert.Alert, 0, len(alerts))
	var errs []error
	for _, a := range alerts {
		expires := a.EndsAt.IsZero()
		// A time of a client may have an offset such as +24:00, which cannot be written in JSON.
		a.StartsAt, a.EndsAt = a.StartsAt.UTC(), a.EndsAt.UTC()
		if a.StartsAt.IsZero() {
			a.StartsAt = cmp.Or(a.EndsAt, now)
		}
		if expires {
			a.EndsAt = now.Add(timeout)
		}
		// An empty label is the same as no label.
		a.Labels = maps.Clone(a.Labels)
		maps.DeleteFunc(a.Labels, func(_ model.LabelName, value model.LabelValue) bool { return value == "" })
		if err := validate(a); err != nil {
			errs = append(errs, fmt.Errorf("alert %v: %w", a.Labels, err))
			continue
		}
		valid = append(valid, alert.New(a, now, expires))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	accepted := valid[:0]
	for _, a := range valid {
		old := s.alerts[a.Fingerprint()]
		// A delayed resolution of a previous occurrence must not end the current one. A start in the future is
		// not one: it is the end that a client gave without a start.
		if old != nil && !old.ResolvedAt(now) && !old.StartsAt.After(now) && a.ResolvedAt(now) && a.EndsAt.Before(old.StartsAt) {
			continue
		}
		// It is the same occurrence of the alert if the periods overlap. Same rule as
		// Alertmanager.
		if old != nil &&
			(a.EndsAt.After(old.StartsAt) && a.EndsAt.Before(old.EndsAt) || a.StartsAt.After(old.StartsAt) && a.StartsAt.Before(old.EndsAt)) {
			if old.UpdatedAt.After(now) { // The clock was in advance: what comes now is newer.
				corrected := *old
				corrected.UpdatedAt = now
				old = &corrected
			}
			a = old.Merge(a)
		}
		s.alerts[a.Fingerprint()] = a
		delete(s.waiting, a.Fingerprint())
		accepted = append(accepted, a)
	}
	if s.changed != nil && len(accepted) > 0 {
		s.changed(accepted)
	}
	return errs
}

func validate(a model.Alert) error {
	if a.EndsAt.Before(a.StartsAt) {
		return errors.New("it ends before it starts")
	}
	for _, at := range []time.Time{a.StartsAt, a.EndsAt} {
		if at.Year() < 0 || at.Year() > 9999 {
			return errors.New("its time is outside of the years 0 to 9999")
		}
	}
	if len(a.Labels) == 0 {
		return errors.New("it has no label")
	}
	for _, set := range []model.LabelSet{a.Labels, a.Annotations} {
		for name := range set {
			if name == "" || !utf8.ValidString(string(name)) {
				return fmt.Errorf("invalid name %q", name)
			}
		}
	}
	return nil
}

// ActiveCount counts unresolved alerts without building a sorted snapshot.
func (s *Store) ActiveCount() int {
	now := time.Now()
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, a := range s.alerts {
		if !a.ResolvedAt(now) {
			n++
		}
	}
	return n
}

// Active returns the alerts that are not resolved, in a stable order. They must not be
// changed.
func (s *Store) Active() []*alert.Alert {
	now := time.Now()
	s.mu.RLock()
	active := make([]*alert.Alert, 0, len(s.alerts))
	for _, a := range s.alerts {
		if !a.ResolvedAt(now) {
			active = append(active, a)
		}
	}
	s.mu.RUnlock()
	// The snapshot is private and alerts are replaced on update.
	slices.SortFunc(active, func(a, b *alert.Alert) int { return cmp.Compare(a.Fingerprint(), b.Fingerprint()) })
	return active
}
