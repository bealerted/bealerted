package notify

import (
	"cmp"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/relabel"
)

// labeled is an alert with its new labels.
type labeled struct {
	// original identifies the alert, whatever its new labels.
	original string
	// tenant identifies the headers: Alertmanager does not merge alerts that have others.
	tenant string
	Alert
}

// merged follows the alerts that relabeling makes identical, for example once the name of
// a replica is removed. They are a single alert for those that receive them, so its end
// must wait for the last one.
type merged struct {
	mu sync.Mutex
	// firing has, for the labels of each alert sent, when each original one expires.
	firing  map[string]map[string]time.Time
	cleaned time.Time
}

// add returns the alerts to send, one for each set of labels.
func (m *merged) add(alerts []labeled) []labeled {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.firing == nil {
		m.firing = map[string]map[string]time.Time{}
	}
	if now.Sub(m.cleaned).Abs() > time.Minute {
		for key := range m.firing {
			m.clean(key, now)
		}
		m.cleaned = now
	}

	// Keep only the preferred index for each group. All originals still
	// contribute to the expiry tracking below.
	groups := map[string]int{}
	for i, alert := range alerts {
		key := alert.tenant + relabel.Key(alert.Labels)
		if previous, ok := groups[key]; !ok || preferred(alert, alerts[previous], now) {
			groups[key] = i
		}
		if alert.EndsAt.After(now) {
			if m.firing[key] == nil {
				m.firing[key] = map[string]time.Time{}
			}
			m.firing[key][alert.original] = alert.EndsAt
		} else {
			delete(m.firing[key], alert.original)
		}
	}
	list := make([]labeled, 0, len(groups))
	for key, i := range groups {
		m.clean(key, now)
		first := alerts[i]
		if first.EndsAt.After(now) || len(m.firing[key]) == 0 {
			list = append(list, first)
		}
	}
	return list
}

// Prefer a firing alert and keep the representative stable across batches.
func preferred(a, b labeled, now time.Time) bool {
	if active := a.EndsAt.After(now); active != b.EndsAt.After(now) {
		return active
	}
	return cmp.Or(a.StartsAt.Compare(b.StartsAt), b.EndsAt.Compare(a.EndsAt), cmp.Compare(a.original, b.original)) < 0
}

// clean forgets the alerts without news.
func (m *merged) clean(key string, now time.Time) {
	for original, expires := range m.firing[key] {
		if !expires.After(now) {
			delete(m.firing[key], original)
		}
	}
	if len(m.firing[key]) == 0 {
		delete(m.firing, key)
	}
}

func (m *merged) adopt(old *merged) {
	old.mu.Lock()
	firing := old.firing
	old.firing = nil
	old.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.firing == nil {
		m.firing = firing
	}
}
