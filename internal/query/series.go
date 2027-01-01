package query

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql/parser"
)

// maxNeeds limits the combinations of an expression with many "or".
const maxNeeds = 100

// maxSeries is how many series these combinations may have together.
const maxSeries = 1000

// jobLabel and instanceLabel tell which exporter gives a series.
const (
	jobLabel      = "job"
	instanceLabel = "instance"
)

// Series is what an expression reads: the series that match a selector.
type Series struct {
	// Selector is the one of the expression, without its range, offset and time.
	Selector string
	// Window is how far in the past the expression looks. It may be zero.
	Window time.Duration
	// exporter has the filters that tell which metric of which exporter it is, and whether they
	// have a job. Several ones are alternatives.
	exporter []exporterFilters
}

type exporterFilters struct {
	text   []string
	hasJob bool
}

// Need is a list of alternatives: without any series of all of them, the expression gives
// nothing, whatever the values are.
type Need []Series

// Needs returns what an expression cannot work without. What may be empty on purpose is left out:
// the right side of "unless", what is in absent(), an "or" with something that always exists.
// LogsQL has none, as it is normal that nothing is logged.
func (l Language) Needs(expr string) ([]Need, error) {
	switch l {
	case PromQL:
		parsed, err := parsePromQL(expr)
		if err != nil {
			return nil, err
		}
		return promNeeds(parsed, 0), nil
	case MetricsQL:
		parsed, err := parseMetricsQL(expr)
		if err != nil {
			return nil, err
		}
		return metricsNeeds(parsed, 0), nil
	case LogsQL, LogQL:
		return nil, nil
	}
	return nil, fmt.Errorf("unknown query language %q", string(l))
}

// Any selects something if one of the series has a sample in the window.
func (s Series) Any(window time.Duration) string {
	return "count(last_over_time(" + s.Selector + seconds(window) + "))"
}

// Now selects something if one of the series exists.
func (s Series) Now() string { return "count(" + s.Selector + ")" }

// Jobs selects the jobs of the series of the window.
func (s Series) Jobs(window time.Duration) string {
	return "count by (" + jobLabel + ") (last_over_time(" + s.Selector + seconds(window) + "))"
}

// Exporter selects something if the exporters of these jobs still give the metric, with any other
// label. Without jobs, all the exporters count.
func (s Series) Exporter(jobs []string, window time.Duration) string {
	var all []string
	for _, one := range s.exporter {
		filters := slices.Clone(one.text)
		if !one.hasJob && len(jobs) > 0 {
			quoted := make([]string, len(jobs))
			for i, job := range jobs {
				quoted[i] = regexp.QuoteMeta(job)
			}
			filters = append(filters, jobLabel+"=~"+strconv.Quote(strings.Join(quoted, "|")))
		}
		all = append(all, strings.Join(filters, ","))
	}
	return "count(last_over_time({" + strings.Join(all, " or ") + "}" + seconds(window) + "))"
}

func seconds(d time.Duration) string {
	return "[" + strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10) + "s]"
}

// newExporter keeps the filters that do not depend on what the exporter counts: an error code that
// no longer happens is not a stopped exporter. Without any, all the filters stay.
func newExporter(names, texts []string) exporterFilters {
	var kept exporterFilters
	for i, name := range names {
		if name == model.MetricNameLabel || name == jobLabel || name == instanceLabel {
			kept.text = append(kept.text, texts[i])
			kept.hasJob = kept.hasJob || name == jobLabel
		}
	}
	if !slices.Contains(names, model.MetricNameLabel) {
		kept.text = texts
	}
	return kept
}

// ownSeries tells whether the metric is one of those that only exist during an alert.
func ownSeries(name string) bool { return name == "ALERTS" || name == "ALERTS_FOR_STATE" }

func isAbsent(function string) bool { return function == "absent" || function == "absent_over_time" }

// either returns what is needed if one of two sides is enough. A side without any need always
// gives something.
func either(a, b []Need) []Need {
	if len(a) == 0 || len(b) == 0 || len(a)*len(b) > maxNeeds || len(b)*seriesOf(a)+len(a)*seriesOf(b) > maxSeries {
		return nil
	}
	var all []Need
	for _, x := range a {
		for _, y := range b {
			all = append(all, append(slices.Clone(x), y...))
		}
	}
	return all
}

func seriesOf(needs []Need) int {
	all := 0
	for _, need := range needs {
		all += len(need)
	}
	return all
}

