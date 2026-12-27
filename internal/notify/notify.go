// Package notify sends alerts to Alertmanager servers.
package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/delivery"
	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/relabel"
)

const (
	// maxBatch is the number of alerts in a request, as in Prometheus.
	maxBatch    = 256
	maxResponse = 1 << 20
)

// Config describes an Alertmanager.
type Config struct {
	// Name identifies the Alertmanager in the logs.
	Name string
	httpclient.Config
	// Discovery finds the addresses of several Alertmanagers, that share the other
	// settings. The URL is nil. It is nil for a single Alertmanager.
	Discovery *discovery.Config
	// Relabel is only for this Alertmanager, after the common rules.
	Relabel relabel.Rules
}

// Alert is the state of an alert to send.
type Alert struct {
	Labels      map[string]string
	Annotations map[string]string
	StartsAt    time.Time
	// EndsAt is when a resolved alert ended. For a firing alert, it is in the
	// future: Alertmanager resolves it at this time if it gets no news.
	EndsAt time.Time
	// GeneratorURL is the link of the alert. The manager sets it.
	GeneratorURL string
	// ExpiresAt is when it becomes useless to send this state.
	ExpiresAt time.Time
	// Headers are added to the request.
	Headers []document.Header
}

// Manager sends each alert to every Alertmanager.
type Manager struct {
	labels  map[string]string
	relabel relabel.Rules
	source  string
	groups  []*group
	local   []Local
	// merged is about the alerts for local, each sender has its own.
	merged merged
}

// Local receives the alerts inside the program. It must not wait.
type Local func(alerts []Alert)

// New returns a manager that is not started. The external labels are added to the
// alerts that do not have them, then the rules are applied. The source is the address
// of bealerted, for the links of the alerts. It may be empty.
func New(configs []Config, externalLabels map[string]string, rules relabel.Rules, source string, log *slog.Logger, local ...Local) (*Manager, error) {
	m := &Manager{labels: externalLabels, relabel: rules, source: source, local: local}
	for _, config := range configs {
		g, err := newGroup(config, len(rules) > 0, log)
		if err != nil {
			return nil, fmt.Errorf("Alertmanager %q: %w", config.Name, err) //nolint:staticcheck // It is a name.
		}
		m.groups = append(m.groups, g)
	}
	return m, nil
}

// link returns the address of the rule of an alert in the web interface.
func (m *Manager) link(labels map[string]string) string {
	if m.source == "" {
		return ""
	}
	return strings.TrimRight(m.source, "/") + "/ba-ui/#/rules?" + url.Values{"group": {labels["alertgroup"]}, "rule": {labels["alertname"]}}.Encode()
}

func (m *Manager) withExternal(labels map[string]string) map[string]string {
	all := maps.Clone(m.labels)
	if all == nil {
		all = map[string]string{}
	}
	maps.Copy(all, labels)
	return all
}

// Labels returns the labels that an alert has once it is sent, before the rules of each
// Alertmanager. They are nil if it is not sent.
func (m *Manager) Labels(labels map[string]string) map[string]string {
	return m.relabel.Apply(m.withExternal(labels))
}

// Send plans the sending of alerts and returns at once.
func (m *Manager) Send(alerts ...Alert) {
	if len(alerts) == 0 || len(m.groups)+len(m.local) == 0 {
		return
	}
	// Local delivery without relabeling needs neither merge keys nor tenant headers.
	if len(m.groups) == 0 && len(m.relabel) == 0 {
		list := make([]Alert, len(alerts))
		for i, a := range alerts {
			a.GeneratorURL = m.link(a.Labels)
			a.Labels = m.withExternal(a.Labels)
			list[i] = a
		}
		for _, receive := range m.local {
			receive(list)
		}
		return
	}
	complete := make([]labeled, 0, len(alerts))
	for _, alert := range alerts {
		labels := m.withExternal(alert.Labels)
		original := relabel.Key(labels)
		alert.GeneratorURL = m.link(alert.Labels) // The labels of the rule may be changed below.
		if alert.Labels = m.relabel.Apply(labels); alert.Labels != nil {
			complete = append(complete, labeled{original: original, tenant: fmt.Sprintf("%q", alert.Headers), Alert: alert})
		}
	}
	for _, g := range m.groups {
		g.send(complete)
	}
	if len(m.local) == 0 {
		return
	}
	if len(m.relabel) > 0 {
		for i := range complete {
			complete[i].tenant = "" // Local does not know the headers.
		}
		complete = m.merged.add(complete)
	}
	list := make([]Alert, len(complete))
	for i, alert := range complete {
		list[i] = alert.Alert
	}
	for _, receive := range m.local {
		receive(list)
	}
}

// send plans the sending of alerts to this server.
func (s *sender) send(alerts []labeled) {
	if len(s.relabel) > 0 {
		relabeled := make([]labeled, 0, len(alerts))
		for _, alert := range alerts {
			if alert.Labels = s.relabel.Apply(alert.Labels); alert.Labels != nil {
				relabeled = append(relabeled, alert)
			}
		}
		alerts = relabeled
	}
	if s.merges {
		alerts = s.merged.add(alerts)
	}
	items := make(map[string]*item, len(alerts))
	for _, alert := range alerts {
		i := &item{
			payload: payload{
				Labels: alert.Labels, Annotations: alert.Annotations, StartsAt: alert.StartsAt, EndsAt: alert.EndsAt, GeneratorURL: alert.GeneratorURL,
			},
			expiresAt: alert.ExpiresAt,
			headers:   alert.Headers,
			tenant:    alert.tenant,
		}
		items[i.tenant+relabel.Key(alert.Labels)] = i
	}
	s.add(items)
}

