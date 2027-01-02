package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/watch"
)

func baDashboard(ctx context.Context, stderr io.Writer, args ...string) (code int, stdout string) {
	var out bytes.Buffer
	code = dashboard.Run(ctx, args, "1.2.3", &out, stderr)
	return code, out.String()
}

// board is a ba-dashboard that runs, or another program with the same kind of configuration.
type board struct {
	t            *testing.T
	config, url  string
	logs         *safeBuffer
	client       *http.Client
	user, passwd string
	// stop returns once the program has stopped.
	stop func()
}

func startBoard(t *testing.T, servers string, more ...string) *board {
	t.Helper()
	return startProgram(t, dashboard.Run, servers, more...)
}

func startProgram(t *testing.T, run command.Runner, servers string, more ...string) *board {
	t.Helper()
	return startProgramAt(t, run, freeAddress(t), servers, more...)
}

func startProgramAt(t *testing.T, run command.Runner, address, servers string, more ...string) *board {
	t.Helper()
	b := &board{t: t, config: filepath.Join(t.TempDir(), "board.yml"), url: "http://" + address, logs: &safeBuffer{}, client: &http.Client{Timeout: patience}}
	b.configure(servers, more...)
	b.stop = runInBackground(func(ctx context.Context) {
		if code := run(ctx, []string{"run", "--config", b.config}, "1.2.3", io.Discard, b.logs); code != 0 {
			t.Errorf("code %d: %s", code, b.logs)
		}
	})
	t.Cleanup(b.stop)
	waitFor(t, "start", func() bool { return strings.Contains(b.logs.String(), "msg=started") })
	return b
}

// configure writes the configuration. The servers are a list in YAML.
func (b *board) configure(servers string, more ...string) {
	b.t.Helper()
	web := `web: {listen: "` + strings.TrimPrefix(b.url, "http://") + `"` + strings.Join(more, "") + "}\n"
	if !strings.HasPrefix(servers, "route:") { // bealerted reads no server.
		web = "refresh_interval: 1s\n" + web
	}
	if err := os.WriteFile(b.config, []byte(web+servers), 0o600); err != nil {
		b.t.Fatal(err)
	}
}

func (b *board) ask(method, path string, headers ...string) (*http.Response, string) {
	b.t.Helper()
	request, err := http.NewRequestWithContext(b.t.Context(), method, b.url+path, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
		if headers[i] == "Host" {
			request.Host = headers[i+1]
		}
	}
	if b.user != "" {
		request.SetBasicAuth(b.user, b.passwd)
	}
	response, err := b.client.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return response, string(body)
}

func (b *board) page() dashboard.Page {
	b.t.Helper()
	response, body := b.ask("GET", "/api/ba-dashboard/v1/alerts")
	var page dashboard.Page
	if err := json.Unmarshal([]byte(body), &page); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return page
}

// summary writes an alert on a line, such as "A firing critical: paris=firing lyon=silenced".
func summary(page dashboard.Page) string {
	lines := make([]string, len(page.Alerts))
	for i, a := range page.Alerts {
		line := a.Labels["alertname"] + " " + a.State
		if a.Level != "" {
			line += " " + a.Level
		}
		if a.Outdated {
			line += " outdated"
		}
		line += ":"
		for _, s := range a.Servers {
			line += " " + s.Name + "=" + s.State
		}
		lines[i] = line
	}
	return strings.Join(lines, "\n")
}

func (b *board) wait(want ...string) {
	b.t.Helper()
	got := ""
	defer func() {
		if b.t.Failed() {
			b.t.Logf("alerts:\n%s\nlogs: %s", got, b.logs)
		}
	}()
	waitFor(b.t, strings.Join(want, "; "), func() bool { got = summary(b.page()); return got == strings.Join(want, "\n") })
}

func (b *board) states() string {
	b.t.Helper()
	list := []string{}
	for _, s := range b.page().Servers {
		list = append(list, s.Name+"="+s.State)
	}
	return strings.Join(list, " ")
}

// fakeServer answers like an Alertmanager. Its answers can change.
type fakeServer struct {
	*httptest.Server
	groups, silences atomic.Pointer[string]
	status           atomic.Int32
	asked            atomic.Int32
	login            string
}

func newFakeServer(t testing.TB, groups string) *fakeServer {
	t.Helper()
	f := &fakeServer{}
	none := "[]"
	f.groups.Store(&groups)
	f.silences.Store(&none)
	f.status.Store(200)
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.login != "" && r.Header.Get("Authorization") != f.login {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if status := int(f.status.Load()); status != 200 {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(status)
			return
		}
		switch r.URL.Path {
		case "/prefix/api/v2/status":
			_, _ = io.WriteString(w, `{"versionInfo":{"version":"0.35.1","revision":"abc"}}`)
		case "/prefix/api/v2/alerts/groups":
			f.asked.Add(1)
			_, _ = io.WriteString(w, *f.groups.Load())
		case "/prefix/api/v2/silences":
			_, _ = io.WriteString(w, *f.silences.Load())
		case "/prefix/api/bealerted/v1/status":
			w.WriteHeader(http.StatusNotImplemented) // Like Alertmanager 0.35.
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// group writes a group with alerts such as `{"alertname":"A"}`, with what mutes each one.
func fakeGroup(receiver string, alerts ...string) string {
	return `{"receiver":{"name":"` + receiver + `"},"labels":{},"alerts":[` + strings.Join(alerts, ",") + `]}`
}

func fakeAlert(labels, startsAt, status string) string {
	sum := strings.NewReplacer(`"`, "", "{", "", "}", "").Replace(labels)
	return `{"labels":` + labels + `,"annotations":{},"startsAt":"` + startsAt + `","fingerprint":"` + sum + `","receivers":[{"name":"ops"}],"status":{"state":"x",` + status + `}}`
}

const (
	free        = `"silencedBy":[],"inhibitedBy":[],"mutedBy":[]`
	oneSilence  = `"silencedBy":["s1"],"inhibitedBy":[],"mutedBy":[]`
	byAnother   = `"silencedBy":[],"inhibitedBy":["alertname:Down,severity:page"],"mutedBy":[]`
	byAnInteval = `"silencedBy":[],"inhibitedBy":[],"mutedBy":["night"]`
)

func TestDashboardInhibitorOrder(t *testing.T) {
	hidden := fakeAlert(`{"alertname":"Hidden"}`, "2026-01-01T08:00:00Z", `"inhibitedBy":["missing","alertname:Down","alertname:Down"]`)
	down := fakeAlert(`{"alertname":"Down"}`, "2026-01-01T08:00:00Z", free)
	server := newFakeServer(t, "["+fakeGroup("ops", hidden)+","+fakeGroup("team", down, hidden)+"]")
	b := startBoard(t, `servers: [{name: one, url: "`+server.URL+`/prefix"}]`+"\n")
	b.wait("Down firing: one=firing", "Hidden inhibited: one=inhibited")
	if got := b.page().Alerts[1].Servers[0].InhibitedBy; !slices.Equal(got, []string{"Down", "missing"}) {
		t.Fatalf("inhibitors = %v", got)
	}
}

func TestDashboardMergeOrder(t *testing.T) {
	const early, late = "2026-01-01T08:00:00Z", "2026-01-01T09:00:00Z"
	const shared = `{"alertname":"Shared","level":"high"}`
	a := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(shared, late, free),
		fakeAlert(`{"alertname":"Zulu","level":"high"}`, late, free),
	)+"]")
	b := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(shared, early, free),
		fakeAlert(`{"alertname":"Alpha","level":"high"}`, late, free),
		fakeAlert(`{"alertname":"Critical","severity":"page"}`, early, free),
	)+"]")
	board := startBoard(t, `servers:
  - {name: a, url: "`+a.URL+`/prefix"}
  - {name: b, url: "`+b.URL+`/prefix"}
`)
	// The second server moves Shared behind both equally recent alerts.
	board.wait(
		"Critical firing critical: b=firing",
		"Alpha firing high: b=firing",
		"Zulu firing high: a=firing",
		"Shared firing high: a=firing b=firing",
	)
}

