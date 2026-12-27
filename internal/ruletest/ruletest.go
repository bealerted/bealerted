package ruletest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// Options are the settings of the tests.
type Options struct {
	// Config gives the query language of each group. Without it, the one of the test file is
	// used: PromQL for promtool, MetricsQL for vmalert-tool.
	Config *config.Config
	// Templates are those that the rules can call.
	Templates *template.Set
	// Run chooses the tests by their names. Nil means all of them.
	Run *regexp.Regexp
}

// store holds the series and evaluates the expressions.
type store interface {
	evaluation.Querier
	evaluation.Writer
	load(series []inputSeries, start time.Time, interval time.Duration) error
	// until gives the time of the next evaluations.
	until(at time.Time)
	// flush is called after each group.
	flush()
	samples(ctx context.Context, expr string, at time.Time) ([]sample, error)
	close() error
}

// stores receive all the series, like the servers of remote_write.
type stores map[query.Language]store

func (s stores) Write(series ...remotewrite.Series) {
	for _, one := range s {
		one.Write(series...)
	}
}

// group is a group of rules with its query language.
type group struct {
	file     string
	config   rules.Group
	language query.Language
}

// Run runs the tests of a file. It returns how many tests it ran. The error has all the
// problems, with their position in the file.
func Run(ctx context.Context, path string, options Options) (int, error) {
	p, err := load(path)
	if err != nil {
		return 0, err
	}
	groups, err := p.groups(options)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, t := range p.file.tests {
		if options.Run != nil && !options.Run.MatchString(t.name) {
			continue
		}
		count++
		p.Context = fmt.Sprintf("test %q", t.name)
		if err := p.run(ctx, t, groups, options); err != nil {
			return count, errors.Join(p.Err(), err)
		}
	}
	return count, p.Err()
}

// groups loads the rules, in the order of their evaluation.
func (p *fileParser) groups(options Options) ([]group, error) {
	metrics := query.PromQL
	if p.file.victoria {
		metrics = query.MetricsQL
	}
	// A rule file may have groups of several languages.
	languages := map[string]query.Language{}
	resolve := func(name, groupType string) (string, query.Language, error) {
		if options.Config != nil {
			source, language, err := options.Config.Resolve(name, groupType)
			languages[source] = language
			return source, language, err
		}
		switch groupType {
		case "", rules.TypeMetrics:
			languages["metrics"] = metrics
			return "metrics", metrics, nil
		case rules.TypeLogs:
			languages["logs"] = query.LogsQL
			return "logs", query.LogsQL, nil
		case rules.TypeLoki:
			languages["loki"] = query.LogQL
			return "loki", query.LogQL, nil
		}
		return name, "", rules.UnknownType(groupType)
	}
	var groups []group
	for _, pattern := range p.file.rules {
		files, err := rules.Load(resolve, options.Templates, pattern.path)
		if err != nil {
			if options.Config == nil {
				err = fmt.Errorf("%w\nThe rules are read as %s, the language of this kind of test file: --config gives the one of your data sources", err, metrics)
			}
			p.Errorf(pattern.node, "invalid rule_files: %w", err)
			continue
		}
		for _, f := range files {
			if slices.ContainsFunc(groups, func(g group) bool { return g.file == f.Path }) {
				continue // Two patterns match it.
			}
			for _, g := range f.Groups {
				groups = append(groups, group{f.Path, g, languages[g.Datasource]})
			}
		}
	}
	if err := p.Err(); err != nil {
		return nil, err
	}
	order := map[string]int{}
	for i, g := range p.file.order {
		if !slices.ContainsFunc(groups, func(one group) bool { return one.config.Name == g.name }) {
			p.Errorf(g.node, "unknown group %q in group_eval_order", g.name)
		}
		order[g.name] = i
	}
	slices.SortStableFunc(groups, func(a, b group) int { return order[a.config.Name] - order[b.config.Name] })
	for _, t := range p.file.tests {
		p.Context = fmt.Sprintf("test %q", t.name)
		for _, a := range t.alerts {
			p.checkAlert(a, groups)
		}
	}
	p.Context = ""
	return groups, p.Err()
}

// has tells whether the group has the alerting rule of a test.
func (a *alertTest) has(g *group) bool {
	return (a.group == "" || a.group == g.config.Name) && slices.ContainsFunc(g.config.Rules, func(r rules.Rule) bool { return r.Alert == a.alert })
}

