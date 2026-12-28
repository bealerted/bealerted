package test

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/dashboard"
)

// A phone installs the page before anyone logs in.
func TestDashboardPhone(t *testing.T) {
	server := newFakeServer(t, "[]")
	b := startBoard(t, `servers: [{name: a, url: "`+server.URL+`"}]`+"\n"+localAccounts(t))
	get := func(file, class string) string {
		t.Helper()
		response, body := b.ask("GET", dashboard.Path+file)
		if response.StatusCode != 200 || response.Header.Get("Content-Type") != class {
			t.Errorf("%s: status %d, type %q", file, response.StatusCode, response.Header.Get("Content-Type"))
		}
		if policy := response.Header.Get("Content-Security-Policy"); !strings.Contains(policy, "manifest-src 'self'") || !strings.Contains(policy, "script-src 'self'") {
			t.Errorf("%s: policy %q", file, policy)
		}
		return body
	}
	var manifest struct {
		Start string `json:"start_url"`
		Scope string
		Icons []struct{ Src, Type, Purpose string }
	}
	if err := json.Unmarshal([]byte(get("manifest.json", "application/json")), &manifest); err != nil {
		t.Fatal(err)
	}
	// A proxy may add a path.
	if manifest.Start != "./" || manifest.Scope != "./" || len(manifest.Icons) != 3 || manifest.Icons[2].Purpose != "maskable" {
		t.Errorf("manifest = %+v", manifest)
	}
	for _, icon := range manifest.Icons {
		get(icon.Src, icon.Type)
	}
	// The worker keeps files that exist, and has nothing to do with the API.
	worker := get("worker.js", "text/javascript; charset=utf-8")
	list := regexp.MustCompile(`const kept = \[(.*)\]`).FindStringSubmatch(worker)
	if list == nil || strings.Contains(worker, "api/") {
		t.Fatalf("worker = %s", worker)
	}
	classes := map[string]string{"html": "text/html; charset=utf-8", "css": "text/css; charset=utf-8", "js": "text/javascript; charset=utf-8", "svg": "image/svg+xml"}
	files := regexp.MustCompile(`'([\w-]+\.(\w+))'`).FindAllStringSubmatch(list[1], -1)
	if len(files) != 4 {
		t.Errorf("files = %v", files)
	}
	for _, file := range files {
		get(file[1], classes[file[2]])
	}
	if response, _ := b.ask("GET", "/api/ba-dashboard/v1/alerts"); response.StatusCode != 401 {
		t.Errorf("alerts: status %d", response.StatusCode)
	}
}
