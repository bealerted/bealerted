// Package incident is ba-incident: the log of the response to incidents. A team turns alerts of
// bealerted into an incident, and adds messages until it is resolved.
package incident

import (
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/web"
)

const usage = `Usage: ba-incident <command>

Commands:
  run --config <file> [--listen <address>]
           Serve the page of the incidents, on http://localhost:8883 by
           default. SIGHUP reloads the file.
           --listen replaces the address of the configuration
  check --config <file>
           Check the configuration, without connecting to anything
  backups --config <file>
           List the backups of its destinations
  restore --config <file> <backup>
           Read a backup, a file or one of the list, into a new database
  version, --version
           Show the version`

const (
	// Path is the address of the page.
	Path    = "/ba-incident/"
	apiPath = "/api/ba-incident/v1/"
	// maxBody is far more than a message needs.
	maxBody = 1 << 20
)

//go:embed static
var embedded embed.FS

// Run is a command.Runner.
func Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	return program.Program[*Config]{Name: "ba-incident", Usage: usage, Load: Load, New: newService, Commands: map[string]program.Command[*Config]{
		"backups": {Run: listCommand},
		"restore": {Arguments: 1, Run: restoreCommand},
	}}.Run(ctx, args, version, stdout, stderr)
}

type service struct {
	program.Host
	watcher *watch.Watcher
	actions *approval.Follower
	loop    sync.WaitGroup
	// states wakes the loop: there is a new state to follow.
	states chan struct{}
	// silences wakes the loop of the maintenances.
	silences chan struct{}
	// failing tells that the last use of the database failed.
	failing atomic.Bool

	// store and database do not change once the service is started.
	store    *store
	database Database

	mu    sync.Mutex
	state watch.State
	// stateNumber changes with the state.
	stateNumber int
	config      *Config
	// problems are those of the public receivers, by name.
	problems map[string]string
	written  written
	// checks wakes the check of these receivers.
	checks chan struct{}

	// backups wakes the loop of the backups, and backupAsked tells it to do one now.
	backups     chan struct{}
	backupAsked bool
	// reminder sends the alerts about the tasks that are late, whose names are in late.
	// Only configure uses the two others.
	reminder     *watch.Sender
	reminding    sync.WaitGroup
	stopReminder context.CancelFunc
	late         map[string]bool
	// cleaning wakes the loop that removes the old events of the audit log.
	cleaning chan struct{}
	// backupState is nil without backups, or before the first look at them.
	backupState *BackupState
}

func newService(host program.Host) program.Service[*Config] {
	s := &service{Host: host, states: make(chan struct{}, 1), silences: make(chan struct{}, 1), checks: make(chan struct{}, 1), backups: make(chan struct{}, 1), cleaning: make(chan struct{}, 1), config: &Config{}}
	s.reminder = watch.NewSender(host.Log, s.lateNotices, func() {})
	s.reminder.Quiet = true
	s.actions = approval.New(host.Log, func() {})
	s.watcher = watch.New(host.Log, func(state watch.State) {
		s.mu.Lock()
		s.state = state
		s.stateNumber++
		s.mu.Unlock()
		select {
		case s.states <- struct{}{}:
		default: // The loop already has something to do, and will read this state.
		}
	})
	return s
}

// Update implements program.Service.
func (s *service) Update(ctx context.Context, c *Config) error {
	if s.store != nil {
		if !reflect.DeepEqual(c.Database, s.database) {
			return errors.New("a restart is needed to change database")
		}
		return s.configure(ctx, c)
	}
	db, err := openDatabase(ctx, c.Database, len(migrations))
	if err != nil {
		return err
	}
	s.store, s.database = &store{db: db}, c.Database
	s.store.reminders.Store(&c.Reminders)
	if err = errors.Join(s.store.interrupted(ctx), s.store.interruptedIssues(ctx)); err == nil {
		err = s.configure(ctx, c)
	}
	if err != nil {
		_ = db.Close()
		return err
	}
	s.loop.Go(func() {
		for {
			select {
			case <-s.states:
				_ = s.use(ctx, func(ctx context.Context) error { return s.store.follow(ctx, s.current) })
				s.wakeSilences() // A server may answer again, or have lost one.
			case <-ctx.Done():
				return
			}
		}
	})
	s.loop.Go(func() { s.backupLoop(ctx) })
	s.loop.Go(func() { s.cleanAudit(ctx) })
	s.loop.Go(func() {
		ticker := time.NewTicker(silenceInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
			case <-s.silences:
			case <-ctx.Done():
				return
			}
			s.followSilences(ctx)
		}
	})
	s.loop.Go(func() {
		ticker := time.NewTicker(checkInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
			case <-s.checks:
			case <-ctx.Done():
				return
			}
			s.check(ctx)
		}
	})
	return nil
}

