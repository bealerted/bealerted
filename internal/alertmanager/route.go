package alertmanager

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/prometheus/alertmanager/matcher/parse"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/timeinterval"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/pattern"
)

// route reads a route and its children. The parent gives the values inherited. The
// path of the route describes it in the errors.
func (p *parser) route(n *yaml.Node, path string, parent *Route, root bool) *Route {
	var (
		receiver                                               string
		groupBy, match, matchRE, matchers, routes, routeLabels *yaml.Node
		wait                                                   = document.Duration(parent.GroupWait)
		interval                                               = document.Duration(parent.GroupInterval)
		repeat                                                 = document.Duration(parent.RepeatInterval)
	)
	p.Context = path
	r := &Route{Receiver: parent.Receiver, GroupBy: parent.GroupBy, GroupByAll: parent.GroupByAll, Labels: parent.Labels}
	found := p.Fields(n, "route", map[string]any{
		"receiver":              &receiver,
		"group_by":              &groupBy,
		"group_wait":            &wait,
		"group_interval":        &interval,
		"repeat_interval":       &repeat,
		"match":                 &match,
		"match_re":              &matchRE,
		"matchers":              &matchers,
		"mute_time_intervals":   &r.MuteTimeIntervals,
		"active_time_intervals": &r.ActiveTimeIntervals,
		"continue":              &r.Continue,
		"routes":                &routes,
		"labels":                &routeLabels,
	})
	if receiver != "" {
		r.Receiver = receiver
		if !p.receivers[receiver] {
			p.Errorf(found["receiver"], "unknown receiver %q", receiver)
		}
	}
	p.groupBy(groupBy, r)
	p.NotNegative(found["group_wait"], "group_wait", wait < 0)
	if interval <= 0 {
		p.Errorf(found["group_interval"], "group_interval must be positive")
	}
	if repeat <= 0 {
		p.Errorf(found["repeat_interval"], "repeat_interval must be positive")
	}
	r.GroupWait, r.GroupInterval, r.RepeatInterval = time.Duration(wait), time.Duration(interval), time.Duration(repeat)
	r.Matchers = p.allMatchers(match, matchRE, matchers, "")
	for name, list := range map[string][]string{"mute_time_intervals": r.MuteTimeIntervals, "active_time_intervals": r.ActiveTimeIntervals} {
		for _, interval := range list {
			if _, exists := p.result.TimeIntervals[interval]; !exists {
				p.Errorf(found[name], "unknown time interval %q", interval)
			}
		}
	}
	own := p.Names(routeLabels, "label", nil)
	for name, n := range document.Children(routeLabels) {
		p.templates.check(p, n, "label "+name)
	}
	if len(own) > 0 {
		r.Labels = maps.Clone(parent.Labels)
		if r.Labels == nil {
			r.Labels = map[string]string{}
		}
		maps.Copy(r.Labels, own)
	}

	if root {
		if r.Receiver == "" {
			p.Errorf(n, "receiver is required in the first route")
		}
		for _, name := range []string{"match", "match_re", "matchers", "mute_time_intervals", "active_time_intervals", "continue"} {
			value := document.Resolve(found[name])
			if !document.IsNull(value) && (len(value.Content) > 0 || name == "continue" && r.Continue) {
				p.Errorf(value, "%s is not allowed in the first route, which receives every alert", name)
			}
		}
	}
	for i, child := range p.Items(routes, "routes") {
		r.Routes = append(r.Routes, p.route(child, fmt.Sprintf("%s.routes[%d]", path, i), r, false))
	}
	return r
}

func (p *parser) groupBy(n *yaml.Node, r *Route) {
	if document.IsNull(document.Resolve(n)) {
		return
	}
	names := []string{}
	all := false
	for _, item := range p.Items(n, "group_by") {
		var name string
		if err := item.Decode(&name); err != nil {
			p.FieldError(item, "group_by", err)
			continue
		}
		switch {
		case name == "...":
			all = true
		case !validLabel(name):
			p.Errorf(item, "invalid label name %q in group_by", name)
		case slices.Contains(names, name):
			p.Errorf(item, "label %q is twice in group_by", name)
		default:
			names = append(names, name)
		}
	}
	if all && len(names) > 0 {
		p.Errorf(n, "group_by cannot have both \"...\" and labels")
	}
	r.GroupBy, r.GroupByAll = names, all
}

