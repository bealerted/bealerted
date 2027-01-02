// Package unstable finds the alerts that start again and again, so that people get one message about
// them instead of one each time.
package unstable

import (
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"
)

const (
	// cleanInterval is how often the alerts that are over for long are forgotten.
	cleanInterval = time.Minute
	// maxAdvance is the difference that the clocks of a cluster may have.
	maxAdvance = 10 * time.Minute
	// MaxStarts limits the memory of an alert that starts all the time.
	MaxStarts = 1000
)

// Settings tell when an alert is unstable.
type Settings struct {
	// Starts is how many times it starts in the duration Within. Zero disables all this.
	Starts int
	Within time.Duration
	// Calm is how long it must neither start nor end to be stable again.
	Calm time.Duration
}

// Default settings.
var Default = Settings{Starts: 5, Within: time.Hour, Calm: 30 * time.Minute}

// Tracker remembers when the alerts started.
type Tracker struct {
	mu       sync.Mutex
	settings Settings
	alerts   map[model.Fingerprint]*entry
	cleaned  time.Time
	// changes counts those of the unstable alerts.
	changes uint64
}

type entry struct {
	labels model.LabelSet
	// starts are the recent ones, the oldest first.
	starts []time.Time
	// changedAt is the last start or end that was received, and endsAt the end of the alert, which
	// comes without news if its source is lost.
	changedAt, endsAt time.Time
	// since is when it became unstable, or zero. It remains until the next news, even if it is calm.
	since time.Time
	// unknown tells that another instance gave it, without telling whether it fires.
	unknown bool
	// version is the number of the change that brought this state.
	version uint64
}

// New returns a tracker without alerts.
func New(s Settings) *Tracker {
	return &Tracker{settings: s, alerts: map[model.Fingerprint]*entry{}}
}

// Update replaces the settings. The alerts that are already unstable remain so until they are calm.
func (t *Tracker) Update(s Settings) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.settings = s
	if s.Starts == 0 {
		clear(t.alerts)
	}
}

func (e *entry) ended(now time.Time) bool { return !e.endsAt.IsZero() && !e.endsAt.After(now) }

// calmAt is when the alert is stable again if nothing changes.
func (e *entry) calmAt(now time.Time, calm time.Duration) time.Time {
	last := e.changedAt
	if e.ended(now) && e.endsAt.After(last) {
		last = e.endsAt
	}
	return last.Add(calm)
}

func (t *Tracker) unstable(e *entry, now time.Time) bool {
	return e != nil && !e.since.IsZero() && now.Before(e.calmAt(now, t.settings.Calm))
}

// Add receives the new state of alerts. It tells whether there is something new about the unstable
// ones, for the other instances.
func (t *Tracker) Add(alerts []*alert.Alert) bool {
	now := time.Now().Round(0)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.settings.Starts == 0 {
		return false
	}
	t.clean(now)
	before := t.changes
	for _, a := range alerts {
		e, ends := t.alerts[a.Fingerprint()], a.ResolvedAt(now)
		if e == nil {
			if ends {
				continue
			}
			e = &entry{labels: a.Labels, endsAt: now}
			t.alerts[a.Fingerprint()] = e
		}
		if !e.since.IsZero() && !t.unstable(e, now) {
			e.since, e.starts = time.Time{}, nil // It is stable again.
		}
		wasOver := e.ended(now)
		if e.unknown { // The instance that gave it knows whether it fired.
			e.unknown, wasOver = false, ends
		}
		e.endsAt = a.EndsAt
		if ends == wasOver {
			continue
		}
		e.changedAt = now
		if !ends {
			e.starts = append(t.recent(e, now), now)
			if len(e.starts) > MaxStarts {
				e.starts = e.starts[1:]
			}
			if e.since.IsZero() && len(e.starts) >= t.settings.Starts {
				e.since = now
			}
		}
		if !e.since.IsZero() {
			t.changes++
			e.version = t.changes
		}
	}
	return t.changes != before
}

