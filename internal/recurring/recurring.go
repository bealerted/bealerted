// Package recurring keeps the silences that come back, such as every Sunday from 2 to 4 am. Each
// period is an ordinary silence, created a few days before, so that the clients of Alertmanager see
// it and can end it.
package recurring

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/silence"
)

const (
	// ahead is how long before its start the silence of a period exists.
	ahead = 7 * 24 * time.Hour
	// retention is how long an instance of a cluster that was stopped can learn that a recurring
	// silence is deleted.
	retention = 30 * 24 * time.Hour
	// minDuration and maxDuration limit a period.
	minDuration = time.Minute
	maxDuration = 31 * 24 * time.Hour
	// maxSilences is a protection against a client that creates them in a loop.
	maxSilences = 1000
	// checked is how many periods must not overlap.
	checked = 60
)

// Errors of the changes.
var (
	ErrNotFound = errors.New("recurring silence not found")
	ErrTooMany  = fmt.Errorf("there are already %d recurring silences", maxSilences)
)

// Silence is a silence that comes back. It is never changed once it is in a store, only replaced.
type Silence struct {
	ID       string          `json:"id"`
	Matchers labels.Matchers `json:"matchers"`
	// Schedule is a cron expression, in the time zone of TimeZone.
	Schedule string `json:"schedule"`
	TimeZone string `json:"timeZone"`
	// Duration is the one of the clock, for example 2h from 2:00 to 4:00.
	Duration  model.Duration `json:"duration"`
	CreatedBy string         `json:"createdBy"`
	Comment   string         `json:"comment"`
	UpdatedAt time.Time      `json:"updatedAt"`
	// RevisedAt is when the last change of the periods or of the matchers was made: the silences of
	// the previous ones are over.
	RevisedAt time.Time `json:"revisedAt"`
	// Deleted tells the other instances that it does not come back anymore.
	Deleted bool `json:"deleted,omitempty"`

	schedule digest.Schedule
}

// prepare checks a silence that comes from a client, a file or another instance.
func (s *Silence) prepare() error {
	if len(s.Matchers) == 0 || slices.Contains(s.Matchers, nil) {
		return errors.New("matchers is required")
	}
	if err := silence.CheckMatchers(s.Matchers); err != nil {
		return err
	}
	s.TimeZone = cmp.Or(s.TimeZone, "UTC")
	location, err := time.LoadLocation(s.TimeZone)
	if err != nil || s.TimeZone == "Local" { // The instances of a cluster may have different ones.
		return fmt.Errorf("unknown time zone %q, want a name such as Europe/Paris", s.TimeZone)
	}
	if s.schedule, err = digest.ParseSchedule(s.Schedule, location); err != nil {
		return fmt.Errorf("invalid schedule %q: %w", s.Schedule, err)
	}
	if d := time.Duration(s.Duration); d < minDuration || d > maxDuration {
		return fmt.Errorf("invalid duration %s, want %s to %s", s.Duration, model.Duration(minDuration), model.Duration(maxDuration))
	}
	return nil
}

// overlaps refuses periods that would mute the alerts without a pause that anybody could want.
func (s *Silence) overlaps(now time.Time) error {
	_, end := s.Next(now)
	for range checked {
		start, next := s.Next(end)
		if start.IsZero() {
			return nil
		}
		if start.Before(end) {
			return fmt.Errorf("the duration %s is too long: the next period starts before the end of the previous one", s.Duration)
		}
		end = next
	}
	return nil
}

// Next returns the current period, or the next one. It is zero if there is none.
func (s *Silence) Next(now time.Time) (start, end time.Time) {
	if s.Deleted {
		return time.Time{}, time.Time{}
	}
	return s.schedule.Period(now, time.Duration(s.Duration))
}

// period returns the silence of a period. All the instances of a cluster make the same one, and it
// is older than any change of it by someone.
func (s *Silence) period(start, end time.Time) *silence.Silence {
	id := uuid.NewSHA1(uuid.NameSpaceOID, fmt.Appendf(nil, "%s %d %d", s.ID, s.RevisedAt.UnixNano(), start.Unix()))
	// It does not rewrite the past. A change after the period comes from a clock that was in advance.
	if start.Before(s.RevisedAt) && s.RevisedAt.Before(end) {
		start = s.RevisedAt
	}
	return &silence.Silence{
		ID: id.String(), Matchers: s.Matchers, StartsAt: start.UTC(), EndsAt: end.UTC(), UpdatedAt: s.RevisedAt, CreatedBy: s.CreatedBy, Comment: s.Comment,
		Period: &silence.Period{Recurring: s.ID, RevisedAt: s.RevisedAt, End: end.UTC()},
	}
}

// version locates a silence and records when it last changed.
type version struct {
	index  int
	change uint64
}

// Store has the recurring silences.
type Store struct {
	silences *silence.Store

	mu sync.Mutex
	// list is in the order of the creation, and has those that are deleted.
	list []*Silence
	// changes counts the changes, and versions has the last one of each silence.
	changes  uint64
	versions map[string]version
}

// NewStore returns a store that creates its silences in another one.
func NewStore(silences *silence.Store) *Store {
	return &Store{silences: silences, versions: map[string]version{}}
}

func (s *Store) index(id string) int {
	if v, ok := s.versions[id]; ok {
		return v.index
	}
	return -1
}

