package test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

// A correction of one hour counts 60 minutes.
func TestStatusCorrectionMinutes(t *testing.T) {
	server, storage := newFakeServer(t, "[]"), t.TempDir()
	writePast(t, storage, pastState{1000, 1, 'o'})
	users := `accounts: {users: [{name: ann, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	b := startProgram(t, status.Run, users+shopConfig(server, storage, ""))
	b.waitStates("operational: shop=operational")
	ann := b.statusLogin("ann", "one")
	start := time.Now().Add(-3 * time.Hour).Truncate(time.Minute).UTC()
	body := fmt.Sprintf(`{"state":"unavailable","from":%q,"until":%q}`, start.Format(time.RFC3339), start.Add(time.Hour).Format(time.RFC3339))
	if got := b.status(ann, "PUT", statusAPI+"corrections/shop", body); got != 200 {
		t.Fatal(got)
	}
	down := 0
	for _, d := range b.history()[0].Days {
		down += d.Unavailable
	}
	_, page := b.ask("GET", "/ba-status/")
	if down != 60 || strings.Contains(page, "1 h 01 min") {
		t.Errorf("one hour is %d minutes, page has 1 h 01 min: %t", down, strings.Contains(page, "1 h 01 min"))
	}
}
