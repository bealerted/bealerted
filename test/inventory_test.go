package test

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/inventory"
)

const inventoryAPI = "/api/ba-inventory/v1/"

// projects is a server that gives a text or a status for each path, with the query.
type projects struct {
	*httptest.Server
	mu       sync.Mutex
	answers  map[string]string
	requests []*http.Request
}

func newProjects(t *testing.T, answers map[string]string) *projects {
	t.Helper()
	p := &projects{answers: answers}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.mu.Lock()
		p.requests = append(p.requests, r)
		answer, exists := p.answers[r.URL.Path]
		if paged, ok := p.answers[r.URL.Path+"#"+r.URL.Query().Get("page")]; ok {
			answer, exists = paged, true
		}
		if after := r.URL.Query().Get("after"); after != "" {
			answer, exists = p.answers[r.URL.Path+"#"+after]
		} else if _, more := p.answers[r.URL.Path+"#a+b="]; more {
			w.Header().Set("Link", `<https://api.github.com/x?per_page=100&after=a%2Bb%3D>; rel="next"`)
		}
		p.mu.Unlock()
		if to, moved := strings.CutPrefix(answer, "to "); moved {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		if limit, closed := strings.CutPrefix(answer, "closed until "); closed {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", limit)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if code, err := strconv.Atoi(answer); err == nil && code >= 400 {
			w.WriteHeader(code)
			_, _ = io.WriteString(w, "secret-page")
			return
		}
		if !exists {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *projects) set(path, answer string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answers[path] = answer
}

// asked counts the requests to a path.
func (p *projects) asked(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.requests {
		if r.URL.Path == path {
			n++
		}
	}
	return n
}

func (b *board) inventory() map[string]inventory.Status {
	b.t.Helper()
	_, body := b.ask("GET", inventoryAPI+"services")
	var view inventory.View
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		b.t.Fatalf("%v: %s", err, body)
	}
	all := map[string]inventory.Status{}
	for _, s := range view.Services {
		all[s.Name] = s
	}
	return all
}

// inventoryLine writes a service on a line: "update minor: 1.2 < 1.3".
func inventoryLine(s inventory.Status) string {
	var running []string
	for _, one := range s.Running {
		text := one.Version
		if len(one.Instances) > 0 {
			text += "(" + strings.Join(one.Instances, " ") + ")"
		}
		running = append(running, text)
	}
	latest := "none"
	if s.Latest != nil {
		latest = s.Latest.Version
	}
	return strings.TrimSpace(s.State+" "+s.Size) + ": " + strings.Join(running, " ") + " < " + latest
}

// waitInventory waits until each service has been read once.
func (b *board) waitInventory(want map[string]string) {
	b.t.Helper()
	waitFor(b.t, "the versions", func() bool {
		for _, s := range b.inventory() {
			if s.RunningCheck.ReadAt.IsZero() && s.RunningCheck.Error == "" || s.LatestCheck != nil && s.LatestCheck.ReadAt.IsZero() && s.LatestCheck.Error == "" {
				return false
			}
		}
		return true
	})
	for name, s := range b.inventory() {
		if got := inventoryLine(s); got != want[name] {
			b.t.Errorf("%s: %s, want %s (%s, %+v, %+v)", name, got, want[name], s.Reason, s.RunningCheck, s.LatestCheck)
		}
	}
}

func TestInventoryCompare(t *testing.T) {
	answers, want := map[string]string{}, map[string]string{}
	server := newProjects(t, answers)
	config := "services:\n"
	for i, tt := range []struct{ running, latest, state string }{
		{"1.2.3", "v1.2.3", "current"},
		{"1.2", "1.2.0", "current"},
		{"1.2.3", "1.10.0", "update minor"},
		{"1.9.9", "1.10", "update minor"},
		{"v1.2.3", "2.0.0", "update major"},
		{"1.2.3", "1.2.4", "update patch"},
		{"2.0.0", "1.9.0", "current"}, // The project is behind: a version built by the team.
		{"2.0.0-rc.1", "2.0.0", "update patch"},
		{"2.0.0-beta.2", "2.0.0", "update patch"},
		{"17.4-1.pgdg13+1", "17.4", "current"},
		{"0.10.0-7-g7bb7932", "0.10.0", "current"},
		{"8.0.44-0ubuntu0.24.04.1", "8.0.45", "update patch"},
		{"go1.27.4", "go1.27.5", "update patch"},
		{"OpenSSH_9.9p1", "9.9p2", "update patch"},
		{"RELEASE.2025-09-07T16-13-09Z", "RELEASE.2025-10-15T17-29-55Z", "update minor"},
		{"RELEASE.2025-10-15T17-29-55Z", "RELEASE.2025-10-15T17-29-55Z", "current"},
		{"20261225123456789012345", "20261225123456789012346", "update major"},
		{"8.5.0", "curl-8_24_0", "update minor"},
		{"17.2", "REL_17_5", "update minor"},
		{"1.1.1k", "1.1.1w", "update patch"},
		{"1.1.1", "1.1.1a", "update patch"},
		{"3.13.0a1", "3.13.0", "update patch"},
		{"1:9.2p1-2", "9.9", "update minor"},
		{"8u392-b08", "8u402", "update minor"},
		{"128.5.0esr", "128.5.0", "current"},
		{"257 (257.9-1)", "257", "unknown"},
		{"7e3c1d2", "1.0", "unknown"}, // A commit.
		{"abc1234", "1.0", "unknown"},
		{"404 page not found", "1.0", "unknown"},
		{"Error 503", "1.0", "unknown"},
		{"latest", "1.0", "unknown"},
		{"Error: 42", "1.0", "unknown"},
	} {
		name := fmt.Sprintf("s%d", i)
		answers["/"+name+"/running"], answers["/"+name+"/latest"] = tt.running+"\n", tt.latest
		config += fmt.Sprintf("  - {name: %s, version: {url: %q}, latest: {url: %q}}\n", name, server.URL+"/"+name+"/running", server.URL+"/"+name+"/latest")
		want[name] = tt.state + ": " + tt.running + " < " + tt.latest
	}
	b := startProgram(t, inventory.Run, config)
	b.waitInventory(want)
	if reason := b.inventory()["s30"].Reason; reason != `"latest" cannot be compared` {
		t.Errorf("reason: %s", reason)
	}
}

func TestInventoryPages(t *testing.T) {
	server := newProjects(t, map[string]string{
		"/health": `{"build": {"version": "1.4.0"}, "number": 1.10, "list": [{"v": "1.0"}, {"v": "1.12"}, {"v": "2.0-rc1"}, {"v": null}]}`,
		"/page":   `<a href="app-1.3.0.tgz"> <a href="app-1.20.1.tgz"> <a href="other-9.0.tgz"> <a href="app-1.21.0-beta1.tgz">`,
		"/nodes":  `{"n1": {"v": "1.9.0"}, "n2": {"v": "1.2.0"}, "n3": {"v": "1.9.0"}, "n4": {"v": "v1.2"}}`,
		"/moved":  "to /health", "/elsewhere": "to http://127.0.0.2:1/", "/down": "500", "/html": "<html>\n<h1>Log in</h1>",
	})
	at := func(path, more string) string { return `{url: "` + server.URL + path + `"` + more + "}" }
	b := startProgram(t, inventory.Run, `services:
  - {name: json, version: `+at("/health", ", json: build.version")+`, latest: `+at("/health", `, json: "list.*.v"`)+`}
  - {name: number, version: `+at("/health", ", json: number")+`, latest: `+at("/health", ", json: list.0.v")+`}
  - {name: before, version: `+at("/health", ", json: build.version")+`, latest: `+at("/health", `, json: "list.*.v", prereleases: true`)+`}
  - {name: page, version: `+at("/page", `, pattern: 'app-[0-9.]+[0-9]'`)+`, latest: `+at("/page", `, pattern: 'app-(.*?)\.tgz'`)+`}
  - {name: nodes, version: `+at("/nodes", `, json: "*.v"`)+`, latest: `+at("/nodes", ", json: n1.v")+`}
  - {name: moved, title: Moved, link: "https://moved.example.com", labels: {team: web}, version: `+at("/moved", ", json: build.version")+`}
  - {name: elsewhere, version: `+at("/elsewhere", ", headers: ['X-Key: secret-key']")+`}
  - {name: down, version: `+at("/down?key=secret-query", "")+`}
  - {name: html, version: `+at("/html", "")+`}
  - {name: nothing, version: `+at("/health", ", json: build.gone")+`}
  - {name: notjson, version: `+at("/html", ", json: a")+`}
  - {name: nomatch, version: `+at("/html", ", pattern: 'v([0-9]+)'")+`}
`)
	b.waitInventory(map[string]string{
		"json": "update minor: 1.4.0 < 1.12", "number": "current: 1.10 < 1.0", "before": "update major: 1.4.0 < 2.0-rc1", "page": "update minor: app-1.3.0 app-1.20.1 app-1.21.0 < 1.20.1", "nodes": "update minor: 1.2.0 v1.2 1.9.0 < 1.9.0",
		"moved": "untracked: 1.4.0 < none", "elsewhere": "untracked:  < none", "down": "untracked:  < none", "html": "untracked:  < none",
		"nothing": "untracked:  < none", "notjson": "untracked:  < none", "nomatch": "untracked:  < none",
	})
	all := b.inventory()
	for name, want := range map[string]string{
		"elsewhere": "HTTP status 302 Found: the server redirects elsewhere, use the final address", "down": "HTTP status 500 Internal Server Error",
		"html": "the answer is not a version: json or pattern can tell where it is", "nothing": "the answer has no text at build.gone",
		"notjson": "the answer is not JSON", "nomatch": "nothing matches the pattern",
	} {
		if got := all[name].RunningCheck.Error; got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	if s := all["moved"]; s.Title != "Moved" || s.Link != "https://moved.example.com" || s.Labels["team"] != "web" || s.LatestCheck != nil {
		t.Errorf("moved: %+v", s)
	}
	_, body := b.ask("GET", inventoryAPI+"services")
	if strings.Contains(body+b.logs.String(), "secret-") {
		t.Errorf("a secret is shown: %s\n%s", body, b.logs)
	}
}

func TestInventoryGitHub(t *testing.T) {
	tags := make([]string, 100)
	for i := range tags {
		tags[i] = fmt.Sprintf(`{"name":"v1.%d.0"}`, i)
	}
	const releases = "/api/v3/repos/acme/%s/releases"
	server := newProjects(t, map[string]string{
		"/version": "1.0.0",
		fmt.Sprintf(releases, "app"): `[
			{"tag_name":"v3.0.0","draft":true},
			{"tag_name":"v2.9.0","prerelease":true},
			{"tag_name":"v2.0.9","html_url":"https://github.com/acme/app/releases/tag/v2.0.9","published_at":"2026-12-02T10:00:00Z"},
			{"tag_name":"v2.1.0","html_url":"https://github.com/acme/app/releases/tag/v2.1.0","published_at":"2026-12-01T10:00:00Z"},
			{"tag_name":"operator-7.0.0"}]`,
		fmt.Sprintf(releases, "tags"):  "[]",
		"/api/v3/repos/acme/tags/tags": "[" + strings.Join(tags, ",") + "]", "/api/v3/repos/acme/tags/tags#2": `[{"name":"v1.250.0"},{"name":"nightly"}]`,
		fmt.Sprintf(releases, "moved"): "to /api/v3/repositories/1", fmt.Sprintf(releases, "empty"): "[]", "/api/v3/repos/acme/empty/tags": "[]",
	})
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := func(name, latest string) string {
		return "  - {name: " + name + `, version: {url: "` + server.URL + `/version"}, latest: {` + latest + "}}\n"
	}
	github := `github: {url: "` + server.URL + `/api/v3", bearer_token_file: ` + token + "}\n"
	b := startProgram(t, inventory.Run, github+"services:\n"+
		service("app", `github: acme/app, pattern: '^v(.*)'`)+service("operator", `github: acme/app, pattern: '^operator-(.*)'`)+
		service("before", `github: acme/app, pattern: '^v(.*)', prereleases: true`)+service("branch", `github: acme/app, pattern: '^v2\.0\..*'`)+
		service("tags", "github: acme/tags")+service("moved", "github: acme/moved")+service("gone", "github: acme/gone")+service("empty", "github: acme/empty"))
	b.waitInventory(map[string]string{
		"app": "update major: 1.0.0 < 2.1.0", "operator": "update major: 1.0.0 < 7.0.0", "before": "update major: 1.0.0 < 2.9.0", "branch": "update major: 1.0.0 < v2.0.9",
		"tags": "update minor: 1.0.0 < v1.250.0", "moved": "unknown: 1.0.0 < none", "gone": "unknown: 1.0.0 < none", "empty": "unknown: 1.0.0 < none",
	})
	all := b.inventory()
	if latest := all["app"].Latest; latest.Link != "https://github.com/acme/app/releases/tag/v2.1.0" || latest.PublishedAt.Format("2006-01-02") != "2026-12-01" {
		t.Errorf("latest: %+v", latest)
	}
	for name, want := range map[string]string{
		"moved": "this repository has another name now", "gone": "this repository does not exist, or the token cannot read it",
		"empty": "the repository has no release nor tag that can be used",
	} {
		if got := all[name].LatestCheck.Error; got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	// Four services are the same project: it is asked once.
	if n := server.asked(fmt.Sprintf(releases, "app")); n != 1 {
		t.Errorf("%d requests", n)
	}
	server.mu.Lock()
	for _, r := range server.requests {
		if got := r.Header.Get("Authorization"); strings.HasPrefix(r.URL.Path, "/api/v3/") != (got == "Bearer secret-token") {
			t.Errorf("%s: authorization %q", r.URL.Path, got)
		}
	}
	server.mu.Unlock()

	// Too many requests: nothing else is asked until the time that it gives.
	server.set(fmt.Sprintf(releases, "limited"), "closed until "+strconv.FormatInt(time.Now().Add(30*time.Minute).Unix(), 10))
	server.set(fmt.Sprintf(releases, "denied"), "403")
	b.configure(github + "services:\n" + service("limited", "github: acme/limited"))
	b.reload()
	b.waitInventory(map[string]string{"limited": "unknown: 1.0.0 < none"})
	if got := b.inventory()["limited"].LatestCheck.Error; !strings.HasPrefix(got, "GitHub accepts no more requests until ") {
		t.Errorf("limited: %s", got)
	}
	// Other settings are another account: it is asked at once.
	b.configure(strings.Replace(github, "url:", "timeout: 9s, url:", 1) + "services:\n" + service("denied", "github: acme/denied"))
	b.reload()
	b.waitInventory(map[string]string{"denied": "unknown: 1.0.0 < none"})
	if got := b.inventory()["denied"].LatestCheck.Error; got != "HTTP status 403 Forbidden" {
		t.Errorf("denied: %s", got)
	}
}

func TestInventoryMetrics(t *testing.T) {
	sample := func(labels string) string { return `{"metric":{` + labels + `},"value":[1767225600,"1"]}` }
	vector := func(samples ...string) string {
		return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(samples, ",") + `]}}`
	}
	server := newProjects(t, map[string]string{
		"/latest": "1.10.0",
		"/prom/api/v1/query": vector(sample(`"version":"1.10.0","instance":"c:1"`), sample(`"version":"1.9.0","instance":"b:1"`), sample(`"version":"1.10.0","instance":"a:1"`),
			sample(`"version":"1.10.0","instance":"a:1","job":"other"`), sample(`"version":"1.10.0","instance":"c:1","job":"other"`)),
	})
	config := `datasources: [{name: main, type: prometheus, url: "` + server.URL + `/prom"}]
services: [{name: app, version: {query: app_build_info}, latest: {url: "` + server.URL + `/latest"}}]
`
	b := startProgram(t, inventory.Run, config)
	b.waitInventory(map[string]string{"app": "update minor: 1.9.0(b:1) 1.10.0(a:1 c:1) < 1.10.0"})
	for _, want := range []string{
		`ba_inventory_update_available{service="app"} 1`, `ba_inventory_version_info{latest="1.10.0",running="1.9.0",service="app"} 1`,
		`ba_inventory_check_up{check="running",service="app"} 1`, `ba_inventory_check_up{check="latest",service="app"} 1`,
	} {
		if metrics := b.metrics(); !strings.Contains(metrics, want+"\n") {
			t.Errorf("no %s in %s", want, metrics)
		}
	}

	// A failure is not an answer: the versions remain, and the page tells it.
	refresh := strings.Replace(config, "services:", "latest_interval: 1m\nservices:", 1)
	b.configure(refresh) // refresh_interval is 1s in the tests.
	for answer, want := range map[string]string{
		"500": "HTTP status 500", vector(): "the query finds no series", vector(sample(`"instance":"a:1"`)): `a series has no label "version"`,
	} {
		server.set("/prom/api/v1/query", answer)
		waitFor(t, want, func() bool { return strings.Contains(b.inventory()["app"].RunningCheck.Error, want) })
		s := b.inventory()["app"]
		if got := inventoryLine(s); got != "update minor: 1.9.0(b:1) 1.10.0(a:1 c:1) < 1.10.0" || s.RunningCheck.ReadAt.IsZero() {
			t.Errorf("after %s: %s", want, got)
		}
	}
	b.waitMetric(`ba_inventory_check_up{check="running",service="app"} 0`)

	// A reload keeps what did not change, and does not ask the project again.
	asked := server.asked("/latest")
	b.reload()
	if s := b.inventory()["app"]; len(s.Running) != 2 || s.Latest == nil {
		t.Errorf("after a reload: %+v", s)
	}
	server.set("/prom/api/v1/query", vector(sample(`"version":"1.10.0","instance":"b:1"`)))
	waitFor(t, "the end of the update", func() bool { return inventoryLine(b.inventory()["app"]) == "current: 1.10.0(b:1) < 1.10.0" })
	b.waitMetric(`ba_inventory_update_available{service="app"} 0`)
	if n := server.asked("/latest"); n != asked {
		t.Errorf("the project was asked %d times more", n-asked)
	}
	waitFor(t, "the log", func() bool {
		return strings.Contains(b.logs.String(), `msg="the version that runs is read again" service=app`)
	})
	b.configure("services: []")
	b.reloadFails("services must have at least one service")
	if len(b.inventory()) != 1 {
		t.Error("an invalid configuration changed something")
	}
}

func TestInventoryAccess(t *testing.T) {
	server := newProjects(t, map[string]string{"/v": "1"})
	b := startProgram(t, inventory.Run, `accounts: {users: [{name: bob, password_hash: "`+hashed(t, "two")+`"}]}
services: [{name: a, version: {url: "`+server.URL+`/v"}}]
`)
	for path, want := range map[string]int{
		"/ba-inventory/": 200, "/ba-inventory/app.js": 200, "/-/ready": 200, "/ba-inventory/gone": 404, inventoryAPI + "services": 401, inventoryAPI + "session": 401, "/metrics": 401,
	} {
		if response, _ := b.ask("GET", path); response.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, response.StatusCode, want)
		}
	}
	b.user, b.passwd = "bob", "two"
	response, _ := b.ask("GET", inventoryAPI+"services")
	if response.StatusCode != 200 {
		t.Fatalf("bob: status %d", response.StatusCode)
	}
	waitFor(t, "the version", func() bool { return len(b.inventory()["a"].Running) == 1 })
	response, _ = b.ask("GET", inventoryAPI+"services")
	if again, _ := b.ask("GET", inventoryAPI+"services", "If-None-Match", response.Header.Get("ETag")); again.StatusCode != 304 {
		t.Errorf("nothing new: status %d", again.StatusCode)
	}
}

func TestInventoryConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yml")
	const version, sources = "version: {url: 'http://a'}", "datasources: [{name: m, type: prometheus, url: 'http://m'}]\n"
	const servers = "servers: [{name: s, url: 'http://s'}]\n"
	service := func(fields string) string { return "services: [{name: a, " + fields + "}]\n" }
	for config, want := range map[string]string{
		service(version): "",
		sources + service("version: {query: up, label: v, pattern: 'v(.*)'}, latest: {github: a/b.c}"): "",
		"":                              "the configuration is empty",
		"web: {}":                       "services must have at least one service",
		"services: [{" + version + "}]": "name is required",
		"services: [{name: a}]":         "version is required",
		"services: [a]":                 "service must be a mapping",
		"services: [{name: a, " + version + "}, {name: a, " + version + "}]": `service "a" is defined twice`,
		service(version + ", x: 1"):                                                          `unknown field "x" in service`,
		service(version + ", link: 'javascript:1'"):                                          "invalid link",
		service("version: {}"):                                                               "version needs url, query or image",
		service("version: {url: ''}"):                                                        "url must not be empty",
		"osv: {url: ''}\n" + service(version):                                                "url must not be empty",
		service("version: {url: a}"):                                                         "invalid url",
		service("version: {url: 'http://u:p@a'}"):                                            "must not hold credentials",
		service("version: {url: 'http://a', label: v}"):                                      "label needs query",
		service("version: {query: up}"):                                                      "datasource is required, as the configuration has 0 data sources",
		sources + service("version: {query: up, datasource: x}"):                             `unknown data source "x"`,
		sources + service("version: {datasource: m}"):                                        "query is required",
		sources + service("version: {query: up, url: 'http://a'}"):                           "url cannot be used with query",
		sources + service("version: {query: up, json: a}"):                                   "json cannot be used with query",
		service("version: {url: 'http://a', json: a..b}"):                                    "invalid json",
		service("version: {url: 'http://a', pattern: '('}"):                                  "invalid pattern",
		service("version: {url: 'http://a', pattern: '(a)(b)'}"):                             "pattern must have one group at most",
		service("version: {url: 'https://a', tls: {ca_file: gone}}"):                         "gone",
		service(version + ", latest: {}"):                                                    "latest needs github, gitlab, gitea, image or url",
		service(version + ", latest: {github: a}"):                                           "invalid github, want owner/name",
		service(version + ", latest: {github: a/..}"):                                        "invalid github, want owner/name",
		service(version + ", latest: {github: a/b, url: 'http://a'}"):                        "url cannot be used with github",
		"refresh_interval: 0s\n" + service(version):                                          "refresh_interval must be at least 1s",
		"latest_interval: 1s\n" + service(version):                                           "latest_interval must be at least 1m",
		"github: {url: x}\n" + service(version):                                              "invalid url",
		"datasources: [{name: l, type: victorialogs, url: 'http://m'}]\n" + service(version): `unknown type "victorialogs", want victoriametrics or prometheus`,
		servers + "alerts: {major: high, patch: none, labels: {severity: info}}\n" + service(version+", alerts: {minor: critical}"): "",
		"alerts: {major: high}\n" + service(version):                                                           "alerts needs servers",
		servers + "alerts: {major: urgent}\n" + service(version):                                               "invalid major, want critical, high, medium, low or none",
		servers + "alerts: {x: low}\n" + service(version):                                                      `unknown field "x" in alerts`,
		servers + "alerts: {labels: {level: x}}\n" + service(version):                                          "the label level is the one of ba-inventory",
		service(version + ", labels: {service: x}"):                                                            "the label service is the one of ba-inventory",
		service(version + ", alerts: {labels: {a: b}}"):                                                        `unknown field "labels" in alerts`,
		service(version + ", vulnerabilities: {package: grafana, min_severity: medium, ignore: [CVE-2026-1]}"): "",
		service(version + ", vulnerabilities: {}"):                                                             "vulnerabilities needs package, github or both",
		service(version + ", vulnerabilities: {github: a/b}"):                                                  "",
		service(version + ", vulnerabilities: {github: a}"):                                                    "invalid github, want owner/name",
		service(version + ", vulnerabilities: {github: a/b, ecosystem: Go}"):                                   "ecosystem needs package",
		service(version + ", vulnerabilities: grafana"):                                                        "vulnerabilities must be a mapping",
		service(version + ", vulnerabilities: {package: a, ecosystem: go}"):                                    "invalid ecosystem, want Bitnami, Go",
		service(version + ", vulnerabilities: {package: a, min_severity: 7}"):                                  "invalid min_severity, want critical, high, medium, low",
		"osv: {url: x}\n" + service(version):                                                                   "invalid url",
		servers + "alerts: {vulnerability: x}\n" + service(version):                                            "invalid vulnerability, want critical, high, medium, low or none",
		"certificates: {warn_before: 30d}\n" + service(version+", certificates: {addresses: ['ldap.example.com:636', 'https://a/', '[::1]:443'], warn_before: 7d}"): "",
		"certificates: {enabled: false}\n" + service(version+", certificates: {enabled: true}"):                                                                     "",
		"certificates: {warn_before: 0s}\n" + service(version):                                                                                                      "warn_before must be positive",
		"certificates: {addresses: ['a:1']}\n" + service(version):                                                                                                   `unknown field "addresses" in certificates`,
		service(version + ", certificates: false"):                                                                                                                  "certificates must be a mapping",
		service(version + ", certificates: {addresses: []}"):                                                                                                        "addresses must have at least one address",
		service(version + ", certificates: {addresses: [ldap.example.com]}"):                                                                                        "invalid address",
		service(version + ", certificates: {addresses: ['http://a']}"):                                                                                              "invalid address",
		service(version + ", certificates: {addresses: ['https://u:p@a']}"):                                                                                         "invalid address",
		service(version + ", certificates: {addresses: ['https://a/path']}"):                                                                                        "invalid address",
		service(version + ", certificates: {addresses: [{a: b}]}"):                                                                                                  "invalid address",
		servers + "alerts: {certificate: x}\n" + service(version):                                                                                                   "invalid certificate, want critical, high, medium, low or none",
		"support: {warn_before: 60d}\nendoflife: {url: 'http://a'}\n" + service(version+", support: {product: apache-http-server, extended: true, warn_before: 1d, dates: {'2.4': 2028-01-31, v3: '2029-01-31'}}"): "",
		service(version + ", support: {}"):                                            "support needs product, dates or both",
		service(version + ", support: {warn_before: 1d}"):                             "support needs product, dates or both",
		service(version + ", support: grafana"):                                       "support must be a mapping",
		service(version + ", support: {product: ''}"):                                 "invalid product",
		service(version + ", support: {product: Grafana}"):                            "invalid product",
		service(version + ", support: {product: ../x}"):                               "invalid product",
		service(version + ", support: {extended: true, dates: {1: 2028-01-31}}"):      "extended needs product",
		service(version + ", support: {dates: {1: soon}}"):                            "invalid date for 1",
		service(version + ", support: {dates: {1: 2028-02-31}}"):                      "invalid date for 1",
		service(version + ", support: {dates: {x: 2028-01-31}}"):                      "invalid version \"x\"",
		service(version + ", support: {dates: {1.0-lts: 2028-01-31}}"):                "invalid version \"1.0-lts\"",
		service(version + ", support: {dates: {1.2: 2028-01-31, v1.02: 2028-01-31}}"): "1.2 and v1.02 are the same version",
		service(version + ", support: {product: a, warn_before: 0s}"):                 "warn_before must be positive",
		"support: {warn_before: -1d}\n" + service(version):                            "warn_before",
		"support: {product: a}\n" + service(version):                                  "unknown field \"product\" in support",
		"endoflife: {url: x}\n" + service(version):                                    "invalid url",
		servers + "alerts: {support: x}\n" + service(version):                         "invalid support, want critical, high, medium, low or none",
		service(version + ", latest: {gitlab: a/b/c}"):                                "",
		service(version + ", latest: {gitlab: 'https://git.example.com/a/b'}"):        "",
		service(version + ", latest: {gitea: 'https://codeberg.org/a/b'}"):            "",
		service(version + ", latest: {image: redis}"):                                 "",
		service(version + ", latest: {image: 'localhost:5000/a_b/c-d'}"):              "",
		service(version + ", latest: {gitlab: a}"):                                    "invalid gitlab",
		service(version + ", latest: {gitlab: 'https://gitlab.com/a/b/-/releases'}"):  "invalid gitlab",
		service(version + ", latest: {gitlab: 'https://u:p@gitlab.com/a/b'}"):         "invalid gitlab",
		service(version + ", latest: {gitlab: a/../b}"):                               "invalid gitlab",
		service(version + ", latest: {gitea: a/b}"):                                   "invalid gitea, want https://codeberg.org/forgejo/forgejo",
		service(version + ", latest: {gitea: 'https://codeberg.org/a'}"):              "invalid gitea",
		service(version + ", latest: {image: 'redis:8'}"):                             "invalid image, want a name without any tag",
		service(version + ", latest: {image: 'a/b@sha256:1'}"):                        "invalid image",
		service(version + ", latest: {image: Redis}"):                                 "invalid image",
		service(version + ", latest: {image: 'https://quay.io/a/b'}"):                 "invalid image",
		service(version + ", latest: {image: quay.io/}"):                              "invalid image",
		service(version + ", latest: {image: ''}"):                                    "invalid image",
		service(version + ", latest: {image: redis, github: a/b}"):                    "github cannot be used with image",
		service(version + ", latest: {gitlab: a/b, bearer_token: x}"):                 "bearer_token cannot be used with gitlab",
		service(version + ", latest: {gitlab: a/b, gitea: 'https://a.b/c/d'}"):        "gitea cannot be used with gitlab",
		"sources: [{url: 'https://a', basic_auth: {username: u, password: p}, token_server: 'b:1'}, {url: 'https://a/git'}]\n" + service(version): "",
		"sources: [{}]\n" + service(version):                                                                                    "url is required",
		"sources: [a]\n" + service(version):                                                                                     "source must be a mapping",
		"sources: [{url: 'https://a'}, {url: 'https://A/'}]\n" + service(version):                                               "the source a is defined twice",
		"sources: [{url: 'https://a?b=c'}]\n" + service(version):                                                                "without any parameter",
		"sources: [{url: 'https://a', token_server: b}]\n" + service(version):                                                   "token_server needs basic_auth",
		"sources: [{url: 'https://a', basic_auth: {username: u, password: p}, token_server: 'https://b'}]\n" + service(version): "invalid token_server",
		"servers: [{name: a}]\n" + service(version):                                                                             "url is required",
		"datasources: [{name: m, type: prometheus}]\n" + service(version):                                                       "url is required",
	} {
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, logs strings.Builder
		code := inventory.Run(t.Context(), []string{"check", "--config", path}, "1", &out, &logs)
		if want == "" && (code != 0 || !strings.Contains(out.String(), "valid, services: 1")) || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) {
			t.Errorf("%s: code %d, want %q: %s", config, code, want, logs.String())
		}
	}
}

