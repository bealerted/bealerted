package config

import (
	"maps"
	"slices"

	"go.yaml.in/yaml/v3"
)

// Feature is a part of bealerted that the alerts do not need. All of them are enabled, unless
// the configuration disables them. Its value is its name in the configuration.
type Feature string

// The features.
const (
	WebInterface      Feature = "web_interface"
	HomePage          Feature = "home_page"
	History           Feature = "history"
	ReceiverTests     Feature = "receiver_tests"
	DatasourceChecks  Feature = "datasource_checks"
	Metrics           Feature = "metrics"
	HTTPReload        Feature = "http_reload"
	NotifierHistory   Feature = "notifier_history"
	Digests           Feature = "digests"
	RouteSimulator    Feature = "route_simulator"
	Messages          Feature = "messages"
	RecurringSilences Feature = "recurring_silences"
	MissingData       Feature = "missing_data"
	AuditLog          Feature = "audit_log"
	MCP               Feature = "mcp"
	UnstableAlerts    Feature = "unstable_alerts"
	NoisyAlerts       Feature = "noisy_alerts"
	AlertGraphs       Feature = "alert_graphs"
	RuleTrials        Feature = "rule_trials"
	RelatedAlerts     Feature = "related_alerts"
	Objectives        Feature = "objectives"
)

var allFeatures = []Feature{WebInterface, HomePage, History, ReceiverTests, DatasourceChecks, Metrics, HTTPReload, NotifierHistory, Digests, RouteSimulator, Messages, RecurringSilences, MissingData, AuditLog, MCP, UnstableAlerts, NoisyAlerts, AlertGraphs, RuleTrials, RelatedAlerts, Objectives}

// Enabled tells whether a feature is enabled. It accepts a nil configuration.
func (c *Config) Enabled(f Feature) bool { return c == nil || !c.disabled[f] }

// Disabled lists the features that are disabled.
func (c *Config) Disabled() []Feature {
	if c == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(c.disabled))
}

func (p *parser) features(n *yaml.Node) {
	if n == nil {
		return
	}
	values, targets := map[Feature]*bool{}, map[string]any{}
	for _, f := range allFeatures {
		enabled := true
		values[f], targets[string(f)] = &enabled, &enabled
	}
	p.Fields(n, "features", targets)
	p.result.disabled = map[Feature]bool{}
	for f, enabled := range values {
		if !*enabled {
			p.result.disabled[f] = true
		}
	}
}