// binary returns the needs of an operator. A side that has a default value may be missing.
func binary(op string, left, right []Need, defaultLeft, defaultRight bool) []Need {
	switch strings.ToLower(op) {
	case "or", "default":
		return either(left, right)
	case "unless", "ifnot":
		return left
	}
	switch {
	case defaultLeft && defaultRight:
		return either(left, right)
	case defaultLeft:
		return right
	case defaultRight:
		return left
	}
	return append(slices.Clone(left), right...)
}

func promNeeds(e parser.Expr, window time.Duration) []Need {
	switch e := e.(type) {
	case *parser.VectorSelector:
		if ownSeries(e.Name) {
			return nil
		}
		names, texts := make([]string, len(e.LabelMatchers)), make([]string, len(e.LabelMatchers))
		for i, m := range e.LabelMatchers {
			names[i], texts[i] = m.Name, m.String()
			if m.Name == model.MetricNameLabel && m.Type == labels.MatchEqual && ownSeries(m.Value) {
				return nil
			}
		}
		plain := parser.VectorSelector{Name: e.Name, LabelMatchers: e.LabelMatchers}
		return []Need{{{Selector: plain.String(), Window: window, exporter: []exporterFilters{newExporter(names, texts)}}}}
	case *parser.MatrixSelector:
		return promNeeds(e.VectorSelector, window+e.Range)
	case *parser.SubqueryExpr:
		return promNeeds(e.Expr, window+e.Range)
	case *parser.ParenExpr:
		return promNeeds(e.Expr, window)
	case *parser.StepInvariantExpr:
		return promNeeds(e.Expr, window)
	case *parser.UnaryExpr:
		return promNeeds(e.Expr, window)
	case *parser.AggregateExpr:
		all := promNeeds(e.Expr, window)
		if e.Param != nil {
			all = append(all, promNeeds(e.Param, window)...)
		}
		return all
	case *parser.BinaryExpr:
		var defaultLeft, defaultRight bool
		if e.VectorMatching != nil {
			defaultLeft, defaultRight = e.VectorMatching.FillValues.LHS != nil, e.VectorMatching.FillValues.RHS != nil
		}
		return binary(e.Op.String(), promNeeds(e.LHS, window), promNeeds(e.RHS, window), defaultLeft, defaultRight)
	case *parser.Call:
		if isAbsent(e.Func.Name) {
			return nil
		}
		args := e.Args
		if e.Func.Name == "info" && len(args) > 1 {
			args = args[:1] // The other one only chooses labels to add.
		}
		var all []Need
		for _, arg := range args {
			all = append(all, promNeeds(arg, window)...)
		}
		return all
	}
	return nil
}

func metricsNeeds(e metricsql.Expr, window time.Duration) []Need {
	switch e := e.(type) {
	case *metricsql.MetricExpr:
		one := Series{Selector: string(e.AppendString(nil)), Window: window}
		for _, filters := range e.LabelFilterss {
			names, texts := make([]string, len(filters)), make([]string, len(filters))
			for i, f := range filters {
				if f.Label == model.MetricNameLabel && !f.IsNegative && !f.IsRegexp && ownSeries(f.Value) {
					return nil
				}
				names[i], texts[i] = f.Label, string(f.AppendString(nil))
			}
			one.exporter = append(one.exporter, newExporter(names, texts))
		}
		if len(one.exporter) == 0 {
			return nil // {} is an empty value.
		}
		return []Need{{one}}
	case *metricsql.RollupExpr:
		if e.Window != nil {
			window += time.Duration(e.Window.Duration(time.Minute.Milliseconds())) * time.Millisecond
		}
		return metricsNeeds(e.Expr, window)
	case *metricsql.AggrFuncExpr:
		return metricsArgs(e.Args, window)
	case *metricsql.BinaryOpExpr:
		return binary(e.Op, metricsNeeds(e.Left, window), metricsNeeds(e.Right, window), e.FillLeft != nil, e.FillRight != nil)
	case *metricsql.FuncExpr:
		name := strings.ToLower(e.Name)
		if isAbsent(name) {
			return nil
		}
		if (name == "union" || name == "") && len(e.Args) > 0 {
			all := metricsNeeds(e.Args[0], window)
			for _, arg := range e.Args[1:] {
				all = either(all, metricsNeeds(arg, window))
			}
			return all
		}
		return metricsArgs(e.Args, window)
	}
	return nil
}

func metricsArgs(args []metricsql.Expr, window time.Duration) []Need {
	var all []Need
	for _, arg := range args {
		all = append(all, metricsNeeds(arg, window)...)
	}
	return all
}
