// Package inventory is ba-inventory: a web page with the version of each service that runs, and
// the latest version of its project.
package inventory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/web"
)

const usage = `Usage: ba-inventory <command>

Commands:
  run --config <file> [--listen <address>]
           Show the versions of the services of the configuration on a web
           page, http://localhost:8885 by default. SIGHUP reloads the file.
           --listen replaces the address of the configuration
  check --config <file>
           Check the configuration, without connecting to anything
  find [--config <file>] [<file>|-]...
           Write the lines of the configuration for the services that run and
           that it does not follow. They are read in the data source of its
           find, or in the output of docker, podman or kubectl:
             docker ps --format json | ba-inventory find -
             kubectl get pods -A -o json | ba-inventory find -
           Exit code: 0 if all are followed, 1 if some are not, 2 on error
  version, --version
           Show the version`

// Path is the address of the page.
const Path = "/ba-inventory/"

const apiPath = "/api/ba-inventory/v1/"

const (
	// maxTogether is how many requests are sent at the same time.
	maxTogether = 8
	// retry is when a latest version that cannot be read is asked again, if it is sooner.
	retry = 10 * time.Minute
)

//go:embed static
var embedded embed.FS

// Run is a command.Runner.
func Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "find" { // Before there is a configuration.
		return findCommand(ctx, args[1:], stdout, stderr)
	}
	return program.Program[*Config]{Name: "ba-inventory", Usage: usage, Load: Load, New: newInventory}.Run(ctx, args, version, stdout, stderr)
}

// States of a service.
const (
	Current   = "current"
	Update    = "update"
	Unknown   = "unknown"
	Untracked = "untracked" // Nobody looks for its latest version.
)

// View is what the page shows.
type View struct {
	Version  string   `json:"version"`
	Services []Status `json:"services"`
	// Servers receive the alerts. There may be none.
	Servers []watch.Receiver `json:"servers"`
	// Report is nil without any.
	Report *ReportStatus `json:"report,omitempty"`
	// Found is nil if nobody looks for the services that are not followed.
	Found *FoundStatus `json:"found,omitempty"`
}

