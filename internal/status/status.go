// Package status is ba-status: a page for the customers, with the state of the products that the
// alerts of one or several bealerted give. It never shows the alerts. Another page lets the team
// correct it.
package status

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/storage"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/web"
)

const usage = `Usage: ba-status <command>

Commands:
  run --config <file> [--listen <address>]
           Serve the status page of the products of the configuration, on
           http://localhost:8884 by default. SIGHUP reloads the file.
           --listen replaces the address of the configuration
  check --config <file>
           Check the configuration, without connecting to the servers
  version, --version
           Show the version`

// Path is the address of the page.
const Path = "/ba-status/"

const (
	teamPath = Path + "team"
	apiPath  = "/api/ba-status/v1/"
	viewPath = apiPath + "status"
	// historyPath has the last days.
	historyPath = apiPath + "history"
	// subscribePath is with the page, so that what protects one protects the other.
	subscribePath = Path + "subscriptions"
)

var (
	//go:embed static
	embedded embed.FS
	//go:embed page.html
	pageText string
	// The page is complete without JavaScript, which only keeps it up to date.
	pageTemplate = template.Must(template.New("page").Funcs(template.FuncMap{"around": around, "dict": dict}).Parse(pageText))
)

// Run is a command.Runner.
var Run = program.Program[*Config]{Name: "ba-status", Usage: usage, Load: Load, New: newStatus}.Run

type status struct {
	program.Host
	watcher *watch.Watcher
	files   web.Files

	// changing is held during a change of the corrections or of the subscriptions, which is written
	// to the disk.
	changing sync.Mutex
	// storage is nil if there is nothing to keep.
	storage     *storage.Directory
	storagePath string
	// journal has the corrections of the team, never what the customers do. It is nil without a storage:
	// there is then no team.
	journal *audit.Journal

	// loop reads ba-incident and tells the subscribers, until stop.
	loop sync.WaitGroup
	stop context.CancelFunc
	// cluster is nil if there is only one instance. sharing are its goroutines.
	cluster *cluster.Cluster[position, changes]
	sharing sync.WaitGroup
	joined  bool

	mu      sync.Mutex
	current *Config
	// known is what the servers tell.
	known watch.State
	// published is what ba-incident told last, or nil. It does not answer since silentSince,
	// which is zero if it does.
	published   *published
	silentSince time.Time
	// corrections are found by the name of the product. Some may be over.
	corrections map[string]decision
	// states are the last ones, by the name of the product.
	states map[string]string
	// worksSince tells since when nothing points to a problem, for the products without any.
	worksSince map[string]time.Time
	// seq is the number of the last change that the other instances can know.
	seq uint64
	// toldElsewhere is when another instance told a subscriber for the last time.
	toldElsewhere time.Time
	// unsaved tells that subscriptions of the other instances are not on the disk yet.
	unsaved bool
	// subscriptions are never nil. The others count the messages to the subscribers.
	subscriptions         subscriptions
	told, failed, unknown uint64
	// page and view are the answers, for people and for programs.
	page, view, days web.File
	// shown is what the page has, and feeds what the readers of the customers received since the last
	// change, by extension and address.
	shown *View
	feeds map[string]web.File
	// past has the last days, and percents the availability of the products that have one.
	past     history
	percents map[string]float64
	team     TeamView
}

func newStatus(host program.Host) program.Service[*Config] {
	s := &status{Host: host, files: web.NewFiles(embedded), states: map[string]string{}, subscriptions: newSubscriptions(), past: newHistory()}
	s.watcher = watch.New(host.Log, s.render)
	return s
}

