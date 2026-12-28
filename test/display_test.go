package test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/display"
)

func baDisplay(ctx context.Context, stderr io.Writer, args ...string) (code int, stdout string) {
	var out bytes.Buffer
	code = display.Run(ctx, args, "1.2.3", &out, stderr)
	return code, out.String()
}

func (b *board) view(name string) display.View {
	b.t.Helper()
	response, body := b.ask("GET", "/api/ba-display/v1/screens/"+name)
	var v display.View
	if err := json.Unmarshal([]byte(body), &v); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return v
}

// cards writes the cards of a screen, such as "Disk critical 2 (host: a) [paris]".
func cards(v display.View) []string {
	lines := []string{}
	for _, c := range v.Cards {
		line := fmt.Sprintf("%s %s %d", c.Name, c.Level, c.Alerts)
		for _, l := range c.Labels {
			line += " " + l.Name + "=" + l.Value
		}
		line += " " + strings.Join(c.Servers, ",")
		if c.Outdated {
			line += " outdated"
		}
		lines = append(lines, line)
	}
	return lines
}

func TestDisplayScreens(t *testing.T) {
	const at = "2026-01-01T10:00:00Z"
	paris := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(`{"alertname":"Disk","host":"a","team":"infra","severity":"page"}`, at, free),
		fakeAlert(`{"alertname":"Disk","host":"b","team":"infra","severity":"warning"}`, "2026-01-01T09:00:00Z", free),
		fakeAlert(`{"alertname":"Slow","team":"web","level":"low"}`, at, free),
		fakeAlert(`{"alertname":"Odd","team":"web"}`, at, free),
		fakeAlert(`{"alertname":"Quiet","team":"web","level":"high"}`, at, oneSilence),
	)+"]")
	// The same alert, muted there: only paris makes it fire.
	lyon := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Slow","team":"web","level":"low"}`, at, oneSilence))+"]")
	b := startProgram(t, display.Run, `servers: [{name: paris, url: "`+paris.URL+`/prefix"}, {name: lyon, url: "`+lyon.URL+`/prefix"}]
screens:
  - name: all
  - {name: infra, title: Infrastructure, matchers: ['team="infra"', 'host=~"a|b"'], group_by: [team, alertname], turn_pages: 10s, theme: light}
  - {name: serious, min_level: medium, group_by: []}
  - {name: hosts, group_by: [host]}
`)
	waitFor(t, "both answers", func() bool {
		return !slices.ContainsFunc(b.view("all").Servers, func(s display.Server) bool { return s.State != "up" })
	})
	for name, want := range map[string][]string{
		"all":     {"Disk critical 2 team=infra paris", "Slow low 1 team=web paris", "Odd  1 team=web paris"},
		"infra":   {"team: infra, Disk critical 2 paris"},
		"serious": {"All the alerts critical 2 alertname=Disk team=infra paris"},
		"hosts":   {"host: a critical 1 alertname=Disk team=infra paris", "host: b medium 1 alertname=Disk team=infra paris", "Other alerts low 2 team=web paris"},
	} {
		if got := cards(b.view(name)); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	v := b.view("all")
	if v.Alerts != 4 || v.Muted != 1 || v.Total != 3 || fmt.Sprint(v.Levels) != "map[critical:1 low:1 medium:1 none:1]" || v.Title != "Alerts" || v.Theme != "dark" || v.TurnPages != 0 || v.Version != "1.2.3" {
		t.Errorf("all = %+v", v)
	}
	if start := v.Cards[0].StartsAt; !start.Equal(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)) {
		t.Errorf("start = %s, want the one of the first alert", start)
	}
	if v := b.view("infra"); v.Title != "Infrastructure" || v.Theme != "light" || v.TurnPages != 10 {
		t.Errorf("infra = %+v", v)
	}
	// Without a name, the first one.
	if v := b.view(""); v.Name != "all" {
		t.Errorf("first screen = %q", v.Name)
	}

	// An outage never looks quiet, and does not tell the address to those who pass by.
	paris.status.Store(500)
	waitFor(t, "the outage", func() bool { return b.view("all").Servers[0].State == "down" })
	v = b.view("all")
	if got := cards(v); got[0] != "Disk critical 2 team=infra paris outdated" || v.Servers[0].Since.IsZero() {
		t.Errorf("outage: %q, %+v", got, v.Servers)
	}
	if _, body := b.ask("GET", "/api/ba-display/v1/screens/all"); strings.Contains(body, "127.0.0.1") || strings.Contains(body, "HTTP status") {
		t.Errorf("the screen shows the error: %s", body)
	}
}

