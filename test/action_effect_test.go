package test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/action"
)

const whenStuck = "when: [{matchers: [alertname=QueueStuck]}], "

// waitEffect waits for the effect of the last run of an action.
func (b *board) waitEffect(name, want string) action.Status {
	b.t.Helper()
	var one action.Status
	waitForLong(b.t, name+" "+want, func() bool {
		one = b.actions()[name]
		return len(one.History) > 0 && one.History[0].Effect == want
	})
	return one
}

func TestActionNotEnough(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, firsts := script(t, "")
	second, seconds := script(t, "cat")
	third, thirds := script(t, "exit 1")
	b := startAction(t, s.config(`  - {name: first, title: The first one, `+whenStuck+`runs: 2, wait: 1s, command: [`+first+`], check: {after: 2s, otherwise: second}}
  - {name: second, command: [`+second+`], check: {after: 1s, otherwise: third}}
  - {name: third, command: [`+third+`], check: {after: 1s}}
`))
	got := b.waitAction("first", "checking 1/2 success")
	if wait := got.CheckAt.Sub(got.History[0].EndedAt); wait != 2*time.Second || got.Otherwise != "second" || got.History[0].Effect != action.Pending {
		t.Errorf("first: %s, %+v", wait, got)
	}
	if one := b.waitAction("second", "standby 0/1"); one.Hold != "it only runs if The first one is not enough" || one.Follows != "The first one" || one.Conditions[0].Text != `alertname="QueueStuck"` {
		t.Errorf("second: %+v", one)
	}
	b.waitMetric(`ba_action_held{action="second"} 0`)
	b.waitAction("first", "checking 2/2 success") // All its runs come before the other action.
	if seconds() != 0 {
		t.Error("the second action ran too early")
	}
	b.waitEffect("first", action.Unsolved)
	b.waitAction("second", "checking 1/1 success")
	run := b.waitEffect("second", action.Unsolved).History[0]
	if reasons := strings.Join(run.Reasons, "; "); reasons != `alertname="QueueStuck": QueueStuck (node-1); The first one was not enough` {
		t.Errorf("reasons: %s", reasons)
	}
	if !strings.Contains(run.Output, `"instance":"node-1"`) {
		t.Errorf("input: %s", run.Output)
	}
	b.waitEffect("third", action.Unsolved) // A run that failed is checked too.
	waitFor(t, "the alert", func() bool { return strings.Contains(s.alert("third"), "the last run failed") })
	// Only the last one needs someone.
	if s.alert("first") != "" || s.alert("second") != "" || b.actions()["second"].Problem != "" {
		t.Errorf("alerts: %q, %q", s.alert("first"), s.alert("second"))
	}
	time.Sleep(1200 * time.Millisecond)
	if firsts() != 2 || seconds() != 1 || thirds() != 1 {
		t.Errorf("runs: %d, %d, %d", firsts(), seconds(), thirds())
	}
	b.waitMetric(`ba_action_checks_total{action="first",effect="unsolved"} 2`)
	b.waitMetric(`ba_action_checks_total{action="first",effect="unknown"} 0`)
}

func TestActionEnough(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, _ := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, s.config(`  - {name: first, `+whenStuck+`wait: 1s, reset_after: 5s, command: [`+first+`], check: {after: 2s, otherwise: second}}
  - {name: second, command: [`+second+`]}
`))
	b.waitAction("first", "checking 1/1 success")
	s.fire()
	b.waitEffect("first", action.Solved)
	b.waitMetric(`ba_action_checks_total{action="first",effect="solved"} 1`)
	// The problem comes back too soon: the action was enough, so the other one does not run.
	s.fire(stuck)
	b.waitAction("first", "stopped 1/1 success")
	waitFor(t, "the alert", func() bool {
		return strings.Contains(s.alert("first"), "or are again")
	})
	b.waitAction("second", "standby 0/1")
	if seconds() != 0 {
		t.Error("the second action ran")
	}
}