func TestDashboardMerge(t *testing.T) {
	paris := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(`{"alertname":"Both","level":"HIGH"}`, "2026-01-01T10:00:00Z", oneSilence),
		fakeAlert(`{"alertname":"Down","severity":"page"}`, "2026-01-01T08:00:00Z", free),
		fakeAlert(`{"alertname":"Hidden","severity":"info"}`, "2026-01-01T08:00:00Z", byAnother),
		fakeAlert(`{"alertname":"Night"}`, "2026-01-01T08:00:00Z", byAnInteval),
		fakeAlert(`{"alertname":"Half"}`, "2026-01-01T07:00:00Z", byAnInteval),
		fakeAlert(`{"alertname":"New","severity":"critical"}`, "2026-01-01T09:00:00Z", free),
	)+","+fakeGroup("dba", fakeAlert(`{"alertname":"Half"}`, "2026-01-01T07:00:00Z", free))+"]")
	silences := `[{"id":"s1","createdBy":"alex","comment":"known","endsAt":"2030-01-01T00:00:00Z"},{"id":"other","createdBy":"x"}]`
	paris.silences.Store(&silences)
	lyon := newFakeServer(t, "["+fakeGroup("team", fakeAlert(`{"level":"HIGH","alertname":"Both"}`, "2026-01-01T09:30:00Z", free))+"]")
	b := startBoard(t, `servers:
  - {name: paris, url: "`+paris.URL+`/prefix", external_url: "https://alerts.example.com/paris/"}
  - {name: lyon, url: "`+lyon.URL+`/prefix/"}
group_by: [team, alertname]
`)
	b.wait(
		"New firing critical: paris=firing",
		"Down firing critical: paris=firing",
		"Both firing high: paris=silenced lyon=firing",
		"Hidden inhibited low: paris=inhibited",
		"Night muted: paris=muted",
		"Half firing: paris=firing",
	)
	page := b.page()
	both := page.Alerts[2]
	if got := both.StartsAt.Format(time.RFC3339); got != "2026-01-01T09:30:00Z" {
		t.Errorf("start = %s", got)
	}
	if s := both.Servers[0].Silences; len(s) != 1 || s[0].CreatedBy != "alex" || s[0].Comment != "known" || s[0].EndsAt.Year() != 2030 {
		t.Errorf("silences = %+v", s)
	}
	if got := page.Alerts[3].Servers[0].InhibitedBy; !slices.Equal(got, []string{"Down"}) {
		t.Errorf("inhibited by %v", got)
	}
	if got := page.Alerts[4].Servers[0].MutedBy; !slices.Equal(got, []string{"night"}) {
		t.Errorf("muted by %v", got)
	}
	if s := page.Servers[0]; s.Version != "Alertmanager 0.35.1" || s.ExternalURL != "https://alerts.example.com/paris/" || s.Alerts != 6 || page.Version != "1.2.3" || !slices.Equal(page.GroupBy, []string{"team", "alertname"}) {
		t.Errorf("page = %+v", page)
	}
	ids := map[string]bool{}
	for _, a := range page.Alerts {
		ids[a.ID] = true
	}
	if len(ids) != 6 {
		t.Errorf("identifiers = %v", ids)
	}
}

// A server that fails never means that its alerts are over.
func TestDashboardOutage(t *testing.T) {
	paris := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Both"}`, "2026-01-01T10:00:00Z", free), fakeAlert(`{"alertname":"Paris"}`, "2026-01-01T09:00:00Z", free))+"]")
	lyon := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Both"}`, "2026-01-01T10:00:00Z", oneSilence))+"]")
	never := newFakeServer(t, "[]")
	never.status.Store(500)
	b := startBoard(t, `servers: [{name: paris, url: "`+paris.URL+`/prefix"}, {name: lyon, url: "`+lyon.URL+`/prefix"}, {name: never, url: "`+never.URL+`/prefix"}]`)
	b.wait("Both firing: paris=firing lyon=silenced", "Paris firing: paris=firing")
	waitFor(t, "the first answer of each server", func() bool { return b.states() == "paris=up lyon=up never=down" })
	if s := b.page().Servers[2]; !s.ReadAt.IsZero() || s.FailedAt.IsZero() || !strings.Contains(s.Error, "500") {
		t.Errorf("never = %+v", s)
	}
	for _, status := range []int32{302, 404} {
		paris.status.Store(status)
		// What lyon tells now wins over what paris told.
		b.wait("Both silenced: lyon=silenced paris=firing", "Paris firing outdated: paris=firing")
		s := b.page().Servers[0]
		if s.State != "down" || s.Error == "" || s.ReadAt.IsZero() || s.FailedAt.IsZero() {
			t.Errorf("%d: paris = %+v", status, s)
		}
		paris.status.Store(200)
		b.wait("Both firing: paris=firing lyon=silenced", "Paris firing: paris=firing")
	}
	broken := "<html>a login page</html>"
	paris.groups.Store(&broken)
	b.wait("Both silenced: lyon=silenced paris=firing", "Paris firing outdated: paris=firing")
	if s := b.page().Servers[0]; !strings.Contains(s.Error, "does not answer like bealerted") {
		t.Errorf("paris = %+v", s)
	}
	empty := "[]"
	paris.groups.Store(&empty)
	b.wait("Both silenced: lyon=silenced")
	if n := strings.Count(b.logs.String(), "server=paris"); n != 6 { // One line for each outage, one for each return.
		t.Errorf("%d lines about paris: %s", n, b.logs)
	}
}

