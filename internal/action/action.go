// Package action is ba-action: it runs a command, or sends a request, when alerts and metrics meet
// the conditions of the configuration.
package action

import (
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/storage"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/web"
)

const usage = `Usage: ba-action <command>

Commands:
  run --config <file> [--listen <address>]
           Run the actions of the configuration when their conditions are
           met, and show them on a web page, http://localhost:8886 by
           default. SIGHUP reloads the file.
           --listen replaces the address of the configuration
  check --config <file>
           Check the configuration, without connecting to anything nor
           running anything
  version, --version
           Show the version`

// Path is the address of the page.
const Path = "/ba-action/"

const apiPath = "/api/ba-action/v1/"

const (
	// stateFile is the name of the data in the storage.
	stateFile = "actions"
	// limitsFile has the runs that count in the limits.
	limitsFile = "limits"
	// maxHistory is how many runs of each action are kept.
	maxHistory = 20
)

//go:embed static
var embedded embed.FS

// Run is a command.Runner.
func Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	return program.Program[*Config]{Name: "ba-action", Usage: usage, Load: Load, New: newActions}.Run(ctx, args, version, stdout, stderr)
}

// States of an action, besides those of its conditions.
const (
	// Waiting has its conditions met, but not for long enough, or too soon after the last run.
	Waiting = "waiting"
	// Stopped has its conditions met, but no run left.
	Stopped = "stopped"
	// Asking waits for the agreement of someone.
	Asking = "approval"
	// Held has its conditions met, but it is not the moment.
	Held = "held"
	// Checking has its conditions met after a run, whose effect is not known yet.
	Checking = "checking"
	// Standby has its conditions met, but only runs if another action is not enough.
	Standby = "standby"
)

// View is what the page shows.
type View struct {
	Version string   `json:"version"`
	Actions []Status `json:"actions"`
	// Servers are those whose alerts are read. Receivers are the same ones, with the errors of the
	// alerts that they were sent.
	Servers   []watch.ServerStatus `json:"servers"`
	Receivers []watch.Receiver     `json:"receivers"`
	// Maintenances is null without a ba-incident.
	Maintenances *Maintenances `json:"maintenances"`
}

// Status is an action.
type Status struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	// Does tells what runs, without the arguments, which may be secrets.
	Does string `json:"does"`
	// Steps are empty for an action with a single command or request.
	Steps  []StepStatus `json:"steps,omitempty"`
	DryRun bool         `json:"dryRun"`
	// Follows is the title of the action that this one runs after, and Otherwise the one of the next.
	Follows   string `json:"follows,omitempty"`
	Otherwise string `json:"otherwise,omitempty"`
	// State is met, unmet, unknown, waiting, held, standby, approval, running, checking or stopped.
	State string `json:"state"`
	// Hold tells why the action does not run now, if the state is held or standby.
	Hold       string            `json:"hold,omitempty"`
	Conditions []ConditionStatus `json:"conditions"`
	// Runs is how many times it ran, of MaxRuns.
	Runs    int `json:"runs"`
	MaxRuns int `json:"maxRuns"`
	// NextAt is when it runs if it is waiting, and ResetAt when Runs is zero again if the conditions
	// remain not met.
	NextAt  time.Time `json:"nextAt,omitzero"`
	ResetAt time.Time `json:"resetAt,omitzero"`
	// CheckAt is when the effect of the last run is looked at.
	CheckAt time.Time `json:"checkAt,omitzero"`
	// Approval is the run that waits for an answer, if the state is approval.
	Approval *Approval `json:"approval,omitempty"`
	// ByHand is nil if the configuration does not let anyone start the action.
	ByHand *ByHand `json:"byHand,omitempty"`
	// Problem tells why the action needs someone.
	Problem string `json:"problem,omitempty"`
	// History has the last runs, the most recent one first.
	History []Record `json:"history"`
}

// StepStatus is a step of an action.
type StepStatus struct {
	Title string `json:"title"`
	Does  string `json:"does"`
}

// StepRecord is a step of a run.
type StepRecord struct {
	Title     string    `json:"title"`
	StartedAt time.Time `json:"startedAt,omitzero"`
	EndedAt   time.Time `json:"endedAt,omitzero"`
	// Result is waiting, running, success, failed, unknown or skipped.
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
	Output string `json:"output,omitempty"`
}