// The next action does not run for a problem that ended, then came back.
func TestActionNextTooLate(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, _ := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, s.config(`  - {name: first, `+whenStuck+`command: [`+first+`], check: {after: 1s, otherwise: second}}
  - {name: second, hours: [{years: ["2000"]}], command: [`+second+`]}
`))
	if got := b.waitAction("second", "held 0/1"); got.Hold != "it is outside its hours" {
		t.Errorf("hold: %+v", got)
	}
	if text := s.alert("first"); text != "" {
		t.Errorf("alert: %s", text)
	}
	s.fire()
	b.waitAction("first", "unmet 1/1 success")
	s.fire(stuck)
	b.waitAction("first", "stopped 1/1 success")
	b.waitAction("second", "standby 0/1")
	if seconds() != 0 || b.actions()["first"].History[0].Effect != action.Unsolved {
		t.Errorf("first: %+v", b.actions()["first"])
	}
}

func TestActionEffectUnknown(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, firsts := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, s.config(`  - {name: first, `+whenStuck+`runs: 2, wait: 1s, command: [`+first+`], check: {after: 2s, otherwise: second}}
  - {name: second, command: [`+second+`]}
`))
	b.waitAction("first", "checking 1/2 success")
	s.change(func() { s.alerts = "500" })
	b.waitEffect("first", action.Unclear)
	s.fire(stuck)
	b.waitAction("first", "stopped 1/2 success") // Not even its own second run.
	b.waitAction("second", "standby 0/1")
	want := "nobody could check its effect in time, and its conditions are met"
	waitFor(t, want, func() bool { return strings.Contains(s.alert("first"), want) })
	time.Sleep(1200 * time.Millisecond)
	if firsts() != 1 || seconds() != 0 {
		t.Errorf("runs: %d, %d", firsts(), seconds())
	}
}

// The first action does not run again while the next one still works on the problem.
func TestActionNextStillRuns(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, firsts := script(t, "")
	over := filepath.Join(t.TempDir(), "over")
	second, _ := script(t, "for i in $(seq 300); do [ -e "+over+" ] && exit; sleep 0.1; done")
	b := startAction(t, s.config(`  - {name: first, `+whenStuck+`wait: 1s, reset_after: 1s, command: [`+first+`], check: {after: 1s, otherwise: second}}
  - {name: second, reset_after: 1h, command: [`+second+`]}
`))
	b.waitAction("second", "running 1/1 running")
	s.fire()
	b.waitAction("first", "unmet 0/1 success")
	s.fire(stuck)
	if got := b.waitAction("first", "held 0/1 success"); got.Hold != "second still runs" {
		t.Errorf("hold: %s", got.Hold)
	}
	if err := os.WriteFile(over, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.waitEffect("first", action.Pending) // Once it is over.
	if firsts() != 2 {
		t.Errorf("%d runs", firsts())
	}
}

// Nobody knows what a lost run did: its effect is not checked.
func TestActionLostNotChecked(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	s.hook = "cut"
	second, seconds := script(t, "")
	b := startAction(t, s.config(`  - {name: lost, `+whenStuck+`request: {url: "`+s.URL+`/hook"}, check: {after: 1s, otherwise: second}}
  - {name: second, command: [`+second+`]}
`))
	b.waitAction("lost", "stopped 1/1 unknown")
	time.Sleep(2500 * time.Millisecond)
	if got := b.actions()["lost"]; got.History[0].Effect != "" || seconds() != 0 {
		t.Errorf("lost: %+v", got)
	}
}

func TestActionEffectRestart(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, firsts := script(t, "")
	second, seconds := script(t, "")
	config := func(name, more string) string {
		return "storage_path: " + filepath.Join(filepath.Dir(first), name) + "\n" + s.config(`  - {name: first, `+whenStuck+`command: [`+first+`], check: {after: 3s, otherwise: second}}
  - {name: second, command: [`+second+`]`+more+`}
`)
	}
	// The check goes on after a restart.
	b := startAction(t, config("a", ""))
	b.waitAction("first", "checking 1/1 success")
	b.stop()
	b = startAction(t, config("a", ""))
	b.waitAction("first", "checking 1/1 success")
	b.waitAction("second", "stopped 1/1 success")
	b.stop()
	// A verdict too.
	b = startAction(t, config("b", ", hours: [{years: ['2000']}]"))
	b.waitAction("second", "held 0/1")
	b.stop()
	b = startAction(t, config("b", ""))
	b.waitAction("second", "stopped 1/1 success")
	b.stop()
	// Too long after, it may be another problem.
	b = startAction(t, config("c", ""))
	b.waitAction("first", "checking 1/1 success")
	b.stop()
	time.Sleep(6500 * time.Millisecond)
	b = startAction(t, config("c", ""))
	b.waitEffect("first", action.Unclear)
	b.waitAction("second", "standby 0/1")
	if firsts() != 3 || seconds() != 2 {
		t.Errorf("runs: %d, %d", firsts(), seconds())
	}
}

// The next action has its own approval, dry run and limits.
func TestActionNextProtected(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, _ := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, `accounts: {users: [{name: ann, password_hash: "`+hashed(t, "one")+`", role: editor}]}
limits: [{name: machines, runs: 1, per: 1h}]
`+s.config(`  - {name: a, `+whenStuck+`command: [`+first+`], limits: [machines], check: {after: 1s, otherwise: limited}}
  - {name: limited, limits: [machines], command: [`+second+`]}
  - {name: b, `+whenStuck+`command: [`+first+`], check: {after: 1s, otherwise: asking}}
  - {name: asking, approval: true, command: [`+second+`]}
  - {name: c, `+whenStuck+`command: [`+first+`], check: {after: 1s, otherwise: trial}}
  - {name: trial, dry_run: true, command: [`+second+`]}
  - {name: d, dry_run: true, `+whenStuck+`command: [`+first+`], check: {after: 1s, otherwise: never}}
  - {name: never, command: [`+second+`]}
`))
	b.user, b.passwd = "ann", "one"
	b.waitAction("limited", "held 0/1")
	b.waitAction("trial", "stopped 1/1 trial")
	waitFor(t, "the alert", func() bool { return strings.Contains(s.alert("c"), "still met") }) // A trial changes nothing.
	got := b.waitAction("asking", "approval 0/1")
	if reasons := got.Approval.Reasons; reasons[len(reasons)-1] != "b was not enough" {
		t.Errorf("reasons: %q", reasons)
	}
	b.waitAction("never", "standby 0/1") // Nothing ran before it.
	if seconds() != 0 {
		t.Fatal("it ran without an approval")
	}
	if status, body := b.answer(got.Approval.ID, true, ""); status != 200 {
		t.Fatalf("%d: %s", status, body)
	}
	b.waitAction("asking", "stopped 1/1 success")
	if seconds() != 1 || b.actions()["d"].History[0].Effect != "" {
		t.Errorf("%d runs, d: %+v", seconds(), b.actions()["d"])
	}
}

