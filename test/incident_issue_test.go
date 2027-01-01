package test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"

	"github.com/bealerted/bealerted/internal/incident"
)

// fakeTracker answers as GitHub, GitLab and Jira.
type fakeTracker struct {
	url        string
	mu         sync.Mutex
	visibility string
	// posts are the bodies received, and answer replaces the creation.
	posts  []string
	answer http.HandlerFunc
}

func (f *fakeTracker) set(visibility string, answer http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.visibility, f.answer = visibility, answer
}

func (f *fakeTracker) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.posts...)
}

func newFakeTracker(t *testing.T) *fakeTracker {
	f := &fakeTracker{visibility: "private"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer my-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		visibility, answer := f.visibility, f.answer
		n := len(f.posts) + 1
		if r.Method == http.MethodPost {
			f.posts = append(f.posts, r.URL.EscapedPath()+" "+string(body))
		}
		f.mu.Unlock()
		if r.Method == http.MethodPost && answer != nil {
			answer(w, r)
			return
		}
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
		}
		switch r.Method + " " + r.URL.EscapedPath() {
		case "GET /repos/example/app":
			_, _ = fmt.Fprintf(w, `{"private":%t,"visibility":%q,"html_url":"https://github.example.com/example/app"}`, visibility != "public", visibility)
		case "POST /repos/example/app/issues":
			_, _ = fmt.Fprintf(w, `{"number":%d,"html_url":"https://github.example.com/example/app/issues/%d"}`, n, n)
		case "GET /api/v4/projects/group%2Fsub%2Fapp":
			_, _ = fmt.Fprintf(w, `{"visibility":%q,"web_url":"https://gitlab.example.com/group/sub/app"}`, visibility)
		case "POST /api/v4/projects/group%2Fsub%2Fapp/issues":
			_, _ = fmt.Fprintf(w, `{"id":999,"iid":%d,"web_url":"javascript:alert(1)"}`, n)
		case "GET /jira/rest/api/2/project/OPS":
			_, _ = io.WriteString(w, `{"key":"OPS"}`)
		case "POST /jira/rest/api/2/issue":
			_, _ = fmt.Fprintf(w, `{"id":"1000","key":"OPS-%d","self":"x"}`, n)
		default:
			t.Errorf("%s %s", r.Method, r.URL)
		}
	}))
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

func (f *fakeTracker) configuration() string {
	return `issue_trackers:
  - {name: app, type: github, url: "` + f.url + `", project: example/app, labels: [incident, to do], bearer_token: my-secret}
  - {type: gitlab, url: "` + f.url + `", project: group/sub/app, labels: [incident, to do], bearer_token: my-secret}
  - {name: ops, type: jira, url: "` + f.url + `/jira", project: OPS, labels: [incident], issue_type: Bug, bearer_token: my-secret}
`
}

func (b *board) draft(id int64, tracker string) (int, incident.IssueDraft, string) {
	b.t.Helper()
	response, body := b.ask("GET", fmt.Sprintf("%sincidents/%d/issues/draft?zone=Europe/Paris&tracker=%s", incidentAPI, id, url.QueryEscape(tracker)))
	var draft incident.IssueDraft
	if err := json.Unmarshal([]byte(body), &draft); err != nil {
		b.t.Fatalf("%v: %s", err, body)
	}
	return response.StatusCode, draft, body
}

// issues waits for the results.
func (b *board) issues(id int64) string {
	b.t.Helper()
	var i incident.Incident
	waitFor(b.t, "the issues", func() bool {
		i = b.incident(id)
		for _, one := range i.Issues {
			if one.State == "creating" {
				return false
			}
		}
		return true
	})
	var list []string
	for _, one := range i.Issues {
		text := one.Tracker + " " + one.State
		for _, more := range []string{one.Reference, one.Link, one.Error} {
			if more != "" {
				text += " " + more
			}
		}
		list = append(list, text)
	}
	return strings.Join(list, "\n")
}