// Record is a run.
type Record struct {
	StartedAt time.Time `json:"startedAt"`
	EndedAt   time.Time `json:"endedAt,omitzero"`
	// Result is running, success, failed, unknown, trial or refused.
	Result string `json:"result"`
	Detail string `json:"detail,omitempty"`
	// Effect is pending, solved, unsolved or unknown, or is empty without a check.
	Effect string `json:"effect,omitempty"`
	// Output is the end of the one of a command.
	Output string `json:"output,omitempty"`
	// Steps are those of the action when it ran. They have their own outputs.
	Steps []StepRecord `json:"steps,omitempty"`
	// By is who approved the run, or refused it, or started it if ByHand is true.
	By     string `json:"by,omitempty"`
	ByHand bool   `json:"byHand,omitempty"`
	// Reasons are what the conditions had found. There is none if they were not met.
	Reasons []string `json:"reasons"`
}

// progress is what a restart must not forget: otherwise an action that restarts this machine would
// run again and again.
type progress struct {
	// Runs is how many times the action ran since its conditions were last not met for a while.
	Runs    int       `json:"runs"`
	LastEnd time.Time `json:"lastEnd,omitzero"`
	DryRun  bool      `json:"dryRun"`
	// Refused tells that someone does not want it, until the conditions have not been met for a while.
	Refused bool `json:"refused,omitempty"`
	// Effect is the one of the last run, until the conditions are no longer met.
	Effect  string   `json:"effect,omitempty"`
	History []Record `json:"history"`
}

func (p *progress) running() bool { return len(p.History) > 0 && p.History[0].Result == Running }

// reset allows a run now, after a change of the action.
func (p *progress) reset() {
	p.stopCheck()
	p.Runs, p.LastEnd, p.Refused, p.Effect = 0, time.Time{}, false, ""
}

// stopCheck forgets a check that nobody will make.
func (p *progress) stopCheck() {
	if p.Effect == Pending {
		p.Effect, p.History[0].Effect = "", ""
	}
}

// add never changes the previous history, which can then come back.
func (p *progress) add(one Record) {
	p.History = slices.Insert(slices.Clone(p.History), 0, one)
	p.History = p.History[:min(len(p.History), maxHistory)]
}

// entry is an action, with what is known now.
type entry struct {
	action Action
	// clients are those of the steps.
	clients    []*httpclient.Client
	progress   *progress
	conditions []ConditionStatus
	state      string
	// metSince is when the conditions started to be met, and calmSince not to be. They are zero
	// otherwise, or if nobody knows.
	metSince, calmSince time.Time
	// interrupted tells that they were not met, or not known, since the last run of the action that this
	// one follows: it may be another problem, which must last as long as the first one.
	interrupted bool
	// input is what the conditions found last, and request the run that waits for someone.
	input   input
	request *Approval
	// byHand is the identifier that someone needs to start the action.
	byHand string
	// hold is why it is not the moment, although the conditions are met.
	hold hold
	// answers are the last ones of the data sources, or nil before the first ones.
	answers []asked
	// askedAt is when the oldest answer behind the state was asked for, by the queries or by the reads of the
	// alerts.
	askedAt time.Time
	// queriedAt is when the last queries started.
	queriedAt time.Time
	// blocked tells why the action cannot run at all.
	blocked string
}

type actions struct {
	program.Host
	watcher *watch.Watcher
	sender  *watch.Sender

	mu      sync.Mutex
	entries []*entry
	config  *Config
	alerts  watch.State
	// planned are the maintenances of ba-incident.
	planned planned
	// silent is the last error of ba-incident, for the log.
	silent   string
	progress map[string]*progress
	// used are the runs that count in each limit.
	used map[string][]*use
	// totals counts the runs since the start, by action and result.
	totals map[[2]string]int
	// checks counts the effects in the same way.
	checks  map[[2]string]int
	content *web.Answer

	storage *storage.Directory
	// unsaved tells that the disk refused the last state, and unsavedLimits the same for the limits.
	unsaved, unsavedLimits bool
	// journal has the answers of people.
	journal     *audit.Journal
	storagePath string

	// stop ends the loops of the current configuration, but not the runs: half of an action may be
	// worse than none.
	stop  context.CancelFunc
	loops sync.WaitGroup
	runs  sync.WaitGroup
}

