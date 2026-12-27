package test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/tool"
)

// baTool runs ba-tool and returns its exit code and both outputs.
func baTool(args ...string) (code int, stdout, stderr string) {
	var out, err bytes.Buffer
	code = tool.Run(context.Background(), args, "1.2.3", &out, &err)
	return code, out.String(), err.String()
}

// tool runs ba-tool on this server, and fails if the command does.
func (r *running) tool(args ...string) string {
	r.t.Helper()
	code, stdout, stderr := baTool(append(args, "--url", r.url)...)
	if code != 0 || stderr != "" {
		r.t.Fatalf("%q: code %d: %s%s", args, code, stdout, stderr)
	}
	return stdout
}

const simulatedRoutes = `route:
  receiver: ops
  group_by: [alertname]
  routes:
    - matchers: [team="db"]
      receiver: dba
      group_by: ['...']
      group_wait: 5s
      continue: true
      routes: [{matchers: [severity="page"], receiver: phone, repeat_interval: 1h}]
    - matchers: [team="db"]
      receiver: office
      active_time_intervals: [office]
    - {matchers: [team="nobody"], receiver: "null"}
    - {matchers: [team=~"both|past"], receiver: office, active_time_intervals: [past], continue: true}
    - {matchers: [team="both"], receiver: dba, group_by: ['...']}
time_intervals: [{name: past, time_intervals: [{years: ["2000"]}]}, {name: office, time_intervals: [{weekdays: ["monday:friday"], times: [{start_time: "08:00", end_time: "18:00"}]}]}]
inhibit_rules: [{source_matchers: [alertname=Down], target_matchers: [alertname=Slow], equal: [host]}]
receivers:
  - {name: ops, webhook_configs: [{url: "http://127.0.0.1:1"}, {url: "http://127.0.0.1:1"}]}
  - {name: dba, webhook_configs: [{url: "http://127.0.0.1:1"}]}
  - {name: phone, webhook_configs: [{url: "http://127.0.0.1:1"}]}
  - {name: office, webhook_configs: [{url: "http://127.0.0.1:1"}]}
  - {name: "null"}
`

func startRoutes(t *testing.T) *running {
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", simulatedRoutes)
	startStored(t, r, func(o *service.Options) { o.LogNotifications = true })
	return r
}

const (
	monday = "2026-01-05T10:00:00Z"
	sunday = "2026-01-04T10:00:00Z"
)

func TestRouteFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "am.yml")
	if err := os.WriteFile(file, []byte(simulatedRoutes), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ labels, at, expect, wants string }{
		{"Slow", monday, "ops", "webhook[0], webhook[1]|Route: first route\n|Group: {alertname=\"Slow\"}|after 30s, then at most every 5m, repeated every 4h"},
		{"Slow team=db", monday, "office, dba", `Route: first route > {team="db"}|Group: {alertname="Slow", team="db"}|after 5s`},
		{"Slow team=db", sunday, "dba", "Muted by the time interval: office"},
		{"Slow team=db severity=page", sunday, "phone", `first route > {team="db"} > {severity="page"}|repeated every 1h`},
		{"alertname=Slow team=nobody", monday, "", "Notified: nobody|Channels: none"},
		{`x=a=b`, monday, "ops", "Group: {}"},
	} {
		args := append([]string{"route", "--alertmanager-config", file, "--at", tt.at, "--expect", tt.expect}, strings.Fields(tt.labels)...)
		code, stdout, stderr := baTool(args...)
		if code != 0 || stderr != "" {
			t.Errorf("%s: code %d: %s%s", tt.labels, code, stdout, stderr)
		}
		for _, want := range strings.Split(tt.wants, "|") {
			if !strings.Contains(stdout, want) {
				t.Errorf("%s: no %q in\n%s", tt.labels, want, stdout)
			}
		}
	}
	if code, _, stderr := baTool("route", "--alertmanager-config", file, "--expect", "dba", "Slow"); code != 1 || stderr != "expected dba, got ops\n" {
		t.Errorf("code %d: %s", code, stderr)
	}
	configuration := filepath.Join(t.TempDir(), "c.yml")
	if err := os.WriteFile(configuration, []byte(inSource()), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := baTool("route", "--config", configuration, "A"); code != 1 || !strings.Contains(stderr, "has no route") {
		t.Errorf("code %d: %s", code, stderr)
	}
}

