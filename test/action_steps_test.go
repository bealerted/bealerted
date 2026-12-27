package test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/action"
)

// steps writes those of a run, such as "drain success, reboot failed (exit status 1)".
func steps(run action.Record) string {
	all := make([]string, len(run.Steps))
	for i, one := range run.Steps {
		all[i] = one.Title + " " + one.Result
		if one.Detail != "" && one.Detail != "exit code 0" {
			all[i] += " (" + one.Detail + ")"
		}
	}
	return strings.Join(all, ", ")
}

func TestActionSteps(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	s.hook = "200"
	first, firsts := script(t, "sleep 1; cat")
	last, lasts := script(t, "echo checked")
	b := startAction(t, s.config(`  - name: machine
    title: Restart the machine
    when: [{matchers: [alertname=QueueStuck]}]
    limits: [machines]
    runs: 2
    wait: 1s
    check: {after: 1s}
    steps:
      - {title: Empty it, command: [`+first+`, secret-argument], timeout: 1m}
      - {request: {url: "`+s.URL+`/hook?token=secret-token"}}
      - {command: [`+last+`]}
`)+"limits: [{name: machines, runs: 1, per: 1h}]\n")
	host := "POST " + strings.TrimPrefix(s.URL, "http://")
	got := b.waitAction("machine", "running 1/2 running")
	if text := steps(got.History[0]); text != "Empty it running, "+host+" waiting, act.sh waiting" {
		t.Errorf("at the start: %s", text)
	}
	if got.Does != "act.sh, then "+host+", then act.sh" || fmt.Sprint(got.Steps) != "[{Empty it act.sh} {"+host+" "+host+"} {act.sh act.sh}]" {
		t.Errorf("status: %s, %v", got.Does, got.Steps)
	}
	run := b.waitEffect("machine", action.Unsolved).History[0]
	if text := steps(run); text != "Empty it success, "+host+" success (HTTP status 200 OK), act.sh success" {
		t.Errorf("at the end: %s", text)
	}
	if run.Result != action.Success || run.Detail != "3 of 3 steps" || run.Output != "" || run.Steps[2].Output != "checked" || !strings.Contains(run.Steps[0].Output, `"action":"machine"`) {
		t.Errorf("run: %+v", run)
	}
	for i, one := range run.Steps {
		if one.EndedAt.Before(one.StartedAt) || i > 0 && one.StartedAt.Before(run.Steps[i-1].EndedAt) {
			t.Errorf("times: %+v", run.Steps)
		}
	}
	// All of it is one run, for the action and for the limit.
	b.waitAction("machine", "held 1/2 success")
	b.waitMetric(`ba_action_runs_total{action="machine",result="success"} 1`)
	if firsts() != 1 || lasts() != 1 || len(s.hooks) != 1 {
		t.Errorf("runs: %d, %d, %d", firsts(), lasts(), len(s.hooks))
	}
	if _, body := b.ask("GET", "/api/ba-action/v1/actions"); strings.Contains(body, "secret-") || strings.Contains(b.logs.String(), "secret-") {
		t.Error("a secret is shown")
	}
}

func TestActionStepsStop(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	s.hook = "cut"
	good, goods := script(t, "")
	bad, _ := script(t, "echo no; exit 3")
	slow, _ := script(t, "sleep 20")
	never, nevers := script(t, "")
	one := func(name, step string) string {
		return "  - {name: " + name + ", " + whenStuck + "steps: [{title: One, command: [" + good + "]}, {title: Two, " + step + "}, {title: Three, command: [" + never + "]}, {title: Four, command: [" + never + "]}]}\n"
	}
	b := startAction(t, s.config(one("failed", "command: ["+bad+"]")+one("late", "timeout: 1s, command: ["+slow+"]")+one("lost", "request: {url: '"+s.URL+"/hook'}")+one("refused", "request: {url: '"+s.URL+"/other'}")))
	for name, want := range map[string]string{
		"failed":  "failed: Two failed (exit status 3)",
		"late":    "failed: Two failed (stopped after 1s: it was not over)",
		"lost":    "unknown: Two unknown (the server may have received it: ",
		"refused": "failed: Two failed (HTTP status 404 Not Found)",
	} {
		result, step, _ := strings.Cut(want, ": ")
		run := b.waitAction(name, "stopped 1/1 "+result).History[0]
		if text := steps(run); !strings.HasPrefix(text, "One success, "+step) || !strings.HasSuffix(text, "), Three skipped, Four skipped") {
			t.Errorf("%s: %s", name, text)
		}
		if !strings.HasPrefix(run.Detail, "step 2 of 4 (Two): ") {
			t.Errorf("%s: %s", name, run.Detail)
		}
	}
	waitFor(t, "the alert", func() bool {
		return strings.Contains(s.alert("failed"), "the last run failed: step 2 of 4 (Two): exit status 3")
	})
	if out := b.actions()["failed"].History[0].Steps[1].Output; out != "no" || goods() != 4 || nevers() != 0 {
		t.Errorf("output %q, %d and %d runs", out, goods(), nevers())
	}
}