func TestIncidentIssue(t *testing.T) {
	testIncidentIssue(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`)
}

func testIncidentIssue(t *testing.T, database string) {
	const at = "2026-01-01T10:00:00Z"
	server := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"job":"issues","alertname":"disk_full"}`, at, free), fakeAlert(`{"job":"issues","alertname":"disk_full","host":"2"}`, at, free), fakeAlert("{\"job\":\"issues\",\"alertname\":\"a`b\"}", at, free))+"]")
	tracker := newFakeTracker(t)
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]`+"\nexternal_url: https://incidents.example.com/x/\ndatabase: "+database+"\n"+tracker.configuration())
	waitFor(t, "the alerts", func() bool { return len(b.incidentAlerts().Alerts) == 3 })
	page := b.incidentAlerts()
	if want := []incident.PageTracker{{Name: "app", Type: "github", Project: "example/app"}, {Name: "group/sub/app", Type: "gitlab", Project: "group/sub/app"}, {Name: "ops", Type: "jira", Project: "OPS"}}; !equalJSON(t, page.Trackers, want) {
		t.Errorf("trackers = %+v", page.Trackers)
	}
	var keys []string
	for _, a := range page.Alerts {
		keys = append(keys, a.ID)
	}
	id := b.must("POST", "incidents", incident.Change{Title: "The secret *disk*", Level: "high", Alerts: keys}).ID
	path := fmt.Sprintf("incidents/%d/", id)
	b.must("POST", path+"messages", incident.Change{Status: "resolved"})
	if status, _, answer := b.call("PUT", path+"review", incident.Change{Summary: "It was **full**.", Cause: "Old {logs}"}); status != 200 {
		t.Fatal(answer)
	}
	for _, title := range []string{"Rotate *logs* [soon]", "dropped"} {
		if status, _, answer := b.call("POST", path+"tasks", incident.Change{Title: title, Person: "alex-the-person", Due: "2100-01-01"}); status != 200 {
			t.Fatal(answer)
		} else if title == "dropped" {
			var one incident.Task
			if err := json.Unmarshal([]byte(answer), &one); err != nil {
				t.Fatal(err)
			}
			b.task("PUT", fmt.Sprintf("tasks/%d", one.ID), incident.Change{Title: title, Person: "alex", Due: one.Due, State: "dropped", Version: one.Version})
		}
	}
	i := b.incident(id)
	zone, _ := time.LoadLocation("Europe/Paris")
	opened, resolved := i.CreatedAt.In(zone).Format("2006-01-02 15:04 MST"), i.ResolvedAt.In(zone).Format("2006-01-02 15:04 MST")

	t.Run("draft", func(t *testing.T) {
		link := fmt.Sprintf("https://incidents.example.com/x/ba-incident/#/incidents/%d", id)
		_, draft, body := b.draft(id, "app")
		text := draft.Text
		for _, want := range []string{"- **Level:** high\n", "- **Opened:** " + opened + "\n", "- **Resolved:** " + resolved + ", after ", "- **Alerts:** `a'b`, `disk_full`\n", "- **Incident:** " + link + "\n",
			"\n## What happened\n\nIt was **full**.\n", "\n## Cause\n\nOld {logs}\n", "\n## What to do next\n\n- [ ] Rotate \\*logs\\* \\[soon\\]"} {
			if !strings.Contains(text, want) {
				t.Errorf("no %q in %s", want, text)
			}
		}
		if draft.Title != "The secret *disk*" || draft.Visibility != "private" || draft.Link != "https://github.example.com/example/app/issues" || strings.Contains(body, "alex") || strings.Contains(body, "dropped") {
			t.Errorf("draft = %s", body)
		}
		_, draft, body = b.draft(id, "ops")
		for _, want := range []string{"* *Level:* high\n", "* *Alerts:* {{a'b}}, {{disk_full}}\n", "h2. What happened\n\nIt was **full**.\n", `* Rotate \*logs\* \[soon]`} {
			if !strings.Contains(draft.Text, want) {
				t.Errorf("no %q in %s", want, draft.Text)
			}
		}
		if draft.Visibility != "" || draft.Link != tracker.url+"/jira/browse/OPS" {
			t.Errorf("draft = %s", body)
		}
		tracker.set("internal", nil)
		if _, draft, _ = b.draft(id, "group/sub/app"); draft.Visibility != "internal" || draft.Title != "The secret *disk*" || draft.Link != "https://gitlab.example.com/group/sub/app/-/issues" {
			t.Errorf("draft = %+v", draft)
		}
		// Everyone reads it: nothing of what only the team knows.
		tracker.set("public", nil)
		for _, name := range []string{"app", "group/sub/app"} {
			_, draft, body = b.draft(id, name)
			if draft.Visibility != "public" || draft.Title != "" || !strings.HasPrefix(draft.Text, "- Started: "+opened+"\n- Resolved: "+resolved+", after ") || strings.Count(draft.Text, "\n") != 1 {
				t.Errorf("%s: %s", name, body)
			}
		}
		b.must("POST", path+"messages", incident.Change{Text: "a", Public: true, PublicTitle: "Slow pages"})
		if _, draft, _ = b.draft(id, "app"); draft.Title != "Slow pages" {
			t.Errorf("title = %q", draft.Title)
		}
		if status, _, body := b.draft(id, "other"); status != 400 || !strings.Contains(body, `unknown issue tracker \"other\"`) {
			t.Errorf("status %d: %s", status, body)
		}
		if status, _, body := b.draft(99999999, "app"); status != 404 {
			t.Errorf("status %d: %s", status, body)
		}
		tracker.set("private", nil)
	})

	t.Run("create", func(t *testing.T) {
		for _, name := range []string{"app", "group/sub/app", "ops"} {
			if got := b.must("POST", path+"issues", incident.Change{Tracker: name, Title: "Disk <b>", Text: "one\ntwo é"}); len(got.Issues) == 0 {
				t.Errorf("%+v", got)
			}
			b.issues(id)
		}
		// An address that a browser must not follow is not kept.
		want := "app created example/app#1 https://github.example.com/example/app/issues/1\ngroup/sub/app created group/sub/app#2\nops created OPS-3 " + tracker.url + "/jira/browse/OPS-3"
		if got := b.issues(id); got != want {
			t.Errorf("issues = %s", got)
		}
		wants := []string{
			`/repos/example/app/issues {"body":"one\ntwo é","labels":["incident","to do"],"title":"Disk \u003cb\u003e"}`,
			`/api/v4/projects/group%2Fsub%2Fapp/issues {"description":"one\ntwo é","labels":"incident,to do","title":"Disk \u003cb\u003e"}`,
			`/jira/rest/api/2/issue {"fields":{"description":"one\ntwo é","issuetype":{"name":"Bug"},"labels":["incident"],"project":{"key":"OPS"},"summary":"Disk \u003cb\u003e"}}`,
		}
		if got := tracker.received(); strings.Join(got, "\n") != strings.Join(wants, "\n") {
			t.Errorf("received %s", strings.Join(got, "\n"))
		}
		if got := incidentLog(b.incident(id)); !strings.Contains(got, "issue-created by alex: example/app#1: Disk <b>\nhttps://github.example.com/example/app/issues/1") {
			t.Errorf("log = %s", got)
		}
		if _, body := b.ask("GET", incidentAPI+path+"review.md"); !strings.Contains(body, "- **Issues:** example/app\\#1 <https://github.example.com/example/app/issues/1>, ") || strings.Contains(body, "issue-created") {
			t.Errorf("review = %s", body)
		}
		if _, body := b.ask("GET", incidentAPI+"audit?action=issue+created"); strings.Count(body, `"issue created"`) != 4 || !strings.Contains(body, `"issue":"OPS-3"`) {
			t.Errorf("audit = %s", body)
		}
		if _, body := b.ask("GET", incidentAPI+"public"); strings.Contains(body, "example/app") {
			t.Errorf("public = %s", body)
		}
	})

	t.Run("refused", func(t *testing.T) {
		n := len(tracker.received())
		created := b.incident(id).Issues[0].ID
		for _, one := range []struct {
			path   string
			change incident.Change
			status int
			want   string
		}{
			{"issues", incident.Change{Tracker: "app", Text: "a"}, 400, "a title is required"},
			{"issues", incident.Change{Tracker: "other", Title: "a"}, 400, "unknown issue tracker"},
			{"issues", incident.Change{Tracker: "app", Title: strings.Repeat("é", 201)}, 400, "the title must have 200 characters at most"},
			{fmt.Sprintf("issues/%d", created), incident.Change{Tracker: "app", Title: "a"}, 409, "already created"},
			{"issues/0", incident.Change{Tracker: "app", Title: "a"}, 404, "this issue does not exist"},
			{"issues/x", incident.Change{Tracker: "app", Title: "a"}, 404, "this issue does not exist"},
			{"issues/99999999", incident.Change{Tracker: "app", Title: "a"}, 404, "this issue does not exist"},
		} {
			if status, _, answer := b.call("POST", path+one.path, one.change); status != one.status || !strings.Contains(answer, one.want) {
				t.Errorf("%s: status %d, %s", one.path, status, answer)
			}
		}
		if status, _, _ := b.call("POST", "incidents/99999999/issues", incident.Change{Tracker: "app", Title: "a"}); status != 404 {
			t.Errorf("status %d", status)
		}
		if got := len(tracker.received()); got != n {
			t.Errorf("%d requests", got-n)
		}
	})
}

