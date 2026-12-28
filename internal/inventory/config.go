package inventory

import (
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const (
	defaultListen  = "localhost:8885"
	defaultTimeout = 10 * time.Second
	defaultRefresh = 5 * time.Minute
	defaultLatest  = 6 * time.Hour
	// minLatest is a courtesy to the servers of the projects.
	minLatest = time.Minute
	gitHubURL = "https://api.github.com"
	// defaultStorage is next to the configuration, except for the service.
	defaultStorage = "ba-inventory-data"
)

// Config is the configuration of ba-inventory. The services are only there, never in the page.
type Config struct {
	Services    []Service
	Datasources []datasource.Config
	// GitHub is how to reach its API.
	GitHub httpclient.Config
	// OSV is how to reach the database of the vulnerabilities.
	OSV httpclient.Config
	// EndOfLife is how to reach the dates of the products.
	EndOfLife httpclient.Config
	// Servers are the bealerted, or the Alertmanagers, that receive the alerts. There may be none.
	Servers []watch.Server
	// Find is where to look for the services that nobody follows. It is nil if nobody asks.
	Find *Find
	// Report is the message about all the services. It is nil without any.
	Report *Report
	// StoragePath is where the state of the report is. Nothing is written without a report.
	StoragePath string
	// Labels are added to all the alerts.
	Labels map[string]string
	// Refresh is how often the versions that run are read, and RefreshLatest the latest ones.
	Refresh, RefreshLatest time.Duration
	// Users can log in. It is nil without accounts.
	Users *accounts.Config
	// MCP is for the AI assistants.
	MCP program.Assistants
	Web webconfig.Section
}

// Service is a program that runs somewhere.
type Service struct {
	// Name is unique.
	Name, Title string
	// Link is the address of the service for the people. It may be empty.
	Link   string
	Labels map[string]string
	// Running and Latest tell where the versions are. The latter is nil if nobody looks for it.
	Running Running
	Latest  *Latest
	// Notes tells whether to show the release notes. They are only read when someone asks.
	Notes bool
	// Vulnerabilities is nil if nobody looks for them.
	Vulnerabilities *Vulnerabilities
	// Support is nil if nobody looks for the end of the maintenance.
	Support *Support
	// Certificates are the addresses whose certificate is read. WarnBefore is when it expires soon,
	// or zero to depend on its life.
	Certificates []Endpoint
	WarnBefore   time.Duration
	// Levels are those of the alerts, by size of the update. An empty one sends no alert.
	Levels Levels
}

// Levels are the levels of the alerts, by reason: major, minor, patch, vulnerability, certificate and support.
type Levels map[string]string

// defaultLevels tell that an update can wait, but not a known vulnerability nor a certificate. The end
// of the maintenance is known long before.
var defaultLevels = Levels{"major": "low", "minor": "low", "patch": "low", vulnerability: "high", certificate: "high", support: "medium"}

// noAlert is written instead of a level.
const noAlert = "none"

// Running is where the version that runs is: at an address of the service, or in a data source.
type Running struct {
	Page
	// Datasource is empty for an address. Each series is an instance, whose version is in Label.
	Datasource, Query, Label string
	// Images are those of the containers whose tags are the versions, instead of a query.
	Images []string
}

// Page is an address whose answer has a version.
type Page struct {
	Connection httpclient.Config
	// JSON is the path of the version in the answer, such as build.version or 0.tag_name. A *
	// takes all the elements of a list. It may be empty.
	JSON []string
	// Pattern takes the version in the text, or in the values found by JSON. Its group, if there
	// is one, is the version. It may be nil.
	Pattern *regexp.Regexp
}

// Latest is where the versions of the project are.
type Latest struct {
	Page
	// GitHub is a repository, such as grafana/grafana, or empty.
	GitHub string
	// Kind is gitlab, gitea, image or empty, for the Project of a Source.
	Kind, Project string
	Source        Source
	// Prereleases also takes the versions that are not final.
	Prereleases bool
}

// Section implements program.Config.
func (c *Config) Section() webconfig.Section { return c.Web }

// Assistants implements program.Assisted.
func (c *Config) Assistants() program.Assistants { return c.MCP }

// Accounts implements program.Config.
func (c *Config) Accounts() *accounts.Config { return c.Users }

// Summary implements program.Config.
func (c *Config) Summary() string { return fmt.Sprintf("services: %d", len(c.Services)) }

type parser struct {
	*document.Parser
	directory string
	config    *Config
	// levels are those of the services that do not have their own.
	levels Levels
	// certificates are the settings of the services that do not have their own.
	certificates certificates
	// notes tells whether to show the release notes.
	notes bool
	// supportBefore is the one of the services that do not have their own.
	supportBefore document.Duration
	// servers are those of sources.
	servers []Source
}

// certificates tell whether to read the certificates, and when to warn.
type certificates struct {
	enabled bool
	before  document.Duration
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	c := &Config{}
	return c, program.ReadFile(path, func(d *document.Parser, directory string, root *yaml.Node) {
		p := &parser{Parser: d, directory: directory, config: c, notes: true}
		var services, datasources, github, sources, osv, endOfLife, servers, alerts, tls, maintenance, report, find, users, section, assistants *yaml.Node
		refresh, latest := document.Duration(defaultRefresh), document.Duration(defaultLatest)
		before := p.Count()
		found := p.Fields(root, "configuration", map[string]any{
			"services": &services, "datasources": &datasources, "servers": &servers, "alerts": &alerts, "certificates": &tls, "github": &github, "sources": &sources, "osv": &osv, "endoflife": &endOfLife, "support": &maintenance, "report": &report, "find": &find, "storage_path": &c.StoragePath, "accounts": &users, "web": &section, "mcp": &assistants,
			"refresh_interval": &refresh, "latest_interval": &latest, "release_notes": &p.notes,
		})
		c.Web = program.WebSection(d, directory, section, defaultListen)
		c.Users = accounts.Parse(d, directory, "ba-inventory", users)
		c.MCP = program.ParseAssistants(d, assistants)
		c.Refresh, c.RefreshLatest = time.Duration(refresh), time.Duration(latest)
		if c.Refresh < time.Second {
			p.Errorf(found["refresh_interval"], "refresh_interval must be at least 1s")
		}
		if c.RefreshLatest < minLatest {
			p.Errorf(found["latest_interval"], "latest_interval must be at least 1m, as the servers of the projects are not yours")
		}
		p.api(github, "github", &c.GitHub, gitHubURL)
		p.sources(sources)
		p.api(osv, "osv", &c.OSV, osvURL)
		p.api(endOfLife, "endoflife", &c.EndOfLife, endOfLifeURL)
		c.EndOfLife.Follow = true // Some products have several names.
		c.Servers = watch.Servers(d, directory, servers)
		if len(c.Servers) == 0 && found["alerts"] != nil {
			p.Errorf(found["alerts"], "alerts needs servers: they receive them")
		}
		c.Report = p.report(report)
		if c.StoragePath == "" {
			c.StoragePath = defaultStorage
			if state, service := program.StateDirectory("ba-inventory", directory); service {
				c.StoragePath = state
			}
		}
		if !filepath.IsAbs(c.StoragePath) {
			c.StoragePath = filepath.Join(directory, c.StoragePath)
		}
		var labels *yaml.Node
		p.levels = p.alerts(alerts, defaultLevels, map[string]any{"labels": &labels})
		c.Labels = p.alertLabels(labels)
		p.certificates = p.certificateSettings(tls, certificates{enabled: true}, nil)
		p.supportBefore, _ = p.supportWarning(maintenance, 0, nil)
		c.Datasources = datasource.Section(d, directory, datasources)
		c.Find = p.find(find)
		items := p.Items(services, "services")
		if len(items) == 0 && c.Find == nil && p.Count() == before { // With find, the page tells what to add.
			p.Errorf(root, "services must have at least one service")
		}
		names := map[string]bool{}
		for _, item := range items {
			one := p.service(item)
			if one.Name != "" && names[one.Name] {
				p.Errorf(item, "service %q is defined twice", one.Name)
			}
			names[one.Name] = true
			c.Services = append(c.Services, one)
		}
	})
}

// api reads how to reach a public API, or a copy of it.
func (p *parser) api(n *yaml.Node, name string, c *httpclient.Config, address string) {
	if document.IsNull(document.Resolve(n)) {
		n = &yaml.Node{Kind: yaml.MappingNode}
	}
	httpclient.Read(p.Parser, p.directory, n, name, c, defaultTimeout, address, nil)
}

// report returns nil without any.
func (p *parser) report(n *yaml.Node) *Report {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	r := &Report{}
	var schedule, timezone string
	found := p.Fields(n, "report", map[string]any{"schedule": &schedule, "timezone": &timezone, "server": &r.Server, "receiver": &r.Receiver, "url": &r.URL})
	if found == nil {
		return r
	}
	p.Required(n, found, "receiver", r.Receiver)
	location := time.Local
	if timezone != "" {
		var err error
		if location, err = time.LoadLocation(timezone); err != nil {
			p.Errorf(found["timezone"], "unknown timezone %q, want a name such as Europe/Paris", timezone)
			location = time.UTC
		}
	}
	if p.Required(n, found, "schedule", schedule) {
		var err error
		if r.Schedule, err = digest.ParseSchedule(schedule, location); err != nil {
			p.Errorf(found["schedule"], "invalid schedule: %w", err)
		}
	}
	names := make([]string, len(p.config.Servers))
	for k, server := range p.config.Servers {
		names[k] = server.Name
	}
	switch {
	case len(names) == 0:
		p.Errorf(n, "report needs servers: a bealerted sends it")
	case r.Server == "" && len(names) == 1:
		r.Server = names[0]
	case r.Server == "":
		p.Errorf(n, "server is required, as there are several: %s", strings.Join(names, ", "))
	case !slices.Contains(names, r.Server):
		p.Errorf(found["server"], "unknown server %q, want %s", r.Server, strings.Join(names, ", "))
	}
	if r.URL != "" && !isLink(r.URL) {
		p.Errorf(found["url"], "invalid url, want the address of this page for the people, such as https://versions.example.com")
	}
	return r
}

func isLink(text string) bool {
	u, err := url.Parse(text)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

func (p *parser) service(n *yaml.Node) Service {
	if name := p.Peek(n, "name"); name != "" {
		p.Context = fmt.Sprintf("service %q", name)
	}
	defer func() { p.Context = "" }()
	var s Service
	var labels, running, latest, vulnerabilities, maintenance, tls, alerts *yaml.Node
	found := p.Fields(n, "service", map[string]any{
		"name": &s.Name, "title": &s.Title, "link": &s.Link, "labels": &labels, "version": &running, "latest": &latest, "vulnerabilities": &vulnerabilities, "support": &maintenance, "certificates": &tls, "alerts": &alerts,
	})
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return s
	}
	p.Required(n, found, "name", s.Name)
	if s.Title == "" {
		s.Title = s.Name
	}
	if s.Link != "" && !isLink(s.Link) {
		p.Errorf(found["link"], "invalid link, want an address such as https://grafana.example.com")
	}
	s.Labels = p.alertLabels(labels)
	s.Levels = p.alerts(alerts, p.levels, nil)
	if document.IsNull(document.Resolve(running)) {
		p.Errorf(n, "version is required: it tells where the version that runs is")
	} else {
		s.Running = p.running(running)
	}
	if !document.IsNull(document.Resolve(latest)) {
		s.Latest = p.latest(latest)
		s.Notes = p.notes && s.Latest.hasNotes()
	}
	if !document.IsNull(document.Resolve(vulnerabilities)) {
		s.Vulnerabilities = p.vulnerabilities(vulnerabilities)
	}
	if !document.IsNull(document.Resolve(maintenance)) {
		s.Support = p.support(maintenance)
	}
	var addresses *yaml.Node
	settings := p.certificateSettings(tls, p.certificates, map[string]any{"addresses": &addresses})
	if chosen := p.addresses(addresses); settings.enabled {
		s.Certificates, s.WarnBefore = s.endpoints(chosen), time.Duration(settings.before)
	}
	return s
}

// certificateSettings reads a section certificates. What is missing is what was before.
func (p *parser) certificateSettings(n *yaml.Node, settings certificates, others map[string]any) certificates {
	if document.IsNull(document.Resolve(n)) {
		return settings
	}
	fields := map[string]any{"enabled": &settings.enabled, "warn_before": &settings.before}
	maps.Copy(fields, others)
	if found := p.Fields(n, "certificates", fields); found["warn_before"] != nil && settings.before <= 0 {
		p.Errorf(found["warn_before"], "warn_before must be positive")
	}
	return settings
}

// addresses returns nil if there is no list.
func (p *parser) addresses(n *yaml.Node) []string {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	all := []string{}
	for _, item := range p.Items(n, "addresses") {
		one, ok := hostPort(document.Resolve(item).Value)
		if !ok {
			p.Errorf(item, "invalid address, want ldap.example.com:636 or https://example.com")
		}
		all = append(all, one)
	}
	if len(all) == 0 {
		p.Errorf(n, "addresses must have at least one address: enabled: false reads no certificate")
	}
	return all
}

func (p *parser) vulnerabilities(n *yaml.Node) *Vulnerabilities {
	v := &Vulnerabilities{}
	found := p.Fields(n, "vulnerabilities", map[string]any{"ecosystem": &v.Ecosystem, "package": &v.Package, "github": &v.GitHub, "min_severity": &v.MinSeverity, "ignore": &v.Ignore})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return v
	}
	if found["github"] != nil {
		p.repository(found["github"], v.GitHub)
	}
	switch {
	case v.Package == "" && v.GitHub == "":
		p.Errorf(n, "vulnerabilities needs package, github or both")
	case v.Package == "" && found["ecosystem"] != nil:
		p.Errorf(found["ecosystem"], "ecosystem needs package")
	case found["ecosystem"] == nil && v.Package != "":
		v.Ecosystem = defaultEcosystem
	case found["ecosystem"] != nil && !slices.Contains(ecosystems, v.Ecosystem):
		p.Errorf(found["ecosystem"], "invalid ecosystem, want %s", strings.Join(ecosystems, ", "))
	}
	if v.MinSeverity != "" && !slices.Contains(severities, v.MinSeverity) {
		p.Errorf(found["min_severity"], "invalid min_severity, want %s", strings.Join(severities, ", "))
	}
	return v
}