func TestRouteServer(t *testing.T) {
	r := startRoutes(t)
	if got := r.tool("route", "--at", monday, "--expect", "dba,office", "Slow", "team=db", "host=a"); !strings.HasPrefix(got, "Notified: dba, office\n") {
		t.Errorf("route = %s", got)
	}
	// Nothing was sent, and the alert is not kept.
	if got := r.received(""); got != "" {
		t.Errorf("alerts = %s", got)
	}
	r.tool("send-alert", "Down", "host=a")
	if got := r.tool("route", "--expect", "", "Slow", "host=a"); !strings.Contains(got, `Inhibited by the alert {alertname="Down", host="a"}`) {
		t.Errorf("route = %s", got)
	}
	r.tool("route", "--expect", "ops", "Slow", "host=b")
	id := strings.TrimSpace(r.tool("add-silence", "--comment", "why", "--author", "me", "--start", time.Now().Add(time.Hour).Format(time.RFC3339), "host=b"))
	r.tool("route", "--expect", "ops", "Slow", "host=b")
	if got := r.tool("route", "--at", time.Now().Add(90*time.Minute).Format(time.RFC3339), "--expect", "", "Slow", "host=b"); !strings.Contains(got, "by me: why ("+id+")") {
		t.Errorf("route = %s", got)
	}

	for query, want := range map[string]string{
		"":                              "at least one label",
		"label=a%3D":                    "at least one label",
		"label=a%3Db&label=a%3Dc":       "given twice",
		"label=a%3D~b":                  "is not a label",
		"label=a!%3Db":                  "is not a label",
		"label=x":                       "invalid label",
		"label=a%3Db&at=tomorrow":       "invalid at",
		"label=a%3Db&at=2026-01-31T08Z": "invalid at",
	} {
		if status, body := r.request("GET", "/api/bealerted/v1/route?"+query); status != 400 || !strings.Contains(body, want) {
			t.Errorf("%s: status %d: %s", query, status, body)
		}
	}
	m := newMetrics(t, nil)
	alone := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	if status, body := alone.request("GET", "/api/bealerted/v1/route?label=a%3Db"); status != 404 || !strings.Contains(body, "only evaluates rules") {
		t.Errorf("status %d: %s", status, body)
	}
}

func TestToolDoubleDash(t *testing.T) {
	r := startRoutes(t)
	r.tool("add-silence", "--comment", "--", "Full", "--author", "alex")
	if got := r.tool("silences", "--output", "json"); !strings.Contains(got, `"comment": "--"`) || !strings.Contains(got, `"createdBy": "alex"`) {
		t.Errorf("silences: %s", got)
	}
	if code, _, stderr := baTool("status", "--url", r.url, "--", "--output", "json"); code != 2 || stderr == "" {
		t.Errorf("after --: %d %q", code, stderr)
	}
}