func newActions(host program.Host) program.Service[*Config] {
	a := &actions{Host: host, content: web.NewAnswer(nil), totals: map[[2]string]int{}, checks: map[[2]string]int{}}
	a.watcher = watch.New(host.Log, func(state watch.State) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.alerts = state
		a.render()
	})
	a.sender = watch.NewSender(host.Log, a.findings, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.render()
	})
	return a
}

// clients are those of a configuration.
type clients struct {
	datasources map[string]*datasource.Client
	// steps are those of the requests, by action, with nil for a command.
	steps   map[string][]*httpclient.Client
	servers []*watch.Source
	// incidents is nil without a ba-incident.
	incidents *httpclient.Client
}

func (c *Config) clients() (*clients, error) {
	all := &clients{datasources: map[string]*datasource.Client{}, steps: map[string][]*httpclient.Client{}}
	var errs []error
	for _, d := range c.Datasources {
		client, err := datasource.New(d, slog.New(slog.DiscardHandler)) // The page has the errors.
		errs = append(errs, err)
		all.datasources[d.Name] = client
	}
	for _, a := range c.Actions {
		steps := make([]*httpclient.Client, len(a.Steps))
		for i, s := range a.Steps {
			if s.Request == nil {
				continue
			}
			var err error
			if steps[i], err = httpclient.New(s.Request.Connection); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", a.at(i), err))
			}
		}
		all.steps[a.Name] = steps
	}
	for _, server := range c.Servers {
		source, err := watch.NewSource(server)
		errs = append(errs, err)
		all.servers = append(all.servers, source)
	}
	if c.Incidents != nil {
		client, err := httpclient.New(*c.Incidents)
		if err != nil {
			errs = append(errs, fmt.Errorf("incidents: %w", err))
		}
		all.incidents = client
	}
	return all, errors.Join(errs...)
}

// Update implements program.Service. The actions that did not change keep their runs.
func (a *actions) Update(ctx context.Context, c *Config) error {
	clients, err := c.clients()
	if err != nil {
		return err
	}
	if err := a.open(c); err != nil {
		return err
	}
	if err := a.watcher.Update(ctx, c.Config, func() {
		if a.stop != nil {
			a.stop()
			a.loops.Wait()
		}
		a.sender.Use(c.Servers, c.Level != "")
		a.mu.Lock()
		defer a.mu.Unlock()
		a.use(c, clients)
	}); err != nil {
		return err
	}
	a.journal.Keep(c.AuditRetention)
	ctx, a.stop = context.WithCancel(ctx)
	a.mu.Lock()
	entries := a.entries
	a.mu.Unlock()
	if clients.incidents != nil {
		a.loops.Go(func() { a.followMaintenances(ctx, clients.incidents, c.Refresh) })
	}
	for _, e := range entries {
		a.loops.Go(func() { a.follow(ctx, e, clients.datasources, c.Refresh) })
	}
	a.loops.Go(func() { a.sender.Run(ctx, clients.servers) })
	if c.Level == "" {
		a.sender.Wake() // The previous alerts have ended.
	}
	return nil
}

