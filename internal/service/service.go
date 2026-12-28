// Package service runs bealerted: it evaluates the rules, reloads the configuration
// and answers HTTP requests.
package service

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/alertstore"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/inhibit"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/recurring"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/silence"
	"github.com/bealerted/bealerted/internal/template"
	"github.com/bealerted/bealerted/internal/unstable"
	"github.com/bealerted/bealerted/internal/web"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// Options tells what the service does.
type Options struct {
	// Config is the configuration file. It may be empty if there is an Alertmanager file.
	Config string
	// Rules are the patterns of the rule files, and Templates those of the template files that
	// the rules can call. If one is empty, the configuration gives it.
	Rules, Templates []string
	// Alertmanager is the file of an Alertmanager, which completes the configuration. It may be
	// empty.
	Alertmanager string
	// CommandLine has the names of the settings, as in config.Changed, that the command line
	// sets: their value in the configuration does not matter.
	CommandLine []string
	// ExternalURL is the address of bealerted in the notifications, if the configuration
	// does not have one.
	ExternalURL *url.URL
	// LogNotifications logs the notifications instead of sending them.
	LogNotifications bool
	// Storage is the directory that keeps the silences, the alerts, what was notified and the
	// history across restarts. Without it, they are only in memory.
	Storage string
	// HistoryRetention is how long the alerts are kept after their end. Zero means that there
	// is no history.
	HistoryRetention time.Duration
	// NotifierRetention is how long the results of the notifications are kept. Zero means
	// that they are not.
	NotifierRetention time.Duration
	// AuditRetention is how long the changes that people make are kept. Zero means that they are not.
	AuditRetention time.Duration
	// Peers are the other instances of the cluster. There is no cluster without them.
	Peers []*url.URL
	// PeerToken protects what the instances share, if it is not empty. PeerTimeout is
	// how long an instance waits for each of those before it.
	PeerToken   string
	PeerTimeout time.Duration
	// PeerTLS has the settings to reach the other instances, or nil.
	PeerTLS *tls.Config
	// Web protects the API and the web interface with TLS and passwords, or is nil.
	Web     *webconfig.Web
	Version string
}

// Service is a running bealerted.
type Service struct {
	options   Options
	log       *slog.Logger
	startedAt time.Time
	// engine is nil without rules.
	engine *evaluation.Engine
	// store has the alerts to notify. Its content survives a reload.
	store *alertstore.Store
	// dispatcher groups the alerts. It is nil if the configuration has no route.
	dispatcher *dispatch.Dispatcher
	// silences and inhibitor mute alerts. They are nil without dispatcher, as the store.
	silences  *silence.Store
	recurring *recurring.Store
	inhibitor *inhibit.Inhibitor
	// unstable knows the alerts that start too often. It is nil without dispatcher.
	unstable *unstable.Tracker
	// accounts is nil if the configuration has none.
	accounts *accounts.Accounts
	// persistence is nil without storage.
	persistence *persistence
	// history has the alerts that are over. It may be nil.
	history *history.Store
	// noisy has the last reports about the alerts to improve.
	noisy noisyReports
	// related has the past that relates the alerts.
	related relatedPast
	// budgets has the last error budgets of the objectives.
	budgets lastBudgets
	// graphs limits how many graphs are read from the data sources at the same time.
	graphs chan struct{}
	// trials does the same for the rules that people try.
	trials chan struct{}
	// digests sends summaries of the history. It is nil without history or dispatcher.
	digests *digest.Runner
	// audit has what people changed. It is nil if nothing is kept.
	audit *audit.Journal
	// cluster is nil if this instance is alone.
	cluster  *cluster.Cluster[Position, Changes]
	received struct{ firing, resolved, invalid atomic.Uint64 }

	// reloading is held during a reload.
	reloading  sync.Mutex
	kubernetes kubernetesRules

	mu sync.Mutex
	// config is nil without a configuration file.
	config *config.Config
	// routing has the routes and the receivers, or is nil.
	routing *alertmanager.Config
	// channels sends the notifications. It is nil without routing.
	channels *channels.Set
	// reloadFailed tells whether the last reload failed, reloadedAt when the
	// current configuration was loaded.
	reloadFailed bool
	reloadedAt   time.Time
}

