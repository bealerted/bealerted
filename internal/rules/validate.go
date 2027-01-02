package rules

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/query"
)

// resolveByType is used when no data source is configured.
func resolveByType(datasource, groupType string) (string, query.Language, error) {
	switch groupType {
	case "", TypeMetrics:
		return datasource, query.MetricsQL, nil
	case TypeLogs:
		return datasource, query.LogsQL, nil
	case TypeLoki:
		return datasource, query.LogQL, nil
	}
	return datasource, "", UnknownType(groupType)
}

func (p *parser) parseGroup(n *yaml.Node) Group {
	var (
		g                                         Group
		interval                                  document.Duration
		evalOffset, evalDelay, queryOffset        *document.Duration
		labels, headers, notifierHeaders, ruleSet *yaml.Node
	)
	missingData := true
	g.Templates = p.templates
	defer func() { p.Context = "" }()
	// Read the name first: every error of the group mentions it.
	if name := p.Peek(n, "name"); name != "" {
		p.Context = fmt.Sprintf("group %q", name)
	}
	fields := map[string]any{
		"name":             &g.Name,
		"type":             &g.Type,
		"datasource":       &g.Datasource,
		"interval":         &interval,
		"eval_offset":      &evalOffset,
		"eval_delay":       &evalDelay,
		"query_offset":     &queryOffset,
		"eval_alignment":   &g.EvalAlignment,
		"limit":            &g.Limit,
		"concurrency":      &g.Concurrency,
		"labels":           &labels,
		"params":           &g.Params,
		"headers":          &headers,
		"notifier_headers": &notifierHeaders,
		"debug":            &g.Debug,
		"missing_data":     &missingData,
		"rules":            &ruleSet,
	}
	if p.Object {
		// A PrometheusRule may have it. It is only for Thanos.
		fields["partial_response_strategy"] = new(string)
	}
	found := p.Fields(n, "group", fields)
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return g
	}
	if name := document.Resolve(found["name"]); document.IsNull(name) {
		p.Errorf(document.Resolve(n), "the group has no name")
	} else if name.Kind == yaml.ScalarNode && name.Value == "" {
		p.Errorf(name, "the name of the group is empty")
	}
	source, language, err := p.resolve(g.Datasource, g.Type)
	if err != nil {
		at := found["datasource"]
		if at == nil {
			at = found["type"]
		}
		if at == nil {
			at = document.Resolve(n)
		}
		p.Errorf(at, "%w", err)
	}
	g.Datasource = source
	g.IgnoreMissingData = !missingData

	g.Interval = time.Duration(interval)
	g.EvalOffset = (*time.Duration)(evalOffset)
	g.EvalDelay = (*time.Duration)(evalDelay)
	p.NotNegative(found["interval"], "interval", interval < 0)
	p.NotNegative(found["limit"], "limit", g.Limit != nil && *g.Limit < 0)
	p.NotNegative(found["concurrency"], "concurrency", g.Concurrency < 0)
	p.NotNegative(found["query_offset"], "query_offset", queryOffset != nil && *queryOffset < 0)
	if evalOffset != nil && max(*evalOffset, -*evalOffset) > interval {
		p.Errorf(found["eval_offset"], "eval_offset must not be greater than the interval of the group")
	}
	if evalOffset != nil && evalDelay != nil {
		p.Errorf(found["eval_delay"], "eval_delay cannot be used with eval_offset")
	}
	if queryOffset != nil {
		if evalOffset != nil || evalDelay != nil {
			p.Errorf(found["query_offset"], "query_offset cannot be used with eval_offset or eval_delay")
		}
		g.EvalDelay = (*time.Duration)(queryOffset)
	}

	g.Headers = p.Headers(headers, "headers")
	g.NotifierHeaders = p.Headers(notifierHeaders, "notifier_headers")

	seen := map[string]bool{}
	for _, item := range p.Items(ruleSet, "rules") {
		rule := p.parseRule(item, language)
		id := identity(&rule)
		if rule.Name() != "" && seen[id] {
			p.Errorf(item, "rule %q is defined twice in the group, with the same expression and labels", rule.Name())
		}
		seen[id] = true
		g.Rules = append(g.Rules, rule)
	}
	// As in Prometheus and vmalert, only alerting rules have templates.
	var check func(string) error
	if slices.ContainsFunc(g.Rules, func(r Rule) bool { return r.Alert != "" }) {
		check = p.checkLabel
	}
	g.Labels = p.Names(labels, "label", check)
	return g
}