func (s *service) configure(ctx context.Context, c *Config) error {
	if err := errors.Join(approval.Check(c.Actions), checkTrackers(c.Trackers)); err != nil {
		return err
	}
	err := s.watcher.Update(ctx, c.Config, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.config = c
	})
	if err == nil {
		err = s.actions.Update(ctx, c.Actions, c.Refresh)
	}
	if err == nil {
		err = s.remind(ctx, c)
	}
	if err == nil {
		s.wakeBackups()
		s.store.retention.Store(int64(c.AuditRetention))
		for _, loop := range []chan struct{}{s.checks, s.cleaning} {
			select {
			case loop <- struct{}{}:
			default:
			}
		}
	}
	return err
}

// Wait implements program.Service.
func (s *service) Wait() {
	s.watcher.Wait()
	s.actions.Wait()
	s.loop.Wait()
	s.reminding.Wait()
	if err := s.store.db.Close(); err != nil {
		s.Log.Error("the database is not closed", "error", err)
	}
}

func (s *service) current() watch.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// use runs an operation on the database. Only the first failure is in the log, as the pages ask
// again and again.
func (s *service) use(ctx context.Context, do func(context.Context) error) error {
	limited, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	err := do(limited)
	var refused refusal
	switch {
	case errors.As(err, &refused) || ctx.Err() != nil:
	case err != nil:
		if !s.failing.Swap(true) {
			s.Log.Error("the database does not answer", "error", watch.OneLine(err.Error()))
		}
	default:
		if s.failing.Swap(false) {
			s.Log.Info("the database answers again")
		}
	}
	return err
}

// Public implements program.Service.
func (s *service) Public(*http.Request) bool { return false }

