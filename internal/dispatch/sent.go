package dispatch

import (
	"encoding/binary"
	"encoding/hex"
	"maps"
	"slices"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"
)

// Reason tells why a notification is due. The texts are those of Alertmanager, which the
// templates can use. It is empty if there is nothing to notify.
type Reason string

// Reasons of the notifications.
const (
	FirstNotification Reason = "first notification"
	NewAlerts         Reason = "new alerts added"
	SomeResolved      Reason = "some alerts resolved"
	AllResolved       Reason = "all alerts resolved"
	Repeat            Reason = "repeat interval elapsed"
	// The next ones are only in bealerted.
	StabilityChanged Reason = "unstable alerts changed"
	LimitReached     Reason = "limit of messages reached"
)

// sentID identifies the notifications of a channel about a group.
type sentID struct {
	group, receiver, channel string
	index                    int
}

type fingerprints map[model.Fingerprint]struct{}

func (f fingerprints) includes(other fingerprints) bool {
	for fingerprint := range other {
		if _, exists := f[fingerprint]; !exists {
			return false
		}
	}
	return true
}

// sentState is the content of a notification.
type sentState struct {
	at, expires      time.Time
	firing, resolved fingerprints
	// unstable are those of the firing ones that are unstable.
	unstable fingerprints
	memory   map[string]string
	// claimed is the last time in the future that another instance or a file gave: it may give it again.
	claimed time.Time
	// version is the number of the change that brought this state.
	version uint64
}

func newSentState(alerts []*alert.Alert, unstable fingerprints, now time.Time, lifetime time.Duration) sentState {
	s := sentState{at: now, expires: now.Add(lifetime), firing: fingerprints{}, resolved: fingerprints{}, unstable: fingerprints{}}
	for _, a := range alerts {
		if a.EndsAt.IsZero() {
			s.firing[a.Fingerprint()] = struct{}{}
			if _, exists := unstable[a.Fingerprint()]; exists {
				s.unstable[a.Fingerprint()] = struct{}{}
			}
		} else {
			s.resolved[a.Fingerprint()] = struct{}{}
		}
	}
	return s
}

// sentLog has the last notification of each channel about each group. Without firing
// alerts, it only tells the other instances of the cluster that the end was notified.
type sentLog map[sentID]sentState

// reason compares the state of a group with what the channel knows.
func (l sentLog) reason(id sentID, state sentState, sendResolved bool, repeat time.Duration) Reason {
	last, exists := l[id]
	switch {
	case state.firing == nil:
		return "" // All the alerts are muted.
	case !exists || !state.at.Before(last.expires) || len(last.firing) == 0:
		if len(state.firing) > 0 {
			return FirstNotification
		}
		return ""
	case !last.firing.includes(state.firing):
		return NewAlerts
	case len(state.firing) == 0:
		return AllResolved
	case !last.unstable.includes(state.unstable) || state.calmer(last):
		return StabilityChanged
	case sendResolved && !last.resolved.includes(state.resolved):
		return SomeResolved
	case state.at.Sub(last.at) >= repeat, inAdvance(last.at, state.at):
		return Repeat
	}
	return ""
}

// inAdvance tells that a time comes from a clock that was wrong: nothing must wait until then. The clocks
// of a cluster may be a little different.
func inAdvance(at, now time.Time) bool { return at.Sub(now) > 10*time.Minute }

// calmer tells whether an alert that was unstable still fires, but is stable now.
func (s sentState) calmer(last sentState) bool {
	for fingerprint := range last.unstable {
		_, fires := s.firing[fingerprint]
		if _, unstable := s.unstable[fingerprint]; fires && !unstable {
			return true
		}
	}
	return false
}

// only keeps what a channel knows of a state. A receiver that is not needed is only told that all of it is over,
// whatever the other alerts are.
func (s sentState) only(known fingerprints) sentState {
	limited := func(all fingerprints) fingerprints {
		if all == nil {
			return nil // All the alerts are muted.
		}
		kept := fingerprints{}
		for fingerprint := range known {
			if _, exists := all[fingerprint]; exists {
				kept[fingerprint] = struct{}{}
			}
		}
		return kept
	}
	s.firing, s.resolved, s.unstable = limited(s.firing), limited(s.resolved), limited(s.unstable)
	if len(s.firing) == 0 && len(s.resolved) == 0 {
		s.firing = nil
	}
	return s
}

// await adds to a state the alerts already notified that are waiting for news: they are still
// firing for the channel. It tells whether the state can be notified: without another firing
// alert, the notification would tell that everything is over.
func (l sentLog) await(id sentID, state sentState, waiting fingerprints) (sentState, bool) {
	last, exists := l[id]
	if len(waiting) == 0 || !exists || !state.at.Before(last.expires) {
		return state, true
	}
	firing, unstable := maps.Clone(state.firing), maps.Clone(state.unstable)
	for fingerprint := range last.firing {
		if _, waits := waiting[fingerprint]; waits {
			firing[fingerprint] = struct{}{}
			if _, exists := last.unstable[fingerprint]; exists {
				unstable[fingerprint] = struct{}{}
			}
		}
	}
	if len(state.firing) == 0 && len(firing) > 0 {
		return state, false
	}
	state.firing, state.unstable = firing, unstable
	return state, true
}

