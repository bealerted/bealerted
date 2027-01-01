// Package history keeps the alerts that are over, and gives them page by page.
package history

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"
)

const (
	// resendTime is how long the end of an alert may be received again. Prometheus repeats
	// it for 15 minutes.
	resendTime = time.Hour
	// maxUnsaved is how many alerts wait if the disk refuses them.
	maxUnsaved = 100_000
)

// Alert is one occurrence of an alert.
type Alert struct {
	Labels      model.LabelSet `json:"labels"`
	Annotations model.LabelSet `json:"annotations,omitempty"`
	StartsAt    time.Time      `json:"startsAt"`
	// EndsAt is zero if the alert fires.
	EndsAt       time.Time `json:"endsAt,omitzero"`
	GeneratorURL string    `json:"generatorURL,omitempty"`
	// Receivers are those that were notified that the alert fires.
	Receivers []string `json:"receivers,omitempty"`
}

// Options tells what to keep.
type Options struct {
	// Directory holds the files. If it is empty, the history is in memory.
	Directory string
	// Retention is how long the alerts are kept after their end.
	Retention time.Duration
	// MaxSize is the total size in bytes. The oldest alerts are removed above it. Zero
	// means a default value.
	MaxSize int64
}

// Store is the history of the alerts.
type Store struct {
	log     *segments
	options Options

	// flushing is held to write, so that the alerts stay in order.
	flushing sync.Mutex

	mu sync.Mutex
	// firing has the alerts that are not over, with their last state.
	firing map[model.Fingerprint]*occurrence
	// ended has the last occurrence of the alerts that ended recently.
	ended map[model.Fingerprint]period
	// unsaved has the alerts that are over, in the order of their end.
	unsaved []Alert
}

// occurrence is an alert that is not over.
type occurrence struct {
	*alert.Alert
	receivers []string
}

type period struct{ start, end, seen time.Time }

// Open reads the state of the files.
func Open(options Options) (*Store, error) {
	log, err := openSegments(options)
	if err != nil {
		return nil, err
	}
	s := &Store{log: log, options: options, firing: map[model.Fingerprint]*occurrence{}, ended: map[model.Fingerprint]period{}}
	now := time.Now()
	from := now.Add(-resendTime)
	err = log.read(log.end(), from, func(a Alert, _ position) bool {
		id := a.Labels.Fingerprint()
		if _, known := s.ended[id]; !known && a.EndsAt.After(from) {
			s.ended[id] = period{a.StartsAt, a.EndsAt, now}
		}
		return true
	})
	return s, err
}

// Stored tells whether the history remains after a restart.
func (s *Store) Stored() bool { return s.options.Directory != "" }

// Retention returns how long the alerts are kept.
func (s *Store) Retention() time.Duration { return s.options.Retention }

// Oldest returns the beginning of the history, or the zero time if it is empty.
func (s *Store) Oldest() time.Time { return s.log.oldest() }

// Add receives the new state of alerts. It does not wait for the disk.
func (s *Store) Add(alerts []*alert.Alert) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range alerts {
		id := a.Fingerprint()
		old := s.firing[id]
		if old != nil && !old.EndsAt.After(a.StartsAt) {
			s.finish(id, old, now)
			old = nil
		}
		if old == nil && a.ResolvedAt(now) {
			// It may be the end of the last occurrence, received again.
			if last, ok := s.ended[id]; ok && (a.StartsAt.Before(last.end) || a.StartsAt.Equal(last.start)) {
				last.seen = now
				s.ended[id] = last
				continue
			}
		}
		if last, ok := s.ended[id]; ok && a.StartsAt.Before(last.end) && last.end.Before(a.EndsAt) {
			// No news for a while ended it, and it comes back with its first start: what is already in the
			// history must not be there twice.
			changed := *a
			changed.StartsAt = last.end
			a = &changed
		}
		if old != nil && old.StartsAt.Before(a.StartsAt) {
			changed := *a
			changed.StartsAt = old.StartsAt
			a = &changed
		}
		next := &occurrence{Alert: a}
		if old != nil {
			next.receivers = old.receivers
		}
		s.firing[id] = next
	}
}

// Restore adds the alerts of a previous run, stored at the given time. Those that were over long before are
// already in the history: their notification may still wait, for example for a receiver that fails.
func (s *Store) Restore(alerts []*alert.Alert, storedAt time.Time) {
	now := time.Now()
	s.Add(slices.DeleteFunc(slices.Clone(alerts), func(a *alert.Alert) bool {
		return a.ResolvedAt(storedAt) && now.Sub(a.EndsAt) > resendTime
	}))
}

// Notified tells that a receiver knows that alerts fire.
func (s *Store) Notified(receiver string, alerts []model.Fingerprint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range alerts {
		if a := s.firing[id]; a != nil && !slices.Contains(a.receivers, receiver) {
			a.receivers = slices.Sorted(slices.Values(append(slices.Clone(a.receivers), receiver)))
		}
	}
}

// Receivers returns the receivers of the alerts that are not over.
func (s *Store) Receivers() map[model.Fingerprint][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := map[model.Fingerprint][]string{}
	for id, a := range s.firing {
		if len(a.receivers) > 0 {
			all[id] = a.receivers // It is replaced, never changed.
		}
	}
	return all
}

func (s *Store) finish(id model.Fingerprint, a *occurrence, now time.Time) {
	delete(s.firing, id)
	if last, ok := s.ended[id]; ok && a.StartsAt.Equal(last.start) && !a.EndsAt.After(last.end) {
		return // It is already there: a crash may give an older state.
	}
	s.ended[id] = period{a.StartsAt, a.EndsAt, now}
	if len(s.unsaved) >= maxUnsaved {
		s.unsaved = s.unsaved[1:]
	}
	s.unsaved = append(s.unsaved, newAlert(a, a.EndsAt))
}

func newAlert(a *occurrence, end time.Time) Alert {
	return Alert{Receivers: a.receivers, Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, EndsAt: end, GeneratorURL: a.GeneratorURL}
}

// Flush stores the alerts that are over, and removes the oldest ones. After an error, they
// are kept for the next time.
func (s *Store) Flush() error {
	s.flushing.Lock()
	defer s.flushing.Unlock()
	return s.flush(time.Now())
}

// flush is Flush at a given time. The caller holds flushing.
func (s *Store) flush(now time.Time) error {
	s.mu.Lock()
	var over []*occurrence
	for _, a := range s.firing {
		if a.ResolvedAt(now) {
			over = append(over, a)
		}
	}
	slices.SortFunc(over, func(a, b *occurrence) int {
		return cmp.Or(a.EndsAt.Compare(b.EndsAt), cmp.Compare(a.Fingerprint(), b.Fingerprint()))
	})
	for _, a := range over {
		s.finish(a.Fingerprint(), a, now)
	}
	maps.DeleteFunc(s.ended, func(_ model.Fingerprint, p period) bool { return now.Sub(p.seen) > resendTime })
	list := s.unsaved
	s.unsaved = nil
	s.mu.Unlock()
	written, err := s.log.append(now, list)
	if written < len(list) {
		s.mu.Lock()
		s.unsaved = append(list[written:len(list):len(list)], s.unsaved...)
		s.mu.Unlock()
	}
	// Even after an error: it makes room on a full disk.
	return errors.Join(err, s.log.clean(now.Add(-s.options.Retention)))
}
