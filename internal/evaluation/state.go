package evaluation

import (
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/remotewrite"
)

// Names of the series that hold the state of the alerts, as in Prometheus and
// vmalert.
const (
	alertsSeries = "ALERTS"
	// Its value is when the alert became active, or zero once it has ended.
	stateSeries = "ALERTS_FOR_STATE"
)

// NeedsRestore tells whether the state of a previous run is still to be read. Only
// the rules with a duration need it: the others fire at once.
func (r *AlertingRule) NeedsRestore() bool { return r.toRestore && r.restored == nil }

// EnableRestore makes the rule wait for Restore.
func (r *AlertingRule) EnableRestore() { r.toRestore = r.rule.For > 0 }

// restoreQuery returns the expression that gives the state of a previous run, in
// PromQL and MetricsQL.
func (r *AlertingRule) restoreQuery() string {
	return fmt.Sprintf("last_over_time(%s{alertname=%q,alertgroup=%q}[1h])", stateSeries, r.rule.Alert, r.group)
}

// Restore gives the result of the query on the previous state. The next evaluation
// uses it: an alert that was active keeps its start.
func (r *AlertingRule) Restore(samples []datasource.Sample) {
	r.restored = map[string]restored{}
	for _, sample := range samples {
		labels := maps.Clone(sample.Labels)
		delete(labels, "__name__")
		if sample.Value > 0 {
			r.restored[labelsKey(labels)] = restored{labels: labels, activeAt: time.Unix(int64(sample.Value), 0)}
		}
	}
}

// FiredFunc returns when an alert started to fire in a previous run, if it is still
// firing. The labels are those of the alert, with the external ones.
type FiredFunc func(labels map[string]string) (time.Time, bool)

// previousFiring returns when an alert that was firing became active, at the latest. It
// must not wait again before it fires.
func (r *AlertingRule) previousFiring(labels map[string]string) (time.Time, bool) {
	if r.fired == nil || r.rule.For == 0 {
		return time.Time{}, false
	}
	at, ok := r.fired(r.withExternal(labels))
	return at.Add(-r.rule.For), ok
}

type restored struct {
	labels   map[string]string
	activeAt time.Time
}

// previousStart returns when an alert became active in a previous run.
func (r *AlertingRule) previousStart(labels map[string]string) (time.Time, bool) {
	if len(r.restored) == 0 || r.continued != nil && !r.continued[labelsKey(labels)] {
		return time.Time{}, false
	}
	previous, ok := r.restored[labelsKey(r.withExternal(labels))]
	return previous.activeAt, ok
}

// withExternal returns the labels of a series of the alert once it is written.
func (r *AlertingRule) withExternal(labels map[string]string) map[string]string {
	all := maps.Clone(labels)
	for name, value := range r.external.Labels {
		if _, ok := all[name]; !ok && value != "" {
			all[name] = value
		}
	}
	return all
}

// family are the rules with the same alert name, in groups with the same name: nothing in
// the series of the previous state tells which of them wrote it.
type family struct {
	mu      sync.Mutex
	members []*member
}

// member is what the family knows about a rule.
type member struct {
	rule *AlertingRule
	// evaluated tells that the alerts of the rule are known.
	evaluated bool
	// previous are the alerts of the previous state, until all the members are evaluated.
	previous map[string]restored
}

func newFamily(rules ...*AlertingRule) {
	f := &family{}
	for _, r := range rules {
		m := &member{rule: r}
		if r.family != nil {
			old := r.family.member(r)
			m.evaluated, m.previous = old.evaluated, old.previous
		}
		f.members = append(f.members, m)
	}
	for _, r := range rules {
		r.family = f
	}
}

func (f *family) member(r *AlertingRule) *member {
	for _, m := range f.members {
		if m.rule == r {
			return m
		}
	}
	return nil // Never, as a rule is in its family.
}

// endRestore is called once the alerts are up to date. When this is true for the whole
// family, the previous alerts that are not active anymore have ended, which must be written.
func (r *AlertingRule) endRestore() {
	f := r.family
	f.mu.Lock()
	defer f.mu.Unlock()
	self := f.member(r)
	self.evaluated = true
	if r.restored != nil {
		self.previous = r.restored
		r.toRestore, r.restored, r.continued = false, nil, nil
	}
	ended := map[string]restored{}
	for _, m := range f.members {
		if !m.evaluated {
			return
		}
		maps.Copy(ended, m.previous)
	}
	if len(ended) == 0 {
		return
	}
	for _, m := range f.members {
		m.previous = nil
		for _, alert := range m.rule.Alerts() {
			if alert.State != Resolved {
				delete(ended, labelsKey(m.rule.withExternal(alert.Labels)))
			}
		}
	}
	for _, previous := range ended {
		// Only the rule that had the alert may have some of its labels.
		if !slices.ContainsFunc(f.members, func(m *member) bool { return m.rule.wrote(previous.labels) }) {
			continue
		}
		labels := maps.Clone(previous.labels)
		labels["__name__"] = stateSeries
		r.written[labelsKey(labels)] = labels
	}
}

// wrote tells whether a previous state may come from this instance. Others may share the storage,
// with their own external labels: only they know whether their alerts have ended.
func (r *AlertingRule) wrote(labels map[string]string) bool {
	for name, value := range r.external.Labels {
		if _, own := r.labels[name]; !own && labels[name] != value {
			return false
		}
	}
	return true
}

// Series returns the state of the alerts, to be written at the given time. It must
// not be called during an evaluation.
func (r *AlertingRule) Series(at time.Time) []remotewrite.Series {
	var series []remotewrite.Series
	current := map[string]map[string]string{}
	add := func(labels map[string]string, value float64) {
		current[labelsKey(labels)] = labels
		series = append(series, remotewrite.Series{Labels: labels, Samples: []remotewrite.Sample{{Time: at, Value: value}}})
	}
	for _, alert := range r.Alerts() {
		if alert.State == Resolved {
			continue
		}
		labels := r.withExternal(alert.Labels)
		labels["__name__"], labels["alertstate"] = alertsSeries, string(alert.State)
		add(labels, 1)
		if r.toRestore {
			// It would hide the previous state.
			continue
		}
		labels = r.withExternal(alert.Labels)
		labels["__name__"] = stateSeries
		add(labels, float64(alert.ActiveAt.Unix()))
	}
	for key, labels := range r.written {
		if _, ok := current[key]; ok {
			continue
		}
		var samples []remotewrite.Sample
		end := at
		if labels["__name__"] == stateSeries {
			// last_over_time ignores the end of a series: the value tells it.
			samples = append(samples, remotewrite.Sample{Time: at})
			end = at.Add(time.Millisecond)
		}
		series = append(series, remotewrite.Series{Labels: labels, Samples: append(samples, remotewrite.Sample{Time: end, Value: remotewrite.Stale})})
	}
	r.written, r.writtenAt = current, at
	return series
}