func TestActionCheckReload(t *testing.T) {
	s := newSite(t, stuck)
	first, _ := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, s.config(`  - {name: first, `+whenStuck+`command: [`+first+`], check: {after: 1h, otherwise: second}}
  - {name: second, command: [`+second+`]}
`))
	b.waitAction("first", "checking 1/1 success")
	b.configure(s.config(`  - {name: first, ` + whenStuck + `command: [` + first + `]}` + "\n"))
	b.reload()
	if got := b.waitAction("first", "stopped 1/1 success"); got.History[0].Effect != "" || !got.CheckAt.IsZero() {
		t.Errorf("first: %+v", got)
	}
	if seconds() != 0 {
		t.Error("the second action ran")
	}
}

func TestActionCheckConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yml")
	const when = "when: [{matchers: [a=b]}], "
	for actions, want := range map[string]string{
		"{name: a, " + when + "check: {}}":                                                          "",
		"{name: a, " + when + "check: {after: 1h, otherwise: b}}, {name: b}":                        "",
		"{name: b, check: {otherwise: c}}, {name: c}, {name: a, " + when + "check: {otherwise: b}}": "",
		"{name: a}": "when must have at least one condition, unless another action names this one in otherwise",
		"{name: a, " + when + "check: {after: 1ms}}":                                                            "after must be at least 1s",
		"{name: a, " + when + "check: {after: 61m}}":                                                            "after must not be longer than reset_after",
		"{name: a, " + when + "check: {otherwise: x}}":                                                          `unknown action "x" in otherwise`,
		"{name: a, " + when + "check: {otherwise: b}}, {name: b, " + when + "}":                                 `when is not for an action that runs after another one: it has the conditions of "a"`,
		"{name: a, " + when + "check: {otherwise: b}}, {name: b, for: 1m}":                                      "for is not for an action",
		"{name: a, " + when + "check: {otherwise: c}}, {name: b, " + when + "check: {otherwise: c}}, {name: c}": `the action "c" already runs after "a"`,
		"{name: a, check: {otherwise: a}}":                                                                      "it runs after itself",
		"{name: a, check: {otherwise: b}}, {name: b, check: {otherwise: a}}":                                    "it runs after itself",
		"{name: a, " + when + "check: {otherwise: b}}, {name: b, check: {otherwise: a}}":                        "when is not for an action",
		"{name: a, " + when + "check: x}":                                                                       "check must be a mapping",
		"{name: a, " + when + "check: {before: 1m}}":                                                            `unknown field "before"`,
	} {
		content := "servers: [{name: a, url: 'http://a'}]\nactions: [" + strings.ReplaceAll(actions, "{name: ", "{command: [sh], name: ") + "]"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, logs strings.Builder
		code := action.Run(t.Context(), []string{"check", "--config", path}, "1", &out, &logs)
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) {
			t.Errorf("%s: code %d, want %q: %s", actions, code, want, logs.String())
		}
	}
}