func TestDisplayManyCards(t *testing.T) {
	alerts := make([]string, 600)
	for i := range alerts {
		alerts[i] = fakeAlert(fmt.Sprintf(`{"alertname":"A%d","level":"low"}`, i), "2026-01-01T10:00:00Z", free)
	}
	// Even after reaching the card limit, count repeated hidden groups and update visible ones.
	for _, name := range []string{"A0", "A99"} {
		alerts = append(alerts, fakeAlert(fmt.Sprintf(`{"alertname":"%s","level":"low","host":"other"}`, name), "2026-01-01T09:00:00Z", free))
	}
	server := newFakeServer(t, "["+fakeGroup("ops", alerts...)+"]")
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]`)
	waitFor(t, "the alerts", func() bool { return b.view("main").Alerts == 602 })
	if v := b.view("main"); len(v.Cards) != 500 || v.Total != 600 || v.Levels["low"] != 602 || v.Cards[0].Name != "A0" || v.Cards[0].Alerts != 2 {
		t.Errorf("%d cards of %d, levels %v", len(v.Cards), v.Total, v.Levels)
	}
}

func TestDisplayWeb(t *testing.T) {
	server := newFakeServer(t, "[]")
	one := `servers: [{name: a, url: "` + server.URL + `/prefix"}]` + "\n"
	protection := `, basic_auth_users: {alex: "` + hashed(t, "hello") + `"}`
	b := startProgram(t, display.Run, one+"screens: [{name: office}]", protection)
	for path, want := range map[string]int{"/-/healthy": 200, "/": 401, "/ba-display/office": 401, "/api/ba-display/v1/screens/office": 401, "/metrics": 401} {
		if response, _ := b.ask("GET", path); response.StatusCode != want {
			t.Errorf("%s without a password: status %d", path, response.StatusCode)
		}
	}
	b.user, b.passwd = "alex", "hello"
	for path, want := range map[string]int{
		"/": 200, "/ba-display": 200, "/ba-display/": 200, "/ba-display/office": 200, "/ba-display/screen.js": 200, "/ba-display/lib.js": 200,
		"/ba-display/style.css": 200, "/ba-display/display.css": 200, "/ba-display/logo.svg": 200, "/ba-display/gone": 404, "/ba-display/office/x": 404,
		"/api/ba-display/v1/screens/office": 200, "/api/ba-display/v1/screens/gone": 404,
	} {
		if response, _ := b.ask("GET", path); response.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, response.StatusCode, want)
		}
	}
	response, body := b.ask("GET", "/ba-display/office")
	if !strings.Contains(body, "<title>ba-display</title>") || !strings.Contains(response.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("page: %v\n%s", response.Header, body)
	}
	const api = "/api/ba-display/v1/screens/office"
	waitFor(t, "the first answer", func() bool { return b.view("office").Servers[0].State == "up" })
	response, _ = b.ask("GET", api)
	if again, body := b.ask("GET", api, "If-None-Match", response.Header.Get("ETag")); again.StatusCode != 304 || body != "" {
		t.Errorf("same content: status %d", again.StatusCode)
	}
	if response, _ := b.ask("POST", api); response.StatusCode != 405 {
		t.Errorf("it only reads: status %d", response.StatusCode)
	}
	if _, body := b.ask("GET", "/metrics"); !strings.Contains(body, "\nba_display_server_up{server=\"a\"} 1\n") || !strings.Contains(body, `ba_display_build_info{`) {
		t.Errorf("metrics: %s", body)
	}

	// A reload changes the screens.
	b.configure(one+"screens: [{name: lab, title: Lab}]", protection)
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the reload", func() bool { return strings.Contains(b.logs.String(), "configuration reloaded") })
	if response, _ := b.ask("GET", api); response.StatusCode != 404 {
		t.Errorf("removed screen: status %d", response.StatusCode)
	}
	if v := b.view("lab"); v.Title != "Lab" || v.Servers[0].State != "up" {
		t.Errorf("lab = %+v", v)
	}
}

func TestDisplayCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "display.yml")
	one := "servers: [{name: a, url: 'http://a'}]\n"
	for content, want := range map[string]string{
		one: "",
		one + "screens: [{name: a}, {name: b-2_c, min_level: low, turn_pages: 0, theme: light, group_by: [], matchers: ['a=\"b\", c!~\"d.*\"', '{e=\"f\"}']}]": "",
		"screens: [{name: a}]": "servers must have at least one server",
		one + "screens: []":    "screens must have at least one screen, or be left out",
		one + "widgets: [{name: a, theme: system, public: true, sites: ['https://a.example.com', 'http://*.b.example.com:8080']}]\nimages: [{name: a, label: 'A & B', ok_text: up, firing_text: down, min_level: high, public: true}]": "",
		one + "widgets: [{name: a}, {name: a}]":                          `widget "a" is defined twice`,
		one + "widgets: [{name: a, turn_pages: 10s}]":                    `unknown field "turn_pages" in widget`,
		one + "widgets: [{name: a, sites: ['https://a; script-src *']}]": `widget "a": invalid site`,
		one + "widgets: [{name: a, sites: ['*']}]":                       "invalid site",
		one + "widgets: [{name: a, sites: ['https://a/b']}]":             "invalid site",
		one + "images: [{label: a}]":                                     "name is required",
		one + "images: [{name: a.svg}]":                                  "invalid name",
		one + "images: [{name: a, title: b}]":                            `unknown field "title" in image`,
		one + "screens: a":                                               "screens must be a list",
		one + "screens: [a]":                                             "screen must be a mapping",
		one + "screens: [{title: a}]":                                    "2:11: name is required",
		one + "screens: [{name: a}, {name: a}]":                          `screen "a" is defined twice`,
		one + "screens: [{name: style.css}]":                             "invalid name, want lowercase letters",
		one + "screens: [{name: a/b}]":                                   "invalid name",
		one + "screens: [{name: a, min_level: page}]":                    `screen "a": invalid min_level, want critical, high, medium, low`,
		one + "screens: [{name: a, matchers: ['a']}]":                    "invalid matchers",
		one + "screens: [{name: a, matchers: ['a=~\"(\"']}]":             "invalid matchers",
		one + "screens: [{name: a, group_by: [b, b]}]":                   "group_by must have different names",
		one + "screens: [{name: a, turn_pages: 1s}]":                     "turn_pages must be at least 5s",
		one + "screens: [{name: a, turn_pages: -10s}]":                   "turn_pages",
		one + "screens: [{name: a, theme: blue}]":                        "invalid theme, want dark, light or system",
		one + "screens: [{name: a, color: red}]":                         `unknown field "color" in screen`,
		one + "incidents: {url: 'http://a'}\nstatus: {url: 'http://b', bearer_token: c}\nscreens: [{name: a, show: [products, incidents, maintenances], internal_details: true}, {name: b, show: []}]": "",
		one + "status: {url: 'http://b'}\nscreens: [{name: a, show: [products, incidents]}]":                                                                                                           `screen "a": show has incidents, but the configuration has no incidents`,
		one + "screens: [{name: a, show: [products]}]":                                      "show has products, but the configuration has no status",
		one + "status: {url: 'http://b'}\nscreens: [{name: a, show: [alerts]}]":             "invalid show, want incidents, maintenances or products",
		one + "status: {url: 'http://b'}\nscreens: [{name: a, show: [products, products]}]": "show has products twice",
		one + "status: {}":                                           "url is required",
		one + "incidents: {url: 'ftp://a'}":                          "invalid url",
		one + "incidents: {url: 'https://a', tls: {ca_file: /none}}": "incidents: ",
		one + "widgets: [{name: a, show: [products]}]":               `unknown field "show" in widget`,
		one + "screens: [{name: a}, {name: b}]\nrotations: [{name: c, screens: [{name: a, for: 5s}, {name: b}, {name: a}]}, {name: d, alert_level: none, screens: [{name: a}, {name: b}]}]": "",
		one + "rotations: [{name: c, screens: [{name: main}, {name: main}]}]":                                                             "",
		one + "screens: [{name: a}]\nrotations: [{name: c, screens: [{name: a}, {name: b}]}]":                                             `rotation "c": unknown screen "b"`,
		one + "screens: [{name: a}]\nrotations: [{name: c, screens: [{name: a}]}]":                                                        "screens must have at least two screens",
		one + "screens: [{name: a}]\nrotations: [{name: c}]":                                                                              "screens must have at least two screens",
		one + "screens: [{name: a}]\nrotations: [{name: c, screens: [a, a]}]":                                                             "must be a mapping",
		one + "screens: [{name: a}]\nrotations: [{name: c, screens: [{name: a}, {for: 5s}]}]":                                             "name is required",
		one + "screens: [{name: a}]\nrotations: [{name: a, screens: [{name: a}, {name: a}]}]":                                             "there is already a screen with this name",
		one + "screens: [{name: a}]\nrotations: [{name: c, screens: [{name: a}, {name: a}]}, {name: c, screens: [{name: a}, {name: a}]}]": "there is already a rotation with this name",
		one + "screens: [{name: a}]\nrotations: [{name: c, screens: [{name: a, for: 4s}, {name: a}]}]":                                    "for must be at least 5s",
		one + "screens: [{name: a}]\nrotations: [{name: c, alert_level: page, screens: [{name: a}, {name: a}]}]":                          "invalid alert_level, want critical, high, medium, low or none",
		one + "screens: [{name: a}]\nrotations: [{name: c.js, screens: [{name: a}, {name: a}]}]":                                          "invalid name",
		one + "screens: [{name: a}]\nrotations: [{name: c, min_level: low, screens: [{name: a}, {name: a}]}]":                             `unknown field "min_level" in rotation`,
		one + "widgets: [{name: w}]\nrotations: [{name: c, screens: [{name: w}, {name: w}]}]":                                             `unknown screen "w"`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up}]":                ``,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, title: V, query: 'up > 1', unit: '%', decimals: 0, graph: 1d, interval: 1m, datasource: m, thresholds: {critical: '< 1e3', low: '>=-5'}}]\nscreens: [{name: a, values: [v]}, {name: b, values: []}]": ``,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v}]":                                                                                                                                                                                                     `query is required`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{query: up}]":                                                                                                                                                                                                   `name is required`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up}, {name: v, query: up}]":                                                                                                                                                                    `value "v" is defined twice`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: 'up{'}]":                                                                                                                                                                                       `invalid query`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: 'up[5m]'}]":                                                                                                                                                                                    `invalid query`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, datasource: x}]":                                                                                                                                                                           `unknown data source "x"`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, unit: a very long text for a unit}]":                                                                                                                                                       `unit must have at most 20 characters`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, decimals: 7}]":                                                                                                                                                                             `decimals must be between 0 and 6`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, graph: 5m}]":                                                                                                                                                                               `graph must be between 10m and 31d`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, graph: 32d}]":                                                                                                                                                                              `graph must be between 10m and 31d`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, interval: 5s}]":                                                                                                                                                                            `interval must be at least refresh_interval`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, thresholds: {critical: 10}}]":                                                                                                                                                              `invalid critical, want a comparison with a number`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, thresholds: {high: '== 10'}}]":                                                                                                                                                             `invalid high, want a comparison with a number`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, thresholds: {low: '> NaN'}}]":                                                                                                                                                              `invalid low, want a comparison with a number`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up, thresholds: {warning: '> 1'}}]":                                                                                                                                                            `unknown field "warning"`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up}]\nscreens: [{name: a, values: [w]}]":                                                                                                                                                       `unknown value "w"`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up}]\nscreens: [{name: a, values: [v, v]}]":                                                                                                                                                    `values has v twice`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v0, query: up}, {name: v1, query: up}, {name: v2, query: up}, {name: v3, query: up}, {name: v4, query: up}, {name: v5, query: up}, {name: v6, query: up}, {name: v7, query: up}, {name: v8, query: up}]": `a screen shows at most 8 values, and the configuration has 9`,
		one + "datasources: [{name: m, type: prometheus, url: \"http://localhost:9090\"}]\nvalues: [{name: v, query: up}]\nwidgets: [{name: w, values: [v]}]":                                                                                                                                                       `unknown field "values"`,
		one + "values: [{name: v, query: up}]": "datasource is required",
		one + "web: {listen: ''}":              "web needs listen or socket",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, stdout := baDisplay(t.Context(), logs, "check", "--config", path)
		if want == "" {
			if code != 0 || !strings.HasPrefix(stdout, path+": valid, servers: 1, screens: ") {
				t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
			}
		} else if code != 1 || stdout != "" || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
		}
	}
	if code, stdout := baDisplay(t.Context(), io.Discard, "version"); code != 0 || stdout != "ba-display 1.2.3\n" {
		t.Errorf("version: code %d: %s", code, stdout)
	}
	logs := &safeBuffer{}
	if code, _ := baDisplay(t.Context(), logs); code != 2 || !strings.Contains(logs.String(), "Usage: ba-display <command>") {
		t.Errorf("no command: code %d: %s", code, logs)
	}
}

func TestDisplayWidgetsAndImages(t *testing.T) {
	const at = "2026-01-01T10:00:00Z"
	server := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(`{"alertname":"Disk","team":"infra","level":"critical"}`, at, free),
		fakeAlert(`{"alertname":"Disk","team":"infra","host":"b","level":"low"}`, at, free),
		fakeAlert(`{"alertname":"Slow","team":"web","level":"medium"}`, at, free),
		fakeAlert(`{"alertname":"Quiet","team":"lab","level":"high"}`, at, oneSilence),
	)+"]")
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]
widgets:
  - {name: open, title: Web, matchers: ['team="web"'], public: true, sites: ["https://wiki.example.com", "https://*.example.org"]}
  - {name: closed}
images:
  - {name: infra, matchers: ['team="infra"'], public: true}
  - {name: web, label: 'Web & "co"', matchers: ['team="web"'], firing_text: <down>, public: true}
  - {name: lab, matchers: ['team="lab"'], ok_text: works, public: true}
  - {name: closed}
`, `, basic_auth_users: {alex: "`+hashed(t, "hello")+`"}`)
	image := func(name string) string {
		t.Helper()
		response, body := b.ask("GET", "/ba-display/images/"+name+".svg")
		if response.StatusCode != 200 || response.Header.Get("Content-Type") != "image/svg+xml" || response.Header.Get("Cache-Control") != "no-cache" {
			t.Fatalf("%s: status %d, %v", name, response.StatusCode, response.Header)
		}
		var svg struct {
			Title string   `xml:"title"`
			Text  []string `xml:"g>text"`
			Rects []struct {
				Fill string `xml:"fill,attr"`
			} `xml:"g>rect"`
		}
		if err := xml.Unmarshal([]byte(body), &svg); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, body)
		}
		if strings.Join(svg.Text, ": ") != svg.Title {
			t.Errorf("title = %q, texts = %q", svg.Title, svg.Text)
		}
		return svg.Title + " " + svg.Rects[len(svg.Rects)-1].Fill
	}
	waitFor(t, "the alerts", func() bool { return image("infra") == "infra: 2 alerts #b3261e" })
	if got := image("web"); got != `Web & "co": <down> #8a5f00` {
		t.Errorf("web = %s", got)
	}
	if got := image("lab"); got != "lab: works #2e7d4f" { // Muted is not firing.
		t.Errorf("lab = %s", got)
	}

	// Only what is public needs no password, and there is no screen as none is declared.
	addresses := map[string][2]int{
		"/ba-display/widgets/open": {200, 200}, "/api/ba-display/v1/widgets/open": {200, 200}, "/ba-display/widgets/widget.js": {200, 200},
		"/ba-display/widgets/closed": {401, 200}, "/api/ba-display/v1/widgets/closed": {401, 200}, "/ba-display/images/closed.svg": {401, 200},
		"/ba-display/images/gone.svg": {401, 404}, "/ba-display/images/infra": {401, 404}, "/ba-display/widgets/gone": {401, 404},
		"/ba-display/": {401, 404}, "/ba-display/open": {401, 404}, "/metrics": {401, 200},
		"/api/ba-display/v1/screens/": {401, 404}, "/api/ba-display/v1/screens/open": {401, 404}, "/api/ba-display/v1/screens/main": {401, 404},
	}
	for i, user := range []string{"", "alex"} {
		b.user, b.passwd = user, "hello"
		for path, want := range addresses {
			if response, _ := b.ask("GET", path); response.StatusCode != want[i] {
				t.Errorf("%s for %q: status %d, want %d", path, user, response.StatusCode, want[i])
			}
		}
	}
	for path, want := range map[string]string{
		"/ba-display/widgets/open": "frame-ancestors https://wiki.example.com https://*.example.org", "/ba-display/widgets/closed": "frame-ancestors *",
		"/ba-display/widgets/widget.js": "frame-ancestors 'none'",
	} {
		if response, _ := b.ask("GET", path); !strings.HasSuffix(response.Header.Get("Content-Security-Policy"), want) {
			t.Errorf("%s: %v", path, response.Header)
		}
	}
	_, body := b.ask("GET", "/api/ba-display/v1/widgets/open")
	var v display.View
	if err := json.Unmarshal([]byte(body), &v); err != nil || len(v.Cards) != 1 || v.Cards[0].Name != "Slow" || v.Title != "Web" || v.Theme != "light" || strings.Contains(body, "Disk") {
		t.Errorf("widget = %s", body)
	}
	response, _ := b.ask("GET", "/ba-display/images/web.svg")
	if again, _ := b.ask("GET", "/ba-display/images/web.svg", "If-None-Match", response.Header.Get("ETag")); again.StatusCode != 304 {
		t.Errorf("same image: status %d", again.StatusCode)
	}

	// Nobody knows during an outage.
	server.status.Store(500)
	waitFor(t, "the outage", func() bool { return image("lab") == "lab: unknown #55615b" })
	if got := image("infra"); got != "infra: unknown #55615b" {
		t.Errorf("infra = %s", got)
	}
}