// alerts reads the levels of the alerts. Those that are missing are the ones of before.
func (p *parser) alerts(n *yaml.Node, before Levels, others map[string]any) Levels {
	levels := maps.Clone(before)
	if document.IsNull(document.Resolve(n)) {
		return levels
	}
	read := map[string]*string{}
	fields := maps.Clone(others)
	if fields == nil {
		fields = map[string]any{}
	}
	for reason := range before {
		read[reason] = new(string)
		fields[reason] = read[reason]
	}
	found := p.Fields(n, "alerts", fields)
	for reason, level := range read {
		switch {
		case found[reason] == nil:
		case *level == noAlert:
			levels[reason] = ""
		case slices.Contains(watch.Levels, *level):
			levels[reason] = *level
		default:
			p.Errorf(found[reason], "invalid %s, want %s or %s", reason, strings.Join(watch.Levels, ", "), noAlert)
		}
	}
	return levels
}

// ownLabels are those that ba-inventory gives to its alerts.
var ownLabels = []string{"alertname", "service", "level"}

func (p *parser) alertLabels(n *yaml.Node) map[string]string {
	labels := p.Names(n, "label", nil)
	for _, name := range ownLabels {
		if _, exists := labels[name]; exists {
			p.Errorf(n, "the label %s is the one of ba-inventory: choose another name", name)
		}
	}
	return labels
}

