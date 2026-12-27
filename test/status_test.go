package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/status"
)

func baStatus(ctx context.Context, stderr io.Writer, args ...string) (code int, stdout string) {
	var out bytes.Buffer
	code = status.Run(ctx, args, "1.2.3", &out, stderr)
	return code, out.String()
}

func (b *board) products() status.View {
	b.t.Helper()
	response, body := b.ask("GET", "/api/ba-status/v1/status")
	var v status.View
	if err := json.Unmarshal([]byte(body), &v); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return v
}

// productStates writes the products on a line, such as "degraded: shop=degraded blog=operational".
func (b *board) productStates() string {
	b.t.Helper()
	v := b.products()
	line := v.State + ":"
	for _, p := range v.Products {
		line += " " + p.Name + "=" + p.State
	}
	return line
}

func (b *board) waitStates(want string) {
	b.t.Helper()
	got := ""
	waitFor(b.t, want, func() bool { got = b.productStates(); return got == want })
}

func (b *board) reload() {
	b.t.Helper()
	before := strings.Count(b.logs.String(), "configuration reloaded")
	b.signal()
	waitFor(b.t, "the reload", func() bool { return strings.Count(b.logs.String(), "configuration reloaded") > before })
}

func (b *board) signal() {
	b.t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		b.t.Fatal(err)
	}
}

func (f *fakeServer) fire(alerts ...string) {
	groups := "[" + fakeGroup("ops", alerts...) + "]"
	f.groups.Store(&groups)
}

func before(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339Nano) }

func TestStatusProducts(t *testing.T) {
	const old = "2026-01-01T10:00:00Z"
	server := newFakeServer(t, "[]")
	b := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
products:
  - name: shop
    title: Online shop
    description: Orders
    unavailable:
      - matchers: [alertname="ShopDown", 'env=~"prod|eu"']
      - matchers: [alertname="Network"]
    degraded: [{matchers: [alertname="ShopSlow"]}]
  - {name: blog, delay: 0, degraded: [{matchers: [alertname="Network"]}]}
page: {title: Example}
`)
	b.waitStates("operational: shop=operational blog=operational")
	v := b.products()
	if v.Title != "Example" || v.Products[0].Title != "Online shop" || v.Products[0].Description != "Orders" || v.Products[1].Title != "blog" || !v.Products[0].Since.IsZero() {
		t.Errorf("view = %+v", v)
	}
	for _, c := range []struct {
		want   string
		alerts []string
	}{
		{"degraded: shop=degraded blog=operational", []string{fakeAlert(`{"alertname":"ShopSlow"}`, old, free)}},
		// All the matchers of a condition must match.
		{"operational: shop=operational blog=operational", []string{fakeAlert(`{"alertname":"ShopDown","env":"test"}`, old, free)}},
		{"unavailable: shop=unavailable blog=operational", []string{fakeAlert(`{"alertname":"ShopSlow"}`, old, free), fakeAlert(`{"alertname":"ShopDown","env":"eu"}`, old, free)}},
		{"unavailable: shop=unavailable blog=degraded", []string{fakeAlert(`{"alertname":"Network"}`, old, free)}},
		// The delay is 5 minutes by default.
		{"degraded: shop=operational blog=degraded", []string{fakeAlert(`{"alertname":"Network"}`, before(4*time.Minute), free)}},
		{"unavailable: shop=unavailable blog=degraded", []string{fakeAlert(`{"alertname":"Network"}`, before(6*time.Minute), free)}},
		{"operational: shop=operational blog=operational", nil},
		// A silence stops the notifications, not the problem.
		{"unavailable: shop=unavailable blog=degraded", []string{fakeAlert(`{"alertname":"Network"}`, old, oneSilence)}},
		{"degraded: shop=degraded blog=operational", []string{fakeAlert(`{"alertname":"ShopSlow"}`, old, byAnother)}},
		{"operational: shop=operational blog=operational", nil},
		{"degraded: shop=degraded blog=operational", []string{fakeAlert(`{"alertname":"ShopSlow"}`, old, byAnInteval)}},
	} {
		server.fire(c.alerts...)
		b.waitStates(c.want)
	}
	// The first alert that explains the state tells when it started.
	server.fire(fakeAlert(`{"alertname":"ShopSlow","n":"1"}`, "2026-01-02T10:00:00Z", free), fakeAlert(`{"alertname":"ShopSlow","n":"2"}`, "2026-01-01T09:00:00Z", free), fakeAlert(`{"alertname":"Other"}`, "2025-01-01T09:00:00Z", free))
	waitFor(t, "the start", func() bool {
		return b.products().Products[0].Since.Equal(time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC))
	})
	if logs := b.logs.String(); !strings.Contains(logs, `msg="the state of a product changes" product=shop before=operational after=unavailable cause="alert Network"`) {
		t.Errorf("logs: %s", logs)
	}
}

// The service cannot write next to its configuration.
func TestStateDirectory(t *testing.T) {
	for configuration, want := range map[string]string{
		"/etc/ba-status": "/var/lib/ba-status true", "/etc/ba-status/": "/var/lib/ba-status true", "/etc": "/etc false", "/etc/ba-incident": "/etc/ba-incident false", "x": "x false",
	} {
		if directory, service := program.StateDirectory("ba-status", configuration); fmt.Sprint(directory, " ", service) != want {
			t.Errorf("%s: %s %t, want %s", configuration, directory, service, want)
		}
	}
}

func TestStatusServerDelay(t *testing.T) {
	paris, lyon := newFakeServer(t, "[]"), newFakeServer(t, "[]")
	recent := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	paris.fire(fakeAlert(`{"a":"down"}`, recent.Format(time.RFC3339), free))
	lyon.fire(fakeAlert(`{"a":"down"}`, before(2*time.Hour), free))
	b := startProgram(t, status.Run, `servers: [{name: paris, url: "`+paris.URL+`/prefix"}, {name: lyon, url: "`+lyon.URL+`/prefix"}]
products:
  - {name: both, delay: 1h, unavailable: [{matchers: [a="down"]}]}
  - {name: paris, servers: [paris], delay: 1h, unavailable: [{matchers: [a="down"]}]}
  - {name: immediate, servers: [paris], delay: 0s, unavailable: [{matchers: [a="down"]}]}
`)
	waitFor(t, "both servers", func() bool {
		v := b.products().Products
		return v[0].State == "unavailable" && v[2].State == "unavailable"
	})
	v := b.products().Products
	if v[1].State != "operational" {
		t.Errorf("Paris after one minute: %s", v[1].State)
	}
	if !v[2].Since.Equal(recent) {
		t.Errorf("Paris unavailable since %s, want %s", v[2].Since, recent)
	}
}

func TestStatusDelay(t *testing.T) {
	server := newFakeServer(t, "[]")
	b := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
products: [{name: shop, delay: 4s, unavailable: [{matchers: [a="b"]}]}]
`)
	b.waitStates("operational: shop=operational")
	start := time.Now()
	server.fire(fakeAlert(`{"a":"b"}`, start.UTC().Format(time.RFC3339Nano), free))
	b.waitStates("unavailable: shop=unavailable")
	if after := time.Since(start); after < 4*time.Second {
		t.Errorf("the page changes after %s", after)
	}
	server.fire()
	b.waitStates("operational: shop=operational")
}

