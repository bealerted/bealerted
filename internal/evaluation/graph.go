package evaluation

import (
	"context"
	"errors"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/rules"
)

const (
	// MaxGraphRange is the longest period of a graph.
	MaxGraphRange = 31 * 24 * time.Hour
	// minGraphMargin is what a graph shows at least before and after the alert.
	minGraphMargin = 30 * time.Minute
	// Prometheus gives all the points in one answer. The others receive one query for each, as
	// their range queries do not give the values that the rule sees: see datasource.QueryRange.
	rangePoints = 120
	eachPoints  = 60
	// maxGraphSeries limits the lines of a graph, and graphResponse the memory for one.
	maxGraphSeries = 10
	graphResponse  = 32 << 20
)

// ErrNoRule means that no rule gives an alert.
var ErrNoRule = errors.New("no rule of this bealerted gives this alert: another program sent it, or the rule was changed or removed")

// GraphRequest asks for the values around an alert.
type GraphRequest struct {
	// Labels are those of the alert.
	Labels map[string]string
	// Start is when it fired. End is zero if it still does.
	Start, End time.Time
	// Range is the length of the graph, with the start in the middle. Zero means the whole alert.
	Range time.Duration
}

// Graph has the values that a rule sees for an alert.
type Graph struct {
	Group      string `json:"group"`
	Datasource string `json:"datasource"`
	// Query is the expression of the rule, and Expr the part whose values are given.
	Query string `json:"query"`
	Expr  string `json:"expr"`
	// Threshold is nil if the expression has none.
	Threshold *GraphThreshold `json:"threshold,omitempty"`
	// For is how long the expression must match before the alert fires, in seconds.
	For float64 `json:"for,omitempty"`
	// From is the time of the first value, Step the seconds between two of them.
	From time.Time `json:"from"`
	Step float64   `json:"step"`
	// Points is the number of values of each series.
	Points int           `json:"points"`
	Series []GraphSeries `json:"series"`
	// Partial tells that some data is missing, because a part of the server is not available.
	Partial bool `json:"partial"`
}

// GraphThreshold is the limit that the expression has.
type GraphThreshold struct {
	Op    string  `json:"op"`
	Value float64 `json:"value"`
	// Others tells that the rule also has other conditions.
	Others bool `json:"others"`
}

// GraphSeries is a line.
type GraphSeries struct {
	Labels map[string]string `json:"labels"`
	Values []GraphValue      `json:"values"`
}

// GraphValue is null in JSON if there is no value.
type GraphValue float64

// MarshalJSON implements json.Marshaler.
func (v GraphValue) MarshalJSON() ([]byte, error) {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
		return []byte("null"), nil
	}
	return strconv.AppendFloat(nil, float64(v), 'g', -1, 64), nil
}

// Graph reads the values that the rule of an alert sees around it. An error other than
// ErrNoRule comes from the data source.
func (e *Engine) Graph(ctx context.Context, r GraphRequest) (*Graph, error) {
	e.mu.RLock()
	groups := e.groups
	e.mu.RUnlock()
	for _, g := range groups {
		if g.config.Name != r.Labels["alertgroup"] {
			continue
		}
		for _, one := range g.entries {
			if one.alerting != nil && one.config.Alert == r.Labels["alertname"] && g.gives(&one.config, r.Labels) {
				return g.graph(ctx, &one.config, r)
			}
		}
	}
	return nil, ErrNoRule
}

// gives tells whether an alert may come from a rule. Several ones may have the same name, for
// example with another threshold for each severity.
func (g *Group) gives(rule *rules.Rule, labels map[string]string) bool {
	for name, text := range g.added(rule) {
		if !strings.Contains(text, "{{") && text != labels[name] {
			return false
		}
	}
	return true
}

// added returns the labels that a rule adds to the series, as they are in the files.
func (g *Group) added(rule *rules.Rule) map[string]string {
	all := map[string]string{"alertname": rule.Alert, "alertgroup": g.config.Name}
	for _, labels := range []map[string]string{g.config.Labels, rule.Labels} {
		for name, text := range labels {
			if name != "alertname" && name != "alertgroup" {
				all[name] = text
			}
		}
	}
	return all
}