// Handle implements program.Service.
func (s *service) Handle(mux *http.ServeMux) {
	mux.Handle("GET /{$}", web.Redirect(Path))
	mux.Handle("GET "+strings.TrimSuffix(Path, "/"), web.Redirect(Path))
	mux.Handle("GET "+Path, web.Interface(Path, embedded))
	mux.HandleFunc("GET "+apiPath+"session", s.session)
	mux.HandleFunc("GET "+apiPath+"alerts", s.serveAlerts)
	mux.HandleFunc("GET "+apiPath+"alerts/similar", s.read(s.similarAlerts))
	mux.HandleFunc("GET "+apiPath+"similar", s.read(s.similar))
	mux.HandleFunc("GET "+apiPath+"incidents", s.read(s.list))
	mux.HandleFunc("GET "+apiPath+"incidents/open", s.read(func(ctx context.Context, _ *http.Request) (any, error) {
		open, err := s.store.openIncidents(ctx)
		return Open{open}, err
	}))
	mux.HandleFunc("GET "+apiPath+"incidents/{id}/similar", s.read(func(ctx context.Context, r *http.Request) (any, error) {
		return s.store.similarTo(ctx, number(r, "id"))
	}))
	mux.HandleFunc("GET "+apiPath+"incidents/{id}", s.read(func(ctx context.Context, r *http.Request) (any, error) {
		return s.store.get(ctx, number(r, "id"))
	}))
	mux.HandleFunc("GET "+apiPath+"incidents/{id}/review", s.read(func(ctx context.Context, r *http.Request) (any, error) {
		return s.store.review(ctx, number(r, "id"))
	}))
	mux.HandleFunc("GET "+apiPath+"incidents/{id}/review.md", s.exportReview)
	mux.HandleFunc("PUT "+apiPath+"incidents/{id}/review", s.writeReview())
	mux.HandleFunc("POST "+apiPath+"incidents", s.write(func(ctx context.Context, _ *http.Request, c *Change) (int64, error) {
		alerts, err := s.find(ctx, c.Alerts)
		if err != nil {
			return 0, err
		}
		id, jobs, err := s.store.create(ctx, c, alerts)
		if err == nil {
			s.start(jobs)
		}
		return id, err
	}))
	mux.HandleFunc("GET "+apiPath+"incidents/{id}/actions", s.readActions)
	mux.HandleFunc("POST "+apiPath+"incidents/{id}/actions", s.answerAction)
	mux.HandleFunc("GET "+apiPath+"incidents/{id}/issues/draft", s.draftIssue)
	mux.HandleFunc("GET "+apiPath+"tasks", s.read(s.readTasks))
	mux.HandleFunc("POST "+apiPath+"incidents/{id}/tasks", s.writeTask(func(ctx context.Context, id int64, c *Change) (Task, error) { return s.store.addTask(ctx, id, c) }))
	mux.HandleFunc("PUT "+apiPath+"tasks/{id}", s.writeTask(func(ctx context.Context, id int64, c *Change) (Task, error) { return s.store.editTask(ctx, id, c) }))
	mux.HandleFunc("GET "+apiPath+"audit", s.read(s.audit))
	mux.HandleFunc("GET "+apiPath+"public", s.read(s.public))
	mux.HandleFunc("GET "+apiPath+"statistics", s.read(s.statistics))
	mux.HandleFunc("GET "+apiPath+"backups", s.read(s.readBackups))
	mux.HandleFunc("POST "+apiPath+"backups", s.change("backup asked", s.askBackup))
	mux.HandleFunc("GET "+apiPath+"maintenances", s.read(s.maintenances))
	mux.HandleFunc("POST "+apiPath+"maintenances", s.writeMaintenance(func(ctx context.Context, _ int64, c *Change) (*Maintenance, error) { return s.store.plan(ctx, c) }))
	mux.HandleFunc("PUT "+apiPath+"maintenances/{id}", s.writeMaintenance(func(ctx context.Context, id int64, c *Change) (*Maintenance, error) {
		return s.store.editMaintenance(ctx, id, c)
	}))
	mux.HandleFunc("POST "+apiPath+"maintenances/{id}/end", s.writeMaintenance(func(ctx context.Context, id int64, c *Change) (*Maintenance, error) {
		return s.store.endMaintenance(ctx, id, c)
	}))
	mux.HandleFunc("POST "+apiPath+"maintenances/{id}/mute", s.writeMaintenance(func(ctx context.Context, id int64, c *Change) (*Maintenance, error) {
		return s.store.muteAgain(ctx, id, c)
	}))
	for path, do := range map[string]func(ctx context.Context, r *http.Request, id int64, c *Change) error{
		"PUT incidents/{id}": func(ctx context.Context, _ *http.Request, id int64, c *Change) error { return s.store.edit(ctx, id, c) },
		"POST incidents/{id}/messages": func(ctx context.Context, _ *http.Request, id int64, c *Change) error {
			return s.begin(s.store.addMessage(ctx, id, c))
		},
		"POST incidents/{id}/messages/{message}/send": func(ctx context.Context, r *http.Request, id int64, c *Change) error {
			return s.begin(s.store.sendAgain(ctx, id, number(r, "message"), c))
		},
		"POST incidents/{id}/issues":         s.createIssue,
		"POST incidents/{id}/issues/{issue}": s.createIssue,
		"PUT incidents/{id}/messages/{message}": func(ctx context.Context, r *http.Request, id int64, c *Change) error {
			return s.store.editMessage(ctx, id, number(r, "message"), c)
		},
		"POST incidents/{id}/alerts": func(ctx context.Context, _ *http.Request, id int64, c *Change) error {
			alerts, err := s.find(ctx, c.Alerts)
			if err != nil {
				return err
			}
			return s.store.addAlerts(ctx, id, c, alerts)
		},
		"DELETE incidents/{id}/alerts/{alert}": func(ctx context.Context, r *http.Request, id int64, c *Change) error {
			return s.store.removeAlert(ctx, id, number(r, "alert"), c)
		},
	} {
		method, path, _ := strings.Cut(path, " ")
		mux.HandleFunc(method+" "+apiPath+path, s.write(func(ctx context.Context, r *http.Request, c *Change) (int64, error) {
			id := number(r, "id")
			return id, do(ctx, r, id, c)
		}))
	}
}

