package evaluation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// victoriaDelay is the default delay of the VictoriaMetrics products, as in
// vmalert: recent data may not be visible yet.
const victoriaDelay = 30 * time.Second

// of returns the options of the groups that use a type of data source.
func (o Options) of(t datasource.Type) Options {
	if t != datasource.Prometheus && t != datasource.Loki {
		o.Delay, o.Align = victoriaDelay, true
	}
	return o
}

// Engine evaluates the rule groups.
type Engine struct {
	log   *slog.Logger
	local []notify.Local
	// fired is what KeepFiring received. Only Run uses it afterwards.
	fired FiredFunc
	// updates receives the engines that replace this one.
	updates chan *Engine
	// accounts are those of the owners of the files. Only Run uses them afterwards.
	accounts map[string]*template.Account
	applied  chan struct{}
	stopped  chan struct{}

	// mu protects the next fields, that only Run changes.
	mu       sync.RWMutex
	config   *config.Config
	groups   []*Group
	sources  []*source
	notifier *notify.Manager
	writer   *remotewrite.Writer
}

// New returns an engine for rules loaded with the resolver of the configuration. Local
// receives the alerts too.
func New(c *config.Config, files []rules.File, log *slog.Logger, local ...notify.Local) (*Engine, error) {
	e, err := build(c, files, log, local...)
	if err == nil {
		e.warn()
	}
	return e, err
}

// warn tells what the configuration does not allow.
func (e *Engine) warn() {
	if len(e.config.Alertmanagers)+len(e.local) == 0 {
		e.log.Warn("no Alertmanager in the configuration, alerts are only logged")
	}
	switch {
	case len(e.config.RemoteWrite) == 0:
		e.log.Warn("no remote_write in the configuration, a restart loses the state of the pending alerts")
	case !slices.ContainsFunc(e.sources, func(s *source) bool { return s.config.Name == e.config.RestoreFrom }):
		e.log.Warn("no data source holds metrics, the state of the alerts cannot be restored after a restart")
	}
}

func build(c *config.Config, files []rules.File, log *slog.Logger, local ...notify.Local) (*Engine, error) {
	if err := Check(c, files); err != nil {
		return nil, err
	}
	notifier, err := notify.New(c.Alertmanagers, c.External.Labels, c.AlertRelabel, c.External.URL, log, local...)
	if err != nil {
		return nil, err
	}
	writer, err := remotewrite.New(c.RemoteWrite, c.External.Labels, log)
	if err != nil {
		return nil, err
	}
	options := Options{Interval: c.EvaluationInterval, External: c.External, ResendDelay: c.ResendDelay}
	if len(c.Alertmanagers)+len(local) > 0 {
		options.Notifier = notifier
	}
	sources := map[string]*source{}
	var ordered []*source
	for _, d := range c.Datasources {
		s, err := newSource(d, log)
		if err != nil {
			return nil, err
		}
		s.checks = c.Enabled(config.DatasourceChecks)
		sources[d.Name] = s
		ordered = append(ordered, s)
	}
	if len(c.RemoteWrite) > 0 {
		options.Writer = writer
		if restorer, ok := sources[c.RestoreFrom]; ok {
			options.Restorer = restorer
		}
	}

	e := &Engine{
		log: log, local: local, config: c, sources: ordered, notifier: notifier, writer: writer,
		updates: make(chan *Engine), applied: make(chan struct{}), stopped: make(chan struct{}),
	}
	missingData := c.Enabled(config.MissingData)
	e.accounts = map[string]*template.Account{}
	for _, file := range files {
		if file.Owner != "" && e.accounts[file.Owner] == nil {
			e.accounts[file.Owner] = template.NewAccount()
		}
		for _, config := range file.Groups {
			s, ok := sources[config.Datasource]
			if !ok {
				return nil, fmt.Errorf("%s: group %q: unknown data source %q", file.Path, config.Name, config.Datasource)
			}
			if s.config.Type.Logs() {
				// It may be chosen by the name of the data source only.
				config.Type = rules.TypeOf(s.config.Type.Language())
			}
			groupOptions := options.of(s.config.Type)
			groupOptions.Account = e.accounts[file.Owner]
			if missingData {
				// Its queries do not count as those of the rules.
				groupOptions.MissingData, groupOptions.DataQuerier = s.config.Type.Language(), s.client
			}
			group, err := NewGroup(file.Path, config, groupOptions, s, log)
			if err != nil {
				return nil, err
			}
			if len(config.Rules) > 0 {
				e.groups = append(e.groups, group)
				s.use(config)
			}
		}
	}
	if len(e.groups) == 0 && len(c.KubernetesRules) == 0 { // Those may come later.
		return nil, errors.New("no rule to evaluate")
	}
	joinFamilies(e.groups)
	return e, nil
}

