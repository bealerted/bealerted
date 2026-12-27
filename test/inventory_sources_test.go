package test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/inventory"
)

// forge is a server that answers like GitLab, Gitea or a registry: a function gives the answers.
type forge struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	answer   func(w http.ResponseWriter, r *http.Request)
}

func newForge(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *forge {
	t.Helper()
	f := &forge{answer: answer}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.URL.EscapedPath()+"?"+r.URL.RawQuery+" "+r.Header.Get("Authorization"))
		answer := f.answer
		f.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *forge) host() string { return strings.TrimPrefix(f.URL, "http://") }

func (f *forge) asked(text string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, one := range f.requests {
		if strings.Contains(one, text) {
			n++
		}
	}
	return n
}

// latestOf writes the services whose latest versions are asked, and version is what runs.
func latestOf(version string, all map[string]string) string {
	text := "services:\n"
	for name, latest := range all {
		text += fmt.Sprintf("  - {name: %s, version: {url: %q}, latest: {%s}}\n", name, version, latest)
	}
	return text
}

// waitLatest compares the latest version of each service, or the error if it starts with "!".
func (b *board) waitLatest(want map[string]string) {
	b.t.Helper()
	waitFor(b.t, "the latest versions", func() bool {
		for _, s := range b.inventory() {
			if s.LatestCheck.ReadAt.IsZero() && s.LatestCheck.Error == "" {
				return false
			}
		}
		return true
	})
	all := b.inventory()
	for name, line := range want {
		s := all[name]
		got := "!" + s.LatestCheck.Error
		if s.LatestCheck.Error == "" && s.Latest != nil {
			got = strings.TrimSpace(s.Latest.Version + " " + s.Latest.Link)
		}
		if got != line && (line[0] != '!' || !strings.Contains(got, line[1:])) {
			b.t.Errorf("%s: %s, want %s", name, got, line)
		}
	}
}

