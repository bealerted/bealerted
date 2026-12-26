package evaluation

import (
	"context"
	"errors"
	"hash/fnv"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/rules"
)

const (
	// dataInterval is how often the data of the rules is checked.
	dataInterval = 5 * time.Minute
	// dataGap is how long series may have no sample before they are missing, or longer if the
	// expression looks further.
	dataGap = 15 * time.Minute
	// dataMemory is how far in the past the series that a rule had are found.
	dataMemory = 7 * 24 * time.Hour
	// jobsLifetime is how long the answer about the past is used: it is the largest query.
	jobsLifetime = time.Hour
	// maxJobs limits the size of a query.
	maxJobs = 50
)

// dataCheck finds the rules of a group that no longer have any of the series that they need:
// they cannot do anything anymore, and nothing fails.
type dataCheck struct {
	language query.Language
	querier  Querier
	// at is the time of the next check.
	at time.Time
	// series has what is known of the series, by selector and window.
	series map[string]*seriesState
}

// seriesState is what is known of the series of a selector.
type seriesState struct {
	missing bool
	// misses counts the last checks in a row that found nothing. One is not enough: the data may
	// come back a little after the end of an outage.
	misses int
	// had tells whether there were series in the past, and jobs which exporters gave them. They
	// are known since askedAt.
	had     bool
	jobs    []string
	askedAt time.Time
}

// needs returns what a rule needs, or nothing if it is not checked.
func (g *Group) needs(rule *rules.Rule) []query.Need {
	checked := !g.config.IgnoreMissingData
	if rule.MissingData != nil {
		checked = *rule.MissingData
	}
	if g.data == nil || !checked {
		return nil
	}
	needs, err := g.data.language.Needs(rule.Expr)
	if err != nil {
		// The parser refuses the rule before, unless its language was not known.
		g.log.Debug("the data of the rule is not checked", "rule", rule.Name(), "error", err)
	}
	return needs
}

// watchData checks the data of the rules until the context is done.
func (g *Group) watchData(ctx context.Context) {
	if !slices.ContainsFunc(g.entries, func(e *entry) bool { return len(e.needs) > 0 }) {
		return
	}
	if g.data.at.IsZero() {
		// The groups are spread, as for their evaluations.
		h := fnv.New64a()
		_, _ = h.Write([]byte(g.file + "\x00" + g.config.Name))
		g.data.at = time.Now().Round(0).Add(time.Duration(h.Sum64() % uint64(dataInterval))) //nolint:gosec // Both are positive.
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(time.Until(g.data.at), dataInterval)): // The clock may go back.
		}
		g.CheckData(ctx, time.Now().Round(0))
		if ctx.Err() != nil {
			return
		}
		g.data.at = time.Now().Round(0).Add(dataInterval)
	}
}

// CheckData looks for the series of the rules once, at a time.
func (g *Group) CheckData(ctx context.Context, at time.Time) {
	if g.data == nil {
		return
	}
	checked := map[string]*seriesState{}
	for _, rule := range g.entries {
		var missing []string
		for _, need := range rule.needs {
			gone := true
			for _, one := range need {
				key := one.Selector + " " + strconv.FormatInt(int64(one.Window), 10)
				state := checked[key]
				if state == nil {
					if state = g.data.series[key]; state == nil {
						state = &seriesState{}
					}
					err := g.checkSeries(ctx, one, state, at)
					if ctx.Err() != nil {
						return
					}
					if err != nil {
						// An error is not missing data, so what is known stays.
						state.misses = 0
						g.log.Debug("the data of a rule cannot be checked", "rule", rule.config.Name(), "series", one.Selector, "error", err)
					}
					checked[key] = state
				}
				gone = gone && state.missing
			}
			if gone {
				for _, one := range need {
					if !slices.Contains(missing, one.Selector) {
						missing = append(missing, one.Selector)
					}
				}
			}
		}
		rule.mu.Lock()
		before := rule.missing
		rule.missing = missing
		rule.mu.Unlock()
		switch {
		case len(missing) > 0 && !slices.Equal(before, missing):
			g.log.Warn("the rule no longer finds data that it had, so it does nothing: a metric has another name, or its exporter is stopped", "rule", rule.config.Name(), "series", missing)
		case len(missing) == 0 && len(before) > 0:
			g.log.Info("the rule finds its data again", "rule", rule.config.Name())
		}
	}
	g.data.series = checked
}

// checkSeries asks as little as possible: most of the time, one small query.
func (g *Group) checkSeries(ctx context.Context, s query.Series, state *seriesState, at time.Time) error {
	at = at.Add(-g.delay)
	ask := func(expr string) ([]datasource.Sample, error) {
		result, err := g.data.querier.Query(ctx, datasource.Query{
			Expr: expr, Time: at, Interval: dataInterval, Headers: g.config.Headers, Params: url.Values(g.config.Params),
		})
		if err == nil && result.Partial {
			err = errors.New("the result is partial")
		}
		return result.Samples, err
	}
	window := max(s.Window, dataGap)
	for _, expr := range []string{s.Now(), s.Any(window)} {
		found, err := ask(expr)
		if err != nil {
			return err
		}
		if len(found) > 0 {
			*state = seriesState{}
			return nil
		}
	}
	// While they are missing, what they were is not forgotten.
	if !state.missing && at.Sub(state.askedAt).Abs() >= jobsLifetime {
		past, err := ask(s.Jobs(max(dataMemory, 2*window)))
		if err != nil {
			return err
		}
		state.had, state.jobs, state.askedAt = len(past) > 0, nil, at
		for _, one := range past {
			state.jobs = append(state.jobs, one.Labels["job"])
		}
		if len(state.jobs) > maxJobs || slices.Contains(state.jobs, "") {
			state.jobs = nil
		}
		slices.Sort(state.jobs)
	}
	if !state.had {
		return nil // Nothing changed: a rule may wait for something that never happened.
	}
	found, err := ask(s.Exporter(state.jobs, window))
	if err != nil {
		return err
	}
	if len(found) > 0 {
		state.missing, state.misses = false, 0
		return nil
	}
	state.misses++
	state.missing = state.missing || state.misses > 1
	return nil
}

// adoptData takes what the previous version of the group knows of its data.
func (g *Group) adoptData(old *Group) {
	if g.data == nil || old.data == nil {
		return
	}
	g.data.at = old.data.at
	if g.config.Datasource == old.config.Datasource && reflect.DeepEqual(g.config.Headers, old.config.Headers) && reflect.DeepEqual(g.config.Params, old.config.Params) {
		g.data.series = old.data.series
	}
}
