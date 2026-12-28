package display

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// maxValues is how many values a screen has room for.
	maxValues   = 8
	maxDecimals = 6
	maxUnit     = 20
	// graphPoints is how many times the line of a graph has, besides the value of now.
	graphPoints        = 60
	minGraph, maxGraph = 10 * time.Minute, 31 * 24 * time.Hour
	// graphPart is how many times are asked together: what was read before a failure remains.
	graphPart = 15
	// settled is how old a time must be before it is in a line: a data source does not have at once all that it
	// receives, and a time is only read once.
	settled = 30 * time.Second
	// valueTimeout limits how long an old value can stay while the next one is awaited, whatever the timeout
	// of the data source.
	valueTimeout = 30 * time.Second
)

// Value is a number from a query, for the screens.
type Value struct {
	Name, Title string
	// Datasource is the name of the data source of the query, which gives a single series.
	Datasource, Query string
	Unit              string
	// Decimals is nil for a short number, such as 12.3K.
	Decimals *int
	// Thresholds have the most serious level first.
	Thresholds []Threshold
	// Graph is how far the line goes back. Without it, there is only the number.
	Graph time.Duration
	// Interval is how often the query is sent.
	Interval time.Duration
}

// Threshold gives a level to the values on one side of a limit.
type Threshold struct {
	Level string  `json:"level"`
	Op    string  `json:"op"`
	Limit float64 `json:"limit"`
}

func (t Threshold) reached(v float64) bool {
	switch t.Op {
	case "<":
		return v < t.Limit
	case "<=":
		return v <= t.Limit
	case ">":
		return v > t.Limit
	}
	return v >= t.Limit
}

// step is the time between two points of the graph, in whole seconds as Prometheus rounds the others.
func (v *Value) step() time.Duration {
	return (v.Graph/graphPoints + time.Second - 1).Truncate(time.Second)
}

// The states of a value. Only the first one has a number.
const (
	valueUp      = "up"
	valueWaiting = "waiting"
	valueEmpty   = "empty"
	valueSeveral = "several"
	valuePartial = "partial"
	valueDown    = "down"
)

// ValueView is what a screen shows of a value. It has no query, no data source and no error.
type ValueView struct {
	Name     string `json:"name"`
	Title    string `json:"title"`
	Unit     string `json:"unit"`
	Decimals *int   `json:"decimals"`
	// State is up, waiting, empty, several, partial or down.
	State string `json:"state"`
	// Since is when the data source stopped to answer.
	Since time.Time `json:"since,omitzero"`
	// Value is null unless the last answer has it: an old value is never here.
	Value *float64 `json:"value"`
	// Threshold is the most serious one that the value reaches.
	Threshold  *Threshold  `json:"threshold"`
	Thresholds []Threshold `json:"thresholds"`
	Graph      *Graph      `json:"graph"`
}

// Graph has the values of the past.
type Graph struct {
	// Seconds is how far it goes back.
	Seconds float64 `json:"seconds"`
	// Points are at regular times until now. One is null when nothing is known.
	Points []*float64 `json:"points"`
}

// reading is a value and what is known of it. The lock of values protects what changes.
type reading struct {
	Value
	source   datasource.Config
	state    string
	number   float64
	failedAt time.Time
	// points are by number of steps since 1970. A nil one is known to have no value.
	points map[int64]*float64
	// graphFailed tells that the log has the failure.
	graphFailed bool
}

// values reads all the values that a screen shows.
type values struct {
	log *slog.Logger
	// changed is called soon after a change, once for several of them.
	changed func()
	// graphs has a place for each one that is read at the same time: it can take many queries.
	graphs chan struct{}

	loops sync.WaitGroup
	stop  context.CancelFunc

	mu      sync.Mutex
	all     map[string]*reading
	pending bool
}

func newValues(log *slog.Logger, changed func()) *values {
	return &values{log: log, changed: changed, graphs: make(chan struct{}, 2)}
}