func TestActionStepsRestart(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, firsts := script(t, "")
	second, seconds := script(t, "sleep 2")
	third, thirds := script(t, "")
	actions := s.config("  - {name: a, " + whenStuck + "steps: [{title: One, command: [" + first + "]}, {title: Two, command: [" + second + "]}, {title: Three, command: [" + third + "]}]}\n")
	b := startAction(t, actions)
	b.waitAction("a", "running 1/1 running")
	file := filepath.Join(filepath.Dir(b.config), "ba-action-data", "actions.json")
	var during []byte
	waitFor(t, "the second step on the disk", func() bool {
		during, _ = os.ReadFile(file) //nolint:gosec // The test wrote it.
		return strings.Contains(string(during), `"title":"Two","startedAt"`)
	})
	// A stop waits for all the steps: half of an action may be worse than none.
	b.stop()
	if firsts() != 1 || seconds() != 1 || thirds() != 1 {
		t.Errorf("runs: %d, %d, %d", firsts(), seconds(), thirds())
	}
	// After a crash, nothing continues alone.
	if err := os.WriteFile(file, during, 0o600); err != nil {
		t.Fatal(err)
	}
	next := startAction(t, "storage_path: "+filepath.Dir(file)+"\n"+actions)
	run := next.waitAction("a", "stopped 1/1 unknown").History[0]
	if text := steps(run); text != "One success, Two unknown (ba-action stopped during this step), Three skipped" || run.Detail != "ba-action stopped during step 2 of 3 (Two)" {
		t.Errorf("%s: %s", run.Detail, text)
	}
	time.Sleep(1200 * time.Millisecond)
	if thirds() != 1 {
		t.Error("the last step ran after the restart")
	}
}

func TestActionStepsReload(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	first, firsts := script(t, "sleep 2")
	second, seconds := script(t, "")
	config := func(title, more string) string {
		return s.config("  - {name: a, " + whenStuck + "steps: [{title: " + title + ", command: [" + first + "]}, {title: Two, command: [" + second + "]}" + more + "]}\n")
	}
	b := startAction(t, config("One", ""))
	b.waitAction("a", "running 1/1 running")
	b.configure(config("Other", "")) // Neither the run nor the count changes.
	b.reload()
	run := b.waitAction("a", "stopped 1/1 success").History[0]
	if text := steps(run); text != "One success, Two success" || firsts() != 1 {
		t.Errorf("%s, %d runs", text, firsts())
	}
	// Someone corrected it: it can run again.
	b.configure(config("One", ", {title: Three, command: ["+second+"]}"))
	b.reload()
	waitFor(t, "the new steps", func() bool { return seconds() == 3 })
	if text := steps(b.waitAction("a", "stopped 1/1 success").History[0]); text != "One success, Two success, Three success" {
		t.Errorf("after the change: %s", text)
	}
}

// The page and the disk have all the runs: ten steps must not be ten times larger.
func TestActionStepsOutput(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	long, _ := script(t, "head -c 9000 /dev/zero | tr '\\0' x")
	b := startAction(t, s.config("  - {name: many, "+whenStuck+"steps: ["+strings.Repeat("{command: ["+long+"]}, ", 10)+"]}\n  - {name: two, "+whenStuck+"steps: [{command: ["+long+"]}, {command: ["+long+"]}]}\n"))
	for name, want := range map[string]int{"many": 1638, "two": 4096} {
		for _, one := range b.waitAction(name, "stopped 1/1 success").History[0].Steps {
			if got := len(strings.TrimPrefix(one.Output, "…")); got != want {
				t.Errorf("%s: %d characters", name, got)
			}
		}
	}
}

