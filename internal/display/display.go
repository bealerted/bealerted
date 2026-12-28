// Package display is ba-display: the alerts of one or several bealerted, where nobody can click
// or scroll, such as a screen on a wall. Around them are the incidents of ba-incident and the products
// of ba-status, and numbers from VictoriaMetrics or Prometheus. It only reads them.
package display

import (
	"cmp"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/bealerted/bealerted/internal/measure"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/web"
)

const usage = `Usage: ba-display <command>

Commands:
  run --config <file> [--listen <address>]
           Serve the screens, the widgets and the images of the configuration,
           on http://localhost:8882 by default. SIGHUP reloads the file.
           --listen replaces the address of the configuration
  check --config <file>
           Check the configuration, without connecting to the servers
  version, --version
           Show the version`

// Path is the address of the first screen. The name of a screen comes after it.
const Path = "/ba-display/"

const (
	widgetPath = Path + "widgets/"
	imagePath  = Path + "images/"
	apiPath    = "/api/ba-display/v1/"
)

//go:embed static
var embedded embed.FS

// Run is a command.Runner.
func Run(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	return program.Program[*Config]{Name: "ba-display", Usage: usage, Load: Load, New: newDisplay}.Run(ctx, args, version, stdout, stderr)
}

type display struct {
	program.Host
	watcher *watch.Watcher
	// incidents and products only read when a screen shows them.
	incidents *feed[tickets]
	products  *feed[[]Product]
	values    *measure.Reader

	mu      sync.Mutex
	current *Config
	state   watch.State
	// contents are the answers that change with the alerts, by address.
	contents map[string]content
	// public are the addresses that need no password.
	public map[string]bool
	files  web.Files
}

// content is an answer and its hash.
type content struct {
	class string
	data  []byte
	etag  string
}

func newDisplay(host program.Host) program.Service[*Config] {
	d := &display{Host: host, files: web.NewFiles(embedded)}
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
	d.incidents = &feed[tickets]{program: "ba-incident", log: host.Log, ask: readIncidents, changed: again}
	d.products = &feed[[]Product]{program: "ba-status", log: host.Log, ask: readProducts, changed: again}
	d.values = measure.NewReader(host.Log, "value", again)
	return d
}

// Update implements program.Service.
func (d *display) Update(ctx context.Context, c *Config) error {
	if err := c.Check(); err != nil { // Before any change.
		return err
	}
	if err := d.watcher.Update(ctx, c.Config, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.current = c
	}); err != nil {
		return err
	}
	incidents, status := c.Incidents, c.Status
	if !c.needs(showIncidents, showMaintenances) {
		incidents = nil
	}
	if !c.needs(showProducts) {
		status = nil
	}
	if err := d.incidents.update(ctx, incidents, c.Refresh); err != nil {
		return err
	}
	if err := d.products.update(ctx, status, c.Refresh); err != nil {
		return err
	}
	if err := d.values.Update(ctx, c.Datasources, c.measures(), c.Refresh); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.render()
	return nil
}

// Wait implements program.Service.
func (d *display) Wait() {
	d.watcher.Wait()
	d.incidents.loop.Wait()
	d.products.loop.Wait()
	d.values.Wait()
}

// Metrics implements program.Service.
func (d *display) Metrics(prefix string) prometheus.Collector { return d.watcher.Metrics(prefix) }

// render writes each answer once for everyone. What is public changes at the same time: what a
// widget showed before a reload may not be for everyone. The lock must be held.
func (d *display) render() {
	var other around
	other.tickets, other.incident = d.incidents.current()
	other.products, other.status = d.products.current()
	now := time.Now()
	other.values = d.current.values(d.values.Current(now))
	d.contents, d.public = map[string]content{}, map[string]bool{}
	add := func(path, class string, data []byte) {
		sum := sha256.Sum256(data)
		d.contents[path] = content{class, data, `"` + hex.EncodeToString(sum[:8]) + `"`}
	}
	page := func(path string, view any) {
		data, err := json.Marshal(view)
		if err != nil {
			d.Log.Error("a page cannot be written", "address", path, "error", err)
			return
		}
		add(path, "application/json", data)
	}
	viewOf := func(s *Screen) View {
		view := s.view(d.state, other, now)
		view.Version = d.Version
		return view
	}
	views := map[string]View{}
	for i := range d.current.Screens {
		s := &d.current.Screens[i]
		views[s.Name] = viewOf(s)
		page(apiPath+"screens/"+s.Name, views[s.Name])
	}
	for _, r := range d.current.Rotations { // Its name is not the one of a screen.
		page(apiPath+"screens/"+r.Name, r.view(d.current.Screens, views, d.state, d.Version))
	}
	for i := range d.current.Widgets {
		w := &d.current.Widgets[i]
		page(apiPath+"widgets/"+w.Name, viewOf(&w.Screen))
		d.public[widgetPath+w.Name], d.public[apiPath+"widgets/"+w.Name] = w.Public, w.Public
	}
	for i := range d.current.Images {
		image := &d.current.Images[i]
		path := imagePath + image.Name + ".svg"
		add(path, "image/svg+xml", image.draw(d.state))
		d.public[path] = image.Public
	}
}