// alertServer keeps the alerts that it receives.
type alertServer struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	last   map[string]receivedAlert
	bodies int
}

type receivedAlert struct {
	Labels       map[string]string
	Annotations  map[string]string
	StartsAt     time.Time
	EndsAt       time.Time
	GeneratorURL string
}

func newAlertServer(t *testing.T) *alertServer {
	t.Helper()
	s := &alertServer{status: 200, last: map[string]receivedAlert{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var list []receivedAlert
		if r.URL.Path != "/api/v2/alerts" || r.Method != http.MethodPost || s.status != 200 {
			w.WriteHeader(max(s.status, 400))
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&list); err != nil || list == nil {
			t.Errorf("alerts: %v", err)
		}
		s.bodies++
		for _, one := range list {
			s.last[one.Labels["service"]+" "+one.Labels["level"]] = one
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *alertServer) answer(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

// firing returns the alerts that are not over, such as "app low".
func (s *alertServer) firing() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var names []string
	for name, one := range s.last {
		if one.EndsAt.After(time.Now()) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func (s *alertServer) get(name string) receivedAlert {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last[name]
}

func TestInventoryAlerts(t *testing.T) {
	const releases = "/repos/acme/app/releases"
	project := newProjects(t, map[string]string{
		"/app": "1.2.0", "/lib": "2.0.0", "/lib/latest": "2.0.1", "/quiet": "1.0", "/quiet/latest": "2.0", "/fine": "1.0",
		releases: `[{"tag_name":"v1.3.0","html_url":"https://github.com/acme/app/releases/tag/v1.3.0","published_at":"2026-12-02T23:00:00Z"}]`,
	})
	one, two, lost := newAlertServer(t), newAlertServer(t), newAlertServer(t)
	lost.answer(404)
	at := func(path string) string { return `{url: "` + project.URL + path + `"}` }
	head := `servers:
  - {name: cluster, urls: ["` + one.URL + `", "` + two.URL + `"]}
  - {name: rules, url: "` + lost.URL + `"}
github: {url: "` + project.URL + `"}
`
	app := `  - {name: app, title: My app, labels: {team: web}, version: ` + at("/app") + `, latest: {github: acme/app}}` + "\n"
	lib := `  - {name: lib, version: ` + at("/lib") + `, latest: ` + at("/lib/latest") + `, alerts: {patch: medium}}` + "\n"
	others := `  - {name: quiet, version: ` + at("/quiet") + `, latest: ` + at("/quiet/latest") + `, alerts: {major: none}}
  - {name: fine, version: ` + at("/fine") + `, latest: ` + at("/fine") + "}\n"
	b := startProgram(t, inventory.Run, head+"alerts: {labels: {env: prod}, minor: high}\nservices:\n"+app+lib+others)
	for _, s := range []*alertServer{one, two} { // The instances do not share the alerts.
		waitFor(t, "the alerts", func() bool { return s.firing() == "app high, lib medium" })
	}
	first := one.get("app high")
	want := map[string]string{"alertname": "ServiceUpdateAvailable", "service": "app", "level": "high", "team": "web", "env": "prod"}
	if !maps.Equal(first.Labels, want) {
		t.Errorf("labels: %v", first.Labels)
	}
	if got := first.Annotations; got["summary"] != "My app: 1.2.0 can be updated to v1.3.0" || got["description"] != "Minor update. Published on 2026-12-02." || first.GeneratorURL != "https://github.com/acme/app/releases/tag/v1.3.0" {
		t.Errorf("alert: %+v", first)
	}
	if life := time.Until(first.EndsAt); life < 50*time.Minute || life > time.Hour {
		t.Errorf("it lasts %s", life)
	}
	waitFor(t, "the refusal", func() bool {
		_, body := b.ask("GET", inventoryAPI+"services")
		return strings.Contains(body, `{"name":"rules","error":"it accepts no alerts: its configuration needs a route"}`) && strings.Contains(body, `"name":"cluster"}`)
	})
	b.waitMetric(`ba_inventory_server_up{server="cluster"} 1`)
	b.waitMetric(`ba_inventory_server_up{server="rules"} 0`)
	if s := b.inventory(); s["app"].Level != "high" || s["quiet"].Level != "" || s["quiet"].Size != "major" {
		t.Errorf("levels: %+v", s)
	}

	// A service that no longer answers is not up to date.
	project.set("/app", "500")
	waitFor(t, "the failure", func() bool { return b.inventory()["app"].RunningCheck.Error != "" })
	project.set("/lib", "2.0.1") // Only this one is over.
	waitFor(t, "the end of lib", func() bool { return one.firing() == "app high" })
	// Nor is a text that is not a version.
	project.set("/app", "unknown")
	waitFor(t, "the unknown state", func() bool { return b.inventory()["app"].State == "unknown" })
	time.Sleep(1500 * time.Millisecond)
	if got := one.firing(); got != "app high" {
		t.Errorf("firing: %s", got)
	}

	// An older version again, with another level: the alert of before is over.
	one.answer(503)
	two.answer(503)
	project.set("/app", "0.9")
	waitFor(t, "the servers are down", func() bool { return strings.Contains(b.logs.String(), `msg="the alerts are not sent" server=cluster`) })
	two.answer(200)
	b.configure(head + "services:\n" + app) // The levels by default, and a service less.
	b.reload()
	waitFor(t, "the next level", func() bool { return two.firing() == "app low" })
	if again := two.get("app low"); !again.StartsAt.Equal(first.StartsAt) || again.Labels["env"] != "" {
		t.Errorf("after a reload: %+v, before: %+v", again, first)
	}

	// The end is also sent when the service leaves the configuration.
	b.configure(head + "services:\n" + others)
	b.reload()
	waitFor(t, "the end", func() bool { return two.firing() == "" })
	if strings.Contains(b.logs.String(), one.URL) {
		t.Errorf("logs: %s", b.logs)
	}
}

// osvServer has the pages of each package, and refuses while it is down.
type osvServer struct {
	*httptest.Server
	mu     sync.Mutex
	pages  map[string][]string
	down   bool
	bodies []string
}

func newOSV(t *testing.T, pages map[string][]string) *osvServer {
	t.Helper()
	s := &osvServer{pages: pages}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		s.bodies = append(s.bodies, string(body))
		var query struct {
			Package struct{ Ecosystem, Name string }
			Page    int `json:"page_token,string"`
		}
		if err := json.Unmarshal(body, &query); err != nil || r.URL.Path != "/v1/query" || r.Method != http.MethodPost {
			t.Errorf("%s %s: %s", r.Method, r.URL.Path, body)
		}
		if s.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		pages := s.pages[query.Package.Ecosystem+" "+query.Package.Name]
		if len(pages) == 0 {
			_, _ = io.WriteString(w, "{}") // As OSV does for an unknown name.
			return
		}
		next := ""
		if query.Page+1 < len(pages) {
			next = fmt.Sprintf(`,"next_page_token":"%d"`, query.Page+1)
		}
		_, _ = fmt.Fprintf(w, `{"vulns":[%s]%s}`, pages[query.Page], next)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *osvServer) set(down bool, name string, pages ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down, s.pages[name] = down, pages
}

// osvEntry is a vulnerability. The events are such as "introduced 1.0, fixed 1.2".
func osvEntry(id, aliases, severity, where, events, more string) string {
	var list []string
	for event := range strings.SplitSeq(events, ", ") {
		kind, version, _ := strings.Cut(event, " ")
		list = append(list, fmt.Sprintf(`{%q:%q}`, kind, version))
	}
	ecosystem, name, _ := strings.Cut(where, " ")
	names, _ := json.Marshal(strings.Fields(aliases))
	return fmt.Sprintf(`{"id":%q,"aliases":%s,"summary":"About %s","database_specific":{"severity":%q},"affected":[{"package":{"ecosystem":%q,"name":%q},"ranges":[{"type":"SEMVER","events":[%s]}]%s}]}`,
		id, names, id, severity, ecosystem, name, strings.Join(list, ","), more)
}

// waitVulnerabilities waits for those of a service: "CVE-1 high 1.0 < 1.2" for each one.
func (b *board) waitVulnerabilities(service, want string) {
	b.t.Helper()
	got := ""
	defer func() {
		if b.t.Failed() {
			b.t.Logf("%s: %s, want %s", service, got, want)
		}
	}()
	waitFor(b.t, "the vulnerabilities of "+service, func() bool {
		s := b.inventory()[service]
		switch {
		case s.VulnerabilitiesCheck == nil:
			got = "untracked"
		case s.Vulnerabilities == nil:
			got = "unknown"
		default:
			var all []string
			for _, v := range s.Vulnerabilities {
				all = append(all, strings.TrimSpace(fmt.Sprintf("%s %s %s < %s", v.ID, v.Severity, strings.Join(v.Versions, "+"), v.Fixed)))
			}
			got = strings.Join(all, ", ")
		}
		return got == want
	})
}

func TestInventoryVulnerabilities(t *testing.T) {
	const app, lib = "Bitnami app", "Go example.com/lib"
	entry := func(id, severity, events string) string { return osvEntry(id, "", severity, app, events, "") }
	osv := newOSV(t, map[string][]string{
		app: {
			strings.Join([]string{
				osvEntry("BIT-app-1", "CVE-2026-1", "Medium", app, "introduced 0, fixed 1.4.0, introduced 2.0.0, fixed 2.1.0", ""),
				entry("BIT-app-2", "Critical", "introduced 1.0.0, last_affected 1.2.0"),
				entry("BIT-app-3", "High", "introduced 2.0.0"),
				entry("BIT-app-4", "Low", "fixed 1.3.0, introduced 1.2.1"), // The order of the events does not count.
				strings.Replace(entry("BIT-app-5", "Critical", "introduced 0"), `"id"`, `"withdrawn":"2026-01-02T00:00:00Z","id"`, 1),
				osvEntry("BIT-app-6", "", "High", "Bitnami other", "introduced 0", ""),
			}, ","),
			osvEntry("BIT-app-7", "", "strange", app, "introduced 3.0.0", `,"versions":["1.2.3"]`),
		},
		lib: {
			// The one of Go does not know the end, but GitHub does.
			osvEntry("GO-2026-1", "CVE-2026-11 GHSA-1", "", lib, "introduced 0", "") + "," + osvEntry("GHSA-1", "CVE-2026-11", "MODERATE", lib, "introduced 0, fixed 1.1.0", "") + "," +
				osvEntry("GHSA-2", "", "HIGH", lib, "introduced 1.0.0", `,"database_specific":{"last_known_affected_version_range":"< 1.2.0"}`) + "," +
				osvEntry("GHSA-3", "", "HIGH", lib, "introduced 1.0.0", `,"database_specific":{"last_known_affected_version_range":"<= 1.3.0"}`) + "," +
				osvEntry("GO-2026-2", "CVE-2026-12", "", lib, "introduced 1.3.0-rc.1, fixed 1.5.0", "") + "," +
				osvEntry("GHSA-4", "", "LOW", lib, "introduced strange, fixed 1.3.1", ""),
		},
		"Bitnami many": slices.Repeat([]string{entry("BIT-x", "Low", "introduced 0")}, 11),
	})
	versions := map[string]string{"/a": "1.2.3", "/b": "1.2", "/c": "2.0.5", "/d": "4.0", "/e": "latest", "/lib": "v1.3.0", "/old": "1.0.9", "/fine": "1.5"}
	project := newProjects(t, versions)
	config := `osv: {url: "` + osv.URL + `"}` + "\nservices:\n"
	for _, s := range []string{
		"a app", "b app", "c app", "d app", "e app", "lib example.com/lib, ecosystem: Go", "old example.com/lib, ecosystem: Go", "fine example.com/lib, ecosystem: Go",
	} {
		name, what, _ := strings.Cut(s, " ")
		config += fmt.Sprintf("  - {name: %s, version: {url: %q}, vulnerabilities: {package: %s}}\n", name, project.URL+"/"+name, what)
	}
	config += fmt.Sprintf(`  - {name: important, version: {url: %[1]q}, vulnerabilities: {package: app, min_severity: medium, ignore: [cve-2026-1]}}
  - {name: wrong, version: {url: %[1]q}, vulnerabilities: {package: ap}}
  - {name: many, version: {url: %[1]q}, vulnerabilities: {package: many}}
  - {name: none, version: {url: %[1]q}}
  - {name: down, version: {url: %[2]q}, vulnerabilities: {package: app}}
`, project.URL+"/a", project.URL+"/down")
	b := startProgram(t, inventory.Run, config)
	for service, want := range map[string]string{
		"a":         "CVE-2026-1 medium 1.2.3 < 1.4.0, BIT-app-4 low 1.2.3 < 1.3.0, BIT-app-7  1.2.3 <",
		"b":         "BIT-app-2 critical 1.2 <, CVE-2026-1 medium 1.2 < 1.4.0",
		"c":         "BIT-app-3 high 2.0.5 <, CVE-2026-1 medium 2.0.5 < 2.1.0",
		"d":         "BIT-app-3 high 4.0 <, BIT-app-7  4.0 <",
		"e":         "unknown", // It must not be told as safe.
		"lib":       "GHSA-3 high v1.3.0 <, GHSA-4 low v1.3.0 < 1.3.1, CVE-2026-12  v1.3.0 < 1.5.0",
		"old":       "GHSA-3 high 1.0.9 <, GHSA-2 high 1.0.9 < 1.2.0, CVE-2026-11 medium 1.0.9 < 1.1.0, GHSA-4 low 1.0.9 < 1.3.1",
		"fine":      "",
		"important": "BIT-app-7  1.2.3 <", // An unknown severity may be a high one.
		"wrong":     "unknown", "many": "unknown", "down": "unknown", "none": "untracked",
	} {
		b.waitVulnerabilities(service, want)
	}
	all := b.inventory()
	if got := all["wrong"].VulnerabilitiesCheck.Error; got != "OSV knows nothing about ap in Bitnami: the name may be wrong" {
		t.Errorf("wrong: %s", got)
	}
	if got := all["many"].VulnerabilitiesCheck.Error; got != "the package has too many vulnerabilities to read them all" {
		t.Errorf("many: %s", got)
	}
	if got := all["a"].Vulnerabilities[0]; got.Link != "https://osv.dev/vulnerability/BIT-app-1" || got.Summary != "About BIT-app-1" {
		t.Errorf("vulnerability: %+v", got)
	}
	_, body := b.ask("GET", inventoryAPI+"services")
	if !strings.Contains(body, `"vulnerabilities":[],`) { // An unknown one has no list at all.
		t.Errorf("no empty list: %s", body)
	}
	osv.mu.Lock()
	asked := map[string]int{}
	for _, body := range osv.bodies {
		asked[body]++
		if strings.Contains(body, "1.2") {
			t.Errorf("the version is told: %s", body)
		}
	}
	osv.mu.Unlock()
	if n := asked[`{"package":{"ecosystem":"Bitnami","name":"app"}}`]; n != 1 {
		t.Errorf("app was asked %d times: %v", n, asked)
	}
	metrics := b.metrics()
	for _, want := range []string{
		`ba_inventory_vulnerabilities{service="a",severity="medium"} 1`, `ba_inventory_vulnerabilities{service="a",severity="critical"} 0`,
		`ba_inventory_vulnerabilities{service="a",severity="unknown"} 1`, `ba_inventory_vulnerabilities{service="fine",severity="high"} 0`,
		`ba_inventory_check_up{check="vulnerabilities",service="wrong"} 0`,
	} {
		if !strings.Contains(metrics, want+"\n") {
			t.Errorf("no %s in %s", want, metrics)
		}
	}
	if strings.Contains(metrics, `ba_inventory_vulnerabilities{service="e"`) {
		t.Error("an unknown version has a number of vulnerabilities")
	}
}

func TestInventoryVulnerabilityAlerts(t *testing.T) {
	const app = "Bitnami app"
	first := osvEntry("BIT-app-1", "CVE-2026-1", "High", app, "introduced 0, fixed 1.4.0", "")
	osv := newOSV(t, map[string][]string{app: {first}})
	project := newProjects(t, map[string]string{"/app": "1.2.3", "/latest": "1.5"})
	server := newAlertServer(t)
	head := `servers: [{name: main, url: "` + server.URL + `"}]
osv: {url: "` + osv.URL + `"}
`
	service := `services: [{name: app, title: My app, version: {url: "` + project.URL + `/app"}, latest: {url: "` + project.URL + `/latest"}, vulnerabilities: {package: app}}]` + "\n"
	b := startProgram(t, inventory.Run, head+service)
	waitFor(t, "both alerts", func() bool { return server.firing() == "app high, app low" })
	one := server.get("app high")
	if one.Labels["alertname"] != "ServiceVulnerable" || one.Annotations["summary"] != "My app: 1.2.3 has a known vulnerability, high" ||
		one.Annotations["description"] != "CVE-2026-1: About BIT-app-1 Fixed in 1.4.0." || one.GeneratorURL != "https://osv.dev/vulnerability/BIT-app-1" {
		t.Errorf("alert: %+v", one)
	}
	if got := b.inventory()["app"].Level; got != "high" {
		t.Errorf("level: %s", got)
	}

	// Without OSV, or with a text that is not a version, the alert remains. A reload asks again,
	// as nothing was read since the previous one failed.
	osv.set(true, app)
	project.set("/app", "strange")
	waitFor(t, "the unknown state", func() bool { return b.inventory()["app"].Vulnerabilities == nil })
	b.reload()
	time.Sleep(1500 * time.Millisecond)
	if got := server.firing(); got != "app high, app low" {
		t.Errorf("firing: %s", got)
	}

	// Another level, then none at all.
	project.set("/app", "1.2.3")
	b.configure(head + "alerts: {vulnerability: critical}\n" + service)
	b.reload()
	waitFor(t, "the next level", func() bool { return server.firing() == "app critical, app low" })
	b.configure(head + "alerts: {vulnerability: none}\n" + service)
	b.reload()
	waitFor(t, "no alert", func() bool { return server.firing() == "app low" })
	b.waitVulnerabilities("app", "CVE-2026-1 high 1.2.3 < 1.4.0")
	b.configure(head + service)
	b.reload()
	waitFor(t, "the alert again", func() bool { return server.firing() == "app high, app low" })
	project.set("/app", "1.4")
	waitFor(t, "the end", func() bool { return server.firing() == "app low" })
}

// published is an advisory of a project, with a package, a range and the corrected versions for each part.
func published(id, cve, severity string, parts ...[3]string) string {
	type object = map[string]any
	var packages []object
	for _, part := range parts {
		ecosystem, name, _ := strings.Cut(part[0], " ")
		packages = append(packages, object{"package": object{"ecosystem": ecosystem, "name": name}, "vulnerable_version_range": part[1], "patched_versions": part[2]})
	}
	one := object{"ghsa_id": id, "cve_id": nil, "severity": severity, "summary": "About " + id, "html_url": "https://github.com/advisories/" + id, "withdrawn_at": nil, "vulnerabilities": packages}
	if cve != "" {
		one["cve_id"] = cve
	}
	text, _ := json.Marshal(one)
	return string(text)
}

func TestInventoryAdvisoryRanges(t *testing.T) {
	answers := map[string]string{}
	project := newProjects(t, answers)
	config, want := `github: {url: "`+project.URL+`"}`+"\nservices:\n", map[string]string{}
	// These are written as real projects do.
	for i, tt := range []struct{ version, name, text, patched, fixed string }{
		{"3.7.20", "", ">= v3.0.0, <= v3.7.20", "v3.7.21", "3.7.21"},
		{"3.7.21", "", ">= v3.0.0, <= v3.7.20", "v3.7.21", "no"},
		{"28.4", "", "<= 28.4.0", "28.5.0", "28.5.0"},
		{"3.5.12", "", ">= 3.0.0, < 3.4.19 || >= 3.5.0, < 3.5.13 || = 3.6.0-rc1", "", "3.5.13"},
		{"3.4.20", "", ">= 3.0.0, < 3.4.19 || >= 3.5.0, < 3.5.13 || = 3.6.0-rc1", "", "no"},
		{"3.6.0-rc1", "", ">= 3.0.0, < 3.4.19 || >= 3.5.0, < 3.5.13 || = 3.6.0-rc1", "", "last"},
		{"3.10.0", "", ">= 2.48.0 and < 3.5.3 ; >= 3.6.0 and <3.11.3", "", "3.11.3"},
		{"3.5.4", "", ">= 2.48.0 and < 3.5.3 ; >= 3.6.0 and <3.11.3", "", "no"},
		{"9.3.1", "", ">=9.2.0 <9.2.10 >=9.3.0 <9.3.4", "", "9.3.4"},
		{"9.2.11", "", ">=9.2.0 <9.2.10 >=9.3.0 <9.3.4", "", "no"},
		{"1.5", "", "< 2, >= 1", "", "2"},
		{"0.9", "", "< 2, >= 1", "", "no"},
		{"3.11.1", "", "3.10.0, 3.11.0, 3.11.1", "3.12.0", "3.12.0"},
		{"1.8.7", "", "1.2.0 through 1.8.7", "N/A", "last"},
		{"3.6.7", "", "1.2.0 through 1.8.7", "N/A", "no"},
		{"8.3.2", "", "8.0.0-beta3 - 8.3.1", "", "no"},
		{"3.10.1", "", "3.10.0, 3.11.0, 3.11.1", "3.12.0", "no"},
		// Without an end, or as a sentence: the corrected versions tell it, each one for its branch.
		{"8.2.2", "", ">= 8.2.0", "8.2.3", "8.2.3"},
		{"8.1.0", "", ">= 8.2.0", "8.2.3", "no"},
		{"7.0.4", "", "All", "6.2.20, 7.2.11, 8.0.4 and 8.2.2", "7.2.11"},
		{"7.2.11", "", "All", "6.2.20, 7.2.11, 8.0.4 and 8.2.2", "no"},
		{"8.1.1", "", "All", "6.2.20, 7.2.11, 8.0.4 and 8.2.2", "8.2.2"},
		{"9.0", "", "All", "6.2.20, 7.2.11, 8.0.4 and 8.2.2", "no"},
		{"2.13.3", "", "<=v2.13.3, <=v2.12.9", "v2.13.4, v2.12.10", "2.13.4"},
		{"2.14.20", "", "2.9.0-rc1 through 2.14.19", "2.14.20", "no"},
		{"RELEASE.2025-01-01T00-00-00Z", "", ">= RELEASE.2023-05-18T00-05-36Z", ">= RELEASE.2026-04-11T03-20-12Z", "2026-04-11T03-20-12Z"},
		{"RELEASE.2026-04-11T03-20-12Z", "", "all", "RELEASE.2026-04-11T03-20-12Z", "no"},
		// Nobody knows where it ends: it is better to tell too much.
		{"9.9", "", ">= 7.0.0", "TBD", "last"},
		{"9.9", "", "see below", "", "last"},
		{"9.9", "", "", "", "last"},
		{"2.5.0", "go example.com/lib/v2", ">= 2.0.0", "", "last"},
		{"3.5.0", "go example.com/lib/v2", ">= 2.0.0", "", "no"}, // It cannot be this module.
	} {
		name := fmt.Sprintf("s%d", i)
		answers["/"+name], answers["/repos/acme/"+name+"/security-advisories"] = tt.version, "["+published("GHSA-1", "", "high", [3]string{tt.name, tt.text, tt.patched})+"]"
		config += fmt.Sprintf("  - {name: %s, version: {url: %q}, vulnerabilities: {github: acme/%[1]s}}\n", name, project.URL+"/"+name)
		switch tt.fixed {
		case "no":
			want[name] = ""
		case "last": // The range has no first version without it.
			want[name] = "GHSA-1 high " + tt.version + " <"
		default:
			want[name] = "GHSA-1 high " + tt.version + " < " + tt.fixed
		}
	}
	b := startProgram(t, inventory.Run, config)
	for name, vulnerabilities := range want {
		b.waitVulnerabilities(name, vulnerabilities)
	}
}

func TestInventoryPublishedAdvisories(t *testing.T) {
	const path, lib = "/repos/acme/lib/security-advisories", "go example.com/lib"
	all := func(text string) [3]string { return [3]string{lib, text, ""} }
	project := newProjects(t, map[string]string{
		"/lib": "1.2", "/repos/acme/quiet/security-advisories": "[]",
		path: "[" + strings.Join([]string{
			published("GHSA-1", "CVE-1", "critical", all("<= 1.9")), // OSV has other versions, such as those of a module of Go: both count.
			published("GHSA-7", "", "low", all("All")),              // But not when nobody knows where it ends.
			published("GHSA-2", "", "high", all("< 1.3"), [3]string{"go example.com/tool", "", ""}),
			published("GHSA-3", "", "high", [3]string{"go example.com/tool", "", ""}),
			strings.Replace(published("GHSA-4", "", "high", all("< 9")), `"withdrawn_at":null`, `"withdrawn_at":"2026-12-01T00:00:00Z"`, 1),
		}, ",") + "]",
		path + "#a+b=": "[" + published("GHSA-5", "CVE-5", "medium", all("< 1.4")) + "]",
	})
	osv := newOSV(t, map[string][]string{"Go example.com/lib": {
		osvEntry("GHSA-1", "CVE-1", "HIGH", "Go example.com/lib", "introduced 0, last_affected 1.1", "") + "," + osvEntry("GHSA-7", "", "LOW", "Go example.com/lib", "introduced 0, fixed 1.1", "") + "," +
			osvEntry("GO-5", "CVE-5", "", "Go example.com/lib", "introduced 0", "") + "," + osvEntry("GO-6", "", "", "Go example.com/lib", "introduced 0, fixed 1.5", ""),
	}})
	config := `github: {url: "` + project.URL + `"}` + "\n" + `osv: {url: "` + osv.URL + `"}` + "\nservices:\n"
	for name, source := range map[string]string{
		"both": "github: acme/lib, package: example.com/lib, ecosystem: Go", "alone": "github: acme/lib", "gone": "github: acme/gone, package: example.com/lib, ecosystem: Go", "quiet": "github: acme/quiet",
	} {
		config += fmt.Sprintf("  - {name: %s, version: {url: %q}, vulnerabilities: {%s}}\n", name, project.URL+"/lib", source)
	}
	b := startProgram(t, inventory.Run, config)
	b.waitVulnerabilities("both", "GHSA-2 high 1.2 < 1.3, CVE-1 high 1.2 <, CVE-5 medium 1.2 < 1.4, GO-6  1.2 < 1.5")
	b.waitVulnerabilities("alone", "CVE-1 critical 1.2 <, GHSA-3 high 1.2 <, GHSA-2 high 1.2 < 1.3, CVE-5 medium 1.2 < 1.4, GHSA-7 low 1.2 <")
	b.waitVulnerabilities("quiet", "")
	b.waitVulnerabilities("gone", "unknown") // A part of the sources is not enough.
	if got := b.inventory()["gone"].VulnerabilitiesCheck.Error; got != "the advisories of the project: this repository does not exist, or the token cannot read it" {
		t.Errorf("gone: %s", got)
	}
	if n := project.asked(path); n != 2 { // Its two pages, once for both services.
		t.Errorf("%d requests", n)
	}
}

func TestInventoryPackageNames(t *testing.T) {
	project := newProjects(t, map[string]string{"/v": "1.0"})
	entry := osvEntry("GHSA-1", "", "HIGH", "PyPI flask-cors", "introduced 0, fixed 2.0", "")
	osv := newOSV(t, map[string][]string{"PyPI Flask_Cors": {entry}, "npm Lib": {osvEntry("GHSA-2", "", "HIGH", "npm lib", "introduced 0", "")}})
	config := `osv: {url: "` + osv.URL + `"}` + "\nservices:\n"
	for name, source := range map[string]string{"python": "Flask_Cors, ecosystem: PyPI", "other": "Lib, ecosystem: npm"} {
		config += fmt.Sprintf("  - {name: %s, version: {url: %q}, vulnerabilities: {package: %s}}\n", name, project.URL+"/v", source)
	}
	b := startProgram(t, inventory.Run, config)
	b.waitVulnerabilities("python", "GHSA-1 high 1.0 < 2.0")
	waitFor(t, "the error", func() bool { return b.inventory()["other"].VulnerabilitiesCheck.Error != "" })
	b.waitVulnerabilities("other", "unknown") // The answer is about another package.
}

func TestInventoryTooManyTags(t *testing.T) {
	answers := map[string]string{"/v": "1.0", "/repos/a/b/releases": "[]", "/repos/a/b/tags": "[]"}
	full := strings.Repeat(`{"name":"v0.1.0"},`, 99) + `{"name":"v0.1.0"}`
	for page := 1; page <= 10; page++ {
		answers[fmt.Sprintf("/repos/a/b/tags#%d", page)] = "[" + full + "]"
	}
	project := newProjects(t, answers)
	b := startProgram(t, inventory.Run, `github: {url: "`+project.URL+`"}
services: [{name: a, version: {url: "`+project.URL+`/v"}, latest: {github: a/b}}]
`)
	b.waitInventory(map[string]string{"a": "unknown: 1.0 < none"})
	if got := b.inventory()["a"].LatestCheck.Error; got != "the repository has too many tags to read them all" {
		t.Errorf("error: %s", got)
	}
}

func TestInventoryInstanceDown(t *testing.T) {
	series := func(versions ...string) string {
		var list []string
		for _, one := range versions {
			instance, version, _ := strings.Cut(one, " ")
			list = append(list, fmt.Sprintf(`{"metric":{"instance":%q,"version":%q},"value":[1767225600,"1"]}`, instance, version))
		}
		return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(list, ",") + `]}}`
	}
	project := newProjects(t, map[string]string{"/latest": "2.0", "/api/v1/query": series("a 1.0", "b 2.0", "c 1.0")})
	server := newAlertServer(t)
	config := `servers: [{name: main, url: "` + server.URL + `"}]
datasources: [{name: main, type: prometheus, url: "` + project.URL + `"}]
services: [{name: app, version: {query: app_info}, latest: {url: "` + project.URL + `/latest"}}]
`
	b := startProgram(t, inventory.Run, config)
	waitFor(t, "the alert", func() bool { return server.firing() == "app low" })
	project.set("/api/v1/query", series("b 2.0", "c 2.0")) // c is updated, and a is down.
	waitFor(t, "the missing instance", func() bool {
		all := b.inventory()["app"].Running
		return len(all) == 2 && slices.Equal(all[0].Gone, []string{"a"}) && len(all[0].Instances) == 0 && slices.Equal(all[1].Instances, []string{"b", "c"})
	})
	b.reload()
	time.Sleep(1500 * time.Millisecond)
	if got := server.firing(); got != "app low" {
		t.Errorf("firing: %q", got)
	}
	project.set("/api/v1/query", series("a 2.0", "b 2.0", "c 2.0"))
	waitFor(t, "the end", func() bool { return server.firing() == "" })
}

func TestInventoryReloadSources(t *testing.T) {
	const path = "/repos/a/b/releases"
	limit := "closed until " + strconv.FormatInt(time.Now().Add(30*time.Minute).Unix(), 10)
	closed := newProjects(t, map[string]string{"/v": "1.0", path: limit})
	next := newProjects(t, map[string]string{path: `[{"tag_name":"v2.0"}]`})
	last := newProjects(t, map[string]string{path: `[{"tag_name":"v3.0"}]`})
	config := func(github string) string {
		return `github: {url: "` + github + `"}` + "\n" + `services: [{name: a, version: {url: "` + closed.URL + `/v"}, latest: {github: a/b}}]` + "\n"
	}
	b := startProgram(t, inventory.Run, config(closed.URL))
	waitFor(t, "the refusal", func() bool { return b.inventory()["a"].LatestCheck.Error != "" })
	b.reload()
	time.Sleep(500 * time.Millisecond)
	if n := closed.asked(path); n != 1 {
		t.Errorf("a closed server had %d requests", n)
	}
	// Another address is asked at once, whatever the previous one said.
	for _, one := range []struct {
		server *projects
		want   string
	}{{next, "update major: 1.0 < v2.0"}, {last, "update major: 1.0 < v3.0"}} {
		b.configure(config(one.server.URL))
		b.reload()
		waitFor(t, one.want, func() bool { return inventoryLine(b.inventory()["a"]) == one.want })
	}
}

func TestHTTPClientReferer(t *testing.T) {
	var referer atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { referer.Store(r.Header.Get("Referer")) }))
	defer other.Close()
	first := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusFound))
	defer first.Close()
	address, _ := url.Parse(first.URL + "/version?token=secret")
	client, err := httpclient.New(httpclient.Config{URL: address, Timeout: 5 * time.Second, Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(t.Context(), httpclient.Request{Method: http.MethodGet, MaxResponse: 100}); err != nil {
		t.Fatal(err)
	}
	if got := referer.Load(); got != "" {
		t.Errorf("the other server knows the address: %v", got)
	}
}