// begin sends the messages of a change that is done.
func (s *service) begin(jobs []job, err error) error {
	if err == nil {
		s.start(jobs)
	}
	return err
}

// number reads a part of the address. Nothing has the identifier 0.
func number(r *http.Request, name string) int64 {
	n, _ := strconv.ParseInt(r.PathValue(name), 10, 64)
	return n
}

func setHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func reply(w http.ResponseWriter, status int, body any) {
	setHeaders(w)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // The client may be gone.
}

func fail(w http.ResponseWriter, err error) {
	var refused refusal
	if !errors.As(err, &refused) {
		refused = refusal{http.StatusServiceUnavailable, "the database does not answer: see the log of ba-incident"}
	}
	reply(w, refused.status, map[string]string{"error": refused.text})
}

func (s *service) session(w http.ResponseWriter, r *http.Request) {
	reply(w, http.StatusOK, struct {
		accounts.Session
		Audit bool `json:"audit"`
	}{accounts.SessionOf(r), s.store.retention.Load() > 0})
}

func (s *service) read(do func(ctx context.Context, r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body any
		err := s.use(r.Context(), func(ctx context.Context) (err error) {
			body, err = do(ctx, r)
			return err
		})
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusOK, body)
	}
}

// write answers a change of an incident.
func (s *service) write(do func(ctx context.Context, r *http.Request, c *Change) (int64, error)) http.HandlerFunc {
	return s.change("incident changed", func(ctx context.Context, r *http.Request, c *Change) (any, int64, error) {
		id, err := do(ctx, r, c)
		if err != nil {
			return nil, 0, err
		}
		// The change is done: a slow database must not make the person send it again.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), queryTimeout)
		defer cancel()
		i, err := s.store.get(ctx, id)
		if err != nil {
			s.Log.Error("the incident cannot be read after a change", "id", id, "error", watch.OneLine(err.Error()))
			return nil, id, refusal{http.StatusServiceUnavailable, "your change is saved, but the database no longer answers: do not send it again, and reload the page"}
		}
		return i, id, nil
	})
}

// change reads and checks a change, does it, and answers with the result, whose identifier is for
// the log.
func (s *service) change(event string, do func(ctx context.Context, r *http.Request, c *Change) (any, int64, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who := accounts.From(r)
		if !who.Editor {
			fail(w, refusal{http.StatusForbidden, "your account can only read"})
			return
		}
		var c Change
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err == nil {
			err = json.Unmarshal(data, &c)
		}
		if err != nil {
			fail(w, invalid("invalid request: %s", watch.OneLine(err.Error())))
			return
		}
		c.Author = cmp.Or(who.Name, c.Author, c.OnBehalfOf)
		if err := c.clean(); err != nil {
			fail(w, err)
			return
		}
		c.user, c.person = who.Name, cmp.Or(c.OnBehalfOf, c.Author)
		if c.OnBehalfOf != "" {
			c.Author = c.OnBehalfOf
			if who.Name != "" {
				c.Author += ", through " + who.Name
			}
		}
		if err := s.checkDestinations(c.Destinations); err != nil {
			fail(w, err)
			return
		}
		var body any
		var id int64
		// Once it is started, it does not depend on the browser.
		err = s.use(context.WithoutCancel(r.Context()), func(ctx context.Context) (err error) {
			body, id, err = do(ctx, r, &c)
			return err
		})
		if err != nil {
			fail(w, err)
			return
		}
		s.Log.Info(event, "id", id, "request", r.Pattern, "by", watch.OneLine(c.Author))
		reply(w, http.StatusOK, body)
	}
}

