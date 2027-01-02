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
	"fmt"
	"html/template"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/measure"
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
	subscribePath     = Path + subscriptionsName
	subscriptionsName = "subscriptions"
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
func Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	return program.Program[*Config]{Name: "ba-status", Usage: usage, Load: Load, New: newStatus}.Run(ctx, args, version, stdout, stderr)
}

type status struct {
	program.Host
	watcher *watch.Watcher
	// numbers reads the measures.
	numbers *measure.Reader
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
	// unsaved tells that subscriptions are not on the disk yet: the other instances gave them, or the disk refused.
	unsaved bool
	// refused tells that the disk refused the last attempt to save them again.
	refused bool
	// subscriptions are never nil. The others count the messages to the subscribers.
	subscriptions         subscriptions
	told, failed, unknown uint64
	// answers are found by the name of the page.
	answers map[string]*answers
	// past has the last days, and percents the availability of the products that have one.
	past     history
	percents map[string]float64
	team     TeamView
}

func newStatus(host program.Host) program.Service[*Config] {
	s := &status{Host: host, files: web.NewFiles(embedded), states: map[string]string{}, subscriptions: newSubscriptions(), past: newHistory()}
	s.watcher = watch.New(host.Log, s.render)
	s.numbers = measure.NewReader(host.Log, "measure", s.rewrite)
	return s
}

// Update implements program.Service.
func (s *status) Update(ctx context.Context, c *Config) error {
	client, err := c.Incidents.client()
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(c.Pages, func(p Page) bool { return !p.Public }); i >= 0 && c.Users == nil && s.Web.Users() == 0 {
		return fmt.Errorf("page %q: %s", c.Pages[i].Name, noPassword)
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
	if err := s.numbers.Update(ctx, c.Datasources, c.measures(), c.Refresh); err != nil {
		return err
	}
	s.rewrite() // What is already known of the measures is on the page at once.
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
	case s.storagePath != "":
		// The file must be read before it is written.
		s.mu.Lock()
		defer s.mu.Unlock()
		if c.Page.HistoryDays > 0 && (s.current == nil || s.current.Page.HistoryDays == 0) {
			s.openHistory(s.storage.Read)
		}
		return nil
	case !needed && c.Page.HistoryDays == 0:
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
	s.numbers.Wait()
	s.loop.Wait()
	s.sharing.Wait()
	if s.storage != nil {
		s.saveAgain()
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
	// Measures are absent without any in the configuration.
	Measures []MeasureView `json:"measures,omitempty"`
}

// render uses what the servers tell. The watcher calls it at each read of a server, even one that
// fails, so the delays and the end of the corrections need no other clock.
func (s *status) render(state watch.State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known = state
	s.write()
}

// rewrite does it again when something else changes.
func (s *status) rewrite() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write()
}

// write makes the answers once for everyone. The lock must be held.
func (s *status) write() {
	c := s.current
	now := time.Now()
	team := TeamView{Version: s.Version, Title: c.Page.Title, Products: []TeamProduct{}, Pages: []TeamPage{}}
	states, works := map[string]string{}, map[string]time.Time{}
	members := s.look(c, now)
	s.remember(c, members, now)
	past := s.availability(c, now)
	views, numbers := map[string]ProductView{}, s.numbers.Current(now)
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
		view := member.ProductView // The team only corrects the state.
		view.Measures = p.show(numbers)
		views[p.Name] = view
		member.Pages = []string{}
		for _, page := range c.all() {
			if page.shows(p.Name) {
				member.Pages = append(member.Pages, page.Name)
			}
		}
		team.Products = append(team.Products, member.TeamProduct)
	}
	written := map[string]*answers{}
	for _, page := range c.all() {
		a := s.answer(c, page, views, past, now)
		written[page.Name] = a
		team.Pages = append(team.Pages, TeamPage{page.Name, page.Title, strings.TrimPrefix(page.path(), Path), page.Public, a.shown.State})
	}
	s.states, s.team, s.worksSince, s.answers = states, team, works, written
}