func (s *Store) put(one *Silence) {
	i := s.index(one.ID)
	if i >= 0 {
		s.list[i] = one
	} else {
		i = len(s.list)
		s.list = append(s.list, one)
	}
	s.changes++
	s.versions[one.ID] = version{i, s.changes}
}

// List returns the silences that come back, in the order of their creation.
func (s *Store) List() []*Silence {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(s.list), func(one *Silence) bool { return one.Deleted })
}

// All returns the silences to store, with those that are deleted.
func (s *Store) All() []*Silence {
	list, _ := s.Since(0)
	return list
}

// Since returns the silences that changed after a number of changes, and the current number.
func (s *Store) Since(changes uint64) ([]*Silence, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if changes == s.changes {
		return []*Silence{}, changes
	}
	list := []*Silence{}
	for _, one := range s.list {
		if s.versions[one.ID].change > changes {
			list = append(list, one)
		}
	}
	return list, s.changes
}

// Set creates a recurring silence, or changes the one that has the same identifier.
func (s *Store) Set(one Silence) (*Silence, error) {
	now := time.Now().Round(0).UTC()
	if err := one.prepare(); err != nil {
		return nil, err
	}
	if err := one.overlaps(now); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	one.UpdatedAt, one.RevisedAt, one.Deleted = now, now, false
	if one.ID == "" {
		count := 0
		for _, other := range s.list {
			if !other.Deleted {
				count++
			}
		}
		if count >= maxSilences {
			return nil, ErrTooMany
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return nil, err
		}
		one.ID = id.String()
	} else {
		i := s.index(one.ID)
		if i < 0 || s.list[i].Deleted {
			return nil, ErrNotFound
		}
		old := s.list[i]
		one.UpdatedAt = after(now, old.UpdatedAt)
		one.RevisedAt = one.UpdatedAt
		if one.same(old) {
			one.RevisedAt = old.RevisedAt // What someone did with its silences stays.
		}
	}
	s.put(&one)
	return &one, nil
}

// same tells whether both mute the same alerts at the same times. The texts may be different: only the
// silences that do not exist yet have the new ones.
func (s *Silence) same(other *Silence) bool {
	return s.schedule.SameFields(other.schedule) && s.TimeZone == other.TimeZone && s.Duration == other.Duration &&
		silence.SameMatchers(s.Matchers, other.Matchers)
}

// after returns the time of a change, which must be after the previous one even if it comes from a
// clock in advance: the last change wins.
func after(now, previous time.Time) time.Time {
	if now.After(previous) {
		return now
	}
	return previous.Add(time.Nanosecond)
}

// Delete ends a recurring silence, with its current silence.
func (s *Store) Delete(id string) (*Silence, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 || s.list[i].Deleted {
		return nil, ErrNotFound
	}
	one := *s.list[i]
	one.Deleted, one.UpdatedAt = true, after(time.Now().Round(0).UTC(), one.UpdatedAt)
	s.put(&one)
	return &one, nil
}

// Merge takes the recurring silences of another instance that are newer, and returns them.
func (s *Store) Merge(list []*Silence) []*Silence {
	s.mu.Lock()
	defer s.mu.Unlock()
	var merged []*Silence
	for _, one := range list {
		if one == nil || one.ID == "" || one.forgotten(time.Now()) {
			continue
		}
		if i := s.index(one.ID); i >= 0 && !one.UpdatedAt.After(s.list[i].UpdatedAt) {
			continue
		}
		if one.prepare() != nil { // It comes from another version.
			continue
		}
		s.put(one)
		merged = append(merged, one)
	}
	return merged
}

func (s *Silence) forgotten(now time.Time) bool {
	return s.Deleted && now.Sub(s.UpdatedAt) > retention
}

// Plan creates the silences of the next periods, and ends those of what changed or was deleted. It
// tells whether it did something.
func (s *Store) Plan(now time.Time) bool {
	s.mu.Lock()
	before := len(s.list)
	s.list = slices.DeleteFunc(s.list, func(one *Silence) bool {
		if one.forgotten(now) {
			delete(s.versions, one.ID)
			return true
		}
		return false
	})
	known := make(map[string]*Silence, len(s.list))
	for i, one := range s.list {
		if len(s.list) != before {
			v := s.versions[one.ID]
			v.index = i
			s.versions[one.ID] = v
		}
		known[one.ID] = one
	}
	list := slices.Clone(s.list)
	s.mu.Unlock()

	changed := false
	if len(list) == 0 {
		return changed
	}
	for _, old := range s.silences.All() {
		if old.Period == nil || old.State(now) == silence.Expired {
			continue
		}
		if one := known[old.Period.Recurring]; one != nil && (one.Deleted || one.RevisedAt.After(old.Period.RevisedAt)) {
			_, err := s.silences.Expire(old.ID)
			changed = changed || err == nil
		}
	}
	for _, one := range list {
		start, end := one.Next(now)
		// Once a period is started, the next one is already visible.
		for i := 0; i < 2 && !start.IsZero() && start.Sub(now) <= ahead; i++ {
			changed = s.silences.Add(one.period(start, end)) || changed
			if start.After(now) {
				break
			}
			start, end = one.Next(end)
		}
	}
	return changed
}
