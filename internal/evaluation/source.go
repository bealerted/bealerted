package evaluation

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"reflect"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/rules"
)

// checkInterval is how often a data source is checked.
const checkInterval = 30 * time.Second

// source is a data source and what is known of its health.
//
// The health comes from small queries that bealerted sends for this purpose, not from the
// queries of the rules: these may fail because of their expression, and a data source
// without rule has none.
type source struct {
	config datasource.Config
	client *datasource.Client
	log    *slog.Logger
	// headers and params are those of the first group of the data source: the server may
	// need them, for example to choose a tenant.
	headers []document.Header
	params  url.Values
	// groups and rules count those that use the data source.
	groups, rules int
	// checks tells whether the health is checked.
	checks bool

	mu     sync.Mutex
	health SourceHealth
}

// SourceHealth is the result of the checks of a data source and of the queries of its rules.
type SourceHealth struct {
	// CheckedAt is the start of the last check. It is zero before the end of the first one.
	CheckedAt     time.Time
	CheckDuration time.Duration
	// CheckError is empty if the data source is up.
	CheckError string
	// Since is when the data source became up or down, as far as bealerted knows.
	Since time.Time

	// Queries counts the queries of the rules, including those that Failures and Partial
	// count too.
	Queries, Failures, Partial uint64
	// LastFailure is the last query of a rule that failed.
	LastFailure   string
	LastFailureAt time.Time
}

// Up tells whether the last check succeeded.
func (h SourceHealth) Up() bool { return !h.CheckedAt.IsZero() && h.CheckError == "" }

// SourceStatus describes a data source.
type SourceStatus struct {
	SourceHealth
	Name string
	Type datasource.Type
	// Address has no path and no parameter, which may hold a secret.
	Address       string
	Groups, Rules int
	// Discovery is nil if the address is in the configuration.
	Discovery *discovery.Status
}

func newSource(config datasource.Config, log *slog.Logger) (*source, error) {
	client, err := datasource.New(config, log)
	if err != nil {
		return nil, err
	}
	return &source{config: config, client: client, log: log.With("datasource", config.Name)}, nil
}

// use counts a group of the data source.
func (s *source) use(group rules.Group) {
	if s.groups == 0 {
		s.headers, s.params = group.Headers, url.Values(group.Params)
	}
	s.groups++
	s.rules += len(group.Rules)
}

// Query implements Querier, for the rules.
func (s *source) Query(ctx context.Context, q datasource.Query) (datasource.Result, error) {
	result, err := s.client.Query(ctx, q)
	if err != nil && errors.Is(ctx.Err(), context.Canceled) {
		return result, err // bealerted stops or reloads: this says nothing of the server.
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.health.Queries++
	if err != nil {
		s.health.Failures++
		s.health.LastFailure, s.health.LastFailureAt = err.Error(), time.Now().Round(0)
	} else if result.Partial {
		s.health.Partial++
	}
	return result, err
}

// run checks the data source until the context is done, and finds its servers.
func (s *source) run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() { s.client.Run(ctx) })
	if !s.checks {
		return
	}
	for {
		s.mu.Lock()
		last := s.health.CheckedAt
		s.mu.Unlock()
		if !last.IsZero() { // A reload does not check again at once. The clock may go back.
			select {
			case <-ctx.Done():
				return
			case <-time.After(min(checkInterval, checkInterval-time.Since(last))):
			}
		}
		if s.check(ctx); ctx.Err() != nil {
			return
		}
	}
}

func (s *source) check(ctx context.Context) {
	expr := "1"
	switch s.config.Type {
	case datasource.Loki:
		expr = "vector(1)"
	case datasource.VictoriaLogs:
		expr = "* | stats count() logs" // Of the interval below.
	}
	start := time.Now()
	_, err := s.client.Query(ctx, datasource.Query{Expr: expr, Time: start, Interval: time.Second, Headers: s.headers, Params: s.params})
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	h := &s.health
	first, wasUp := h.CheckedAt.IsZero(), h.Up()
	h.CheckedAt, h.CheckDuration, h.CheckError = start.Round(0), time.Since(start), ""
	if err != nil {
		h.CheckError = err.Error()
	}
	if up := h.Up(); first || up != wasUp {
		h.Since = h.CheckedAt
		if !up {
			s.log.Warn("the data source is down", "error", err)
		} else if !first {
			s.log.Info("the data source is up again")
		}
	}
}

// adopt takes the health of the previous version of the data source. Another address or
// password makes it unknown.
func (s *source) adopt(old *source) {
	if reflect.DeepEqual(s.config, old.config) {
		s.client.Adopt(old.client)
		s.health = old.health
		if !s.checks { // The last result would become wrong.
			h := &s.health
			h.CheckedAt, h.CheckDuration, h.CheckError, h.Since = time.Time{}, 0, "", time.Time{}
		}
	}
}

func (s *source) status() SourceStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SourceStatus{
		SourceHealth: s.health, Name: s.config.Name, Type: s.config.Type,
		Address: s.client.Address(), Discovery: s.client.Discovery(), Groups: s.groups, Rules: s.rules,
	}
}
