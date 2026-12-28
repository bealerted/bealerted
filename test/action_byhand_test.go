package test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/action"
)

// startByHand starts a program with the users ann and bob, who can edit, and carl, who cannot.
func startByHand(t *testing.T, config string) *board {
	t.Helper()
	user := func(name, role string) string {
		return "{name: " + name + ", password_hash: \"" + hashed(t, "one") + "\", role: " + role + "}"
	}
	b := startAction(t, "accounts: {users: ["+user("ann", "editor")+", "+user("bob", "editor")+", "+user("carl", "viewer")+"]}\n"+config)
	b.user, b.passwd = "ann", "one"
	return b
}

func (b *board) runNow(id string) (int, string) {
	b.t.Helper()
	return b.post("/api/ba-action/v1/runs", `{"id":"`+id+`"}`, "Content-Type", "application/json")
}

// mustRun starts an action with what the page has now.
func (b *board) mustRun(name string) {
	b.t.Helper()
	if status, text := b.runNow(b.actions()[name].ByHand.ID); status != 200 {
		b.t.Fatalf("%s: %d %s", name, status, text)
	}
}

func TestActionByHand(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	path, runs := script(t, "cat")
	b := startByHand(t, s.config("  - {name: a, title: Restart it, "+whenStuck+"by_hand: true, runs: 2, wait: 1s, check: {after: 1s}, command: ["+path+"]}\n  - {name: other, "+whenStuck+"command: ["+path+"]}\n"))
	idle := b.waitAction("a", "unmet 0/2")
	if idle.ByHand == nil || idle.ByHand.ID == "" || idle.ByHand.Refused != "" || b.actions()["other"].ByHand != nil {
		t.Fatalf("status: %+v", idle)
	}

	// Who cannot start it.
	b.user = "carl"
	if status, text := b.runNow(idle.ByHand.ID); status != 403 || !strings.Contains(text, "your account can only read") {
		t.Errorf("a viewer: %d %s", status, text)
	}
	b.user = ""
	if status, _ := b.runNow(idle.ByHand.ID); status != 401 {
		t.Errorf("nobody: %d", status)
	}
	b.user = "ann"
	if status, _ := b.post("/api/ba-action/v1/runs", `{"id":"`+idle.ByHand.ID+`"}`, "Sec-Fetch-Site", "cross-site"); status != 403 {
		t.Errorf("another site: %d", status)
	}
	for body, want := range map[string]int{"": 400, "{}": 400, `{"id":"x"}`: 409, `{"id":"` + strings.Repeat("x", 5000) + `"}`: 400} {
		if status, text := b.post("/api/ba-action/v1/runs", body); status != want {
			t.Errorf("%.20s: %d %s", body, status, text)
		}
	}
	if runs() != 0 {
		t.Fatal("it ran")
	}

	// Many clicks are one run.
	var wait sync.WaitGroup
	var mu sync.Mutex
	started := 0
	for range 8 {
		wait.Go(func() {
			status, _ := b.runNow(idle.ByHand.ID)
			mu.Lock()
			defer mu.Unlock()
			if status == 200 {
				started++
			}
		})
	}
	wait.Wait()
	got := b.waitAction("a", "unmet 1/2 success")
	run := got.History[0]
	if started != 1 || runs() != 1 || run.By != "ann" || !run.ByHand || len(run.Reasons) != 0 || got.ByHand.ID == idle.ByHand.ID {
		t.Errorf("%d started, %d runs: %+v", started, runs(), got)
	}
	// Without the problem, its effect would prove nothing.
	if run.Effect != "" || !strings.Contains(run.Output, `"alerts":[],"queries":[],"startedBy":"ann"`) {
		t.Errorf("run: %+v", run)
	}
	if status, text := b.runNow(got.ByHand.ID); status != 409 || !strings.Contains(text, "it waits 1s between two runs") {
		t.Errorf("too soon: %d %s", status, text)
	}
	time.Sleep(time.Second)
	b.user = "bob"
	b.mustRun("a")
	got = b.waitAction("a", "unmet 2/2 success")
	if want := "it has no run left, until its conditions have not been met for 1h"; got.History[0].By != "bob" || got.ByHand.Refused != want {
		t.Errorf("no run left: %+v", got)
	}
	if status, text := b.runNow(got.ByHand.ID); status != 409 || !strings.Contains(text, "it has no run left") {
		t.Errorf("no run left: %d %s", status, text)
	}
	// The problem comes: the runs by hand count.
	s.fire(stuck)
	b.waitAction("a", "stopped 2/2 success")
	checkTold(t, told(b.audited("ba-action", ""), "runs"), "run started [bob|] Restart it; runs=act.sh\nrun started [ann|] Restart it; runs=act.sh")
}

