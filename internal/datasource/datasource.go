// Package datasource queries VictoriaMetrics, VictoriaLogs, Prometheus and Loki.
package datasource

import (
	"net/url"
	"time"

	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/query"
)

// Type is a kind of data source.
type Type string

// Supported types.
const (
	VictoriaMetrics Type = "victoriametrics"
	VictoriaLogs    Type = "victorialogs"
	Prometheus      Type = "prometheus"
	Loki            Type = "loki"
)

// Language returns the query language, or an empty string if the type is
// unknown.
func (t Type) Language() query.Language {
	switch t {
	case VictoriaMetrics:
		return query.MetricsQL
	case VictoriaLogs:
		return query.LogsQL
	case Prometheus:
		return query.PromQL
	case Loki:
		return query.LogQL
	}
	return ""
}

// Logs tells whether the data source holds logs rather than metrics.
func (t Type) Logs() bool { return t.Language().Logs() }

// Config describes a data source.
type Config struct {
	// Name identifies the data source in the rules.
	Name string
	Type Type
	httpclient.Config
	// Discovery finds the addresses of several servers with the same data, that share the
	// other settings. The URL is nil. It is nil for a single server.
	Discovery *discovery.Config
}

// Query is an expression to evaluate.
type Query struct {
	Expr string
	// Time is the evaluation time.
	Time time.Time
	// Interval is the evaluation interval of the group. VictoriaMetrics uses it
	// as the step. VictoriaLogs reads the logs of this duration before Time,
	// unless the expression has its own time filter.
	Interval time.Duration
	// Step is the time between two results of QueryRange. Zero means the interval.
	Step time.Duration
	// MaxResponse limits the size of an answer, in bytes. Zero means a large default.
	MaxResponse int64
	// Headers are added to those of the data source, and replace the ones with
	// the same name.
	Headers []document.Header
	// Params are additional URL parameters.
	Params url.Values
}

// Result is the answer to a query.
type Result struct {
	Samples []Sample
	// Partial means that some data is missing, because a part of the server is
	// not available. A missing sample does not mean that an alert is resolved.
	Partial bool
	// Warnings come from the server.
	Warnings []string
}

// Sample is the value of a series.
type Sample struct {
	Labels map[string]string
	Value  float64
}