// Update implements program.Service.
func (s *status) Update(ctx context.Context, c *Config) error {
	client, err := c.Incidents.client()
	if err != nil {
		return err
	}
	if err := s.open(c); err != nil {
		return err
	}
	if err := s.join(c); err != nil {
		return err
	}
	if s.cluster == nil { // Otherwise, another instance may have the key.
		if err := s.prepareKey(c); err != nil {
			return err
		}
	}
	if err := s.watcher.Update(ctx, c.Config, func() {
		if s.stop != nil {
			s.stop()
			s.loop.Wait()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.current == nil || !reflect.DeepEqual(s.current.Incidents, c.Incidents) {
			s.published, s.silentSince = nil, time.Time{}
		}
		s.current = c
	}); err != nil {
		return err
	}
	s.audited().Keep(c.AuditRetention)
	s.forget(c)
	s.share(ctx)
	ctx, s.stop = context.WithCancel(ctx)
	if client != nil {
		s.loop.Go(func() { s.follow(ctx, c.Incidents, client, c.Refresh) })
	}
	if c.Page.HistoryDays > 0 {
		s.loop.Go(func() { s.keepHistory(ctx) })
	}
	if c.Subscriptions != nil {
		s.loop.Go(func() { s.tell(ctx, c) })
	}
	return nil
}

// open reads the corrections and the subscriptions, if the configuration needs them.
func (s *status) open(c *Config) error {
	needed := c.Users != nil || s.Web.Users() > 0 || c.Subscriptions != nil || len(c.Cluster.Peers) > 0 || subscriptionsLeft(c.StoragePath)
	switch {
	case s.storagePath != "" && s.storagePath != c.StoragePath:
		return errors.New("a restart is needed to change storage_path")
	case s.storagePath != "" || !needed && c.Page.HistoryDays == 0:
		return nil
	}
	directory, err := storage.Open(c.StoragePath)
	if err != nil && !needed { // Before 0.16.0, this configuration needed no storage.
		s.Log.Warn("the last days of the products are only in memory, and a restart forgets them: check storage_path", "error", err)
		return nil
	}
	if err != nil {
		return err
	}
	kept := newSubscriptions()
	var corrections map[string]decision
	_, err = directory.Read(correctionsFile, &corrections)
	if err == nil {
		_, err = directory.Read(subscriptionsFile, &kept)
	}
	if err != nil {
		return errors.Join(err, directory.Close())
	}
	journal, err := audit.Open(audit.Options{Path: directory.Path("audit.jsonl"), Retention: c.AuditRetention, Log: s.Log})
	if err != nil {
		return errors.Join(err, directory.Close())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.journal = journal
	s.corrections, s.subscriptions = corrections, kept
	s.number()
	s.storage, s.storagePath = directory, c.StoragePath
	if c.Page.HistoryDays > 0 {
		s.openHistory(directory.Read)
	}
	return nil
}

// Wait implements program.Service.
func (s *status) Wait() {
	s.watcher.Wait()
	s.loop.Wait()
	s.sharing.Wait()
	if s.storage != nil {
		s.mu.Lock()
		remembers := s.current != nil && s.current.Page.HistoryDays > 0
		s.mu.Unlock()
		if remembers {
			s.saveHistory()
		}
		if err := s.storage.Close(); err != nil {
			s.Log.Error("the storage is not closed", "error", err)
		}
	}
}

// Metrics implements program.Service.
func (s *status) Metrics(prefix string) prometheus.Collector {
	return metrics{s.watcher.Metrics(prefix), s, newDescriptions(prefix)}
}

// View is what the customers can know.
type View struct {
	Title string `json:"title"`
	// State is the worst one of the products.
	State    string        `json:"state"`
	Products []ProductView `json:"products"`
	// Incidents and Maintenances come from ba-incident, and are empty without it.
	Incidents    []IncidentView    `json:"incidents"`
	Maintenances []MaintenanceView `json:"maintenances"`
	// IncidentsUnknown tells that ba-incident does not answer.
	IncidentsUnknown bool `json:"incidentsUnknown"`
}

// ProductView is a product for the customers.
type ProductView struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
	// State is operational, degraded, unavailable or unknown.
	State string `json:"state"`
	// Since is when the problem started. An operational product has none.
	Since time.Time `json:"since,omitzero"`
}

// render uses what the servers tell. The watcher calls it at each read of a server, even one that
// fails, so the delays and the end of the corrections need no other clock.
func (s *status) render(state watch.State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known = state
	s.write()
}

// write makes the answers once for everyone. The lock must be held.
func (s *status) write() {
	c := s.current
	now := time.Now()
	view := View{Title: c.Page.Title, State: Operational, Products: []ProductView{}}
	team := TeamView{Version: s.Version, Title: c.Page.Title, Products: []TeamProduct{}}
	states, works := map[string]string{}, map[string]time.Time{}
	members := s.look(c, now)
	s.remember(c, members, now)
	availability := s.availability(c, now)
	for i := range c.Products {
		p, member := &c.Products[i], members[i]
		if before := s.states[p.Name]; before != "" && before != member.State {
			s.Log.Info("the state of a product changes", "product", p.Name, "before", watch.OneLine(before), "after", watch.OneLine(member.State), "cause", watch.OneLine(member.shown))
		}
		states[p.Name] = member.State
		if member.calm && member.State == Operational {
			if works[p.Name] = s.worksSince[p.Name]; works[p.Name].IsZero() {
				works[p.Name] = now
			}
		}
		team.Products = append(team.Products, member.TeamProduct)
		if p.Internal {
			continue
		}
		view.Products = append(view.Products, member.ProductView)
		if slices.Index(worst, member.State) < slices.Index(worst, view.State) {
			view.State = member.State
		}
	}
	s.states, s.team, s.worksSince = states, team, works
	s.addIncidents(&view, now)
	data, err := json.Marshal(view)
	days, daysErr := json.Marshal(availability)
	err = errors.Join(err, daysErr)
	var page bytes.Buffer
	if err == nil {
		err = pageTemplate.Execute(&page, struct {
			*View
			Page
			Summary string
			Names   map[string]string
			Offer   *offer
			Past    map[string]ProductAvailability
			Legend  []bar
			Follow  bool
		}{&view, c.Page, c.Page.Texts.summary(view.State), c.Page.Texts.names(), s.offer(), byName(availability), legend(c.Page.Texts.names()), c.hasFeeds()})
	}
	if err != nil {
		s.Log.Error("the page cannot be written", "error", err)
		return
	}
	s.shown, s.feeds = &view, map[string]web.File{}
	s.view, s.days, s.page = web.NewFile(".json", data), web.NewFile(".json", days), web.NewFile(".html", page.Bytes())
}

func byName(a Availability) map[string]ProductAvailability {
	all := map[string]ProductAvailability{}
	for _, p := range a.Products {
		all[p.Name] = p
	}
	return all
}

// member is a product, and what only the program needs.
type member struct {
	TeamProduct
	// shown is the cause of the state that the customers see, for the logs.
	shown string
	// calm tells that nothing points to a problem, not even a recent alert or a short outage of a
	// server. This is more than being operational.
	calm bool
	// computed is the state without the correction, and unsure tells that it may soon be unknown.
	computed result
	unsure   bool
}

// look gives the state of each product, in the order of the configuration. The lock must be held.
func (s *status) look(c *Config, now time.Time) []member {
	members := make([]member, len(c.Products))
	// The products follow what is shown of the others, so with their corrections.
	seen, soon := map[string]outlook{}, map[string]outlook{}
	for _, i := range c.order {
		p := &c.Products[i]
		o := p.follow(p.evaluate(s.known, now, p.Delay), seen)
		next := p.follow(p.evaluate(s.known, now, atOnce), soon)
		r := o.result()
		one := member{TeamProduct: TeamProduct{Internal: p.Internal, Computed: r.state, Cause: r.cause}, computed: r, unsure: next.doubt.state != ""}
		if d := s.corrections[p.Name]; !d.over(now) {
			r, one.Correction = d.Correction.apply(r), d.Correction
			// The team knows better than what follows.
			o, next = outlook{}, outlook{}
			if r.state != Operational {
				o.problem = r
			}
		}
		seen[p.Name], soon[p.Name] = o, next
		one.shown, one.calm = r.cause, next.calm()
		one.ProductView = ProductView{p.Name, p.Title, p.Description, r.state, r.since.UTC().Truncate(time.Second)}
		members[i] = one
	}
	return members
}

func (t *Texts) names() map[string]string {
	return map[string]string{
		Operational: t.Operational, Degraded: t.Degraded, Unavailable: t.Unavailable, Unknown: t.Unknown, noData: t.NoData,
		"investigating": t.Investigating, "identified": t.Identified, "monitoring": t.Monitoring, "resolved": t.Resolved,
	}
}

func (t *Texts) summary(state string) string {
	return map[string]string{Operational: t.AllOperational, Degraded: t.SomeDegraded, Unavailable: t.SomeUnavailable, Unknown: t.SomeUnknown}[state]
}

// around splits a text where the time goes, or the percentage.
func around(text string) []string {
	before, after, found := strings.Cut(text, timeMark)
	if !found {
		before, after, _ = strings.Cut(text, percentMark)
	}
	return []string{before, after}
}

// dict gives several values to a part of the page.
func dict(values ...any) map[string]any {
	all := map[string]any{}
	for i := 0; i+1 < len(values); i += 2 {
		all[values[i].(string)] = values[i+1] //nolint:forcetypeassert // The names are in page.html.
	}
	return all
}

// Public implements program.Service: a password may still protect the metrics and the page of the
// team.
func (s *status) Public(r *http.Request) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := r.URL.Path
	return s.current.Page.Public && (path == "/" || path == viewPath || path == historyPath || strings.HasPrefix(path+"/", Path) && path != teamPath)
}

