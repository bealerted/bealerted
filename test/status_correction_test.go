package test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

const statusAPI = "/api/ba-status/v1/"

func (b *board) statusLogin(user, password string) *http.Cookie {
	b.t.Helper()
	response, body := b.logged(nil, "POST", statusAPI+"login", `{"user":"`+user+`","password":"`+password+`"}`)
	if response.StatusCode != 200 || len(response.Cookies()) != 1 {
		b.t.Fatalf("login: status %d: %s", response.StatusCode, body)
	}
	return response.Cookies()[0]
}

func (b *board) team(cookie *http.Cookie) map[string]status.TeamProduct {
	b.t.Helper()
	response, body := b.logged(cookie, "GET", statusAPI+"team", "")
	var team status.TeamView
	if err := json.Unmarshal([]byte(body), &team); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	products := map[string]status.TeamProduct{}
	for _, p := range team.Products {
		products[p.Name] = p
	}
	return products
}

func in(d time.Duration) string { return before(-d) }

func TestStatusCorrections(t *testing.T) {
	server := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free))+"]")
	users := `accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}, {name: bob, password_hash: "` + hashed(t, "two") + `"}]}` + "\n"
	config := func(more string) string {
		return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
products:
  - {name: shop, degraded: [{matchers: [alertname="Slow"]}]}
  - {name: blog, degraded: [{matchers: [alertname="Never"]}]}
` + users + more
	}
	storage := filepath.Join(t.TempDir(), "kept")
	b := startProgram(t, status.Run, config("storage_path: "+storage))
	b.waitStates("degraded: shop=degraded blog=operational")
	alice, bob := b.statusLogin("alice", "one"), b.statusLogin("bob", "two")
	const shop, blog = statusAPI + "corrections/shop", statusAPI + "corrections/blog"

	for path, want := range map[string]int{
		"/ba-status/": 200, "/ba-status/team": 200, "/ba-status/team.js": 200, statusAPI + "status": 200, statusAPI + "team": 401, statusAPI + "session": 401, "/metrics": 401,
	} {
		if got := b.status(nil, "GET", path, ""); got != want {
			t.Errorf("%s: status %d, want %d", path, got, want)
		}
	}
	for _, c := range []struct {
		cookie             *http.Cookie
		method, path, body string
		want               int
	}{
		{nil, "PUT", shop, `{"state":"degraded"}`, 401},
		{nil, "DELETE", shop, "", 401},
		{bob, "PUT", shop, `{"state":"degraded"}`, 403},
		{bob, "DELETE", shop, "", 403},
		{alice, "PUT", statusAPI + "corrections/gone", `{"state":"degraded"}`, 404},
		{alice, "DELETE", statusAPI + "corrections/gone", "", 404},
		{alice, "PUT", shop, `{`, 400},
		{alice, "PUT", shop, `{"state":"unknown"}`, 400},
		{alice, "PUT", shop, `{"state":"operational"}`, 400}, // It could be forgotten.
		{alice, "PUT", shop, `{"state":"degraded","until":"2020-01-01T00:00:00Z"}`, 400},
		{alice, "PUT", shop, `{"state":"degraded","until":"x"}`, 400},
		{alice, "PUT", shop, `{"state":"degraded","comment":"` + strings.Repeat("é", 1001) + `"}`, 400},
	} {
		if got := b.status(c.cookie, c.method, c.path, c.body); got != c.want {
			t.Errorf("%s %s %.60s: status %d, want %d", c.method, c.path, c.body, got, c.want)
		}
	}
	if got := b.productStates(); got != "degraded: shop=degraded blog=operational" {
		t.Errorf("a refused correction changes the page: %s", got)
	}

	// The name is the one of the account, and the customers do not see it.
	if got := b.status(alice, "PUT", shop, `{"state":"operational","until":"`+in(time.Hour)+`","comment":" false\nalarm ","by":"robin"}`); got != 200 {
		t.Fatalf("status %d", got)
	}
	if got := b.status(alice, "PUT", blog, `{"state":"unavailable"}`); got != 200 {
		t.Fatalf("status %d", got)
	}
	if got := b.productStates(); got != "unavailable: shop=operational blog=unavailable" {
		t.Errorf("corrected: %s", got)
	}
	products := b.products().Products
	if !products[0].Since.IsZero() || time.Since(products[1].Since) > time.Minute {
		t.Errorf("since: %+v", products)
	}
	team := b.team(bob)
	if p := team["shop"]; p.State != "operational" || p.Computed != "degraded" || p.Cause != "alert Slow" || p.Correction == nil || p.Correction.By != "alice" || p.Correction.Comment != "false alarm" {
		t.Errorf("shop = %+v, %+v", p, p.Correction)
	}
	_, page := b.ask("GET", "/ba-status/")
	_, view := b.ask("GET", statusAPI+"status")
	for _, secret := range []string{"alice", "false alarm", "Slow"} {
		if strings.Contains(page+view, secret) {
			t.Errorf("the customers see %q", secret)
		}
	}
	// The same state as the alerts: the problem started with them.
	if b.status(alice, "PUT", shop, `{"state":"degraded"}`); !b.products().Products[0].Since.Equal(time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("since: %+v", b.products().Products[0])
	}

	// The alerts decide again after the end, or once someone removes the correction.
	b.status(alice, "PUT", shop, `{"state":"unavailable","until":"`+in(3*time.Second)+`"}`)
	if got := b.productStates(); got != "unavailable: shop=unavailable blog=unavailable" {
		t.Errorf("until: %s", got)
	}
	b.waitStates("unavailable: shop=degraded blog=unavailable")
	if p := b.team(bob)["shop"]; p.Correction != nil {
		t.Errorf("it is over: %+v", p.Correction)
	}

	// They are in the directory, which only its owner can read.
	data, err := os.ReadFile(filepath.Join(storage, "corrections.json"))
	if err != nil || !strings.Contains(string(data), `"blog":{"correction":{"state":"unavailable"`) {
		t.Errorf("saved: %v %s", err, data)
	}
	if info, err := os.Stat(storage); err != nil || info.Mode().Perm() != 0o700 {
		t.Errorf("directory: %v %v", info, err)
	}
	b.configure(config("storage_path: elsewhere"))
	b.reloadFails("a restart is needed to change storage_path")
	b.configure(config("storage_path: " + storage))

	// If it cannot be saved, nothing changes.
	if err := os.Mkdir(filepath.Join(storage, "corrections.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := b.status(alice, "DELETE", blog, ""); got != 503 {
		t.Errorf("not saved: status %d", got)
	}
	if got := b.productStates(); got != "unavailable: shop=degraded blog=unavailable" {
		t.Errorf("not saved: %s", got)
	}
	if err := os.Remove(filepath.Join(storage, "corrections.json.tmp")); err != nil {
		t.Fatal(err)
	}
	if got := b.status(alice, "DELETE", blog, ""); got != 200 {
		t.Errorf("removed: status %d", got)
	}
	if got := b.productStates(); got != "degraded: shop=degraded blog=operational" {
		t.Errorf("removed: %s", got)
	}
	if logs := b.logs.String(); !strings.Contains(logs, "correction set") || !strings.Contains(logs, "by=alice") || !strings.Contains(logs, "correction removed") {
		t.Errorf("logs: %s", logs)
	}
}

func (b *board) reloadFails(want string) {
	b.t.Helper()
	b.signal()
	waitFor(b.t, "the refusal", func() bool { return strings.Contains(b.logs.String(), want) })
}

// What is saved is used at the next start.
func TestStatusCorrectionsRestart(t *testing.T) {
	server := newFakeServer(t, "[]")
	directory := t.TempDir()
	saved := `{"version":1,"savedAt":"2026-01-01T00:00:00Z","data":{
"shop":{"changedAt":"2026-01-01T00:00:00Z","correction":{"state":"degraded","comment":"","by":"alice","at":"2026-01-01T00:00:00Z"}},
"blog":{"changedAt":"2026-01-01T00:00:00Z","correction":{"state":"degraded","until":"2026-01-02T00:00:00Z","comment":"","by":"alice","at":"2026-01-01T00:00:00Z"}},
"gone":{"changedAt":"2026-01-01T00:00:00Z","correction":{"state":"degraded","at":"2026-01-01T00:00:00Z"}}}}`
	if err := os.WriteFile(filepath.Join(directory, "corrections.json"), []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	config := `servers: [{name: a, url: "` + server.URL + `/prefix"}]
products: [{name: shop, degraded: [{matchers: [a=b]}]}, {name: blog, degraded: [{matchers: [a=b]}]}]
storage_path: ` + directory + "\n"
	users := `accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"

	b := startProgram(t, status.Run, config+users)
	b.waitStates("degraded: shop=degraded blog=operational")

	// Without accounts nor passwords, anyone could change the page: nobody can, and nothing is read.
	open := startProgram(t, status.Run, config)
	open.waitStates("operational: shop=operational blog=operational")
	for _, request := range [][2]string{{"GET", "team"}, {"GET", "session"}, {"PUT", "corrections/shop"}, {"DELETE", "corrections/shop"}} {
		if response, body := open.logged(nil, request[0], statusAPI+request[1], `{"state":"degraded"}`); response.StatusCode != 403 || !strings.Contains(body, "add accounts") {
			t.Errorf("%v: status %d: %s", request, response.StatusCode, body)
		}
	}

	// The users of web can too, and the page of the customers stays open.
	other := t.TempDir()
	basic := startProgram(t, status.Run, strings.Replace(config, directory, other, 1), `, basic_auth_users: {sam: "`+hashed(t, "hello")+`"}`)
	for path, want := range map[string]int{"/ba-status/": 200, statusAPI + "status": 200, "/ba-status/team": 401, statusAPI + "team": 401, statusAPI + "session": 401} {
		if got := basic.status(nil, "GET", path, ""); got != want {
			t.Errorf("%s: status %d, want %d", path, got, want)
		}
	}
	basic.user, basic.passwd = "sam", "hello"
	if response, body := basic.ask("GET", statusAPI+"session"); response.StatusCode != 200 || body != `{"accounts":false,"canEdit":true,"user":"sam","audit":true}`+"\n" {
		t.Errorf("session: status %d: %s", response.StatusCode, body)
	}
	if response, _ := basic.ask("DELETE", statusAPI+"corrections/shop"); response.StatusCode != 200 {
		t.Errorf("remove: status %d", response.StatusCode)
	}
}

func TestStatusPrivatePage(t *testing.T) {
	server := newFakeServer(t, "[]")
	b := startProgram(t, status.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]
products: [{name: shop, degraded: [{matchers: [a=b]}]}]
page: {public: false}
accounts: {users: [{name: bob, password_hash: "`+hashed(t, "two")+`"}]}
`)
	for path, want := range map[string]int{"/ba-status/": 401, statusAPI + "status": 401, "/ba-status/team": 200, "/ba-status/status.css": 200, statusAPI + "team": 401} {
		response, body := b.ask("GET", path)
		if response.StatusCode != want || strings.Contains(body, "Unknown") || strings.Contains(body, "shop") {
			t.Errorf("%s: status %d, want %d", path, response.StatusCode, want)
		}
		if path == "/ba-status/" && response.Header.Get("WWW-Authenticate") == "" {
			t.Error("the browser cannot ask for a password")
		}
	}
	b.user, b.passwd = "bob", "two"
	if response, body := b.ask("GET", "/ba-status/"); response.StatusCode != 200 || !strings.Contains(body, "shop") {
		t.Errorf("logged in: status %d", response.StatusCode)
	}
}

// Changing only the end of a correction must not change when the problem started for the customers.
func TestStatusCorrectionSince(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	users := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	b := startProgram(t, status.Run, users+shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	ann := b.statusLogin("ann", "one")
	put := func(until time.Duration) time.Time {
		if got := b.status(ann, "PUT", statusAPI+"corrections/shop", `{"state":"unavailable","until":"`+in(until)+`"}`); got != 200 {
			t.Fatalf("status %d", got)
		}
		return b.products().Products[0].Since
	}
	first := put(time.Hour)
	time.Sleep(1100 * time.Millisecond) // The page has seconds.
	if second := put(2 * time.Hour); !second.Equal(first) {
		t.Errorf("unavailable since %s, then, with a later end, since %s", first, second)
	}
}