// page reads an address and how to find the version in its answer.
func (p *parser) page(n *yaml.Node, what string, page *Page, others map[string]any) map[string]*yaml.Node {
	var path, pattern string
	fields := map[string]any{"json": &path, "pattern": &pattern}
	maps.Copy(fields, others)
	found := httpclient.Read(p.Parser, p.directory, n, what, &page.Connection, defaultTimeout, "", fields)
	page.Connection.Follow = true
	if path != "" {
		page.JSON = strings.Split(strings.TrimPrefix(path, "."), ".")
		if slices.Contains(page.JSON, "") {
			p.Errorf(found["json"], "invalid json, want a path such as build.version or *.tag_name")
		}
	}
	if pattern != "" {
		var err error
		if page.Pattern, err = regexp.Compile(pattern); err != nil {
			p.Errorf(found["pattern"], "invalid pattern: %w", err)
		} else if page.Pattern.NumSubexp() > 1 {
			p.Errorf(found["pattern"], "pattern must have one group at most, which is the version: write the others (?:...)")
		}
	}
	return found
}

// addressFields only have a meaning with an address.
var addressFields = []string{"json", "timeout", "headers", "basic_auth", "bearer_token", "bearer_token_file", "tls"}

// without refuses the fields that have no meaning with another one.
func (p *parser) without(found map[string]*yaml.Node, with string, names ...string) {
	for _, name := range names {
		p.Exclusive(found, with, name)
	}
}

