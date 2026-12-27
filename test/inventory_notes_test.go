package test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/inventory"
)

// notes asks the release notes of a service, and returns the status and the answer.
func (b *board) notes(service string) (int, inventory.Notes, string) {
	b.t.Helper()
	response, body := b.ask("GET", inventoryAPI+"notes?service="+url.QueryEscape(service))
	var n inventory.Notes
	if err := json.Unmarshal([]byte(body), &n); err != nil {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return response.StatusCode, n, body
}

// noteLine writes the versions on a line, such as "1.2=text 1.1!none".
func noteLine(n inventory.Notes) string {
	var all []string
	for _, v := range n.Versions {
		if v.Missing != "" {
			all = append(all, v.Version+"!"+v.Missing)
		} else {
			all = append(all, v.Version+"="+strings.ReplaceAll(v.Text, "\n", "|"))
		}
	}
	return strings.Join(all, " ")
}

func gitHubTags(tags ...string) string {
	var list []string
	for _, tag := range tags {
		list = append(list, `{"ref":"refs/tags/`+tag+`"}`)
	}
	return "[" + strings.Join(list, ",") + "]"
}

func gitHubRelease(tag, text, more string) string {
	body, _ := json.Marshal(text)
	return fmt.Sprintf(`{"tag_name":%q,"html_url":"https://github.com/acme/app/releases/tag/%s","published_at":"2026-12-01T10:00:00Z","body":%s%s}`, tag, tag, body, more)
}

func TestInventoryNotes(t *testing.T) {
	version := newProjects(t, map[string]string{"/v": "1.2.0", "/latest": "1.9.0", "/strange": "none"})
	var refuse atomic.Bool
	long := strings.Repeat("é", 40000)
	server := newForge(t, func(w http.ResponseWriter, r *http.Request) {
		answer := ""
		switch path, page := r.URL.Path, r.URL.Query().Get("page"); path {
		case "/repos/acme/app/releases":
			answer = "[" + strings.Join([]string{
				gitHubRelease("v1.4.1", "\r\n<!-- for\nthe team -->Fix <b>it</b>\r\n\r\n\r\n\r\n- a\u202eb\x07 [x](https://example.com)", ""),
				gitHubRelease("v2.0.0-rc1", "early", ""),
				gitHubRelease("v1.9.0", "not final", `,"prerelease":true`),
				gitHubRelease("v1.8.0", "not published", `,"draft":true`),
				gitHubRelease("v1.10.0", "ten", ""),
				gitHubRelease("v1.10.0-cluster", "variant", ""),
				gitHubRelease("chart-1.5.0", "chart", ""),
				gitHubRelease("v1.3.0", "", ""),
				gitHubRelease("v1.2.0", "runs", ""),
				gitHubRelease("v1.4.0", long, ""),
			}, ",") + "]"
		case "/repos/acme/app/git/matching-refs/tags/":
			answer = gitHubTags("v1.10.0", "v1.10.0-cluster", "v1.11.0-cluster", "v1.4.1", "v1.4.0", "v1.3.1", "v1.3.0", "v1.9.0", "v1.2.0", "v1.1.0", "v2.0.0-rc1", "nightly", "tool/v1.6.0", "v3.0.0")
		case "/repos/acme/many/git/matching-refs/tags/":
			answer = gitHubTags("v1.500.0", "v1.3.0", "v1.4.0", "v1.5.0")
		case "/repos/acme/many/releases": // Five hundred, and more.
			n, _ := strconv.Atoi(page)
			var list []string
			for i := range 100 {
				list = append(list, gitHubRelease(fmt.Sprintf("v1.%d.0", 600-n*100-i), "x", ""))
			}
			answer = "[" + strings.Join(list, ",") + "]"
		case "/repos/acme/many/releases/tags/v1.4.0":
			answer = gitHubRelease("v1.4.0", "four", "")
		case "/repos/acme/many/releases/tags/v1.5.0":
			answer = gitHubRelease("v1.5.0", "candidate", `,"prerelease":true`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		if refuse.Load() {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}
		_, _ = io.WriteString(w, answer)
	})
	service := func(name, at, latest string) string {
		return fmt.Sprintf("  - {name: %s, version: {url: %q}, latest: {%s}}\n", name, version.URL+at, latest)
	}
	head := `github: {url: "` + server.URL + `", bearer_token: hidden-token}` + "\n"
	services := "services:\n" +
		service("app", "/v", "github: acme/app") + service("chosen", "/v", `github: acme/app, pattern: '^v(1\.[0-9]+\.[0-9]+)$'`) + service("many", "/v", "github: acme/many") +
		service("page", "/v", `url: "`+version.URL+`/latest"`) + service("strange", "/strange", "github: acme/app")
	b := startProgram(t, inventory.Run, head+services)
	waitFor(t, "the versions", func() bool {
		all := b.inventory()
		return all["app"].State == inventory.Update && all["chosen"].State == inventory.Update && all["many"].State == inventory.Update && all["page"].State == inventory.Update && all["strange"].Reason != ""
	})
	// With a token, they are read in advance, once for the services that are the same program.
	waitFor(t, "the notes", func() bool {
		return server.asked("app/git/matching-refs") == 2 && server.asked("many/releases/tags/v1.3.0") == 1
	})
	for name, want := range map[string]bool{"app": true, "many": true, "page": false, "strange": false} {
		if got := b.inventory()[name].Notes; got != want {
			t.Errorf("%s: notes = %v", name, got)
		}
	}

	status, n, _ := b.notes("app")
	// v1.9.0 is not final, and v1.3.1 only has a tag.
	want := "v1.10.0=ten chart-1.5.0=chart v1.4.1=Fix <b>it</b>||- ab [x](https://example.com) v1.4.0=" + strings.Repeat("é", 32768) + " v1.3.1!none v1.3.0!none"
	if got := noteLine(n); status != 200 || got != want {
		t.Errorf("status %d: %.300s", status, got)
	}
	if n.Running != "1.2.0" || n.Latest != "v1.10.0" || n.Warning != "" || len(n.Versions[3].Text) != 64<<10 || !n.Versions[3].Cut || n.Versions[4].Link != "https://github.com/acme/app/releases/tag/v1.3.1" || n.Versions[0].PublishedAt.IsZero() {
		t.Errorf("notes = %.600s", fmt.Sprintf("%+v", n))
	}
	if _, n, _ := b.notes("chosen"); !strings.HasPrefix(noteLine(n), "1.10.0=ten 1.4.1=") || strings.Contains(noteLine(n), "chart") {
		t.Errorf("chosen = %.200s", noteLine(n))
	}
	// Nothing more is asked.
	before := server.asked("")
	b.notes("app")
	b.notes("many")
	if after := server.asked(""); after != before {
		t.Errorf("%d requests more", after-before)
	}

	// The few that are left are asked one by one, without the next pages.
	_, n, _ = b.notes("many")
	if got := noteLine(n); !strings.HasPrefix(got, "v1.500.0=x v1.499.0=x ") || !strings.HasSuffix(got, " v1.401.0=x v1.4.0=four v1.3.0!none") {
		t.Errorf("many = %.100s ... %s", got, got[max(0, len(got)-100):])
	}
	if n := server.asked("/repos/acme/many/releases?"); n != 2 { // One of them is for the latest version.
		t.Errorf("%d pages", n)
	}

	for name, want := range map[string]string{"gone": "404 this service does not exist", "page": "404 ba-inventory does not read the release notes", "strange": "409 the versions of this service are unknown"} {
		if status, _, body := b.notes(name); !strings.HasPrefix(fmt.Sprintf("%d %s", status, strings.TrimPrefix(body, `{"error":"`)), want) {
			t.Errorf("%s: status %d: %s", name, status, body)
		}
	}
	version.set("/v", "1.4.0")
	waitFor(t, "the next version", func() bool { return b.inventory()["app"].Running[0].Version == "1.4.0" })
	if _, n, _ := b.notes("app"); len(n.Versions) != 3 || n.Running != "1.4.0" {
		t.Errorf("notes = %.300s", noteLine(n))
	}
	if after := server.asked("matching-refs"); after != 3 { // They were already there.
		t.Errorf("%d requests", after)
	}
	version.set("/v", "1.10.0")
	waitFor(t, "the last version", func() bool { return b.inventory()["app"].State == inventory.Current })
	if status, n, _ := b.notes("app"); status != 200 || len(n.Versions) != 0 || b.inventory()["app"].Notes {
		t.Errorf("status %d: %s", status, noteLine(n))
	}
	refuse.Store(true)
	version.set("/v", "1.3.0")
	waitFor(t, "the previous version", func() bool { return b.inventory()["app"].State == inventory.Update })
	waitFor(t, "the failure", func() bool { return strings.Contains(b.logs.String(), "the release notes cannot be read") })
	if status, _, body := b.notes("app"); status != 502 || !strings.Contains(body, "the release notes cannot be read: GitHub accepts no more requests until ") {
		t.Errorf("status %d: %s", status, body)
	}
	if strings.Contains(b.logs.String(), "hidden-token") {
		t.Error("the token is in the log")
	}

	b.configure("release_notes: false\n" + head + services)
	b.reload()
	if status, _, body := b.notes("app"); status != 404 || b.inventory()["app"].Notes {
		t.Errorf("status %d: %s", status, body)
	}
}

// Without a token, they are only read when someone asks. A failure keeps those of before.
func TestInventoryNotesOnDemand(t *testing.T) {
	version := newProjects(t, map[string]string{"/v": "1.2.0"})
	var refuse atomic.Bool
	server := newForge(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case refuse.Load():
			w.WriteHeader(http.StatusBadGateway)
		case strings.HasSuffix(r.URL.Path, "/releases"):
			_, _ = io.WriteString(w, "["+gitHubRelease("v1.4.0", "four", "")+","+gitHubRelease("v1.3.0", "three", "")+"]")
		default:
			_, _ = io.WriteString(w, gitHubTags("v1.4.0", "v1.3.0"))
		}
	})
	config := `github: {url: "` + server.URL + `"}` + "\n" + latestOf(version.URL+"/v", map[string]string{"app": "github: acme/app"})
	b := startProgram(t, inventory.Run, config)
	waitFor(t, "the versions", func() bool { return b.inventory()["app"].Notes })
	time.Sleep(200 * time.Millisecond)
	if n := server.asked("matching-refs"); n != 0 {
		t.Errorf("%d requests", n)
	}
	if status, n, _ := b.notes("app"); status != 200 || noteLine(n) != "v1.4.0=four v1.3.0=three" || time.Since(n.ReadAt).Abs() > time.Minute {
		t.Errorf("status %d: %+v", status, n)
	}
	refuse.Store(true)
	version.set("/v", "1.1.0") // It goes back: older notes are missing.
	waitFor(t, "the older version", func() bool { return b.inventory()["app"].Running[0].Version == "1.1.0" })
	if status, n, _ := b.notes("app"); status != 200 || noteLine(n) != "v1.4.0=four v1.3.0=three" || n.Running != "1.2.0" || !strings.Contains(n.Error, "HTTP status 502") {
		t.Errorf("status %d: %+v", status, n)
	}
	// A reload keeps them.
	b.configure(config)
	b.reload()
	if status, n, _ := b.notes("app"); status != 200 || len(n.Versions) != 2 || n.Error == "" {
		t.Errorf("status %d: %+v", status, n)
	}
	version.set("/v", "1.3.0")
	waitFor(t, "the newer version", func() bool { return b.inventory()["app"].Running[0].Version == "1.3.0" })
	if status, n, _ := b.notes("app"); status != 200 || noteLine(n) != "v1.4.0=four" || n.Error != "" {
		t.Errorf("status %d: %+v", status, n)
	}
}

func TestInventoryNotesForges(t *testing.T) {
	version := newProjects(t, map[string]string{"/v": "1.0.0"})
	next := func(w http.ResponseWriter, r *http.Request, page int) {
		query := r.URL.Query()
		query.Set("page", strconv.Itoa(page))
		w.Header().Set("Link", `<https://elsewhere.example.com/x?`+query.Encode()+`>; rel="next"`)
	}
	server := newForge(t, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		answer := ""
		switch path := r.URL.EscapedPath(); path {
		case "/api/v4/projects/a%2Fb/releases":
			answer = `[{"tag_name":"v3.0.0","upcoming_release":true,"description":"later"},{"tag_name":"v1.2.0","description":"two","released_at":"2026-12-01T10:00:00Z","_links":{"self":"https://lab.example.com/a/b/-/releases/v1.2.0"}}]`
		case "/api/v4/projects/a%2Fb/repository/tags": // The highest ones are first: the next page is not needed.
			next(w, r, 2)
			answer = `[{"name":"v1.2.0"},{"name":"v1.1.0"},{"name":"v0.9.0"}]`
			if page == 2 {
				t.Error("the second page is read")
			}
		case "/api/v1/repos/a/b/releases":
			if page < 2 {
				next(w, r, 2)
				answer = `[{"tag_name":"v1.5.0","body":"five","html_url":"https://tea.example.com/a/b/releases/tag/v1.5.0"}]`
			} else {
				answer = `[{"tag_name":"v1.4.0","body":"four"}]`
			}
		case "/api/v1/repos/a/b/tags":
			if page < 2 {
				next(w, r, 2)
				answer = `[{"name":"v1.3.0"},{"name":"v1.5.0"}]`
			} else {
				answer = `[{"name":"v1.4.0"},{"name":"v1.2.0"}]`
			}
		case "/api/v1/repos/a/b/releases/tags/v1.4.0":
			answer = `{"tag_name":"v1.4.0","body":"four"}`
		case "/api/v1/repos/a/endless/releases":
			next(w, r, max(page, 1)+1)
			answer = `[{"tag_name":"v2.0.0","body":"new"}` + strings.Repeat(`,{"tag_name":"v1.0.0"}`, 99) + `]`
		case "/api/v1/repos/a/endless/tags":
			next(w, r, max(page, 1)+1)
			answer = `[{"name":"v1.0.0"}` + strings.Repeat(`,{"name":"v1.0.0"}`, 88)
			for i := range 11 { // One more than what is asked one by one.
				answer += fmt.Sprintf(`,{"name":"v1.1.%d"}`, i)
			}
			answer += "]"
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, answer)
	})
	b := startProgram(t, inventory.Run, latestOf(version.URL+"/v", map[string]string{
		"lab": `gitlab: "` + server.URL + `/a/b"`, "tea": `gitea: "` + server.URL + `/a/b"`, "endless": `gitea: "` + server.URL + `/a/endless"`,
	}))
	want := map[string]string{"lab": "v1.2.0=two v1.1.0!none", "tea": "v1.5.0=five v1.4.0=four v1.3.0!none v1.2.0!none", "endless": "v2.0.0=new v1.1.10!unread v1.1.9!unread v1.1.8!unread v1.1.7!unread v1.1.6!unread v1.1.5!unread v1.1.4!unread v1.1.3!unread v1.1.2!unread v1.1.1!unread v1.1.0!unread"}
	waitFor(t, "the versions", func() bool {
		for _, s := range b.inventory() {
			if !s.Notes {
				return false
			}
		}
		return true
	})
	for name, line := range want {
		status, n, body := b.notes(name)
		if got := noteLine(n); status != 200 || got != line || (n.Warning != "") != (name == "endless") {
			t.Errorf("%s: status %d: %s, want %s: %.300s", name, status, got, line, body)
		}
	}
	if _, n, _ := b.notes("lab"); n.Versions[1].Link != "https://lab.example.com/a/b/-/releases/v1.1.0" || n.Versions[0].PublishedAt.IsZero() {
		t.Errorf("notes = %+v", n)
	}
}