// An action without conditions is only for people.
func TestActionOnlyByHand(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	path, runs := script(t, "exit 3")
	b := startByHand(t, s.config("  - {name: a, by_hand: true, wait: 1s, reset_after: 2s, steps: [{title: One, command: ["+path+"]}, {title: Two, command: ["+path+"]}]}\n"))
	b.waitAction("a", "unmet 0/1")
	time.Sleep(1200 * time.Millisecond)
	if runs() != 0 {
		t.Fatal("it ran alone")
	}
	b.mustRun("a")
	got := b.waitAction("a", "unmet 1/1 failed")
	if text := steps(got.History[0]); text != "One failed (exit status 3), Two skipped" || got.ByHand.Refused != "it has no run left, until 2s after its last run" || got.Conditions == nil {
		t.Errorf("%s: %+v", text, got)
	}
	waitFor(t, "the alert", func() bool {
		return strings.Contains(s.alert("a"), "the last run failed: step 1 of 2 (One): exit status 3. It cannot be started again until 2s after its last run.")
	})
	b.waitAction("a", "unmet 0/1 failed")
	b.mustRun("a")
	waitFor(t, "the second run", func() bool { return runs() == 2 })
}

func TestActionByHandLimits(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	path, _ := script(t, "")
	slow, _ := script(t, "sleep 2")
	past := `hours: [{years: ["2000"]}], `
	b := startByHand(t, s.config("  - {name: slow, by_hand: true, limits: [one], command: ["+slow+"]}\n"+
		"  - {name: shared, by_hand: true, limits: [one], command: ["+path+"]}\n"+
		"  - {name: closed, by_hand: true, "+past+"command: ["+path+"]}\n"+
		"  - {name: asks, by_hand: true, approval: true, "+whenStuck+"command: ["+path+"]}\n"+
		"  - {name: refused, by_hand: true, approval: true, "+whenStuck+"command: ["+path+"]}\n")+"limits: [{name: one, at_once: 1}]\n")
	b.waitAction("slow", "unmet 0/1")
	b.mustRun("slow")
	b.waitAction("slow", "running 1/1 running")
	for name, want := range map[string]string{"slow": "it runs", "shared": "the limit one allows 1 run at once: slow", "closed": "it is outside its hours"} {
		one := b.actions()[name].ByHand
		if one.Refused != want {
			t.Errorf("%s: %q", name, one.Refused)
		}
		if status, text := b.runNow(one.ID); status != 409 || !strings.Contains(text, "it cannot be started now: "+want) {
			t.Errorf("%s: %d %s", name, status, text)
		}
	}
	b.waitAction("slow", "unmet 1/1 success")
	b.mustRun("shared")
	// The person who starts an action also agrees.
	old := b.waitAction("asks", "approval 0/1").Approval.ID
	b.mustRun("asks")
	if run := b.waitAction("asks", "stopped 1/1 success").History[0]; run.By != "ann" || !run.ByHand || len(run.Reasons) != 1 {
		t.Errorf("run: %+v", run)
	}
	if status, _ := b.answer(old, true, ""); status != 409 {
		t.Errorf("the old request: %d", status)
	}
	if status, text := b.answer(b.waitAction("refused", "approval 0/1").Approval.ID, false, ""); status != 200 {
		t.Fatalf("%d %s", status, text)
	}
	if one := b.waitAction("refused", "stopped 0/1 refused").ByHand; !strings.HasPrefix(one.Refused, "someone refused it") {
		t.Errorf("refused: %+v", one)
	}
}

