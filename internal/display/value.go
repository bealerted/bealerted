package display

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/measure"
	"github.com/bealerted/bealerted/internal/watch"
)

// maxValues is how many values a screen has room for.
const maxValues = 8

// Value is a number from a query, for the screens.
type Value struct {
	measure.Measure
	// Thresholds have the most serious level first.
	Thresholds []Threshold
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

// measures are those that a screen shows: the others are not read.
func (c *Config) measures() []measure.Measure {
	var all []measure.Measure
	for _, one := range c.Values {
		if slices.ContainsFunc(c.Screens, func(s Screen) bool { return slices.Contains(s.Values, one.Name) }) {
			all = append(all, one.Measure)
		}
	}
	return all
}

// values returns what is known of the values, by name.
func (c *Config) values(known map[string]measure.Reading) map[string]ValueView {
	all := map[string]ValueView{}
	for _, v := range c.Values {
		r, exists := known[v.Name]
		if !exists {
			continue
		}
		one := ValueView{Name: v.Name, Title: v.Title, Unit: v.Unit, Decimals: v.Decimals, State: r.State, Since: r.Since, Value: r.Number, Thresholds: v.Thresholds}
		if r.Number != nil {
			if i := slices.IndexFunc(v.Thresholds, func(t Threshold) bool { return t.reached(*r.Number) }); i >= 0 {
				one.Threshold = &v.Thresholds[i]
			}
		}
		if r.Points != nil {
			one.Graph = &Graph{Seconds: v.Graph.Seconds(), Points: r.Points}
		}
		all[v.Name] = one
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
		v := Value{Measure: measure.Measure{Interval: refresh}, Thresholds: []Threshold{}}
		var thresholds *yaml.Node
		found := v.Parse(p, item, "value", sources, refresh, map[string]any{"name": &v.Name, "thresholds": &thresholds})
		if found == nil {
			continue
		}
		if p.Required(item, found, "name", v.Name) && slices.ContainsFunc(all, func(other Value) bool { return other.Name == v.Name }) {
			p.Errorf(item, "value %q is defined twice", v.Name)
		}
		v.Title = cmp.Or(v.Title, v.Name)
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