// open reads what the actions did before, at the start.
func (a *actions) open(c *Config) error {
	if a.storage != nil {
		if a.storagePath != c.StoragePath {
			return errors.New("a restart is needed to change storage_path")
		}
		return nil
	}
	directory, err := storage.Open(c.StoragePath)
	if err != nil {
		return err
	}
	known := map[string]*progress{}
	if _, err := directory.Read(stateFile, &known); err != nil {
		return errors.Join(err, directory.Close())
	}
	now := time.Now()
	used, err := readUsed(directory, now)
	if err != nil {
		return errors.Join(err, directory.Close())
	}
	for name, p := range known {
		if p == nil {
			delete(known, name)
		} else if p.running() {
			p.History[0].interrupted(now)
			p.LastEnd = now
		} else if p.LastEnd.After(now) { // The clock was wrong: do not wait until then.
			p.LastEnd = now
		}
	}
	journal, err := audit.Open(audit.Options{Path: directory.Path("audit.jsonl"), Retention: c.AuditRetention, Log: a.Log})
	if err != nil {
		return errors.Join(err, directory.Close())
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.journal = journal
	a.progress, a.used, a.storage, a.storagePath = known, used, directory, c.StoragePath
	return nil
}

// use replaces the actions. The lock must be held.
func (a *actions) use(c *Config, clients *clients) {
	before := map[string]*entry{}
	for _, e := range a.entries {
		before[e.action.Name] = e
	}
	entries := make([]*entry, len(c.Actions))
	kept := map[string]*progress{}
	for name, p := range a.progress {
		if p.running() { // Its action may be removed, then come back before the end.
			kept[name] = p
		}
	}
	for i, action := range c.Actions {
		e := &entry{action: action, byHand: rand.Text(), clients: clients.steps[action.Name], state: Unsure, progress: a.progress[action.Name]}
		for k := range action.When {
			e.conditions = append(e.conditions, action.When[k].status())
		}
		if e.progress == nil {
			e.progress = &progress{}
		}
		if e.progress.DryRun != action.DryRun {
			e.progress.reset()
		}
		e.progress.DryRun = action.DryRun
		if action.Check == nil {
			e.progress.stopCheck()
		}
		if old := before[action.Name]; old != nil {
			if reflect.DeepEqual(old.action.When, action.When) {
				e.conditions, e.state, e.metSince, e.calmSince, e.interrupted, e.input, e.answers, e.askedAt, e.queriedAt = old.conditions, old.state, old.metSince, old.calmSince, old.interrupted, old.input, old.answers, old.askedAt, old.queriedAt
			}
			same := old.action.same(&action)
			if !same { // Someone corrected it.
				e.progress.reset()
			}
			if same && old.action.DryRun == action.DryRun {
				e.byHand = old.byHand
			}
			if same { // Until the next look at the conditions, with the new settings.
				e.hold = old.hold
			}
			if same && !action.DryRun && !e.spent() { // Otherwise nobody can answer it.
				e.request = old.request
				if e.request != nil && e.action.Approvals > 1 && (!reflect.DeepEqual(a.config.Users, c.Users) || !slices.Equal(a.config.OnBehalfOf, c.OnBehalfOf)) {
					e.request = nil // Those who agreed may no longer have the right to.
				}
			}
		}
		entries[i], kept[action.Name] = e, e.progress
	}
	if a.config == nil || !reflect.DeepEqual(a.config.Incidents, c.Incidents) {
		a.planned = planned{err: "ba-incident has not answered yet"}
	}
	a.entries, a.config, a.progress = entries, c, kept
	if err := errors.Join(a.trim(time.Now()), a.save()); err != nil {
		a.Log.Error("the state is not saved", "error", err)
	}
}

// same tells whether two versions of an action run the same thing for the same reasons.
func (a *Action) same(other *Action) bool {
	return reflect.DeepEqual(a.When, other.When) && a.Follows == other.Follows && a.Approvals == other.Approvals && slices.EqualFunc(a.Steps, other.Steps, func(one, two Step) bool {
		return slices.Equal(one.Command, two.Command) && reflect.DeepEqual(one.Request, two.Request)
	})
}

// save writes what a restart must not forget. The lock must be held.
func (a *actions) save() error {
	err := a.storage.Write(stateFile, time.Now(), a.progress)
	a.unsaved = err != nil
	return err
}

// saveAgain writes what the disk refused before: otherwise a restart would not know how the last runs ended.
// The lock must be held.
func (a *actions) saveAgain() {
	if a.unsavedLimits && a.storage.Write(limitsFile, time.Now(), a.used) == nil {
		a.unsavedLimits = false
	}
	if a.unsaved && a.save() == nil && !a.unsavedLimits {
		a.Log.Info("the state is saved again")
	}
}

// follow evaluates the conditions again and again, until the end of the context.
func (a *actions) follow(ctx context.Context, e *entry, sources map[string]*datasource.Client, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		started := time.Now()
		answers := e.action.query(ctx, sources, interval)
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		e.answers, e.queriedAt = answers, started
		a.decide(e)
		a.saveAgain()
		a.render()
		a.mu.Unlock()
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// decide runs the action if everything allows it, with the alerts of now: some may have ended during
// the queries. The lock must be held.
func (a *actions) decide(e *entry) {
	now := time.Now()
	e.conditions, e.state, e.input = e.action.evaluate(e.answers, a.alerts)
	e.askedAt = e.action.knownAt(e.queriedAt, a.alerts)
	p := e.progress
	before := e.hold
	e.hold = hold{}
	a.verify(e, now)
	switch e.state {
	case Met:
		e.calmSince = time.Time{}
		if e.metSince.IsZero() {
			e.metSince = now
			before := a.entry(e.action.Follows)
			e.interrupted = before != nil && !before.progress.LastEnd.IsZero()
		}
		if p.Effect == Unsolved && e.another(&e.input) { // The next action does not run for it.
			p.Effect = ""
			a.keep()
		}
		a.look(e, before, now)
	case Unmet:
		e.metSince, e.request = time.Time{}, nil
		if e.calmSince.IsZero() {
			e.calmSince = now
		}
		e.blocked = ""
		over := (p.Runs > 0 || p.Refused) && !p.running() && !now.Before(e.resetAt())
		if over {
			p.Runs, p.Refused = 0, false
		}
		// If they are met again, it is maybe not the same problem: the next action does not run for it.
		if over || p.Effect == Unsolved {
			p.Effect = ""
			a.keep()
		}
		return
	default: // What happened during this time is not known: both start again.
		e.metSince, e.calmSince = time.Time{}, time.Time{}
		if e.request != nil { // An alert has its start, but a series after this time may be another problem.
			maps.DeleteFunc(e.request.covers, func(key string, _ bool) bool { return !strings.HasPrefix(key, alertKey) })
		}
		return
	}
	switch {
	case !e.ready(now):
	case e.action.Approvals > 0 && !e.action.DryRun:
		a.ask(e, now)
	default:
		a.start(e, now, "", false)
	}
}

// ready tells whether everything but someone allows a run.
func (e *entry) ready(now time.Time) bool {
	p := e.progress
	// What was read before the end of the last run does not tell whether it was enough.
	return e.state == Met && !e.askedAt.Before(p.LastEnd) && !p.running() && !p.Refused && !e.spent() && p.Effect != Pending && e.hold.reason == "" && !now.Before(e.nextAt())
}

// nextAt is when the action can run, if its conditions are met and remain so.
func (e *entry) nextAt() time.Time {
	wait := e.action.For
	if e.interrupted {
		wait = e.action.firstFor
	}
	next := e.metSince.Add(wait)
	if last := e.progress.LastEnd; !last.IsZero() && last.Add(e.action.Wait).After(next) {
		next = last.Add(e.action.Wait)
	}
	return next
}

// resetAt is when the action has all its runs again, if its conditions remain not met. The time of a run
// does not count: its failure would be forgotten at its end.
func (e *entry) resetAt() time.Time {
	from := e.calmSince
	if last := e.progress.LastEnd; last.After(from) {
		from = last
	}
	return from.Add(e.action.ResetAfter)
}

// start runs the action, once the disk knows it. By is who approved it, or who starts it by hand, if someone
// did. The lock must be held.
func (a *actions) start(e *entry, now time.Time, by string, byHand bool) {
	p := e.progress
	one := Record{StartedAt: now, Result: Running, By: by, ByHand: byHand, Reasons: []string{}}
	if !byHand || e.state == Met {
		one.Reasons = a.reasons(e)
	}
	proves := !byHand || e.proves(now)
	if e.action.DryRun {
		one.Result, one.EndedAt, one.Detail = Trial, now, "it would run now"
		if n := e.action.Approvals; byHand {
			one.Detail = "it would run now, by hand"
		} else if n == 1 {
			one.Detail = "it would wait for an approval"
		} else if n > 1 {
			one.Detail = fmt.Sprintf("it would wait for the approval of %d people", n)
		}
	} else if e.action.several() {
		for _, s := range e.action.Steps {
			one.Steps = append(one.Steps, StepRecord{Title: s.Title, Result: Later})
		}
		one.Steps[0].Result, one.Steps[0].StartedAt = Running, now
	}
	before := *p
	p.Runs++
	p.Effect = ""
	p.add(one)
	if e.action.DryRun {
		p.LastEnd = now
	}
	uses, err := a.take(e, now)
	if err == nil {
		err = a.save()
	}
	if err != nil {
		*p = before
		a.giveBack(uses)
		if e.blocked == "" {
			a.Log.Error("the action does not run: its state cannot be saved, and it could run again without end", "action", e.action.Name, "error", err)
		}
		e.blocked = "it cannot run, as its state cannot be saved: " + err.Error()
		return
	}
	e.blocked, e.byHand = "", rand.Text()
	if e.action.DryRun {
		a.totals[[2]string{e.action.Name, Trial}]++
		a.Log.Info("the action would run", "action", e.action.Name, "run", p.Runs, "of", e.action.Runs, "reasons", strings.Join(one.Reasons, "; "))
		return
	}
	a.Log.Info("the action runs", "action", e.action.Name, "by", watch.OneLine(by), "by hand", byHand, "run", p.Runs, "of", e.action.Runs, "reasons", strings.Join(one.Reasons, "; "))
	action, clients, in := e.action, e.clients, e.input // A reload may replace them.
	if byHand {
		in.StartedBy = by
	}
	a.runs.Go(func() {
		end := a.perform(p, &action, clients, in)
		a.mu.Lock()
		defer a.mu.Unlock()
		last := &p.History[0]
		last.Result, last.Detail, last.Output, last.EndedAt = end.result, end.detail, end.output, time.Now()
		p.LastEnd = last.EndedAt
		// Nobody knows what a lost run did: its effect would prove nothing. A reload may have removed the check.
		if current := a.entry(action.Name); proves && current != nil && current.action.Check != nil && !current.action.DryRun && end.result != Lost {
			p.Effect, last.Effect = Pending, Pending
		}
		a.totals[[2]string{action.Name, end.result}]++
		if end.result == Success {
			a.Log.Info("the action worked", "action", action.Name, "detail", end.detail)
		} else {
			a.Log.Error("the action did not work", "action", action.Name, "result", end.result, "detail", end.detail)
		}
		var err error
		for _, one := range uses {
			one.EndedAt = p.LastEnd
		}
		if len(uses) > 0 {
			err = a.storage.Write(limitsFile, p.LastEnd, a.used)
			a.unsavedLimits = err != nil
		}
		if err := errors.Join(err, a.save()); err != nil { // It is still counted: only its end is missing.
			a.Log.Error("the state is not saved", "error", err)
		}
		a.render()
	})
}

// problem tells why an action needs someone. It is not known if a condition is not.
func (a *actions) problem(e *entry, now time.Time) (text string, known bool) {
	p := e.progress
	switch {
	case e.blocked != "":
		return e.blocked, true
	case e.action.DryRun || p.running() || !e.spent() || len(p.History) == 0:
		return "", !p.running()
	}
	used := "it ran once"
	if p.Runs > 1 {
		used = fmt.Sprintf("it ran %d times", p.Runs)
	}
	switch last := p.History[0]; {
	case last.Result == Failed: // Even if the problem is over: the action does not work.
		return used + ", and the last run failed: " + last.Detail, true
	case e.state == Unsure:
		return "", false
	case last.Result == Lost && e.state == Met:
		return used + ", and nobody knows whether the last run worked: " + last.Detail, true
	case e.state == Met && p.Effect == Pending, e.state == Met && a.relayed(e):
		return "", p.Effect != Pending
	case e.state == Met && p.Effect == Unclear:
		return used + ", but nobody could check its effect in time, and its conditions are met", true
	case e.state == Met && (p.Effect == Unsolved || !now.Before(p.LastEnd.Add(e.action.Wait))):
		return used + ", but its conditions are still met, or are again", true
	case e.state == Met:
		return "", false // It is too soon to tell.
	}
	return "", true
}

// relayed tells whether the next action, instead of this one, tells that someone is needed.
func (a *actions) relayed(e *entry) bool {
	next := a.next(e)
	return next != nil && !next.action.DryRun && (e.useless() || next.spent())
}

// findings returns the possible alerts.
func (a *actions) findings() map[string]watch.Finding {
	a.mu.Lock()
	defer a.mu.Unlock()
	all := map[string]watch.Finding{}
	for _, e := range a.entries {
		text, known := a.problem(e, time.Now())
		one := watch.Finding{Known: known}
		if text != "" {
			text = strings.ToUpper(text[:1]) + text[1:] + "."
			if e.blocked == "" {
				reset := model.Duration(e.action.ResetAfter).String()
				if len(e.action.When) == 0 {
					text += " It cannot be started again until " + reset + " after its last run."
				} else {
					text += " It does not run again until its conditions have not been met for " + reset + "."
				}
			}
			one.Notice = a.config.notice(alertName, e, e.action.Title+" needs someone", text)
		}
		all["problem "+e.action.Name], all["approval "+e.action.Name] = one, a.approvalNotice(e)
	}
	return all
}

// does tells what an action runs, without its secrets.
func (a *Action) does() string {
	all := make([]string, len(a.Steps))
	for i := range a.Steps {
		all[i] = a.Steps[i].does()
	}
	return strings.Join(all, ", then ")
}

func (s *Step) does() string {
	if s.Request != nil {
		u := s.Request.Connection.URL
		if u.Scheme == "unix" {
			return s.Request.Method + " " + u.Path
		}
		return s.Request.Method + " " + u.Host
	}
	return filepath.Base(s.Command[0])
}

// status must be called with the lock.
func (a *actions) status(e *entry, now time.Time) Status {
	p := e.progress
	one := Status{
		Name: e.action.Name, Title: e.action.Title, Does: e.action.does(), DryRun: e.action.DryRun, State: e.state, Conditions: append([]ConditionStatus{}, e.conditions...),
		Runs: p.Runs, MaxRuns: e.action.Runs, History: append([]Record{}, p.History...),
	}
	if e.action.several() {
		for _, s := range e.action.Steps {
			one.Steps = append(one.Steps, StepStatus{s.Title, s.does()})
		}
	}
	if e.action.ByHand {
		one.ByHand = &ByHand{e.byHand, a.refusesHand(e, now)}
	}
	one.Problem, _ = a.problem(e, now)
	if before := a.entry(e.action.Follows); before != nil {
		one.Follows = before.action.Title
	}
	if next := a.next(e); next != nil {
		one.Otherwise = next.action.Title
	}
	if p.Effect == Pending {
		one.CheckAt = e.checkAt()
	}
	switch {
	case p.running():
		one.State = Running
	case e.state == Met && p.Effect == Pending:
		one.State = Checking
	case e.state == Met && (p.Refused || e.spent()):
		one.State = Stopped
	case e.state == Met && e.hold.standby:
		one.State, one.Hold = Standby, e.hold.reason
	case e.state == Met && e.hold.reason != "":
		one.State, one.Hold, one.NextAt = Held, e.hold.reason, e.hold.until
	case e.state == Met && e.request != nil && e.ready(now):
		one.State, one.Approval = Asking, a.waiting(e)
	case e.state == Met:
		one.State, one.NextAt = Waiting, e.nextAt()
	case e.state == Unmet && (p.Runs > 0 || p.Refused):
		one.ResetAt = e.resetAt()
	}
	return one
}

// render writes the page once for everyone. The lock must be held.
func (a *actions) render() {
	now := time.Now()
	view := View{Version: a.Version, Actions: make([]Status, len(a.entries)), Servers: a.alerts.Servers, Receivers: a.sender.Receivers()}
	if a.config != nil && a.config.Incidents != nil {
		view.Maintenances = &Maintenances{a.planned.err}
	}
	for i, e := range a.entries {
		view.Actions[i] = a.status(e, now)
	}
	slices.SortStableFunc(view.Actions, func(a, b Status) int {
		return cmp.Or(cmp.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)), cmp.Compare(a.Name, b.Name))
	})
	a.sender.Wake()
	content, err := json.Marshal(view)
	if err != nil {
		a.Log.Error("the page cannot be written", "error", err)
		return
	}
	a.content = web.NewAnswer(content)
}