// sources returns the clients of the data sources, by name.
func (c *Config) sources() (map[string]*datasource.Client, error) {
	all := map[string]*datasource.Client{}
	var errs []error
	for _, d := range c.Datasources {
		client, err := datasource.New(d, slog.New(slog.DiscardHandler))
		errs = append(errs, err)
		all[d.Name] = client
	}
	return all, errors.Join(errs...)
}

// update follows the values of a configuration. Those that did not change keep what is known.
func (v *values) update(ctx context.Context, c *Config) error {
	clients, err := c.sources()
	if err != nil {
		return err
	}
	if v.stop != nil {
		v.stop()
		v.loops.Wait()
	}
	ctx, v.stop = context.WithCancel(ctx)
	v.mu.Lock()
	defer v.mu.Unlock()
	before := v.all
	v.all = map[string]*reading{}
	for _, one := range c.Values {
		if !slices.ContainsFunc(c.Screens, func(s Screen) bool { return slices.Contains(s.Values, one.Name) }) {
			continue
		}
		source := c.Datasources[slices.IndexFunc(c.Datasources, func(d datasource.Config) bool { return d.Name == one.Datasource })]
		r := &reading{Value: one, source: source, state: valueWaiting, points: map[int64]*float64{}}
		if old := before[one.Name]; old != nil && old.Query == one.Query && reflect.DeepEqual(old.source, source) {
			r.state, r.number, r.failedAt = old.state, old.number, old.failedAt
			if old.Graph == one.Graph {
				r.points = old.points
			}
		}
		v.all[one.Name] = r
		v.loops.Go(func() { v.follow(ctx, r, clients[one.Datasource], c.Refresh) })
	}
	return nil
}

func (v *values) follow(ctx context.Context, r *reading, client *datasource.Client, retry time.Duration) {
	for {
		start := time.Now()
		state := v.read(ctx, r, client)
		if ctx.Err() != nil {
			return
		}
		v.tell()
		if r.Graph > 0 && state != valueDown {
			v.draw(ctx, r, client)
		}
		wait := r.Interval
		if state == valueDown {
			wait = min(wait, retry)
		}
		select {
		case <-time.After(time.Until(start.Add(wait))):
		case <-ctx.Done():
			return
		}
	}
}

// tell calls changed once for the values that change together.
func (v *values) tell() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.pending {
		return
	}
	v.pending = true
	time.AfterFunc(100*time.Millisecond, func() {
		v.mu.Lock()
		v.pending = false
		v.mu.Unlock()
		v.changed()
	})
}

// single returns the only number of an answer, or why there is none.
func single(result datasource.Result) (state string, number float64, err error) {
	switch {
	case result.Partial:
		return valuePartial, 0, errors.New("the answer of the data source is partial")
	case len(result.Warnings) > 0: // Thanos tells in this way that its answer is partial.
		return valuePartial, 0, fmt.Errorf("the data source has a warning: %s", result.Warnings[0])
	case len(result.Samples) > 1:
		return valueSeveral, 0, fmt.Errorf("the query gives %d series, want only one, for example with sum", len(result.Samples))
	case len(result.Samples) == 0:
		return valueEmpty, 0, errors.New("the query gives no series")
	}
	if number = result.Samples[0].Value; math.IsNaN(number) || math.IsInf(number, 0) {
		return valueEmpty, 0, fmt.Errorf("the query gives %v, which is not a number to show", number)
	}
	return valueUp, number, nil
}

// read asks for the value of now, and returns its state.
func (v *values) read(ctx context.Context, r *reading, client *datasource.Client) string {
	limited, cancel := context.WithTimeout(ctx, valueTimeout)
	defer cancel()
	result, err := client.Query(limited, datasource.Query{Expr: r.Query, Time: time.Now(), Interval: r.Interval})
	state, number := valueDown, 0.0
	if err == nil {
		state, number, err = single(result)
	}
	if ctx.Err() != nil {
		return state
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case state == r.state:
	case err != nil:
		v.log.Error("a value cannot be shown", "value", r.Name, "error", watch.OneLine(err.Error()))
	case r.state != valueWaiting:
		v.log.Info("a value is shown again", "value", r.Name)
	}
	if state != valueDown {
		r.failedAt = time.Time{}
	} else if r.failedAt.IsZero() {
		r.failedAt = time.Now()
	}
	r.state, r.number = state, number
	return state
}

