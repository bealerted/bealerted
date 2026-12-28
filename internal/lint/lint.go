// Package lint finds the rules that are valid, but that wake someone up for nothing, or without
// telling enough.
package lint

import (
	"fmt"
	"slices"
	"time"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/rules"
)

// Checks are the names of what is looked for.
const (
	// For is an alert that fires at once.
	For = "for"
	// Level is an alert that does not tell how urgent it is.
	Level = "level"
	// Description is an alert that does not tell what happens.
	Description = "description"
	// LastValues is an expression that only uses the last two values.
	LastValues = "last_values"
	// SingleEvent is an alert for a single error.
	SingleEvent = "single_event"
	// LowTraffic is a ratio that means nothing without enough events.
	LowTraffic = "low_traffic"
	// ShortRange is a range that does not cover the time between two evaluations.
	ShortRange = "short_range"
)

// Checks has all of them, in the order of the reports.
var Checks = []string{For, Level, Description, LastValues, SingleEvent, LowTraffic, ShortRange}

// longEnough is how much time an expression must look at to not need any "for".
const longEnough = 5 * time.Minute

// Options change what is reported.
type Options struct {
	// Disabled are the checks that are not done.
	Disabled []string
	// Interval is the one of the groups without their own. Zero means that it is unknown.
	Interval time.Duration
	// Labels are added to all the alerts.
	Labels map[string]string
	// Language returns the one of a group.
	Language func(g *rules.Group) query.Language
}

// Weakness is something to improve in a rule.
type Weakness struct {
	Line, Column int
	Group, Rule  string
	Check, Text  string
}

// File looks at the alerting rules of a valid file. The data is its content, whose comments can turn
// checks off. It also returns how many alerting rules there are. The error tells the comments with an
// unknown check.
func File(file rules.File, data []byte, options Options) ([]Weakness, int, error) {
	places := findPlaces(file.Path, data)
	ignored, err := places.comments(file.Path, data)
	var list []Weakness
	count := 0
	written := 0
	for n := range file.Groups {
		g := &file.Groups[n]
		if g.Objective != nil {
			continue // Nobody wrote its rules.
		}
		i := written // Its place among the groups of the file.
		written++
		for j := range g.Rules {
			r := &g.Rules[j]
			if r.Alert == "" {
				continue
			}
			count++
			at := place{group: i, rule: j}
			for _, check := range Checks {
				if slices.Contains(options.Disabled, check) || ignored(at, check) {
					continue
				}
				if text := look(check, g, r, options); text != "" {
					line, column := places.position(at)
					list = append(list, Weakness{line, column, g.Name, r.Alert, check, text})
				}
			}
		}
	}
	return list, count, err
}

// look returns what is wrong, or nothing.
func look(check string, g *rules.Group, r *rules.Rule, options Options) string {
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			return r.Labels[name] != "" || g.Labels[name] != "" || options.Labels[name] != ""
		})
	}
	switch check {
	case Level:
		if !has("level", "severity") {
			return "it has no label level or severity: neither people nor routes know how urgent it is"
		}
		return ""
	case Description:
		if r.Annotations["summary"] == "" && r.Annotations["description"] == "" {
			return "it has no annotation summary or description: the message does not tell what happens"
		}
		return ""
	}
	shape, ok := options.Language(g).Shape(r.Expr)
	if !ok {
		return ""
	}
	interval := g.Interval
	if interval == 0 {
		interval = options.Interval
	}
	switch check {
	case For:
		if r.For == 0 && shape.Reads && shape.Shortest < longEnough {
			return "it fires at the first evaluation that finds the problem, even if it only lasts a few seconds: add for, such as for: 5m"
		}
	case LastValues:
		if shape.LastTwo != "" {
			return shape.LastTwo + " only uses the last two values, so that a single jump is enough: use a function that uses the whole range, such as rate"
		}
	case SingleEvent:
		// With a longer "for", the event leaves the range before the alert fires.
		if shape.OneEvent && r.For < shape.Range {
			return "a single event is enough to fire: compare with more than 0, unless each one needs someone"
		}
	case LowTraffic:
		if shape.Ratio {
			return `it only looks at a ratio: with few events, a single one can be 100%. Also ask for enough of them, such as "and sum(rate(requests_total[5m])) > 1"`
		}
	case ShortRange:
		if shape.Range > 0 && shape.Range < interval {
			return fmt.Sprintf("it looks at the last %s, but only every %s: it does not see what happens in between", model.Duration(shape.Range), model.Duration(interval))
		}
	}
	return ""
}

// place is a rule of a file, or a whole group if the rule is -1.
type place struct{ group, rule int }

type position struct {
	place
	line, column int
}

type places []position

// findPlaces returns the groups and the rules in the order of the file.
func findPlaces(path string, data []byte) places {
	var all places
	group := 0
	document.NewParser(path).Read(data, func(root *yaml.Node) {
		for _, g := range items(root, "groups") {
			all = append(all, position{place{group, -1}, g.Line, g.Column})
			for i, r := range items(g, "rules") {
				all = append(all, position{place{group, i}, r.Line, r.Column})
			}
			group++
		}
	})
	return all
}

func items(n *yaml.Node, name string) []*yaml.Node {
	if list := document.Resolve(document.Children(n)[name]); list != nil {
		return list.Content
	}
	return nil
}

func (p places) position(at place) (line, column int) {
	for _, one := range p {
		if one.place == at {
			return one.line, one.column
		}
	}
	return 0, 0
}
