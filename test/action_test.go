package test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/action"
	"github.com/bealerted/bealerted/internal/approval"
)

// site is a server with alerts, that also receives some, a data source and the target of requests.
type site struct {
	*httptest.Server
	mu sync.Mutex
	// alerts and query are the answers. A number is an HTTP status.
	alerts, query, hook string
	received            map[string]receivedAlert
	hooks               []string
}

const (
	noSeries  = `{"status":"success","data":{"resultType":"vector","result":[]}}`
	oneSeries = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"instance":"q:1"},"value":[1767225600,"9500"]}]}}`
)

func newSite(t *testing.T, alerts ...string) *site {
	t.Helper()
	s := &site{query: oneSeries, received: map[string]receivedAlert{}}
	s.fire(alerts...)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		answer := ""
		switch r.URL.Path {
		case "/api/v2/status":
			answer = `{"versionInfo":{"version":"0.35.1","revision":"abc"}}`
		case "/api/v2/silences":
			answer = "[]"
		case "/api/v2/alerts/groups":
			answer = s.alerts
		case "/ds/api/v1/query":
			answer = s.query
		case "/api/v2/alerts":
			var list []receivedAlert
			if err := json.Unmarshal(body, &list); err != nil {
				t.Errorf("alerts: %v", err)
			}
			for _, one := range list {
				s.received[one.Labels["action"]] = one
			}
		case "/hook":
			s.hooks = append(s.hooks, r.Method+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("Authorization")+" "+string(body))
			if s.hook == "cut" {
				panic(http.ErrAbortHandler)
			}
			answer = s.hook
		default:
			answer = "404"
		}
		var status int
		if n, err := fmt.Sscanf(answer, "%d", &status); err == nil && n == 1 && status >= 300 {
			w.Header().Set("Location", "/elsewhere")
			w.WriteHeader(status)
			answer = "secret-answer"
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *site) change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// fire replaces the alerts, such as `{"alertname":"A"}`.
func (s *site) fire(alerts ...string) {
	s.change(func() {
		for i, one := range alerts {
			if !strings.Contains(one, "annotations") {
				alerts[i] = fakeAlert(one, "2026-12-26T00:00:00Z", free)
			}
		}
		s.alerts = "[" + fakeGroup("ops", alerts...) + "]"
	})
}

// alert returns the alert about an action, or an empty text if there is none.
func (s *site) alert(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	one := s.received[name]
	if !one.EndsAt.After(time.Now()) {
		return ""
	}
	return one.Labels["alertname"] + " " + one.Labels["level"] + ": " + one.Annotations["description"]
}

func (s *site) config(actions string) string {
	return fmt.Sprintf("servers: [{name: main, url: %q}]\ndatasources: [{name: m, type: prometheus, url: %q}]\nactions:\n%s", s.URL, s.URL+"/ds", actions)
}

func startAction(t *testing.T, config string, more ...string) *board {
	t.Helper()
	return startProgram(t, action.Run, config, more...)
}

func (b *board) actions() map[string]action.Status {
	b.t.Helper()
	_, body := b.ask("GET", "/api/ba-action/v1/actions")
	var view action.View
	if err := json.Unmarshal([]byte(body), &view); err != nil {
		b.t.Fatalf("%v: %s", err, body)
	}
	all := map[string]action.Status{}
	for _, one := range view.Actions {
		all[one.Name] = one
	}
	return all
}

// waitAction waits for a state such as "stopped 1/1 success": the last word is the last result.
func (b *board) waitAction(name, want string) action.Status {
	b.t.Helper()
	line := func() string {
		a := b.actions()[name]
		text := fmt.Sprintf("%s %d/%d", a.State, a.Runs, a.MaxRuns)
		if len(a.History) > 0 {
			text += " " + a.History[0].Result
		}
		return text
	}
	b.t.Cleanup(func() {
		if b.t.Failed() {
			b.t.Logf("%s: wanted %q", name, want)
		}
	})
	limit := time.Now().Add(patience)
	for got := line(); got != want; got = line() {
		if time.Now().After(limit) {
			b.t.Fatalf("%s: %q, want %q: %+v\n%s", name, got, want, b.actions()[name], b.logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return b.actions()[name]
}

// script writes a program that adds a line to a file each time that it runs.
func script(t *testing.T, lines string) (path string, runs func() int) {
	t.Helper()
	directory := t.TempDir()
	path = filepath.Join(directory, "act.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho run >> "+directory+"/runs\n"+lines+"\n"), 0o700); err != nil { //nolint:gosec // It must be executable.
		t.Fatal(err)
	}
	return path, func() int {
		content, _ := os.ReadFile(filepath.Join(directory, "runs")) //nolint:gosec // The test wrote it.
		return strings.Count(string(content), "\n")
	}
}

const stuck = `{"alertname":"QueueStuck","instance":"node-1"}`

func TestActionCommand(t *testing.T) {
	t.Setenv("SOME_TOKEN", "secret-token")
	s := newSite(t, stuck)
	path, runs := script(t, `cat; echo; env; printf '%s|' "$0" "$@"; printf '\033[31m'; echo problem >&2`)
	b := startAction(t, s.config(`  - name: restart
    title: Restart the worker
    when: [{matchers: [alertname="QueueStuck"]}, {query: queue > 9000}]
    command: [`+path+`, "$(id)", "a b"]
