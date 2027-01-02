package action

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/watch"
)

// States of a condition. The conditions of an action together have one of them too.
const (
	Met    = "met"
	Unmet  = "unmet"
	Unsure = "unknown"
)

// The names of the alerts of ba-action, which never start an action.
const (
	alertName    = "ActionFailed"
	approvalName = "ActionToApprove"
)

// maxNames limits what a text names.
const maxNames = 5

// ConditionStatus is a condition for the page.
type ConditionStatus struct {
	// Kind is alert or query.
	Kind string `json:"kind"`
	Text string `json:"text"`
	// State is met, unmet or unknown.
	State string `json:"state"`
	// Detail tells what was found, or why nobody knows.
	Detail string `json:"detail,omitempty"`
}

func (c *Condition) status() ConditionStatus {
	if c.Query != "" {
		return ConditionStatus{Kind: "query", Text: c.Query, State: Unsure}
	}
	texts := make([]string, len(c.Matchers))
	for i, m := range c.Matchers {
		texts[i] = m.String()
	}
	return ConditionStatus{Kind: "alert", Text: strings.Join(texts, ", "), State: Unsure}
}

// asked is the answer of a data source to a condition. It is empty for a condition on the alerts.
type asked struct {
	status  ConditionStatus
	queries []inputQuery
}

// query asks the data sources, which can take a while.
func (a *Action) query(ctx context.Context, sources map[string]*datasource.Client, interval time.Duration) []asked {
	all := make([]asked, len(a.When))
	for i := range a.When {
		if c := &a.When[i]; c.Query != "" {
			all[i] = c.ask(ctx, sources[c.Datasource], interval)
		}
	}
	return all
}

// evaluate looks at all the conditions: the answers of the data sources, and the alerts of now.
func (a *Action) evaluate(answers []asked, state watch.State) (all []ConditionStatus, together string, in input) {
	in = input{Action: a.Name, Time: time.Now().UTC(), Alerts: []inputAlert{}, Queries: []inputQuery{}}
	together = Met
	if len(a.When) == 0 { // It only runs by hand.
		together = Unmet
	}
	for i := range a.When {
		c, one := &a.When[i], answers[i].status
		known := len(in.Alerts) + len(in.muted) + len(in.Queries)
		if c.Query != "" {
			in.Queries = append(in.Queries, answers[i].queries...)
		} else {
			one = c.status()
			c.look(&one, &in, state)
		}
		if one.State == Unsure && len(in.Alerts)+len(in.muted)+len(in.Queries) == known {
			in.blind = true
		}
		all = append(all, one)
		// One that is not met is enough to know that they are not all met.
		if one.State == Unmet || one.State == Unsure && together == Met {
			together = one.State
		}
	}
	return all, together, in
}

// knownAt is when the oldest answer behind the conditions was asked for. The servers that do not answer are not
// behind any: without them, a condition is met by the others, or is not known.
func (a *Action) knownAt(queried time.Time, state watch.State) time.Time {
	if !slices.ContainsFunc(a.When, func(c Condition) bool { return c.Query == "" }) {
		return queried
	}
	for _, server := range state.Servers {
		if server.State == "up" && server.AskedAt.Before(queried) {
			queried = server.AskedAt
		}
	}
	return queried
}

// look finds the alerts that match. Those of a server that does not answer, or whose rule is not evaluated since its
// restart, do not count: nobody knows whether they still fire.
func (c *Condition) look(one *ConditionStatus, in *input, state watch.State) {
	var names, waiting []string
	for _, alert := range state.Alerts {
		if alert.Labels["alertname"] == alertName || alert.Labels["alertname"] == approvalName || !alert.Matches(c.Matchers) {
			continue
		}
		if alert.Outdated || !c.Muted && alert.State != "firing" {
			in.muted = append(in.muted, alert.Labels)
			continue
		}
		name := alert.Labels["alertname"]
		if instance := alert.Labels["instance"]; instance != "" {
			name += " (" + instance + ")"
		}
		if alert.Kept {
			in.muted = append(in.muted, alert.Labels)
			waiting = append(waiting, watch.OneLine(name))
			continue
		}
		names = append(names, watch.OneLine(name))
		in.Alerts = append(in.Alerts, inputAlert{alert.Labels, alert.Annotations, alert.StartsAt})
	}
	if len(names) > 0 {
		one.State, one.Detail = Met, some(names)
		return
	}
	if len(waiting) > 0 {
		one.Detail = "no result now from the rule of " + some(waiting)
		return
	}
	var silent []string
	for _, server := range state.Servers {
		if server.State != "up" {
			silent = append(silent, server.Name)
		}
	}
	if len(state.Servers) == 0 || len(silent) > 0 {
		one.Detail = "no answer from " + some(silent)
		return
	}
	one.State = Unmet
}

// ask sends the query. As in a rule, each series that it finds counts, whatever its value.
func (c *Condition) ask(ctx context.Context, client *datasource.Client, interval time.Duration) asked {
	one := asked{status: c.status()}
	result, err := client.Query(ctx, datasource.Query{Expr: c.Query, Time: time.Now(), Interval: interval})
	switch {
	case err != nil:
		one.status.Detail = watch.OneLine(err.Error())
		return one
	case len(result.Warnings) > 0: // Thanos tells in this way that its answer is partial.
		one.status.Detail = "the data source has a warning: " + watch.OneLine(some(result.Warnings))
		return one
	case result.Partial:
		one.status.Detail = "the answer of the data source is partial"
		return one
	case len(result.Samples) == 0:
		one.status.State = Unmet
		return one
	}
	found := inputQuery{Query: c.Query}
	var values []string
	for _, sample := range result.Samples {
		value := strconv.FormatFloat(sample.Value, 'g', -1, 64)
		found.Series = append(found.Series, inputSeries{sample.Labels, value})
		if instance := sample.Labels["instance"]; instance != "" {
			value += " (" + instance + ")"
		}
		values = append(values, watch.OneLine(value))
	}
	one.queries = []inputQuery{found}
	one.status.State, one.status.Detail = Met, some(values)
	return one
}

// some writes the first texts of a list.
func some(texts []string) string {
	text := strings.Join(texts[:min(len(texts), maxNames)], ", ")
	if more := len(texts) - maxNames; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}
