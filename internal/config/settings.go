package config

import (
	"errors"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/unstable"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// Settings are what the options of the command line also set. An option wins over the
// configuration. A nil pointer means that the default value is used.
type Settings struct {
	webconfig.Section
	// StoragePath is the directory of the state. It is empty to keep it in memory.
	StoragePath       *string
	HistoryRetention  *time.Duration
	NotifierRetention *time.Duration
	AuditRetention    *time.Duration
	Cluster           cluster.Config
	LogNotifications  bool
	// AssistantChanges are the names of the tools that let an AI assistant change something.
	AssistantChanges []string
	// Unstable tells which alerts start too often. A reload is enough to change it.
	Unstable unstable.Settings
}

// UnstableAlerts returns the settings of the unstable alerts, without any start if they are disabled.
func (c *Config) UnstableAlerts() unstable.Settings {
	switch {
	case !c.Enabled(UnstableAlerts):
		return unstable.Settings{}
	case c == nil:
		return unstable.Default
	}
	return c.Settings.Unstable
}

// The changes that an AI assistant can do if the configuration allows them.
const (
	CreateSilence = "create_silence"
	EndSilence    = "end_silence"
)

// RulePatterns returns the patterns of the rule files. Those of the command line, if any, are
// used instead of the configuration, which may be nil.
func (c *Config) RulePatterns(commandLine []string) []string {
	if len(commandLine) > 0 || c == nil {
		return commandLine
	}
	return c.RuleFiles
}

// TemplatePatterns is like RulePatterns for the template files of the rules.
func (c *Config) TemplatePatterns(commandLine []string) []string {
	if len(commandLine) > 0 || c == nil {
		return commandLine
	}
	return c.RuleTemplates
}

// Changed returns the names of the settings that differ. They need a restart. A nil
// configuration has none.
func (c *Config) Changed(next *Config) []string {
	values := func(c *Config) map[string]any {
		if c == nil {
			c = &Config{}
		}
		s := c.Settings
		all := map[string]any{
			"storage.path": s.StoragePath, "storage.history_retention": s.HistoryRetention, "storage.notifier_retention": s.NotifierRetention,
			"storage.audit_retention": s.AuditRetention,
			"cluster":                 s.Cluster, "log_notifications": s.LogNotifications,
		}
		maps.Copy(all, s.Values())
		return all
	}
	var changed []string
	if (c.Users() == nil) != (next.Users() == nil) {
		changed = append(changed, "accounts") // An error in the file must not open the access.
	}
	before, after := values(c), values(next)
	for _, name := range slices.Sorted(maps.Keys(before)) {
		if !reflect.DeepEqual(before[name], after[name]) {
			changed = append(changed, name)
		}
	}
	return changed
}

// path returns a path that starts from the directory of the configuration, like in Prometheus.
func (p *parser) path(text string) string {
	if text == "" || filepath.IsAbs(text) {
		return text
	}
	return filepath.Join(p.directory, text)
}

func (p *parser) paths(n *yaml.Node, what string) []string {
	var list []string
	for _, item := range p.Items(n, what) {
		var text string
		if err := item.Decode(&text); err != nil {
			p.FieldError(item, what, err)
			continue
		}
		if text == "" {
			p.Errorf(item, "%s must not have an empty path", what)
			continue
		}
		list = append(list, p.path(text))
	}
	return list
}

func (p *parser) assistants(n *yaml.Node) {
	if document.IsNull(document.Resolve(n)) {
		return
	}
	var allowed *yaml.Node
	p.Fields(n, "mcp", map[string]any{"allow": &allowed})
	known := []string{CreateSilence, EndSilence}
	for _, item := range p.Items(allowed, "allow") {
		if name := document.Resolve(item).Value; slices.Contains(known, name) {
			p.result.Settings.AssistantChanges = append(p.result.Settings.AssistantChanges, name)
		} else {
			p.Errorf(item, "unknown change %q in allow, want %s", name, strings.Join(known, " or "))
		}
	}
}

func (p *parser) unstable(n *yaml.Node) {
	s := &p.result.Settings.Unstable
	*s = unstable.Default
	if document.IsNull(document.Resolve(n)) {
		return
	}
	within, calm := document.Duration(s.Within), document.Duration(s.Calm)
	found := p.Fields(n, "unstable_alerts", map[string]any{"starts": &s.Starts, "within": &within, "calm": &calm})
	s.Within, s.Calm = time.Duration(within), time.Duration(calm)
	if s.Starts < 2 || s.Starts > unstable.MaxStarts {
		p.Errorf(found["starts"], "starts must be from 2 to %d: to disable it, use features: {unstable_alerts: false}", unstable.MaxStarts)
	}
	for name, value := range map[string]time.Duration{"within": s.Within, "calm": s.Calm} {
		if value < time.Second {
			p.Errorf(found[name], "%s must be at least 1s", name)
		}
	}
}

func (p *parser) storage(n *yaml.Node) {
	if document.IsNull(document.Resolve(n)) {
		return
	}
	var history, notifier, audit *document.Duration
	s := &p.result.Settings
	found := p.Fields(n, "storage", map[string]any{"path": &s.StoragePath, "history_retention": &history, "notifier_retention": &notifier, "audit_retention": &audit})
	for name, field := range map[string]struct {
		value  *document.Duration
		target **time.Duration
	}{"history_retention": {history, &s.HistoryRetention}, "notifier_retention": {notifier, &s.NotifierRetention}, "audit_retention": {audit, &s.AuditRetention}} {
		if field.value != nil {
			p.NotNegative(found[name], name, *field.value < 0)
			value := time.Duration(*field.value)
			*field.target = &value
		}
	}
}

// The defaults that several programs need.
const (
	DefaultListen           = "localhost:8880"
	DefaultHistoryRetention = 90 * 24 * time.Hour
)

// ErrLoggingCluster is the error of a cluster that only logs its notifications.
var ErrLoggingCluster = errors.New("a cluster cannot be used with --log-notifications: the other instances would believe that the notifications are sent")

// ExternalAddress returns the address of bealerted for the people. By default, it is the
// name of the machine with the port of the API, like in Alertmanager.
func ExternalAddress(text, listen string) (*url.URL, error) {
	if text != "" {
		u, err := httpclient.BaseAddress(text)
		if err != nil {
			return nil, errors.New("invalid --external-url, want an address such as https://alerts.example.com/path")
		}
		return u, nil
	}
	host, err := os.Hostname()
	if err != nil {
		host = "localhost"
	}
	if _, port, err := net.SplitHostPort(listen); err == nil && port != "" {
		host = net.JoinHostPort(host, port)
	}
	return &url.URL{Scheme: "http", Host: host}, nil
}