func TestDashboardNullGroups(t *testing.T) {
	server := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Disk"}`, "2026-01-01T10:00:00Z", free))+"]")
	b := startBoard(t, `servers: [{name: app, url: "`+server.URL+`/prefix"}]`)
	b.wait("Disk firing: app=firing")
	broken := "null"
	server.groups.Store(&broken)
	waitFor(t, "next response", func() bool {
		p := b.page()
		return p.Servers[0].State == "down" || len(p.Alerts) == 0
	})
	if s := b.page(); s.Servers[0].State != "down" || len(s.Alerts) != 1 || !s.Alerts[0].Outdated {
		t.Fatalf("null response: %+v", s)
	}
	empty := "[]"
	server.groups.Store(&empty)
	b.wait()
}

func TestDashboardMissingRuleAlerts(t *testing.T) {
	whole := ruleAnswer([2]string{"A", "ok"}, [2]string{"B", "ok"}, "A")
	for name, answer := range map[string]string{
		"no groups": `{"data":{}}`,
		"no alerts": `{"data":{"groups":[{"name":"g","rules":[{"name":"A","health":"ok","state":"firing"},{"name":"B","health":"ok","alerts":[]}]}]}}`,
		"null":      `{"data":{"groups":[{"name":"g","rules":[{"name":"A","health":"ok","alerts":null}]}]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var rules atomic.Pointer[string]
			rules.Store(&whole)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/bealerted/v1/status":
					_, _ = io.WriteString(w, `{"notifications":false}`)
				case "/api/v1/rules":
					_, _ = io.WriteString(w, *rules.Load())
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			b := startBoard(t, `servers: [{name: app, url: "`+server.URL+`"}]`)
			b.wait("A firing: app=firing")
			rules.Store(&answer)
			waitFor(t, "the incomplete answer", func() bool { return b.states() != "app=up" })
			if p := b.page(); b.states() != "app=down" || len(p.Alerts) != 1 || !p.Alerts[0].Outdated {
				t.Errorf("%s: %+v", b.states(), p.Alerts)
			}
			none := ruleAnswer([2]string{"A", "ok"}, [2]string{"B", "ok"})
			rules.Store(&none)
			b.wait()
		})
	}
}

func TestDashboardRealServers(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a", "b"}})
	rulesOnly := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: Rule, expr: up, labels: {level: low}", "alert: Waits, expr: up, for: 1h")})
	routing := filepath.Join(t.TempDir(), "am.yml")
	if err := os.WriteFile(routing, []byte("route: {receiver: ops}\nreceivers: [{name: ops}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(socketDir(t), "b.sock")
	logs := &safeBuffer{}
	defer runUntil(t, logs, "--alertmanager-config", routing, "--listen", "", "--socket", socket)()
	request, err := http.NewRequestWithContext(t.Context(), "POST", "http://localhost/api/v2/alerts", strings.NewReader(`[{"labels":{"alertname":"Sent"},"generatorURL":"http://source/"}]`))
	if err != nil {
		t.Fatal(err)
	}
	response, err := overSocket(socket).Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	b := startBoard(t, `servers: [{name: rules, url: "`+rulesOnly.url+`"}, {name: socket, url: "unix://`+socket+`"}]`)
	b.wait("Rule firing low: rules=firing", "Rule firing low: rules=firing", "Sent firing: socket=firing")
	page := b.page()
	if page.Servers[0].Version != "bealerted v1.2.3" || !strings.HasPrefix(page.Servers[1].Version, "bealerted ") {
		t.Errorf("servers = %+v", page.Servers)
	}
	if sent := page.Alerts[2]; sent.Link != "http://source/" || !slices.Equal(sent.Servers[0].Receivers, []string{"ops"}) {
		t.Errorf("sent = %+v", sent)
	}
}

// The instances of a cluster have the same alerts: one that stops changes nothing.
func TestDashboardCluster(t *testing.T) {
	groups := "[" + fakeGroup("ops", fakeAlert(`{"alertname":"A"}`, "2026-01-01T10:00:00Z", free)) + "]"
	first, second := newFakeServer(t, groups), newFakeServer(t, groups)
	first.login = "Bearer hidden-token"
	second.login = first.login
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("hidden-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := startBoard(t, `servers: [{name: ha, urls: ["`+first.URL+`/prefix", "`+second.URL+`/prefix"], bearer_token_file: "`+file+`"}]`)
	b.wait("A firing: ha=firing")
	if second.asked.Load() != 0 {
		t.Error("the second instance is asked while the first one answers")
	}
	first.status.Store(503)
	waitFor(t, "the second instance", func() bool { return second.asked.Load() > 1 })
	if got := b.states(); got != "ha=up" {
		t.Errorf("states = %s", got)
	}
	second.status.Store(503)
	b.wait("A firing outdated: ha=firing")
	if e := b.page().Servers[0].Error; !strings.Contains(e, "address 1: ") || !strings.Contains(e, "address 2: ") {
		t.Errorf("error = %s", e)
	}
	if err := os.WriteFile(file, []byte("wrong-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a refused token", func() bool { return strings.Contains(b.page().Servers[0].Error, "refuses the password") })
	_, body := b.ask("GET", "/api/ba-dashboard/v1/alerts")
	if text := body + b.logs.String(); strings.Contains(text, "-token") || strings.Contains(text, "/prefix") {
		t.Errorf("a secret is shown: %s", text)
	}
}

// A view gives its alerts, muted or not, and hides none from the page.
func TestDashboardViews(t *testing.T) {
	paris := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(`{"alertname":"Disk","team":"db","severity":"page"}`, "2026-01-01T10:00:00Z", free),
		fakeAlert(`{"alertname":"Slow","team":"db","level":"low"}`, "2026-01-01T09:00:00Z", free),
		fakeAlert(`{"alertname":"Odd","team":"dba"}`, "2026-01-01T08:00:00Z", free))+"]")
	lyon := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Lyon","team":"web","level":"high"}`, "2026-01-01T10:00:00Z", free))+"]")
	servers := `servers: [{name: paris, url: "` + paris.URL + `/prefix"}, {name: lyon, url: "` + lyon.URL + `/prefix"}]` + "\ngroup_by: [team]\n"
	b := startBoard(t, servers+`views:
  - {name: db, title: Databases, matchers: [team="db"], group_by: [alertname, host]}
  - {name: serious, min_level: high}
  - {name: lyon, servers: [lyon], group_by: []}
  - {name: regexp, matchers: ['team=~"db|we"', 'alertname!="Slow"']}
  - {name: missing, matchers: ['level=""', 'severity=""']}
  - {name: nothing, matchers: [team=x]}
`)
	views := func() string {
		page := b.page()
		var lines []string
		for _, v := range page.Views {
			var names []string
			for _, i := range v.Alerts {
				names = append(names, page.Alerts[i].Labels["alertname"])
			}
			lines = append(lines, fmt.Sprintf("%s|%s|%s|%s|%s|%s: %s", v.Name, v.Title, v.Matchers, v.MinLevel, strings.Join(v.Servers, ","), strings.Join(v.GroupBy, ","), strings.Join(names, ",")))
		}
		return strings.Join(lines, "\n")
	}
	want := `db|Databases|{team="db"}|||alertname,host: Disk,Slow
serious|serious||high||team: Disk,Lyon
lyon|lyon|||lyon|: Lyon
regexp|regexp|{team=~"db|we",alertname!="Slow"}|||team: Disk
missing|missing|{level="",severity=""}|||team: Odd
nothing|nothing|{team="x"}|||team: `
	waitFor(t, "the alerts", func() bool { return len(b.page().Alerts) == 4 })
	if got := views(); got != want {
		t.Errorf("views:\n%s\nwant\n%s", got, want)
	}
	// An outage keeps the alerts in their views.
	paris.status.Store(500)
	waitFor(t, "the outage", func() bool { return b.page().Alerts[0].Outdated })
	if got := views(); got != want {
		t.Errorf("during an outage:\n%s", got)
	}
	// A reload changes the views at once, without an answer of the server.
	b.configure(servers + "views: [{name: web, matchers: [team=web]}]\n")
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new views", func() bool { return views() == `web|web|{team="web"}|||team: Lyon` })
	b.configure(servers)
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "no view", func() bool { return views() == "" })
	if _, body := b.ask("GET", "/api/ba-dashboard/v1/alerts"); !strings.Contains(body, `"views":[]`) {
		t.Errorf("without views: %s", body)
	}
}

