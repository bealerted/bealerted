// Package template expands the templates of labels and annotations, with the
// variables and functions of both Prometheus and vmalert.
package template

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	texttemplate "text/template"
	"text/template/parse"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
)

// Template is a parsed template. It can be used concurrently.
type Template struct {
	text string
	// trees are the text and the templates that it calls, by name. It is nil if the text has nothing
	// to expand.
	trees map[string]*parse.Tree
}

// External describes this instance of bealerted.
type External struct {
	URL    string
	Path   string
	Labels map[string]string
}

// Env is what the functions of a template depend on.
type Env struct {
	// Query implements the query function.
	Query QueryFunc
	// Now is the time of the evaluation.
	Now      time.Time
	External External
	// Account limits what the texts of several rules use together, if it is there.
	Account *Account
	// Ended returns an error if there is no time for another text. It may be nil.
	Ended func() error
}

// QueryFunc evaluates an expression in the language of the rule.
type QueryFunc func(ctx context.Context, expr string) ([]datasource.Sample, error)

// LabelData is available in the templates of labels. It has nothing that changes
// during the life of an alert, except its value, as an alert is identified by its
// labels.
type LabelData struct {
	Labels map[string]string
	Value  float64
	Expr   string
}

// AnnotationData is available in the templates of annotations.
type AnnotationData struct {
	Labels map[string]string
	Value  float64
	Expr   string
	// Type is the type of the group: prometheus or vlogs.
	Type      string
	ActiveAt  time.Time
	For       time.Duration
	IsPartial bool
}

// The fields of External are promoted next to those of the data.
type (
	external struct {
		ExternalLabels map[string]string
		ExternalURL    string
	}
	labelFields struct {
		LabelData
		external
	}
	annotationFields struct {
		AnnotationData
		external
	}
)

const (
	labelVariables = `{{$labels := .Labels}}{{$value := .Value}}{{$expr := .Expr}}` +
		`{{$externalLabels := .ExternalLabels}}{{$externalURL := .ExternalURL}}`
	annotationVariables = labelVariables +
		`{{$type := .Type}}{{$activeAt := .ActiveAt}}{{$for := .For}}{{$isPartial := .IsPartial}}`
)

// ParseLabel parses the value of a label.
func (s *Set) ParseLabel(text string) (*Template, error) { return s.parseText(labelVariables, text) }

// ParseAnnotation parses the value of an annotation.
func (s *Set) ParseAnnotation(text string) (*Template, error) {
	return s.parseText(annotationVariables, text)
}

func (s *Set) parseText(variables, text string) (*Template, error) {
	t := &Template{text: text}
	if !strings.Contains(text, "{{") {
		return t, nil
	}
	trees, err := s.parse(variables + text)
	if err != nil {
		return nil, err
	}
	t.trees = trees
	return t, nil
}

// ExpandLabel expands a template returned by ParseLabel. The error wraps a
// *QueryError if a query failed.
func (t *Template) ExpandLabel(ctx context.Context, env Env, data LabelData) (string, error) {
	return t.expand(ctx, env, labelFields{data, external{env.External.Labels, env.External.URL}})
}

// ExpandAnnotation expands a template returned by ParseAnnotation. The error
// wraps a *QueryError if a query failed.
func (t *Template) ExpandAnnotation(ctx context.Context, env Env, data AnnotationData) (string, error) {
	return t.expand(ctx, env, annotationFields{data, external{env.External.Labels, env.External.URL}})
}

func (t *Template) expand(ctx context.Context, env Env, data any) (string, error) {
	if t.trees == nil {
		return t.text, nil
	}
	if env.Ended != nil {
		if err := env.Ended(); err != nil {
			return "", &Error{&QueryError{err}}
		}
	}
	if err := env.Account.spend(0); err != nil {
		return "", &Error{err}
	}
	run := runners.Get().(*runner)
	defer run.release()
	run.start(ctx, env, t.text)
	if err := run.load(t.trees); err != nil {
		return "", &Error{err}
	}
	text, err := run.write(run.template, data)
	if err != nil {
		return "", &Error{err}
	}
	return text, nil
}

func (run *runner) start(ctx context.Context, env Env, text string) {
	*run = runner{ctx: ctx, env: env, template: run.template, names: run.names, longest: len(text), started: time.Now()}
}

func (run *runner) write(t *texttemplate.Template, data any) (string, error) {
	var b limited
	err := t.Execute(&b, data)
	if run.env.Account != nil && run.stopped == nil {
		_ = run.charge() // The next text has the error.
		run.stopped = nil
	}
	var limit *limitError
	switch { // Where it happens does not help.
	case err == nil:
		return b.String(), nil
	case run.stopped != nil:
		return "", run.stopped
	case errors.As(err, &limit):
		return "", limit
	}
	return "", err
}

// runner executes one text at a time. The functions of a template take more memory than most texts,
// and more time to prepare than to execute: a few runners do it for all of them.
type runner struct {
	ctx context.Context //nolint:containedctx // Only during an execution, for the functions.
	env Env
	// work and calls are what the text did.
	work, calls int
	// longest is the length of the longest text until now.
	longest int
	// started is the start of the text, and queries the time that it waited since.
	started time.Time
	queries time.Duration
	// charged is the time that the account already counted.
	charged time.Duration
	// stopped is the error of an evaluation that ended.
	stopped  error
	template *texttemplate.Template
	// names counts the templates that it has, those of the older texts included.
	names int
}

// maxNames is far more than the templates of most configurations.
const maxNames = 200

var runners = sync.Pool{New: func() any {
	run := &runner{}
	run.template = newTemplate(run).Funcs(run.counters()).Option("missingkey=zero")
	return run
}}

// load replaces the templates by others. Those that stay from another text are never called: a text
// has all those that it calls.
func (run *runner) load(trees map[string]*parse.Tree) error {
	for name, tree := range trees {
		// AddParseTree does not replace a template by an empty one.
		if known := run.template.Lookup(name); known != nil {
			known.Tree = tree
		} else {
			if _, err := run.template.AddParseTree(name, tree); err != nil {
				return err
			}
			run.names++
		}
	}
	return nil
}

func (run *runner) release() {
	*run = runner{template: run.template, names: run.names}
	if run.names <= maxNames { // Otherwise it would keep the templates of all the configurations since the start.
		runners.Put(run)
	}
}

// Error is an error in a template.
type Error struct{ err error }

// The position counts the variables added before the text, so it is wrong.
var errorPrefix = regexp.MustCompile(`^template: <text>:\d+(:\d+)?: (executing "<text>" )?`)

// Error describes the problem.
func (e *Error) Error() string { return errorPrefix.ReplaceAllString(e.err.Error(), "") }

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error { return e.err }

// QueryError is a failure of the query function: the result is unknown.
type QueryError struct{ Err error }

// Error describes the failure.
func (e *QueryError) Error() string { return e.Err.Error() }

// Unwrap returns the underlying error.
func (e *QueryError) Unwrap() error { return e.Err }
