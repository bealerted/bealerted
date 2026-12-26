package simulate

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/inhibit"
)

// Alert is an alert to compare. An alert without an end still fires.
type Alert struct {
	Labels   model.LabelSet
	StartsAt time.Time
	EndsAt   time.Time
}

// Side is what a configuration does with an alert.
type Side struct {
	// Receivers are those that get a notification.
	Receivers []string `json:"receivers"`
	// InhibitedBy mutes the alert, if it is not nil.
	InhibitedBy model.LabelSet `json:"inhibitedBy,omitempty"`
	// MutedBy has the time intervals that mute some of its routes.
	MutedBy []string `json:"mutedBy,omitempty"`
}

// Change is an alert that does not go to the same receivers.
type Change struct {
	Labels model.LabelSet `json:"labels"`
	// At is the time for which the change was found, the first one if there are several.
	At time.Time `json:"at"`
	// Count is how many times this alert is in the list with this change.
	Count int  `json:"count"`
	Old   Side `json:"old"`
	New   Side `json:"new"`
}

// String tells who was notified, and who would be.
func (c Change) String() string { return c.Old.String() + " -> " + c.New.String() }

// Channels are those of a receiver that both configurations have, when they are not the same.
type Channels struct {
	Receiver string   `json:"receiver"`
	Old      []string `json:"old"`
	New      []string `json:"new"`
}

// Comparison is the difference between two configurations.
type Comparison struct {
	// Compared is the number of alerts.
	Compared int `json:"compared"`
	// Changes are in the order of the receivers, then of the labels.
	Changes []Change `json:"changes"`
	// Channels only tells about their kinds and their number, not about their settings.
	Channels []Channels `json:"channels"`
	// Inhibition tells whether the inhibition rules were used.
	Inhibition bool `json:"inhibition"`
}

// Comparer finds the alerts that would go to other receivers.
type Comparer struct {
	old, new   *alertmanager.Config
	inhibitors [2]*inhibit.Inhibitor
	compared   int
	changes    map[string]*Change
}

// NewComparer compares two configurations. The alerts of together, which may be nil, fire at the
// same time: they can inhibit those that are compared.
func NewComparer(before, after *alertmanager.Config, together []Alert) *Comparer {
	c := &Comparer{old: before, new: after, changes: map[string]*Change{}}
	if together == nil {
		return c
	}
	now := time.Now()
	list := make([]*alert.Alert, len(together))
	for i, a := range together {
		list[i] = alert.New(model.Alert{Labels: a.Labels, StartsAt: a.StartsAt, EndsAt: a.EndsAt}, now, false)
	}
	for i, config := range []*alertmanager.Config{before, after} {
		c.inhibitors[i] = inhibit.New(config.InhibitRules)
		c.inhibitors[i].Add(list)
	}
	return c
}

// Add compares an alert at some time.
func (c *Comparer) Add(set model.LabelSet, at time.Time) {
	c.compared++
	before, after := side(c.old, c.inhibitors[0], set, at), side(c.new, c.inhibitors[1], set, at)
	if slices.Equal(before.Receivers, after.Receivers) {
		return
	}
	key := strings.Join([]string{set.String(), before.key(), after.key()}, "\x00")
	if known := c.changes[key]; known != nil {
		if known.Count++; at.Before(known.At) {
			known.At = at
		}
		return
	}
	c.changes[key] = &Change{Labels: set, At: at, Count: 1, Old: before, New: after}
}

func side(c *alertmanager.Config, inhibitor *inhibit.Inhibitor, set model.LabelSet, at time.Time) Side {
	result := Run(c, set, at)
	var one Side
	if inhibitor != nil {
		if source := inhibitor.Source(set, at); source != nil {
			one.InhibitedBy = source.Labels
			result.Mute(nil, []model.LabelSet{source.Labels})
		}
	}
	// The order of the routes does not change who is told.
	one.Receivers = result.Notified
	slices.Sort(one.Receivers)
	for _, r := range result.Routes {
		one.MutedBy = append(one.MutedBy, r.MutedBy...)
	}
	slices.Sort(one.MutedBy)
	one.MutedBy = slices.Compact(one.MutedBy)
	return one
}

func (s Side) key() string { return strings.Join(s.Receivers, "\x01") }

// String names the receivers, or tells why there is none.
func (s Side) String() string {
	switch {
	case len(s.Receivers) > 0:
		return strings.Join(s.Receivers, ", ")
	case s.InhibitedBy != nil:
		return "nobody (inhibited)"
	case len(s.MutedBy) > 0:
		return "nobody (muted by the time interval " + strings.Join(s.MutedBy, ", ") + ")"
	}
	return "nobody"
}

// Result returns the differences.
func (c *Comparer) Result() Comparison {
	result := Comparison{Compared: c.compared, Changes: []Change{}, Channels: []Channels{}, Inhibition: c.inhibitors[0] != nil}
	for _, one := range slices.Collect(maps.Values(c.changes)) {
		result.Changes = append(result.Changes, *one)
	}
	slices.SortFunc(result.Changes, func(a, b Change) int {
		return cmp.Or(slices.Compare(a.Old.Receivers, b.Old.Receivers), slices.Compare(a.New.Receivers, b.New.Receivers), strings.Compare(a.String(), b.String()), strings.Compare(a.Labels.String(), b.Labels.String()))
	})
	for _, before := range c.old.Receivers {
		if !slices.ContainsFunc(c.new.Receivers, func(r alertmanager.Receiver) bool { return r.Name == before.Name }) {
			continue
		}
		one := Channels{Receiver: before.Name, Old: channels(before), New: channels(c.new.Receiver(before.Name))}
		if !slices.Equal(one.Old, one.New) {
			result.Channels = append(result.Channels, one)
		}
	}
	return result
}

func channels(r alertmanager.Receiver) []string {
	all := []string{}
	for _, channel := range r.Channels() {
		all = append(all, channel.String())
	}
	return all
}
