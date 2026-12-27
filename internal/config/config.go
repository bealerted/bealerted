// Package config loads the configuration of bealerted.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/kuberules"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/relabel"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// Config is the configuration of bealerted.
type Config struct {
	// EvaluationInterval is the interval of the groups that do not set one.
	EvaluationInterval time.Duration
	// External describes this instance to the templates.
	External template.External
	// Datasources has at least one element if something is about the rules. Names are unique.
	Datasources []datasource.Config
	// Alertmanagers receive the alerts. There may be none. Names are unique.
	Alertmanagers []notify.Config
	// AlertRelabel changes the labels of the alerts, external ones included, wherever they
	// are sent.
	AlertRelabel relabel.Rules
	// ResendDelay is how often an alert that does not change is sent again.
	ResendDelay time.Duration
	// RemoteWrite receives the series of the recording rules and the state of the
	// alerts. There may be none. Names are unique.
	RemoteWrite []remotewrite.Config
	// RestoreFrom is the name of the data source that holds the state of the alerts.
	// It is empty if there is none.
	RestoreFrom string
	// RuleFiles and RuleTemplates are the patterns of the rule files, and of the template files
	// that they can call. Those of the command line replace them.
	RuleFiles, RuleTemplates []string
	// KubernetesRules tells where to read the rules that are objects of Kubernetes. Names are unique.
	KubernetesRules []kuberules.Config
	// Sections has the routes, the receivers and what else notifies the alerts. It is nil if
	// there is none.
	Sections *alertmanager.Sections
	// Digests are the summaries of the history to send. Names are unique.
	Digests []digest.Digest
	// Accounts are the people who can log in to ba-ui and use the API. It is nil if there is none.
	Accounts *accounts.Config
	// Settings are what the command line can also set.
	Settings Settings

	disabled map[Feature]bool
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(path, data)
}

// Parse reads a configuration. The name is only used in errors. It replaces
// %{NAME} with the value of the environment variable NAME, if it exists.
//
// It reports every problem at once, as *document.Error values joined in a
// single error. Errors never show secrets. With an error, the result is nil, or only
// has the Sections, to report their problems too.
func Parse(name string, data []byte) (*Config, error) {
	p := &parser{Parser: document.NewParser(name), name: name, directory: filepath.Dir(name)}
	documents := 0
	p.Read(data, func(root *yaml.Node) {
		documents++
		if documents > 1 {
			p.Errorf(root, "the configuration must be a single YAML document")
			return
		}
		p.config(root)
	})
	if documents == 0 && p.Count() == 0 {
		p.Errorf(nil, "%w", errNoDatasource)
	}
	if err := p.Err(); err != nil {
		if p.result.Sections == nil {
			return nil, err
		}
		return &Config{Sections: p.result.Sections}, err
	}
	return &p.result, nil
}

var errNoDatasource = errors.New("datasources must have at least one data source")

// Resolve chooses the data source of a rule group. It is a rules.Resolver.
//
// A group that names its data source gets that one. Otherwise its type selects
// the kind of data source, metrics being the default as in vmalert, and exactly one data
// source must match. A single data source is used by the groups without a type,
// whatever it is.
func (c *Config) Resolve(name, groupType string) (string, query.Language, error) {
	if groupType != "" && !slices.Contains([]string{rules.TypeMetrics, rules.TypeLogs, rules.TypeLoki}, groupType) {
		return name, "", rules.UnknownType(groupType)
	}
	if name != "" {
		for _, d := range c.Datasources {
			if d.Name != name {
				continue
			}
			if groupType != "" && groupType != rules.TypeOf(d.Type.Language()) {
				return name, "", fmt.Errorf("a group of type %s cannot use the data source %q, of type %s", groupType, name, d.Type)
			}
			return name, d.Type.Language(), nil
		}
		return name, "", fmt.Errorf("unknown data source %q", name)
	}

	var candidates []datasource.Config
	for _, d := range c.Datasources {
		if rules.TypeOf(d.Type.Language()) == cmp.Or(groupType, rules.TypeMetrics) {
			candidates = append(candidates, d)
		}
	}
	if groupType == "" && len(c.Datasources) == 1 {
		candidates = c.Datasources
	}
	switch len(candidates) {
	case 1:
		return candidates[0].Name, candidates[0].Type.Language(), nil
	case 0:
		return "", "", errors.New("no data source of the configuration matches this group")
	}
	names := make([]string, len(candidates))
	for i, d := range candidates {
		names[i] = d.Name
	}
	return "", "", fmt.Errorf("several data sources match this group, set datasource to one of: %s", strings.Join(names, ", "))
}

