package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/status"
)

// The clock of the machine is 10 days late at the start: the days of the file are still there once it is corrected.
func TestStatusHistoryLateClock(t *testing.T) {
	const day = 1440
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	writePast(t, storage, pastState{-3 * day, -10 * day, 'o'})
	days := func() int {
		content, err := os.ReadFile(filepath.Join(storage, "history.json"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(content), "1440o")
	}
	before := days()
	b := startProgram(t, status.Run, shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	for _, d := range b.history()[0].Days {
		if d.Operational > 2 {
			t.Errorf("a day of the future is shown: %+v", d)
		}
	}
	b.stop()
	if after := days(); before == 0 || after < before {
		t.Errorf("%d whole days on the disk before, %d after", before, after)
	}
}
