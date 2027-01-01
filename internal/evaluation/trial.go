package evaluation

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

const (
	// MaxTrialRange is the longest period of a trial.
	MaxTrialRange = 7 * 24 * time.Hour
	// MaxTrialFor limits the for and the keep_firing_for of a trial.
	MaxTrialFor = 7 * 24 * time.Hour
	// Prometheus gives many evaluations in one answer. The others receive one query for each:
	// see datasource.QueryRange.
	rangeEvaluations = 21_000
	eachEvaluations  = 2_100
	// The evaluations are read in parts, which limits the memory: this many at a time, and this
	// size for each answer.
	rangePart     = 250
	eachPart      = 40
	trialResponse = 4 << 20
	// maxTrialAlerts is far more alerts at the same time than a useful rule has.
	maxTrialAlerts = 500
	// maxFirings limits what a trial gives. The totals count all of them.
	maxFirings       = 200
	trialGraphPoints = 168
)

// TrialError is an error of the rule itself, and not of the data source.
type TrialError struct{ text string }

func (e *TrialError) Error() string { return e.text }

func trialError(format string, a ...any) error { return &TrialError{fmt.Sprintf(format, a...)} }

// Trial is a rule to try in the past.
type Trial struct {
	Expr               string
	For, KeepFiringFor time.Duration
	// Datasource is the name of the data source, unless there is a group.
	Datasource string
	// File and Group are those of a group, whose interval, data source, headers and parameters are used.
	File, Group string
	Range       time.Duration
}

// TrialResult tells when a rule would have fired.
type TrialResult struct {
	Graph
	// GraphError tells why there is no series.
	GraphError string `json:"graphError,omitempty"`
	// Total is the number of series of the expression, which are not all in the graph.
	Total int `json:"total"`
	// KeepFiringFor, Interval and Every are in seconds. Interval is the one of the rule, and Every
	// the time between two evaluations of the trial: a longer one may miss short problems.
	KeepFiringFor float64 `json:"keepFiringFor,omitempty"`
	Interval      float64 `json:"interval"`
	Every         float64 `json:"every"`
	// Start and End are the times of the first and the last evaluation of the period.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	// Fired is how many times an alert would have started, Alerts how many different ones, and
	// Short how many times the expression did not match for long enough.
	Fired  int `json:"fired"`
	Alerts int `json:"alerts"`
	Short  int `json:"short"`
	// Failed counts the evaluations that give no result because of the rule, such as two series for the
	// same alert.
	Failed    int    `json:"failed"`
	LastError string `json:"lastError,omitempty"`
	// Firings are the last ones, the most recent first.
	Firings []TrialFiring `json:"firings"`
	// Periods are when at least one alert fires.
	Periods []Period `json:"periods"`
}

// TrialFiring is an alert that would have fired.
type TrialFiring struct {
	Labels map[string]string `json:"labels"`
	Period
}

// Period is when something fires.
type Period struct {
	StartsAt time.Time `json:"startsAt"`
	// EndsAt is absent if it still fires at the end.
	EndsAt time.Time `json:"endsAt,omitzero"`
	// Before tells that it had maybe started before.
	Before bool `json:"before,omitempty"`
}

