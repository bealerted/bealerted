// Package discovery finds the addresses of servers, with the mechanisms and labels of
// Prometheus.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/relabel"
)

const (
	// DefaultRefresh is how often each mechanism is asked, by default.
	DefaultRefresh = 30 * time.Second
	// MinRefresh is the shortest interval between two requests.
	MinRefresh = time.Second
	// retry is how soon a mechanism that failed is asked again, at most.
	retry = 5 * time.Second
	// pause is the shortest time between two updates of a mechanism that is followed.
	pause = time.Second
	// lookupTimeout limits a request to the DNS.
	lookupTimeout = 10 * time.Second
)

// Names of the labels that give the address of a server.
const (
	addressLabel = "__address__"
	schemeLabel  = "__scheme__"
	// AlertsPath is the label of the path of an Alertmanager, that Prometheus and vmalert
	// have too. PathPrefix is the one of a data source.
	AlertsPath = "__alerts_path__"
	PathPrefix = "__path_prefix__"
)

// alertsAPI is the end of the path of an Alertmanager. The client adds it.
const alertsAPI = "/api/v2/alerts"

// Config tells how to find servers. The results of all the mechanisms are added.
type Config struct {
	// Scheme and Prefix are those of the servers, unless relabeling changes them.
	Scheme, Prefix string
	// PathLabel is the label that holds the path: AlertsPath or PathPrefix.
	PathLabel string
	// Relabel chooses the servers and changes their addresses, with their labels.
	Relabel relabel.Rules

	Static []Group
	Files  []Files
	HTTP   []HTTP
	DNS    []DNS
	Consul []Consul

	Kubernetes []Kubernetes
}

// Group is a list of addresses with the same labels.
type Group struct {
	Targets []string          `yaml:"targets"`
	Labels  map[string]string `yaml:"labels"`
}

// Files reads groups in files, in JSON or YAML.
type Files struct {
	Patterns []string
	Refresh  time.Duration
}

// HTTP reads groups in the answer of a server, in JSON.
type HTTP struct {
	httpclient.Config
	Refresh time.Duration
}

// DNS asks for records.
type DNS struct {
	Names []string
	// Type is SRV, A or AAAA. Port is only for the last two.
	Type    string
	Port    int
	Refresh time.Duration
	// Resolver is the one of the system if it is nil.
	Resolver *net.Resolver
}

// Consul asks a Consul agent for the instances of services.
type Consul struct {
	httpclient.Config
	Datacenter, Namespace, Partition string
	// Services are the names of the services. All of them if it is empty.
	Services []string
	// Tags are all required.
	Tags         []string
	NodeMeta     map[string]string
	Filter       string
	HealthFilter string
	TagSeparator string
	AllowStale   bool
	Refresh      time.Duration
}

// labels describe a server.
type labels = map[string]string

// provider finds servers with a mechanism.
type provider struct {
	// name is for the logs. It must not have secrets.
	name    string
	refresh time.Duration
	find    func(ctx context.Context) ([]labels, error)
	// follow is for a mechanism that says when something changed, instead of being asked again.
	follow func(ctx context.Context, changed func())

	// The next fields are protected by the mutex of the discovery.
	answered bool
	found    []labels
	failure  string
}

// Discovery finds servers until it is stopped. After a failure, the last servers found are
// kept.
type Discovery struct {
	config    Config
	log       *slog.Logger
	providers []*provider

	mu       sync.Mutex
	targets  []*url.URL
	invalid  string
	updated  bool
	failures uint64
}