func TestToolAlerts(t *testing.T) {
	r := startRoutes(t)
	if got := r.tool("alerts"); strings.Count(got, "\n") != 1 {
		t.Errorf("alerts = %s", got)
	}
	if got := r.tool("alerts", "--output", "json"); got != "[]\n" {
		t.Errorf("alerts = %s", got)
	}
	started := time.Now().Add(-125 * time.Minute).Format(time.RFC3339)
	// The options can be anywhere.
	r.tool("send-alert", "Full", "team=db", "host=a", "--annotation", "summary=It is\x1b[31m full\nnow", "--start", started, "--generator-url", "http://x")
	r.tool("send-alert", "Down", "host=b")
	r.tool("send-alert", "Slow", "host=b")
	r.tool("send-alert", "Quiet", "host=c")
	r.tool("add-silence", "--comment", "c", "Quiet")
	states := func(args ...string) string {
		var list []struct {
			Labels, Annotations map[string]string
			Receivers           []struct{ Name string }
		}
		if err := json.Unmarshal([]byte(r.tool(append([]string{"alerts", "--output", "json"}, args...)...)), &list); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, a := range list {
			names = append(names, a.Labels["alertname"])
		}
		return strings.Join(names, " ")
	}
	waitFor(t, "alerts", func() bool { return states() == "Down Full Quiet Slow" })
	for args, want := range map[string]string{
		"--state firing": "Down Full", "--state silenced": "Quiet", "--state inhibited": "Slow", "--state muted": "",
		"--receiver dba": "Full", "--receiver db.": "", "Down": "Down", `host=~a|c`: "Full Quiet", `host=~a|c alertname!=Full`: "Quiet", `{host="b",alertname="Slow"}`: "Slow",
	} {
		if got := states(strings.Fields(args)...); got != want {
			t.Errorf("%s: %q, want %q", args, got, want)
		}
	}
	line := regexp.MustCompile(`(?m)^firing +2h 5m +Full +host="a" team="db" +It is \[31m full now$`)
	if got := r.tool("alerts", "Full"); !line.MatchString(got) || strings.ContainsAny(got, "\x1b") {
		t.Errorf("alerts = %q", got)
	}
	// A time interval mutes an alert if it mutes all its routes.
	r.tool("send-alert", "Two", "team=both")
	r.tool("send-alert", "Old", "team=past")
	waitFor(t, "routes", func() bool { return states("team=~both|past") == "Old Two" })
	if muted, firing := states("--state", "muted"), states("--state", "firing", "Two"); muted != "Old" || firing != "Two" {
		t.Errorf("muted %q, firing %q", muted, firing)
	}
	r.tool("send-alert", "Two", "team=both", "--end", "now")
	waitFor(t, "end", func() bool { return states("Two") == "" })
	// An empty column does not move the next ones.
	if got := strings.Split(r.tool("alerts", "--state", "firing"), "\n"); len(got) != 4 || strings.Index(got[0], "LABELS") != strings.Index(got[1], "host=") || strings.Index(got[0], "LABELS") != strings.Index(got[2], "host=") || strings.Index(got[0], "SUMMARY") != strings.Index(got[2], "It is") {
		t.Errorf("alerts = %q", got)
	}
	r.tool("send-alert", "Full", "team=db", "host=a", "--end", "now")
	waitFor(t, "end", func() bool { return states() == "Down Old Quiet Slow" })
}

func TestToolImportAnnotations(t *testing.T) {
	r := startRoutes(t)
	r.tool("add-silence", "--comment", "why", "--author", "me", "Full")
	var list []map[string]any
	if err := json.Unmarshal([]byte(r.tool("silences", "--output", "json")), &list); err != nil {
		t.Fatal(err)
	}

	list[0]["annotations"] = map[string]string{"ticket": "OPS-42"}

	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	r.write("import.json", string(data))
	file := filepath.Join(r.dir, "import.json")
	if got := r.tool("import-silences", file); got != "0 created, 1 changed, 0 already there, 0 over\n" {
		t.Errorf("import: %s", got)
	}
	if got := r.tool("silences", "--output", "json"); !strings.Contains(got, "OPS-42") {
		t.Errorf("missing annotation: %s", got)
	}
	if got := r.tool("import-silences", file); got != "0 created, 0 changed, 1 already there, 0 over\n" {
		t.Errorf("repeat: %s", got)
	}
}