// draw reads the points of the graph that are not known yet, the most recent ones first.
func (v *values) draw(ctx context.Context, r *reading, client *datasource.Client) {
	select {
	case v.graphs <- struct{}{}:
		defer func() { <-v.graphs }()
	case <-ctx.Done():
		return
	}
	// The value of now cannot wait for all the graph.
	limited, cancel := context.WithTimeout(ctx, min(r.Interval, valueTimeout))
	defer cancel()
	step := r.step()
	for {
		v.mu.Lock()
		last := lastPoint(time.Now(), step)
		maps.DeleteFunc(r.points, func(i int64, _ *float64) bool { return i <= last-graphPoints })
		from, to := missing(r.points, last)
		v.mu.Unlock()
		if to < from {
			return
		}
		results, err := client.QueryRange(limited, datasource.Query{
			Expr: r.Query, Time: time.Unix(from*int64(step/time.Second), 0), Step: step, Interval: r.Interval,
		}, int(to-from+1))
		if err == nil && slices.ContainsFunc(results, func(one datasource.Result) bool { return one.Partial || len(one.Warnings) > 0 }) {
			err = errors.New("the answer of the data source is partial")
		}
		if ctx.Err() != nil || errors.Is(limited.Err(), context.DeadlineExceeded) { // The next time goes on.
			return
		}
		v.mu.Lock()
		if err != nil {
			if !r.graphFailed {
				v.log.Error("the graph of a value is not complete", "value", r.Name, "error", watch.OneLine(err.Error()))
			}
			r.graphFailed = true
			v.mu.Unlock()
			return
		}
		r.graphFailed = false
		for i, one := range results {
			r.points[from+int64(i)] = nil
			if _, number, err := single(one); err == nil {
				r.points[from+int64(i)] = &number
			}
		}
		v.mu.Unlock()
		v.tell()
	}
}

// lastPoint is the most recent time that is in a line.
func lastPoint(now time.Time, step time.Duration) int64 {
	return now.Add(-settled).Unix() / int64(step/time.Second)
}

// missing returns the last times that are not known, which follow each other. The first one is after the last
// one if there is none.
func missing(points map[int64]*float64, last int64) (from, to int64) {
	unknown := func(i int64) bool { _, known := points[i]; return !known && i > last-graphPoints }
	to = last
	for to > last-graphPoints && !unknown(to) {
		to--
	}
	from = to
	for unknown(from-1) && to-from+1 < graphPart {
		from--
	}
	if !unknown(to) {
		return to + 1, to
	}
	return from, to
}

// current returns what is known of the values, by name.
func (v *values) current(now time.Time) map[string]ValueView {
	v.mu.Lock()
	defer v.mu.Unlock()
	all := map[string]ValueView{}
	for name, r := range v.all {
		one := ValueView{Name: name, Title: r.Title, Unit: r.Unit, Decimals: r.Decimals, State: r.state, Since: r.failedAt, Thresholds: r.Thresholds}
		if r.state == valueUp {
			number := r.number
			one.Value = &number
			if i := slices.IndexFunc(r.Thresholds, func(t Threshold) bool { return t.reached(number) }); i >= 0 {
				one.Threshold = &r.Thresholds[i]
			}
		}
		if r.Graph > 0 {
			one.Graph = &Graph{Seconds: r.Graph.Seconds()}
			last := lastPoint(now, r.step())
			for i := last - graphPoints + 1; i <= last; i++ {
				one.Graph.Points = append(one.Graph.Points, r.points[i])
			}
		}
		all[name] = one
	}
	return all
}

