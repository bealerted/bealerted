package evaluation

import (
	"context"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/rules"
)

// objectiveResponse limits the memory for the answer to a query about all the objectives.
const objectiveResponse = 32 << 20

// ObjectiveStatus tells what is left of the error budget of an objective.
type ObjectiveStatus struct {
	rules.Objective
	File, Datasource string
	Alerts           []ObjectiveAlert
	// Budgets has one element, or one for each series of the queries. Without any, Unknown tells why.
	Budgets []ObjectiveBudget
	Unknown string
}

// ObjectiveAlert is one of the two alerts of an objective.
type ObjectiveAlert struct {
	Name string
	// Severity is page or ticket.
	Severity string
	// State is firing, pending, inactive or error.
	State string
}

// ObjectiveBudget is the budget of a series.
type ObjectiveBudget struct {
	// Labels are those that the objective does not have itself.
	Labels map[string]string
	// Remaining is the share of the budget that is left: 1 without any error, less than 0 if there were too many.
	Remaining float64
	// BurnRate is how fast the budget is used now: at 1, it is all used at the end of the period. It is NaN if
	// it is not known.
	BurnRate float64
	// Measured is the share of the period that has values, from 0 to 1. The others do not count.
	Measured float64
}

// budgetReader reads the budgets of the objectives that have the same data source and the same period.
type budgetReader struct {
	source *source
	period time.Duration
	// groups are those with the ratios of the errors, by the identifier of their objective.
	groups map[string]*Group
}

// HasObjectives tells whether a group was made for an objective.
func (e *Engine) HasObjectives() bool {
	return slices.ContainsFunc(e.Groups(), func(g *Group) bool { return g.config.Objective != nil })
}

// Objectives reads the error budgets, in the order of the files. The values are those that the rules wrote:
// one that is not in the data source is never replaced with an older one. The function is told about the
// queries that fail.
func (e *Engine) Objectives(ctx context.Context, now time.Time, failed func(source string, err error)) []ObjectiveStatus {
	all := []ObjectiveStatus{}
	places := map[string]int{}
	var readers []*budgetReader
	failures := map[string]string{}
	for _, g := range e.Groups() {
		o := g.config.Objective
		if o == nil {
			continue
		}
		at, known := places[o.ID]
		if !known {
			at = len(all)
			places[o.ID] = at
			all = append(all, ObjectiveStatus{Objective: *o, File: g.file, Datasource: g.config.Datasource, Alerts: []ObjectiveAlert{}, Budgets: []ObjectiveBudget{}})
			if source, ok := g.querier.(*source); ok {
				i := slices.IndexFunc(readers, func(r *budgetReader) bool { return r.source == source && r.period == o.Period })
				if i < 0 {
					i = len(readers)
					readers = append(readers, &budgetReader{source, o.Period, map[string]*Group{}})
				}
				readers[i].groups[o.ID] = g
			}
		}
		for _, rule := range g.Status().Rules {
			switch {
			case rule.Config.Alert != "":
				all[at].Alerts = append(all[at].Alerts, ObjectiveAlert{rule.Config.Alert, rule.Config.Labels[rules.ObjectiveSeverity], stateOf(&rule)})
			case rule.LastError != "" && failures[o.ID] == "":
				failures[o.ID] = "the rule " + rule.Config.Record + " fails: " + rule.LastError
			}
		}
	}
	for _, r := range readers {
		found, partial, err := r.read(ctx, now)
		if err != nil {
			failed(r.source.config.Name, err)
		}
		for id, g := range r.groups {
			one := &all[places[id]]
			one.Budgets = append(one.Budgets, found[id]...)
			if len(one.Budgets) > 0 {
				continue
			}
			switch {
			case err != nil:
				one.Unknown = "the data source " + one.Datasource + " does not give the values, see the logs"
			case failures[id] != "":
				one.Unknown = failures[id]
			case partial:
				one.Unknown = "a part of the data source " + one.Datasource + " is not available"
			default:
				one.Unknown = g.whyNoBudget()
			}
		}
	}
	return all
}

// whyNoBudget explains why the data source has no budget, though nothing fails.
func (g *Group) whyNoBudget() string {
	first := g.Status().Rules[0]
	switch {
	case first.LastEvaluation.IsZero():
		return "the rules are not evaluated yet"
	case first.Samples == 0:
		return `the queries find nothing in the last 5 minutes. Either nothing happens, or the metric has another name. If only the errors are missing because there never was one, end error_query with "or vector(0)"`
	}
	return "the rules give values, but the data source " + g.config.Datasource + " does not have them yet. If this lasts, check that remote_write writes to the same storage"
}

// stateOf returns the state of an alerting rule: firing, pending, inactive or error.
func stateOf(rule *RuleStatus) string {
	state := "inactive"
	for _, one := range rule.Alerts {
		if one.State == Firing || state == "inactive" {
			state = string(one.State)
		}
	}
	if state == "inactive" && rule.LastError != "" {
		return "error"
	}
	return state
}

// read asks for the values of all the objectives together.
func (r *budgetReader) read(ctx context.Context, now time.Time) (found map[string][]ObjectiveBudget, partial bool, err error) {
	ids := slices.Sorted(maps.Keys(r.groups))
	for i, id := range ids {
		ids[i] = regexp.QuoteMeta(id)
	}
	selector := fmt.Sprintf("{%s=~%q}", rules.ObjectiveID, strings.Join(ids, "|"))
	ask := func(expr string) (map[string]datasource.Sample, error) {
		result, err := r.source.client.Query(ctx, datasource.Query{Expr: expr, Time: now.Truncate(time.Millisecond), Interval: time.Minute, MaxResponse: objectiveResponse})
		if err != nil {
			return nil, err
		}
		partial = partial || result.Partial
		samples := map[string]datasource.Sample{}
		for _, one := range result.Samples {
			// The windows are different, and the other labels are the same.
			delete(one.Labels, "__name__")
			delete(one.Labels, "sloth_window")
			samples[labelsKey(one.Labels)] = one
		}
		return samples, nil
	}
	remaining, err := ask(rules.ObjectiveRemaining + selector)
	if err != nil || len(remaining) == 0 {
		return nil, partial, err
	}
	rates, err := ask(rules.ObjectiveBurnRate + selector)
	if err != nil {
		return nil, partial, err
	}
	shortest := model.Duration(rules.ObjectiveShortest).String()
	counts, err := ask("count_over_time(" + rules.ObjectiveErrors + shortest + selector + "[" + model.Duration(r.period).String() + "])")
	if err != nil {
		return nil, partial, err
	}
	found = map[string][]ObjectiveBudget{}
	for _, key := range slices.Sorted(maps.Keys(remaining)) {
		sample := remaining[key]
		g := r.groups[sample.Labels[rules.ObjectiveID]]
		if g == nil || math.IsNaN(sample.Value) || math.IsInf(sample.Value, 0) {
			continue
		}
		budget := ObjectiveBudget{Labels: map[string]string{}, Remaining: sample.Value, BurnRate: math.NaN()}
		if rate, ok := rates[key]; ok {
			budget.BurnRate = rate.Value
		}
		if count, ok := counts[key]; ok {
			budget.Measured = min(1, count.Value*g.interval.Seconds()/r.period.Seconds())
		}
		for name, value := range sample.Labels {
			if !strings.HasPrefix(name, "sloth_") && g.config.Objective.Labels[name] != value {
				budget.Labels[name] = value
			}
		}
		id := g.config.Objective.ID
		found[id] = append(found[id], budget)
	}
	return found, partial, nil
}