// config returns the current configuration. Nothing changes it.
func (d *display) config() *Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.current
}

// Public implements program.Service. The files of the widgets are the same for everyone, and are
// those of the source code.
func (d *display) Public(r *http.Request) bool {
	if name, found := strings.CutPrefix(r.URL.Path, widgetPath); found {
		if _, exists := d.files[name]; exists {
			return true
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.public[r.URL.Path]
}

// Handle implements program.Service.
func (d *display) Handle(mux *http.ServeMux) {
	mux.Handle("GET /{$}", web.Redirect(Path))
	mux.Handle("GET "+strings.TrimSuffix(Path, "/"), web.Redirect(Path))
	mux.HandleFunc("GET "+Path+"{$}", d.screen)
	mux.HandleFunc("GET "+Path+"{name}", d.screen)
	mux.HandleFunc("GET "+widgetPath+"{name}", d.widget)
	mux.HandleFunc("GET "+imagePath+"{name}", d.content)
	mux.HandleFunc("GET "+apiPath+"screens/{name}", d.content)
	mux.HandleFunc("GET "+apiPath+"widgets/{name}", d.content)
	// The first screen has the shortest address.
	mux.HandleFunc("GET "+apiPath+"screens/{$}", func(w http.ResponseWriter, r *http.Request) {
		if screens := d.config().Screens; len(screens) > 0 {
			r = r.Clone(r.Context())
			r.URL.Path += screens[0].Name
		}
		d.content(w, r)
	})
}

// file returns an image of the configuration of a screen.
func (s *Screen) file(name string) (web.File, bool) {
	if s.Brand != nil {
		if f, exists := s.Brand.files[name]; exists {
			return f, true
		}
	}
	if s.Map == nil {
		return web.File{}, false
	}
	f, exists := s.Map.files[name]
	return f, exists
}

// screen serves the page of the screens and of the rotations, which reads its name in its address, or its files.
func (d *display) screen(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	c := d.config()
	if name == "" && len(c.Screens) > 0 || slices.ContainsFunc(c.Screens, func(s Screen) bool { return s.Name == name }) || slices.ContainsFunc(c.Rotations, func(r Rotation) bool { return r.Name == name }) {
		name = "index.html"
	}
	for _, one := range d.config().Screens {
		if f, exists := one.file(name); exists {
			f.Serve(w, r, "'none'")
			return
		}
	}
	d.files.Serve(w, r, name, "'none'")
}

// widget is the same for the widgets, which other sites can show.
func (d *display) widget(w http.ResponseWriter, r *http.Request) {
	name, sites := r.PathValue("name"), "'none'"
	widgets := d.config().Widgets
	if i := slices.IndexFunc(widgets, func(w Widget) bool { return w.Name == name }); i >= 0 {
		name, sites = "widget.html", cmp.Or(strings.Join(widgets[i].Sites, " "), "*")
	}
	d.files.Serve(w, r, name, sites)
}

func (d *display) content(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	c, exists := d.contents[r.URL.Path]
	d.mu.Unlock()
	if !exists {
		http.Error(w, "it is not in the configuration", http.StatusNotFound)
		return
	}
	for name, value := range map[string]string{
		"Content-Type": c.class, "ETag": c.etag, "Cache-Control": "no-cache", "X-Content-Type-Options": "nosniff",
		// For an image that is opened alone.
		"Content-Security-Policy": "default-src 'none'; frame-ancestors 'none'",
	} {
		w.Header().Set(name, value)
	}
	if r.Header.Get("If-None-Match") == c.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(c.data)
}
