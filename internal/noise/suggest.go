package noise

import (
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/common/model"
)

// Kind is what a suggestion is about.
type Kind string

// The kinds of suggestions.
const (
	// LongerFor is a longer time before the alert fires.
	LongerFor Kind = "longer_for"
	// LongerKeep is a longer time before the alert ends.
	LongerKeep Kind = "longer_keep_firing_for"
	// OneSeries is to look at the alert that causes most of the noise.
	OneSeries Kind = "one_series"
	// ManySeries is one alert for many.
	ManySeries Kind = "many_series"
	// Expression is another threshold, or no rule at all.
	Expression Kind = "expression"
	// Handle is to do something about an alert that remains.
	Handle Kind = "handle"
)

// Suggestion is something to change.
type Suggestion struct {
	Kind Kind   `json:"kind"`
	Text string `json:"text"`
	// Longer is how much longer a time should be, in seconds.
	Longer float64 `json:"longer,omitempty"`
	// Avoided is how many alerts of the period would not have started with it.
	Avoided int `json:"avoided,omitempty"`
}

// Rule has the settings of an alerting rule.
type Rule struct{ For, KeepFiringFor time.Duration }

// manySeries is how many different alerts of a rule are better as one.
const manySeries = 10

var (
	longerFor  = []time.Duration{time.Minute, 2 * time.Minute, Short, 10 * time.Minute, 15 * time.Minute}
	longerKeep = []time.Duration{5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute}
)

// choose returns the shortest time that covers most of the values, or the one that covers
// the most. It covers none if this is less than half of the alerts.
func choose(times, values []time.Duration, count int) (time.Duration, int) {
	covered := func(t time.Duration) (n int) {
		for _, v := range values {
			if v <= t {
				n++
			}
		}
		return n
	}
	best, avoided := time.Duration(0), 0
	for _, t := range times {
		if n := covered(t); n > avoided {
			best, avoided = t, n
		}
		if 5*avoided >= 4*count {
			break
		}
	}
	if 2*avoided < count {
		return 0, 0
	}
	return best, avoided
}

func (a *Alert) frequent(rules []Rule) []Suggestion {
	list := a.longer(rules)
	// It has at least half of the alerts, and clearly more than its share.
	if a.Worst != nil && 2*a.Worst.Count >= a.Count && 2*a.Worst.Count*a.Series >= 3*a.Count && a.Worst.Count >= leastFrequent {
		list = append(list, Suggestion{Kind: OneSeries, Text: fmt.Sprintf("%d of the %d come from the same labels: look at what is different there before you change the rule.", a.Worst.Count, a.Count)})
	}
	if a.Series >= manySeries {
		list = append(list, Suggestion{Kind: ManySeries, Text: fmt.Sprintf("%d different alerts have this name: fire one alert when too many of them have the problem, or group them in one notification with group_by.", a.Series)})
	}
	if len(list) == 0 {
		list = append(list, expression)
	}
	return list
}

func (a *Alert) short(rules []Rule) []Suggestion {
	if list := a.longer(rules); len(list) > 0 {
		return list
	}
	return []Suggestion{expression}
}

var expression = Suggestion{Kind: Expression, Text: "Change the threshold, or measure over a longer time. If nobody does anything when it fires, remove the rule."}

func (a *Alert) old() []Suggestion {
	text := "Fix the problem, or change the rule if this state is normal. If it must wait, create a silence that says why."
	if a.Firing > 1 {
		text = fmt.Sprintf("%d alerts have been firing for more than 7 days. ", a.Firing) + text
	}
	return []Suggestion{{Kind: Handle, Text: text}}
}

// longer suggests other times for the rule. They are computed from the alerts of the period: one
// that lasted 3 minutes does not fire if it must wait 3 minutes more, and one that starts again
// after 3 minutes never ended if it is kept 3 minutes more.
func (a *Alert) longer(rules []Rule) []Suggestion {
	var list []Suggestion
	// With keep_firing_for, an alert lasts longer than its problem: nothing says how long it was.
	if !slices.ContainsFunc(rules, func(r Rule) bool { return r.KeepFiringFor > 0 }) {
		if t, n := choose(longerFor, a.lengths, a.Count); n >= leastShort {
			effect := fmt.Sprintf("none of the %d alerts would have fired", n)
			if n < a.Count {
				effect = fmt.Sprintf("%d of the %d alerts would not have fired", n, a.Count)
			}
			list = append(list, Suggestion{LongerFor, fmt.Sprintf("Make “for” %s longer%s: %s. A real problem would be known %[1]s later.",
				short(t), now(rules, func(r Rule) time.Duration { return r.For }), effect), t.Seconds(), n})
		}
	}
	if t, n := choose(longerKeep, a.gaps, a.Count); n >= leastShort {
		list = append(list, Suggestion{LongerKeep, fmt.Sprintf("Make “keep_firing_for” %s longer%s: %d of the %d alerts started soon after the end of the previous one, and would not have been new alerts.",
			short(t), now(rules, func(r Rule) time.Duration { return r.KeepFiringFor }), n, a.Count), t.Seconds(), n})
	}
	return list
}

// now tells the current value, if all the rules have the same.
func now(rules []Rule, value func(Rule) time.Duration) string {
	if len(rules) == 0 || slices.ContainsFunc(rules, func(r Rule) bool { return value(r) != value(rules[0]) }) {
		return ""
	}
	if value(rules[0]) == 0 {
		return " (it has none)"
	}
	return " (now " + short(value(rules[0])) + ")"
}

func short(d time.Duration) string { return model.Duration(d).String() }