func (p *parser) running(n *yaml.Node) Running {
	r := Running{Label: "version"}
	var images *yaml.Node
	found := p.page(n, "version", &r.Page, map[string]any{"datasource": &r.Datasource, "query": &r.Query, "label": &r.Label, image: &images})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return r
	}
	switch {
	case found[image] != nil:
		p.without(found, image, append(addressFields, "url", "query", "label")...)
		r.Images = p.images(images)
		datasource.Choose(p.Parser, p.config.Datasources, n, found["datasource"], &r.Datasource)
	case found["query"] == nil && found["datasource"] == nil:
		if found["url"] == nil {
			p.Errorf(n, "version needs url, query or image")
		}
		if found["label"] != nil {
			p.Errorf(found["label"], "label needs query")
		}
	default:
		p.without(found, "query", append(addressFields, "url")...)
		if !p.Required(n, found, "query", r.Query) {
			break
		}
		datasource.Choose(p.Parser, p.config.Datasources, n, found["datasource"], &r.Datasource)
		if r.Label == "" {
			p.Errorf(found["label"], "label must not be empty")
		}
	}
	return r
}

// images reads one image, or a list if several are the same program.
func (p *parser) images(n *yaml.Node) []string {
	items := []*yaml.Node{n}
	if one := document.Resolve(n); one != nil && one.Kind == yaml.SequenceNode {
		items = one.Content
	}
	var all []string
	for _, item := range items {
		one := document.Resolve(item)
		host, name, ok := repository(one.Value)
		if one.Kind != yaml.ScalarNode || !ok {
			p.Errorf(item, "invalid image, want a name without any tag, such as redis or quay.io/prometheus/prometheus")
			continue
		}
		all = append(all, short(host, name))
	}
	if len(items) == 0 {
		p.Errorf(n, "image must not be empty")
	}
	return all
}