type parser struct {
	*document.Parser
	name, directory string
	result          Config
}

// ruleFields are about the rules, which need a data source.
var ruleFields = []string{
	"evaluation_interval", "external_labels", "datasources", "alertmanagers", "alert_relabel_configs", "resend_delay",
	"remote_write", "restore_from", "rule_files", "rule_templates", "kubernetes_rules",
}

func (p *parser) config(root *yaml.Node) {
	var (
		sources, alertmanagers, remoteWrite, externalLabels, relabeling, features *yaml.Node
		ruleFiles, ruleTemplates, web, users, storage, others, digests            *yaml.Node
		assistants, flapping, kubernetesRules                                     *yaml.Node
		externalURL                                                               string
	)
	interval := document.Duration(defaultInterval)
	resend := document.Duration(defaultResendDelay)
	before := p.Count()
	targets := map[string]any{
		"evaluation_interval":   &interval,
		"external_url":          &externalURL,
		"external_labels":       &externalLabels,
		"datasources":           &sources,
		"alertmanagers":         &alertmanagers,
		"alert_relabel_configs": &relabeling,
		"resend_delay":          &resend,
		"remote_write":          &remoteWrite,
		"restore_from":          &p.result.RestoreFrom,
		"features":              &features,
		"rule_files":            &ruleFiles,
		"rule_templates":        &ruleTemplates,
		"kubernetes_rules":      &kubernetesRules,
		"web":                   &web,
		"accounts":              &users,
		"storage":               &storage,
		"cluster":               &others,
		"digests":               &digests,
		"mcp":                   &assistants,
		"unstable_alerts":       &flapping,
		"log_notifications":     &p.result.Settings.LogNotifications,
	}
	for _, name := range alertmanager.SectionNames {
		targets[name] = new(*yaml.Node)
	}
	found := p.Fields(root, "configuration", targets)
	p.result.Sections = alertmanager.NewSections(p.name, root, found)
	p.result.RuleFiles, p.result.RuleTemplates = p.paths(ruleFiles, "rule_files"), p.paths(ruleTemplates, "rule_templates")
	p.result.Settings.Section = webconfig.ParseSection(p.Parser, p.directory, web)
	p.result.Accounts = accounts.Parse(p.Parser, p.directory, "bealerted", users)
	p.storage(storage)
	p.assistants(assistants)
	p.unstable(flapping)
	p.result.Settings.Cluster = cluster.Parse(p.Parser, others, p.path, "http://bealerted-2:8880")
	p.digests(digests)
	if interval <= 0 {
		p.Errorf(found["evaluation_interval"], "evaluation_interval must be positive")
	}
	if time.Duration(resend) < time.Second {
		p.Errorf(found["resend_delay"], "resend_delay must be at least 1s")
	}
	p.result.ResendDelay = time.Duration(resend)
	p.result.EvaluationInterval = time.Duration(interval)
	p.result.AlertRelabel = relabel.Parse(p.Parser, relabeling, "alert_relabel_configs")
	p.result.External = template.External{Labels: p.Names(externalLabels, "label", nil)}
	if externalURL != "" {
		u, err := httpclient.BaseAddress(externalURL)
		if err != nil {
			p.Errorf(found["external_url"], "invalid external_url, want an address such as https://alerts.example.com/path")
		} else {
			p.result.External.URL, p.result.External.Path = u.String(), u.Path
		}
	}
	p.features(features)
	items := p.Items(sources, "datasources")
	// An instance that only receives alerts has no data source.
	needed := len(found) == 0 || slices.ContainsFunc(ruleFields, func(name string) bool { return found[name] != nil })
	if len(items) == 0 && needed && p.Count() == before {
		p.Errorf(root, "%w", errNoDatasource)
	}
	names := map[string]bool{}
	for _, n := range items {
		d := p.datasource(n)
		if d.Name != "" && names[d.Name] {
			p.Errorf(n, "data source %q is defined twice", d.Name)
		}
		names[d.Name] = true
		p.result.Datasources = append(p.result.Datasources, d)
	}
	p.kubernetesRules(kubernetesRules)
	names = map[string]bool{}
	for _, n := range p.Items(alertmanagers, "alertmanagers") {
		a := p.alertmanager(n)
		if a.Name != "" && names[a.Name] {
			p.Errorf(n, "Alertmanager %q is defined twice", a.Name)
		}
		names[a.Name] = true
		p.result.Alertmanagers = append(p.result.Alertmanagers, a)
	}
	names = map[string]bool{}
	for _, n := range p.Items(remoteWrite, "remote_write") {
		w := p.remoteWrite(n)
		if w.Name != "" && names[w.Name] {
			p.Errorf(n, "remote write %q is defined twice", w.Name)
		}
		names[w.Name] = true
		p.result.RemoteWrite = append(p.result.RemoteWrite, w)
	}
	p.restoreFrom(found["restore_from"], remoteWrite)
}