func TestToolSilences(t *testing.T) {
	r, other := startRoutes(t), startRoutes(t)
	add := func(args ...string) string {
		return strings.TrimSpace(r.tool(append([]string{"add-silence", "--comment", "why", "--author", "me"}, args...)...))
	}
	ids := func(args ...string) []string {
		return strings.Fields(r.tool(append([]string{"silences", "--output", "id"}, args...)...))
	}
	type silence struct {
		ID, CreatedBy, Comment string
		StartsAt, EndsAt       time.Time
		Matchers               []struct {
			Name, Value      string
			IsRegex, IsEqual bool
		}
		Status struct{ State string }
	}
	read := func(from *running, args ...string) (list []silence) {
		if err := json.Unmarshal([]byte(from.tool(append([]string{"silences", "--output", "json"}, args...)...)), &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	near := func(at time.Time, wait time.Duration) bool {
		return time.Until(at.Add(-wait)).Abs() < time.Minute
	}

	first := add("Full", `host=~"a|b"`, "team!=db", "zone!~x.*")
	one := read(r)[0]
	if one.ID != first || one.CreatedBy != "me" || one.Comment != "why" || !near(one.StartsAt, 0) || !near(one.EndsAt, time.Hour) || one.Status.State != "active" {
		t.Errorf("silence = %+v", one)
	}
	if m := one.Matchers; len(m) != 4 || !m[0].IsEqual || m[0].IsRegex || !m[1].IsEqual || !m[1].IsRegex || m[2].IsEqual || m[2].IsRegex || m[3].IsEqual || !m[3].IsRegex {
		t.Errorf("matchers = %+v", m)
	}
	later := add("--start", time.Now().Add(time.Hour).Format(time.RFC3339), "--for", "1d", "Later")
	if got := r.tool("silences"); !strings.Contains(got, `alertname="Full" host=~"a|b" team!="db" zone!~"x.*"  me      why`) || !regexp.MustCompile(`(?s)ends in (1h|59m 5\ds) .*starts in (1h|59m 5\ds) `).MatchString(got) {
		t.Errorf("silences = %s", got)
	}

	// Only what is given changes.
	if id := strings.TrimSpace(r.tool("update-silence", first, "--for", "2d")); id != first {
		t.Errorf("another silence: %s", id)
	}
	if one := read(r, "Full")[0]; !near(one.EndsAt, 48*time.Hour) || one.Comment != "why" || len(one.Matchers) != 4 {
		t.Errorf("silence = %+v", one)
	}
	r.tool("update-silence", later, "--for", "2h", "--comment", "new", "--author", "you")
	if one := read(r, "Later")[0]; !near(one.EndsAt, 3*time.Hour) || one.Comment != "new" || one.CreatedBy != "you" {
		t.Errorf("silence = %+v", one)
	}
	// Other alerts: the past must not change.
	replaced := strings.TrimSpace(r.tool("update-silence", first, "Other"))
	if replaced == first || len(ids("--state", "expired")) != 1 {
		t.Errorf("silences = %s", r.tool("silences", "--state", "all"))
	}
	if code, _, stderr := baTool("update-silence", "--url", r.url, "--for", "1h", first); code != 1 || !strings.Contains(stderr, "is over") {
		t.Errorf("code %d: %s", code, stderr)
	}
	for state, want := range map[string]int{"active": 1, "pending": 1, "expired": 1, "all": 3} {
		if got := ids("--state", state); len(got) != want {
			t.Errorf("%s: %v", state, got)
		}
	}

	// A copy to another server, then again.
	r.write("silences.json", r.tool("silences", "--state", "all", "--output", "json"))
	file := filepath.Join(r.dir, "silences.json")
	if got := other.tool("import-silences", file); got != "2 created, 0 changed, 0 already there, 1 over\n" {
		t.Errorf("import: %s", got)
	}
	if got := other.tool("import-silences", file); got != "0 created, 0 changed, 2 already there, 1 over\n" {
		t.Errorf("import again: %s", got)
	}
	if a, b := read(r, "Later")[0], read(other, "Later")[0]; a.ID == b.ID || !a.StartsAt.Equal(b.StartsAt) || !a.EndsAt.Equal(b.EndsAt) || a.Comment != b.Comment {
		t.Errorf("copy = %+v, want %+v", b, a)
	}
	// A silence that starts later is not the one that must mute now. A server may keep less
	// precise times.
	r.write("times.json", strings.ReplaceAll(r.tool("silences", "Later", "--output", "json"), read(r, "Later")[0].StartsAt.Format(time.RFC3339Nano), "2026-01-01T00:00:00Z"))
	if got := other.tool("import-silences", filepath.Join(r.dir, "times.json")); got != "1 created, 0 changed, 0 already there, 0 over\n" || len(read(other, "Later", "--state", "active")) != 1 {
		t.Errorf("import an earlier start: %s", got)
	}
	r.write("times.json", regexp.MustCompile(`("endsAt": "[^"]*\.\d{3})\d*`).ReplaceAllString(r.tool("silences", "--output", "json"), "$1"))
	if got := r.tool("import-silences", filepath.Join(r.dir, "times.json")); got != "0 created, 0 changed, 2 already there, 0 over\n" {
		t.Errorf("import milliseconds: %s", got)
	}
	// On the same server, what was changed or ended since comes back.
	r.tool("update-silence", later, "--comment", "changed")
	if code, stdout, stderr := baTool("end-silence", "--url", r.url, "unknown", replaced); code != 1 || stdout != "ended: "+replaced+"\n" || !strings.HasPrefix(stderr, "unknown: ") {
		t.Errorf("end: code %d: %s%s", code, stdout, stderr)
	}
	if got := r.tool("import-silences", file); got != "1 created, 1 changed, 0 already there, 1 over\n" {
		t.Errorf("restore: %s", got)
	}
	if list := read(r); len(list) != 2 || !slices.ContainsFunc(list, func(s silence) bool { return s.ID == later && s.Comment == "new" }) {
		t.Errorf("silences = %+v", list)
	}

	r.write("empty.json", "[]")
	if got := r.tool("import-silences", filepath.Join(r.dir, "empty.json")); got != "0 created, 0 changed, 0 already there, 0 over\n" {
		t.Errorf("empty import: %s", got)
	}
	for content, want := range map[string]string{"null": "want the output of", "{}": "want the output of", "[{}]": "the silence 1 has no matchers", "[null]": "the silence 1", `[{"matchers": [{"name": "a"}]}]`: "no end"} {
		r.write("bad.json", content)
		if code, _, stderr := baTool("import-silences", "--url", r.url, filepath.Join(r.dir, "bad.json")); code != 1 || !strings.Contains(stderr, want) {
			t.Errorf("%s: code %d: %s", content, code, stderr)
		}
	}
}

func TestToolImportUpdatedSilence(t *testing.T) {
	r := startRoutes(t)
	r.tool("add-silence", "--comment", "why", "--author", "me", "Full")
	var list []map[string]any
	if err := json.Unmarshal([]byte(r.tool("silences", "--output", "json")), &list); err != nil {
		t.Fatal(err)
	}

	original := maps.Clone(list[0])
	delete(original, "id")
	list[0]["comment"] = "new"
	list = append(list, original, maps.Clone(original))

	data, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	r.write("import.json", string(data))
	file := filepath.Join(r.dir, "import.json")
	if got := r.tool("import-silences", file); got != "1 created, 1 changed, 1 already there, 0 over\n" {
		t.Errorf("import: %s", got)
	}
	if got := r.tool("silences", "--output", "id"); len(strings.Fields(got)) != 2 {
		t.Errorf("want two active silences, got %s", got)
	}
}

func TestToolMutedIntervals(t *testing.T) {
	alert := func(status string) string {
		return fakeAlert(`{"alertname":"Night"}`, "2026-01-01T10:00:00Z", status)
	}
	first := fakeGroup("ops", alert(byAnInteval))
	second := fakeGroup("db", alert(strings.Replace(byAnInteval, `"night"`, `"night","holiday"`, 1)))
	open := fakeGroup("web", alert(free))
	for _, tc := range []struct {
		groups []string
		want   []string
	}{
		{[]string{first, second}, []string{"holiday", "night"}},
		{[]string{second, first}, []string{"holiday", "night"}},
		{[]string{first, open, second}, []string{}},
	} {
		server := newFakeServer(t, "["+strings.Join(tc.groups, ",")+"]")
		code, out, stderr := baTool("alerts", "--url", server.URL+"/prefix", "--output", "json")
		var list []struct{ Status struct{ MutedBy []string } }
		if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 1 || !slices.Equal(list[0].Status.MutedBy, tc.want) {
			t.Errorf("want %v, got %s%s", tc.want, out, stderr)
		}
	}
}

func TestToolStatus(t *testing.T) {
	r := startRoutes(t)
	if got := r.tool("status"); !strings.Contains(got, "channels: 5, 0 in error") || strings.Contains(got, "data sources") {
		t.Errorf("status = %s", got)
	}
	m := newMetrics(t, nil)
	down := startService(t, "datasources: [{name: a, type: prometheus, url: '"+m.URL+"'}, {name: b, type: prometheus, url: 'http://127.0.0.1:1'}]\nfeatures: {web_interface: false}\n", map[string]string{"r.yml": "groups: [{name: g, datasource: a, rules: [{alert: A, expr: up}]}]"})
	waitFor(t, "checks", func() bool {
		code, stdout, stderr := baTool("status", "--url", down.url)
		return code == 1 && stderr == "" && strings.Contains(stdout, "data sources: 1 of 2 up\n") && strings.Contains(stdout, "\nproblem: the data source b is down: ") && !strings.Contains(stdout, "channels")
	})
	// Rules whose alerts and series cannot leave.
	var broken atomic.Bool
	broken.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if broken.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	up := newMetrics(t, map[string][]string{"up": {"a"}})
	stuck := startService(t, source(up.URL)+"alertmanagers: [{name: main, url: '"+server.URL+"'}]\nremote_write: [{name: store, url: '"+server.URL+"/api/v1/write'}]\n", map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	waitFor(t, "failures", func() bool {
		code, stdout, _ := baTool("status", "--url", stuck.url)
		return code == 1 && strings.Contains(stdout, "\nproblem: the alerts are not sent to the Alertmanager main: ") && strings.Contains(stdout, "\nproblem: the series are not written to the remote_write store: ")
	})
	broken.Store(false)
	waitFor(t, "success", func() bool {
		code, stdout, _ := baTool("status", "--url", stuck.url)
		return code == 0 && !strings.Contains(stdout, "problem")
	})

	code, stdout, _ := baTool("status", "--output", "json", "--url", down.url)
	var answer struct {
		Status      struct{ Rules bool }
		Datasources []struct{ Name string }
	}
	if err := json.Unmarshal([]byte(stdout), &answer); err != nil || code != 1 || !answer.Status.Rules || len(answer.Datasources) != 2 {
		t.Errorf("code %d, %v: %s", code, err, stdout)
	}
}

// The connection: a Unix socket, a password, a prefix, and what is not a bealerted.
func TestToolConnection(t *testing.T) {
	var got *http.Request
	answer := func(w http.ResponseWriter, r *http.Request) {
		got = r
		switch {
		case strings.HasPrefix(r.URL.Path, "/moved/"):
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/page/"):
			_, _ = w.Write([]byte("<html>"))
		case strings.HasPrefix(r.URL.Path, "/locked/"):
			w.WriteHeader(http.StatusUnauthorized)
		case strings.HasPrefix(r.URL.Path, "/evil/"):
			http.Error(w, "a\x1b[2Jb", http.StatusBadRequest)
		case strings.HasPrefix(r.URL.Path, "/alertmanager/"):
			http.Error(w, `{"code": "unimplemented", "message": "unknown Connect procedure"}`, http.StatusNotImplemented)
		case strings.HasPrefix(r.URL.Path, "/none/"):
			http.NotFound(w, r)
		case r.Method == http.MethodGet && !strings.HasPrefix(r.URL.Path, "/elsewhere"):
			_, _ = w.Write([]byte("[]"))
		}
	}
	server := httptest.NewServer(http.HandlerFunc(answer))
	defer server.Close()
	socket := filepath.Join(t.TempDir(), "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	local := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(answer), ReadHeaderTimeout: time.Second}}
	local.Start()
	defer local.Close()

	directory := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	write("pass", "hidden-password")
	settings := write("http.yml", "basic_auth: {username: me, password_file: pass}\n")

	if code, _, stderr := baTool("silences", "--url", "unix://"+socket); code != 0 || got.Host != "localhost" || got.URL.Path != "/api/v2/silences" {
		t.Errorf("socket: code %d, %v: %s", code, got, stderr)
	}
	if code, _, stderr := baTool("silences", "--url", server.URL+"/prefix/", "--http-config-file", settings); code != 0 || got.URL.Path != "/prefix/api/v2/silences" {
		t.Errorf("prefix: code %d, %v: %s", code, got, stderr)
	}
	if name, password, _ := got.BasicAuth(); name != "me" || password != "hidden-password" {
		t.Errorf("authentication = %s, %s", name, password)
	}
	t.Setenv("BEALERTED_URL", server.URL+"/variable")
	if code, _, stderr := baTool("silences"); code != 0 || got.URL.Path != "/variable/api/v2/silences" {
		t.Errorf("variable: code %d, %v: %s", code, got, stderr)
	}

	secret := strings.Replace(server.URL, "//", "//me:hidden-password@", 1)
	for _, tt := range []struct {
		args string
		code int
		want string
	}{
		{"silences --url " + secret + "/locked", 1, "wants a password"},
		{"silences --url " + secret + "/page", 1, "does not answer like bealerted"},
		{"silences --url http://me:hidden-password@127.0.0.1:1", 1, "does not answer: dial tcp"},
		{"silences --url http://me:hidden-password@[bad", 2, "invalid address"},
		{"silences --url ftp://x", 2, "want an address such as"},
		{"silences --url localhost:8880", 2, "want an address such as"},
		{"send-alert A --url " + secret + "/moved", 1, "redirects"},
		{"silences --url " + secret + "/evil", 1, "a [2Jb"},
		{"route A --url " + secret + "/none", 1, "needs bealerted 0.7.0"},
		{"status --url " + secret + "/alertmanager", 1, "needs bealerted 0.7.0"},
		{"status --url " + secret + "/none", 1, "needs bealerted 0.7.0"},
		{"silences --http-config-file " + write("bad.yml", "basic_auth: {user: hidden-password}\n"), 2, `bad.yml:1:14: unknown field "user"`},
		{"silences --http-config-file " + directory + "/absent", 2, "no such file"},
		{"silences --state none", 2, "want active, pending"},
		{"alerts --state none", 2, "want firing, silenced"},
		{"alerts a b", 2, `invalid matcher "b"`},
		{"alerts {}", 2, "it has no label"},
		{"send-alert A b", 2, "want name=value"},
		{"send-alert A alertname=b", 2, "given twice"},
		{"send-alert A --end tomorrow", 2, "want now, or a time"},
		{"add-silence A", 2, "--comment is required"},
		{"add-silence --comment c", 2, "which alerts to mute"},
		{"add-silence A --comment c --for 1h --end now", 2, "cannot be used together"},
		{"add-silence A --comment c --for 0s", 2, "want a duration"},
		{"update-silence --for 1h", 2, "identifier"},
		{"end-silence", 2, "identifiers"},
		{"import-silences", 2, "one file"},
		{"route A --config x --url y", 2, "not both"},
		{"route A --config absent.yml", 1, "no such file"},
		{"route a=", 2, "at least one label"},
		{"route", 2, "Usage"},
		{"send-alert", 2, "Usage"},
		{"status x", 2, "no argument"},
		{"alerts -- --url", 2, `invalid matcher "--url"`},
	} {
		code, stdout, stderr := baTool(strings.Fields(tt.args)...)
		if tt.args == "alerts -- --url" { // It is the name of an alert, not an option.
			if code != 0 || got.URL.Query().Get("filter") != `alertname="--url"` {
				t.Errorf("%s: code %d, %v: %s", tt.args, code, got.URL, stderr)
			}
			continue
		}
		if code != tt.code || !strings.Contains(stderr, tt.want) || strings.Contains(stdout+stderr, "hidden-password") || strings.Contains(stderr, "\x1b") {
			t.Errorf("%s: code %d, want %d %q:\n%s", tt.args, code, tt.code, tt.want, stderr)
		}
	}
}

func BenchmarkToolAlerts(b *testing.B) {
	var alerts []map[string]any
	for i := range 1000 {
		id := strconv.Itoa(i)
		alerts = append(alerts, map[string]any{"fingerprint": id, "labels": map[string]string{"alertname": "Down", "host": id, "region": "west", "team": "db"}})
	}
	data, err := json.Marshal([]map[string]any{{"alerts": alerts}})
	if err != nil {
		b.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	b.Cleanup(server.Close)
	b.ReportAllocs()
	for b.Loop() {
		if code, _, stderr := baTool("alerts", "--url", server.URL, "--output", "json"); code != 0 {
			b.Fatal(stderr)
		}
	}
}

func BenchmarkToolImportSilences(b *testing.B) {
	var list []map[string]any
	end := time.Now().Add(time.Hour)
	for i := range 2000 {
		id := strconv.Itoa(i)
		list = append(list, map[string]any{"id": id, "endsAt": end, "matchers": []map[string]string{{"name": "team", "value": "ops"}, {"name": "host", "value": id}}})
	}
	data, err := json.Marshal(list)
	if err != nil {
		b.Fatal(err)
	}
	file := filepath.Join(b.TempDir(), "silences.json")
	if err := os.WriteFile(file, data, 0600); err != nil {
		b.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	b.Cleanup(server.Close)
	b.ReportAllocs()
	for b.Loop() {
		if code, out, stderr := baTool("import-silences", "--url", server.URL, file); code != 0 || out != "0 created, 0 changed, 2000 already there, 0 over\n" {
			b.Fatal(out, stderr)
		}
	}
}

func TestToolLineError(t *testing.T) {
	r := startRoutes(t)
	r.tool("add-silence", "--comment", "test", "Full")
	var stderr bytes.Buffer
	code := tool.Run(t.Context(), []string{"silences", "--url", r.url, "--output", "id"}, "test", failingWriter{}, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "write failed") {
		t.Errorf("write failure: code %d, stderr %q", code, stderr.String())
	}
}

func BenchmarkToolAlertTable(b *testing.B) {
	var alerts []map[string]any
	for i := range 1000 {
		id := strconv.Itoa(i)
		summary := "Down"
		if i == 0 {
			summary = strings.Repeat("x", 4096)
		}
		alerts = append(alerts, map[string]any{"fingerprint": id, "labels": map[string]string{"alertname": "Down", "host": id}, "annotations": map[string]string{"summary": summary}})
	}
	data, err := json.Marshal([]map[string]any{{"alerts": alerts}})
	if err != nil {
		b.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) }))
	b.Cleanup(server.Close)
	for b.Loop() {
		if code, out, stderr := baTool("alerts", "--url", server.URL); code != 0 || strings.Count(out, "\n") != 1001 {
			b.Fatal(stderr)
		}
	}
}

func TestToolTableTrailingColumns(t *testing.T) {
	server := newFakeServer(t, `[{"alerts":[
		{"fingerprint":"1","labels":{"alertname":"A"},"annotations":{"summary":"  "}},
		{"fingerprint":"2","labels":{"alertname":"B","host":"été"},"annotations":{"summary":"ready  "}}
	]}]`)
	code, out, stderr := baTool("alerts", "--url", server.URL+"/prefix")
	rows := strings.Split(out, "\n")
	if code != 0 || len(rows) != 4 || !strings.HasSuffix(rows[1], " A") || !strings.HasSuffix(rows[2], " ready") || rows[3] != "" {
		t.Fatalf("table: %q, stderr: %s", out, stderr)
	}
	if len([]rune(strings.Split(rows[2], "ready")[0])) != strings.Index(rows[0], "SUMMARY") {
		t.Errorf("summary shifted: %q", out)
	}
}