// Status is a service with its versions.
type Status struct {
	Name   string            `json:"name"`
	Title  string            `json:"title"`
	Link   string            `json:"link,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	State  string            `json:"state"`
	// Size is major, minor or patch, for an update. The oldest version that runs decides.
	Size string `json:"size,omitempty"`
	// Reason tells why the state is unknown.
	Reason string `json:"reason,omitempty"`
	// Level is the one of the alert, the most serious one if there are several. It is empty without one.
	Level string `json:"level,omitempty"`
	// Running has the oldest version first. It is empty until it is read.
	Running []Version `json:"running"`
	Latest  *Release  `json:"latest,omitempty"`
	// Notes tells that there is an update, whose release notes can be asked.
	Notes bool `json:"notes,omitempty"`
	// RunningCheck and LatestCheck tell how the last reads went. After a failure, the versions are
	// those of the last success. The latter is nil if nobody looks for the latest version.
	RunningCheck Check  `json:"runningCheck"`
	LatestCheck  *Check `json:"latestCheck,omitempty"`
	// Vulnerabilities are those of the versions that run. They are nil if nobody looks for them, or
	// if they are unknown: VulnerabilitiesCheck is then not nil.
	Vulnerabilities      []Vulnerability `json:"vulnerabilities,omitzero"`
	VulnerabilitiesCheck *Check          `json:"vulnerabilitiesCheck,omitempty"`
	// Support is the maintenance of the versions that run, in the same order. It is nil if nobody
	// looks for it. SupportCheck is nil if all the dates are in the configuration.
	Support      []VersionSupport `json:"support,omitzero"`
	SupportCheck *Check           `json:"supportCheck,omitempty"`
	// Certificates are those of the addresses of the service. There is none without HTTPS.
	Certificates []Certificate `json:"certificates,omitempty"`
}

// Check is the result of the last read.
type Check struct {
	// ReadAt is the last success.
	ReadAt time.Time `json:"readAt,omitzero"`
	Error  string    `json:"error,omitempty"`
	done   bool
}

// entry is a service, with what was read.
type entry struct {
	service               Service
	running               []Version
	instances             map[string]seen
	latest                *Release
	advisories            []advisory
	runningRead, lastRead Check
	advisoriesRead        Check
	certificates          []*endpoint
	product               *product
	productRead           Check
	// warned are the versions of the last alert about the maintenance.
	warned []string
	// notes are nil until they are read, and once the service is up to date.
	notes        *Notes
	notesFailing bool
	// changed tells that the versions may be other ones.
	changed chan struct{}
}

type inventory struct {
	program.Host

	mu      sync.Mutex
	entries []*entry
	config  *Config
	// gitHub is the one of the configuration.
	gitHub  *gitHub
	sources []*source
	clients *clients
	sender  *watch.Sender
	content []byte
	etag    string
	report  reporter
	// containers is what ran at the last read, and finding what is not followed of it.
	containers []container
	finding    Finding
	findRead   Check

	// stop ends the loops of the current configuration.
	stop  context.CancelFunc
	loops sync.WaitGroup
}

func newInventory(host program.Host) program.Service[*Config] {
	i := &inventory{Host: host}
	i.sender = watch.NewSender(host.Log, i.findings, func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		i.render()
	})
	return i
}

// clients are those of a configuration.
type clients struct {
	running, latest map[string]*httpclient.Client
	datasources     map[string]*datasource.Client
	// known has the containers of each data source, for several services.
	known     *cache[running]
	gitHub    *gitHub
	sources   []*source
	osv       *osv
	endOfLife *endOfLife
	servers   []*watch.Source
	notes     *cache[Notes]
	// certificates are in the order of the addresses of each service.
	certificates map[string][]*certificateReader
}

func (c *Config) clients(log *slog.Logger) (*clients, error) {
	all := &clients{running: map[string]*httpclient.Client{}, latest: map[string]*httpclient.Client{}, datasources: map[string]*datasource.Client{}, known: newCache[running](c.Refresh / 2), certificates: map[string][]*certificateReader{}}
	var errs []error
	add := func(to map[string]*httpclient.Client, name string, connection httpclient.Config) {
		client, err := httpclient.New(connection)
		if err != nil {
			errs = append(errs, fmt.Errorf("service %q: %w", name, err))
		}
		to[name] = client
	}
	for _, s := range c.Services {
		if s.Running.Datasource == "" {
			add(all.running, s.Name, s.Running.Connection)
		}
		if s.Latest != nil && s.Latest.GitHub == "" && s.Latest.Kind == "" {
			add(all.latest, s.Name, s.Latest.Connection)
		}
		for _, one := range s.Certificates {
			reader, err := newCertificateReader(one)
			if err != nil {
				errs = append(errs, fmt.Errorf("service %q: %w", s.Name, err))
			}
			all.certificates[s.Name] = append(all.certificates[s.Name], reader)
		}
	}
	for _, d := range c.Datasources {
		client, err := datasource.New(d, log)
		errs = append(errs, err)
		all.datasources[d.Name] = client
	}
	for _, server := range c.Servers {
		source, err := watch.NewSource(server)
		errs = append(errs, err)
		all.servers = append(all.servers, source)
	}
	client, err := httpclient.New(c.GitHub)
	if err != nil {
		errs = append(errs, fmt.Errorf("github: %w", err))
	}
	keep := min(c.RefreshLatest/2, time.Hour)
	for _, s := range c.Services {
		if s.Latest == nil || s.Latest.Kind == "" || all.source(s.Latest) != nil {
			continue
		}
		one, err := newSource(s.Latest, keep)
		if err != nil {
			errs = append(errs, fmt.Errorf("service %q: %w", s.Name, err))
		}
		all.sources = append(all.sources, one)
	}
	all.gitHub = &gitHub{client: client, cache: newCache[[]gitHubRelease](keep), published: newCache[[]repositoryAdvisory](keep)}
	if client, err = httpclient.New(c.OSV); err != nil {
		errs = append(errs, fmt.Errorf("osv: %w", err))
	}
	all.notes = newCache[Notes](keep)
	all.notes.forget = true
	all.osv = &osv{client: client, cache: newCache[[]advisory](keep)}
	if client, err = httpclient.New(c.EndOfLife); err != nil {
		errs = append(errs, fmt.Errorf("endoflife: %w", err))
	}
	all.endOfLife = &endOfLife{client: client, cache: newCache[*product](keep)}
	return all, errors.Join(errs...)
}

// source returns the server that has the latest version of a service, or nil.
func (c *clients) source(l *Latest) *source {
	for _, one := range c.sources {
		if one.is(l) {
			return one
		}
	}
	return nil
}

// Update implements program.Service. The services that did not change keep their versions.
func (i *inventory) Update(ctx context.Context, c *Config) error {
	clients, err := c.clients(i.Log)
	if err != nil {
		return err
	}
	if err := i.openReport(c); err != nil {
		return err
	}
	if i.stop != nil {
		i.stop()
		i.loops.Wait()
	}
	i.mu.Lock()
	before := map[string]*entry{}
	for _, e := range i.entries {
		before[e.service.Name] = e
	}
	sameGitHub, sameOSV := i.config != nil && reflect.DeepEqual(i.config.GitHub, c.GitHub), i.config != nil && reflect.DeepEqual(i.config.OSV, c.OSV)
	if sameGitHub { // A reload does not make it accept more requests.
		clients.gitHub.closedUntil = i.gitHub.closed()
	}
	i.gitHub = clients.gitHub
	for _, one := range clients.sources {
		for _, old := range i.sources {
			if old.kind == one.kind && reflect.DeepEqual(old.config, one.config) {
				one.closedUntil = old.closed()
			}
		}
	}
	i.sources, i.clients = clients.sources, clients
	entries := make([]*entry, len(c.Services))
	for k, s := range c.Services {
		e := &entry{service: s, changed: make(chan struct{}, 1)}
		for _, one := range s.Certificates {
			e.certificates = append(e.certificates, &endpoint{Endpoint: one})
		}
		if old := before[s.Name]; old != nil {
			if reflect.DeepEqual(old.service.Running, s.Running) {
				e.running, e.instances, e.runningRead = old.running, old.instances, old.runningRead
				if !i.sameDatasource(c, s.Running.Datasource) { // It is asked again now, not after the interval.
					e.runningRead.done = false
				}
			}
			if reflect.DeepEqual(old.service.Latest, s.Latest) {
				e.latest, e.lastRead = old.latest, old.lastRead
				if s.Notes {
					e.notes, e.notesFailing = old.notes, old.notesFailing
				}
				if s.Latest != nil && s.Latest.GitHub != "" && !sameGitHub {
					e.lastRead.done = false
				}
			}
			if s.Vulnerabilities.same(old.service.Vulnerabilities) {
				e.advisories, e.advisoriesRead = old.advisories, old.advisoriesRead
				if !sameGitHub && s.Vulnerabilities.GitHub != "" || !sameOSV && s.Vulnerabilities.Package != "" {
					e.advisoriesRead.done = false
				}
			}
			if now, was := s.Support, old.service.Support; now != nil && was != nil {
				e.warned = old.warned
				if now.Product == was.Product {
					e.product, e.productRead = old.product, old.productRead
					e.productRead.done = e.productRead.done && reflect.DeepEqual(i.config.EndOfLife, c.EndOfLife)
				}
			}
			for k, one := range e.certificates {
				for _, known := range old.certificates {
					if known.Endpoint == one.Endpoint {
						e.certificates[k] = known
					}
				}
			}
		}
		entries[k] = e
	}
	i.sender.Use(c.Servers)
	i.useReport(c)
	if c.Find == nil || i.config == nil || i.config.Find == nil || i.config.Find.Datasource != c.Find.Datasource || !i.sameDatasource(c, c.Find.Datasource) {
		i.containers, i.findRead = nil, Check{}
	}
	i.entries, i.config = entries, c
	i.finding = Finding{}
	if c.Find != nil {
		i.finding = look(i.containers, c.Services, c.Find.Ignore)
	}
	i.render()
	i.mu.Unlock()

	ctx, i.stop = context.WithCancel(ctx)
	room := make(chan struct{}, maxTogether)
	for _, e := range entries {
		i.follow(ctx, room, e, &e.runningRead, "the version that runs", c.Refresh, c.Refresh, func(ctx context.Context) (func(), error) {
			versions, err := clients.readRunning(ctx, &e.service, c.Refresh)
			return func() { e.running = e.remember(versions, time.Now()) }, err
		})
		if e.service.Latest != nil {
			i.follow(ctx, room, e, &e.lastRead, "the latest version", c.RefreshLatest, min(c.RefreshLatest, retry), func(ctx context.Context) (func(), error) {
				release, err := clients.readLatest(ctx, &e.service)
				return func() { e.latest = release }, err
			})
		}
		if c.gathered(&e.service) {
			i.loops.Go(func() { i.gather(ctx, room, clients, e) })
		}
		if v := e.service.Vulnerabilities; v != nil {
			i.follow(ctx, room, e, &e.advisoriesRead, "the known vulnerabilities", c.RefreshLatest, min(c.RefreshLatest, retry), func(ctx context.Context) (func(), error) {
				all, err := clients.readVulnerabilities(ctx, v)
				return func() { e.advisories = all }, err
			})
		}
	}
	for _, e := range entries {
		if s := e.service.Support; s != nil && s.Product != "" {
			i.follow(ctx, room, e, &e.productRead, "the end of the maintenance", c.RefreshLatest, min(c.RefreshLatest, retry), func(ctx context.Context) (func(), error) {
				found, err := clients.endOfLife.read(ctx, s.Product)
				return func() { e.product = found }, err
			})
		}
		for k, one := range e.certificates {
			i.follow(ctx, room, e, &one.read, "the certificate of "+one.Address, c.Refresh, c.Refresh, func(ctx context.Context) (func(), error) {
				leaf, problem, err := clients.certificates[e.service.Name][k].get(ctx)
				return func() { one.leaf, one.problem = leaf, problem }, err
			})
		}
	}
	if c.Find != nil {
		i.follow(ctx, room, nil, &i.findRead, "what runs", c.Refresh, c.Refresh, func(ctx context.Context) (func(), error) {
			all, err := clients.containers(ctx, c.Find.Datasource, c.Refresh)
			return func() { i.containers, i.finding = all, look(all, c.Services, c.Find.Ignore) }, err
		})
	}
	if len(clients.servers) > 0 {
		i.loops.Go(func() { i.sender.Run(ctx, clients.servers) })
	}
	if c.Report != nil {
		k := slices.IndexFunc(c.Servers, func(s watch.Server) bool { return s.Name == c.Report.Server })
		i.loops.Go(func() { i.sendReports(ctx, c.Report, clients.servers[k]) })
		i.loops.Go(func() { i.checkReceiver(ctx, c.Report, clients.servers[k]) })
	}
	return nil
}

// sameDatasource tells whether a data source did not change. The lock must be held.
func (i *inventory) sameDatasource(c *Config, name string) bool {
	find := func(c *Config) *datasource.Config {
		for k := range c.Datasources {
			if c.Datasources[k].Name == name {
				return &c.Datasources[k]
			}
		}
		return nil
	}
	return reflect.DeepEqual(find(i.config), find(c))
}

// follow reads a version again and again until the end of the context. The entry is nil for what is not about
// one service.
func (i *inventory) follow(ctx context.Context, room chan struct{}, e *entry, check *Check, what string, interval, again time.Duration, read func(ctx context.Context) (use func(), err error)) {
	i.mu.Lock()
	wait := time.Duration(0)
	if check.done && check.Error == "" { // A reload does not ask everything again.
		wait = max(0, time.Until(check.ReadAt.Add(interval)))
	}
	i.mu.Unlock()
	var about []any
	if e != nil {
		about = []any{"service", e.service.Name}
	}
	i.loops.Go(func() {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		for {
			select {
			case <-timer.C:
			case <-ctx.Done():
				return
			}
			select {
			case room <- struct{}{}:
			case <-ctx.Done():
				return
			}
			use, err := read(ctx)
			<-room
			if ctx.Err() != nil {
				return
			}
			next := interval
			i.mu.Lock()
			before := check.Error
			check.done = true
			if err != nil {
				check.Error, next = watch.OneLine(err.Error()), again
			} else {
				check.Error, check.ReadAt = "", time.Now()
				use()
			}
			after := check.Error
			i.render()
			i.mu.Unlock()
			switch {
			case after != "" && before == "":
				i.Log.Warn(what+" cannot be read", append(about, "error", after)...)
			case after == "" && before != "":
				i.Log.Info(what+" is read again", about...)
			}
			// Not all at the same time.
			timer.Reset(next + rand.N(next/10+1))
		}
	})
}

func (c *clients) readRunning(ctx context.Context, s *Service, interval time.Duration) ([]Version, error) {
	if len(s.Running.Images) > 0 {
		all, err := c.containers(ctx, s.Running.Datasource, interval)
		if err != nil {
			return nil, err
		}
		return s.Running.images(all)
	}
	if s.Running.Datasource != "" {
		return s.Running.query(ctx, c.datasources[s.Running.Datasource], interval)
	}
	found, err := s.Running.get(ctx, c.running[s.Name])
	if err != nil {
		return nil, err
	}
	instances := map[string][]string{}
	for _, version := range found {
		instances[version] = nil
	}
	return sorted(instances), nil
}

func (c *clients) readLatest(ctx context.Context, s *Service) (*Release, error) {
	var releases []Release
	switch {
	case s.Latest.Kind != "":
		var err error
		if releases, err = c.source(s.Latest).releases(ctx, s.Latest); err != nil {
			return nil, err
		}
	case s.Latest.GitHub != "":
		var err error
		if releases, err = c.gitHub.releases(ctx, s.Latest); err != nil {
			return nil, err
		}
	default:
		found, err := s.Latest.get(ctx, c.latest[s.Name])
		if err != nil {
			return nil, err
		}
		for _, version := range found {
			releases = append(releases, Release{Version: version})
		}
	}
	return s.Latest.newest(releases)
}

// readVulnerabilities needs all the sources: with a part of them, a version could look safe.
func (c *clients) readVulnerabilities(ctx context.Context, v *Vulnerabilities) ([]advisory, error) {
	var all []advisory
	if v.Package != "" {
		known, err := c.osv.read(ctx, v)
		if err != nil {
			return nil, err
		}
		all = append(all, known...)
	}
	if v.GitHub != "" {
		published, err := c.gitHub.advisories(ctx, v.GitHub)
		if err != nil {
			return nil, fmt.Errorf("the advisories of the project: %w", err)
		}
		all = append(all, v.published(published)...)
	}
	return merge(all), nil
}

// Wait implements program.Service.
func (i *inventory) Wait() {
	i.loops.Wait()
	if i.report.storage == nil {
		return
	}
	if err := i.report.storage.Close(); err != nil {
		i.Log.Error("the storage is not closed", "error", err)
	}
}

// status compares the versions. The lock must be held.
func (e *entry) status() Status {
	s := &e.service
	one := Status{
		Name: s.Name, Title: s.Title, Link: s.Link, Labels: s.Labels, State: Unknown, Running: e.running, Latest: e.latest, RunningCheck: e.runningRead,
	}
	if one.Running == nil {
		one.Running = []Version{}
	}
	e.vulnerable(&one)
	e.supported(&one, time.Now())
	for _, c := range e.certificates {
		one.Certificates = append(one.Certificates, c.status(s.WarnBefore, time.Now()))
	}
	if s.Latest == nil {
		one.State = Untracked
		return one
	}
	check := e.lastRead
	one.LatestCheck = &check
	if len(e.running) == 0 || e.latest == nil {
		if e.runningRead.done && e.lastRead.done {
			one.Reason = "a version was never read"
		}
		return one
	}
	latest, _ := parse(e.latest.Version) // It was chosen because it is one.
	one.State = Current
	if text := e.incomparable(); text != "" {
		one.State, one.Reason = Unknown, fmt.Sprintf("%q cannot be compared", text)
		return one
	}
	if oldest, _ := parse(e.running[0].Version); oldest.compare(latest) < 0 {
		one.State, one.Size = Update, oldest.size(latest)
		one.Notes = s.Notes
	}
	return one
}

// incomparable returns the first version that runs and is not one, or an empty text.
func (e *entry) incomparable() string {
	for _, version := range e.running {
		if _, ok := parse(version.Version); !ok {
			return version.Version
		}
	}
	return ""
}

// vulnerable adds the vulnerabilities to a status, if they are known.
func (e *entry) vulnerable(one *Status) {
	v := e.service.Vulnerabilities
	if v == nil {
		return
	}
	check := e.advisoriesRead
	one.VulnerabilitiesCheck = &check
	if len(e.running) == 0 || check.ReadAt.IsZero() || e.incomparable() != "" {
		return
	}
	one.Vulnerabilities = v.vulnerable(e.advisories, e.running)
}

// render writes the page once for everyone. The lock must be held.
func (i *inventory) render() {
	view := View{Version: i.Version, Services: make([]Status, len(i.entries)), Servers: i.sender.Receivers(), Report: i.reportStatus(time.Now()), Found: i.foundStatus()}
	for k, e := range i.entries {
		view.Services[k] = e.status()
		select {
		case e.changed <- struct{}{}:
		default:
		}
		if len(view.Servers) > 0 {
			view.Services[k].Level = view.Services[k].level(e.service.Levels)
		}
	}
	i.sender.Wake()
	slices.SortStableFunc(view.Services, func(a, b Status) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)), cmp.Compare(a.Name, b.Name))
	})
	content, err := json.Marshal(view)
	if err != nil {
		i.Log.Error("the page cannot be written", "error", err)
		return
	}
	sum := sha256.Sum256(content)
	i.content, i.etag = content, `"`+hex.EncodeToString(sum[:8])+`"`
}

// Public implements program.Service.
func (i *inventory) Public(*http.Request) bool { return false }

// Handle implements program.Service.
func (i *inventory) Handle(mux *http.ServeMux) {
	mux.Handle("GET /{$}", web.Redirect(Path))
	mux.Handle("GET "+strings.TrimSuffix(Path, "/"), web.Redirect(Path))
	mux.Handle("GET "+Path, web.Interface(Path, embedded))
	mux.HandleFunc("GET "+apiPath+"services", func(w http.ResponseWriter, r *http.Request) {
		i.mu.Lock()
		content, etag := i.content, i.etag
		i.mu.Unlock()
		send(w, r, content, etag)
	})
	mux.HandleFunc("GET "+apiPath+"notes", i.serveNotes)
	mux.HandleFunc("GET "+apiPath+"report", i.serveReport)
	mux.HandleFunc("GET "+apiPath+"found", i.serveFound)
	mux.HandleFunc("GET "+apiPath+"session", func(w http.ResponseWriter, r *http.Request) {
		content, _ := json.Marshal(accounts.SessionOf(r)) // It cannot fail.
		send(w, r, content, "")
	})
}

func send(w http.ResponseWriter, r *http.Request, content []byte, etag string) {
	for name, value := range map[string]string{"Content-Type": "application/json", "Cache-Control": "no-cache", "X-Content-Type-Options": "nosniff"} {
		w.Header().Set(name, value)
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	_, _ = w.Write(content)
}

// metrics tells the state of the services, for the rules of anyone.
type metrics struct {
	*inventory
	update, info, up, read, server, vulnerabilities, certificateUp, certificateEnd, supportEnded, supportEnd, reportProblem, reportSent, foundUp, found *prometheus.Desc
}

// Metrics implements program.Service.
func (i *inventory) Metrics(prefix string) prometheus.Collector {
	desc := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prefix+name, help, append([]string{"service"}, labels...), nil)
	}
	return metrics{
		i,
		desc("update_available", "Whether the project has a newer version. There is none if it is unknown."),
		desc("version_info", "A version that runs, with the latest one.", "running", "latest"),
		desc("check_up", "Whether the last read of the versions worked.", "check"),
		desc("check_last_success_timestamp_seconds", "When the versions were read. Zero if they never were.", "check"),
		prometheus.NewDesc(prefix+"server_up", "Whether the server received the last alerts.", []string{"server"}, nil),
		desc("vulnerabilities", "Known vulnerabilities of the versions that run, by severity. There is none if they are unknown.", "severity"),
		desc("certificate_up", "Whether the last read of the certificate worked.", "address"),
		desc("certificate_expiry_timestamp_seconds", "When the last certificate that was read expires. There is none if it was never read.", "address"),
		desc("support_ended", "Whether the maintenance of a version that runs has ended. There is none if it is unknown.", "version"),
		desc("support_end_timestamp_seconds", "When the maintenance of a version that runs ends. There is none if the date is unknown.", "version"),
		prometheus.NewDesc(prefix+"report_problem", "Whether the last report was not sent, or the next one cannot be.", nil, nil),
		prometheus.NewDesc(prefix+"report_last_sent_timestamp_seconds", "When the last report was sent. There is none before the first one.", nil, nil),
		prometheus.NewDesc(prefix+"find_up", "Whether the last search of the services that run worked.", nil, nil),
		prometheus.NewDesc(prefix+"services_not_followed", "Services that run and that the configuration does not follow. There is none until they are read.", nil, nil),
	}
}

// Describe implements prometheus.Collector.
func (m metrics) Describe(descs chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{m.update, m.info, m.up, m.read, m.server, m.vulnerabilities, m.certificateUp, m.certificateEnd, m.supportEnded, m.supportEnd, m.reportProblem, m.reportSent, m.foundUp, m.found} {
		descs <- desc
	}
}

// Collect implements prometheus.Collector.
func (m metrics) Collect(values chan<- prometheus.Metric) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		values <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	for _, r := range m.sender.Receivers() {
		switch {
		case r.Error != "":
			gauge(m.server, 0, r.Name)
		case !r.SentAt.IsZero():
			gauge(m.server, 1, r.Name)
		}
	}
	if r := m.reportStatus(time.Now()); r != nil {
		problem := 0.0
		if r.Problem != "" || r.Last != nil && (r.Last.State == Failed || r.Last.State == MaybeSent) {
			problem = 1
		}
		gauge(m.reportProblem, problem)
		if !r.SentAt.IsZero() {
			gauge(m.reportSent, float64(r.SentAt.UnixMilli())/1000)
		}
	}
	if f := m.foundStatus(); f != nil && f.done {
		up := 1.0
		if f.Error != "" {
			up = 0
		}
		gauge(m.foundUp, up)
		if f.Count != nil {
			gauge(m.found, float64(*f.Count))
		}
	}
	for _, e := range m.entries {
		s := e.status()
		switch s.State {
		case Update:
			gauge(m.update, 1, s.Name)
		case Current:
			gauge(m.update, 0, s.Name)
		}
		latest := ""
		if s.Latest != nil {
			latest = s.Latest.Version
		}
		for _, one := range s.Running {
			gauge(m.info, 1, s.Name, one.Version, latest)
		}
		check := func(name string, c *Check) {
			if c == nil || !c.done {
				return
			}
			up, at := 0.0, 0.0
			if c.Error == "" {
				up = 1
			}
			if !c.ReadAt.IsZero() {
				at = float64(c.ReadAt.UnixMilli()) / 1000
			}
			gauge(m.up, up, s.Name, name)
			gauge(m.read, at, s.Name, name)
		}
		check("running", &s.RunningCheck)
		check("latest", s.LatestCheck)
		check("vulnerabilities", s.VulnerabilitiesCheck)
		check("support", s.SupportCheck)
		for _, one := range s.Support {
			switch one.State {
			case Unknown:
			case Ended:
				gauge(m.supportEnded, 1, s.Name, one.Version)
			default:
				gauge(m.supportEnded, 0, s.Name, one.Version)
			}
			if !one.EndsAt.IsZero() {
				gauge(m.supportEnd, float64(one.EndsAt.Unix()), s.Name, one.Version)
			}
		}
		for _, one := range s.Certificates {
			switch {
			case one.Check.Error != "":
				gauge(m.certificateUp, 0, s.Name, one.Address)
			case one.Check.done:
				gauge(m.certificateUp, 1, s.Name, one.Address)
			}
			if !one.ExpiresAt.IsZero() {
				gauge(m.certificateEnd, float64(one.ExpiresAt.Unix()), s.Name, one.Address)
			}
		}
		if s.Vulnerabilities != nil {
			for _, severity := range append(severities, "") {
				n := 0
				for _, one := range s.Vulnerabilities {
					if one.Severity == severity {
						n++
					}
				}
				gauge(m.vulnerabilities, float64(n), s.Name, cmp.Or(severity, "unknown"))
			}
		}
	}
}