// Private implements program.Closed: with accounts, the files of the page are open, but this one
// has the state of the products, as the feeds, and only those who see it can subscribe.
func (s *status) Private(r *http.Request) bool {
	return slices.Contains([]string{Path, subscribePath, feedPath, calendarPath}, r.URL.Path) && !s.Public(r)
}

// Internal implements program.Internal: the token of the cluster protects this address.
func (s *status) Internal(r *http.Request) bool {
	return s.cluster != nil && r.URL.Path == cluster.Path
}

// Handle implements program.Service.
func (s *status) Handle(mux *http.ServeMux) {
	if s.cluster != nil {
		mux.Handle("GET "+cluster.Path, s.cluster)
	}
	mux.Handle("GET /{$}", web.Redirect(Path))
	mux.Handle("GET "+strings.TrimSuffix(Path, "/"), web.Redirect(Path))
	mux.HandleFunc("GET "+Path+"{$}", s.serve(func() web.File { return s.page }))
	mux.HandleFunc("GET "+viewPath, s.serve(func() web.File { return s.view }))
	mux.HandleFunc("GET "+historyPath, func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		off := s.current.Page.HistoryDays == 0
		s.mu.Unlock()
		if off {
			reply(w, http.StatusNotFound, "history_days is 0 in the configuration")
			return
		}
		s.serve(func() web.File { return s.days })(w, r)
	})
	mux.HandleFunc("GET "+feedPath, s.follows(".rss", writeFeed))
	mux.HandleFunc("GET "+calendarPath, s.follows(".ics", writeCalendar))
	mux.HandleFunc("GET "+Path+"{name}", func(w http.ResponseWriter, r *http.Request) {
		s.files.Serve(w, r, r.PathValue("name"), "'none'")
	})
	mux.HandleFunc("POST "+subscribePath, s.subscribe)
	mux.HandleFunc("GET "+teamPath, func(w http.ResponseWriter, r *http.Request) { s.files.Serve(w, r, "team.html", "'none'") })
	mux.HandleFunc("GET "+apiPath+"session", s.session)
	mux.HandleFunc("GET "+apiPath+"team", s.showTeam)
	mux.HandleFunc("GET "+apiPath+"audit", func(w http.ResponseWriter, r *http.Request) {
		if s.member(w, r) {
			s.audited().ServeHTTP(w, r)
		}
	})
	mux.HandleFunc("PUT "+apiPath+"corrections/{product}", s.correct)
	mux.HandleFunc("DELETE "+apiPath+"corrections/{product}", s.correct)
}

func (s *status) serve(current func() web.File) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		f := current()
		s.mu.Unlock()
		f.Serve(w, r, "'none'")
	}
}
