package test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestActionLimitAtOnce(t *testing.T) {
	s := newSite(t, stuck)
	directory := t.TempDir()
	// It fails if another one runs.
	path, runs := script(t, "mkdir "+directory+"/lock || exit 9\nsleep 0.7\nrmdir "+directory+"/lock")
	config := "limits: [{name: machines, at_once: 1}, {name: other, at_once: 5}]\n" + s.config("")
	for _, name := range []string{"a", "b", "c", "d"} {
		config += "  - {name: " + name + ", when: [{matchers: [alertname=QueueStuck]}], limits: [other, machines], command: [" + path + "]}\n"
	}
	config += "  - {name: free, when: [{matchers: [alertname=QueueStuck]}], command: [sleep, 0]}\n"
	b := startAction(t, config)
	b.waitAction("free", "stopped 1/1 success")
	held := false
	waitFor(t, "all the runs", func() bool {
		running, over := []string{}, 0
		for name, one := range b.actions() {
			if one.State == "running" {
				running = append(running, name)
			}
			held = held || one.State == "held" && strings.HasPrefix(one.Hold, "the limit machines allows 1 run at once: ") && one.NextAt.IsZero()
			if len(one.History) > 0 && one.History[0].Result == "success" {
				over++
			}
		}
		if len(running) > 1 {
			t.Errorf("together: %v", running)
		}
		return over == 5
	})
	if !held || runs() != 4 {
		t.Errorf("held: %t, %d runs", held, runs())
	}
}

func TestActionLimitRuns(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	storage := t.TempDir()
	action := func(name, matcher, more string) string {
		return "  - {name: " + name + ", when: [{matchers: [" + matcher + "]}], limits: [machines], " + more + "command: [" + path + "]}\n"
	}
	users := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	config := func(per, actions string) string {
		return "storage_path: " + storage + "\nlimits: [{name: machines, runs: 2, per: " + per + "}]\n" + users + s.config(actions)
	}
	first := action("a", "alertname=QueueStuck", "runs: 2, wait: 1s, ") + action("trial", "alertname=QueueStuck", "dry_run: true, ")
	others := action("b", "alertname=QueueStuck", "") + action("trial", "alertname=QueueStuck", "dry_run: true, ") + action("ask", "alertname=QueueStuck", "approval: true, ")
	start := func(content string) *board {
		b := startAction(t, content)
		b.user, b.passwd = "ann", "one"
		return b
	}
	b := start(config("1h", first))
	last := b.waitAction("a", "stopped 2/2 success").History[0].EndedAt // A trial does not count.
	older := b.actions()["a"].History[1].EndedAt
	b.waitAction("trial", "stopped 1/1 trial")

	// Neither a restart nor the removal of the action forgets its runs.
	b.stop()
	b = start(config("1h", others))
	got := b.waitAction("b", "held 0/1")
	if got.Hold != "the limit machines allows 2 runs in 1h" || !got.NextAt.Equal(older.Add(time.Hour)) || !last.After(older) {
		t.Errorf("held: %+v", got)
	}
	b.waitAction("ask", "held 0/1")
	time.Sleep(1200 * time.Millisecond)
	if runs() != 2 {
		t.Fatalf("%d runs", runs())
	}
	b.waitMetric(`ba_action_held{action="b"} 1`)

	// A shorter time: the two runs are old enough, even the last one.
	time.Sleep(time.Until(last.Add(2 * time.Second)))
	b.configure(config("2s", others))
	b.reload()
	b.waitAction("b", "stopped 1/1 success")
	id := b.waitAction("ask", "approval 0/1").Approval.ID
	if status, text := b.answer(id, true, ""); status != 200 {
		t.Errorf("approval: %d %s", status, text)
	}
	b.waitAction("ask", "stopped 1/1 success")
	if runs() != 4 {
		t.Errorf("%d runs", runs())
	}
}

// A request for an approval remains during the run of another action, but nobody can approve it.
func TestActionLimitApproval(t *testing.T) {
	s := newSite(t, stuck)
	path, _ := script(t, "sleep 2")
	b := startAction(t, `accounts: {users: [{name: ann, password_hash: "`+hashed(t, "one")+`", role: editor}]}
limits: [{name: machines, at_once: 1}]
`+s.config(`  - {name: ask, approval: true, limits: [machines], when: [{matchers: [alertname=QueueStuck]}], command: [`+path+`]}
  - {name: other, approval: true, limits: [machines], when: [{matchers: [alertname=QueueStuck]}], command: [`+path+"]}\n"))
	b.user, b.passwd = "ann", "one"
	id, other := b.waitAction("ask", "approval 0/1").Approval.ID, b.waitAction("other", "approval 0/1").Approval.ID
	if status, text := b.answer(other, true, ""); status != 200 {
		t.Fatalf("the first one: %d %s", status, text)
	}
	if status, text := b.answer(id, true, ""); status != 409 || !strings.Contains(text, "it does not run now: the limit machines allows 1 run at once: other") {
		t.Errorf("during the run: %d %s", status, text)
	}
	b.waitAction("ask", "held 0/1")
	if got := b.waitAction("ask", "approval 0/1").Approval.ID; got != id {
		t.Error("it is another request")
	}
	if status, text := b.answer(id, true, ""); status != 200 {
		t.Errorf("after the run: %d %s", status, text)
	}
}

// What the disk does not know does not run, nor counts.
func TestActionLimitDisk(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can always write")
	}
	s := newSite(t)
	path, runs := script(t, "")
	storage := filepath.Join(t.TempDir(), "data")
	b := startAction(t, fmt.Sprintf("storage_path: %s\nlimits: [{name: machines, runs: 1, per: 1h}]\n", storage)+s.config(`  - {name: a, limits: [machines], when: [{matchers: [alertname=QueueStuck]}], command: [`+path+"]}\n"))
	b.waitAction("a", "unmet 0/1")
	if err := os.Chmod(storage, 0o500); err != nil { //nolint:gosec // The directory needs it.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(storage, 0o700) }) //nolint:gosec // The same.
	s.fire(stuck)
	waitFor(t, "the refusal", func() bool { return strings.Contains(b.actions()["a"].Problem, "its state cannot be saved") })
	time.Sleep(1200 * time.Millisecond)
	if runs() != 0 {
		t.Fatalf("%d runs", runs())
	}
	if err := os.Chmod(storage, 0o700); err != nil { //nolint:gosec // The same.
		t.Fatal(err)
	}
	b.waitAction("a", "stopped 1/1 success")
}