// checkAlert reports a rule that cannot be tested: without it, a test that expects no alert
// would always pass.
func (p *fileParser) checkAlert(a alertTest, groups []group) {
	logs := false
	for _, g := range groups {
		if a.has(&g) {
			if !g.language.Logs() {
				return
			}
			logs = true
		}
	}
	switch {
	case logs:
		p.Errorf(a.node, "the alert %q cannot be tested: its rule is on logs", a.alert)
	case a.group != "":
		p.Errorf(a.node, "the group %q has no alert %q in rule_files", a.group, a.alert)
	default:
		p.Errorf(a.node, "no alert %q in rule_files", a.alert)
	}
}

// running is a group during a test.
type running struct {
	*group
	*evaluation.Group
}

// run runs a test. The failures are reported to the parser, the error is about the program
// itself.
func (p *fileParser) run(ctx context.Context, t test, groups []group, options Options) (err error) {
	external := template.External{Labels: t.externalLabels}
	if options.Config != nil {
		external.URL, external.Path = options.Config.External.URL, options.Config.External.Path
		if external.Labels == nil {
			external.Labels = options.Config.External.Labels
		}
	}
	if t.externalURL != nil {
		external.URL, external.Path = t.externalURL.String(), t.externalURL.Path
	}
	used := map[query.Language]bool{}
	for _, g := range groups {
		used[g.language] = !g.language.Logs()
	}
	for _, e := range t.exprs {
		used[e.language] = true
	}
	start := t.start
	if t.startNode == nil {
		// Those of promtool and vmalert-tool.
		start = time.Unix(0, 0).UTC()
		if used[query.MetricsQL] {
			start = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		}
	} else if used[query.MetricsQL] && start.Before(firstVictoria) {
		p.Errorf(t.startNode, "start_timestamp must not be before 1970-01-02T00:00:00Z with VictoriaMetrics, which does not store this day")
		return nil
	}

	all := stores{}
	defer func() {
		for _, s := range all {
			err = errors.Join(err, s.close())
		}
	}()
	if used[query.PromQL] {
		all[query.PromQL] = newPrometheus(p.file.interval)
	}
	if used[query.MetricsQL] {
		if all[query.MetricsQL], err = newVictoria(ctx, p.file.interval, external.Labels); err != nil {
			delete(all, query.MetricsQL)
			return err
		}
	}
	for _, s := range all {
		if err := s.load(t.series, start, t.interval); err != nil {
			p.Errorf(t.series[0].node, "%w", err)
			return nil
		}
	}

	var list []running
	for i := range groups {
		g := &groups[i]
		if g.language.Logs() {
			continue
		}
		// All the groups are evaluated at the times of the test, one rule after the other.
		c := g.config
		c.Interval, c.EvalOffset, c.EvalDelay, c.EvalAlignment, c.Concurrency = p.file.interval, nil, nil, nil, 1
		one, err := evaluation.NewGroup(g.file, c, evaluation.Options{External: external, Writer: all}, all[g.language], slog.New(slog.DiscardHandler))
		if err != nil {
			return err
		}
		list = append(list, running{g, one})
	}
	if !p.evaluate(ctx, t, list, all, start, external.Labels) {
		return ctx.Err()
	}
	for _, e := range t.exprs {
		got, err := all[e.language].samples(ctx, e.expr, start.Add(e.at))
		if err != nil {
			p.Errorf(e.node, "%q at %s: %w", e.expr, model.Duration(e.at), err)
			continue
		}
		p.compareSamples(e, got)
	}
	return ctx.Err()
}

// evaluate evaluates the groups until the last check, and checks the alerts. It returns false
// if a rule failed, as what follows would be wrong.
func (p *fileParser) evaluate(ctx context.Context, t test, groups []running, all stores, start time.Time, external map[string]string) bool {
	var last time.Duration
	for _, a := range t.alerts {
		last = max(last, a.at)
	}
	for _, e := range t.exprs {
		last = max(last, e.at)
	}
	for at := time.Duration(0); ; at += p.file.interval {
		now := start.Add(at)
		for _, s := range all {
			s.until(now)
		}
		failed := false
		for _, g := range groups {
			g.Eval(ctx, now)
			if ctx.Err() != nil {
				return false
			}
			for _, s := range all {
				s.flush()
			}
			for _, r := range g.Status().Rules {
				if r.LastError != "" {
					p.Errorf(nil, "%s: group %q: rule %q failed at %s: %s", g.file, g.config.Name, r.Config.Name(), model.Duration(at), r.LastError)
					failed = true
				}
			}
		}
		if failed {
			return false
		}
		for _, a := range t.alerts {
			if at <= a.at && a.at-at < p.file.interval {
				p.compareAlerts(a, groups, external)
			}
		}
		if last-at < p.file.interval {
			return true
		}
	}
}