var metricTypes = []string{
	"counter", "gauge", "histogram", "gaugehistogram", "summary", "info", "stateset", "unknown",
}

// parseRule reads a rule. The expression is not checked if the language is
// empty, which means unknown.
func (p *parser) parseRule(n *yaml.Node, language query.Language) Rule {
	var (
		r                             Rule
		wait, keep                    document.Duration
		labels, annotations, metadata *yaml.Node
	)
	defer func(context string) { p.Context = context }(p.Context)
	if name := cmp.Or(p.Peek(n, "alert"), p.Peek(n, "record")); name != "" {
		p.Context += fmt.Sprintf(": rule %q", name)
	}
	before := p.Count()
	found := p.Fields(n, "rule", map[string]any{
		"alert":                &r.Alert,
		"record":               &r.Record,
		"expr":                 &r.Expr,
		"for":                  &wait,
		"keep_firing_for":      &keep,
		"labels":               &labels,
		"annotations":          &annotations,
		"metadata":             &metadata,
		"debug":                &r.Debug,
		"update_entries_limit": &r.UpdateEntriesLimit,
		"missing_data":         &r.MissingData,
	})
	invalid := p.Count() > before
	n = document.Resolve(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return r
	}
	r.For, r.KeepFiringFor = time.Duration(wait), time.Duration(keep)

	switch {
	case r.Alert != "" && r.Record != "":
		p.Errorf(n, "a rule cannot have both alert and record")
	case r.Alert == "" && r.Record == "" && !invalid:
		p.Errorf(n, "a rule must have either alert or record")
	case r.Record != "":
		for _, name := range []string{"for", "keep_firing_for", "annotations"} {
			if !document.IsNull(found[name]) {
				p.Errorf(found[name], "%s is not allowed in a recording rule", name)
			}
		}
		if !utf8.ValidString(r.Record) || strings.ContainsAny(r.Record, "{}") {
			p.Errorf(found["record"], "invalid metric name %q", r.Record)
		}
	}
	p.NotNegative(found["for"], "for", wait < 0)
	p.NotNegative(found["keep_firing_for"], "keep_firing_for", keep < 0)

	if strings.TrimSpace(r.Expr) == "" {
		if !invalid {
			p.Errorf(n, "the rule has no expr")
		}
	} else if language != "" {
		if p.Object && p.work <= maxObjectWork { // Its error is the one of Check.
			work, _ := language.Measure(r.Expr)
			p.work += work
		}
		if p.work > maxObjectWork {
			p.Errorf(found["expr"], "the expressions of this object are too long together")
		} else if err := language.Check(r.Expr); err != nil {
			p.Errorf(found["expr"], "invalid expr: %w", err)
		}
	}

	if r.Alert != "" {
		r.Labels = p.Names(labels, "label", p.checkLabel)
	} else {
		r.Labels = p.Names(labels, "label", nil)
	}
	r.Annotations = p.Names(annotations, "annotation", p.checkAnnotation)
	if !document.IsNull(metadata) {
		if r.Alert != "" {
			p.Errorf(metadata, "metadata is not allowed in an alerting rule")
		}
		meta := p.Fields(metadata, "metadata", map[string]any{
			"help": &r.Metadata.Help,
			"type": &r.Metadata.Type,
			"unit": &r.Metadata.Unit,
		})
		if r.Metadata.Type != "" && !slices.Contains(metricTypes, r.Metadata.Type) {
			p.Errorf(meta["type"], "unknown metric type %q", r.Metadata.Type)
		}
	}
	return r
}

func (p *parser) checkLabel(text string) error {
	_, err := p.templates.ParseLabel(text)
	return err
}

func (p *parser) checkAnnotation(text string) error {
	_, err := p.templates.ParseAnnotation(text)
	return err
}

// identity returns what makes a rule unique in its group.
func identity(r *Rule) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%q %q %q", r.Alert, r.Record, r.Expr)
	for _, name := range slices.Sorted(maps.Keys(r.Labels)) {
		fmt.Fprintf(&b, " %q=%q", name, r.Labels[name])
	}
	return b.String()
}
