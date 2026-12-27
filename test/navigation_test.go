package test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/action"
	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/display"
	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/inventory"
	"github.com/bealerted/bealerted/internal/status"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const twoLinks = `, navigation: [{title: Alerts, url: 'https://a.example.com/'}, {title: Incidents, url: 'https://a.example.com/ba-incident/?a=b#/c'}]`

func (b *board) links(path string) string {
	b.t.Helper()
	response, body := b.ask("GET", path)
	if response.StatusCode != 200 {
		return fmt.Sprint(response.StatusCode)
	}
	var bar webconfig.Navigation
	if err := json.Unmarshal([]byte(body), &bar); err != nil || bar.Links == nil {
		b.t.Fatalf("%s: %v", body, err)
	}
	texts := []string{}
	for _, l := range bar.Links {
		texts = append(texts, l.Title+" "+l.URL)
	}
	return strings.Join(texts, ", ")
}

func TestNavigationPrograms(t *testing.T) {
	const want = "Alerts https://a.example.com/, Incidents https://a.example.com/ba-incident/?a=b#/c"
	s := newSite(t)
	servers := fmt.Sprintf("servers: [{name: main, url: %q}]\n", s.URL)
	for name, one := range map[string]struct {
		run    command.Runner
		config string
	}{
		"ba-dashboard": {dashboard.Run, servers},
		"ba-incident":  {incident.Run, servers + fmt.Sprintf("database: {path: %q}\n", filepath.Join(t.TempDir(), "a.db"))},
		"ba-inventory": {inventory.Run, fmt.Sprintf("services: [{name: a, version: {url: %q}}]\n", s.URL)},
		"ba-action":    {action.Run, servers + fmt.Sprintf("storage_path: %q\n", t.TempDir()) + "actions: [{name: a, when: [{matchers: ['a=b']}], command: [/bin/true]}]\n"},
	} {
		t.Run(name, func(t *testing.T) {
			b := startProgram(t, one.run, one.config, `, basic_auth_users: {ann: "`+hashed(t, "one")+`"}`+twoLinks)
			path := "/api/" + name + "/v1/navigation"
			if got := b.links(path); got != "401" {
				t.Errorf("without a password: %s", got)
			}
			b.user, b.passwd = "ann", "one"
			if got := b.links(path); got != want {
				t.Errorf("links = %s", got)
			}
			// A reload is enough.
			b.configure(one.config, `, basic_auth_users: {ann: "`+hashed(t, "one")+`"}`)
			b.reload()
			if got := b.links(path); got != "" {
				t.Errorf("after the reload: %s", got)
			}
		})
	}
}

// TestNavigationStatus: the customers must not know the addresses of the team.
func TestNavigationStatus(t *testing.T) {
	s := newSite(t)
	config := fmt.Sprintf("servers: [{name: main, url: %q}]\nstorage_path: ''\nproducts: [{name: shop, unavailable: [{matchers: [a=b]}]}]\n", s.URL)
	const path = "/api/ba-status/v1/navigation"
	open := startProgram(t, status.Run, config, twoLinks)
	if got := open.links(path); got != "403" {
		t.Errorf("without any account: %s", got)
	}
	b := startProgram(t, status.Run, config+`accounts: {users: [{name: ann, password_hash: "`+hashed(t, "one")+"\"}]}\n", twoLinks)
	if got := b.links(path); got != "401" {
		t.Errorf("a customer: %s", got)
	}
	for _, page := range []string{"/ba-status/", "/api/ba-status/v1/status", "/ba-status/team", "/ba-status/status.js"} {
		if _, body := b.ask("GET", page); strings.Contains(body, "a.example.com") {
			t.Errorf("%s has the links of the team", page)
		}
	}
	b.user, b.passwd = "ann", "one"
	if got := b.links(path); !strings.HasPrefix(got, "Alerts https://a.example.com/, ") {
		t.Errorf("the team: %s", got)
	}
}

func TestNavigationCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.yml")
	many := strings.TrimSuffix(strings.Repeat("{title: a, url: 'http://a'}, ", 21), ", ")
	for content, want := range map[string]string{
		"[]": "", "": "",
		"[{title: ' Alertes é ', url: 'http://localhost:8880'}]": "",
		"[{title: a}]":                                                "url is required",
		"[{url: 'http://a'}]":                                         "title is required",
		"[{title: ' ', url: 'http://a'}]":                             "invalid title",
		"[{title: \"a\\nb\", url: 'http://a'}]":                       "invalid title",
		"[{title: " + strings.Repeat("é", 41) + ", url: 'http://a'}]": "invalid title, want from 1 to 40",
		"[{title: a, url: 'http://a'}, {title: a, url: 'http://b'}]":  `navigation has the title "a" twice`,
		"[{title: a, url: 'javascript:alert(1)'}]":                    "invalid url in navigation",
		"[{title: a, url: '//a/b'}]":                                  "invalid url in navigation",
		"[{title: a, url: 'https://ann:hidden@a'}]":                   "invalid url in navigation",
		"[{title: a, url: 'http://a', target: b}]":                    `unknown field "target" in navigation`,
		"[a]":            "navigation must be a mapping",
		"a":              "navigation must be a list",
		"[" + many + "]": "navigation has more than 20 links",
	} {
		config := "servers: [{name: a, url: 'http://a'}]\nweb: {navigation: " + content + "}\n"
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code := dashboard.Run(t.Context(), []string{"check", "--config", path}, "1", logs, logs)
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) || strings.Contains(logs.String(), "hidden") {
			t.Errorf("%s: code %d, %s", content, code, logs)
		}
	}
	// Nobody can click on a screen.
	if err := os.WriteFile(path, []byte("servers: [{name: a, url: 'http://a'}]\nweb: {navigation: [{title: a, url: 'http://a'}]}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &safeBuffer{}
	if code := display.Run(t.Context(), []string{"check", "--config", path}, "1", logs, logs); code != 1 || !strings.Contains(logs.String(), "navigation is not for this program") {
		t.Errorf("ba-display: code %d, %s", code, logs)
	}
}

func TestNavigationUI(t *testing.T) {
	r := startProgram(t, bealertedProgram, ownRoutes, twoLinks)
	if got := r.links("/api/ui/v1/navigation"); got != "Alerts https://a.example.com/, Incidents https://a.example.com/ba-incident/?a=b#/c" {
		t.Errorf("links = %s", got)
	}
	r.configure(ownRoutes+"features: {web_interface: false}\n", twoLinks)
	r.reload()
	if got := r.links("/api/ui/v1/navigation"); got != "404" {
		t.Errorf("without ba-ui: %s", got)
	}
}