// parseValues reads the values, once the data sources are known.
func parseValues(p *document.Parser, n *yaml.Node, sources []datasource.Config, refresh time.Duration) []Value {
	defer func() { p.Context = "" }()
	all := []Value{}
	for _, item := range p.Items(n, "values") {
		p.Context = ""
		if name := p.Peek(item, "name"); name != "" {
			p.Context = fmt.Sprintf("value %q", name)
		}
		v := Value{Thresholds: []Threshold{}}
		var graph document.Duration
		interval := document.Duration(refresh)
		var thresholds *yaml.Node
		found := p.Fields(item, "value", map[string]any{
			"name": &v.Name, "title": &v.Title, "datasource": &v.Datasource, "query": &v.Query, "unit": &v.Unit, "decimals": &v.Decimals, "thresholds": &thresholds, "graph": &graph, "interval": &interval,
		})
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		if p.Required(item, found, "name", v.Name) && slices.ContainsFunc(all, func(other Value) bool { return other.Name == v.Name }) {
			p.Errorf(item, "value %q is defined twice", v.Name)
		}
		v.Title = cmp.Or(v.Title, v.Name)
		before := p.Count()
		datasource.Choose(p, sources, item, found["datasource"], &v.Datasource)
		if p.Required(item, found, "query", v.Query) && p.Count() == before {
			source := sources[slices.IndexFunc(sources, func(d datasource.Config) bool { return d.Name == v.Datasource })]
			if language := source.Type.Language(); language != "" { // Another type has its own error.
				if err := language.Check(v.Query); err != nil {
					p.Errorf(found["query"], "invalid query: %v", err)
				}
			}
		}
		if len([]rune(v.Unit)) > maxUnit {
			p.Errorf(found["unit"], "unit must have at most %d characters", maxUnit)
		}
		if v.Decimals != nil && (*v.Decimals < 0 || *v.Decimals > maxDecimals) {
			p.Errorf(found["decimals"], "decimals must be between 0 and %d", maxDecimals)
		}
		if v.Graph = time.Duration(graph); v.Graph != 0 && (v.Graph < minGraph || v.Graph > maxGraph) {
			p.Errorf(found["graph"], "graph must be between 10m and 31d, or be left out")
		}
		if v.Interval = time.Duration(interval); v.Interval < refresh {
			p.Errorf(found["interval"], "interval must be at least refresh_interval")
		}
		if found["thresholds"] != nil {
			v.Thresholds = parseThresholds(p, thresholds)
		}
		all = append(all, v)
	}
	return all
}

func parseThresholds(p *document.Parser, n *yaml.Node) []Threshold {
	texts := make([]string, len(watch.Levels))
	fields := map[string]any{}
	for i, level := range watch.Levels {
		fields[level] = &texts[i]
	}
	found := p.Fields(n, "thresholds", fields)
	all := []Threshold{}
	for i, level := range watch.Levels { // The most serious first.
		if found[level] == nil {
			continue
		}
		rest := strings.TrimLeft(texts[i], "<>=")
		op := strings.TrimSuffix(texts[i], rest)
		limit, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
		if !slices.Contains([]string{"<", "<=", ">", ">="}, op) || err != nil || math.IsNaN(limit) || math.IsInf(limit, 0) {
			p.Errorf(found[level], "invalid %s, want a comparison with a number, such as '> 90' or '<= 5'", level)
			continue
		}
		all = append(all, Threshold{level, op, limit})
	}
	return all
}

// parseShownValues reads the names of the values of a screen. By default, it has all of them.
func parseShownValues(p *document.Parser, screen, n *yaml.Node, chosen bool, all []Value) []string {
	names := []string{}
	if !chosen {
		for _, v := range all {
			names = append(names, v.Name)
		}
		if len(names) > maxValues {
			p.Errorf(screen, "a screen shows at most %d values, and the configuration has %d: choose them with values", maxValues, len(names))
		}
		return names
	}
	for _, item := range p.Items(n, "values") {
		var name string
		if err := item.Decode(&name); err != nil {
			p.FieldError(item, "values", err)
			continue
		}
		switch {
		case !slices.ContainsFunc(all, func(v Value) bool { return v.Name == name }):
			p.Errorf(item, "unknown value %q", name)
		case slices.Contains(names, name):
			p.Errorf(item, "values has %s twice", name)
		}
		names = append(names, name)
	}
	if len(names) > maxValues {
		p.Errorf(n, "a screen shows at most %d values", maxValues)
	}
	return names
}