// What a tracker answers decides whether the issue may exist.
func TestIncidentIssueAnswers(t *testing.T) {
	tracker := newFakeTracker(t)
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+newFakeServer(t, "[]").URL+`/prefix"}]`+"\ndatabase: {path: \""+filepath.Join(t.TempDir(), "a.db")+"\"}\n"+tracker.configuration())
	reply := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for _, one := range []struct {
		tracker string
		answer  http.HandlerFunc
		want    string
	}{
		{"app", reply(410, `{"message":"Issues has been disabled in this repository."}`), "failed HTTP status 410 Gone: Issues has been disabled in this repository."},
		{"app", reply(422, `{"message":"Validation Failed","errors":[{"message":"too long"},{"field":"title","code":"missing"}]}`), "failed HTTP status 422 Unprocessable Entity: Validation Failed; too long; code: missing; field: title"},
		{"app", reply(403, `<html>my page</html>`), "failed HTTP status 403 Forbidden"},
		{"app", reply(404, `{"message":"Not Found"}`), "failed the project does not exist, or the token has no access to it"},
		{"app", reply(401, ""), "failed it refuses the token"},
		{"app", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/repositories/1/issues", http.StatusTemporaryRedirect)
		}, "failed it redirects to another address: the project may have another name now"},
		{"group/sub/app", reply(400, `{"message":{"title":["is too long"]}}`), "failed HTTP status 400 Bad Request: title: is too long"},
		{"ops", reply(400, `{"errorMessages":["a"],"errors":{"customfield_1":"Team is required."}}`), "failed HTTP status 400 Bad Request: a; customfield_1: Team is required."},
		{"app", reply(502, "bad gateway"), "unknown HTTP status 502 Bad Gateway"},
		{"app", reply(201, "<html>"), "unknown its answer is not the one of github: check its url"},
		{"ops", reply(200, "{}"), "unknown its answer is not the one of jira: check its url"},
		{"app", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "unknown EOF"},
	} {
		tracker.set("private", one.answer)
		n := len(tracker.received())
		id := b.must("POST", "incidents", incident.Change{Title: "a"}).ID
		b.must("POST", fmt.Sprintf("incidents/%d/issues", id), incident.Change{Tracker: one.tracker, Title: "a", Text: "typed"})
		if got := b.issues(id); got != one.tracker+" "+one.want {
			t.Errorf("%s, want %s", got, one.want)
		}
		if got := len(tracker.received()) - n; got != 1 {
			t.Errorf("%s: %d requests", one.want, got)
		}
		log, wrote := incidentLog(b.incident(id)), strings.HasPrefix(one.want, "unknown")
		if strings.Contains(log, "issue-unknown by alex: "+one.tracker+": a") != wrote || strings.Contains(log, "issue-created") {
			t.Errorf("%s: %s", one.want, log)
		}
	}
	// Again, with another text and another project.
	id := b.must("POST", "incidents", incident.Change{Title: "a"}).ID
	tracker.set("private", reply(500, ""))
	b.must("POST", fmt.Sprintf("incidents/%d/issues", id), incident.Change{Tracker: "app", Title: "a", Text: "typed"})
	b.issues(id)
	first := b.incident(id).Issues[0]
	if first.Title != "a" || first.Text != "typed" {
		t.Errorf("issue = %+v", first)
	}
	hold := make(chan struct{})
	tracker.set("private", func(w http.ResponseWriter, _ *http.Request) {
		<-hold
		_, _ = io.WriteString(w, `{"key":"OPS-7"}`)
	})
	again := fmt.Sprintf("incidents/%d/issues/%d", id, first.ID)
	b.must("POST", again, incident.Change{Tracker: "ops", Title: "b"})
	for _, path := range []string{again, fmt.Sprintf("incidents/%d/issues", id)} { // A second click, or a second person.
		if status, _, answer := b.call("POST", path, incident.Change{Tracker: "ops", Title: "b"}); status != 409 || !strings.Contains(answer, "already being created") {
			t.Errorf("status %d: %s", status, answer)
		}
	}
	close(hold)
	if got := b.issues(id); got != "ops created OPS-7 "+tracker.url+"/jira/browse/OPS-7" {
		t.Errorf("issues = %s", got)
	}
	if logs := b.logs.String(); strings.Contains(logs, "my-secret") {
		t.Errorf("logs = %s", logs)
	}
}

func TestIncidentIssueStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	configuration := `servers: [{name: a, url: "` + newFakeServer(t, "[]").URL + `/prefix"}]` + "\ndatabase: {path: \"" + path + "\"}\n" + `issue_trackers: [{type: github, url: "http://127.0.0.1:1", project: a/b, bearer_token: x}]` + "\n"
	t.Run("nothing listens", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		b.must("POST", "incidents", incident.Change{Title: "a"})
		b.must("POST", "incidents/1/issues", incident.Change{Tracker: "a/b", Title: "a"})
		if got := b.issues(1); !strings.HasPrefix(got, "a/b failed dial tcp 127.0.0.1:1") {
			t.Errorf("issues = %s", got)
		}
		if status, _, body := b.draft(1, "a/b"); status != 502 || !strings.Contains(body, "a/b: dial tcp 127.0.0.1:1") {
			t.Errorf("status %d: %s", status, body)
		}
	})
	db, err := driver.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "UPDATE issues SET state = 'creating'"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Run("crashed", func(t *testing.T) {
		if got := startProgram(t, incident.Run, configuration).issues(1); got != "a/b unknown ba-incident stopped before the answer" {
			t.Errorf("issues = %s", got)
		}
	})
}

func TestIncidentIssueSettings(t *testing.T) {
	database := "database: {path: \"" + filepath.Join(t.TempDir(), "a.db") + "\"}\n"
	for settings, want := range map[string]string{
		"{type: github, project: a/b, bearer_token_file: token}":                                                          "",
		"{type: gitlab, project: a/b/c, headers: ['PRIVATE-TOKEN: my-secret']}":                                           "",
		"{type: jira, url: 'https://a', project: OPS, basic_auth: {username: a, password: my-secret}, issue_type: Story}": "",
		"{type: github, project: a/b}":                                                                                 "a token is required to create issues",
		"{type: jira, project: OPS, bearer_token: my-secret}":                                                          "url is required for jira",
		"{type: jira, url: 'https://a', project: ops, bearer_token: my-secret}":                                        "invalid project, want the key of a project, such as OPS",
		"{type: github, project: 'https://github.com/a/b', bearer_token: my-secret}":                                   "invalid project, want owner/name",
		"{type: github, project: a/../b, bearer_token: my-secret}":                                                     "invalid project, want owner/name",
		"{type: gitlab, project: a, bearer_token: my-secret}":                                                          "invalid project, want group/name",
		"{type: trello, project: a, bearer_token: my-secret}":                                                          "invalid type, want github, gitlab or jira",
		"{project: a/b, bearer_token: my-secret}":                                                                      "type is required",
		"{type: github, bearer_token: my-secret}":                                                                      "project is required",
		"{type: github, project: a/b, bearer_token: my-secret, issue_type: a}":                                         "issue_type is only for jira",
		"{type: github, project: a/b, bearer_token: my-secret, labels: ['']}":                                          "invalid label",
		"{type: gitlab, project: a/b, bearer_token: my-secret, labels: ['a,b']}":                                       "a label of gitlab must not have a comma",
		"{type: jira, url: 'https://a', project: OPS, bearer_token: my-secret, labels: [a b]}":                         "a label of jira must not have a space",
		"{type: github, project: a/b, bearer_token: my-secret}, {type: gitlab, project: a/b, bearer_token: my-secret}": `the issue tracker "a/b" is defined twice`,
		"{type: github, project: a/b, bearer_token: my-secret, tls: {ca_file: missing}}":                               "no such file",
		"my-secret-text": "must be a mapping",
	} {
		code, out := useIncident(t, database+"issue_trackers: ["+settings+"]\n", "check")
		if (code == 0) != (want == "") || !strings.Contains(out, want) || strings.Contains(out, "my-secret") {
			t.Errorf("%s: code %d: %s", settings, code, out)
		}
	}
}

