// Package noise finds the alerts that disturb people for little, and what to change in their
// rules.
package noise

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/history"
)

const (
	// Short is how long an alert lasts at most to be one that ends at once.
	Short = 5 * time.Minute
	// Old is how long an alert fires before it is one that nobody handles.
	Old = 7 * 24 * time.Hour

	// leastFrequent and leastShort are the numbers of alerts below which a rule is not noisy.
	leastFrequent = 5
	leastShort    = 3
	// most is the length of each list.
	most = 20
)

// Alert has what a period says of all the alerts of a name.
type Alert struct {
	// Name is the label alertname. It may be empty.
	Name string `json:"name"`
	// Count is how many started during the period.
	Count int `json:"count"`
	// Notified is how many of them at least one receiver was told of.
	Notified int `json:"notified"`
	// Short is how many of them lasted 5 minutes at most.
	Short int `json:"short"`
	// Median is how long half of those that are over lasted at most, in seconds.
	Median float64 `json:"median"`
	// Series is how many different alerts, by their labels, started during the period.
	Series int `json:"series"`
	// Worst is the one that started the most, if there are several.
	Worst *Series `json:"worst,omitempty"`
	// Firing is how many have been firing for 7 days or more.
	Firing int `json:"firing,omitempty"`
	// Since is when the oldest of them started.
	Since time.Time `json:"since,omitzero"`
	// Labels are those of the oldest of them.
	Labels map[string]string `json:"labels,omitempty"`
	// Rule tells whether this bealerted evaluates a rule with this name.
	Rule bool `json:"rule"`
	// Suggestions are what to change, the best first.
	Suggestions []Suggestion `json:"suggestions"`

	lengths, gaps []time.Duration
}

// Series is an alert with all its labels.
type Series struct {
	Labels map[string]string `json:"labels"`
	Count  int               `json:"count"`
}

// Report is what to look at first.
type Report struct {
	// From is the beginning of the period. It is later than what was asked if there are too
	// many alerts.
	From time.Time `json:"from"`
	// Partial tells that there are too many alerts to read the whole period.
	Partial bool `json:"partial"`
	// Total is how many alerts started during the period.
	Total int `json:"total"`
	// Frequent has the names that fire the most, Short those whose alerts mostly end at once,
	// and Old those that have been firing for a long time, whatever the period.
	Frequent []Alert `json:"frequent"`
	Short    []Alert `json:"short"`
	Old      []Alert `json:"old"`
}

// Reader keeps what the report needs of each alert.
type Reader struct {
	series map[model.Fingerprint]*series
}

type series struct {
	labels model.LabelSet
	past   []occurrence
}

type occurrence struct {
	start, end time.Time // The end is zero if it fires.
	notified   bool
}

// Add reads an alert, in any order.
func (r *Reader) Add(a history.Alert) {
	if r.series == nil {
		r.series = map[model.Fingerprint]*series{}
	}
	id := a.Labels.Fingerprint()
	one := r.series[id]
	if one == nil {
		one = &series{labels: a.Labels}
		r.series[id] = one
	}
	one.past = append(one.past, occurrence{a.StartsAt, a.EndsAt, len(a.Receivers) > 0})
}

// Keep the winning labels by reference until we know whether there is
// more than one series to compare.
type summary struct {
	Alert
	worstLabels model.LabelSet
	worstCount  int
}

// Report tells what the alerts that started from a time say. The rules give their settings by
// the name of their alerts.
func (r *Reader) Report(from, now time.Time, rules map[string][]Rule) Report {
	report := Report{From: from, Frequent: []Alert{}, Short: []Alert{}, Old: []Alert{}}
	names := map[string]*summary{}
	// The order decides which one is the worst if several are equal.
	for _, id := range slices.Sorted(maps.Keys(r.series)) {
		one := r.series[id]
		name := string(one.labels[model.AlertNameLabel])
		a := names[name]
		if a == nil {
			a = &summary{Alert: Alert{Name: name}}
			names[name] = a
		}
		a.add(one, from, now)
	}
	frequent := make([]*Alert, 0, most)
	short := make([]*Alert, 0, most)
	old := make([]*Alert, 0, most)
	for name, group := range names {
		a := &group.Alert
		report.Total += a.Count
		slices.Sort(a.lengths)
		if n := len(a.lengths); n > 0 {
			a.Median = a.lengths[(n-1)/2].Seconds()
		}
		a.Rule = len(rules[name]) > 0
		if a.Series > 1 {
			a.Worst = &Series{texts(group.worstLabels), group.worstCount}
		}
		if a.isFrequent() {
			frequent = rank(frequent, a, func(a, b *Alert) int { return cmp.Compare(b.Count, a.Count) })
		}
		if a.isShort() {
			short = rank(short, a, func(a, b *Alert) int { return cmp.Compare(b.Short, a.Short) })
		}
		if a.Firing > 0 {
			old = rank(old, a, func(a, b *Alert) int { return a.Since.Compare(b.Since) })
		}
	}
	// Format suggestions only for the visible rows.
	for _, a := range frequent {
		report.Frequent = append(report.Frequent, a.with(a.frequent(rules[a.Name])))
	}
	for _, a := range short {
		report.Short = append(report.Short, a.with(a.short(rules[a.Name])))
	}
	for _, a := range old {
		report.Old = append(report.Old, a.with(a.old()))
	}
	return report
}

// rank keeps only the best rows, breaking ties by name regardless of map order.
func rank(list []*Alert, candidate *Alert, order func(a, b *Alert) int) []*Alert {
	compare := func(a, b *Alert) int {
		if c := order(a, b); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	}
	if len(list) == most {
		if compare(candidate, list[most-1]) >= 0 {
			return list
		}
		list = list[:most-1]
	}
	i, _ := slices.BinarySearchFunc(list, candidate, compare)
	return slices.Insert(list, i, candidate)
}

func (a *summary) add(one *series, from, now time.Time) {
	slices.SortFunc(one.past, func(a, b occurrence) int { return a.start.Compare(b.start) })
	count := 0
	for i, o := range one.past {
		if o.end.IsZero() && now.Sub(o.start) >= Old {
			a.Firing++
			if a.Since.IsZero() || o.start.Before(a.Since) {
				a.Since, a.Labels = o.start, texts(one.labels)
			}
		}
		if o.start.Before(from) {
			continue
		}
		count++
		if o.notified {
			a.Notified++
		}
		if !o.end.IsZero() {
			length := o.end.Sub(o.start)
			a.lengths = append(a.lengths, length)
			if length <= Short {
				a.Short++
			}
		}
		if i > 0 && !one.past[i-1].end.IsZero() {
			a.gaps = append(a.gaps, o.start.Sub(one.past[i-1].end))
		}
	}
	if count == 0 {
		return
	}
	a.Count += count
	a.Series++
	if count > a.worstCount {
		a.worstLabels, a.worstCount = one.labels, count
	}
}

func (a *Alert) with(suggestions []Suggestion) Alert {
	one := *a
	one.Suggestions = suggestions
	one.lengths, one.gaps = nil, nil
	return one
}

func (a *Alert) isFrequent() bool { return a.Count >= leastFrequent }
func (a *Alert) isShort() bool    { return a.Short >= leastShort && 2*a.Short >= a.Count }

func texts(set model.LabelSet) map[string]string {
	all := make(map[string]string, len(set))
	for name, value := range set {
		all[string(name)] = string(value)
	}
	return all
}