func TestActionByHandMaintenance(t *testing.T) {
	t.Parallel()
	answer := `{"maintenances":[{"id":7,"title":"Cables","matchers":[{"name":"instance","value":"node-1"}],"startsAt":"2020-01-01T00:00:00Z","endsAt":"2999-01-01T00:00:00Z"}]}`
	incidents := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	t.Cleanup(incidents.Close)
	s := newSite(t, stuck)
	path, runs := script(t, "")
	b := startByHand(t, s.config("  - {name: a, by_hand: true, "+whenStuck+"command: ["+path+"]}\n  - {name: alone, by_hand: true, command: ["+path+"]}\n")+"incidents: {url: '"+incidents.URL+"'}\n")
	waitFor(t, "the maintenance", func() bool {
		return b.actions()["a"].ByHand.Refused == "the maintenance #7 is in progress: Cables"
	})
	if status, _ := b.runNow(b.actions()["a"].ByHand.ID); status != 409 {
		t.Errorf("during a maintenance: %d", status)
	}
	// The silence of the maintenance mutes the alert: no condition is met anymore, but the work goes on.
	s.fire(fakeAlert(stuck, "2026-12-26T00:00:00Z", oneSilence))
	waitFor(t, "the silence", func() bool { return b.actions()["a"].State == "unmet" })
	if one := b.actions()["a"]; one.ByHand.Refused != "the maintenance #7 is in progress: Cables" {
		t.Errorf("with a silence: %+v", one)
	}
	if status, _ := b.runNow(b.actions()["a"].ByHand.ID); status != 409 || runs() != 0 {
		t.Errorf("with a silence: %d, %d runs", status, runs())
	}
	incidents.Close() // An action without conditions has no label that a maintenance could have.
	waitFor(t, "the outage", func() bool { return strings.Contains(b.actions()["a"].ByHand.Refused, "nobody knows") })
	b.mustRun("alone")
	waitFor(t, "the run", func() bool { return runs() == 1 })
}

// Someone can decide what ba-action cannot: during an outage, before the delay, or before the turn of an action.
func TestActionByHandAnyway(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	s.query = "503"
	path, runs := script(t, "")
	b := startByHand(t, s.config("  - {name: unsure, by_hand: true, when: [{query: up}], command: ["+path+"]}\n"+
		"  - {name: early, by_hand: true, for: 1h, check: {after: 1s, otherwise: next}, "+whenStuck+"command: ["+path+"]}\n"+
		"  - {name: next, by_hand: true, command: ["+path+"]}\n"+
		"  - {name: checked, by_hand: true, approval: true, check: {after: 1s, otherwise: last}, "+whenStuck+"command: ["+path+"]}\n"+
		"  - {name: last, command: ["+path+"]}\n"+
		"  - {name: trial, by_hand: true, dry_run: true, command: ["+path+"]}\n"))
	b.waitAction("unsure", "unknown 0/1")
	b.mustRun("unsure")
	if run := b.waitAction("unsure", "unknown 1/1 success").History[0]; len(run.Reasons) != 0 {
		t.Errorf("unsure: %+v", run)
	}
	b.waitAction("next", "standby 0/1")
	b.mustRun("next")
	if run := b.waitAction("next", "stopped 1/1 success").History[0]; run.By != "ann" {
		t.Errorf("next: %+v", run)
	}
	// Before its delay, the effect says nothing: the next action must not run because of it.
	b.waitAction("early", "waiting 0/1")
	b.mustRun("early")
	if run := b.waitAction("early", "stopped 1/1 success").History[0]; run.Effect != "" || len(run.Reasons) != 1 {
		t.Errorf("early: %+v", run)
	}
	// Otherwise, it is a run like the others.
	b.waitAction("checked", "approval 0/1")
	b.mustRun("checked")
	b.waitEffect("checked", action.Unsolved)
	b.waitAction("last", "stopped 1/1 success")
	b.mustRun("trial")
	if run := b.waitAction("trial", "unmet 1/1 trial").History[0]; run.Detail != "it would run now, by hand" || run.By != "ann" {
		t.Errorf("trial: %+v", run)
	}
	if runs() != 5 {
		t.Errorf("%d runs", runs())
	}
}