// Wait implements program.Service. The runs end first, within their timeout.
func (a *actions) Wait() {
	a.watcher.Wait()
	a.loops.Wait()
	a.runs.Wait()
	a.mu.Lock()
	a.saveAgain()
	a.mu.Unlock()
	if err := a.storage.Close(); err != nil {
		a.Log.Error("the storage is not closed", "error", err)
	}
}

// Audit implements program.Audited.
func (a *actions) Audit() *audit.Journal { return a.journal }

// Public implements program.Service.
func (a *actions) Public(*http.Request) bool { return false }

// Handle implements program.Service.
func (a *actions) Handle(mux *http.ServeMux) {
	mux.Handle("GET /{$}", web.Redirect(Path))
	mux.Handle("GET "+strings.TrimSuffix(Path, "/"), web.Redirect(Path))
	mux.Handle("GET "+Path, web.Interface(Path, embedded))
	mux.HandleFunc("GET "+apiPath+"actions", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		content := a.content
		a.mu.Unlock()
		setHeaders(w)
		content.Serve(w, r)
	})
	mux.HandleFunc("POST "+apiPath+"approvals", a.approve)
	mux.HandleFunc("POST "+apiPath+"runs", a.startNow)
	mux.Handle("GET "+apiPath+"audit", a.journal)
	mux.HandleFunc("GET "+apiPath+"session", func(w http.ResponseWriter, r *http.Request) {
		who := accounts.From(r)
		a.mu.Lock()
		program := a.config != nil && !a.config.person(who)
		a.mu.Unlock()
		content, _ := json.Marshal(map[string]any{"user": who.Name, "canEdit": who.Editor, "canApprove": member(r) && !program, "accounts": who.Session, "audit": a.journal.Enabled()}) // It cannot fail.
		send(w, content)
	})
}