func TestDashboardReload(t *testing.T) {
	paris := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Paris"}`, "2026-01-01T10:00:00Z", free))+"]")
	lyon := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Lyon"}`, "2026-01-01T09:00:00Z", free))+"]")
	one := `servers: [{name: paris, url: "` + paris.URL + `/prefix"}`
	b := startBoard(t, one+"]")
	b.wait("Paris firing: paris=firing")
	paris.status.Store(500)
	b.wait("Paris firing outdated: paris=firing")
	hup := func(want string) {
		t.Helper()
		before := strings.Count(b.logs.String(), want)
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		waitFor(t, want, func() bool { return strings.Count(b.logs.String(), want) > before })
	}
	// What is known of paris remains, although it does not answer.
	b.configure(one + `, {name: lyon, url: "` + lyon.URL + `/prefix"}]`)
	hup("configuration reloaded")
	b.wait("Paris firing outdated: paris=firing", "Lyon firing: lyon=firing")
	metric := func(line string) bool {
		_, body := b.ask("GET", "/metrics")
		return strings.Contains(body, "\n"+line+"\n")
	}
	for _, line := range []string{
		`ba_dashboard_server_up{server="paris"} 0`, `ba_dashboard_server_up{server="lyon"} 1`, `ba_dashboard_server_alerts{server="lyon"} 1`,
		"ba_dashboard_config_last_reload_successful 1",
	} {
		if !metric(line) {
			t.Errorf("no metric %s", line)
		}
	}
	b.configure(one + ", {name: x}]")
	hup("reload failed")
	if !metric("ba_dashboard_config_last_reload_successful 0") {
		t.Error("the metric does not tell that the reload failed")
	}
	b.configure(one+"]", `, socket: "/tmp/x.sock"`)
	hup("a restart is needed to change web.socket")
	b.wait("Paris firing outdated: paris=firing", "Lyon firing: lyon=firing")
	b.configure(one + "]")
	hup("configuration reloaded")
	b.wait("Paris firing outdated: paris=firing")
	asked := lyon.asked.Load()
	time.Sleep(1200 * time.Millisecond)
	if lyon.asked.Load() != asked {
		t.Error("a removed server is still asked")
	}
}

