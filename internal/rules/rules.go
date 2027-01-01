// Package rules loads and validates alerting and recording rules written in
// the Prometheus and vmalert file format.
package rules

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/files"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/template"
)

// File is a rule file.
type File struct {
	Path   string
	Groups []Group
	// Owner is who writes the rules, if it is not who runs the program: the texts of an owner have limits
	// together. It is a namespace of Kubernetes.
	Owner string
}

// Group is a set of rules evaluated together, at the same interval.
type Group struct {
	Name string
	// Type is the type of the group in vmalert: prometheus for metrics, vlogs for
	// logs. It may be empty.
	Type string
	// Datasource is the name of the data source to query. It is only empty when
	// the rules are loaded without a Resolver.
	Datasource string
	// Interval is the evaluation interval. Zero means the global default.
	Interval time.Duration
	// EvalOffset aligns the evaluations on this offset within the interval.
	// Nil when it is not set.
	EvalOffset *time.Duration
	// EvalDelay is how far in the past the rules are evaluated: eval_delay in
	// vmalert, query_offset in Prometheus. Nil means the global default.
	EvalDelay *time.Duration
	// EvalAlignment aligns the query time with the interval. Nil means the
	// global default.
	EvalAlignment *bool
	// Limit is the maximum number of alerts or series that a rule may produce.
	// Nil means the global default, zero means no limit.
	Limit *int
	// Concurrency is the number of rules evaluated at the same time. Zero means
	// the default.
	Concurrency int
	// Labels are added to every rule of the group.
	Labels map[string]string
	// Params are URL parameters added to every query.
	Params map[string][]string
	// Headers are HTTP headers added to every query.
	Headers []Header
	// NotifierHeaders are HTTP headers added to every notification.
	NotifierHeaders []Header
	Debug           bool
	// IgnoreMissingData tells that rules without data are normal in this group.
	IgnoreMissingData bool
	Rules             []Rule
	// Templates are those of the files, that the rules can call.
	Templates *template.Set
	// Objective is the one that the rules were made for. Nil for the groups of a file.
	Objective *Objective
}

// Header is an HTTP header.
type Header = document.Header

// Error is a problem found in a rule file.
type Error = document.Error

// Rule is either an alerting rule (Alert is set) or a recording rule (Record is
// set).
type Rule struct {
	Alert  string
	Record string
	// Expr is the PromQL or MetricsQL expression.
	Expr string
	// For is how long the expression must match before the alert fires.
	For time.Duration
	// KeepFiringFor is how long the alert keeps firing once the expression does
	// not match anymore.
	KeepFiringFor time.Duration
	Labels        map[string]string
	Annotations   map[string]string
	// Metadata describes the metric produced by a recording rule.
	Metadata Metadata
	// Debug overrides the setting of the group. Nil when it is not set.
	Debug *bool
	// UpdateEntriesLimit is the number of past states kept in memory. Nil means
	// the global default.
	UpdateEntriesLimit *int
	// MissingData tells whether a rule that no longer finds its data is a problem. Nil means yes,
	// unless the group says otherwise.
	MissingData *bool
}

// Name returns the name of the alert or of the recorded metric.
func (r *Rule) Name() string {
	if r.Alert != "" {
		return r.Alert
	}
	return r.Record
}

// Metadata describes a metric.
type Metadata struct {
	Help string
	Type string
	Unit string
}

// Types of groups, as named by vmalert.
const (
	TypeMetrics = "prometheus"
	TypeLogs    = "vlogs"
	TypeLoki    = "loki"
)

// UnknownType returns the error for a group type that is not supported.
func UnknownType(groupType string) error {
	return fmt.Errorf("unsupported group type %q, want %s, %s or %s", groupType, TypeMetrics, TypeLogs, TypeLoki)
}

// TypeOf returns the type of the groups in a language.
func TypeOf(language query.Language) string {
	switch language {
	case query.LogsQL:
		return TypeLogs
	case query.LogQL:
		return TypeLoki
	}
	return TypeMetrics
}

// Resolver chooses the data source of a group from the name and the type set in
// its file, which may both be empty. It returns the name of the data source and
// its query language.
type Resolver func(datasource, groupType string) (string, query.Language, error)

// Load reads the rule files that match the patterns, see files.Match.
//
// See Parse for the resolver and the templates.
//
// It reports every problem at once, joined in a single error. The files
// returned with an error are the valid ones: they are only meant for a report,
// not to be evaluated.
func Load(resolve Resolver, templates *template.Set, patterns ...string) ([]File, error) {
	var (
		paths []string
		errs  []error
	)
	for _, pattern := range patterns {
		matches, err := files.Match(pattern)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		paths = append(paths, matches...)
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)

	var list []File
	objectives := map[string]string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		groups, err := Parse(path, data, resolve, templates)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// The rules of both would write the same series.
		if id, other := sameObjective(objectives, path, groups); id != "" {
			errs = append(errs, &Error{File: path, Err: fmt.Errorf("the objective %q is also in %s", id, other)})
			continue
		}
		list = append(list, File{Path: path, Groups: groups})
	}
	return list, errors.Join(errs...)
}

// sameObjective returns the first objective of a file that another one also has, and this other file.
// Otherwise it adds those of the file to the ones that are known.
func sameObjective(known map[string]string, path string, groups []Group) (id, other string) {
	for _, g := range groups {
		if g.Objective != nil && known[g.Objective.ID] != "" {
			return g.Objective.ID, known[g.Objective.ID]
		}
	}
	for _, g := range groups {
		if g.Objective != nil {
			known[g.Objective.ID] = path
		}
	}
	return "", ""
}
