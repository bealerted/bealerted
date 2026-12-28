// Package dashboard is ba-dashboard: a web page with the alerts that fire on one or several
// bealerted. It only uses their API, and only changes their silences. It also gives the answers of
// people to ba-action, and creates incidents in ba-incident. It records what people change.
package dashboard

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/storage"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/web"
)

const usage = `Usage: ba-dashboard <command>

Commands:
  run --config <file> [--listen <address>]
           Show the alerts of the servers of the configuration on a web page,
           http://localhost:8881 by default. SIGHUP reloads the file.
           --listen replaces the address of the configuration
  check --config <file>
           Check the configuration, without connecting to the servers
  version, --version
           Show the version`

// Path is the address of the page.
const Path = "/ba-dashboard/"

//go:embed static
var embedded embed.FS

// Run is a command.Runner.
func Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	return program.Program[*Config]{Name: "ba-dashboard", Usage: usage, Load: Load, New: newDashboard}.Run(ctx, args, version, stdout, stderr)
}

// Page is what the page shows.
type Page struct {
	Version string   `json:"version"`
	GroupBy []string `json:"groupBy"`
	// Views are those of the configuration, in its order.
	Views []ViewStatus `json:"views"`
	// ReadOnly tells that the silences cannot be changed.
	ReadOnly bool                   `json:"readOnly"`
	Servers  []watch.ServerStatus   `json:"servers"`
	Alerts   []*watch.Alert         `json:"alerts"`
	Silences []*watch.MergedSilence `json:"silences"`
	// Actions are the runs of ba-action that wait for someone.
	Actions approval.View `json:"actions"`
	// Incidents are those of ba-incident. It is null without one.
	Incidents *IncidentsView `json:"incidents"`
}

type dashboard struct {
	program.Host
	watcher   *watch.Watcher
	actions   *approval.Follower
	incidents *incidents
	past      past
	// journal has what people change. Its storage is nil if it is in memory only.
	journal     *audit.Journal
	storage     *storage.Directory
	storagePath string

	mu      sync.Mutex
	current *Config
	state   watch.State
	// content is the page in JSON, and etag its hash.
	content []byte
	etag    string
}

func newDashboard(host program.Host) program.Service[*Config] {
	d := &dashboard{Host: host}
	d.watcher = watch.New(host.Log, func(state watch.State) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.state = state
		d.render()
	})
	again := func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.render()
	}
	d.actions = approval.New(host.Log, again)
	d.incidents = &incidents{log: host.Log, changed: again}
	return d
}

// Update implements program.Service.
func (d *dashboard) Update(ctx context.Context, c *Config) error {
	if _, err := c.Incidents.client(); err != nil {
		return err
	}
	if err := approval.Check(c.Actions); err != nil {
		return err
	}
	if err := d.openAudit(c); err != nil {
		return err
	}
	if err := d.watcher.Update(ctx, c.Config, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.current = c
	}); err != nil {
		return err
	}
	if err := d.incidents.update(ctx, c.Incidents, c.Refresh); err != nil {
		return err
	}
	if err := d.actions.Update(ctx, c.Actions, c.Refresh); err != nil {
		return err
	}
	d.journal.Keep(c.AuditRetention)
	return nil
}

// Wait implements program.Service.
func (d *dashboard) Wait() {
	d.watcher.Wait()
	d.actions.Wait()
	d.incidents.loop.Wait()
	if d.storage != nil {
		if err := d.storage.Close(); err != nil {
			d.Log.Error("the storage is not closed", "error", err)
		}
	}
}

// Metrics implements program.Service.
func (d *dashboard) Metrics(prefix string) prometheus.Collector { return d.watcher.Metrics(prefix) }

func (d *dashboard) config() *Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.current
}

// render writes the page once for everyone. The lock must be held.
func (d *dashboard) render() {
	state := d.state
	views := make([]ViewStatus, len(d.current.Views))
	for i, v := range d.current.Views {
		views[i] = v.status(state.Alerts)
	}
	content, err := json.Marshal(Page{d.Version, d.current.GroupBy, views, d.current.ReadOnly, state.Servers, state.Alerts, state.Silences, d.actions.View(), d.incidents.current()})
	if err != nil {
		d.Log.Error("the page cannot be written", "error", err)
		return
	}
	sum := sha256.Sum256(content)
	d.content, d.etag = content, `"`+hex.EncodeToString(sum[:8])+`"`
}

// Public implements program.Service.
func (d *dashboard) Public(*http.Request) bool { return false }

// Handle implements program.Service.
func (d *dashboard) Handle(mux *http.ServeMux) {
	mux.Handle("GET /{$}", web.Redirect(Path))
	mux.Handle("GET "+strings.TrimSuffix(Path, "/"), web.Redirect(Path))
	mux.Handle("GET "+Path, web.Interface(Path, embedded))
	mux.HandleFunc("GET /api/ba-dashboard/v1/alerts", d.alerts)
	mux.HandleFunc("GET /api/ba-dashboard/v1/history", d.history)
	mux.HandleFunc("GET /api/ba-dashboard/v1/session", d.session)
	mux.HandleFunc("POST /api/ba-dashboard/v1/silences", d.change(false, d.setSilence))
	mux.HandleFunc("POST /api/ba-dashboard/v1/silences/end", d.change(true, d.endSilence))
	mux.HandleFunc("POST /api/ba-dashboard/v1/approvals", d.approve)
	mux.HandleFunc("POST /api/ba-dashboard/v1/incidents", d.createIncident)
	mux.Handle("GET /api/ba-dashboard/v1/audit", d.journal)
}

func (d *dashboard) alerts(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	content, etag := d.content, d.etag
	d.mu.Unlock()
	for name, value := range map[string]string{"Content-Type": "application/json", "ETag": etag, "Cache-Control": "no-cache", "X-Content-Type-Options": "nosniff"} {
		w.Header().Set(name, value)
	}
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(content)
}
