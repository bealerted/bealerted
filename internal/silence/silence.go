// Package silence keeps the silences, which mute the alerts that they match for some
// time, like Alertmanager.
package silence

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"
)

const (
	// retention is how long the expired silences are kept, so that people can see them
	// or create them again.
	retention       = 5 * 24 * time.Hour
	cleanupInterval = 15 * time.Minute
)

// ErrNotFound means that no silence has the identifier.
var ErrNotFound = errors.New("silence not found")

// State tells whether a silence mutes alerts.
type State string

// The states of a silence.
const (
	Active  State = "active"
	Pending State = "pending"
	Expired State = "expired"
)

// Silence mutes the alerts that match all its matchers. It is never changed once it is in
// a store, only replaced.
type Silence struct {
	ID        string          `json:"id"`
	Matchers  labels.Matchers `json:"matchers"`
	StartsAt  time.Time       `json:"startsAt"`
	EndsAt    time.Time       `json:"endsAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
	CreatedBy string          `json:"createdBy"`
	Comment   string          `json:"comment"`
	// Annotations are free texts.
	Annotations map[string]string `json:"annotations,omitempty"`
	// Period is nil, unless the silence is one of the periods of a recurring one.
	Period *Period `json:"period,omitempty"`
}

// Period tells which recurring silence created a silence.
type Period struct {
	Recurring string    `json:"recurring"`
	RevisedAt time.Time `json:"revisedAt"`
	// End is when the period is over, even if someone ends the silence before: until then, the
	// silence must not be forgotten, as it would be created again.
	End time.Time `json:"end"`
}

// State returns the state of the silence at a time.
func (s *Silence) State(now time.Time) State {
	switch {
	case now.Before(s.StartsAt):
		return Pending
	case now.Before(s.EndsAt):
		return Active
	}
	return Expired
}

// has tells whether the silence is defined with a matcher.
func (s *Silence) has(m *labels.Matcher) bool {
	return slices.ContainsFunc(s.Matchers, func(own *labels.Matcher) bool { return same(own, m) })
}

func same(a, b *labels.Matcher) bool {
	return a.Name == b.Name && a.Type == b.Type && a.Value == b.Value
}

// Store holds the silences.
type Store struct {
	mu sync.RWMutex
	// silences are in the order of their creation.
	silences []*Silence
	// changes counts the changes, and versions has the last one of each silence.
	changes  uint64
	versions map[string]version
}

// version locates a silence without scanning the creation order on each merge.
type version struct {
	index  int
	change uint64
}

// changed must be called for each silence that is new or different.
func (s *Store) changed(i int) {
	if s.versions == nil {
		s.versions = map[string]version{}
	}
	s.changes++
	s.versions[s.silences[i].ID] = version{i, s.changes}
}

// Run forgets the old silences until the context is done.
func (s *Store) Run(ctx context.Context) {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanup()
		}
	}
}

func (s *Store) cleanup() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	before := len(s.silences)
	s.silences = slices.DeleteFunc(s.silences, func(one *Silence) bool {
		if one.forgotten(now) {
			delete(s.versions, one.ID)
			return true
		}
		return false
	})
	if len(s.silences) != before {
		for i, one := range s.silences {
			v := s.versions[one.ID]
			v.index = i
			s.versions[one.ID] = v
		}
	}
}

func (s *Silence) forgotten(now time.Time) bool {
	oldest := now.Add(-retention)
	return !s.EndsAt.After(oldest) && (s.Period == nil || !s.Period.End.After(oldest))
}

// Add adds a silence that has its own identifier, unless the store already has it. It tells whether
// the silence is new.
func (s *Store) Add(one *Silence) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index(one.ID) >= 0 {
		return false
	}
	s.silences = append(s.silences, one)
	s.changed(len(s.silences) - 1)
	return true
}

// Since returns the silences that changed after a number of changes, and the current
// number.
func (s *Store) Since(changes uint64) ([]*Silence, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if changes == s.changes {
		return nil, changes
	}
	var list []*Silence
	for _, one := range s.silences {
		if s.versions[one.ID].change > changes {
			list = append(list, one)
		}
	}
	return list, s.changes
}

// usable tells whether a silence that comes from another instance or from a file is complete.
func (s *Silence) usable() bool {
	return s != nil && s.ID != "" && len(s.Matchers) > 0 && !slices.Contains(s.Matchers, nil)
}

// Merge takes the silences of another store that are newer, and returns them.
func (s *Store) Merge(silences []*Silence) []*Silence {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var merged []*Silence
	for _, one := range silences {
		if !one.usable() || one.forgotten(now) {
			continue
		}
		i := s.index(one.ID)
		if i < 0 {
			i = len(s.silences)
			s.silences = append(s.silences, one)
		} else if one.UpdatedAt.After(s.silences[i].UpdatedAt) {
			s.silences[i] = one
		} else {
			continue
		}
		s.changed(i)
		merged = append(merged, one)
	}
	return merged
}

// All returns the silences in the order of their creation, to store them.
func (s *Store) All() []*Silence {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.silences)
}

// Restore replaces the silences by those of a previous run.
func (s *Store) Restore(silences []*Silence) {
	s.mu.Lock()
	s.silences = slices.DeleteFunc(slices.Clone(silences), func(one *Silence) bool { return !one.usable() })
	clear(s.versions)
	for i := range s.silences {
		s.changed(i)
	}
	s.mu.Unlock()
	s.cleanup()
}

// Set creates a silence, or changes the one that has the same identifier. If the change
// would rewrite the past, the old silence ends and a new one replaces it. Set returns the
// silence as it is stored.
func (s *Store) Set(silence Silence) (*Silence, error) {
	now := time.Now().Round(0).UTC()
	if silence.StartsAt.IsZero() {
		silence.StartsAt = now
	}
	if err := validate(&silence, now); err != nil {
		return nil, err
	}
	silence.UpdatedAt = now

	s.mu.Lock()
	defer s.mu.Unlock()
	if silence.ID != "" {
		i := s.index(silence.ID)
		if i < 0 {
			return nil, ErrNotFound
		}
		if old := s.silences[i]; canChange(old, &silence, now) {
			if old.State(now) == Active {
				// Clients may send back a start rounded down to whole seconds.
				silence.StartsAt = old.StartsAt
			}
			silence.UpdatedAt, silence.Period = after(now, old.UpdatedAt), old.Period
			s.silences[i] = &silence
			s.changed(i)
			return &silence, nil
		}
		s.expire(i, now)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return nil, err
	}
	silence.ID = id.String()
	if silence.StartsAt.Before(now) {
		silence.StartsAt = now
	}
	s.silences = append(s.silences, &silence)
	s.changed(len(s.silences) - 1)
	return &silence, nil
}

// after returns the time of a change, which must be after the previous one even if it
// comes from a clock in advance: the last change wins.
func after(now, previous time.Time) time.Time {
	if now.After(previous) {
		return now
	}
	return previous.Add(time.Nanosecond)
}

func validate(s *Silence, now time.Time) error {
	if !s.StartsAt.Before(s.EndsAt) {
		return errors.New("the silence must start before its end")
	}
	if s.EndsAt.Before(now) {
		return errors.New("the end of the silence is in the past")
	}
	// JSON has no later year: nothing could be stored nor listed any more.
	if s.EndsAt.UTC().Year() > 9999 {
		return errors.New("the end of the silence must be before the year 10000")
	}
	return CheckMatchers(s.Matchers)
}

// CheckMatchers refuses what would mute too many alerts, or none.
func CheckMatchers(matchers labels.Matchers) error {
	useful := false
	for _, m := range matchers {
		if !model.UTF8Validation.IsValidLabelName(m.Name) {
			return fmt.Errorf("invalid label name %q", m.Name)
		}
		if !model.LabelValue(m.Value).IsValid() {
			return fmt.Errorf("invalid value %q", m.Value)
		}
		// Like in Alertmanager, a negative matcher is enough.
		useful = useful || m.Type == labels.MatchNotEqual || m.Type == labels.MatchNotRegexp || !m.Matches("")
	}
	if !useful {
		return errors.New("at least one matcher must not match an empty value: the silence would mute too many alerts")
	}
	return nil
}

// SameMatchers compares two lists of matchers without changing their order.
// All matchers must hold, so their order does not affect which alerts are muted.
func SameMatchers(a, b labels.Matchers) bool {
	if len(a) != len(b) {
		return false
	}
	if slices.EqualFunc(a, b, same) {
		return true
	}
	a, b = slices.Clone(a), slices.Clone(b)
	sort.Sort(a)
	sort.Sort(b)
	return slices.EqualFunc(a, b, same)
}

// canChange tells whether a silence can be replaced without changing what it did before.
func canChange(old, changed *Silence, now time.Time) bool {
	if !SameMatchers(old.Matchers, changed.Matchers) {
		return false
	}
	switch old.State(now) {
	case Active:
		// Clients may not keep the fractions of a second.
		return old.StartsAt.Unix() == changed.StartsAt.Unix()
	case Pending:
		return !changed.StartsAt.Before(now)
	}
	return false
}

// Expire ends a silence. It does nothing if it is already over.
func (s *Store) Expire(id string) (*Silence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 {
		return nil, ErrNotFound
	}
	s.expire(i, time.Now().Round(0).UTC())
	return s.silences[i], nil
}

func (s *Store) expire(i int, now time.Time) {
	ended := *s.silences[i]
	switch ended.State(now) {
	case Expired:
		return
	case Pending:
		ended.StartsAt = now
	}
	ended.EndsAt, ended.UpdatedAt = now, after(now, ended.UpdatedAt)
	s.silences[i] = &ended
	s.changed(i)
}

func (s *Store) index(id string) int {
	if v, ok := s.versions[id]; ok {
		return v.index
	}
	return -1
}

// Get returns a silence.
func (s *Store) Get(id string) (*Silence, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if i := s.index(id); i >= 0 {
		return s.silences[i], nil
	}
	return nil, ErrNotFound
}

// List returns the silences that are defined with all the matchers: active ones first,
// then pending and expired ones, the next to change or the last expired first.
func (s *Store) List(now time.Time, matchers labels.Matchers) []*Silence {
	s.mu.RLock()
	list := slices.Clone(s.silences)
	s.mu.RUnlock()
	list = slices.DeleteFunc(list, func(one *Silence) bool {
		return slices.ContainsFunc(matchers, func(m *labels.Matcher) bool { return !one.has(m) })
	})
	order := map[State]int{Active: 0, Pending: 1, Expired: 2}
	slices.SortStableFunc(list, func(a, b *Silence) int {
		state := a.State(now)
		if other := b.State(now); state != other {
			return order[state] - order[other]
		}
		switch state {
		case Active:
			return a.EndsAt.Compare(b.EndsAt)
		case Pending:
			return a.StartsAt.Compare(b.StartsAt)
		}
		return b.EndsAt.Compare(a.EndsAt)
	})
	return list
}

// MutedBy returns the identifiers of the active silences that match labels.
func (s *Store) MutedBy(set model.LabelSet, now time.Time) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ids []string
	for _, one := range s.silences {
		if one.State(now) == Active && one.Matchers.Matches(set) {
			ids = append(ids, one.ID)
		}
	}
	return ids
}

// Count returns the number of silences in each state.
func (s *Store) Count(now time.Time) map[State]int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	count := map[State]int{Active: 0, Pending: 0, Expired: 0}
	for _, one := range s.silences {
		count[one.State(now)]++
	}
	return count
}