// groupLabel has the name of the group in each alert, as in vmalert.
const groupLabel = "alertgroup"

func (p *fileParser) compareAlerts(a alertTest, groups []running, external map[string]string) {
	var got []expectedAlert
	for _, g := range groups {
		if !a.has(g.group) {
			continue
		}
		for _, rule := range g.Status().Rules {
			if rule.Config.Alert != a.alert {
				continue
			}
			for _, alert := range rule.Alerts {
				if alert.State != evaluation.Firing {
					continue
				}
				set := map[string]string{}
				if a.group != "" {
					// vmalert-tool compares the alerts as they are sent.
					maps.Copy(set, external)
				}
				maps.Copy(set, alert.Labels)
				if set[groupLabel] == g.config.Name && !slices.ContainsFunc(a.expected, func(e expectedAlert) bool { return e.labels[groupLabel] != "" }) {
					// Prometheus does not add it, and vmalert-tool does not ask for it.
					delete(set, groupLabel)
				}
				got = append(got, expectedAlert{set, alert.Annotations})
			}
		}
	}
	missing, extra := difference(a.expected, got, func(a, b expectedAlert) bool {
		return maps.Equal(a.labels, b.labels) && maps.Equal(a.annotations, b.annotations)
	})
	p.report(a.node, fmt.Sprintf("alert %q at %s", a.alert, model.Duration(a.at)), "firing", texts(missing), texts(extra))
}

func (p *fileParser) compareSamples(e exprTest, got []sample) {
	missing, extra := difference(e.expected, got, func(a, b sample) bool {
		return labels.Equal(a.labels, b.labels) && p.sameValue(a, b)
	})
	p.report(e.node, fmt.Sprintf("%q at %s", e.expr, model.Duration(e.at)), "given", texts(missing), texts(extra))
}

func (p *fileParser) sameValue(a, b sample) bool {
	if a.histogram != nil || b.histogram != nil {
		return a.histogram != nil && b.histogram != nil && histogramText(a.histogram) == histogramText(b.histogram)
	}
	x, y := a.value, b.value
	return x == y || math.IsNaN(x) && math.IsNaN(y) || p.file.fuzzy && (math.Nextafter(x, math.Inf(-1)) == y || math.Nextafter(x, math.Inf(1)) == y)
}

// difference returns the items that are only in one of the lists.
func difference[T any](expected, got []T, same func(a, b T) bool) (missing, extra []T) {
	extra = slices.Clone(got)
	for _, one := range expected {
		if i := slices.IndexFunc(extra, func(other T) bool { return same(one, other) }); i >= 0 {
			extra = slices.Delete(extra, i, i+1)
			continue
		}
		missing = append(missing, one)
	}
	return missing, extra
}

func texts[T fmt.Stringer](list []T) []string {
	all := make([]string, len(list))
	for i, one := range list {
		all[i] = one.String()
	}
	slices.Sort(all)
	return all
}

func (p *fileParser) report(n *yaml.Node, what, verb string, missing, extra []string) {
	if len(missing)+len(extra) == 0 {
		return
	}
	var b strings.Builder
	b.WriteString(what)
	for _, text := range missing {
		fmt.Fprintf(&b, "\n    expected, not %s: %s", verb, text)
	}
	for _, text := range extra {
		fmt.Fprintf(&b, "\n    %s, not expected: %s", verb, text)
	}
	p.Errorf(n, "%s", b.String())
}

func (a expectedAlert) String() string {
	return labels.FromMap(a.labels).String() + ", annotations: " + labels.FromMap(a.annotations).String()
}

func (s sample) String() string {
	if s.histogram != nil {
		return s.labels.String() + " " + histogramText(s.histogram)
	}
	return s.labels.String() + " " + strconv.FormatFloat(s.value, 'g', -1, 64)
}

// histogramText ignores the hint about the resets of a counter, which depends on how the
// samples are stored.
func histogramText(h *histogram.FloatHistogram) string {
	h = h.Copy()
	h.CounterResetHint = histogram.UnknownCounterReset
	return h.TestExpression()
}