// find returns current alerts by their keys, each one once. Another program may know an alert before
// this one: the servers are read again before it is refused.
func (s *service) find(ctx context.Context, keys []string) ([]*watch.Alert, error) {
	wanted := map[string]bool{}
	for _, key := range keys {
		if wanted[key] {
			return nil, invalid("an alert is given twice")
		}
		wanted[key] = true
	}
	for again := false; ; again = true {
		byKey := map[string]*watch.Alert{}
		for _, a := range s.current().Alerts {
			byKey[a.ID] = a
		}
		found := make([]*watch.Alert, len(keys))
		missing := false
		for i, key := range keys {
			found[i] = byKey[key]
			missing = missing || found[i] == nil
		}
		switch {
		case !missing:
			return found, nil
		case again:
			return nil, refusal{http.StatusConflict, "an alert no longer fires, or ba-incident does not read its server: look at the alerts again"}
		}
		s.watcher.Refresh(ctx)
	}
}

// Page is the answer with the current alerts.
type Page struct {
	Version string               `json:"version"`
	Servers []watch.ServerStatus `json:"servers"`
	Alerts  []PageAlert          `json:"alerts"`
	// Receivers are where the public messages can be sent.
	Receivers []PublicReceiver `json:"receivers"`
	// Trackers are where issues can be created.
	Trackers []PageTracker `json:"trackers"`
	// FailingBackups is why the backups fail, or empty. It is null without backups.
	FailingBackups *string `json:"failingBackups"`
}

// PageAlert is an alert, and the open incident that has it, or 0.
type PageAlert struct {
	*watch.Alert
	Incident int64 `json:"incident"`
}

// written is the last page, for all those who ask until something changes: with thousands of alerts,
// writing it takes longer than anything else.
type written struct {
	mu     sync.Mutex
	number int
	opened map[string]int64
	// page has no alerts: number and opened tell whether they are the same.
	page   Page
	answer *web.Answer
}

func (s *service) serveAlerts(w http.ResponseWriter, r *http.Request) {
	var opened map[string]int64
	err := s.use(r.Context(), func(ctx context.Context) (err error) {
		opened, err = s.store.opened(ctx)
		return err
	})
	var answer *web.Answer
	if err == nil {
		answer, err = s.page(opened)
	}
	if err != nil {
		fail(w, err)
		return
	}
	setHeaders(w)
	// The browser keeps the page, and always asks whether it is still the same.
	w.Header().Set("Cache-Control", "no-cache")
	answer.Serve(w, r)
}

func (s *service) page(opened map[string]int64) (*web.Answer, error) {
	last := &s.written
	last.mu.Lock() // The others wait for the same page.
	defer last.mu.Unlock()
	s.mu.Lock()
	state, number := s.state, s.stateNumber
	s.mu.Unlock()
	page := Page{Version: s.Version, Servers: state.Servers, Receivers: s.publicReceivers(), Trackers: s.pageTrackers(), FailingBackups: s.failingBackups()}
	if last.answer != nil && last.number == number && maps.Equal(last.opened, opened) && reflect.DeepEqual(last.page, page) {
		return last.answer, nil
	}
	full := page
	full.Alerts = make([]PageAlert, len(state.Alerts))
	for i, a := range state.Alerts {
		full.Alerts[i] = PageAlert{a, opened[a.ID]}
	}
	content, err := json.Marshal(full)
	if err != nil {
		return nil, err
	}
	last.number, last.opened, last.page, last.answer = number, opened, page, web.NewAnswer(content)
	return last.answer, nil
}

// Open is the answer with all the incidents that are not resolved.
type Open struct {
	Incidents []OpenIncident `json:"incidents"`
}

// List is a page of incidents. More tells that there are older ones.
type List struct {
	Incidents []Incident `json:"incidents"`
	More      bool       `json:"more"`
}

func (s *service) list(ctx context.Context, r *http.Request) (any, error) {
	query := r.URL.Query()
	before, err := strconv.ParseInt(cmp.Or(query.Get("before"), "0"), 10, 64)
	if err != nil {
		return nil, invalid("before must be the number of an incident")
	}
	isResolved, err := strconv.ParseBool(cmp.Or(query.Get("resolved"), "false"))
	if err != nil {
		return nil, invalid("resolved must be true or false")
	}
	search := strings.ToValidUTF8(strings.ReplaceAll(query.Get("search"), "\x00", ""), "")
	if len(search) > maxTitle*4 {
		return nil, invalid("the search is too long")
	}
	var list List
	list.Incidents, list.More, err = s.store.list(ctx, isResolved, search, before)
	return list, err
}

