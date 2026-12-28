package evaluation

import (
	"maps"
	"slices"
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
	// Pending and Firing count the active alerts, even in a summary.
	Pending, Firing int
	// Alerts are the pending and firing alerts, omitted in a summary.
	Alerts []Alert
	// Checked tells whether the data that the rule needs is looked for, and MissingData has the
	// selectors that no longer find anything.
	Checked     bool
	MissingData []string
}

// Status returns the current state of the engine.
func (e *Engine) Status() Status { return e.snapshot(true) }

// Summary returns the same status without the individual alerts.
func (e *Engine) Summary() Status { return e.snapshot(false) }

// ServerStatus returns the state of the data sources and delivery servers
// without visiting rules or alerts.
func (e *Engine) ServerStatus() Status {
	status, _ := e.servers()
	return status
}

// Capture the server and group references under the same lock across reloads.
func (e *Engine) servers() (Status, []*Group) {
	e.mu.RLock()
	groups, sources, notifier, writer := e.groups, e.sources, e.notifier, e.writer
	e.mu.RUnlock()
	status := Status{Alertmanagers: notifier.Status(), Discoveries: notifier.Discoveries(), RemoteWrite: writer.Status()}
	for _, s := range sources {
		status.Sources = append(status.Sources, s.status())
	}
	return status, groups
}

func (e *Engine) snapshot(details bool) Status {
	status, groups := e.servers()
	for _, group := range groups {
		status.Groups = append(status.Groups, group.snapshot(details))
	}
	return status
}

// Status returns the current state of the group.
func (g *Group) Status() GroupStatus { return g.snapshot(true) }

func (g *Group) snapshot(details bool) GroupStatus {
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
			entry.alerting.fillStatus(&rule, details)
		}
		status.Rules = append(status.Rules, rule)
	}
	return status
}

// Read counts and, when requested, the sorted alerts from the same snapshot.
func (r *AlertingRule) fillStatus(rule *RuleStatus, details bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var keys []string
	if details {
		keys = make([]string, 0, len(r.alerts))
	}
	for key, a := range r.alerts {
		switch a.State {
		case Resolved:
			continue
		case Firing:
			rule.Firing++
		default:
			rule.Pending++
		}
		if details {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return
	}
	slices.Sort(keys)
	rule.Alerts = make([]Alert, len(keys))
	for i, key := range keys {
		rule.Alerts[i] = r.alerts[key]
	}
}