// New loads the configuration and the rules.
func New(options Options, log *slog.Logger) (*Service, error) {
	files, err := load(options)
	if err != nil {
		return nil, err
	}
	if !files.config.Enabled(config.History) {
		options.HistoryRetention = 0
	}
	if !files.config.Enabled(config.NotifierHistory) {
		options.NotifierRetention = 0
	}
	now := time.Now()
	s := &Service{graphs: make(chan struct{}, maxGraphs), trials: make(chan struct{}, 1), options: options, log: log, startedAt: now, reloadedAt: now, routing: files.routing, config: files.config}
	s.logFeatures()
	if users := files.config.Users(); users != nil {
		if s.accounts, err = accounts.New(program, users, log); err != nil {
			return nil, err
		}
	}
	if files.routing != nil {
		if s.channels, err = s.newChannels(files); err != nil {
			return nil, err
		}
		s.silences = &silence.Store{}
		s.recurring = recurring.NewStore(s.silences)
		s.inhibitor = inhibit.New(files.routing.InhibitRules)
		s.dispatcher = dispatch.New(files.routing, s.sender(s.channels), s.mutes, log)
		s.unstable = unstable.New(files.config.UnstableAlerts())
		s.dispatcher.Hold(s.unstable.Explain)
		s.store = alertstore.New(func(alerts []*alert.Alert) {
			s.inhibitor.Add(alerts) // First, as these alerts may mute each other.
			if s.history != nil {
				s.history.Add(alerts) // Before the notifications about them.
			}
			held := s.unstable.Add(alerts)
			s.dispatcher.Add(alerts)
			if held {
				s.cluster.Changed()
			}
		})
	}
	if len(options.Peers) > 0 {
		if err := s.joinCluster(); err != nil {
			return nil, err
		}
	}
	if files.evaluates {
		var local []notify.Local
		if files.routing != nil {
			local = append(local, s.receiveRules)
		} else if options.HistoryRetention > 0 {
			local = append(local, s.recordRules)
		}
		all, err := s.openKubernetesRules(files, log)
		if err != nil {
			return nil, err
		}
		if s.engine, err = evaluation.New(files.config, all, log, local...); err != nil {
			return nil, err
		}
	}
	if options.Storage != "" {
		if s.persistence, err = s.openStorage(options.Storage); err != nil {
			return nil, err
		}
	}
	if options.HistoryRetention > 0 {
		if err := s.openHistory(); err != nil {
			return nil, err
		}
	}
	if err := s.openAudit(); err != nil {
		return nil, err
	}
	s.newDigests()
	return s, nil
}

type loaded struct {
	config *config.Config
	rules  []rules.File
	// templates are those that the rules can call.
	templates *template.Set
	// evaluates tells whether there are rules, in files or in Kubernetes.
	evaluates bool
	routing   *alertmanager.Config
}

// newChannels prepares the channels of a configuration.
func (s *Service) newChannels(files loaded) (*channels.Set, error) {
	external := &url.URL{}
	if s.options.ExternalURL != nil {
		external = s.options.ExternalURL
	}
	if files.config != nil && files.config.External.URL != "" {
		parsed, err := url.Parse(files.config.External.URL)
		if err != nil {
			return nil, err
		}
		external = parsed
	}
	s.mu.Lock()
	previous := s.channels
	s.mu.Unlock()
	return channels.New(files.routing, channels.Options{ExternalURL: external, Version: s.options.Version, Log: s.log, Retention: s.options.NotifierRetention}, previous)
}

func (s *Service) sender(set *channels.Set) dispatch.Sender {
	if s.options.LogNotifications {
		return s.logNotification
	}
	return func(ctx context.Context, n dispatch.Notification) error {
		err := set.Send(ctx, n)
		if err == nil && s.history != nil {
			var firing []model.Fingerprint
			for _, a := range n.Alerts {
				if a.EndsAt.IsZero() {
					firing = append(firing, a.Fingerprint())
				}
			}
			s.history.Notified(n.Receiver, firing)
		}
		return err
	}
}