// New returns a discovery that is not started. It fails if the certificates cannot be read.
func New(config Config, log *slog.Logger) (*Discovery, error) {
	d := &Discovery{config: config, log: log}
	if len(config.Static) > 0 {
		d.providers = append(d.providers, &provider{name: "static_configs", find: func(context.Context) ([]labels, error) {
			return expand(config.Static, nil), nil
		}})
	}
	for _, c := range config.Files {
		d.providers = append(d.providers, &provider{name: "file_sd_configs", refresh: c.Refresh, find: c.find})
	}
	for _, c := range config.HTTP {
		client, err := httpclient.New(c.Config)
		if err != nil {
			return nil, fmt.Errorf("http_sd_configs: %w", err)
		}
		d.providers = append(d.providers, &provider{name: "http_sd_configs", refresh: c.Refresh, find: func(ctx context.Context) ([]labels, error) {
			return c.find(ctx, client)
		}})
	}
	for _, c := range config.DNS {
		for _, name := range c.Names { // The failure of a name must not hide the others.
			d.providers = append(d.providers, &provider{name: "dns_sd_configs " + name, refresh: c.Refresh, find: func(ctx context.Context) ([]labels, error) {
				return c.find(ctx, name)
			}})
		}
	}
	for _, c := range config.Consul {
		client, err := httpclient.New(c.Config)
		if err != nil {
			return nil, fmt.Errorf("consul_sd_configs: %w", err)
		}
		d.providers = append(d.providers, &provider{name: "consul_sd_configs", refresh: c.Refresh, find: func(ctx context.Context) ([]labels, error) {
			return c.find(ctx, client)
		}})
	}
	for _, c := range config.Kubernetes {
		providers, err := c.providers(log)
		if err != nil {
			return nil, fmt.Errorf("kubernetes_sd_configs: %w", err)
		}
		d.providers = append(d.providers, providers...)
	}
	return d, nil
}

// Adopt takes the servers that a previous discovery found, if it has the same
// configuration. It must be called before Run.
func (d *Discovery) Adopt(old *Discovery) {
	if !reflect.DeepEqual(d.config, old.config) {
		return
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	for i, p := range old.providers {
		d.providers[i].answered, d.providers[i].found, d.providers[i].failure = p.answered, p.found, p.failure
	}
	d.targets, d.invalid, d.updated, d.failures = old.targets, old.invalid, old.updated, old.failures
}

// Targets returns the servers known now, sorted. It returns false before the first answer.
func (d *Discovery) Targets() ([]*url.URL, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.targets, d.updated
}

// Status describes the last results.
type Status struct {
	Targets int
	// Failures counts the requests that failed.
	Failures uint64
	// LastError is empty if every mechanism works.
	LastError string
}

// Status returns the state of the discovery.
func (d *Discovery) Status() Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	status := Status{Targets: len(d.targets), Failures: d.failures, LastError: d.invalid}
	for _, p := range d.providers {
		if p.failure != "" {
			status.LastError = p.name + ": " + p.failure
		}
	}
	return status
}

// Run looks for the servers until the context is done. It calls the function at each
// change, and after the first answers. The calls do not overlap, and must not use the
// discovery.
func (d *Discovery) Run(ctx context.Context, update func(targets []*url.URL)) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, p := range d.providers {
		if p.follow != nil {
			wg.Go(func() { d.follow(ctx, p, update) })
			continue
		}
		wg.Go(func() {
			for {
				found, err := p.find(ctx)
				if ctx.Err() != nil {
					return
				}
				d.record(p, found, err, update)
				if p.refresh == 0 {
					return
				}
				wait := p.refresh
				if err != nil {
					wait = min(wait, retry)
				}
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
		})
	}
}

// errWaiting is the error of a mechanism that has no answer yet.
var errWaiting = errors.New("no answer yet")

// follow updates the servers each time that the mechanism has changes.
func (d *Discovery) follow(ctx context.Context, p *provider, update func(targets []*url.URL)) {
	changes := make(chan struct{}, 1)
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Go(func() {
		p.follow(ctx, func() {
			select {
			case changes <- struct{}{}:
			default: // The next reading sees this change too.
			}
		})
	})
	for {
		select {
		case <-changes:
		case <-ctx.Done():
			return
		}
		found, err := p.find(ctx)
		if errors.Is(err, errWaiting) {
			continue
		}
		d.record(p, found, err, update)
		timer := time.NewTimer(pause)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
	}
}