// Someone tries an issue again in a project, and someone else, whose page is older, in another one.
func TestIncidentIssueTwoPeople(t *testing.T) {
	tracker := newFakeTracker(t)
	b := startProgram(t, incident.Run, `servers: [{name: a, url: "`+newFakeServer(t, "[]").URL+`/prefix"}]`+"\ndatabase: {path: \""+filepath.Join(t.TempDir(), "a.db")+"\"}\n"+tracker.configuration())
	tracker.set("private", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(422) })
	id := b.must("POST", "incidents", incident.Change{Title: "a"}).ID
	path := fmt.Sprintf("incidents/%d/issues", id)
	b.must("POST", path, incident.Change{Tracker: "app", Title: "first"})
	if got := b.issues(id); !strings.HasPrefix(got, "app failed") {
		t.Fatal(got)
	}
	one := fmt.Sprintf("%s/%d", path, b.incident(id).Issues[0].ID)
	release := make(chan struct{})
	tracker.set("private", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/jira") {
			w.WriteHeader(201)
			_, _ = io.WriteString(w, `{"key":"OPS-7"}`)
			return
		}
		<-release // GitHub is slow.
		w.WriteHeader(201)
		_, _ = io.WriteString(w, `{"number":5,"html_url":"https://github.example.com/example/app/issues/5"}`)
	})
	b.must("POST", one, incident.Change{Tracker: "app", Title: "first"})
	code, _, answer := b.call("POST", one, incident.Change{Tracker: "ops", Title: "second"})
	if code != 409 {
		t.Errorf("the issue is being created, but another creation starts: status %d, %.80s", code, answer)
	}
	close(release)
	waitFor(t, "the issue", func() bool { return strings.HasPrefix(b.issues(id), "app created") })
	if got := b.incident(id).Issues; len(got) != 1 || got[0].Title != "first" || len(tracker.received()) != 2 {
		t.Errorf("%d requests, issues: %+v", len(tracker.received()), got)
	}
}
