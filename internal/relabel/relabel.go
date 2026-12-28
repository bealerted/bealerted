// Package relabel changes the labels of the alerts before they are sent, or drops alerts.
// Its rules are those of Prometheus, with the additions of VictoriaMetrics.
package relabel

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	prometheus "github.com/prometheus/prometheus/model/relabel"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// Rules are applied in order.
type Rules []*Rule

// Rule changes some labels.
type Rule struct {
	// conditions are alternatives. Without any, the rule always applies.
	conditions []condition
	// config has the settings of all the actions. Prometheus applies those that it knows.
	config prometheus.Config
	// pattern is the expression of the actions that replace all its occurrences.
	pattern *regexp.Regexp
}

// condition has filters that must all match.
type condition []filter

type filter struct {
	label, value string
	pattern      *regexp.Regexp // Nil to compare with the value.
	negative     bool
}

// The actions that only VictoriaMetrics has.
const (
	replaceAll     = "replace_all"
	labelMapAll    = "labelmap_all"
	keepIfEqual    = "keep_if_equal"
	dropIfEqual    = "drop_if_equal"
	keepIfContains = "keep_if_contains"
	dropIfContains = "drop_if_contains"
)

// Apply returns the new labels, or nil if the alert is dropped. It does not change the ones
// it receives.
func (rules Rules) Apply(set map[string]string) map[string]string {
	if len(rules) == 0 {
		return set
	}
	b := labels.NewBuilder(labels.FromMap(set))
	for _, r := range rules {
		if !r.apply(b) {
			return nil
		}
	}
	b.Del("") // A labelmap can give an empty name, which Alertmanager refuses.
	if result := b.Labels(); !result.IsEmpty() {
		return result.Map()
	}
	return nil
}

func (r *Rule) apply(b *labels.Builder) (keep bool) {
	if len(r.conditions) > 0 && !slices.ContainsFunc(r.conditions, func(c condition) bool { return c.match(b) }) {
		return r.config.Action != prometheus.Keep
	}
	values := make([]string, len(r.config.SourceLabels))
	for i, name := range r.config.SourceLabels {
		values[i] = b.Get(string(name))
	}
	switch r.config.Action {
	case replaceAll:
		value := strings.Join(values, r.config.Separator)
		if changed := r.pattern.ReplaceAllString(value, r.config.Replacement); changed != value {
			b.Set(r.config.TargetLabel, changed)
		}
	case labelMapAll:
		// A destination may itself be a source. Remove all the old names
		// before setting the new ones so a later deletion cannot undo a rename.
		var renamed []labels.Label
		b.Labels().Range(func(l labels.Label) {
			if name := r.pattern.ReplaceAllString(l.Name, r.config.Replacement); name != l.Name && model.UTF8Validation.IsValidLabelName(name) {
				b.Del(l.Name)
				renamed = append(renamed, labels.Label{Name: name, Value: l.Value})
			}
		})
		for _, l := range renamed {
			b.Set(l.Name, l.Value)
		}
	case keepIfEqual:
		return equal(values)
	case dropIfEqual:
		return !equal(values)
	case keepIfContains:
		return containsAll(b.Get(r.config.TargetLabel), values)
	case dropIfContains:
		return !containsAll(b.Get(r.config.TargetLabel), values)
	default:
		config := r.config
		if config.Action == prometheus.Replace {
			config.Replacement = references(config.Replacement, b)
		}
		return prometheus.ProcessBuilder(b, &config)
	}
	return true
}

func equal(values []string) bool { return len(slices.Compact(slices.Clone(values))) == 1 }

func containsAll(text string, values []string) bool {
	return !slices.ContainsFunc(values, func(value string) bool { return !strings.Contains(text, value) })
}

var reference = regexp.MustCompile(`\{\{(.*?)\}\}`)

// references replaces {{name}} with the value of the label.
func references(text string, b *labels.Builder) string {
	if !strings.Contains(text, "{{") {
		return text
	}
	return reference.ReplaceAllStringFunc(text, func(found string) string {
		// Not to be taken for a group of the expression.
		return strings.ReplaceAll(b.Get(found[2:len(found)-2]), "$", "$$")
	})
}