func (d *Discovery) record(p *provider, found []labels, err error, update func(targets []*url.URL)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p.answered = true
	if err != nil {
		d.failures++
		if p.failure != err.Error() {
			d.log.Error("discovery failed, the servers already found are kept", "mechanism", p.name, "error", err)
		}
		p.failure = err.Error()
	} else {
		if p.failure != "" {
			d.log.Info("discovery works again", "mechanism", p.name)
		}
		p.found, p.failure = found, ""
	}
	targets, invalid := d.list()
	if invalid != "" && invalid != d.invalid {
		d.log.Error("a server is ignored", "error", invalid)
	}
	d.invalid = invalid
	complete := !slices.ContainsFunc(d.providers, func(p *provider) bool { return !p.answered })
	if !d.updated && len(targets) == 0 && !complete {
		return // The other mechanisms may find some.
	}
	if d.updated && slices.EqualFunc(targets, d.targets, func(a, b *url.URL) bool { return *a == *b }) {
		return
	}
	d.targets, d.updated = targets, true
	update(targets)
}

// list returns the addresses of the servers, without duplicates, and the first problem.
func (d *Discovery) list() ([]*url.URL, string) {
	found := map[string]*url.URL{}
	problem := ""
	for _, p := range d.providers {
		for _, set := range p.found {
			u, err := d.config.target(set)
			if err != nil {
				if problem == "" {
					problem = err.Error()
				}
				continue
			}
			if u != nil {
				found[u.String()] = u
			}
		}
	}
	list := make([]*url.URL, 0, len(found))
	for _, address := range slices.Sorted(maps.Keys(found)) {
		list = append(list, found[address])
	}
	return list, problem
}

// target returns the address of a server, or nil if relabeling drops it.
func (c *Config) target(found labels) (*url.URL, error) {
	set := maps.Clone(found)
	maps.DeleteFunc(set, func(_, value string) bool { return value == "" })
	set[schemeLabel] = c.Scheme
	path := strings.TrimRight(c.Prefix, "/")
	if c.PathLabel == AlertsPath {
		path += alertsAPI
	}
	// An address may be a URL, as in vmalert.
	address := set[addressLabel]
	if scheme, rest, ok := strings.Cut(address, "://"); ok {
		set[schemeLabel], address = scheme, rest
	}
	if host, rest, ok := strings.Cut(address, "/"); ok {
		address = host
		if rest != "" {
			path = "/" + rest
		}
	}
	set[addressLabel], set[c.PathLabel] = address, path
	if set[c.PathLabel] == "" {
		delete(set, c.PathLabel)
	}
	set = c.Relabel.Apply(set)
	if set == nil || set[addressLabel] == "" {
		return nil, nil //nolint:nilnil // Dropped, which is not an error.
	}
	path = set[c.PathLabel]
	if c.PathLabel == AlertsPath {
		path = strings.TrimSuffix(strings.TrimRight(path, "/"), alertsAPI)
	}
	if path = strings.Trim(path, "/"); path != "" {
		path = "/" + path
	}
	scheme := set[schemeLabel]
	if scheme == "" {
		scheme = "http"
	}
	u, err := url.Parse(scheme + "://" + set[addressLabel] + path)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		// It may hold a password.
		return nil, errors.New("invalid address of a server, want host:port, http://host:port or https://host:port")
	}
	return u, nil
}

// expand gives its labels to each address of the groups.
func expand(groups []Group, more labels) []labels {
	var list []labels
	for _, group := range groups {
		for _, target := range group.Targets {
			set := labels{}
			maps.Copy(set, group.Labels)
			maps.Copy(set, more)
			set[addressLabel] = target
			list = append(list, set)
		}
	}
	return list
}