`))
	got := b.waitAction("restart", "stopped 1/1 success")
	run := got.History[0]
	first, rest, _ := strings.Cut(run.Output, "\n")
	var in map[string]any
	if err := json.Unmarshal([]byte(first), &in); err != nil {
		t.Fatalf("%v: %s", err, run.Output)
	}
	delete(in, "time")
	text, _ := json.Marshal(in)
	want := `{"action":"restart","alerts":[{"annotations":{},"labels":{"alertname":"QueueStuck","instance":"node-1"},"startsAt":"2026-12-26T00:00:00Z"}],` +
		`"queries":[{"query":"queue \u003e 9000","series":[{"labels":{"instance":"q:1"},"value":"9500"}]}]}`
	if string(text) != want {
		t.Errorf("input: %s\nwant   %s", text, want)
	}
	// Without a shell, and without the environment of ba-action.
	if !strings.Contains(rest, "|$(id)|a b|") || !strings.Contains(rest, "BA_ACTION=restart\n") || strings.Contains(rest, "secret-token") || !strings.HasSuffix(rest, "[31mproblem") || strings.Contains(rest, "\033") {
		t.Errorf("output: %q", rest)
	}
	if reasons := strings.Join(run.Reasons, "; "); reasons != `alertname="QueueStuck": QueueStuck (node-1); queue > 9000: 9500 (q:1)` {
		t.Errorf("reasons: %s", reasons)
	}
	if got.Does != "act.sh" || got.Title != "Restart the worker" || run.EndedAt.Before(run.StartedAt) || run.Detail != "exit code 0" {
		t.Errorf("status: %+v", got)
	}
	// It does not run again, whatever happens to the conditions.
	time.Sleep(1200 * time.Millisecond)
	s.fire()
	idle := b.waitAction("restart", "unmet 1/1 success")
	if in := time.Until(idle.ResetAt); in < 59*time.Minute || in > time.Hour {
		t.Errorf("reset in %s", in)
	}
	s.fire(stuck)
	b.waitAction("restart", "stopped 1/1 success")
	time.Sleep(1200 * time.Millisecond)
	if runs() != 1 {
		t.Errorf("%d runs", runs())
	}
	for _, want := range []string{
		`ba_action_conditions_met{action="restart"} 1`, `ba_action_runs{action="restart"} 1`, `ba_action_runs_limit{action="restart"} 1`, `ba_action_server_up{server="main"} 1`,
		`ba_action_runs_total{action="restart",result="success"} 1`, `ba_action_needs_attention{action="restart"} 0`, `ba_action_server_received{server="main"} 1`,
	} {
		b.waitMetric(want)
	}
}

func TestActionConditions(t *testing.T) {
	s := newSite(t)
	path, _ := script(t, "")
	one := func(name, when string) string {
		return fmt.Sprintf("  - {name: %s, when: [%s], command: [%s]}\n", name, when, path)
	}
	const alert, query = `{matchers: ['alertname="QueueStuck"']}`, `{query: queue > 9000}`
	b := startAction(t, s.config(one("alert", alert)+one("query", query)+one("both", alert+","+query)+one("muted", `{matchers: ['alertname="Muted"'], muted: true}`)+
		one("own", `{matchers: ['level="high"']}`)))
	want := func(states string) {
		t.Helper()
		waitFor(t, states, func() bool {
			all := b.actions()
			var got []string
			for _, name := range []string{"alert", "query", "both", "muted", "own"} {
				got = append(got, all[name].State)
			}
			return strings.Join(got, " ") == states
		})
	}
	want("unmet stopped unmet unmet unmet")
	s.change(func() { s.query = noSeries })
	s.fire(fakeAlert(stuck, "2026-12-26T00:00:00Z", oneSilence), fakeAlert(`{"alertname":"Muted"}`, "2026-12-26T00:00:00Z", byAnInteval), `{"alertname":"ActionFailed","action":"x","level":"high"}`)
	want("unmet unmet unmet stopped unmet") // Someone already handles a silenced alert.
	if n := len(b.actions()["alert"].History); n != 0 {
		t.Errorf("a silenced alert ran an action")
	}

	// Nobody knows: nothing runs, even if the other condition is met.
	partial := strings.Replace(oneSeries, `{"status"`, `{"isPartial":true,"status"`, 1)
	for _, answer := range []string{"500", partial, "x"} {
		s.change(func() { s.query = answer })
		s.fire(stuck)
		want("stopped unknown unknown unmet unmet")
		if detail := b.actions()["query"].Conditions[0].Detail; detail == "" {
			t.Errorf("%s: no detail", answer)
		}
	}
	s.change(func() { s.alerts = "500" })
	want("unknown unknown unknown unknown unknown")
	s.change(func() { s.query = oneSeries })
	want("unknown stopped unknown unknown unknown")
	if detail := b.actions()["alert"].Conditions[0].Detail; detail != "no answer from main" {
		t.Errorf("detail: %s", detail)
	}
	if got := b.actions()["both"]; len(got.History) != 0 {
		t.Errorf("ran without knowing: %+v", got)
	}
	s.fire(stuck)
	b.waitAction("both", "stopped 1/1 success")
}

func TestActionFailures(t *testing.T) {
	s := newSite(t, stuck)
	failing, failed := script(t, "echo no; exit 3")
	useless, used := script(t, "")
	b := startAction(t, "alerts: {labels: {env: prod}}\n"+s.config(`  - {name: failing, title: Failing one, when: [{query: up}], runs: 2, wait: 1s, reset_after: 2s, command: [`+failing+`]}
  - {name: useless, when: [{matchers: [alertname=QueueStuck]}], wait: 2s, reset_after: 2s, command: [`+useless+`]}
`))
	b.waitAction("useless", "stopped 1/1 success")
	if got := s.alert("useless"); got != "" {
		t.Errorf("too soon: %s", got)
	}
	got := b.waitAction("failing", "stopped 2/2 failed")
	if got.History[0].Detail != "exit status 3" || got.History[0].Output != "no" || len(got.History) != 2 || got.History[0].StartedAt.Sub(got.History[1].EndedAt) < time.Second {
		t.Errorf("history: %+v", got.History)
	}
	const end = " It does not run again until its conditions have not been met for 2s."
	for name, want := range map[string]string{
		"failing": "ActionFailed high: It ran 2 times, and the last run failed: exit status 3." + end,
		"useless": "ActionFailed high: It ran once, but its conditions are still met, or are again." + end,
	} {
		waitFor(t, want, func() bool { return s.alert(name) == want })
	}
	if one := s.received["failing"]; one.Labels["env"] != "prod" || one.Annotations["summary"] != "Failing one needs someone" {
		t.Errorf("alert: %+v", one)
	}
	b.waitMetric(`ba_action_needs_attention{action="failing"} 1`)
	time.Sleep(1200 * time.Millisecond)
	if failed() != 2 || used() != 1 {
		t.Errorf("runs: %d and %d", failed(), used())
	}
	// An outage does not end the alerts, nor count as a calm time.
	s.change(func() { s.alerts, s.query = "500", "500" })
	b.waitAction("failing", "unknown 2/2 failed")
	time.Sleep(2500 * time.Millisecond)
	b.waitAction("useless", "unknown 1/1 success")
	if s.alert("failing") == "" || s.alert("useless") == "" {
		t.Error("an outage ended an alert")
	}
	// Once they are not met for a while, the actions can run again.
	s.change(func() { s.query = noSeries })
	s.fire()
	b.waitAction("failing", "unmet 0/2 failed")
	b.waitAction("useless", "unmet 0/1 success")
	waitFor(t, "the end of the alerts", func() bool { return s.alert("failing") == "" && s.alert("useless") == "" })
	s.fire(stuck)
	b.waitAction("useless", "stopped 1/1 success")
	if used() != 2 {
		t.Errorf("%d runs", used())
	}
}

func TestActionRestart(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "sleep 2")
	one := `  - {name: a, when: [{matchers: [alertname=QueueStuck]}], wait: 1s, command: [` + path + `]}` + "\n"
	b := startAction(t, s.config(one))
	b.waitAction("a", "running 1/1 running")
	storage := filepath.Join(filepath.Dir(b.config), "ba-action-data")
	during, err := os.ReadFile(filepath.Join(storage, "actions.json")) //nolint:gosec // The test wrote it.
	if err != nil || !strings.Contains(string(during), `"result":"running"`) {
		t.Fatalf("the disk does not know the run: %v: %s", err, during)
	}
	// A stop waits for the end of the run.
	started := time.Now()
	b.stop()
	if took := time.Since(started); took < 500*time.Millisecond || !strings.Contains(b.logs.String(), "the action worked") {
		t.Errorf("stopped after %s: %s", took, b.logs)
	}
	restart := func(state []byte) *board {
		t.Helper()
		if err := os.WriteFile(filepath.Join(storage, "actions.json"), state, 0o600); err != nil {
			t.Fatal(err)
		}
		return startAction(t, "storage_path: "+storage+"\n"+s.config(one))
	}
	ended, err := os.ReadFile(filepath.Join(storage, "actions.json")) //nolint:gosec // The test wrote it.
	if err != nil {
		t.Fatal(err)
	}
	next := restart(ended)
	next.waitAction("a", "stopped 1/1 success")
	next.stop()
	// A crash during the run, or a machine that the action restarts: it does not run in a loop.
	next = restart(during)
	got := next.waitAction("a", "stopped 1/1 unknown")
	waitFor(t, "the alert", func() bool {
		return strings.Contains(s.alert("a"), "nobody knows whether the last run worked: ba-action stopped during this run")
	})
	if got.History[0].Detail != "ba-action stopped during this run" || runs() != 1 {
		t.Errorf("%d runs: %+v", runs(), got)
	}
	s.fire()
	next.waitAction("a", "unmet 1/1 unknown")
	waitFor(t, "the end of the alert", func() bool { return s.alert("a") == "" })
	next.stop()

	// Without a disk that remembers it, nothing runs.
	s.fire(stuck)
	if err := os.Remove(filepath.Join(storage, "actions.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(storage, "actions.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	next = startAction(t, "storage_path: "+storage+"\n"+s.config(one))
	waitFor(t, "the problem", func() bool { return strings.Contains(s.alert("a"), "It cannot run, as its state cannot be saved") })
	if got := next.actions()["a"]; got.Runs != 0 || len(got.History) != 0 || runs() != 1 {
		t.Errorf("%d runs: %+v", runs(), got)
	}
	if err := os.Remove(filepath.Join(storage, "actions.json.tmp")); err != nil {
		t.Fatal(err)
	}
	next.waitAction("a", "stopped 1/1 success")
	next.configure("storage_path: elsewhere\n" + s.config(one))
	next.signal()
	waitFor(t, "the refusal", func() bool { return strings.Contains(next.logs.String(), "a restart is needed to change storage_path") })
}

func TestActionTimeout(t *testing.T) {
	s := newSite(t, stuck)
	directory := t.TempDir()
	// The program and what it started ignore the first signal.
	path, _ := script(t, `trap '' TERM; (trap '' TERM; sleep 7; echo late > `+directory+`/late) & echo started; wait; sleep 7`)
	quick, _ := script(t, `sleep 30 & echo $! > `+directory+`/left`)
	b := startAction(t, s.config(`  - {name: slow, when: [{query: up}], timeout: 1s, command: [`+path+`]}
  - {name: left, when: [{query: up}], command: [`+quick+`]}
`))
	time.Sleep(3 * time.Second)
	b.waitAction("slow", "stopped 1/1 failed")
	if got := b.actions()["slow"].History[0]; got.Detail != "stopped after 1s: it was not over" || got.Output != "started" {
		t.Errorf("run: %+v", got)
	}
	b.waitAction("left", "stopped 1/1 success") // It ended, even if it left something.
	time.Sleep(2 * time.Second)
	if _, err := os.Stat(directory + "/late"); err == nil {
		t.Error("what the program started was not stopped")
	}
}

func TestActionRequest(t *testing.T) {
	s := newSite(t, stuck)
	one := func(more string) string {
		return s.config(`  - {name: a, when: [{matchers: [alertname=QueueStuck]}], request: {url: "` + s.URL + `/hook"` + more + "}}\n")
	}
	b := startAction(t, one(`, bearer_token: secret-token`))
	b.waitAction("a", "stopped 1/1 success")
	if got := b.actions()["a"]; got.History[0].Detail != "HTTP status 200 OK" || got.Does != "POST "+strings.TrimPrefix(s.URL, "http://") {
		t.Errorf("status: %+v", got)
	}
	if len(s.hooks) != 1 || !strings.HasPrefix(s.hooks[0], `POST application/json Bearer secret-token {"action":"a","time":"`) || !strings.Contains(s.hooks[0], `"labels":{"alertname":"QueueStuck"`) {
		t.Errorf("requests: %v", s.hooks)
	}
	for i, test := range []struct{ hook, more, result, detail, request string }{
		{"200", `, method: PUT, body: '{"ref": "main"}'`, "success", "HTTP status 200 OK", `PUT application/json  {"ref": "main"}`},
		{"200", `, method: GET`, "success", "HTTP status 200 OK", "GET   "},
		{"200", `, body: "a=b", headers: ["Content-Type: text/x"]`, "success", "HTTP status 200 OK", "POST text/x  a=b"},
		{"500", `, body: "1"`, "failed", "HTTP status 500 Internal Server Error", "POST application/json  1"},
		{"302", `, body: "2"`, "failed", "it redirects to another address: use the final one", "POST application/json  2"},
		{"504", `, body: "3"`, "unknown", "HTTP status 504 Gateway Timeout", "POST application/json  3"},
		{"cut", `, body: "4"`, "unknown", "the server may have received it: EOF", "POST application/json  4"},
	} {
		s.change(func() { s.hook, s.hooks = strings.Replace(test.hook, "200", "", 1), nil })
		b.configure(one(test.more))
		b.reload() // Another request can run at once.
		waitFor(t, test.detail, func() bool {
			history := b.actions()["a"].History
			return len(history) == i+2 && history[0].Result == test.result && history[0].Detail == test.detail
		})
		time.Sleep(50 * time.Millisecond)
		s.change(func() {
			if len(s.hooks) != 1 || s.hooks[0] != test.request {
				t.Errorf("%s: %q, want %q", test.detail, s.hooks, test.request)
			}
		})
	}
	b.configure(s.config(`  - {name: a, when: [{matchers: [alertname=QueueStuck]}], request: {url: "http://127.0.0.1:1/x?token=secret-token"}}` + "\n"))
	b.reload()
	waitFor(t, "no connection", func() bool { return strings.HasSuffix(b.actions()["a"].History[0].Detail, "connection refused") })
	_, body := b.ask("GET", "/api/ba-action/v1/actions")
	if got := b.actions()["a"].History[0]; got.Result != "failed" || strings.Contains(body+b.logs.String(), "secret-") {
		t.Errorf("run: %+v\n%s", got, body)
	}
}

func TestActionTrial(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	one := func(more string) string {
		return s.config(`  - {name: a, when: [{query: up}], command: [` + path + `]` + more + "}\n")
	}
	b := startAction(t, "dry_run: true\n"+one(", dry_run: false")) // An action cannot turn off the protection of the file.
	if got := b.waitAction("a", "stopped 1/1 trial"); !got.DryRun || got.History[0].Detail != "it would run now" {
		t.Errorf("status: %+v", got)
	}
	b.waitMetric(`ba_action_runs_total{action="a",result="trial"} 1`)
	time.Sleep(1200 * time.Millisecond)
	if runs() != 0 || s.alert("a") != "" {
		t.Errorf("%d runs, alert %q", runs(), s.alert("a"))
	}
	b.configure(one(""))
	b.reload()
	b.waitAction("a", "stopped 1/1 success")
	// A reload is not a reason to run again, unless what runs is another thing.
	b.reload()
	b.configure(one(", title: Other, wait: 1s"))
	b.reload()
	time.Sleep(1200 * time.Millisecond)
	if runs() != 1 {
		t.Errorf("%d runs", runs())
	}
	b.configure(strings.Replace(one(""), path, path+", other", 1))
	b.reload()
	waitFor(t, "the corrected action", func() bool { return runs() == 2 })
	b.configure(strings.Replace(one(", runs: 2, wait: 1s, for: 2s"), "name: a", "name: b", 1))
	b.reload()
	b.waitAction("b", "waiting 0/2")
	time.Sleep(500 * time.Millisecond)
	if runs() != 2 {
		t.Error("it ran too soon")
	}
	b.waitAction("b", "waiting 1/2 success")
}

func (b *board) answer(id string, approve bool, more string) (int, string) {
	b.t.Helper()
	return b.post("/api/ba-action/v1/approvals", fmt.Sprintf(`{"id":%q,"approve":%t%s}`, id, approve, more), "Content-Type", "application/json")
}

func TestActionApproval(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "cat")
	users := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}, {name: bob, password_hash: "` + hashed(t, "two") + `", role: viewer}]}` + "\n"
	config := func(more string) string {
		return users + "external_url: https://ops.example.com/x\n" + s.config(`  - {name: a, title: Restart it, approval: true, when: [{matchers: [alertname=QueueStuck]}], runs: 2, wait: 1s, reset_after: 2s, command: [`+path+`]`+more+"}\n")
	}
	directory := t.TempDir()
	b := &board{}
	start := func(more string) {
		t.Helper()
		b = startAction(t, "storage_path: "+directory+"\n"+config(more))
		b.user, b.passwd = "ann", "one"
	}
	start("")
	first := b.waitAction("a", "approval 0/2").Approval
	waitFor(t, "the alert", func() bool {
		return s.alert("a") == `ActionToApprove high: It would run act.sh. alertname="QueueStuck": QueueStuck (node-1)`
	})
	s.change(func() {
		if one := s.received["a"]; one.GeneratorURL != "https://ops.example.com/x/ba-action/" || one.Annotations["summary"] != "Restart it waits for an approval" {
			t.Errorf("alert: %+v", one)
		}
	})
	b.waitMetric(`ba_action_approval_waiting{action="a"} 1`)
	time.Sleep(1200 * time.Millisecond) // It remains the same one, and nothing runs.
	if got := b.actions()["a"].Approval; got == nil || got.ID != first.ID || !got.Since.Equal(first.Since) || len(got.Alerts) != 1 || got.Alerts[0]["instance"] != "node-1" || len(got.Reasons) != 1 || runs() != 0 {
		t.Errorf("%d runs, %v", runs(), got)
	}

	// Who cannot answer.
	b.user, b.passwd = "bob", "two"
	if status, text := b.answer(first.ID, true, ""); status != 403 || !strings.Contains(text, "your account can only read") {
		t.Errorf("a viewer: %d %s", status, text)
	}
	b.user = ""
	if status, _ := b.answer(first.ID, true, ""); status != 401 {
		t.Errorf("nobody: %d", status)
	}
	b.user, b.passwd = "ann", "one"
	if status, _ := b.post("/api/ba-action/v1/approvals", `{"id":"`+first.ID+`","approve":true}`, "Sec-Fetch-Site", "cross-site"); status != 403 {
		t.Errorf("another site: %d", status)
	}
	for body, want := range map[string]int{`{"approve":true}`: 400, `x`: 400, `{"id":"other","approve":true}`: 409, `{"id":"` + first.ID + `","onBehalfOf":"` + strings.Repeat("a", 101) + `"}`: 400} {
		if status, text := b.post("/api/ba-action/v1/approvals", body); status != want {
			t.Errorf("%s: %d %s", body, status, text)
		}
	}
	// During an outage, nobody knows whether it is still useful.
	s.change(func() { s.alerts = "500" })
	b.waitAction("a", "unknown 0/2")
	if status, text := b.answer(first.ID, true, ""); status != 409 || !strings.Contains(text, "try again later") {
		t.Errorf("outage: %d %s", status, text)
	}
	s.fire(stuck)
	b.waitAction("a", "approval 0/2")
	if runs() != 0 {
		t.Fatalf("%d runs", runs())
	}

	// Several people approve at the same time: it runs once.
	var wg sync.WaitGroup
	statuses := make([]int, 5)
	for i := range statuses {
		wg.Go(func() { statuses[i], _ = b.answer(first.ID, true, `,"onBehalfOf":" zoe\n"`) })
	}
	wg.Wait()
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{200, 409, 409, 409, 409}) {
		t.Errorf("answers: %v", statuses)
	}
	second := b.waitAction("a", "approval 1/2 success") // Each run needs its own approval.
	if got := second.History[0]; got.By != "zoe, through ann" || !strings.Contains(got.Output, `"alertname":"QueueStuck"`) || second.Approval.ID == first.ID || runs() != 1 {
		t.Errorf("%d runs: %+v", runs(), second)
	}
	if status, _ := b.answer(second.Approval.ID, false, ""); status != 200 {
		t.Errorf("refusal: %d", status)
	}
	got := b.waitAction("a", "stopped 1/2 refused")
	if got.History[0].By != "ann" || got.Problem != "" {
		t.Errorf("refused: %+v", got)
	}
	waitFor(t, "the end of the alert", func() bool { return s.alert("a") == "" })
	b.stop()
	start("") // Even a restart does not ask again.
	b.waitAction("a", "stopped 1/2 refused")
	time.Sleep(1200 * time.Millisecond)
	b.waitAction("a", "stopped 1/2 refused")
	s.fire()
	b.waitAction("a", "unmet 0/2 refused")
	s.fire(stuck)
	last := b.waitAction("a", "approval 0/2 refused").Approval
	s.fire()
	b.waitAction("a", "unmet 0/2 refused")
	s.fire(stuck)
	b.waitAction("a", "approval 0/2 refused")
	if status, text := b.answer(last.ID, true, ""); status != 409 || !strings.Contains(text, "no longer waits") {
		t.Errorf("an old page: %d %s", status, text)
	}
	// A trial asks nobody.
	b.configure("storage_path: " + directory + "\n" + config(", dry_run: true"))
	b.reload()
	if got := b.waitAction("a", "waiting 1/2 trial"); got.History[0].Detail != "it would wait for an approval" || runs() != 1 {
		t.Errorf("trial: %+v", got)
	}
}

func TestDashboardApprovals(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	users := func(names ...string) string {
		var all []string
		for _, one := range names {
			name, role, _ := strings.Cut(one, " ")
			all = append(all, fmt.Sprintf("{name: %s, password_hash: %q, role: %s}", name, hashed(t, "one"), role))
		}
		return "accounts: {users: [" + strings.Join(all, ", ") + "]}\n"
	}
	acting := startAction(t, users("board editor", "reader viewer")+s.config(`  - {name: a, title: Restart it, approval: true, runs: 3, wait: 1s, when: [{matchers: [alertname=QueueStuck]}], command: [`+path+"]}\n"))
	acting.user, acting.passwd = "board", "one"
	fake := newProjects(t, map[string]string{"/": "{}"})
	config := func(account, more string) string {
		return users("ann editor", "bob viewer") + more + fmt.Sprintf("servers: [{name: main, url: %q}]\nactions:\n  - {name: web-1, url: %q, basic_auth: {username: %s, password: one}}\n  - {name: gone, url: %q}\n", s.URL, acting.url, account, fake.URL)
	}
	b := startBoard(t, config("board", ""))
	b.user, b.passwd = "ann", "one"
	waiting := func() []approval.Waiting { return b.page().Actions.Waiting }
	waitFor(t, "the run", func() bool { return len(waiting()) == 1 })
	one := waiting()[0]
	if one.Server != "web-1" || one.Title != "Restart it" || one.Does != "act.sh" || one.Alerts[0]["instance"] != "node-1" || strings.Join(one.Reasons, "") != `alertname="QueueStuck": QueueStuck (node-1)` || one.Since.IsZero() {
		t.Errorf("waiting: %+v", one)
	}
	if got := fmt.Sprint(b.page().Actions.Servers); got != "[{web-1 } {gone it does not answer like ba-action: check its address}]" {
		t.Errorf("servers: %s", got)
	}
	answer := func(server, id string, approve bool) string {
		status, text := b.post("approvals", fmt.Sprintf(`{"server":%q,"id":%q,"approve":%t}`, server, id, approve))
		return fmt.Sprintf("%d %s", status, text)
	}
	for got, want := range map[string]string{
		answer("x", one.ID, true):      `400 "unknown ba-action"`,
		answer("web-1", "", true):      `400 "invalid request: id is required"`,
		answer("web-1", "other", true): `502 "this run no longer waits: someone answered, or its conditions are no longer met, or they found something else"`,
		answer("gone", one.ID, true):   `502 "it does not answer like ba-action: check its address"`,
	} {
		if got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
	b.user = "bob"
	if got := answer("web-1", one.ID, true); got != `403 "your account can only read"` || runs() != 0 {
		t.Errorf("a viewer: %s", got)
	}
	b.user = "ann"
	if got := answer("web-1", one.ID, true); got != `200 {"missing":0}` {
		t.Errorf("approval: %s", got)
	}
	if left := waiting(); len(left) == 1 && left[0].ID == one.ID { // The page is up to date before the answer.
		t.Errorf("still there: %+v", left)
	}
	waitFor(t, "the next one", func() bool { return len(waiting()) == 1 })
	if got := acting.actions()["a"]; runs() != 1 || got.History[0].By != "ann, through board" {
		t.Errorf("%d runs: %+v", runs(), got)
	}
	if got := answer("web-1", waiting()[0].ID, false); got != `200 {"missing":0}` || len(waiting()) != 0 {
		t.Errorf("refusal: %s", got)
	}
	if got := acting.actions()["a"]; got.History[0].Result != "refused" || got.History[0].By != "ann, through board" {
		t.Errorf("refused: %+v", got)
	}

	// The account of ba-dashboard must be allowed to approve too.
	acting.configure(users("board editor", "reader viewer") + s.config(`  - {name: a, title: Other, approval: true, when: [{query: up}], command: [`+path+"]}\n"))
	b.configure(config("reader", ""))
	b.reload()
	waitFor(t, "another one", func() bool { all := waiting(); return len(all) == 1 && all[0].Title == "Other" })
	if got := answer("web-1", waiting()[0].ID, true); got != `502 "ba-action refuses the account of this program: it needs the role editor"` {
		t.Errorf("a viewer of ba-action: %s", got)
	}
	b.configure(config("board", "read_only: true\n"))
	b.reload()
	if got := answer("web-1", waiting()[0].ID, true); got != `403 "this ba-dashboard is read-only"` || runs() != 1 {
		t.Errorf("read-only: %s", got)
	}
	acting.stop()
	waitFor(t, "the outage", func() bool {
		return len(waiting()) == 0 && strings.Contains(b.page().Actions.Servers[0].Error, "connection refused")
	})
	if strings.Contains(b.logs.String(), "password") {
		t.Errorf("logs: %s", b.logs)
	}
}

func TestActionAccess(t *testing.T) {
	s := newSite(t)
	path, _ := script(t, "")
	b := startAction(t, "accounts: {users: [{name: ann, password_hash: '"+hashed(t, "one")+"', role: viewer}]}\n"+s.config("  - {name: a, when: [{query: up}], command: ["+path+"]}\n"))
	for path, want := range map[string]int{"/ba-action/": 200, "/": 302, "/api/ba-action/v1/actions": 401, "/api/ba-action/v1/session": 401, "/metrics": 401, "/-/healthy": 200} {
		b.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		if response, _ := b.ask("GET", path); response.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, response.StatusCode, want)
		}
	}
}

func TestActionCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yml")
	const servers = "servers: [{name: a, url: 'http://a'}]\ndatasources: [{name: m, type: prometheus, url: 'http://m'}]\n"
	one := func(more string) string { return servers + "actions: [{name: a, " + more + "}]" }
	const when, run = "when: [{query: up}]", ", command: [sh]"
	for config, want := range map[string]string{
		one(when + run): "",
		one("when: [{matchers: ['a=\"b\"'], muted: true}, {query: up, datasource: m}], for: 1m, runs: 3, wait: 1m, reset_after: 1d, timeout: 1m" + run): "",
		one(when + ", request: {url: 'https://a/b', method: PUT, body: '', timeout: 3s}"):                                                               "",
		one(when + run + ", approval: true"): `action "a": approval needs accounts, or basic_auth_users in web`,
		one(when+run+", approval: true") + "\nweb: {basic_auth_users: {a: '" + hashed(t, "one") + "'}}": "",
		one(when + run + ", approval: 0"):     "invalid approval, want true for one person, or the number of people, 10 at most",
		one(when + run + ", approval: 11"):    "invalid approval",
		one(when + run + ", approval: often"): "invalid approval",
		one(when + run + ", approval: false"): "",
		one(when+run+", approval: 2") + "\nweb: {basic_auth_users: {a: '" + hashed(t, "one") + "'}}":                                              "",
		one(when+run+", approval: 2") + "\n" + editors(t, "ann"):                                                                                  `action "a": it needs the approval of 2 people, but only 1 can give it`,
		one(when+run+", approval: 2") + "\n" + editors(t, "ann", "Ann"):                                                                           "only 1 can give it",
		one(when+run+", approval: 2") + "\n" + editors(t, "ann", "bob"):                                                                           "",
		one(when+run+", approval: 2") + "\non_behalf_of: [ann]\n" + editors(t, "ann"):                                                             "",
		one(when+run) + "\non_behalf_of: [bob]\n" + editors(t, "ann"):                                                                             `on_behalf_of: "bob" is not a user with the role editor`,
		one(when+run) + "\non_behalf_of: [ann, ann]\n" + editors(t, "ann"):                                                                        `on_behalf_of has "ann" twice`,
		one(when+run) + "\nexternal_url: x":                                                                                                       "invalid external_url",
		one(when + run + `, hours: [{weekdays: ["monday:friday"], times: [{start_time: "22:00", end_time: "24:00"}], location: Europe/Paris}]`):   "",
		one(when + run + ", hours: []"):                                                                                                           "hours must have at least one time interval",
		one(when + run + ", hours: [{days: [monday]}]"):                                                                                           `unknown field "days"`,
		one(when + run + ", hours: [{weekdays: [someday]}]"):                                                                                      "someday",
		one(when + run + ", hours: [{location: Nowhere/City}]"):                                                                                   "Nowhere/City",
		one(when + run + `, hours: [{times: [{start_time: "22:00", end_time: "06:00"}]}]`):                                                        "start time cannot be equal or greater than end time",
		one(when + run + ", during_maintenance: true"):                                                                                            "during_maintenance needs incidents",
		one(when+run+", during_maintenance: true") + "\nincidents: {url: 'http://a'}":                                                             "",
		one(when+run) + "\nincidents: {timeout: 1s}":                                                                                              "url is required",
		one(when+run+", limits: [l]") + "\nlimits: [{name: l, at_once: 1, runs: 2, per: 1h}, {name: m, at_once: 1}, {name: n, runs: 1, per: 1s}]": "",
		one(when + run + ", limits: [l]"):                                                                                                         `unknown limit "l"`,
		one(when+run+", limits: [l, l]") + "\nlimits: [{name: l, at_once: 1}]":                                                                    `the limit "l" is given twice`,
		one(when+run) + "\nlimits: [{name: l, at_once: 1}, {name: l, at_once: 1}]":                                                                `limit "l" is defined twice`,
		one(when+run) + "\nlimits: [{name: l}]":                                                                                                   "a limit needs at_once, or runs and per",
		one(when+run) + "\nlimits: [{at_once: 1}]":                                                                                                "name is required",
		one(when+run) + "\nlimits: [{name: l, runs: 1}]":                                                                                          "runs and per go together",
		one(when+run) + "\nlimits: [{name: l, at_once: 1, per: 1h}]":                                                                              "runs and per go together",
		one(when+run) + "\nlimits: [{name: l, at_once: 0}]":                                                                                       "at_once must be at least 1",
		one(when+run) + "\nlimits: [{name: l, runs: 1, per: 1ms}]":                                                                                "per must be at least 1s",
		one(when+run) + "\nincidents: x":                                                                                                          "incidents must be a mapping",
		servers:                                                                                                                                   "actions must have at least one action",
		"actions: []":                                                                                                                             "servers must have at least one server",
		one("command: [sh]"):                                                                                                                      "when must have at least one condition",
		one(when):                                                                                                                                 "an action needs command or request, and not both",
		one(when + run + ", request: {url: 'http://a'}"):                                                                                          "an action needs command or request, and not both",
		one(when + ", command: sh"):                                                                                                               "command must be a list",
		one(when + ", command: []"):                                                                                                               "command must be a list with a program",
		one(when + ", command: [no-such-program]"):                                                                                                `action "a": the program "no-such-program" cannot be run: executable file not found`,
		one(when + ", command: [./missing.sh]"):                                                                                                   `missing.sh" cannot be run: `,
		one(when + ", command: [./c.yml]"):                                                                                                        "permission denied",
		one(when + ", request: {method: PUT}"):                                                                                                    "url is required",
		one(when + ", request: {url: ''}"):                                                                                                        "url must not be empty",
		one(when + ", request: {url: 'http://a', method: x}"):                                                                                     "invalid method, want POST, PUT, PATCH, DELETE, GET",
		one(when + ", request: x"):                                                                                                                "request must be a mapping",
		one(when + ", request: {url: 'http://a', method: GET, body: a}"):                                                                          "body needs another method than GET",
		one(when + ", request: {url: 'http://a'}, timeout: 1s"):                                                                                   "timeout is for a command",
		one("when: [{}]" + run):                                                                                                                   "a condition needs matchers or query, and not both",
		one("when: [{query: up, matchers: [a=b]}]" + run):                                                                                         "a condition needs matchers or query, and not both",
		one("when: [{query: ''}]" + run):                                                                                                          "query must not be empty",
		one("when: [{query: up, muted: true}]" + run):                                                                                             "muted",
		one("when: [{query: up, datasource: x}]" + run):                                                                                           `unknown data source "x"`,
		one("when: [{matchers: []}]" + run):                                                                                                       "matchers must need a label",
		one("when: [{matchers: ['a!=\"b\"']}]" + run):                                                                                             "matchers must need a label",
		one("when: [{matchers: ['a b']}]" + run):                                                                                                  "invalid matchers",
		one(when + run + ", runs: 0"):                                                                                                             "runs must be at least 1",
		one(when + run + ", wait: 0s"):                                                                                                            "wait must be at least 1s",
		one(when + run + ", reset_after: 1ms"):                                                                                                    "reset_after must be at least 1s",
		one(when + run + ", for: -1s"):                                                                                                            "for",
		one(when + run + ", timeout: 2h"):                                                                                                         "timeout must be positive, and 1h at most",
		one(when+run) + "\nalerts: {level: x}":                                                                                                    "invalid level, want critical, high, medium, low or none",
		one(when+run) + "\nalerts: {level: none, labels: {action: x}}":                                                                            "the label action is the one of ba-action",
		servers + "actions: [{name: a, " + when + run + "}, {name: a, " + when + run + "}]":                                                       `action "a" is defined twice`,
		"servers: [{name: a, url: 'http://a'}]\nactions: [{name: a, " + when + run + "}]":                                                         "datasource is required, as the configuration has 0 data sources",
	} {
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, logs strings.Builder
		code := action.Run(t.Context(), []string{"check", "--config", path}, "1", &out, &logs)
		if want == "" && (code != 0 || !strings.Contains(out.String(), "valid, actions: 1, only tried: 0")) || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) {
			t.Errorf("%s: code %d, want %q: %s", config, code, want, logs.String())
		}
	}

	// A relative path starts from the directory of the file, even if that is the current one.
	t.Chdir(filepath.Dir(path))
	for name, content := range map[string]string{"act.sh": "#!/bin/sh\n", "c.yml": one(when + ", command: [./act.sh]")} {
		if err := os.WriteFile(name, []byte(content), 0o700); err != nil { //nolint:gosec // It must be executable.
			t.Fatal(err)
		}
	}
	var logs strings.Builder
	if code := action.Run(t.Context(), []string{"check", "--config", "c.yml"}, "1", io.Discard, &logs); code != 0 {
		t.Errorf("code %d: %s", code, logs.String())
	}
}

// An alert of ba-action must end when a reload turns its alerts off.
func TestActionAlertsOff(t *testing.T) {
	s := newSite(t, stuck)
	path, _ := script(t, "exit 3")
	config := s.config("  - {name: failing, when: [{matchers: [alertname=QueueStuck]}], command: [" + path + "], runs: 1}\n")
	b := startAction(t, config)
	b.waitAction("failing", "stopped 1/1 failed")
	waitFor(t, "the alert", func() bool { return s.alert("failing") != "" })
	b.configure(config + "alerts: {level: none}\n")
	b.reload()
	waitFor(t, "the end of the alert", func() bool { return s.alert("failing") == "" })
}