func TestActionByHandPages(t *testing.T) {
	t.Parallel()
	s := newSite(t)
	path, runs := script(t, "")
	users := editors(t, "ann", "board") + "on_behalf_of: [board]\n"
	config := func(more string) string {
		return users + s.config("  - {name: a, by_hand: true, "+whenStuck+"command: ["+path+"]"+more+"}\n")
	}
	b := startAction(t, config(""))
	b.user, b.passwd = "board", "one"
	old := b.waitAction("a", "unmet 0/1").ByHand.ID
	if status, text := b.runNow(old); status != 403 || !strings.Contains(text, "only a person can start an action") {
		t.Errorf("a program: %d %s", status, text)
	}
	b.user = "ann"
	b.configure(config(", title: Other"))
	b.reload()
	if id := b.actions()["a"].ByHand.ID; id != old {
		t.Error("the identifier changed with the title")
	}
	// A page never starts another command than the one that it shows.
	program := path
	path += ", argument"
	b.configure(config(""))
	b.reload()
	if status, text := b.runNow(old); status != 409 || !strings.Contains(text, "look at the page again") {
		t.Errorf("an old page: %d %s", status, text)
	}
	path = program
	old = b.actions()["a"].ByHand.ID
	b.configure(users + s.config("  - {name: a, "+whenStuck+"command: ["+path+"]}\n"))
	b.reload()
	if status, _ := b.runNow(old); status != 409 || b.actions()["a"].ByHand != nil {
		t.Errorf("without by_hand: %d", status)
	}
	if runs() != 0 {
		t.Error("it ran")
	}
}

func TestActionByHandCheck(t *testing.T) {
	for more, want := range map[string]string{
		"by_hand: true, " + whenStuck:         "",
		"by_hand: true, ":                     "",
		"by_hand: true, approval: true, ":     "",
		"by_hand: false, ":                    "when must have at least one condition",
		"by_hand: true, when: [], ":           "when must have at least one condition",
		"by_hand: true, approval: 2, ":        "by_hand is not for an action that needs the approval of several people",
		"by_hand: true, for: 1m, ":            "for needs when",
		"by_hand: true, check: {after: 1m}, ": "check needs when",
		"by_hand: 3, " + whenStuck:            "by_hand",
	} {
		config := "servers: [{name: a, url: 'http://a'}]\nactions: [{name: a, " + more + "command: [sh]}]\n"
		if err := checkActionConfig(t, config+editors(t, "ann", "bob")); want == "" && err != "" || want != "" && !strings.Contains(err, want) {
			t.Errorf("%s: %s", more, err)
		}
		if err := checkActionConfig(t, config); want == "" && !strings.Contains(err, "needs accounts") {
			t.Errorf("%s: without accounts: %s", more, err)
		}
	}
}

// checkActionConfig returns the errors of a configuration.
func checkActionConfig(t *testing.T, config string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "c.yml")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs strings.Builder
	if code := action.Run(t.Context(), []string{"check", "--config", path}, "1", io.Discard, &logs); code == 0 {
		return ""
	}
	return logs.String()
}