func TestStatusOutage(t *testing.T) {
	paris, lyon := newFakeServer(t, "[]"), newFakeServer(t, "[]")
	lyon.status.Store(500)
	config := func(delay string) string {
		return `servers: [{name: paris, url: "` + paris.URL + `/prefix"}, {name: lyon, url: "` + lyon.URL + `/prefix"}]
products:
  - {name: both, delay: ` + delay + `, unavailable: [{matchers: [a="down"]}]}
  - {name: paris, delay: ` + delay + `, servers: [paris], unavailable: [{matchers: [a="down"]}]}
`
	}
	b := startProgram(t, status.Run, config("1h"))
	// A server that never answered: nobody knows, whatever the delay.
	b.waitStates("unknown: both=unknown paris=operational")
	lyon.status.Store(200)
	b.waitStates("operational: both=operational paris=operational")

	// Each product only has the alerts of its servers.
	lyon.fire(fakeAlert(`{"a":"down"}`, "2026-01-01T10:00:00Z", free))
	b.waitStates("unavailable: both=unavailable paris=operational")

	// An outage does not mean that the alert is over.
	lyon.status.Store(500)
	waitFor(t, "the outage", func() bool { return strings.Contains(b.logs.String(), "its last alerts remain") })
	time.Sleep(1500 * time.Millisecond)
	if got := b.productStates(); got != "unavailable: both=unavailable paris=operational" {
		t.Errorf("during the outage: %s", got)
	}
	lyon.status.Store(200)
	lyon.fire()
	b.waitStates("operational: both=operational paris=operational")

	// A short outage changes nothing, a long one does.
	paris.status.Store(500)
	time.Sleep(2500 * time.Millisecond)
	if got := b.productStates(); got != "operational: both=operational paris=operational" {
		t.Errorf("after a short outage: %s", got)
	}
	b.configure(config("1s"))
	b.reload()
	b.waitStates("unknown: both=unknown paris=unknown")
	if v := b.products(); v.Products[0].Since.IsZero() {
		t.Error("the page does not tell since when the state is unknown")
	}

	// An alert that was too recent before the outage does not become older during it.
	paris.status.Store(200)
	paris.fire(fakeAlert(`{"a":"down"}`, before(0), free))
	b.configure(config("6s"))
	b.reload()
	waitFor(t, "the alert", func() bool {
		_, body := b.ask("GET", "/metrics")
		return strings.Contains(body, "ba_status_server_alerts{server=\"paris\"} 1\n")
	})
	paris.status.Store(500)
	for start := time.Now(); time.Since(start) < 9*time.Second && !strings.HasPrefix(b.productStates(), "unknown"); time.Sleep(100 * time.Millisecond) {
		if got := b.productStates(); strings.Contains(got, "unavailable") {
			t.Fatalf("nobody saw the alert for 6s: %s", got)
		}
	}
	b.waitStates("unknown: both=unknown paris=unknown")
}