const (
	defaultInterval = time.Minute
	defaultTimeout  = 30 * time.Second
	// Same values as Prometheus.
	defaultNotifyTimeout = 10 * time.Second
	defaultResendDelay   = time.Minute
)

func (p *parser) datasource(n *yaml.Node) datasource.Config {
	var (
		d    datasource.Config
		kind string
	)
	defer func() { p.Context = "" }()
	found := p.server(n, "data source", &d.Name, &d.Config, &d.Discovery, defaultTimeout, map[string]any{"type": &kind})
	if found != nil && p.Required(n, found, "type", kind) {
		d.Type = datasource.Type(kind)
		if d.Type.Language() == "" {
			p.Errorf(found["type"], "unknown type %q, want %s, %s, %s or %s", kind,
				datasource.VictoriaMetrics, datasource.VictoriaLogs, datasource.Prometheus, datasource.Loki)
		}
	}
	return d
}

func (p *parser) alertmanager(n *yaml.Node) notify.Config {
	var a notify.Config
	defer func() { p.Context = "" }()
	var relabeling *yaml.Node
	p.server(n, "Alertmanager", &a.Name, &a.Config, &a.Discovery, defaultNotifyTimeout, map[string]any{"alert_relabel_configs": &relabeling})
	a.Relabel = relabel.Parse(p.Parser, relabeling, "alert_relabel_configs")
	if a.Discovery != nil {
		a.Discovery.PathLabel = discovery.AlertsPath
	}
	return a
}

func (p *parser) remoteWrite(n *yaml.Node) remotewrite.Config {
	var w remotewrite.Config
	defer func() { p.Context = "" }()
	found := p.server(n, "remote write", &w.Name, &w.Config, nil, defaultTimeout, nil)
	if w.URL != nil && strings.Trim(w.URL.Path, "/") == "" {
		p.Errorf(found["url"], "the url must have the path of the remote write API, such as /api/v1/write")
	}
	return w
}

// restoreFrom checks or chooses the data source that holds the state of the alerts.
func (p *parser) restoreFrom(n, remoteWrite *yaml.Node) {
	name := &p.result.RestoreFrom
	if len(p.result.RemoteWrite) == 0 {
		if *name != "" {
			p.Errorf(n, "restore_from requires remote_write")
		}
		return
	}
	var metrics []string
	for _, d := range p.result.Datasources {
		if d.Type.Logs() {
			continue
		}
		if d.Name == *name {
			return
		}
		metrics = append(metrics, d.Name)
	}
	switch {
	case *name != "":
		p.Errorf(n, "restore_from: no data source named %q holds metrics", *name)
	case len(metrics) == 1:
		*name = metrics[0]
	case len(metrics) > 1:
		p.Errorf(remoteWrite, "restore_from is required, to choose where the state of the alerts is read: %s", strings.Join(metrics, ", "))
	}
}

// server reads the settings common to every server. It returns the fields found,
// or nil if n is not a mapping. The context of the errors remains set.
//
// The url may be replaced with a discovery, unless finder is nil.
func (p *parser) server(n *yaml.Node, what string, name *string, c *httpclient.Config, finder **discovery.Config, defaultTimeout time.Duration, more map[string]any) map[string]*yaml.Node {
	if name := p.Peek(n, "name"); name != "" {
		p.Context = fmt.Sprintf("%s %q", what, name)
	}
	var address string
	settings := httpclient.NewSettings(c, defaultTimeout)
	targets := map[string]any{"name": name, "url": &address}
	maps.Copy(targets, settings.Fields())
	maps.Copy(targets, more)
	var find discoveryFields
	if finder != nil {
		maps.Copy(targets, find.fields())
	}
	found := p.Fields(n, what, targets)
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	p.Required(n, found, "name", *name)
	if finder != nil {
		*finder = p.discovery(n, found, &find)
	}
	if finder == nil || *finder == nil {
		c.URL = httpclient.ParseAddress(p.Parser, n, found, "url", address)
	}
	settings.Check(p.Parser, found, finder != nil && *finder != nil)
	return found
}