func TestInventoryForges(t *testing.T) {
	version := newProjects(t, map[string]string{"/v": "1.0.0"})
	next := func(w http.ResponseWriter, r *http.Request, page string) {
		query := r.URL.Query()
		query.Set("page", page)
		// The host is another one: it must not be used.
		w.Header().Set("Link", `<https://elsewhere.example.com/x?`+query.Encode()+`>; rel="next", <https://elsewhere.example.com/x?page=9>; rel="last"`)
	}
	lab := newForge(t, func(w http.ResponseWriter, r *http.Request) {
		answer := ""
		switch path := r.URL.EscapedPath(); path {
		case "/git/api/v4/projects/group%2Fsub%2Fapp/releases":
			answer = `[{"tag_name":"v3.0.0","upcoming_release":true},{"tag_name":"v2.0.0-rc1"},
				{"tag_name":"v1.9.0","released_at":"2026-12-02T10:00:00Z","_links":{"self":"https://lab.example.com/v1.9.0"}},{"tag_name":"v1.10.0","released_at":"2026-12-01T10:00:00Z","_links":{"self":"https://lab.example.com/v1.10.0"}}]`
		case "/git/api/v4/projects/group%2Ftags/releases":
			answer = "[]"
		case "/git/api/v4/projects/group%2Fhidden/releases", "/git/api/v4/projects/group%2Fclosed/releases", "/git/api/v4/projects/group%2Fclosed/repository/tags":
			w.WriteHeader(http.StatusForbidden)
		case "/git/api/v4/projects/group%2Ftags/repository/tags", "/git/api/v4/projects/group%2Fhidden/repository/tags":
			if r.URL.Query().Get("order_by") != "version" || r.URL.Query().Get("sort") != "desc" {
				t.Errorf("tags: %s", r.URL)
			}
			// There is no end: the first ones are the highest.
			next(w, r, "2")
			answer = `[{"name":"v5.1.0-ee"},{"name":"v5.0.0-ee"}` + strings.Repeat(`,{"name":"v4.0.0-ee"}`, 98) + `]`
		case "/git/api/v4/projects/group%2Fmoved/releases":
			w.Header().Set("Location", "/other")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/git/api/v4/projects/group%2Fpage/releases":
			answer = "<html>"
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		_, _ = io.WriteString(w, answer)
	})
	tea := newForge(t, func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		answer := ""
		switch r.URL.Path {
		case "/api/v1/repos/acme/app/releases": // Two for each page, whatever is asked.
			if page < 2 {
				next(w, r, "2")
				answer = `[{"tag_name":"v2.0.0","prerelease":true},{"tag_name":"v9.0.0","draft":true}]`
			} else {
				answer = `[{"tag_name":"v1.4.0","html_url":"https://tea.example.com/v1.4.0","published_at":"2026-12-02T10:00:00Z"},{"tag_name":"v1.5.0-dev"}]`
			}
		case "/api/v1/repos/acme/tags/releases", "/api/v1/repos/acme/many/releases", "/api/v1/repos/acme/empty/releases", "/api/v1/repos/acme/empty/tags":
			answer = "[]"
		case "/api/v1/repos/acme/tags/tags":
			answer = `[{"name":"nightly"},{"name":"v1.2"}]`
		case "/api/v1/repos/acme/many/tags":
			next(w, r, strconv.Itoa(max(page, 1)+1))
			answer = `[{"name":"v1.2"}` + strings.Repeat(`,{"name":"v1.1"}`, 49) + `]`
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
		_, _ = io.WriteString(w, answer)
	})
	head := `sources:
  - {url: "` + lab.URL + `/git/", bearer_token: lab-token}
  - {url: "` + tea.URL + `", headers: ['X-Token: tea-token']}
`
	at := func(project string) string { return `gitlab: "` + lab.URL + "/git/group/" + project + `"` }
	on := func(project string) string { return `gitea: "` + tea.URL + "/acme/" + project + `"` }
	b := startProgram(t, inventory.Run, head+latestOf(version.URL+"/v", map[string]string{
		"app": at("sub/app"), "branch": at("sub/app") + `, pattern: '^v1\.9.*'`, "early": at("sub/app") + ", prereleases: true",
		"tags": at("tags"), "hidden": at("hidden"), "closed": at("closed"), "moved": at("moved"), "page": at("page"), "gone": at("gone"),
		"tea": on("app"), "tea-early": on("app") + ", prereleases: true", "tea-tags": on("tags"), "tea-many": on("many"), "tea-empty": on("empty"), "tea-private": on("private"),
	}))
	b.waitLatest(map[string]string{
		"app": "v1.10.0 https://lab.example.com/v1.10.0", "branch": "v1.9.0 https://lab.example.com/v1.9.0", "early": "v2.0.0-rc1", "tags": "v5.1.0-ee", "hidden": "v5.1.0-ee",
		"closed": "!the project does not show its versions", "moved": "!this project has another address now", "page": "!the answer is not the one of GitLab", "gone": "!404 Not Found: this project does not exist",
		"tea": "v1.4.0 https://tea.example.com/v1.4.0", "tea-early": "v2.0.0", "tea-tags": "v1.2", "tea-many": "!the project has too many tags", "tea-empty": "!no release nor tag", "tea-private": "!needs a token in sources",
	})
	if at := b.inventory()["app"].Latest.PublishedAt.Format(time.DateOnly); at != "2026-12-01" {
		t.Errorf("published on %s", at)
	}
	if n := lab.asked("sub%2Fapp/releases"); n != 1 { // Three services are the same project.
		t.Errorf("%d requests", n)
	}
	if all, own := lab.asked(""), lab.asked("Bearer lab-token"); own != all {
		t.Errorf("%d requests of %d have the token", own, all)
	}
	if tea.asked("lab-token") > 0 || strings.Contains(b.logs.String(), "-token") {
		t.Error("the token is elsewhere")
	}
}

// Each server is left alone once it refuses, even after a reload.
func TestInventorySourceLimit(t *testing.T) {
	version := newProjects(t, map[string]string{"/v": "1.0.0"})
	var header http.Header
	server := newForge(t, func(w http.ResponseWriter, _ *http.Request) {
		for name, values := range header {
			w.Header()[name] = values
		}
		w.WriteHeader(http.StatusTooManyRequests)
	})
	at := func(project string) string { return `gitlab: "` + server.URL + "/a/" + project + `"` }
	const refused = "the server accepts no more requests until "
	one := latestOf(version.URL+"/v", map[string]string{"one": at("one")})
	b := startProgram(t, inventory.Run, one)
	b.waitLatest(map[string]string{"one": "!" + refused}) // It does not tell how long.
	b.configure(one + strings.Replace(latestOf(version.URL+"/v", map[string]string{"two": at("two")}), "services:\n", "", 1))
	b.reload()
	b.waitLatest(map[string]string{"two": "!" + refused})
	if n := server.asked(""); n != 1 {
		t.Errorf("%d requests", n)
	}
	// With other settings, it is another account.
	server.mu.Lock()
	header = http.Header{"Retry-After": {"999999"}} // An hour at most.
	server.mu.Unlock()
	b.configure(`sources: [{url: "` + server.URL + `", bearer_token: x}]` + "\n" + one)
	b.reload()
	waitFor(t, "the other account", func() bool { return server.asked("Bearer x") == 1 })
	waitFor(t, "an hour at most", func() bool {
		until, err := time.Parse("15:04 UTC", strings.TrimPrefix(b.inventory()["one"].LatestCheck.Error, refused))
		if err != nil {
			return false
		}
		now := time.Now().UTC()
		left := (until.Hour()*60 + until.Minute() - now.Hour()*60 - now.Minute() + 1440) % 1440
		return left >= 58 && left <= 60
	})
}

func TestInventoryImages(t *testing.T) {
	version := newProjects(t, map[string]string{"/v": "1.0.0"})
	var registry *forge
	tokens := newForge(t, func(w http.ResponseWriter, r *http.Request) {
		if user, password, ok := r.BasicAuth(); ok && (user != "bob" || password != "secret-word") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Query().Get("service") != "test" {
			t.Errorf("service: %s", r.URL)
		}
		_, _ = io.WriteString(w, `{"access_token":"for `+r.URL.Query().Get("scope")+`"}`)
	})
	answer := func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v2/"), "/tags/list")
		realm := map[string]string{"evil": "ftp://x/", "empty-realm": ""}[name]
		if realm == "" && name != "empty-realm" {
			realm = tokens.URL + "/token"
		}
		if name != "open/app" && r.Header.Get("Authorization") != "Bearer for repository:"+name+":pull" || name == "refused" {
			w.Header().Add("WWW-Authenticate", `Basic realm="x"`)
			w.Header().Add("WWW-Authenticate", `Bearer realm="`+realm+`",service="test",scope="ignored"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		last := r.URL.Query().Get("last")
		text := map[string]string{
			"open/app": `["latest","1","2","20261227","1.4","1.4.0","1.4.0-alpine","1.5.0-rc1","9.9.9-debug","v1.3","sha-1234567","3-32bit"]`,
			"pages":    `["1.1.0"]`, "pages 1.1.0": `["1.12.0"]`, "pages 1.12.0": `["1.9.0"]`, "endless": `["1.0.0"]`, "endless 1.0.0": `["1.0.0"]`,
			"moving": `["latest","20261227"]`, "none": `null`, "strange": `{}`,
		}[strings.TrimSpace(name+" "+last)]
		if text == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if to := map[string]string{"pages": "1.1.0", "pages 1.1.0": "1.12.0", "endless": "1.0.0", "endless 1.0.0": "1.0.0"}[strings.TrimSpace(name+" "+last)]; to != "" {
			w.Header().Set("Link", `<https://elsewhere.example.com/v2/x/tags/list?n=1000&last=`+url.QueryEscape(to)+`>; rel="next"`)
		}
		_, _ = io.WriteString(w, `{"tags":`+text+`}`)
	}
	registry = newForge(t, answer)
	at := func(name string) string { return `image: "` + registry.host() + "/" + name + `"` }
	images := latestOf(version.URL+"/v", map[string]string{
		"app": at("open/app"), "alpine": at("open/app") + `, pattern: '^(.*)-alpine$'`, "early": at("open/app") + ", prereleases: true", "nothing": at("open/app") + ", pattern: x",
		"pages": at("pages"), "endless": at("endless"), "moving": at("moving"), "none": at("none"), "strange": at("strange"), "gone": at("gone"), "refused": at("refused"),
		"evil": at("evil"), "empty": at("empty-realm"),
	})
	b := startProgram(t, inventory.Run, `sources: [{url: "`+registry.URL+`"}]`+"\n"+images)
	b.waitLatest(map[string]string{
		"app": "1.4.0", "alpine": "1.4.0", "early": "1.5.0-rc1", "nothing": "!no tag that matches the pattern", "pages": "1.12.0", "endless": "!too many tags",
		"moving": "!no tag that is only a version, such as 1.2.3: pattern can choose", "none": "!no tag that is only a version", "strange": "!the answer is not the one of a registry",
		"gone": "!this image does not exist, or its registry needs an account", "refused": "!this image does not exist, or its registry needs an account",
		"evil": "!invalid address for its tokens", "empty": "!this image does not exist, or its registry needs an account",
	})
	if tokens.asked("Basic ") > 0 {
		t.Error("a password without any account")
	}

	// The password never goes to a server that the configuration does not name.
	account := func(more string) string {
		return `sources: [{url: "` + registry.URL + `", basic_auth: {username: bob, password: secret-word}` + more + `}]` + "\n" + latestOf(version.URL+"/v", map[string]string{"pages": at("pages")})
	}
	before := tokens.asked("")
	b.configure(account(""))
	b.reload()
	b.waitLatest(map[string]string{"pages": "!the registry wants the password to be sent to " + tokens.host() + ": write this host in token_server to accept it"})
	if n := tokens.asked(""); n != before {
		t.Errorf("%d requests to the other server", n-before)
	}
	b.configure(account(`, token_server: "` + tokens.host() + `"`))
	b.reload()
	b.waitLatest(map[string]string{"pages": "1.12.0"})
	if tokens.asked("Basic ") != 1 { // One token for all the pages.
		t.Errorf("tokens: %v", tokens.requests)
	}
	// A redirection does not send it elsewhere either.
	registry.mu.Lock()
	registry.answer = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, tokens.URL+"/stolen", http.StatusTemporaryRedirect)
	}
	registry.mu.Unlock()
	b.configure(strings.Replace(account(""), "bob", "eve", 1))
	b.reload()
	b.waitLatest(map[string]string{"pages": "!the registry redirects elsewhere, which does not receive the password"})
	if tokens.asked("/stolen") > 0 {
		t.Error("the redirection was followed")
	}
	if strings.Contains(b.logs.String(), "secret-word") {
		t.Error("the password is in the log")
	}
}