// Check returns an error for each file that needs a setting missing from the
// configuration.
func Check(c *config.Config, files []rules.File) error {
	if len(c.RemoteWrite) > 0 {
		return nil
	}
	var errs []error
	for _, file := range files {
		if slices.ContainsFunc(file.Groups, func(g rules.Group) bool { return g.Objective != nil }) {
			errs = append(errs, fmt.Errorf("%s: objectives require remote_write in the configuration, as they are computed from the values of their own rules", file.Path))
			continue
		}
		if slices.ContainsFunc(file.Groups, func(g rules.Group) bool {
			return slices.ContainsFunc(g.Rules, func(r rules.Rule) bool { return r.Record != "" })
		}) {
			errs = append(errs, fmt.Errorf("%s: recording rules require remote_write in the configuration", file.Path))
		}
	}
	return errors.Join(errs...)
}

// Groups returns the groups that have rules.
func (e *Engine) Groups() []*Group {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.groups
}

// KeepFiring gives the alerts that fired in a previous run: they fire at the first
// evaluation, without waiting again. It must be called before Run. The function is given
// the labels that the alerts have once they are sent.
//
// This is also for the groups of a later update, as the rules of Kubernetes may be known late.
func (e *Engine) KeepFiring(fired FiredFunc) {
	e.fired = fired
	for _, group := range e.groups {
		group.keepFiring(fired, e.notifier)
	}
}

func (g *Group) keepFiring(fired FiredFunc, notifier *notify.Manager) {
	if fired == nil {
		return
	}
	for _, rule := range g.rules {
		rule.fired = func(labels map[string]string) (time.Time, bool) {
			if labels = notifier.Labels(labels); labels == nil {
				return time.Time{}, false
			}
			return fired(labels)
		}
	}
}

// joinFamilies finds the rules that share their previous state, even in several files.
func joinFamilies(groups []*Group) {
	type name struct{ group, alert string }
	families := map[name][]*AlertingRule{}
	for _, group := range groups {
		for _, rule := range group.rules {
			key := name{rule.group, rule.rule.Alert}
			families[key] = append(families[key], rule)
		}
	}
	for _, rules := range families {
		newFamily(rules...)
	}
}

// Run evaluates the groups until the context is done.
func (e *Engine) Run(ctx context.Context) {
	defer close(e.stopped)
	var removed sync.WaitGroup
	defer removed.Wait()
	for {
		next := e.runUntilUpdate(ctx)
		if next == nil {
			// The last evaluations may have changed alerts.
			removed.Go(e.notifier.Flush)
			removed.Go(e.writer.Flush)
			return
		}
		notifier, writer := e.notifier, e.writer
		e.apply(next)
		// The servers that are not in the configuration anymore.
		removed.Go(notifier.Flush)
		removed.Go(writer.Flush)
		close(next.applied)
	}
}

// runUntilUpdate returns the engine that must replace this one, or nil if the
// context is done.
func (e *Engine) runUntilUpdate(ctx context.Context) *Engine {
	// What sends the results stops last.
	outputCtx, stopOutputs := context.WithCancel(context.WithoutCancel(ctx))
	var outputs sync.WaitGroup
	outputs.Go(func() { e.notifier.Run(outputCtx) })
	outputs.Go(func() { e.writer.Run(outputCtx) })
	defer outputs.Wait()
	defer stopOutputs()

	groupCtx, stopGroups := context.WithCancel(ctx)
	var groups sync.WaitGroup
	for _, group := range e.groups {
		groups.Go(func() { group.Run(groupCtx) })
	}
	for _, s := range e.sources {
		groups.Go(func() { s.run(groupCtx) })
	}
	defer groups.Wait()
	defer stopGroups()

	select {
	case <-ctx.Done():
		return nil
	case next := <-e.updates:
		return next
	}
}
