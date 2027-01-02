package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/action"
)

// The disk refuses the end of a run, then works again: a restart must know how the run ended.
func TestActionEndDisk(t *testing.T) {
	s := newSite(t, stuck)
	storage := filepath.Join(t.TempDir(), "kept")
	path, runs := script(t, "sleep 2")
	other, others := script(t, "")
	config := "storage_path: " + storage + "\n" + s.config(`  - {name: first, when: [{matchers: [alertname="QueueStuck"]}], command: [`+path+`], check: {after: 12s, otherwise: second}}
  - {name: second, command: [`+other+`]}
`)
	b := startAction(t, config)
	b.waitAction("first", "running 1/1 running")
	block := filepath.Join(storage, "actions.json.tmp")
	if err := os.MkdirAll(filepath.Join(block, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	b.waitAction("first", "checking 1/1 success")
	waitFor(t, "the failure", func() bool { return strings.Contains(b.logs.String(), "the state is not saved") })
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the end on the disk", func() bool {
		data, err := os.ReadFile(filepath.Join(storage, "actions.json"))
		return err == nil && strings.Contains(string(data), `"success"`)
	})
	if got := b.actions()["first"].State; got != "checking" {
		t.Fatalf("the end is only on the disk with the next change: %s", got)
	}
	b.stop()
	b = startAction(t, config)
	waitForLong(t, "the next action", func() bool { return others() == 1 })
	all := b.actions()
	if all["first"].History[0].Result != action.Success {
		t.Errorf("the run that succeeded is now %q: %s; problem %q", all["first"].History[0].Result, all["first"].History[0].Detail, all["first"].Problem)
	}
	if runs() != 1 || others() != 1 {
		t.Errorf("runs: %d, then %d", runs(), others())
	}
}
