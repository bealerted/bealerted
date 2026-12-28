// Package program is what the services around bealerted have in common: their commands, their
// configuration file and its reload, their HTTP server and their metrics.
package program

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/mcp"
	"github.com/bealerted/bealerted/internal/web"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// Config is the content of a configuration file.
type Config interface {
	// Section returns the settings of the HTTP server.
	Section() webconfig.Section
	// Accounts returns the users that can log in, or nil if the program has no accounts.
	Accounts() *accounts.Config
	// Check finds what cannot work, without connecting to anything.
	Check() error
	// Summary describes a valid configuration in a few words.
	Summary() string
}

// Warned is a configuration that can be valid with something that is probably not wanted.
type Warned interface {
	// Warnings returns all of it, or nil.
	Warnings() error
}

func warnings(c Config) []error {
	if warned, ok := c.(Warned); ok {
		return document.Problems(warned.Warnings())
	}
	return nil
}

// Guarded is a configuration with settings that only make sense if the program knows its users.
type Guarded interface {
	// NeedsUsers returns the problem that the configuration has without any user, or nil.
	NeedsUsers() error
}

// Service is what a program does with its configuration.
type Service[C Config] interface {
	// Update uses a configuration, at the start and at each reload. If it fails, nothing changes.
	// What it starts stops with the context.
	Update(ctx context.Context, c C) error
	// Wait returns once everything has stopped.
	Wait()
	// Public tells whether a request needs no password.
	Public(r *http.Request) bool
	// Handle adds the addresses of the service.
	Handle(mux *http.ServeMux)
	// Metrics returns its own metrics, whose names start with the prefix.
	Metrics(prefix string) prometheus.Collector
}

// Closed is a service that asks for a login for some of the addresses of its page, whose files are
// open to everyone when the program has accounts.
type Closed interface {
	Private(r *http.Request) bool
	// LoginPage is where a browser can log in, from the address of the page.
	LoginPage() string
}

// Internal is a service that some requests reach with a secret of their own, such as those of the
// other instances: they need no password, and may use any name of the server.
type Internal interface {
	Internal(r *http.Request) bool
}

// Audited is a service that records what people change. The journal may be nil.
type Audited interface {
	Audit() *audit.Journal
}

// Assisted is a configuration with settings for the AI assistants.
type Assisted interface {
	Assistants() Assistants
}

// Assisting is a service that has tools for the AI assistants.
type Assisting interface {
	// Tools returns them, and what an assistant must know about the program.
	Tools() (instructions string, tools []mcp.Tool)
}

// Reserved is a service that anyone can reach on the internet, and that only talks to the assistants
// of the people it knows.
type Reserved interface {
	// Member answers with an error and returns false if the request comes from nobody known.
	Member(w http.ResponseWriter, r *http.Request) bool
}

// Barred is a configuration whose pages never have the bar with the links to the other programs.
type Barred interface{ NoNavigation() }

// Host is what a service can ask to its program.
type Host struct {
	Version string
	Log     *slog.Logger
	// Web is the protection of the HTTP server.
	Web *webconfig.Web
}

// Program is a service with a configuration file.
type Program[C Config] struct {
	Name, Usage string
	Load        func(path string) (C, error)
	New         func(Host) Service[C]
	// Commands are those that only this program has, by name.
	Commands map[string]Command[C]
}

// Command does something with a valid configuration, then stops.
type Command[C Config] struct {
	// Arguments is how many it needs, after the options.
	Arguments int
	Run       func(ctx context.Context, c C, args []string, stdout io.Writer) error
}