// recent returns the starts that still count.
func (t *Tracker) recent(e *entry, now time.Time) []time.Time {
	limit := now.Add(-t.settings.Within)
	i := slices.IndexFunc(e.starts, func(at time.Time) bool { return at.After(limit) })
	if i < 0 {
		return nil
	}
	return e.starts[i:]
}

// clean forgets the alerts that are over and that cannot be unstable anymore.
func (t *Tracker) clean(now time.Time) {
	if now.Sub(t.cleaned).Abs() < cleanInterval {
		return
	}
	t.cleaned = now
	for id, e := range t.alerts {
		if e.changedAt.Sub(now) > maxAdvance { // The clock went back: these times would hold the alert until they come.
			e.changedAt, e.starts = now, slices.DeleteFunc(slices.Clone(e.starts), now.Before)
			if e.since.After(now) {
				e.since = now
			}
		}
		if e.ended(now) && !t.unstable(e, now) && len(t.recent(e, now)) == 0 {
			delete(t.alerts, id)
		}
	}
}

// Explain tells why an alert is unstable, or returns nothing if it is not.
func (t *Tracker) Explain(id model.Fingerprint) string {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	e := t.alerts[id]
	if !t.unstable(e, now) {
		return ""
	}
	times := fmt.Sprintf("%d times in %s", len(t.recent(e, now)), model.Duration(t.settings.Within))
	if len(t.recent(e, now)) < 2 {
		times = "again and again" // Another instance saw it, or it is almost calm.
	}
	return fmt.Sprintf("This alert started %s. Its next starts and ends are not notified until nothing changes for %s.", times, model.Duration(t.settings.Calm))
}

// Alert is an unstable alert.
type Alert struct {
	Labels model.LabelSet `json:"labels"`
	Firing bool           `json:"firing"`
	// Starts is how many times it started in the period of the settings.
	Starts int       `json:"starts"`
	Since  time.Time `json:"since"`
	// ChangedAt is its last start or end, and CalmAt when it is stable if nothing else changes.
	ChangedAt time.Time `json:"changedAt"`
	CalmAt    time.Time `json:"calmAt"`
}

// Count returns the number of unstable alerts without preparing the list.
func (t *Tracker) Count() int {
	now := time.Now().Round(0)
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, e := range t.alerts {
		if t.unstable(e, now) {
			n++
		}
	}
	return n
}

// List returns the unstable alerts, the most recent first, and the settings.
func (t *Tracker) List() ([]Alert, Settings) {
	now := time.Now().Round(0)
	t.mu.Lock()
	settings := t.settings
	list := []Alert{}
	for _, e := range t.alerts {
		if t.unstable(e, now) {
			calm := e.calmAt(now, t.settings.Calm)
			list = append(list, Alert{e.labels, !e.ended(now), len(t.recent(e, now)), e.since, calm.Add(-t.settings.Calm), calm})
		}
	}
	t.mu.Unlock()
	if len(list) < 2 {
		return list, settings
	}
	order := &alertOrder{alerts: list}
	sort.Sort(order)
	// Only simultaneous starts need the formatted label set as a tie-breaker.
	for i := 0; i < len(list); {
		j := i + 1
		for j < len(list) && list[j].Since.Equal(list[i].Since) {
			j++
		}
		if j-i > 1 {
			order.alerts = list[i:j]
			order.keys = slices.Grow(order.keys[:0], j-i)
			for _, a := range order.alerts {
				order.keys = append(order.keys, a.Labels.String())
			}
			sort.Sort(order)
		}
		i = j
	}
	return list, settings
}

// Sort the alerts in place by start time, then each tied group by its
// formatted labels. Only the keys need extra space, reused between groups.
type alertOrder struct {
	alerts []Alert
	keys   []string
}

func (o *alertOrder) Len() int { return len(o.alerts) }

func (o *alertOrder) Less(i, j int) bool {
	if o.keys == nil {
		return o.alerts[i].Since.After(o.alerts[j].Since)
	}
	return o.keys[i] < o.keys[j]
}