func (c condition) match(b *labels.Builder) bool {
	for _, f := range c {
		value := b.Get(f.label)
		matches := value == f.value
		if f.pattern != nil {
			matches = f.pattern.MatchString(value)
		}
		if matches == f.negative {
			return false
		}
	}
	return true
}

// Parse reads a list of rules. It reports the problems to the parser.
func Parse(p *document.Parser, n *yaml.Node, what string) Rules {
	var rules Rules
	for _, item := range p.Items(n, what) {
		if r := parse(p, item, what); r != nil {
			rules = append(rules, r)
		}
	}
	return rules
}

func parse(p *document.Parser, n *yaml.Node, what string) *Rule {
	r := &Rule{config: prometheus.DefaultRelabelConfig}
	c := &r.config
	c.NameValidationScheme = model.UTF8Validation
	var (
		condition, regex *yaml.Node
		action           = string(c.Action)
		sources          []string
	)
	before := p.Count()
	found := p.Fields(n, what, map[string]any{
		"if": &condition, "action": &action, "source_labels": &sources, "separator": &c.Separator, "target_label": &c.TargetLabel,
		"regex": &regex, "modulus": &c.Modulus, "replacement": &c.Replacement,
	})
	if p.Count() > before {
		return nil
	}
	for _, name := range sources {
		if !model.UTF8Validation.IsValidLabelName(name) {
			p.Errorf(found["source_labels"], "invalid label name %q in source_labels", name)
			return nil
		}
		c.SourceLabels = append(c.SourceLabels, model.LabelName(name))
	}
	c.Action = prometheus.Action(strings.ToLower(action))
	at := func(name string) *yaml.Node {
		if found[name] != nil {
			return found[name]
		}
		return n
	}
	if condition != nil {
		conditions, err := parseConditions(condition)
		if err != nil {
			p.Errorf(condition, "invalid if: %w", err)
			return nil
		}
		r.conditions = conditions
	}
	text := ""
	if regex != nil {
		var err error
		if text, err = expression(regex); err == nil {
			if c.Action == replaceAll || c.Action == labelMapAll {
				r.pattern, err = regexp.Compile(text)
			} else {
				c.Regex, err = prometheus.NewRegexp(text)
			}
		}
		if err != nil {
			p.Errorf(regex, "invalid regex: %w", err)
			return nil
		}
	}
	if err := r.check(found); err != nil {
		p.Errorf(at("action"), "%w", err)
		return nil
	}
	return r
}

// check refuses the rules that cannot do what they are written for.
func (r *Rule) check(found map[string]*yaml.Node) error {
	c := r.config
	unused := func(names ...string) error {
		for _, name := range names {
			if found[name] != nil {
				return fmt.Errorf("%s cannot be used with the action %s", name, c.Action)
			}
		}
		return nil
	}
	switch c.Action {
	case replaceAll, labelMapAll:
		if r.pattern == nil {
			return fmt.Errorf("the action %s needs regex", c.Action)
		}
		if c.Action == labelMapAll {
			return unused("source_labels", "separator", "target_label", "modulus")
		}
		if len(c.SourceLabels) == 0 || !model.UTF8Validation.IsValidLabelName(c.TargetLabel) {
			return fmt.Errorf("the action %s needs source_labels and target_label", c.Action)
		}
		return unused("modulus")
	case keepIfEqual, dropIfEqual:
		if len(c.SourceLabels) < 2 {
			return fmt.Errorf("the action %s needs at least two source_labels", c.Action)
		}
		return unused("target_label", "regex", "separator", "modulus", "replacement")
	case keepIfContains, dropIfContains:
		if len(c.SourceLabels) == 0 || c.TargetLabel == "" {
			return fmt.Errorf("the action %s needs source_labels and target_label", c.Action)
		}
		return unused("regex", "separator", "modulus", "replacement")
	case "keep_metrics", "drop_metrics", "graphite":
		return fmt.Errorf("the action %s reads the name of a metric, which alerts do not have", c.Action)
	case prometheus.Keep, prometheus.Drop:
		if len(c.SourceLabels) == 0 && len(r.conditions) == 0 {
			return fmt.Errorf("the action %s needs source_labels or if", c.Action)
		}
		if len(c.SourceLabels) == 0 && found["regex"] != nil {
			return errors.New("regex needs source_labels")
		}
	case prometheus.KeepEqual, prometheus.DropEqual:
		c.Separator = prometheus.DefaultRelabelConfig.Separator // VictoriaMetrics accepts another one.
	case prometheus.Replace, prometheus.HashMod, prometheus.LabelMap, prometheus.LabelDrop, prometheus.LabelKeep, prometheus.Lowercase, prometheus.Uppercase:
	default:
		return fmt.Errorf("unknown action %q", c.Action)
	}
	return c.Validate(model.UTF8Validation)
}