// load reads all the files, and reports the problems of each one.
func load(options Options) (loaded, error) {
	var (
		l                          loaded
		configErr, alertmanagerErr error
		sections                   *alertmanager.Sections
	)
	if options.Config != "" {
		if l.config, configErr = config.Load(options.Config); configErr == nil {
			l.evaluates = l.config.HasRules(options.Rules)
			if l.templates, configErr = template.Load(l.config.TemplatePatterns(options.Templates)...); configErr == nil {
				l.rules, configErr = rules.Load(l.config.Resolve, l.templates, l.config.RulePatterns(options.Rules)...)
			}
			if !l.evaluates && len(l.config.Datasources) > 0 {
				configErr = fmt.Errorf("%s has data sources, but no rule file is given: set rule_files or kubernetes_rules, or remove what is about the rules", options.Config)
			}
		}
		if l.config != nil {
			sections = l.config.Sections
		}
	}
	if sections != nil || options.Alertmanager != "" {
		l.routing, alertmanagerErr = alertmanager.Merge(sections, options.Alertmanager)
	}
	err := errors.Join(configErr, alertmanagerErr)
	if err == nil {
		err = l.config.CheckDigests(l.routing, options.HistoryRetention)
	}
	if err == nil {
		err = l.config.Users().Check()
	}
	if err == nil && !l.evaluates && l.routing == nil {
		err = fmt.Errorf("%s has nothing to do: set rule_files or kubernetes_rules to evaluate rules, or route and receivers to notify alerts", options.Config)
	}
	return l, err
}

// needsRestart reports what a reload cannot change.
func (s *Service) needsRestart(next loaded) error {
	s.mu.Lock()
	current := s.config
	s.mu.Unlock()
	var names []string
	for _, name := range current.Changed(next.config) {
		if !slices.Contains(s.options.CommandLine, name) {
			names = append(names, name)
		}
	}
	if next.evaluates != (s.engine != nil) {
		names = append(names, "whether there are rules")
	}
	if (next.routing != nil) != (s.dispatcher != nil) {
		names = append(names, "whether there is a route")
	}
	if len(names) > 0 {
		return fmt.Errorf("%s: a restart is needed to change %s", s.options.Config, strings.Join(names, ", "))
	}
	return nil
}

// enabled tells whether the current configuration enables a feature.
func (s *Service) enabled(f config.Feature) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.config.Enabled(f)
}

// logFeatures tells which features are disabled, as none is by default, and what the
// configuration replaces.
func (s *Service) logFeatures() {
	if s.routing != nil && len(s.routing.Replaced) > 0 {
		s.log.Info("the configuration replaces parts of the Alertmanager file", "file", s.options.Alertmanager, "replaced", s.routing.Replaced)
	}
	if disabled := s.config.Disabled(); len(disabled) > 0 {
		s.log.Info("features disabled by the configuration", "features", disabled)
	}
}

func (s *Service) channelSet() *channels.Set {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channels
}

// alertmanager returns the current configuration of the Alertmanager to replace.
func (s *Service) alertmanager() *alertmanager.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.routing
}

// status returns the state of the rules.
func (s *Service) status() evaluation.Status { return s.ruleStatus(false) }

func (s *Service) ruleStatus(excludeAlerts bool) evaluation.Status {
	if s.engine == nil {
		return evaluation.Status{}
	}
	if excludeAlerts {
		return s.engine.Summary()
	}
	return s.engine.Status()
}