// Run sends the alerts until the context is done. Those that remain wait for Flush
// or Adopt.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, g := range m.groups {
		wg.Go(func() { g.run(ctx) })
	}
	wg.Wait()
}

// Flush tries once to send what remains, after the end of Run.
func (m *Manager) Flush() {
	var wg sync.WaitGroup
	for _, s := range m.senders() {
		wg.Go(s.loop.Flush)
	}
	wg.Wait()
}

// Adopt takes what the servers with the same names did not receive from a previous
// one, which must be stopped. It must be called before Run.
func (m *Manager) Adopt(old *Manager) {
	m.merged.adopt(&old.merged)
	previous := old.senders()
	for _, g := range m.groups {
		for _, other := range old.groups {
			if g.config.Name == other.config.Name {
				g.adopt(other, previous)
			}
		}
	}
}

// senders returns those of all the groups.
func (m *Manager) senders() []*sender {
	var list []*sender
	for _, g := range m.groups {
		g.mu.Lock()
		list = append(list, g.senders...)
		g.mu.Unlock()
	}
	return list
}

// Status returns the state of the deliveries to each server.
func (m *Manager) Status() []delivery.Status {
	list := []delivery.Status{}
	for _, s := range m.senders() {
		list = append(list, s.status())
	}
	return list
}

// Discoveries returns the state of those that find Alertmanagers, by name.
func (m *Manager) Discoveries() map[string]discovery.Status {
	all := map[string]discovery.Status{}
	for _, g := range m.groups {
		if g.finder != nil {
			all[g.config.Name] = g.finder.Status()
		}
	}
	return all
}

type payload struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL,omitempty"`
}

type item struct {
	payload
	expiresAt time.Time
	headers   []document.Header
	// tenant identifies the headers: alerts of a request share them.
	tenant string
}

// sender sends alerts to an Alertmanager. It keeps the last state of each alert
// until it is sent: a server that is down does not lose alerts, and receives each
// one only once when it is back.
type sender struct {
	name string
	// address identifies a server of a discovery. Never show it: its path may be a secret.
	address string
	client  *httpclient.Client
	// relabel is only for this server.
	relabel relabel.Rules
	// merges tells whether relabeling can make alerts identical.
	merges bool
	merged merged
	log    *slog.Logger
	loop   *delivery.Loop
	// stop ends the loop of a server that does not exist anymore.
	stop context.CancelFunc

	mu      sync.Mutex
	pending map[string]*item
}

func (s *sender) add(items map[string]*item) {
	s.mu.Lock()
	maps.Copy(s.pending, items)
	s.mu.Unlock()
	s.loop.Wake()
}

func (s *sender) adopt(old *sender) {
	s.loop.Counters.Adopt(&old.loop.Counters)
	s.merged.adopt(&old.merged)
	old.mu.Lock()
	pending := old.pending
	old.pending = map[string]*item{}
	old.mu.Unlock()
	s.add(pending)
}

func (s *sender) status() delivery.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loop.Counters.Status(s.name, len(s.pending))
}

// sendBatch sends a part of the pending alerts. It returns false if there is
// none, and an error if they must be sent again.
func (s *sender) sendBatch(ctx context.Context) (bool, error) {
	batch := s.next(time.Now())
	if len(batch) == 0 {
		return false, nil
	}
	alerts := make([]payload, 0, len(batch))
	var headers []document.Header
	for _, key := range slices.Sorted(maps.Keys(batch)) {
		alerts = append(alerts, batch[key].payload)
		headers = batch[key].headers
	}
	body, err := json.Marshal(alerts)
	if err != nil {
		return false, err
	}
	response, err := s.client.Post(ctx, httpclient.Request{
		Path: "/api/v2/alerts", ContentType: "application/json", Body: body, Headers: headers, MaxResponse: maxResponse,
	})
	if err != nil {
		return false, err
	}
	if response.StatusCode/100 != 2 {
		if delivery.Temporary(response.StatusCode) {
			return false, response.Error()
		}
		// The same request would fail again. Alertmanager keeps the valid alerts of
		// a request that has invalid ones.
		s.log.Error("alerts refused", "count", len(batch), "error", response.Error())
		s.loop.Counters.Refused.Add(uint64(len(batch)))
	} else {
		s.loop.Counters.Sent.Add(uint64(len(batch)))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, i := range batch {
		// The alert may have changed during the request.
		if s.pending[key] == i {
			delete(s.pending, key)
		}
	}
	return true, nil
}

// next returns alerts that can be sent in the same request.
func (s *sender) next(now time.Time) map[string]*item {
	s.mu.Lock()
	defer s.mu.Unlock()
	batch := map[string]*item{}
	tenant := ""
	for key, i := range s.pending {
		if i.expiresAt.Before(now) {
			delete(s.pending, key)
			s.loop.Counters.Dropped.Add(1)
			continue
		}
		if len(batch) == 0 {
			tenant = i.tenant
		}
		if i.tenant == tenant {
			batch[key] = i
			if len(batch) == maxBatch {
				break
			}
		}
	}
	return batch
}