func setHeaders(w http.ResponseWriter) {
	for name, value := range map[string]string{"Content-Type": "application/json", "Cache-Control": "no-cache", "X-Content-Type-Options": "nosniff"} {
		w.Header().Set(name, value)
	}
}

func send(w http.ResponseWriter, content []byte) {
	setHeaders(w)
	_, _ = w.Write(content)
}

// metrics tells the state of the actions, for the rules of anyone.
type metrics struct {
	prometheus.Collector
	*actions
	met, used, limit, problem, waiting, held, total, checked, received, incidents *prometheus.Desc
}

// Metrics implements program.Service.
func (a *actions) Metrics(prefix string) prometheus.Collector {
	desc := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prefix+name, help, labels, nil)
	}
	return metrics{
		a.watcher.Metrics(prefix), a,
		desc("conditions_met", "Whether all the conditions of the action are met. There is none if it is unknown.", "action"),
		desc("runs", "Runs of the action since its conditions were last not met for reset_after.", "action"),
		desc("runs_limit", "Runs that are allowed until then.", "action"),
		desc("needs_attention", "Whether the action did not work, and does not run again.", "action"),
		desc("approval_waiting", "Whether a run waits for an approval.", "action"),
		desc("held", "Whether the conditions are met but it is not the moment, such as outside the hours of the action.", "action"),
		desc("runs_total", "Runs that ended since the start, by result.", "action", "result"),
		desc("checks_total", "Effects of the runs since the start: solved, unsolved or unknown.", "action", "effect"),
		desc("server_received", "Whether the server received the last alerts of ba-action.", "server"),
		desc("incident_up", "Whether ba-incident gives its maintenances. Otherwise, no action runs, unless it has during_maintenance."),
	}
}

