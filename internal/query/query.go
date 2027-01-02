// Package query checks expressions in the query languages of the data sources.
package query

import (
	"errors"
	"fmt"
	"slices"

	"github.com/VictoriaMetrics/VictoriaLogs/lib/logstorage"
	"github.com/prometheus/prometheus/promql/parser"
)

// Language is a query language.
type Language string

// Supported languages.
const (
	PromQL    Language = "PromQL"
	MetricsQL Language = "MetricsQL"
	LogsQL    Language = "LogsQL"
	LogQL     Language = "LogQL"
)

// Logs tells whether the language is about logs, not metrics.
func (l Language) Logs() bool { return l == LogsQL || l == LogQL }

// Experimental features are accepted: whether they work depends on the feature
// flags of the Prometheus server.
var promql = parser.NewParser(parser.Options{
	EnableExperimentalFunctions: true,
	EnableBinopFillModifiers:    true,
})

// Check returns an error if the expression cannot be used in a rule.
func (l Language) Check(expr string) error {
	switch l {
	case PromQL:
		parsed, err := parsePromQL(expr)
		if err != nil {
			return err
		}
		if t := parsed.Type(); t != parser.ValueTypeVector && t != parser.ValueTypeScalar {
			return fmt.Errorf("the result is a %s, want an instant vector or a scalar", parser.DocumentedType(t))
		}
		return nil
	case MetricsQL:
		_, err := parseMetricsQL(expr)
		return err
	case LogsQL:
		q, err := parseLogsQL(expr)
		if err != nil {
			return err
		}
		labels, err := q.GetStatsLabels()
		if err != nil {
			return err
		}
		if slices.Contains(labels, "_time") {
			return errors.New("the stats pipe must not group by _time: a rule needs a single value per series")
		}
		return nil
	case LogQL:
		return checkLogQL(expr)
	}
	return fmt.Errorf("unknown query language %q", string(l))
}

func parseLogsQL(expr string) (*logstorage.Query, error) {
	if _, err := LogsQL.Measure(expr); err != nil {
		return nil, err
	}
	// The time only matters to run the query.
	return logstorage.ParseStatsQuery(expr, 0)
}

// HasTimeFilter tells whether a LogsQL query selects its own time range.
func HasTimeFilter(expr string) (bool, error) {
	q, err := parseLogsQL(expr)
	if err != nil {
		return false, err
	}
	return q.HasGlobalTimeFilter(), nil
}