// Try evaluates a rule in the past, with the code of the real ones. Nothing is kept, written nor
// sent. An error that is not an TrialError comes from the data source.
func (e *Engine) Try(ctx context.Context, t Trial) (*TrialResult, error) {
	g, client, err := e.trialGroup(t)
	if err != nil {
		return nil, err
	}
	language := client.config.Type.Language()
	if strings.TrimSpace(t.Expr) == "" {
		return nil, trialError("the expression is empty")
	}
	if err := language.Check(t.Expr); err != nil {
		return nil, trialError("invalid expression: %v", err)
	}
	// The labels are not needed, and their templates may have queries.
	rule, err := NewAlertingRule(&rules.Group{Limit: g.config.Limit}, rules.Rule{Alert: "trial", Expr: t.Expr, For: t.For, KeepFiringFor: t.KeepFiringFor}, template.External{})
	if err != nil {
		return nil, err
	}
	most, part := eachEvaluations, eachPart
	if client.config.Type == datasource.Prometheus {
		most, part = rangeEvaluations, rangePart
	}
	run := newTrialRun(g, t, time.Now(), most)
	result := &TrialResult{
		Graph:   Graph{Group: t.Group, Datasource: client.config.Name, Query: t.Expr, Expr: t.Expr, For: t.For.Seconds(), Series: []GraphSeries{}},
		Firings: []TrialFiring{}, Periods: []Period{},
		KeepFiringFor: t.KeepFiringFor.Seconds(), Interval: g.interval.Seconds(), Every: run.step.Seconds(),
		Start: run.from.UTC(), End: run.end.UTC(),
	}
	query := datasource.Query{Expr: t.Expr, Interval: g.interval, Step: run.step, MaxResponse: trialResponse, Headers: g.config.Headers, Params: url.Values(g.config.Params)}
	for at := run.first; !at.After(run.end); at = at.Add(time.Duration(part) * run.step) {
		query.Time = at
		count := min(part, int(run.end.Sub(at)/run.step)+1)
		answers, err := client.client.QueryRange(ctx, query, count)
		if err != nil {
			return nil, err
		}
		for i, answer := range answers {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := run.eval(ctx, rule, at.Add(time.Duration(i)*run.step), answer, result); err != nil {
				return nil, err
			}
		}
	}
	run.finish(result)
	result.draw(ctx, client, query, run)
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	return result, nil
}

// trialGroup returns the group whose settings a trial has, which is never evaluated.
func (e *Engine) trialGroup(t Trial) (*Group, *source, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if t.Group != "" {
		for _, g := range e.groups {
			if g.config.Name == t.Group && g.file == t.File {
				client, ok := g.querier.(*source)
				if !ok {
					return nil, nil, errors.New("the data source cannot be used for a trial")
				}
				return g, client, nil
			}
		}
		return nil, nil, trialError("no group %q in %q: it was maybe changed or removed", t.Group, t.File)
	}
	for _, s := range e.sources {
		if s.config.Name == t.Datasource {
			g, err := NewGroup("", rules.Group{}, Options{Interval: e.config.EvaluationInterval}.of(s.config.Type), s, e.log)
			return g, s, err
		}
	}
	return nil, nil, trialError("no data source %q", t.Datasource)
}

// trialRun has the times of a trial.
type trialRun struct {
	// first is before from, for the alerts that already wait at the start of the period.
	first, from, end time.Time
	step             time.Duration
	// current has the firings that are not over, by the labels of the alert, and seen all the alerts.
	current map[string]TrialFiring
	seen    map[string]bool
	// last are the last firings that are over.
	last []TrialFiring
}

// newTrialRun chooses the times of the evaluations: those of the group, or one in several if they are too many.
func newTrialRun(g *Group, t Trial, now time.Time, most int) *trialRun {
	end := now.Add(-g.delay)
	step := g.interval
	if times := math.Ceil(float64(t.Range+t.For+t.KeepFiringFor) / float64(time.Duration(most-2)*step)); times > 1 {
		step *= time.Duration(times)
	}
	offset := time.Duration(0)
	if g.config.EvalOffset != nil {
		offset = *g.config.EvalOffset % g.interval
	}
	last := end.Truncate(g.interval).Add(offset)
	if last.After(end) {
		last = last.Add(-g.interval)
	}
	from := last.Add(-t.Range / step * step)
	// An alert that fires at the start may have begun long before, and its problem may have ended since.
	before := (t.For + t.KeepFiringFor + step - 1) / step * step
	return &trialRun{first: from.Add(-before), from: from, end: last, step: step, current: map[string]TrialFiring{}, seen: map[string]bool{}}
}

