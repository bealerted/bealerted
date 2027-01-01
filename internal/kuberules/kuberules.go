// Package kuberules reads rules in the PrometheusRule objects of Kubernetes, those of the Prometheus
// operator, and follows their changes.
package kuberules

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/bealerted/bealerted/internal/kubernetes"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// Config tells which objects to read.
type Config struct {
	kubernetes.Config
	// Name is the beginning of the names of the files, as each object is a file of rules.
	Name string
	// Selector chooses the objects by their labels, in the syntax of kubectl.
	Selector string
	// Datasource is the one of all their groups. It may be empty if there is no doubt.
	Datasource string
}

type object struct {
	kubernetes.Object
	Spec json.RawMessage `json:"spec"`
}

// Set follows the objects of several configurations.
type Set struct {
	configs []Config
	log     *slog.Logger
	sources []source
	changed chan struct{}

	mu   sync.Mutex
	last Reading
}

// source follows the objects of a namespace.
type source struct {
	config  Config
	watcher *kubernetes.Watcher[object]
}

// New returns a set that knows no object yet.
func New(configs []Config, log *slog.Logger) (*Set, error) {
	s := &Set{configs: configs, log: log, changed: make(chan struct{}, 1)}
	signal := func() {
		select {
		case s.changed <- struct{}{}:
		default: // The next reading sees this change too.
		}
	}
	for _, c := range configs {
		client, err := kubernetes.New(c.Config)
		if err != nil {
			return nil, fmt.Errorf("kubernetes_rules %q: %w", c.Name, err)
		}
		resource := kubernetes.Resource{Path: "/apis/monitoring.coreos.com/v1", Name: "prometheusrules", Labels: c.Selector}
		for _, namespace := range client.Namespaces {
			s.sources = append(s.sources, source{c, kubernetes.NewWatcher[object](client, resource, namespace, signal, log.With("rules", c.Name))})
		}
	}
	return s, nil
}

// Same tells whether the set has these configurations.
func (s *Set) Same(configs []Config) bool {
	if s == nil {
		return len(configs) == 0
	}
	return reflect.DeepEqual(s.configs, configs)
}

// Load reads the objects once. It must be called before Run. After an error, Run tries again.
func (s *Set) Load(ctx context.Context) error {
	errs := make([]error, len(s.sources))
	var wg sync.WaitGroup
	for i, one := range s.sources {
		wg.Go(func() {
			if err := one.watcher.Load(ctx); err != nil {
				errs[i] = fmt.Errorf("kubernetes_rules %q: %w", one.config.Name, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Run follows the objects until the context is done.
func (s *Set) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, one := range s.sources {
		wg.Go(func() { one.watcher.Run(ctx) })
	}
	wg.Wait()
}

// Changed receives a value when Read may return something else.
func (s *Set) Changed() <-chan struct{} { return s.changed }

// Reading is the rules of all the objects at some time.
type Reading struct {
	// Files has the valid objects, and the last valid content of those that are not valid anymore.
	Files []rules.File
	// used has the content of each file.
	used map[string]string
	// invalid has the problem of each invalid object.
	invalid map[string]Invalid
}

// Same tells whether two readings have the same rules.
func (r Reading) Same(other Reading) bool { return maps.Equal(r.used, other.used) }

// Invalid is an object that cannot be used.
type Invalid struct {
	// File is the name that its rules have, or would have.
	File  string
	Error string
	// Kept tells that its last valid rules are still used.
	Kept bool
}

// Read reads the rules in the objects known now. Check may refuse the rules of an object.
func (s *Set) Read(resolve rules.Resolver, templates *template.Set, check func(rules.File) error) Reading {
	s.mu.Lock()
	previous := s.last.used
	s.mu.Unlock()
	next := Reading{used: map[string]string{}, invalid: map[string]Invalid{}}
	for _, one := range s.sources {
		parse := func(name, spec string) (rules.File, error) {
			groups, err := rules.ParseObject(name, []byte(spec), func(datasource, groupType string) (string, query.Language, error) {
				if datasource == "" {
					datasource = one.config.Datasource
				}
				return resolve(datasource, groupType)
			}, templates)
			file := rules.File{Path: name, Groups: groups, Owner: path.Dir(name)}
			if err == nil {
				err = check(file)
			}
			return file, err
		}
		objects, _, _ := one.watcher.Objects()
		for key, content := range objects {
			name, spec := one.config.Name+"/"+key, string(content.Spec)
			file, err := parse(name, spec)
			if err != nil {
				problem := Invalid{File: name, Error: strings.ReplaceAll(err.Error(), name+": ", "")}
				old, known := previous[name]
				if known {
					// The configuration may have changed since.
					file, err = parse(name, old)
				}
				problem.Kept = known && err == nil
				next.invalid[name] = problem
				if !problem.Kept {
					continue
				}
				spec = old
			}
			next.Files, next.used[name] = append(next.Files, file), spec
		}
	}
	slices.SortFunc(next.Files, func(a, b rules.File) int {
		if a.Path < b.Path {
			return -1
		}
		return 1
	})
	return next
}

// Last returns the reading in use.
func (s *Set) Last() Reading {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// Use keeps a reading whose rules are now evaluated, and logs what changed.
func (s *Set) Use(r Reading) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, problem := range r.invalid {
		if s.last.invalid[name] == problem {
			continue
		}
		message := "a PrometheusRule is invalid, its rules are not evaluated"
		if problem.Kept {
			message = "a PrometheusRule is invalid, its last valid rules are still evaluated"
		}
		s.log.Error(message, "object", name, "error", problem.Error)
	}
	for name := range s.last.invalid {
		if _, ok := r.invalid[name]; !ok {
			s.log.Info("a PrometheusRule is not invalid anymore", "object", name)
		}
	}
	s.last = r
}

// Follow takes the rules that a previous set used, so their last valid content is not lost.
func (s *Set) Follow(old *Set) {
	if old != nil {
		s.last = old.Last()
	}
}

// Status describes a configuration.
type Status struct {
	Name string
	// Objects counts those that are known, Invalid included.
	Objects int
	Invalid []Invalid
	// Failures counts the requests that failed. LastError is empty if the API answers now.
	Failures  uint64
	LastError string
}

// Status returns the state of each configuration.
func (s *Set) Status() []Status {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]Status, 0, len(s.configs))
	for _, c := range s.configs {
		status := Status{Name: c.Name}
		for _, one := range s.sources {
			if one.config.Name != c.Name {
				continue
			}
			objects, _, err := one.watcher.Objects()
			status.Objects += len(objects)
			status.Failures += one.watcher.Failures()
			if err != nil {
				status.LastError = err.Error()
			}
			for key := range objects {
				if problem, ok := s.last.invalid[c.Name+"/"+key]; ok {
					status.Invalid = append(status.Invalid, problem)
				}
			}
		}
		slices.SortFunc(status.Invalid, func(a, b Invalid) int {
			if a.File < b.File {
				return -1
			}
			return 1
		})
		list = append(list, status)
	}
	return list
}