// clean forgets the notifications that expired.
func (l sentLog) clean(now time.Time) {
	maps.DeleteFunc(l, func(_ sentID, s sentState) bool { return !now.Before(s.expires) })
}

func (l sentLog) record(id sentID, state sentState, memory map[string]string, version uint64) {
	last, exists := l[id]
	if exists && !state.at.After(last.at) && !inAdvance(last.at, state.at) {
		state.at = last.at.Add(time.Nanosecond) // The clock of another instance is in advance.
	}
	state.memory, state.claimed, state.version = nil, last.claimed, version
	if len(state.firing) > 0 {
		state.memory = memory
	}
	l[id] = state
}

// mergeSent takes the notifications of another instance that are newer. It tells whether there
// are some.
func (d *Dispatcher) mergeSent(list []Sent, now time.Time, version uint64) bool {
	// Keep only the last entry per channel and group, as in the stored log.
	pending := map[sentID]*Sent{}
	if len(d.sent) == 0 {
		pending = make(map[sentID]*Sent, len(list))
	}
	claimed := map[sentID]time.Time{}
	for i := range list {
		s := &list[i]
		id := sentID{s.Group, s.Receiver, s.Channel, s.Index}
		last, exists := d.sent[id]
		if before, known := claimed[id]; known {
			last.claimed = before
		}
		if s.At.Equal(last.claimed) || inAdvance(s.At, now) && s.At.Before(last.claimed) {
			continue // It is already known, with another time.
		}
		if inAdvance(s.At, now) {
			claimed[id] = s.At
			corrected := *s
			corrected.At, corrected.ExpiresAt = now, now.Add(s.ExpiresAt.Sub(s.At))
			s = &corrected
		}
		if now.Before(s.ExpiresAt) && (!exists || s.At.After(last.at) || inAdvance(last.at, now)) {
			pending[id] = s
		} else {
			delete(pending, id)
		}
	}
	if d.sent == nil {
		d.sent = make(sentLog, len(pending))
	}
	for id, s := range pending {
		firing := importFingerprints(s.Firing)
		at, future := claimed[id]
		if !future {
			at = d.sent[id].claimed
		}
		for fingerprint := range d.sent[id].firing {
			_, fires := firing[fingerprint]
			if _, restored := d.restored[fingerprint]; restored && !fires {
				d.over[fingerprint] = struct{}{}
			}
		}
		d.sent[id] = sentState{
			at: s.At, expires: s.ExpiresAt,
			firing: firing, resolved: importFingerprints(s.Resolved),
			unstable: importFingerprints(s.Unstable), memory: s.Memory, claimed: at, version: version,
		}
	}
	return len(pending) > 0
}

// endedElsewhere tells whether the cluster told the end of an alert that fires in this state, to any channel.
func (d *Dispatcher) endedElsewhere(state sentState) bool {
	for fingerprint := range d.over {
		if _, fires := state.firing[fingerprint]; fires {
			return true
		}
	}
	return false
}

// Sent is what a channel knows about a group, in a form that can be stored.
type Sent struct {
	Group     string    `json:"group"`
	Receiver  string    `json:"receiver"`
	Channel   string    `json:"channel"`
	Index     int       `json:"index"`
	At        time.Time `json:"at"`
	ExpiresAt time.Time `json:"expiresAt"`
	// Firing and Resolved are the fingerprints of the alerts of the last notification.
	Firing   []string `json:"firing"`
	Resolved []string `json:"resolved,omitempty"`
	// Unstable are those of the firing ones that are unstable.
	Unstable []string          `json:"unstable,omitempty"`
	Memory   map[string]string `json:"memory,omitempty"`
}

// export returns the notifications more recent than a version.
func (l sentLog) export(now time.Time, version uint64) []Sent {
	list := make([]Sent, 0, len(l))
	for id, s := range l {
		if now.Before(s.expires) && s.version > version {
			list = append(list, Sent{
				Group: id.group, Receiver: id.receiver, Channel: id.channel, Index: id.index,
				At: s.at.Round(0), ExpiresAt: s.expires.Round(0), Firing: s.firing.export(), Resolved: s.resolved.export(), Unstable: s.unstable.export(), Memory: s.memory,
			})
		}
	}
	return list
}

func (f fingerprints) export() []string {
	list := make([]string, 0, len(f))
	for fingerprint := range f {
		// Match model.Fingerprint.String's 16 lowercase hex digits.
		var raw [8]byte
		binary.BigEndian.PutUint64(raw[:], uint64(fingerprint))
		list = append(list, hex.EncodeToString(raw[:]))
	}
	slices.Sort(list)
	return list
}

func importFingerprints(list []string) fingerprints {
	f := make(fingerprints, len(list))
	for _, text := range list {
		// An invalid one is an alert that is not known: at worst, it is notified again.
		if fingerprint, err := model.ParseFingerprint(text); err == nil {
			f[fingerprint] = struct{}{}
		}
	}
	return f
}