func TestDashboardWeb(t *testing.T) {
	server := newFakeServer(t, "[]")
	b := startBoard(t, `servers: [{name: a, url: "`+server.URL+`/prefix"}]`, `, allowed_hosts: [board.example.com], `+`basic_auth_users: {alex: "`+hashed(t, "hello")+`"}`)
	for path, want := range map[string]int{"/-/healthy": 200, "/-/ready": 200, "/": 401, "/ba-dashboard/": 401, "/api/ba-dashboard/v1/alerts": 401, "/metrics": 401} {
		if response, _ := b.ask("GET", path); response.StatusCode != want {
			t.Errorf("%s without a password: status %d", path, response.StatusCode)
		}
	}
	b.user, b.passwd = "alex", "hello"
	waitFor(t, "the first answer", func() bool { return b.states() == "a=up" })
	response, body := b.ask("GET", "/")
	if response.StatusCode != 200 || !strings.Contains(body, "<title>ba-dashboard</title>") || response.Request.URL.Path != dashboard.Path {
		t.Errorf("page: status %d at %s", response.StatusCode, response.Request.URL)
	}
	const api = "/api/ba-dashboard/v1/alerts"
	response, _ = b.ask("GET", api)
	if again, body := b.ask("GET", api, "If-None-Match", response.Header.Get("ETag")); again.StatusCode != http.StatusNotModified || body != "" {
		t.Errorf("same content: status %d", again.StatusCode)
	}
	for host, want := range map[string]int{"board.example.com": 200, "BOARD.example.com:80": 200, "evil.example.com": 403} {
		if response, _ := b.ask("GET", api, "Host", host); response.StatusCode != want {
			t.Errorf("%s: status %d", host, response.StatusCode)
		}
	}
	// It only reads.
	for _, method := range []string{"POST", "PUT", "DELETE"} {
		if response, _ := b.ask(method, api); response.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s: status %d", method, response.StatusCode)
		}
	}
	if response, _ := b.ask("GET", "/other"); response.StatusCode != 404 {
		t.Errorf("other: status %d", response.StatusCode)
	}
	// All the files that the page needs.
	quoted := regexp.MustCompile(`(?:src|href|from|import)[ =(]*["'](?:\./)?([\w.-]+\.\w+)["']`)
	seen := map[string]bool{}
	for todo := []string{""}; len(todo) > 0; todo = todo[1:] {
		if seen[todo[0]] {
			continue
		}
		seen[todo[0]] = true
		response, body := b.ask("GET", dashboard.Path+todo[0])
		if response.StatusCode != 200 || strings.Contains(body, "innerHTML") || !strings.Contains(response.Header.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%q: status %d, %v", todo[0], response.StatusCode, response.Header)
		}
		for _, found := range quoted.FindAllStringSubmatch(body, -1) {
			todo = append(todo, found[1])
		}
	}
	if len(seen) != 21 {
		t.Errorf("files = %v", seen)
	}
}

func TestDashboardCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "board.yml")
	check := func(content string) (code int, stdout, stderr string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, stdout = baDashboard(t.Context(), logs, "check", "--config", path)
		return code, stdout, logs.String()
	}
	valid := `
servers:
  - {name: a, url: "http://a:8880"}
  - {name: b, urls: ["https://b1:8880/x", "unix:///run/b.sock"], external_url: "https://b.example.com", basic_auth: {username: u, password: hidden}, tls: {insecure_skip_verify: true}, timeout: 5s, headers: ["X-A: b"]}
  - {name: c, url: "http://c", bearer_token_file: token}
`
	if code, stdout, stderr := check(valid); code != 0 || stdout != path+": valid, servers: 3, HTTPS: false, users: 0\n" || stderr != "" {
		t.Errorf("code %d: %s%s", code, stdout, stderr)
	}
	c, err := dashboard.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if *c.Web.Listen != "localhost:8881" || c.Refresh != 15*time.Second || !slices.Equal(c.GroupBy, []string{"alertname"}) ||
		c.Servers[0].Connection.Timeout != 10*time.Second || c.Servers[1].Connection.Timeout != 5*time.Second || c.Servers[2].Connection.BearerTokenFile != filepath.Join(dir, "token") {
		t.Errorf("configuration = %+v", c)
	}
	if addresses := c.Servers[1].Addresses; len(addresses) != 2 || *addresses[1] != (url.URL{Scheme: "unix", Path: "/run/b.sock"}) {
		t.Errorf("addresses = %v", addresses)
	}
	if code, _, stderr := check(valid + "group_by: []\n"); code != 0 {
		t.Errorf("one card for all: code %d: %s", code, stderr)
	} else if c, err := dashboard.Load(path); err != nil || len(c.GroupBy) != 0 {
		t.Errorf("group_by = %v, %v", c.GroupBy, err)
	}

	if code, stdout, stderr := check(valid + "views: [{name: a}, {name: b-1, servers: [b]}]\n"); code != 0 || !strings.Contains(stdout, "servers: 3, views: 2,") {
		t.Errorf("views: code %d: %s%s", code, stdout, stderr)
	}

	one := "servers: [{name: a, url: 'http://a'}]\n"
	if code, _, stderr := check(one + "read_only: true\nactions: [{name: b, url: 'http://b'}]"); code != 0 { // They are only shown.
		t.Errorf("read-only: code %d: %s", code, stderr)
	}
	for content, want := range map[string]string{
		"":                                "the configuration is empty",
		"servers: []":                     "servers must have at least one server",
		"group_by: [a]\n---\nservers: []": "single YAML document",
		"servers: [{url: 'http://a'}]":    "1:11: name is required",
		"servers: [{name: a}]":            `server "a": url is required`,
		"servers: [{name: a, urls: []}]":  "urls must have at least one address",
		"servers: [{name: a, url: 'http://a', urls: ['http://b']}]":                   "urls cannot be used with url",
		"servers: [{name: a, url: 'http://u:hidden@a'}]":                              "the url must not hold credentials, use basic_auth",
		"servers: [{name: a, urls: ['http://a', 'ftp://hidden']}]":                    "invalid urls, want http://host:port",
		"servers: [{name: a, url: 'unix://run/hidden'}]":                              "want the path of a Unix socket",
		"servers: [{name: a, url: 'http://a', external_url: 'javascript:hidden'}]":    "invalid external_url",
		"servers: [{name: a, url: 'http://a', tls: {ca_file: x}}]":                    "tls requires an https url",
		"servers: [{name: a, url: 'https://a', tls: {ca_file: missing}}]":             `server "a": open ` + filepath.Join(dir, "missing"),
		"servers: [{name: a, url: 'http://a'}, {name: a, url: 'http://b'}]":           `server "a" is defined twice`,
		"servers: [{name: a, url: 'http://a', bearer_token: hidden, basic_auth: {}}]": "basic_auth",
		"servers: [{name: a, url: 'http://a', color: red}]":                           `unknown field "color" in server`,
		"servers: [a]":                                         "server must be a mapping",
		one + "refresh_interval: 100ms":                        "refresh_interval must be at least 1s",
		one + "group_by: [a, a]":                               "group_by must have different names",
		one + "web: {listen: ''}":                              "web needs listen or socket",
		one + "web: {allowed_hosts: ['*']}":                    "invalid host",
		one + "web: {basic_auth_users: {alex: hidden}}":        "must be a bcrypt hash",
		one + "actions: a":                                     "actions must be a list",
		one + "actions: [{url: 'http://b'}]":                   "name is required",
		one + "actions: [{name: b}]":                           "url is required",
		one + "actions: [{name: b, url: 'http://hidden:x@b'}]": "must not hold credentials",
		one + "actions: [{name: b, url: 'http://b'}, {name: b, url: 'http://c'}]":                `ba-action "b" is defined twice`,
		one + "read_only: true\nactions: [{name: b, url: 'https://b', tls: {ca_file: missing}}]": `ba-action "b": open `,
		one + "actions: [{name: b, url: 'http://b'}]":                                            "actions needs accounts, or basic_auth_users in web",
		one + "incidents: a":                                                    "incidents must be a mapping",
		one + "incidents: {timeout: 1s}":                                        "url is required",
		one + "incidents: {url: 'http://hidden:x@b'}":                           "must not hold credentials",
		one + "incidents: {url: 'http://b', external_url: 'http://b?hidden=1'}": "invalid external_url",
		one + "incidents: {url: 'https://b', tls: {ca_file: missing}}":          "incidents: open ",
		one + "views: a":                                      "views must be a list",
		one + "views: [a]":                                    "view must be a mapping",
		one + "views: [{title: A}]":                           "name is required",
		one + "views: [{name: A b}]":                          `view "A b": invalid name`,
		one + "views: [{name: a}, {name: a}]":                 `view "a" is defined twice`,
		one + "views: [{name: a, matchers: ['team=~\"(\"']}]": `view "a": invalid matchers`,
		one + "views: [{name: a, min_level: x}]":              "invalid min_level, want critical, high, medium, low",
		one + "views: [{name: a, servers: [b]}]":              `view "a": unknown server "b"`,
		one + "views: [{name: a, group_by: [x, x]}]":          "group_by must have different names",
		one + "views: [{name: a, state: muted}]":              `unknown field "state" in view`,
		one + "rules: []":                                     `unknown field "rules"`,
	} {
		code, stdout, stderr := check(content)
		if code != 1 || stdout != "" || !strings.Contains(stderr, want) || strings.Contains(stderr, "hidden") {
			t.Errorf("%s: code %d, %s%s", content, code, stdout, stderr)
		}
	}
}