// Metrics implements program.Service.
func (s *service) Metrics(prefix string) prometheus.Collector {
	return metrics{
		Collector: s.watcher.Metrics(prefix), service: s,
		up:            prometheus.NewDesc(prefix+"database_up", "Whether the database answers.", nil, nil),
		open:          prometheus.NewDesc(prefix+"open_incidents", "Incidents that are not resolved.", nil, nil),
		openTasks:     prometheus.NewDesc(prefix+"open_tasks", "Tasks of the incidents that are still to do.", nil, nil),
		lateTasks:     prometheus.NewDesc(prefix+"late_tasks", "Open tasks whose day has passed.", nil, nil),
		unsaved:       prometheus.NewDesc(prefix+"unsaved_results", "Messages and issues whose true state is not in the database, as it did not answer.", nil, nil),
		failing:       prometheus.NewDesc(prefix+"failing_maintenance_silences", "Silences of the maintenances that could not be created or removed, and are tried again.", nil, nil),
		backupFailing: prometheus.NewDesc(prefix+"backup_failing", "Whether the last backup failed.", []string{"destination"}, nil),
		backupSuccess: prometheus.NewDesc(prefix+"backup_last_success_timestamp_seconds", "When the last backup that succeeded was done, or 0.", []string{"destination"}, nil),
	}
}

type metrics struct {
	prometheus.Collector
	service                      *service
	up, open, failing, unsaved   *prometheus.Desc
	openTasks, lateTasks         *prometheus.Desc
	backupFailing, backupSuccess *prometheus.Desc
}

// Describe implements prometheus.Collector.
func (m metrics) Describe(descs chan<- *prometheus.Desc) {
	m.Collector.Describe(descs)
	descs <- m.up
	descs <- m.open
	descs <- m.failing
	descs <- m.unsaved
	descs <- m.openTasks
	descs <- m.lateTasks
	descs <- m.backupFailing
	descs <- m.backupSuccess
}

// Collect implements prometheus.Collector.
func (m metrics) Collect(values chan<- prometheus.Metric) {
	m.Collector.Collect(values)
	n, silences, tasks, late := 0, 0, 0, 0
	err := m.service.use(context.Background(), func(ctx context.Context) (err error) {
		if n, err = m.service.store.countOpen(ctx); err == nil {
			silences, err = m.service.store.countFailing(ctx)
		}
		if err == nil {
			tasks, late, err = m.service.store.countTasks(ctx)
		}
		return err
	})
	up := 1.0
	if err != nil {
		up = 0
	} else {
		values <- prometheus.MustNewConstMetric(m.open, prometheus.GaugeValue, float64(n))
		values <- prometheus.MustNewConstMetric(m.failing, prometheus.GaugeValue, float64(silences))
		values <- prometheus.MustNewConstMetric(m.openTasks, prometheus.GaugeValue, float64(tasks))
		values <- prometheus.MustNewConstMetric(m.lateTasks, prometheus.GaugeValue, float64(late))
	}
	values <- prometheus.MustNewConstMetric(m.up, prometheus.GaugeValue, up)
	values <- prometheus.MustNewConstMetric(m.unsaved, prometheus.GaugeValue, float64(m.service.store.countOutcomes()))
	m.service.mu.Lock()
	backups := m.service.backupState
	m.service.mu.Unlock()
	if backups == nil {
		return
	}
	for _, p := range backups.Places {
		failing, last := 0.0, 0.0
		if p.Error != "" {
			failing = 1
		}
		if !p.LastSuccess.IsZero() {
			last = float64(p.LastSuccess.Unix())
		}
		values <- prometheus.MustNewConstMetric(m.backupFailing, prometheus.GaugeValue, failing, p.Name)
		values <- prometheus.MustNewConstMetric(m.backupSuccess, prometheus.GaugeValue, last, p.Name)
	}
}