// answer prepares a page, only with what its customers can know. The lock must be held, but not to write
// the answers: nothing changes what they use.
func (s *status) answer(c *Config, p *Page, products map[string]ProductView, past *availabilities, now time.Time) *answers {
	view := &View{Title: p.Title, State: Operational, Products: []ProductView{}}
	availability := Availability{TimeZone: p.Zone.String(), Products: []ProductAvailability{}}
	for _, name := range p.Shows {
		one := products[name]
		view.Products = append(view.Products, one)
		if slices.Index(worst, one.State) < slices.Index(worst, view.State) {
			view.State = one.State
		}
		if c.Page.HistoryDays > 0 {
			availability.Products = append(availability.Products, past.of(name, p.Zone))
		}
	}
	s.addIncidents(view, p, now)
	offered := s.offer()
	return &answers{
		page: sync.OnceValues(func() (web.File, error) {
			var page bytes.Buffer
			names := p.Texts.names()
			err := pageTemplate.Execute(&page, struct {
				*View
				Page
				Summary string
				Names   map[string]string
				Offer   *offer
				Past    map[string]ProductAvailability
				Legend  []bar
				Follow  bool
			}{view, *p, p.Texts.summary(view.State), names, offered, byName(availability), legend(names), p.hasFeeds()})
			return web.NewFile(".html", page.Bytes()), err
		}),
		view: asJSON(view), days: asJSON(availability),
		shown: view, feeds: map[string]web.File{},
	}
}

func asJSON(value any) func() (web.File, error) {
	return sync.OnceValues(func() (web.File, error) {
		data, err := json.Marshal(value)
		return web.NewFile(".json", data), err
	})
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
		one.ProductView = ProductView{Name: p.Name, Title: p.Title, Description: p.Description, State: r.state, Since: r.since.UTC().Truncate(time.Second)}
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
	return s.current.open(r.URL.Path)
}

// Private implements program.Closed: with accounts, the files of the page are open, but this one
// has the state of the products, as the feeds, and only those who see it can subscribe. Nothing tells
// either which pages exist.
func (s *status) Private(r *http.Request) bool {
	return hasContent(r.URL.Path) && !s.Public(r)
}

// LoginPage implements program.Closed: the pages of the customers have no form.
func (s *status) LoginPage() string { return "team" }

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
	both(mux, "GET", Path, Path, "{$}", s.serve(func(a *answers) func() (web.File, error) { return a.page }))
	both(mux, "GET", apiPath, pagesPath, "status", s.serve(func(a *answers) func() (web.File, error) { return a.view }))
	both(mux, "GET", apiPath, pagesPath, "history", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		off := s.current.Page.HistoryDays == 0
		s.mu.Unlock()
		if off {
			reply(w, http.StatusNotFound, "history_days is 0 in the configuration")
			return
		}
		s.serve(func(a *answers) func() (web.File, error) { return a.days })(w, r)
	})
	both(mux, "GET", Path, Path, feedName, s.follows(".rss", writeFeed))
	both(mux, "GET", Path, Path, calendarName, s.follows(".ics", writeCalendar))
	// The files are the same whether a page exists or not.
	both(mux, "GET", Path, Path, "{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		s.mu.Lock()
		page := r.PathValue("page") == "" && isName(name) && s.current.page(name) != nil
		var own web.File
		branded := false
		if p := s.current.page(r.PathValue("page")); p != nil && p.Brand != nil {
			own, branded = p.Brand.files[name]
		}
		s.mu.Unlock()
		if page {
			web.Redirect(name+"/").ServeHTTP(w, r)
			return
		}
		if branded {
			own.Serve(w, r, "'none'")
			return
		}
		s.files.Serve(w, r, name, "'none'")
	})
	both(mux, "POST", Path, Path, subscriptionsName, s.subscribe)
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

// serve gives an answer of the page of the request.
func (s *status) serve(choose func(*answers) func() (web.File, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		_, a := s.find(r)
		s.mu.Unlock()
		if a == nil {
			http.NotFound(w, r)
			return
		}
		f, err := choose(a)()
		if err != nil {
			s.Log.Error("the page cannot be written", "error", err)
			reply(w, http.StatusInternalServerError, "the page cannot be written")
			return
		}
		f.Serve(w, r, "'none'")
	}
}