// late is in front of a site, and gives its alerts after some time: they are already old.
func (s *site) late(t *testing.T, by time.Duration) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := httptest.NewRecorder()
		s.Config.Handler.ServeHTTP(answer, r)
		if strings.HasSuffix(r.URL.Path, "/groups") {
			time.Sleep(by)
		}
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// The alerts that were asked for before the check do not tell the effect of the run.
func TestActionOldAlerts(t *testing.T) { // Not parallel: the reloads of other tests start its slow reads again.
	s := newSite(t, stuck)
	first, _ := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, strings.ReplaceAll(s.config(`  - {name: first, `+whenStuck+`command: [`+first+`], check: {after: 4s, otherwise: second}}
  - {name: second, command: [`+second+`]}
`), s.URL, s.late(t, 1500*time.Millisecond)))
	ended := b.waitAction("first", "checking 1/1 success").History[0].EndedAt
	time.Sleep(time.Until(ended.Add(3600 * time.Millisecond)))
	s.fire()
	waitFor(t, "the effect", func() bool { return b.actions()["first"].History[0].Effect != action.Pending })
	if got := b.actions()["first"].History[0].Effect; got != action.Solved || seconds() != 0 {
		t.Errorf("effect: %s, %d runs of the second action", got, seconds())
	}
}

// Those that were asked for before the end of a run do not start another one.
func TestActionOldAlertsAgain(t *testing.T) { // Not parallel: the reloads of other tests start its slow reads again.
	s := newSite(t, stuck)
	path, runs := script(t, "sleep 1")
	b := startAction(t, strings.ReplaceAll(s.config(`  - {name: first, `+whenStuck+`runs: 2, wait: 1s, reset_after: 1h, command: [`+path+`]}
`), s.URL, s.late(t, 3*time.Second)))
	waitFor(t, "the run", func() bool { return b.actions()["first"].State == "running" })
	s.fire()
	time.Sleep(9 * time.Second)
	if got := b.actions()["first"]; runs() != 1 || got.Conditions[0].State != action.Unmet {
		t.Errorf("%d runs: %+v", runs(), got)
	}
}

// ruleServer only evaluates two rules, QueueStuck and Other. set changes their health, and which ones fire.
func ruleServer(t *testing.T) (address string, set func(stuck, other string, firing ...string)) {
	t.Helper()
	type answers struct{ rules, alerts string }
	var now atomic.Pointer[answers]
	set = func(stuck, other string, firing ...string) {
		list := make([]string, len(firing))
		for i, name := range firing {
			list[i] = `{"labels":{"alertname":"` + name + `","alertgroup":"g"},"annotations":{},"state":"firing","activeAt":"2026-01-01T10:00:00Z","value":"1"}`
		}
		now.Store(&answers{
			`{"data":{"groups":[{"name":"g","rules":[{"name":"QueueStuck","health":"` + stuck + `"},{"name":"Other","health":"` + other + `"}]}]}}`,
			`{"data":{"alerts":[` + strings.Join(list, ",") + `]}}`,
		})
	}
	set("ok", "ok", "QueueStuck", "Other")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bealerted/v1/status":
			_, _ = io.WriteString(w, `{"notifications":false}`)
		case "/api/v1/rules":
			_, _ = io.WriteString(w, now.Load().rules)
		case "/api/v1/alerts":
			_, _ = io.WriteString(w, now.Load().alerts)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL, set
}

