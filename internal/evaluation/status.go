package evaluation

import (
	"maps"
	"time"

	"github.com/bealerted/bealerted/internal/delivery"
	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/rules"
)

// Status describes an engine.
type Status struct {
	Groups []GroupStatus
	// Sources are the data sources, in the order of the configuration.
	Sources []SourceStatus
	// Alertmanagers and RemoteWrite describe what is sent to each server.
	Alertmanagers []delivery.Status
	RemoteWrite   []delivery.Status
	// Discoveries has the discovery of each group of Alertmanagers, by name. Those of the
	// data sources are in Sources.
	Discoveries map[string]discovery.Status
}

// GroupStatus describes a group and its evaluations.
type GroupStatus struct {
	counters
	File string
	// Config is the group of the file. Rules has more details about its rules.
	Config   rules.Group
	Interval time.Duration
	Rules    []RuleStatus
}

// RuleStatus describes a rule and its evaluations.
type RuleStatus struct {
	counters
	Config rules.Rule
	// Labels are those of the group and of the rule.
	Labels map[string]string
	// Alerts are the pending and firing alerts.
	Alerts []Alert
	// Checked tells whether the data that the rule needs is looked for, and MissingData has the
	// selectors that no longer find anything.
	Checked     bool
	MissingData []string
}

// Status returns the current state of the engine.
func (e *Engine) Status() Status {
	e.mu.RLock()
	groups, sources, notifier, writer := e.groups, e.sources, e.notifier, e.writer
	e.mu.RUnlock()
	status := Status{Alertmanagers: notifier.Status(), Discoveries: notifier.Discoveries(), RemoteWrite: writer.Status()}
	for _, s := range sources {
		status.Sources = append(status.Sources, s.status())
	}
	for _, group := range groups {
		status.Groups = append(status.Groups, group.Status())
	}
	return status
}

// Status returns the current state of the group.
func (g *Group) Status() GroupStatus {
	g.mu.Lock()
	status := GroupStatus{counters: g.status, File: g.file, Config: g.config, Interval: g.interval}
	g.mu.Unlock()
	for _, entry := range g.entries {
		entry.mu.Lock()
		rule := RuleStatus{counters: entry.status, Config: entry.config, Labels: map[string]string{}, Checked: len(entry.needs) > 0, MissingData: entry.missing}
		entry.mu.Unlock()
		maps.Copy(rule.Labels, g.config.Labels)
		maps.Copy(rule.Labels, entry.config.Labels)
		if entry.alerting != nil {
			for _, alert := range entry.alerting.Alerts() {
				if alert.State != Resolved {
					rule.Alerts = append(rule.Alerts, alert)
				}
			}
		}
		status.Rules = append(status.Rules, rule)
	}
	return status
}