var validRepository = regexp.MustCompile(`^[a-zA-Z0-9_-]+/[a-zA-Z0-9._-]+$`)

func (p *parser) latest(n *yaml.Node) *Latest {
	l := &Latest{}
	var project, repository, name string
	found := p.page(n, "latest", &l.Page, map[string]any{"github": &l.GitHub, gitLab: &project, gitea: &repository, image: &name, "prereleases": &l.Prereleases})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return l
	}
	switch {
	case found[gitLab] != nil:
		l.Kind = gitLab
		p.without(found, gitLab, append(addressFields, "url", "github", gitea, image)...)
		p.forge(found[gitLab], l, project)
	case found[gitea] != nil:
		l.Kind = gitea
		p.without(found, gitea, append(addressFields, "url", "github", image)...)
		p.forge(found[gitea], l, repository)
	case found[image] != nil:
		l.Kind = image
		p.without(found, image, append(addressFields, "url", "github")...)
		p.image(found[image], l, name)
	case found["github"] == nil && found["url"] == nil:
		p.Errorf(n, "latest needs github, gitlab, gitea, image or url")
	case found["github"] != nil:
		p.without(found, "github", append(addressFields, "url")...)
		p.repository(found["github"], l.GitHub)
	}
	return l
}

func (p *parser) repository(n *yaml.Node, name string) {
	if last := name[strings.LastIndex(name, "/")+1:]; !validRepository.MatchString(name) || last == "." || last == ".." {
		p.Errorf(n, "invalid github, want owner/name")
	}
}

// Check implements program.Config: it finds the files that cannot be read.
func (c *Config) Check() error {
	_, err := c.clients(slog.New(slog.DiscardHandler))
	return err
}