// Run is a command.Runner.
func (p Program[C]) Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	if command.IsVersion(args) {
		return command.PrintVersion(stdout, p.Name, version)
	}
	wrong := func(err error) int {
		if err != nil {
			_, _ = fmt.Fprintln(stderr, err)
		}
		_, _ = fmt.Fprintln(stderr, p.Usage)
		return 2
	}
	if len(args) == 0 {
		return wrong(nil)
	}
	own, exists := p.Commands[args[0]]
	if !exists && args[0] != "run" && args[0] != "check" {
		return wrong(nil)
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "")
	var listen *string
	if args[0] == "run" {
		flags.Func("listen", "", func(text string) error {
			listen = &text
			return nil
		})
	}
	if err := flags.Parse(args[1:]); err != nil {
		return wrong(err)
	}
	if *path == "" || flags.NArg() != own.Arguments {
		return wrong(nil)
	}
	var err error
	switch args[0] {
	case "check":
		var summary string
		var warned []error
		if summary, warned, err = Check(p.Load, *path); err == nil {
			_, err = fmt.Fprintf(stdout, "%s: %s\n", *path, summary)
			for _, one := range warned {
				_, _ = fmt.Fprintln(stderr, "warning:", one)
			}
		}
	case "run":
		err = p.run(ctx, *path, listen, version, slog.New(slog.NewTextHandler(stderr, nil)))
	default:
		var c C
		if c, _, err = prepare(p.Load, *path, slog.New(slog.DiscardHandler)); err == nil {
			err = own.Run(ctx, c, flags.Args(), stdout)
		}
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// prepare reads everything that can be wrong in a configuration.
func prepare[C Config](load func(path string) (C, error), path string, log *slog.Logger) (C, *webconfig.Web, error) {
	c, err := load(path)
	if err != nil {
		return c, nil, err
	}
	section := c.Section()
	if _, barred := any(c).(Barred); barred && len(section.Navigation) > 0 {
		return c, nil, fmt.Errorf("%s: web: navigation is not for this program: nobody can click on its pages", path)
	}
	protection, err := webconfig.LoadFor(path, section.WebFile, section.WebInline, log)
	if err == nil {
		err = c.Accounts().CheckProtection(path, protection)
	}
	if guarded, ok := any(c).(Guarded); ok && err == nil && c.Accounts() == nil && protection.Users() == 0 {
		if problem := guarded.NeedsUsers(); problem != nil {
			err = errors.Join(err, fmt.Errorf("%s: %w", path, problem))
		}
	}
	return c, protection, errors.Join(err, c.Accounts().Check(), c.Check())
}

// Check reads a configuration without starting anything, and describes it if it is valid. It does not
// need the program itself, so that ba-tool stays small.
func Check[C Config](load func(path string) (C, error), path string) (summary string, warned []error, err error) {
	c, protection, err := prepare(load, path, slog.New(slog.DiscardHandler))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("valid, %s, HTTPS: %t, users: %d%s", c.Summary(), protection.TLS(), protection.Users()+c.Accounts().Count(), c.Accounts().Summary()), warnings(c), nil
}

// running is a program that runs.
type running[C Config] struct {
	Program[C]
	path    string
	listen  *string
	web     *webconfig.Web
	log     *slog.Logger
	service Service[C]
	// accounts is nil if the program has none.
	accounts *accounts.Accounts
	// section has the current settings of the HTTP server.
	section atomic.Pointer[webconfig.Section]
	// assistants has the current settings for the AI assistants.
	assistants atomic.Pointer[Assistants]
	// reloadFailed tells whether the last reload failed.
	reloadFailed atomic.Bool
}

func (r *running[C]) warn(c C) {
	for _, one := range warnings(c) {
		r.log.Warn("check the configuration", "problem", one)
	}
}

// run starts the service. The address to listen on replaces the one of the configuration, unless it is
// nil.
func (p Program[C]) run(ctx context.Context, path string, listen *string, version string, log *slog.Logger) error {
	// First: until then, a signal to reload stops the program.
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
	c, protection, err := prepare(p.Load, path, log)
	if err != nil {
		return err
	}
	section := addressOf(c, listen)
	listeners, err := web.Listen(ctx, section)
	if err != nil {
		return err
	}
	r := &running[C]{Program: p, path: path, listen: listen, web: protection, log: log, service: p.New(Host{version, log, protection})}
	r.section.Store(&section)
	r.setAssistants(c)
	if a := c.Accounts(); a != nil {
		if r.accounts, err = accounts.New(p.Name, a, log); err != nil {
			web.CloseAll(listeners)
			return err
		}
	}
	if err := r.service.Update(ctx, c); err != nil {
		web.CloseAll(listeners)
		return err
	}
	var wg sync.WaitGroup
	web.Serve(ctx, &wg, r.handler(version), protection, c.Accounts().Count(), c.Accounts().External(), log, listeners...)
	if service, ok := r.service.(Audited); ok {
		wg.Go(func() { cleanAudit(ctx, service) })
	}
	log.Info("started", "configuration", c.Summary())
	r.warn(c)
	for {
		select {
		case <-reload:
			if err := r.reload(ctx); err != nil {
				log.Error("reload failed, the previous configuration remains", "error", err)
			} else {
				log.Info("configuration reloaded")
			}
		case <-ctx.Done():
			wg.Wait()
			r.service.Wait()
			log.Info("stopped")
			return nil
		}
	}
}

// addressOf returns the section web, with the address of the command line if there is one.
func addressOf(c Config, listen *string) webconfig.Section {
	section := c.Section()
	if listen != nil {
		section.Listen = listen
	}
	return section
}

// cleanAudit removes the old events, and writes again what the disk refused.
func cleanAudit(ctx context.Context, service Audited) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			service.Audit().Clean()
		}
	}
}

