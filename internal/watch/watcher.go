// Package watch reads the alerts and the silences of several servers again and again, and gathers
// them. A server is a bealerted, or an Alertmanager.
package watch

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
)

// Levels are those of the label level of bealerted, from the most serious one. The other words
// are common in the rules of Prometheus.
var (
	Levels    = []string{"critical", "high", "medium", "low"}
	sameLevel = map[string]string{"page": "critical", "error": "high", "warning": "medium", "info": "low"}
)

// levelOf reads the labels level, then severity. It is empty if neither has a known value.
func levelOf(labels map[string]string) string {
	for _, name := range []string{"level", "severity"} {
		value := strings.ToLower(labels[name])
		if value = cmp.Or(sameLevel[value], value); slices.Contains(Levels, value) {
			return value
		}
	}
	return ""
}

// rank is the place of a value in a list, or its end.
func rank(list []string, value string) int {
	if i := slices.Index(list, value); i >= 0 {
		return i
	}
	return len(list)
}

// Alert is an alert of one or several servers.
type Alert struct {
	ID          string            `json:"id"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	// State is firing if one of the servers does not mute the alert.
	State string `json:"state"`
	// Level is empty if the alert has none.
	Level    string    `json:"level"`
	StartsAt time.Time `json:"startsAt"`
	// Link shows the alert in the program that sent it. It may be empty.
	Link string `json:"link"`
	// Outdated tells that none of the servers with this alert answers now.
	Outdated bool `json:"outdated"`
	// Kept tells that its state only comes from rules without a result now, such as after the restart of their
	// server: it may be over.
	Kept    bool          `json:"-"`
	Servers []AlertServer `json:"servers"`
}

// Matches tells whether all the matchers match the labels of the alert.
func (a *Alert) Matches(matchers labels.Matchers) bool {
	for _, m := range matchers {
		if !m.Matches(a.Labels[m.Name]) {
			return false
		}
	}
	return true
}

// AlertServer is what one server tells of an alert.
type AlertServer struct {
	StartsAt    time.Time `json:"-"` // The start on this server, before merging alerts.
	Name        string    `json:"name"`
	State       string    `json:"state"`
	Receivers   []string  `json:"receivers"`
	Silences    []Silence `json:"silences"`
	InhibitedBy []string  `json:"inhibitedBy"`
	MutedBy     []string  `json:"mutedBy"`
}

// Problems tells which servers do not answer, so that a list without their alerts does not look
// complete.
func Problems(servers []ServerStatus) []string {
	var problems []string
	for _, s := range servers {
		if s.State != "up" {
			problems = append(problems, fmt.Sprintf("the server %q does not answer: its alerts may be old or missing", s.Name))
		}
	}
	return problems
}

// ServerStatus tells whether a server answers.
type ServerStatus struct {
	Name        string `json:"name"`
	ExternalURL string `json:"externalURL"`
	Version     string `json:"version"`
	// State is up, down, or unknown before the first answer.
	State string `json:"state"`
	Error string `json:"error"`
	// CanSilence is false if the server has no silences, as it only evaluates rules.
	CanSilence bool `json:"canSilence"`
	// ReadAt is when the alerts were read, if the server no longer answers. FailedAt is when
	// it stopped to.
	ReadAt   time.Time `json:"readAt,omitzero"`
	FailedAt time.Time `json:"failedAt,omitzero"`
	Alerts   int       `json:"alerts"`
	// AskedAt is when the read of these alerts started: they tell nothing of what came after.
	AskedAt time.Time `json:"-"`
}

// State is what is known of all the servers.
type State struct {
	Servers []ServerStatus
	// Alerts are sorted: the most serious and the most recent ones first.
	Alerts []*Alert
	// Silences are those that are not over, the first to end first.
	Silences []*MergedSilence
}

// Watcher reads the alerts of the servers.
type Watcher struct {
	log *slog.Logger
	// changed gets each new state. It must be quick, and not use the watcher.
	changed func(State)

	// loops has the goroutines of the current servers, which stop ends.
	loops sync.WaitGroup
	stop  context.CancelFunc

	mu      sync.Mutex
	sources []*Source
}

// New returns a watcher without any server.
func New(log *slog.Logger, changed func(State)) *Watcher {
	return &Watcher{log: log, changed: changed}
}

// Wait returns once the reads have stopped, after the end of the context of Update.
func (w *Watcher) Wait() { w.loops.Wait() }

// Refresh reads all the servers again, and returns once the state has their answers.
func (w *Watcher) Refresh(ctx context.Context) {
	w.mu.Lock()
	sources := slices.Clone(w.sources)
	w.mu.Unlock()
	var all sync.WaitGroup
	for _, s := range sources {
		all.Go(func() { s.Refresh(ctx) })
	}
	all.Wait()
}

// Source returns a server by its name, or nil.
func (w *Watcher) Source(name string) *Source {
	w.mu.Lock()
	defer w.mu.Unlock()
	if i := slices.IndexFunc(w.sources, func(s *Source) bool { return s.server.Name == name }); i >= 0 {
		return w.sources[i]
	}
	return nil
}

// Update watches the servers of a configuration, instead of the previous ones. What is known
// of a server that does not change remains. Once nothing can fail, before is called, then the
// function of New.
func (w *Watcher) Update(ctx context.Context, c Config, before func()) error {
	sources := make([]*Source, len(c.Servers))
	for i, server := range c.Servers {
		var err error
		if sources[i], err = NewSource(server); err != nil {
			return err
		}
	}
	if w.stop != nil {
		w.stop()
		w.loops.Wait()
	}
	w.mu.Lock()
	for _, s := range sources {
		for _, old := range w.sources {
			if reflect.DeepEqual(old.server, s.server) {
				s.result = old.result
				s.used.Store(old.used.Load())
			}
		}
	}
	w.sources = sources
	before()
	w.render()
	w.mu.Unlock()
	ctx, w.stop = context.WithCancel(ctx)
	for _, s := range sources {
		w.loops.Go(func() { w.watch(ctx, s, c.Refresh, len(sources) > 1) })
	}
	return nil
}

func (w *Watcher) watch(ctx context.Context, s *Source, interval time.Duration, multiple bool) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var done chan struct{}
	for {
		started := time.Now()
		a, err := s.read(ctx)
		if ctx.Err() != nil {
			return
		}
		if multiple && err == nil {
			a.prepareKeys()
		}
		w.store(s, a, started, err)
		if done != nil {
			close(done)
		}
		done = nil
		select {
		case <-ticker.C:
		case done = <-s.wake:
		case <-ctx.Done():
			return
		}
	}
}

// store keeps the last alerts of a server that no longer answers: nothing tells that they are
// over.
func (w *Watcher) store(s *Source, a answer, started time.Time, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := &s.result
	now := time.Now()
	switch {
	case err != nil:
		r.failures++
		if r.err == "" {
			r.failedAt = now
			w.log.Error("a server does not answer, its last alerts remain", "server", s.server.Name, "error", err)
		}
		r.err = err.Error()
	default:
		if r.err != "" {
			w.log.Info("the server answers again", "server", s.server.Name)
		}
		a.keep(r.alerts)
		r.answer, r.askedAt, r.readAt, r.err, r.failedAt = a, started, now, "", time.Time{}
	}
	w.render()
}

func (r *result) state() string {
	switch {
	case r.err != "":
		return "down"
	case r.readAt.IsZero():
		return "unknown"
	}
	return "up"
}

// render tells the new state. The lock must be held.
func (w *Watcher) render() {
	state := State{Servers: []ServerStatus{}, Alerts: merge(w.sources), Silences: mergeSilences(w.sources)}
	for _, s := range w.sources {
		r := &s.result
		one := ServerStatus{Name: s.server.Name, ExternalURL: s.server.External, Version: r.version, State: r.state(), Error: r.err, FailedAt: r.failedAt, CanSilence: r.canSilence, Alerts: len(r.alerts), AskedAt: r.askedAt}
		if r.err != "" {
			one.ReadAt = r.readAt
		}
		state.Servers = append(state.Servers, one)
	}
	w.changed(state)
}

// prepareKeys runs before taking the watcher lock. With a single server there is
// no other server's refresh to reuse them, so the merge computes them directly.
func (a *answer) prepareKeys() {
	a.alertKeys = make([]alertKey, len(a.alerts))
	for i := range a.alerts {
		a.alertKeys[i] = a.alerts[i].mergeKey()
	}
	a.silenceKeys = make([]string, len(a.silences))
	for i := range a.silences {
		a.silenceKeys[i] = a.silences[i].mergeKey()
	}
}

type alertKey struct {
	labels, id string
}

func (a *sourceAlert) mergeKey() alertKey {
	data, _ := json.Marshal(a.labels) // Sorted by name. Texts have no error.
	sum := sha256.Sum256(data)
	return alertKey{string(data), hex.EncodeToString(sum[:8])}
}

// merge gathers the alerts of the servers: those with the same labels are the same one. What
// the servers that answer tell wins over what the others told.
func merge(sources []*Source) []*Alert {
	type entry struct {
		*Alert
		key       string
		levelRank int
	}
	// The largest source is a useful estimate even when servers share alerts.
	size := 0
	for _, s := range sources {
		size = max(size, len(s.result.alerts))
	}
	found := make(map[string]*Alert, size)
	entries := make([]entry, 0, size)
	for _, outdated := range []bool{false, true} {
		for _, s := range sources {
			if (s.result.err != "") != outdated {
				continue
			}
			for i := range s.result.alerts {
				a := &s.result.alerts[i]
				var key alertKey
				if s.result.alertKeys != nil {
					key = s.result.alertKeys[i]
				} else {
					key = a.mergeKey()
				}
				e := found[key.labels]
				if e == nil {
					e = &Alert{
						ID: key.id, Labels: a.labels, Annotations: a.annotations, State: a.state,
						Level: levelOf(a.labels), StartsAt: a.startsAt, Outdated: outdated, Kept: a.kept,
					}
					if e.Annotations == nil {
						e.Annotations = map[string]string{}
					}
					found[key.labels] = e
					entries = append(entries, entry{e, key.labels, rank(Levels, e.Level)})
				}
				if outdated == e.Outdated {
					switch difference := rank(states, a.state) - rank(states, e.State); {
					case difference < 0:
						e.State, e.Kept = a.state, a.kept
					case difference == 0:
						e.Kept = e.Kept && a.kept
					}
					if a.startsAt.Before(e.StartsAt) {
						e.StartsAt = a.startsAt
					}
				}
				e.Link = cmp.Or(e.Link, a.link)
				e.Servers = append(e.Servers, AlertServer{
					StartsAt: a.startsAt, Name: s.server.Name, State: a.state, Receivers: append([]string{}, a.receivers...), Silences: append([]Silence{}, a.silences...),
					InhibitedBy: append([]string{}, a.inhibitors...), MutedBy: append([]string{}, a.intervals...),
				})
			}
		}
	}
	slices.SortFunc(entries, func(a, b entry) int {
		if c := cmp.Compare(a.levelRank, b.levelRank); c != 0 {
			return c
		}
		if c := b.StartsAt.Compare(a.StartsAt); c != 0 {
			return c
		}
		return strings.Compare(a.key, b.key)
	})
	alerts := make([]*Alert, len(entries))
	for i, e := range entries {
		alerts[i] = e.Alert
	}
	return alerts
}
