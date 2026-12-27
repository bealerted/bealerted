// Package ruletest runs the unit tests of rules, in the formats of promtool and
// vmalert-tool: series are written, the rules are evaluated, and their alerts and series are
// compared to those expected.
package ruletest

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/query"
)

// file is a test file.
type file struct {
	rules []pattern
	// interval is the time between two evaluations of all the groups.
	interval time.Duration
	// fuzzy accepts a difference in the last bit of a value.
	fuzzy bool
	order []orderedGroup
	tests []test
	// victoria tells that the file is for vmalert-tool: it has fields that promtool refuses.
	victoria bool
}

// pattern names rule files.
type pattern struct {
	path string
	node *yaml.Node
}

type orderedGroup struct {
	name string
	node *yaml.Node
}

// test is a set of series, and what is expected from them.
type test struct {
	name string
	// interval is the time between two samples of the series.
	interval time.Duration
	// start is zero if it is not set.
	start          time.Time
	startNode      *yaml.Node
	series         []inputSeries
	alerts         []alertTest
	exprs          []exprTest
	externalLabels map[string]string
	externalURL    *url.URL
}

type inputSeries struct {
	labels labels.Labels
	values []parser.SequenceValue
	node   *yaml.Node
}

// alertTest has the alerts of a rule that must fire at a time.
type alertTest struct {
	at time.Duration
	// group is empty in the files of promtool.
	group, alert string
	expected     []expectedAlert
	node         *yaml.Node
}

type expectedAlert struct{ labels, annotations map[string]string }

type exprTest struct {
	at       time.Duration
	language query.Language
	expr     string
	expected []sample
	node     *yaml.Node
}

// sample is a result of an expression.
type sample struct {
	labels    labels.Labels
	value     float64
	histogram *histogram.FloatHistogram
}

type fileParser struct {
	*document.Parser
	file file
}

// syntax reads the series. The names and the values are the same in both languages.
var syntax = parser.NewParser(parser.Options{})

func load(path string) (*fileParser, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	p := &fileParser{Parser: document.NewParser(path)}
	documents := 0
	p.Read(data, func(root *yaml.Node) {
		if documents++; documents > 1 {
			p.Errorf(root, "only one YAML document is expected")
			return
		}
		p.root(root, filepath.Dir(path))
	})
	if documents == 0 && p.Count() == 0 {
		p.Errorf(nil, "the file is empty")
	}
	return p, p.Err()
}

// Check reads a file without running its tests, and returns how many it has.
func Check(path string) (int, error) {
	p, err := load(path)
	if err != nil {
		return 0, err
	}
	return len(p.file.tests), nil
}

func (p *fileParser) root(n *yaml.Node, directory string) {
	var ruleFiles, order, tests *yaml.Node
	interval := document.Duration(time.Minute)
	found := p.Fields(n, "test file", map[string]any{
		"rule_files": &ruleFiles, "evaluation_interval": &interval, "group_eval_order": &order, "fuzzy_compare": &p.file.fuzzy, "tests": &tests,
	})
	p.positive(found, "evaluation_interval", interval)
	p.file.interval = time.Duration(interval)
	for _, item := range p.Items(ruleFiles, "rule_files") {
		path := p.text(item, "rule_files")
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(directory, path)
		}
		p.file.rules = append(p.file.rules, pattern{path, item})
	}
	if len(p.Items(tests, "tests")) == 0 {
		p.Errorf(document.Resolve(n), "tests is required")
	}
	seen := map[string]bool{}
	for _, item := range p.Items(order, "group_eval_order") {
		name := p.text(item, "group_eval_order")
		if seen[name] {
			p.Errorf(item, "the group %q is repeated in group_eval_order", name)
		}
		seen[name] = true
		p.file.order = append(p.file.order, orderedGroup{name, item})
	}
	for i, item := range p.Items(tests, "tests") {
		p.file.tests = append(p.file.tests, p.test(item, i))
	}
}

func (p *fileParser) text(n *yaml.Node, what string) string {
	var text string
	if err := n.Decode(&text); err != nil {
		p.FieldError(n, what, err)
	} else if text == "" {
		p.Errorf(n, "%s must not have an empty text", what)
	}
	return text
}

func (p *fileParser) positive(found map[string]*yaml.Node, name string, value document.Duration) {
	if value <= 0 {
		p.Errorf(found[name], "%s must be positive", name)
	}
}