// After the restart of a server that only evaluates rules, its old alerts do not tell that a run was not enough.
func TestActionRulesRestart(t *testing.T) {
	t.Parallel()
	address, set := ruleServer(t)
	first, _ := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, `servers: [{name: main, url: "`+address+`"}]
actions:
  - {name: first, `+whenStuck+`command: [`+first+`], check: {after: 5s, otherwise: second}}
  - {name: second, command: [`+second+`]}
`)
	ended := b.waitAction("first", "checking 1/1 success").History[0].EndedAt
	set("unknown", "unknown")
	time.Sleep(time.Until(ended.Add(6500 * time.Millisecond)))
	if got := b.actions()["first"]; got.History[0].Effect != action.Pending || got.Conditions[0].State != action.Unsure || got.Conditions[0].Detail != "no result now from the rule of QueueStuck" {
		t.Errorf("before the first evaluation: %+v", got)
	}
	set("ok", "ok")
	waitForLong(t, "the effect", func() bool { return b.actions()["first"].History[0].Effect == action.Solved })
	if seconds() != 0 {
		t.Error("the second action ran")
	}
}

// An old alert does not start a first run either, until its rule has a result again. After a restart, the server no
// longer has it; if its rule fails, the server still gives it.
func TestActionRulesRestartBefore(t *testing.T) {
	t.Parallel()
	for name, firing := range map[string][]string{"unknown": nil, "err": {"QueueStuck"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			address, set := ruleServer(t)
			path, runs := script(t, "")
			b := startAction(t, `servers: [{name: main, url: "`+address+`"}]
actions:
  - {name: a, `+whenStuck+`for: 5s, command: [`+path+`]}
`)
			state := func() string { return b.actions()["a"].Conditions[0].State }
			waitForLong(t, "the alert", func() bool { return state() == action.Met })
			set(name, "ok", firing...)
			waitForLong(t, "the old alert", func() bool { return state() == action.Unsure })
			time.Sleep(6 * time.Second)
			if runs() != 0 || state() != action.Unsure {
				t.Errorf("%d runs, %s", runs(), state())
			}
			set("ok", "ok", "QueueStuck")
			waitForLong(t, "the run", func() bool { return runs() == 1 })
		})
	}
}

// Another server whose rule works is enough to confirm the alert.
func TestActionRulesConfirmed(t *testing.T) {
	t.Parallel()
	failing, set := ruleServer(t)
	working, _ := ruleServer(t)
	set("err", "ok", "QueueStuck")
	path, runs := script(t, "")
	b := startAction(t, `servers: [{name: failing, url: "`+failing+`"}, {name: working, url: "`+working+`"}]
actions:
  - {name: a, `+whenStuck+`for: 2s, command: [`+path+`]}
`)
	waitForLong(t, "the run", func() bool { return runs() == 1 })
	if got := b.actions()["a"].Conditions[0].State; got != action.Met {
		t.Errorf("state: %s", got)
	}
}

// A rule that does not work says nothing about the others.
func TestActionRulesOther(t *testing.T) {
	t.Parallel()
	address, set := ruleServer(t)
	path, _ := script(t, "")
	b := startAction(t, `servers: [{name: main, url: "`+address+`"}]
actions:
  - {name: a, `+whenStuck+`command: [`+path+`], check: {after: 4s}}
`)
	b.waitAction("a", "checking 1/1 success")
	set("ok", "err")
	waitForLong(t, "the effect", func() bool { return b.actions()["a"].History[0].Effect != action.Pending })
	if got := b.actions()["a"]; got.History[0].Effect != action.Solved || got.Conditions[0].State != action.Unmet {
		t.Errorf("%+v", got)
	}
}