func (o *alertOrder) Swap(i, j int) {
	o.alerts[i], o.alerts[j] = o.alerts[j], o.alerts[i]
	if o.keys != nil {
		o.keys[i], o.keys[j] = o.keys[j], o.keys[i]
	}
}

// Saved is what a restart must not lose, and what the instances of a cluster share.
type Saved struct {
	Labels    model.LabelSet `json:"labels"`
	Starts    []time.Time    `json:"starts"`
	ChangedAt time.Time      `json:"changedAt"`
	Since     time.Time      `json:"since,omitzero"`
}

func (t *Tracker) export(now time.Time, keep func(e *entry) bool) []Saved {
	var list []Saved
	for _, e := range t.alerts {
		if keep(e) {
			list = append(list, Saved{e.labels, slices.Clone(t.recent(e, now)), e.calmAt(now, 0), e.since})
		}
	}
	return list
}

// Save returns the alerts that are unstable, or that may become so.
func (t *Tracker) Save() []Saved {
	now := time.Now().Round(0)
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.export(now, func(e *entry) bool { return t.unstable(e, now) || len(t.recent(e, now)) > 1 })
}

// Restore remembers what a previous run knew. The alerts are those that it had: their next news is
// not a start.
func (t *Tracker) Restore(saved []Saved, alerts []*alert.Alert) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.settings.Starts == 0 {
		return
	}
	now := time.Now().Round(0)
	for _, s := range saved {
		if s.ChangedAt.After(now) { // The clock was in advance: these times would hold the alert until they come.
			s.ChangedAt, s.Starts = now, slices.DeleteFunc(slices.Clone(s.Starts), now.Before)
			if s.Since.After(now) {
				s.Since = now
			}
		}
		if len(s.Labels) > 0 {
			t.alerts[s.Labels.Fingerprint()] = &entry{labels: s.Labels, starts: s.Starts, changedAt: s.ChangedAt, endsAt: s.ChangedAt, since: s.Since}
		}
	}
	for _, a := range alerts {
		e := t.alerts[a.Fingerprint()]
		if e == nil {
			e = &entry{labels: a.Labels, changedAt: a.StartsAt}
			t.alerts[a.Fingerprint()] = e
		}
		e.endsAt = a.EndsAt
	}
	t.changes++
	for _, e := range t.alerts {
		if !e.since.IsZero() {
			e.version = t.changes
		}
	}
}

// Since returns the unstable alerts that changed after a number of changes, and the current number.
func (t *Tracker) Since(changes uint64) ([]Saved, uint64) {
	now := time.Now().Round(0)
	t.mu.Lock()
	defer t.mu.Unlock()
	if changes == t.changes {
		return nil, t.changes
	}
	return t.export(now, func(e *entry) bool { return e.version > changes && t.unstable(e, now) }), t.changes
}

// Merge learns the unstable alerts of another instance: all of them must agree, otherwise one would
// notify what another one holds. It tells whether something is new.
func (t *Tracker) Merge(list []Saved) bool {
	now := time.Now().Round(0)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.settings.Starts == 0 {
		return false
	}
	merged := false
	for _, s := range list {
		// The clock of the other instance may be in advance, but not for hours.
		if s.Since.IsZero() || len(s.Labels) == 0 || !now.Before(s.ChangedAt.Add(t.settings.Calm)) || s.ChangedAt.Sub(now) > t.settings.Calm {
			continue
		}
		id := s.Labels.Fingerprint()
		e := t.alerts[id]
		if e == nil {
			e = &entry{labels: s.Labels, endsAt: s.ChangedAt, unknown: true}
			t.alerts[id] = e
		}
		if t.unstable(e, now) && !s.ChangedAt.After(e.calmAt(now, 0)) {
			continue
		}
		if !t.unstable(e, now) {
			e.since = s.Since
		}
		if len(s.Starts) > len(t.recent(e, now)) {
			e.starts = s.Starts
		}
		if s.ChangedAt.After(e.changedAt) {
			e.changedAt = s.ChangedAt
		}
		t.changes++
		e.version = t.changes
		merged = true
	}
	return merged
}