func (p *fileParser) test(n *yaml.Node, index int) test {
	t := test{name: p.Peek(n, "name")}
	if t.name == "" {
		t.name = "#" + strconv.Itoa(index+1)
	}
	p.Context = fmt.Sprintf("test %q", t.name)
	defer func() { p.Context = "" }()
	var (
		name, address                                      string
		start, series, alerts, promql, metricsql, external *yaml.Node
	)
	interval := document.Duration(p.file.interval)
	found := p.Fields(n, "test", map[string]any{
		"name": &name, "interval": &interval, "start_timestamp": &start, "input_series": &series, "alert_rule_test": &alerts,
		"promql_expr_test": &promql, "metricsql_expr_test": &metricsql, "external_labels": &external, "external_url": &address,
	})
	if p.file.interval > 0 {
		p.positive(found, "interval", interval)
	}
	t.interval = time.Duration(interval)
	t.externalLabels = p.Names(external, "label", nil)
	if address != "" {
		var err error
		if t.externalURL, err = url.Parse(address); err != nil {
			p.Errorf(found["external_url"], "invalid external_url")
		}
	}
	if !document.IsNull(start) {
		t.start, t.startNode = p.start(start), start
	}
	seen := map[string]bool{}
	for _, item := range p.Items(series, "input_series") {
		one, ok := p.series(item)
		if !ok {
			continue
		}
		if key := one.labels.String(); seen[key] {
			p.Errorf(item, "the series %s is repeated: only one would be used", key)
		} else {
			seen[key] = true
		}
		t.series = append(t.series, one)
	}
	for _, item := range p.Items(alerts, "alert_rule_test") {
		t.alerts = append(t.alerts, p.alert(item))
	}
	for _, item := range p.Items(promql, "promql_expr_test") {
		t.exprs = append(t.exprs, p.expr(item, query.PromQL))
	}
	for _, item := range p.Items(metricsql, "metricsql_expr_test") {
		p.file.victoria = true
		t.exprs = append(t.exprs, p.expr(item, query.MetricsQL))
	}
	return t
}

// start reads a Unix timestamp or a date.
func (p *fileParser) start(n *yaml.Node) time.Time {
	text := document.Resolve(n).Value
	if seconds, err := strconv.ParseFloat(text, 64); err == nil && math.Abs(seconds) < 1e11 {
		return time.UnixMilli(int64(math.Round(seconds * 1000))).UTC()
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		p.Errorf(n, "invalid start_timestamp, want a Unix timestamp or a date such as 2026-01-31T08:00:00Z")
	}
	return at.UTC()
}

func (p *fileParser) series(n *yaml.Node) (inputSeries, bool) {
	var name, values string
	p.Fields(n, "input_series", map[string]any{"series": &name, "values": &values})
	if name == "" || values == "" {
		p.Errorf(document.Resolve(n), "series and values are required")
		return inputSeries{}, false
	}
	set, sequence, err := syntax.ParseSeriesDesc(name + " " + values)
	if err != nil {
		p.Errorf(n, "invalid series: %w", err)
		return inputSeries{}, false
	}
	return inputSeries{set, sequence, n}, true
}

func (p *fileParser) alert(n *yaml.Node) alertTest {
	var (
		at       *document.Duration
		expected *yaml.Node
	)
	a := alertTest{node: n}
	found := p.Fields(n, "alert_rule_test", map[string]any{"eval_time": &at, "groupname": &a.group, "alertname": &a.alert, "exp_alerts": &expected})
	if a.alert == "" {
		p.Errorf(document.Resolve(n), "alertname is required")
	}
	if a.group != "" {
		p.file.victoria = true
	}
	a.at = p.evalTime(n, found, at)
	for _, item := range p.Items(expected, "exp_alerts") {
		var names, annotations *yaml.Node
		p.Fields(item, "exp_alerts", map[string]any{"exp_labels": &names, "exp_annotations": &annotations})
		one := expectedAlert{p.Names(names, "label", nil), p.Names(annotations, "annotation", nil)}
		if one.labels == nil {
			one.labels = map[string]string{}
		}
		one.labels["alertname"] = a.alert
		a.expected = append(a.expected, one)
	}
	return a
}

func (p *fileParser) evalTime(n *yaml.Node, found map[string]*yaml.Node, at *document.Duration) time.Duration {
	if at == nil {
		if found["eval_time"] == nil {
			p.Errorf(document.Resolve(n), "eval_time is required")
		}
		return 0
	}
	p.NotNegative(found["eval_time"], "eval_time", *at < 0)
	return time.Duration(*at)
}

func (p *fileParser) expr(n *yaml.Node, language query.Language) exprTest {
	var (
		at       *document.Duration
		expected *yaml.Node
	)
	e := exprTest{language: language, node: n}
	found := p.Fields(n, "expression test", map[string]any{"eval_time": &at, "expr": &e.expr, "exp_samples": &expected})
	e.at = p.evalTime(n, found, at)
	if e.expr == "" {
		p.Errorf(document.Resolve(n), "expr is required")
	} else if err := language.Check(e.expr); err != nil {
		p.Errorf(found["expr"], "invalid expr: %w", err)
	}
	for _, item := range p.Items(expected, "exp_samples") {
		var names, native string
		one := sample{labels: labels.EmptyLabels()}
		p.Fields(item, "exp_samples", map[string]any{"labels": &names, "value": &one.value, "histogram": &native})
		if names != "" {
			set, err := syntax.ParseMetric(names)
			if err != nil {
				p.Errorf(item, "invalid labels: %w", err)
			}
			one.labels = set
		}
		if native != "" {
			var err error
			if one.histogram, err = parseHistogram(native); err != nil {
				p.Errorf(item, "invalid histogram: %w", err)
			}
		}
		e.expected = append(e.expected, one)
	}
	return e
}

func parseHistogram(text string) (*histogram.FloatHistogram, error) {
	_, values, err := syntax.ParseSeriesDesc("{} " + text)
	if err != nil {
		return nil, err
	}
	if len(values) != 1 || values[0].Histogram == nil {
		return nil, errors.New("a single native histogram is expected")
	}
	return values[0].Histogram, nil
}