// reload reads the configuration again. If it is invalid, the previous one remains.
func (r *running[C]) reload(ctx context.Context) (err error) {
	defer func() { r.reloadFailed.Store(err != nil) }()
	c, _, err := prepare(r.Load, r.path, r.log)
	if err != nil {
		return err
	}
	section := addressOf(c, r.listen)
	before, after := r.section.Load().Values(), section.Values()
	var changed []string
	for name := range before {
		if !reflect.DeepEqual(before[name], after[name]) {
			changed = append(changed, name)
		}
	}
	if (c.Accounts() == nil) != (r.accounts == nil) {
		changed = append(changed, "accounts") // An error in the file must not open the access.
	}
	if len(changed) > 0 {
		slices.Sort(changed)
		return fmt.Errorf("%s: a restart is needed to change %s", r.path, strings.Join(changed, ", "))
	}
	if err := r.web.Reload(); err != nil {
		return err
	}
	if err := r.service.Update(ctx, c); err != nil {
		return err
	}
	if r.accounts != nil {
		if err := r.accounts.Update(c.Accounts()); err != nil {
			return err
		}
	}
	r.section.Store(&section)
	r.setAssistants(c)
	r.warn(c)
	return nil
}

func (r *running[C]) setAssistants(c C) {
	var settings Assistants
	if assisted, ok := any(c).(Assisted); ok {
		settings = assisted.Assistants()
	}
	r.assistants.Store(&settings)
}

// answerAssistants adds the address of the AI assistants, whose tools use the others.
func (r *running[C]) answerAssistants(mux *http.ServeMux, version string) {
	service, ok := r.service.(Assisting)
	if !ok {
		return
	}
	instructions, tools := service.Tools()
	handler := mcp.Handler(mcp.Options{
		Program: r.Name, Version: version, Instructions: instructions, Tools: tools, API: mux, Log: r.log,
		Allowed: func() []string { return r.assistants.Load().Allow },
	})
	mux.HandleFunc(mcp.Path, func(w http.ResponseWriter, request *http.Request) {
		if r.assistants.Load().Disabled {
			http.Error(w, "mcp is disabled in the configuration", http.StatusNotFound)
			return
		}
		if reserved, ok := r.service.(Reserved); ok && !reserved.Member(w, request) {
			return
		}
		handler.ServeHTTP(w, request)
	})
}

// navigation gives the links to the other programs, only to the people who can open the page of the
// team.
func (r *running[C]) navigation(w http.ResponseWriter, request *http.Request) {
	if reserved, ok := r.service.(Reserved); ok && !reserved.Member(w, request) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(r.section.Load().Bar())
}

// healthPaths never need a password, for the probes.
var healthPaths = []string{"/-/healthy", "/-/ready"}

func (r *running[C]) handler(version string) http.Handler {
	mux := http.NewServeMux()
	r.service.Handle(mux)
	mux.Handle("GET /metrics", r.metrics(version))
	r.answerAssistants(mux, version)
	mux.HandleFunc("GET /api/"+r.Name+"/v1/navigation", r.navigation)
	for _, path := range healthPaths {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "OK\n") })
	}
	health := func(r *http.Request) bool { return slices.Contains(healthPaths, r.URL.Path) }
	free := health
	if service, ok := r.service.(Internal); ok {
		free = func(r *http.Request) bool { return health(r) || service.Internal(r) }
	}
	open := func(request *http.Request) bool { return free(request) || r.service.Public(request) }
	// Web pages of other sites must not change anything.
	origins := http.NewCrossOriginProtection()
	origins.AddInsecureBypassPattern("POST " + accounts.Callback(r.Name)) // What it sends is signed.
	protected := origins.Handler(r.identified(mux, open))
	return r.web.Handler(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if !free(request) && !web.KnownHost(request.Host, r.section.Load().AllowedHosts) {
			web.RefuseHost(w)
			return
		}
		protected.ServeHTTP(w, request)
	}), open)
}

// identified adds to each request who sends it: see accounts.From.
func (r *running[C]) identified(next http.Handler, open func(*http.Request) bool) http.Handler {
	if r.accounts != nil {
		private := accounts.Private{}
		if service, ok := r.service.(Closed); ok {
			private = accounts.Private{Closed: service.Private, Login: service.LoginPage()}
		}
		return r.accounts.Handler(next, open, private)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		who := accounts.Identity{Editor: true}
		if r.web.Users() > 0 { // Otherwise anyone can send a name.
			who.Name, _, _ = request.BasicAuth()
		}
		next.ServeHTTP(w, accounts.With(request, who))
	})
}

func (r *running[C]) metrics(version string) http.Handler {
	prefix := strings.ReplaceAll(r.Name, "-", "_") + "_"
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}), r.service.Metrics(prefix),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: prefix + "build_info", Help: "Version of " + r.Name + ".", ConstLabels: prometheus.Labels{"version": version, "goversion": runtime.Version()},
		}, func() float64 { return 1 }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: prefix + "config_last_reload_successful", Help: "Whether the last load of the configuration succeeded.",
		}, func() float64 {
			if r.reloadFailed.Load() {
				return 0
			}
			return 1
		}),
	)
	if service, ok := r.service.(Audited); ok {
		registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: prefix + "audit_log_last_write_successful", Help: "Whether the disk has all the audit log. Always 1 if it is only in memory.",
		}, func() float64 {
			if service.Audit().Failed() {
				return 0
			}
			return 1
		}))
	}
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}
