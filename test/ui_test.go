package test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/ui"
)

func uiFile(t *testing.T, name, etag string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest("GET", ui.Path+name, nil)
	request.Header.Set("If-None-Match", etag)
	w := httptest.NewRecorder()
	ui.Handler().ServeHTTP(w, request)
	return w
}

func TestUIFiles(t *testing.T) {
	quoted := regexp.MustCompile(`(?:src|href|from|import)[ =(]*["'](?:\./)?([\w.-]+\.\w+)["']`)
	seen, todo := map[string]bool{}, []string{""}
	for len(todo) > 0 {
		name := todo[0]
		if todo = todo[1:]; seen[name] {
			continue
		}
		seen[name] = true
		w := uiFile(t, name, "")
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Errorf("%q: status %d", name, w.Code)
			continue
		}
		want := map[string]string{"": "text/html", ".css": "text/css", ".js": "text/javascript", ".svg": "image/svg+xml"}[filepath.Ext(name)]
		if got := w.Header().Get("Content-Type"); !strings.HasPrefix(got, want) {
			t.Errorf("%q: type %s", name, got)
		}
		policy := w.Header().Get("Content-Security-Policy")
		if !strings.Contains(policy, "default-src 'none'") || !strings.Contains(policy, "frame-ancestors 'none'") || strings.Contains(policy, "unsafe") ||
			w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Cache-Control") != "no-cache" {
			t.Errorf("%q: headers %v", name, w.Header())
		}
		if again := uiFile(t, name, w.Header().Get("ETag")); again.Code != http.StatusNotModified || again.Body.Len() != 0 {
			t.Errorf("%q: status %d with its ETag", name, again.Code)
		}
		if strings.Contains(w.Body.String(), "innerHTML") {
			t.Errorf("%q writes HTML", name)
		}
		for _, found := range quoted.FindAllStringSubmatch(w.Body.String(), -1) {
			todo = append(todo, found[1])
		}
	}
	if len(seen) != 24 {
		t.Errorf("files = %v", seen)
	}
	for _, name := range []string{"x", "static/app.js", "../ui.go", "app.js/"} {
		if w := uiFile(t, name, ""); w.Code != 404 {
			t.Errorf("%q: status %d", name, w.Code)
		}
	}
}

func TestUIRedirect(t *testing.T) {
	m := newMetrics(t, nil)
	r := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, path := range []string{"/", "/ba-ui"} {
		response, err := client.Get(r.url + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		// It has no prefix, which a proxy may add.
		if response.StatusCode != http.StatusFound || response.Header.Get("Location") != "ba-ui/" {
			t.Errorf("%s: status %d, %v", path, response.StatusCode, response.Header)
		}
		if status, body := r.request("GET", path); status != 200 || !strings.Contains(body, "<title>ba-ui</title>") {
			t.Errorf("%s: status %d: %s", path, status, body)
		}
	}
	if status, _ := r.request("GET", "/other"); status != 404 {
		t.Errorf("other: status %d", status)
	}
	if status, _ := r.request("POST", "/ba-ui/"); status != http.StatusMethodNotAllowed {
		t.Errorf("POST: status %d", status)
	}
}

func (r *running) uiStatus() (status map[string]any, body string) {
	r.t.Helper()
	code, body := r.request("GET", "/api/ui/v1/status")
	if err := json.Unmarshal([]byte(body), &status); err != nil || code != 200 {
		r.t.Fatalf("status %d, %v: %s", code, err, body)
	}
	return status, body
}

func TestUIStatus(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	secret, err := url.Parse(m.URL)
	if err != nil {
		t.Fatal(err)
	}
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", `route: {receiver: team, group_wait: 1ms, group_interval: 1h}
receivers:
  - {name: team, webhook_configs: [{url: '`+m.URL+`/hidden-1'}, {url: '`+m.URL+`/hidden-1', send_resolved: false}]}
  - {name: nobody}
`)
	r.write("bealerted.conf", source(m.URL)+`alertmanagers: [{name: main, url: '`+m.URL+`/hidden-2', bearer_token: hidden-3}]
remote_write: [{name: long-term, url: '`+m.URL+`/hidden-4', basic_auth: {username: hidden-5, password: hidden-6}}]
`)
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up"))
	s, err := service.New(service.Options{
		Config: filepath.Join(r.dir, "bealerted.conf"), Rules: []string{filepath.Join(r.dir, "r.yml")}, Alertmanager: filepath.Join(r.dir, "am.yml"),
		Storage: filepath.Join(r.dir, "state"), Version: "v1.2.3",
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	waitFor(t, "notification", func() bool {
		_, body := r.uiStatus()
		return strings.Contains(body, `{"name":"webhook[0]","sendResolved":true,"sent":1,`) && strings.Contains(body, `{"name":"webhook[1]","sendResolved":false,"sent":1,`)
	})
	status, body := r.uiStatus()
	if strings.Contains(body, "hidden") || strings.Contains(body, secret.Host) {
		t.Errorf("secrets: %s", body)
	}
	for _, part := range []string{
		`"version":"v1.2.3"`, `"rules":true`, `"notifications":true`, `"logNotifications":false`, `"reloadFailed":false`,
		`{"name":"nobody","channels":[]}`, `"alertmanagers":[{"name":"main",`, `"remoteWrite":[{"name":"long-term",`, `"cluster":null`, `{"name":"silences","saved":true`,
	} {
		if !strings.Contains(body, part) {
			t.Errorf("no %s in %s", part, body)
		}
	}
	r.write("r.yml", "groups: [{")
	if code, _ := r.request("POST", "/-/reload"); code != 500 {
		t.Errorf("reload: status %d", code)
	}
	if after, _ := r.uiStatus(); after["reloadFailed"] != true || after["reloadedAt"] != status["reloadedAt"] {
		t.Errorf("after an invalid reload: %v", after)
	}
}

func TestUIStatusParts(t *testing.T) {
	m := newMetrics(t, nil)
	r := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	if _, body := r.uiStatus(); !strings.Contains(body, `"rules":true,"notifications":false`) || !strings.Contains(body, `"receivers":[],"alertmanagers":[],"discoveries":[],"kubernetesRules":[],"remoteWrite":[],"storage":[],"cluster":null,"history":null`) {
		t.Errorf("rules only: %s", body)
	}
	if _, body := startReceiver(t).uiStatus(); !strings.Contains(body, `"rules":false,"notifications":true`) {
		t.Errorf("notifications only: %s", body)
	}
	members := newMembers(t, 2, nil)
	members.connected(2)
	var positions []float64
	for i, member := range members.list {
		status, _ := member.uiStatus()
		cluster := status["cluster"].(jsonObject)
		positions = append(positions, cluster["position"].(float64))
		peers := cluster["peers"].([]any)
		if len(peers) != 1 || peers[0].(jsonObject)["address"] != members.peers[1-i].String() || peers[0].(jsonObject)["running"] != true {
			t.Errorf("cluster = %v", cluster)
		}
	}
	if slices.Sort(positions); !slices.Equal(positions, []float64{0, 1}) {
		t.Errorf("positions = %v", positions)
	}
}