func (g *Group) graph(ctx context.Context, rule *rules.Rule, r GraphRequest) (*Graph, error) {
	source, ok := g.querier.(*source)
	if !ok {
		return nil, errors.New("the data source cannot give a graph")
	}
	kind := source.config.Type
	graph := &Graph{Group: g.config.Name, Datasource: source.config.Name, Query: rule.Expr, Expr: rule.Expr, For: rule.For.Seconds(), Series: []GraphSeries{}}
	if t, found := kind.Language().Threshold(rule.Expr); found {
		graph.Expr, graph.Threshold = t.Expr, &GraphThreshold{Op: t.Op, Value: t.Value, Others: t.Others}
	}
	most := eachPoints
	if kind == datasource.Prometheus {
		most = rangePoints
	}
	from, step, points := g.graphTimes(rule, r, time.Now(), most)
	graph.From, graph.Step, graph.Points = from.UTC(), step.Seconds(), points
	results, err := source.client.QueryRange(ctx, datasource.Query{
		Expr: graph.Expr, Time: g.queryTime(from).Truncate(time.Millisecond), Interval: g.interval, Step: step, MaxResponse: graphResponse,
		Headers: g.config.Headers, Params: url.Values(g.config.Params),
	}, points)
	if err != nil {
		return nil, err
	}
	added := g.added(rule)
	lines := map[string]int{}
	for i, result := range results {
		graph.Partial = graph.Partial || result.Partial
		for _, sample := range result.Samples {
			if !matchesAlert(sample.Labels, added, r.Labels) {
				continue
			}
			key := labelsKey(sample.Labels)
			at, known := lines[key]
			if !known {
				if len(lines) == maxGraphSeries {
					continue
				}
				at = len(graph.Series)
				lines[key] = at
				values := slices.Repeat([]GraphValue{GraphValue(math.NaN())}, points)
				graph.Series = append(graph.Series, GraphSeries{sample.Labels, values})
			}
			graph.Series[at].Values[i] = GraphValue(sample.Value)
		}
	}
	return graph, nil
}

// matchesAlert tells whether a series gives an alert. The labels that the rule adds are left out:
// their templates may give something else for each value. With the metric of a rule, the alert has
// its labels, except its name.
func matchesAlert(series, added, alert map[string]string) bool {
	for name, value := range series {
		if name == "__name__" || name == "__type__" || name == "__unit__" || value == "" {
			continue
		}
		if _, replaced := added[name]; replaced {
			// The alert may have the one of the series with another name: see mergeLabels.
			name = "exported_" + name
			if alert[name] == "" {
				continue
			}
		}
		if alert[name] != value {
			return false
		}
	}
	return true
}

// graphTimes chooses the times of the values. The start of the alert is one of them, and they are
// times when the group is evaluated, as far as it did not change.
func (g *Group) graphTimes(rule *rules.Rule, r GraphRequest, now time.Time, most int) (time.Time, time.Duration, int) {
	from, to := r.Start.Add(-r.Range/2), r.Start.Add(r.Range/2)
	if r.Range <= 0 {
		end := r.End
		if end.IsZero() || end.After(now) {
			end = now
		}
		margin := max(minGraphMargin, end.Sub(r.Start)/4)
		from, to = r.Start.Add(-margin-rule.For), end.Add(margin)
		if to.Sub(from) > MaxGraphRange {
			to = from.Add(MaxGraphRange)
		}
	}
	if to.After(now) {
		to = now
	}
	interval := max(g.interval, time.Second)
	step := interval
	if length := to.Sub(from); length > time.Duration(most-1)*step {
		times := (length + time.Duration(most-1)*interval - 1) / (time.Duration(most-1) * interval)
		step = times * interval
	}
	from = r.Start.Add(-r.Start.Sub(from) / step * step)
	return from, step, max(int(to.Sub(from)/step)+1, 1)
}

// queryTime is the time of the expression in the evaluation at a time.
func (g *Group) queryTime(at time.Time) time.Time {
	at = at.Add(-g.delay)
	if g.align {
		at = at.Truncate(g.interval)
	}
	return at
}