func TestActionStepsApproval(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	path, runs := script(t, "")
	b := startAction(t, "accounts: {users: [{name: ann, password_hash: \""+hashed(t, "one")+"\", role: editor}]}\n"+
		s.config("  - {name: a, approval: true, "+whenStuck+"steps: [{title: One, command: ["+path+"]}, {title: Two, command: ["+path+"]}]}\n"))
	b.user, b.passwd = "ann", "one"
	id := b.waitAction("a", "approval 0/1").Approval.ID
	waitFor(t, "the alert", func() bool { return strings.Contains(s.alert("a"), "It would run act.sh, then act.sh.") })
	if status, text := b.answer(id, true, ""); status != 200 {
		t.Fatalf("%d: %s", status, text)
	}
	if run := b.waitAction("a", "stopped 1/1 success").History[0]; run.By != "ann" || runs() != 2 { // One approval for all the steps.
		t.Errorf("%d runs: %+v", runs(), run)
	}
}

func TestActionStepsTrial(t *testing.T) {
	t.Parallel()
	s := newSite(t, stuck)
	path, runs := script(t, "")
	b := startAction(t, s.config("  - {name: a, dry_run: true, "+whenStuck+"steps: [{title: One, command: ["+path+"]}, {title: Two, command: ["+path+"]}]}\n"))
	if got := b.waitAction("a", "stopped 1/1 trial"); runs() != 0 || len(got.Steps) != 2 || got.History[0].Steps != nil {
		t.Errorf("%d runs: %+v", runs(), got)
	}
}

func TestActionStepsCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yml")
	for more, want := range map[string]string{
		"steps: [{command: [sh]}]": "",
		"steps: [{title: One, command: [sh], timeout: 1h}, {request: {url: 'http://a', timeout: 3s}}]": "",
		"steps: []":              "steps must have from 1 to 10 steps",
		"steps:":                 "steps must have from 1 to 10 steps",
		"steps: {command: [sh]}": "steps must be a list",
		"steps: [" + strings.Repeat("{command: [sh]}, ", 11) + "]":                  "steps must have from 1 to 10 steps",
		"steps: [{command: [sh]}], command: [sh]":                                   `action "a": command is not for an action with steps: write it in a step`,
		"steps: [{command: [sh]}], request: {url: 'http://a'}":                      "request is not for an action with steps",
		"steps: [{command: [sh]}], timeout: 1m":                                     "timeout is not for an action with steps",
		"steps: [{command: [sh]}, {}]":                                              `action "a", step 2: a step needs command or request, and not both`,
		"steps: [{command: [sh], request: {url: 'http://a'}}]":                      "a step needs command or request, and not both",
		"steps: [{command: [sh]}, x]":                                               "must be a mapping",
		"steps: [{command: [sh], timeout: 2h}]":                                     `action "a", step 1: timeout must be positive, and 1h at most`,
		"steps: [{request: {url: 'http://a'}, timeout: 1s}]":                        "timeout is for a command",
		"steps: [{command: [sh], when: []}]":                                        `unknown field "when"`,
		"steps: [{command: [sh]}, {command: [no-such-program]}]":                    `action "a", step 2: the program "no-such-program" cannot be run`,
		"steps: [{command: [sh]}, {request: {url: 'http://a', tls: {ca_file: x}}}]": `action "a", step 2: `,
		"steps: [{command: []}]":                                                    "command must be a list with a program",
	} {
		config := "servers: [{name: a, url: 'http://a'}]\nactions:\n  - name: a\n    when: [{matchers: [a=b]}]\n"
		if more == "steps:" {
			config += "    steps:\n"
		} else {
			config = strings.Replace(config, "  - name: a\n    when: [{matchers: [a=b]}]\n", "  - {name: a, when: [{matchers: [a=b]}], "+more+"}\n", 1)
		}
		if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, logs strings.Builder
		code := action.Run(t.Context(), []string{"check", "--config", path}, "1", &out, &logs)
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) {
			t.Errorf("%s: code %d, want %q: %s", more, code, want, logs.String())
		}
	}
}