func (run *trialRun) eval(ctx context.Context, rule *AlertingRule, at time.Time, answer datasource.Result, result *TrialResult) error {
	if n := len(answer.Samples); n > maxTrialAlerts {
		return trialError("the expression gives %d alerts at %s, and a trial accepts %d at most: does it have its condition?", n, at.UTC().Format(time.RFC3339), maxTrialAlerts)
	}
	result.Partial = result.Partial || answer.Partial
	outcome, err := rule.Eval(ctx, at, answer, nil)
	if err != nil {
		if !at.Before(run.from) {
			result.Failed++
			result.LastError = err.Error()
		}
		return nil //nolint:nilerr // A real rule goes on too.
	}
	for _, change := range outcome.Changes {
		key := labelsKey(change.Alert.Labels)
		switch {
		case change.To == Firing:
			labels := maps.Clone(change.Alert.Labels)
			delete(labels, "alertname") // It is the one of the trial.
			run.current[key] = TrialFiring{labels, Period{StartsAt: at.UTC(), Before: change.Alert.ActiveAt.Equal(run.first)}}
		case change.From == Firing:
			firing := run.current[key]
			delete(run.current, key)
			if firing.EndsAt = at.UTC(); at.After(run.from) {
				run.add(firing, result)
			}
		case change.From == Pending && !at.Before(run.from):
			result.Short++
		}
	}
	if at.Before(run.from) {
		return nil
	}
	n := len(result.Periods)
	open := n > 0 && result.Periods[n-1].EndsAt.IsZero()
	switch {
	case open && len(run.current) == 0:
		result.Periods[n-1].EndsAt = at.UTC()
	case !open && len(run.current) > 0:
		result.Periods = append(result.Periods, Period{StartsAt: at.UTC()})
	}
	return nil
}

func (run *trialRun) add(f TrialFiring, result *TrialResult) {
	if f.StartsAt.Before(run.from) {
		f.StartsAt, f.Before = run.from.UTC(), true
	}
	result.Fired++
	run.seen[labelsKey(f.Labels)] = true
	if run.last = append(run.last, f); len(run.last) >= 2*maxFirings {
		run.last = slices.Clone(run.last[maxFirings:])
	}
}

// finish gives the results.
func (run *trialRun) finish(result *TrialResult) {
	for _, f := range run.current {
		run.add(f, result)
	}
	result.Alerts = len(run.seen)
	slices.SortStableFunc(run.last, func(a, b TrialFiring) int { return b.StartsAt.Compare(a.StartsAt) })
	result.Firings = append(result.Firings, run.last[:min(len(run.last), maxFirings)]...)
}

// draw reads the values of the graph. Without them, the rest is still useful.
func (result *TrialResult) draw(ctx context.Context, client *source, query datasource.Query, run *trialRun) {
	if t, found := client.config.Type.Language().Threshold(result.Expr); found {
		result.Expr, result.Threshold = t.Expr, &GraphThreshold{Op: t.Op, Value: t.Value, Others: t.Others}
	}
	length := run.end.Sub(run.from)
	step := max((length+(trialGraphPoints-1)*run.step-1)/((trialGraphPoints-1)*run.step), 1) * run.step
	points := int(length/step) + 1
	from := run.end.Add(-time.Duration(points-1) * step)
	result.From, result.Step, result.Points = from.UTC(), step.Seconds(), points
	query.Expr, query.Time, query.Step = result.Expr, from, step
	answers, err := client.client.QueryRange(ctx, query, points)
	if err != nil {
		result.GraphError = err.Error()
		return
	}
	// Keep the first lines in each group, in order of appearance. A firing
	// series can still displace an earlier one that did not fire.
	var others []GraphSeries
	known := map[string][]GraphValue{}
	for i, answer := range answers {
		result.Partial = result.Partial || answer.Partial
		for _, sample := range answer.Samples {
			key := labelsKey(sample.Labels)
			values, found := known[key]
			if !found {
				// Count even the series we skip, once across all the points.
				known[key] = nil
				if len(result.Series) == maxGraphSeries {
					continue
				}
				fires := len(run.seen) > 0 && run.seen[labelsKey(mergeLabels(sample.Labels, nil))]
				if !fires && len(result.Series)+len(others) >= maxGraphSeries {
					continue
				}
				values = slices.Repeat([]GraphValue{GraphValue(math.NaN())}, points)
				known[key] = values
				line := GraphSeries{sample.Labels, values}
				if fires {
					result.Series = append(result.Series, line)
				} else {
					others = append(others, line)
				}
			}
			if values != nil {
				values[i] = GraphValue(sample.Value)
			}
		}
	}
	result.Total = len(known)
	result.Series = append(result.Series, others[:min(len(others), maxGraphSeries-len(result.Series))]...)
}