// expression returns a regular expression, or the alternatives of a list.
func expression(n *yaml.Node) (string, error) {
	n = document.Resolve(n)
	switch n.Kind {
	case yaml.ScalarNode:
		if document.IsNull(n) {
			return "", errors.New("it is empty")
		}
		return n.Value, nil
	case yaml.SequenceNode:
		var parts []string
		for _, item := range n.Content {
			if item = document.Resolve(item); item.Kind != yaml.ScalarNode || document.IsNull(item) {
				return "", errors.New("a text or a list of texts is expected")
			}
			parts = append(parts, item.Value)
		}
		if len(parts) > 0 {
			return strings.Join(parts, "|"), nil
		}
	}
	return "", errors.New("a text or a list of texts is expected")
}

// parseConditions reads a selector such as {team="db"}, or a list of alternatives.
func parseConditions(n *yaml.Node) ([]condition, error) {
	n = document.Resolve(n)
	items := []*yaml.Node{n}
	if n.Kind == yaml.SequenceNode {
		items = n.Content
	}
	var conditions []condition
	for _, item := range items {
		if item = document.Resolve(item); item.Kind != yaml.ScalarNode || document.IsNull(item) {
			return nil, errors.New(`a selector such as '{team="db"}' or a list is expected`)
		}
		parsed, err := metricsql.Parse(item.Value)
		if err != nil {
			return nil, err
		}
		selector, ok := parsed.(*metricsql.MetricExpr)
		if !ok {
			return nil, fmt.Errorf(`%q is not a selector such as {team="db"}`, item.Value)
		}
		for _, filters := range selector.LabelFilterss {
			c := make(condition, 0, len(filters))
			for _, f := range filters {
				if f.Label == "__name__" || f.Label == "" {
					return nil, errors.New("alerts have no metric name, only labels")
				}
				one := filter{label: f.Label, value: f.Value, negative: f.IsNegative}
				if f.IsRegexp {
					if one.pattern, err = regexp.Compile("^(?s:" + f.Value + ")$"); err != nil {
						return nil, err
					}
				}
				c = append(c, one)
			}
			conditions = append(conditions, c)
		}
	}
	if len(conditions) == 0 {
		return nil, errors.New("it has no label")
	}
	return conditions, nil
}

// Key identifies a set of labels.
func Key(set map[string]string) string {
	// Keep the temporary slices on the stack for small label sets.
	names := make([]string, 0, 8)
	if len(set) > cap(names) {
		names = make([]string, 0, len(set))
	}
	size := 0
	for name, value := range set {
		names = append(names, name)
		size += len(name) + len(value) + 6 // Two pairs of quotes, an equals sign and a comma.
	}
	slices.Sort(names)
	key := make([]byte, 0, 256)
	if size > cap(key) {
		key = make([]byte, 0, size)
	}
	for _, name := range names {
		key = strconv.AppendQuote(key, name)
		key = append(key, '=')
		key = strconv.AppendQuote(key, set[name])
		key = append(key, ',')
	}
	return string(key)
}