func TestStatusPage(t *testing.T) {
	server := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"SecretName","host":"db-7"}`, "2026-01-01T10:00:00Z", free))+"]")
	config := func(page string) string {
		return `servers: [{name: hidden-server, url: "` + server.URL + `/prefix"}]
products:
  - {name: shop, title: "Shop <b>&", description: "<script>x</script>", degraded: [{matchers: [alertname="SecretName"]}]}
page:
  title: État des services
  language: fr
  texts: {degraded: Dégradé, some_degraded: "Certains <i>produits</i>", since: "depuis le {time} environ", outdated: "Pas à jour depuis {time}."}
` + page
	}
	protection := `, basic_auth_users: {alex: "` + hashed(t, "hello") + `"}`
	b := startProgram(t, status.Run, config(""), protection)
	b.waitStates("degraded: shop=degraded")
	response, page := b.ask("GET", "/ba-status/")
	for _, want := range []string{
		`<html lang="fr">`, "<title>État des services</title>", "<h2>Shop &lt;b&gt;&amp;</h2><p>&lt;script&gt;x&lt;/script&gt;</p>", "Certains &lt;i&gt;produits&lt;/i&gt;", "Dégradé",
		`depuis le <time datetime="2026-01-01T10:00:00Z">2026-01-01 10:00 UTC</time> environ`, "Pas à jour depuis <time></time>.",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page has no %q:\n%s", want, page)
		}
	}
	if h := response.Header; h.Get("Content-Type") != "text/html; charset=utf-8" || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") || h.Get("Cache-Control") != "no-cache" {
		t.Errorf("headers: %v", h)
	}

	// The customers never see what is behind.
	server.status.Store(500)
	waitFor(t, "the outage", func() bool { return strings.Contains(b.logs.String(), "does not answer") })
	_, page = b.ask("GET", "/ba-status/")
	_, view := b.ask("GET", "/api/ba-status/v1/status")
	for _, secret := range []string{"SecretName", "db-7", "hidden-server", "127.0.0.1", "status 500", "1.2.3"} {
		if strings.Contains(page+view, secret) {
			t.Errorf("the customers see %q", secret)
		}
	}

	addresses := map[string]int{
		"/": 200, "/ba-status": 200, "/ba-status/": 200, "/ba-status/status.css": 200, "/ba-status/status.js": 200, "/ba-status/logo.svg": 200, "/ba-status/gone": 404,
		"/api/ba-status/v1/status": 200, "/api/ba-status/v1/gone": 401, "/ba-status/team": 401, "/api/ba-status/v1/team": 401, "/-/healthy": 200, "/metrics": 401, "/other": 401,
	}
	check := func() {
		t.Helper()
		for path, want := range addresses {
			if response, _ := b.ask("GET", path); response.StatusCode != want {
				t.Errorf("%s: status %d, want %d", path, response.StatusCode, want)
			}
		}
	}
	check()
	if response, _ := b.ask("POST", "/api/ba-status/v1/status"); response.StatusCode != 405 {
		t.Errorf("it only reads: status %d", response.StatusCode)
	}
	for _, path := range []string{"/ba-status/", "/api/ba-status/v1/status"} {
		response, _ := b.ask("GET", path)
		if again, body := b.ask("GET", path, "If-None-Match", response.Header.Get("ETag")); again.StatusCode != 304 || body != "" {
			t.Errorf("%s: same content: status %d", path, again.StatusCode)
		}
	}

	b.configure(config("  public: false\n"), protection)
	b.reload()
	for path := range addresses {
		addresses[path] = 401
	}
	addresses["/-/healthy"] = 200
	check()
	b.user, b.passwd = "alex", "hello"
	b.waitStates("degraded: shop=degraded")
}

func TestStatusCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.yml")
	one := "servers: [{name: a, url: 'http://a'}]\n"
	products := one + "products: [{name: b, degraded: [{matchers: [c=d]}]}]\n"
	product := func(fields string) string {
		return one + "products: [{name: b, degraded: [{matchers: [c=d]}], " + fields + "}]"
	}
	for content, want := range map[string]string{
		products: "",
		products + "accounts: {users: [{name: a, password_hash: x}]}":                                                                   "password",
		products + "storage_path: [a]":                                                                                                  "storage_path",
		products + "page: {title: T, language: en-GB, texts: {unknown: '?'}, public: false}":                                            "",
		products + "page: {language: fr, texts: {unknown: '?'}}":                                                                        "texts still in English: 12",
		product("title: B, description: c, delay: 0, servers: [a], unavailable: [{matchers: ['{e=\"f\"}', g=~h]}, {matchers: [i!=j]}]"): "",
		products + "incidents: {url: 'http://b', history: 0, timeout: 5s, basic_auth: {username: a, password: b}}":                      "",
		products + "page: {language: fr}\nincidents: {url: 'http://b'}":                                                                 "texts still in English: 24",
		products + "page: {language: fr, feeds: false}\nincidents: {url: 'http://b'}":                                                   "texts still in English: 22",
		products + "page: {url: 'https://status.example.com/'}":                                                                         "",
		products + "page: {url: status.example.com}":                                                                                    "invalid url",
		products + "incidents: {}":                                                                                                      "url is required",
		products + "incidents: [a]":                                                                                                     "incidents must be a mapping",
		products + "incidents: {url: b}":                                                                                                "invalid url",
		products + "incidents: {url: 'http://b', history: 400d}":                                                                        "history must be from 0 to 365d",
		products + "incidents: {url: 'https://b', tls: {ca_file: gone}}":                                                                "incidents: ",
		one:                                       "products must have at least one product",
		one + "products: []":                      "products must have at least one product",
		"products: [{name: b}]":                   "servers must have at least one server",
		one + "products: b":                       "products must be a list",
		one + "products: [b]":                     "product must be a mapping",
		one + "products: [{name: b}]":             `product "b": unavailable, degraded or depends_on is required`,
		one + "products: [{title: b}]":            "name is required",
		product("color: red"):                     `unknown field "color" in product`,
		product("servers: [z]"):                   `product "b": unknown server "z"`,
		product("servers: []"):                    "servers must have at least one name",
		product("delay: -1s"):                     "delay",
		product("unavailable: [{matchers: []}]"):  "matchers must have at least one matcher",
		product("unavailable: [{}]"):              "matchers must have at least one matcher",
		product("unavailable: [{matchers: [a]}]"): "invalid matchers",
		product("unavailable: [a=b]"):             "unavailable must be a mapping",
		one + "products: [{name: B b, degraded: [{matchers: [c=d]}]}]":      "invalid name, want lowercase letters",
		products + "page: {language: 'fr\"'}":                               "invalid language",
		products + "page: {texts: {hello: a}}":                              `unknown field "hello" in texts`,
		products + "page: {texts: {degraded: ''}}":                          "degraded must not be empty",
		products + "page: {texts: {since: depuis}}":                         "since must have {time} once",
		products + "page: {texts: {degraded: 'a {time}'}}":                  "degraded has no time",
		products + "web: {listen: ''}":                                      "web needs listen or socket",
		one + "products: [&p {name: b, degraded: [{matchers: [c=d]}]}, *p]": `product "b" is defined twice`,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, stdout := baStatus(t.Context(), logs, "check", "--config", path)
		if valid := want == "" || strings.HasPrefix(want, "texts still"); valid {
			if code != 0 || !strings.HasPrefix(stdout, path+": valid, servers: 1, products: 1, "+want) || want == "" && strings.Contains(stdout, "English") {
				t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
			}
		} else if code != 1 || stdout != "" || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
		}
	}
	if code, stdout := baStatus(t.Context(), io.Discard, "version"); code != 0 || stdout != "ba-status 1.2.3\n" {
		t.Errorf("version: code %d: %s", code, stdout)
	}
	logs := &safeBuffer{}
	if code, _ := baStatus(t.Context(), logs); code != 2 || !strings.Contains(logs.String(), "Usage: ba-status <command>") {
		t.Errorf("no command: code %d: %s", code, logs)
	}
}