// Reload reads the configuration and the rules again. If they are invalid, the
// previous ones remain.
func (s *Service) Reload(ctx context.Context) error {
	s.reloading.Lock()
	defer s.reloading.Unlock()
	files, err := load(s.options)
	for _, f := range []config.Feature{config.History, config.NotifierHistory} {
		if err == nil && files.config.Enabled(f) != s.enabled(f) {
			err = fmt.Errorf("%s: a restart is needed to enable or disable the feature %s", s.options.Config, f)
		}
	}
	if err == nil {
		err = s.needsRestart(files)
	}
	err = errors.Join(err, s.options.Web.Reload())
	useAccounts := func() {}
	if err == nil && s.accounts != nil {
		useAccounts, err = s.accounts.Prepare(files.config.Users())
	}
	var set *channels.Set
	if err == nil && files.routing != nil {
		set, err = s.newChannels(files)
	}
	if err == nil && s.engine != nil {
		err = s.updateRules(ctx, files)
	}
	if err == nil && s.dispatcher != nil {
		s.inhibitor.Update(files.routing.InhibitRules)
		s.unstable.Update(files.config.UnstableAlerts())
		s.dispatcher.Update(files.routing, s.sender(set))
	}
	if err == nil && s.digests != nil {
		defer s.persistence.saveDigests() // Once the lock is released, as it writes on the disk.
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reloadFailed = err != nil
	if err != nil {
		s.log.Error("reload failed, the previous configuration remains", "error", err)
		return err
	}
	s.routing, s.channels, s.config, s.reloadedAt = files.routing, set, files.config, time.Now()
	useAccounts()
	s.updateDigests(files, set)
	s.logFeatures()
	s.log.Info("configuration reloaded", "groups", len(s.status().Groups))
	return nil
}

// mutes tells whether a silence or another alert mutes an alert.
func (s *Service) mutes(a *alert.Alert) bool {
	now := time.Now()
	return len(s.inhibitor.MutedBy(a.Labels, now)) > 0 || len(s.silences.MutedBy(a.Labels, now)) > 0
}

// logNotification logs a notification instead of sending it.
func (s *Service) logNotification(_ context.Context, n dispatch.Notification) error {
	firing := 0
	for _, a := range n.Alerts {
		if a.EndsAt.IsZero() {
			firing++
		}
	}
	s.log.Info("notification not sent, only logged", "receiver", n.Receiver, "channel", n.Channel.String(), "group", n.GroupKey,
		"reason", string(n.Reason), "firing", firing, "resolved", len(n.Alerts)-firing)
	return nil
}

// Run evaluates the rules until the context is done. It reloads the configuration at
// each signal received, and receives alerts if asked. The listener may be nil.
func (s *Service) Run(ctx context.Context, reload <-chan os.Signal, listeners ...net.Listener) {
	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		if s.dispatcher != nil {
			s.dispatcher.Close()
		}
		s.flushHistory()
		if s.persistence != nil {
			s.persistence.close()
		}
	}()
	if s.persistence != nil {
		s.persistence.restore()
		wg.Go(func() { s.persistence.run(ctx) })
	}
	if s.history != nil {
		wg.Go(func() { s.runHistory(ctx) })
		// The first count reads all the files: it is done before someone opens the home page.
		wg.Go(func() { _, _ = s.history.Activity(ctx, time.Now()) })
	}
	if s.audit != nil {
		wg.Go(func() { s.runAudit(ctx) })
	}
	if s.digests != nil {
		// Before any reload: it would wait for the engine, which starts later.
		s.startDigests()
	}
	if s.engine != nil {
		s.reloading.Lock()
		s.kubernetes.run = ctx
		s.startKubernetes()
		s.reloading.Unlock()
		wg.Go(func() { s.followKubernetes(ctx) })
	}
	wg.Go(func() {
		for {
			select {
			case <-reload:
				_ = s.Reload(ctx) // It is logged.
			case <-ctx.Done():
				return
			}
		}
	})
	if s.digests != nil {
		wg.Go(func() { s.digests.Run(ctx) })
	}
	if s.cluster != nil {
		wg.Go(func() { s.cluster.Run(ctx) })
	}
	users := s.config.Users()
	web.Serve(ctx, &wg, s.Handler(), s.options.Web, users.Count(), users.External(), s.log, listeners...)
	if s.dispatcher != nil {
		if s.options.LogNotifications {
			s.log.Warn("the notifications are only logged, not sent")
		}
		wg.Go(func() { s.store.Run(ctx) })
		wg.Go(func() { s.silences.Run(ctx) })
		wg.Go(func() { s.runRecurring(ctx) })
	}
	s.log.Info("started", "groups", len(s.status().Groups))
	if s.engine != nil {
		s.engine.Run(ctx)
	} else {
		<-ctx.Done()
	}
	s.log.Info("stopped")
}