func TestDashboardCommandLine(t *testing.T) {
	logs := &safeBuffer{}
	if code, stdout := baDashboard(t.Context(), logs, "--version"); code != 0 || stdout != "ba-dashboard 1.2.3\n" {
		t.Errorf("version: code %d: %s", code, stdout)
	}
	for _, args := range [][]string{{}, {"other"}, {"run"}, {"check"}, {"run", "--config", "x", "y"}, {"run", "--other"}, {"check", "--config", "x", "--listen", ":0"}} {
		logs := &safeBuffer{}
		if code, _ := baDashboard(t.Context(), logs, args...); code != 2 || !strings.Contains(logs.String(), "Usage: ba-dashboard <command>") {
			t.Errorf("%q: code %d: %s", args, code, logs)
		}
	}
	for _, command := range []string{"run", "check"} {
		logs := &safeBuffer{}
		if code, _ := baDashboard(t.Context(), logs, command, "--config", filepath.Join(t.TempDir(), "missing.yml")); code != 1 || !strings.Contains(logs.String(), "missing.yml") {
			t.Errorf("%s: code %d: %s", command, code, logs)
		}
	}
}

// TestProgramListen gives the address on the command line, as the Helm chart does.
func TestProgramListen(t *testing.T) {
	address, other := freeAddress(t), freeAddress(t)
	config := filepath.Join(t.TempDir(), "board.yml")
	write := func(readOnly string) {
		if err := os.WriteFile(config, []byte("servers: [{name: paris, url: http://127.0.0.1:1}]\nread_only: "+readOnly+"\nweb: {listen: "+strconv.Quote(other)+"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("false")
	logs := &safeBuffer{}
	stop := runInBackground(func(ctx context.Context) {
		if code := dashboard.Run(ctx, []string{"run", "--config", config, "--listen", address}, "1.2.3", io.Discard, logs); code != 0 {
			t.Errorf("code %d: %s", code, logs)
		}
	})
	t.Cleanup(stop)
	b := &board{t: t, config: config, url: "http://" + address, logs: logs, client: &http.Client{Timeout: patience}}
	waitFor(t, "start", func() bool { return strings.Contains(logs.String(), "msg=started") })

	// The address of the configuration is not another address: it needs no restart.
	write("true")
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the new configuration", func() bool { return b.page().ReadOnly })
	if connection, err := net.DialTimeout("tcp", other, time.Second); err == nil {
		_ = connection.Close()
		t.Error("the address of the configuration is used")
	}

	logs = &safeBuffer{}
	if code := dashboard.Run(t.Context(), []string{"run", "--config", config, "--listen", "nothing"}, "1.2.3", io.Discard, logs); code != 1 || !strings.Contains(logs.String(), "nothing") {
		t.Errorf("wrong address: code %d: %s", code, logs)
	}
}

// post sends a change to the silences, and returns the status and the answer.
// post sends a body to the API of ba-dashboard, or to another address if it starts with a slash.
func (b *board) post(path, body string, headers ...string) (int, string) {
	b.t.Helper()
	if !strings.HasPrefix(path, "/") {
		path = "/api/ba-dashboard/v1/" + path
	}
	request, err := http.NewRequestWithContext(b.t.Context(), "POST", b.url+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	if b.user != "" {
		request.SetBasicAuth(b.user, b.passwd)
	}
	response, err := b.client.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return response.StatusCode, strings.TrimSpace(string(answer))
}

// silence sends a silence of the alerts named A to servers, and returns the results.
func (b *board) silence(comment string, targets ...watch.Target) []dashboard.ChangeResult {
	b.t.Helper()
	body, err := json.Marshal(dashboard.Change{
		Targets: targets, Matchers: []watch.Matcher{{Name: "alertname", Value: "A"}}, StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour), CreatedBy: "alex", Comment: comment,
	})
	if err != nil {
		b.t.Fatal(err)
	}
	status, answer := b.post("silences", string(body))
	return b.results(status, answer)
}

func (b *board) results(status int, answer string) (results []dashboard.ChangeResult) {
	b.t.Helper()
	if err := json.Unmarshal([]byte(answer), &results); err != nil || status != 200 {
		b.t.Fatalf("status %d, %v: %s", status, err, answer)
	}
	return results
}

func (b *board) end(targets ...watch.Target) []dashboard.ChangeResult {
	b.t.Helper()
	body, err := json.Marshal(dashboard.Change{Targets: targets, CreatedBy: "sam"})
	if err != nil {
		b.t.Fatal(err)
	}
	return b.results(b.post("silences/end", string(body)))
}

func TestDashboardSilences(t *testing.T) {
	paris, lyon := startReceiver(t), startReceiver(t)
	for _, r := range []*running{paris, lyon} {
		if status, body := r.send("POST", "/api/v2/alerts", `[{"labels":{"alertname":"A"},"startsAt":"2026-01-01T00:00:00Z"}]`); status != 200 {
			t.Fatalf("status %d: %s", status, body)
		}
	}
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	rules := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: B, expr: up")})
	b := startBoard(t, `servers: [{name: paris, url: "`+paris.url+`"}, {name: lyon, url: "`+lyon.url+`"}, {name: rules, url: "`+rules.url+`"}, {name: gone, url: "http://127.0.0.1:1"}]`)
	b.wait("B firing: rules=firing", "A firing: paris=firing lyon=firing")
	if s := b.page().Servers; !s[0].CanSilence || !s[1].CanSilence || s[2].CanSilence {
		t.Errorf("servers = %+v", s)
	}

	// Each server gives its result. The page has it at once, without a wait.
	results := b.silence("one", watch.Target{Server: "paris"}, watch.Target{Server: "lyon"}, watch.Target{Server: "rules"}, watch.Target{Server: "gone"})
	if results[0].Error != "" || results[1].Error != "" || results[0].ID == "" || !strings.Contains(results[2].Error, "only evaluates rules") || !strings.Contains(results[3].Error, "refused") {
		t.Fatalf("results = %+v", results)
	}
	page := b.page()
	if got := summary(page); got != "B firing: rules=firing\nA silenced: paris=silenced lyon=silenced" {
		t.Errorf("alerts = %s", got)
	}
	targets := []watch.Target{results[0].Target, results[1].Target}
	if len(page.Silences) != 1 || !slices.Equal(page.Silences[0].Targets, targets) || page.Silences[0].CreatedBy != "alex" || page.Silences[0].State != "active" {
		t.Fatalf("silences = %+v", page.Silences)
	}

	// A new comment does not change the identifiers.
	if results := b.silence("two", targets...); results[0].Error+results[1].Error != "" {
		t.Errorf("results = %+v", results)
	}
	if page := b.page(); len(page.Silences) != 1 || page.Silences[0].Comment != "two" || len(page.Silences[0].Targets) != 2 {
		t.Errorf("silences = %+v", page.Silences)
	}
	targets = b.page().Silences[0].Targets
	if results := b.end(targets[1]); results[0].Error != "" {
		t.Errorf("results = %+v", results)
	}
	if page := b.page(); len(page.Silences) != 1 || !slices.Equal(page.Silences[0].Targets, targets[:1]) || page.Alerts[1].State != "firing" {
		t.Errorf("page = %+v", page)
	}
	unknown := watch.Target{Server: "paris", ID: "00000000-0000-0000-0000-000000000000"}
	if results := b.end(unknown); results[0].Error != "this silence no longer exists" {
		t.Errorf("results = %+v", results)
	}
	if results := b.silence("x", unknown); results[0].Error != "this silence no longer exists" {
		t.Errorf("results = %+v", results)
	}
	if logs := b.logs.String(); !strings.Contains(logs, `msg="silence set" server=paris`) || !strings.Contains(logs, `msg="silence ended" server=lyon`) || !strings.Contains(logs, "by=sam") {
		t.Errorf("logs = %s", logs)
	}

	const times = `"startsAt":"2030-01-01T00:00:00Z","endsAt":"2030-01-02T00:00:00Z"`
	for body, want := range map[string]string{
		`{`:                                "invalid request",
		`{"targets":[]}`:                   "choose at least one server",
		`{"targets":[{"server":"other"}]}`: `unknown server \"other\"`,
		`{"targets":[{"server":"paris"},{"server":"paris"}]}`:                                                                               "given twice",
		`{"targets":[{"server":"paris"}],"createdBy":"a","comment":"b",` + times + `}`:                                                      "at least one label",
		`{"targets":[{"server":"paris"}],"createdBy":" ","comment":"b","matchers":[{"name":"a","value":"b"}],` + times + `}`:                "an author and a comment",
		`{"targets":[{"server":"paris"}],"createdBy":"a","comment":"b","matchers":[{"name":"a","value":"(","isRegex":true}],` + times + `}`: "matchers[0]",
	} {
		if status, answer := b.post("silences", body); !strings.Contains(answer, want) || status != 200 && status != 400 {
			t.Errorf("%s: status %d: %s", body, status, answer)
		}
	}
	// A page of another site cannot do it.
	if status, answer := b.post("silences/end", `{}`, "Sec-Fetch-Site", "cross-site"); status != http.StatusForbidden {
		t.Errorf("another site: status %d: %s", status, answer)
	}
	if n := len(b.page().Silences); n != 1 {
		t.Errorf("%d silences", n)
	}

	config, err := os.ReadFile(b.config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b.config, append(config, []byte("\nread_only: true\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "read-only", func() bool { return b.page().ReadOnly })
	for _, path := range []string{"silences", "silences/end"} {
		if status, answer := b.post(path, `{"targets":[{"server":"paris"}]}`); status != http.StatusForbidden || !strings.Contains(answer, "read-only") {
			t.Errorf("%s: status %d: %s", path, status, answer)
		}
	}
}

// With passwords, nobody can use the name of someone else.
func TestDashboardAuthor(t *testing.T) {
	r := startReceiver(t)
	servers := `servers: [{name: a, url: "` + r.url + `"}]`
	b := startBoard(t, servers, `, basic_auth_users: {robin: "`+hashed(t, "hello")+`"}`)
	b.user, b.passwd = "robin", "hello"
	waitFor(t, "the first answer", func() bool { return b.states() == "a=up" })
	if results := b.silence("x", watch.Target{Server: "a"}); results[0].Error != "" {
		t.Fatalf("results = %+v", results)
	}
	if s := b.page().Silences; len(s) != 1 || s[0].CreatedBy != "robin" {
		t.Errorf("silences = %+v", s)
	}
	if _, body := b.ask("GET", "/api/ba-dashboard/v1/session"); strings.TrimSpace(body) != `{"accounts":false,"canEdit":true,"user":"robin","audit":true}` {
		t.Errorf("session = %s", body)
	}
	// Without passwords, a name that a client sends means nothing.
	open := startBoard(t, servers)
	open.user, open.passwd = "robin", "x"
	if _, body := open.ask("GET", "/api/ba-dashboard/v1/session"); strings.TrimSpace(body) != `{"accounts":false,"canEdit":true,"user":"","audit":true}` {
		t.Errorf("session = %s", body)
	}
}

// A silence is only sent to another instance if the first one could not have received it.
func TestDashboardSilenceCluster(t *testing.T) {
	r := startReceiver(t)
	var sent atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method == "POST" {
			// In both cases, nobody knows whether the silence is created.
			if sent.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_, _ = io.Copy(io.Discard, request.Body)
			connection, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = connection.(*net.TCPConn).SetLinger(0) // The connection is reset.
			_ = connection.Close()
			return
		}
		status, body := r.request(request.Method, request.URL.RequestURI())
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(proxy.Close)
	b := startBoard(t, `servers: [{name: a, urls: ["`+proxy.URL+`", "`+r.url+`"]}]`)
	waitFor(t, "the first answer", func() bool { return b.states() == "a=up" })
	if results := b.silence("x", watch.Target{Server: "a"}); !strings.Contains(results[0].Error, "502") || sent.Load() != 1 || len(b.page().Silences) != 0 {
		t.Errorf("results = %+v, sent %d times", results, sent.Load())
	}
	if results := b.silence("x", watch.Target{Server: "a"}); !strings.Contains(results[0].Error, "reset") || sent.Load() != 2 || len(b.page().Silences) != 0 {
		t.Errorf("results = %+v, sent %d times", results, sent.Load())
	}
	proxy.Close()
	if results := b.silence("x", watch.Target{Server: "a"}); results[0].Error != "" {
		t.Errorf("results = %+v", results)
	}
	if s := b.page().Silences; len(s) != 1 || s[0].Targets[0].Server != "a" {
		t.Errorf("silences = %+v", s)
	}
}

func TestDashboardPendingSilences(t *testing.T) {
	a, b, c := newFakeServer(t, "[]"), newFakeServer(t, "[]"), newFakeServer(t, "[]")
	first := `[{"id":"one","startsAt":"2035-01-01T10:00:00Z","endsAt":"2035-01-01T12:00:00Z","status":{"state":"pending"},"matchers":[{"name":"team","value":"db"}]}]`
	second := strings.Replace(first, "10:00", "11:00", 1)
	a.silences.Store(&first)
	b.silences.Store(&second)
	c.silences.Store(&first)
	board := startBoard(t, `servers: [{name: a, url: "`+a.URL+`/prefix"}, {name: b, url: "`+b.URL+`/prefix"}, {name: c, url: "`+c.URL+`/prefix"}]`)
	waitFor(t, "all servers", func() bool { return board.states() == "a=up b=up c=up" })
	got := board.page().Silences
	if len(got) != 2 || got[0].StartsAt.Equal(got[1].StartsAt) || len(got[0].Targets) != 2 || len(got[1].Targets) != 1 {
		t.Errorf("expected separate pending windows, got %d silences", len(got))
	}
}

// A server that only evaluates rules has no alert between its start and the first evaluation: nothing has ended.
func TestDashboardRulesRestart(t *testing.T) {
	var rules atomic.Pointer[string]
	set := func(health, other string, names ...string) {
		answer := ruleAnswer([2]string{"A", health}, [2]string{"B", other}, names...)
		rules.Store(&answer)
	}
	set("ok", "ok", "A", "B")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bealerted/v1/status":
			_, _ = io.WriteString(w, `{"notifications":false}`)
		case "/api/v1/rules":
			_, _ = io.WriteString(w, *rules.Load())
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	b := startBoard(t, `servers: [{name: app, url: "`+server.URL+`"}]`)
	b.wait("A firing: app=firing", "B firing: app=firing")
	set("unknown", "unknown")
	time.Sleep(2500 * time.Millisecond) // More than two reads.
	b.wait("A firing: app=firing", "B firing: app=firing")
	set("ok", "err") // One of them never works: it hides nothing about the other.
	b.wait("B firing: app=firing")
	set("ok", "ok")
	b.wait()
}

// ruleAnswer is the answer of /api/v1/rules for two rules, each with its name and health, and those that fire.
func ruleAnswer(one, other [2]string, firing ...string) string {
	list := make([]string, 2)
	for i, rule := range [][2]string{one, other} {
		alerts := ""
		if slices.Contains(firing, rule[0]) {
			alerts = `{"labels":{"alertname":"` + rule[0] + `","alertgroup":"g"},"annotations":{},"state":"firing","activeAt":"2026-01-01T10:00:00Z","value":"1"}`
		}
		list[i] = `{"name":"` + rule[0] + `","health":"` + rule[1] + `","alerts":[` + alerts + `]}`
	}
	return `{"status":"success","data":{"groups":[{"name":"g","rules":[` + strings.Join(list, ",") + `]}]}}`
}

// The same server may restart between two requests of a read.
func TestDashboardRulesRestartDuringRead(t *testing.T) {
	var reads atomic.Int32 // Of the rules.
	before, after := ruleAnswer([2]string{"A", "ok"}, [2]string{"B", "ok"}, "A"), ruleAnswer([2]string{"A", "unknown"}, [2]string{"B", "unknown"})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bealerted/v1/status":
			_, _ = io.WriteString(w, `{"notifications":false}`)
		case "/api/v1/rules":
			if reads.Add(1) <= 2 {
				_, _ = io.WriteString(w, before)
				return
			}
			_, _ = io.WriteString(w, after)
		case "/api/v1/alerts":
			if reads.Load() >= 2 { // The restart is just after the second answer above.
				_, _ = io.WriteString(w, `{"data":{"alerts":[]}}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"alerts":[{"labels":{"alertname":"A","alertgroup":"g"},"annotations":{},"state":"firing","activeAt":"2026-01-01T10:00:00Z"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	b := startBoard(t, `servers: [{name: app, url: "`+server.URL+`"}]`)
	waitFor(t, "the restart", func() bool { return reads.Load() >= 4 })
	b.wait("A firing: app=firing")
}