// Describe implements prometheus.Collector.
func (m metrics) Describe(descs chan<- *prometheus.Desc) {
	m.Collector.Describe(descs)
	for _, desc := range []*prometheus.Desc{m.met, m.used, m.limit, m.problem, m.waiting, m.held, m.total, m.checked, m.received, m.incidents} {
		descs <- desc
	}
}

// Collect implements prometheus.Collector.
func (m metrics) Collect(values chan<- prometheus.Metric) {
	m.Collector.Collect(values)
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		values <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	is := func(yes bool) float64 {
		if yes {
			return 1
		}
		return 0
	}
	for _, r := range m.sender.Receivers() {
		if r.Error != "" || !r.SentAt.IsZero() {
			gauge(m.received, is(r.Error == ""), r.Name)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.config != nil && m.config.Incidents != nil {
		gauge(m.incidents, is(m.planned.err == ""))
	}
	for _, e := range m.entries {
		name := e.action.Name
		if e.state != Unsure {
			gauge(m.met, is(e.state == Met), name)
		}
		gauge(m.used, float64(e.progress.Runs), name)
		gauge(m.limit, float64(e.action.Runs), name)
		text, _ := m.actions.problem(e, time.Now())
		gauge(m.problem, is(text != ""), name)
		gauge(m.held, is(e.hold.reason != "" && !e.hold.standby), name)
		if e.action.Approvals > 0 {
			gauge(m.waiting, is(e.request != nil), name)
		}
		if e.action.Check != nil && !e.action.DryRun {
			for _, effect := range []string{Solved, Unsolved, Unclear} {
				values <- prometheus.MustNewConstMetric(m.checked, prometheus.CounterValue, float64(m.checks[[2]string{name, effect}]), name, effect)
			}
		}
		results := []string{Success, Failed, Lost}
		if e.action.DryRun {
			results = []string{Trial}
		}
		for _, result := range results {
			values <- prometheus.MustNewConstMetric(m.total, prometheus.CounterValue, float64(m.totals[[2]string{name, result}]), name, result)
		}
	}
}