// allMatchers reads the current format of the matchers and both old ones.
func (p *parser) allMatchers(match, matchRE, matchers *yaml.Node, prefix string) labels.Matchers {
	var all labels.Matchers
	for _, old := range []struct {
		n    *yaml.Node
		name string
		kind labels.MatchType
	}{{match, "match", labels.MatchEqual}, {matchRE, "match_re", labels.MatchRegexp}} {
		values := p.Names(old.n, "label", nil)
		children := document.Children(old.n)
		for name, value := range values {
			if old.kind == labels.MatchRegexp && document.IsNull(document.Resolve(children[name])) {
				p.Errorf(children[name], "%s%s: the expression of %q is missing", prefix, old.name, name)
				continue
			}
			m, err := labels.NewMatcher(old.kind, name, value)
			if err != nil {
				p.Errorf(children[name], "invalid %s%s: %w", prefix, old.name, err)
				continue
			}
			all = append(all, m)
		}
	}
	for _, item := range p.Items(matchers, prefix+"matchers") {
		var text string
		if err := item.Decode(&text); err != nil {
			p.FieldError(item, prefix+"matchers", err)
			continue
		}
		list, err := ParseMatchers(text)
		if err != nil {
			p.Errorf(item, "invalid %smatchers: %w", prefix, err)
			continue
		}
		all = append(all, list...)
	}
	slices.SortStableFunc(all, func(a, b *labels.Matcher) int {
		ms := labels.Matchers{a, b}
		switch {
		case ms.Less(0, 1):
			return -1
		case ms.Less(1, 0):
			return 1
		}
		return 0
	})
	return all
}

// ParseMatchers reads matchers such as a="b", c=~"d.*". It chooses between both formats of Alertmanager like it does: the old
// one is used if the new one refuses the text, or reads something else.
func ParseMatchers(text string) (labels.Matchers, error) {
	current, err := parse.Matchers(text)
	old, oldErr := labels.ParseMatchers(text)
	switch {
	case err != nil && oldErr != nil:
		return nil, oldErr
	case err != nil, oldErr == nil && !reflect.DeepEqual(current, labels.Matchers(old)):
		return old, nil
	}
	return current, nil
}

// ParseMatcher reads a single matcher of a request, without braces, like the API of Alertmanager. It
// chooses the format like ParseMatchers. The budget limits its regular expression.
func ParseMatcher(text string, budget *pattern.Budget) (*labels.Matcher, error) {
	if strings.HasPrefix(strings.TrimSpace(text), "{") {
		return nil, errors.New("want a single matcher, without braces")
	}
	// The same text with = instead of =~ gives the expression without compiling it.
	if equal := withoutPattern(text); equal != text {
		current, err := parse.Matcher(equal)
		old, oldErr := labels.ParseMatcher(equal)
		if err == nil {
			if err := budget.Add("^(?:" + current.Value + ")$"); err != nil {
				return nil, err
			}
		}
		if oldErr == nil && (err != nil || old.Value != current.Value) {
			if err := budget.Add("^(?:" + old.Value + ")$"); err != nil {
				return nil, err
			}
		}
	}
	current, err := parse.Matcher(text)
	old, oldErr := labels.ParseMatcher(text)
	switch {
	case err != nil && oldErr != nil:
		return nil, oldErr
	case err != nil, oldErr == nil && !reflect.DeepEqual(current, old):
		return old, nil
	}
	return current, nil
}

// withoutPattern replaces the sign of a matcher with = if it is the one of a regular expression.
func withoutPattern(text string) string {
	start := 0
	if trimmed := strings.TrimLeftFunc(text, unicode.IsSpace); strings.HasPrefix(trimmed, `"`) { // A name with quotes may have any sign.
		start = len(text) - len(trimmed) + 1
		for start < len(text) && text[start] != '"' {
			if text[start] == '\\' {
				start++
			}
			start++
		}
		start = min(start, len(text))
	}
	i := strings.IndexAny(text[start:], "=!")
	if i < 0 || !strings.HasPrefix(text[start+i+1:], "~") {
		return text
	}
	i += start
	return text[:i] + "=" + text[i+2:]
}

// Match returns the routes that receive an alert: the most precise ones. It returns
// nothing if the route itself does not match, which cannot happen for the first one.
func (r *Route) Match(set model.LabelSet) []*Route {
	if !r.Matchers.Matches(set) {
		return nil
	}
	var all []*Route
	for _, child := range r.Routes {
		matches := child.Match(set)
		all = append(all, matches...)
		if len(matches) > 0 && !child.Continue {
			break
		}
	}
	if len(all) == 0 {
		return []*Route{r}
	}
	return all
}

// GroupLabels returns the labels that identify the group of an alert.
func (r *Route) GroupLabels(all model.LabelSet) model.LabelSet {
	if r.GroupByAll {
		return maps.Clone(all)
	}
	set := model.LabelSet{}
	for _, name := range r.GroupBy {
		if value, exists := all[model.LabelName(name)]; exists {
			set[model.LabelName(name)] = value
		}
	}
	return set
}

// MutedBy returns the names of the time intervals that mute the route.
func (r *Route) MutedBy(intervals *timeinterval.Intervener, now time.Time) []string {
	// The names are checked when the configuration is read.
	var names []string
	if len(r.ActiveTimeIntervals) > 0 {
		if active, _ := intervals.ContainsTime(r.ActiveTimeIntervals, now); !active {
			names = slices.Clone(r.ActiveTimeIntervals)
		}
	}
	_, muted, _ := intervals.Mutes(r.MuteTimeIntervals, now)
	return append(names, muted...)
}
