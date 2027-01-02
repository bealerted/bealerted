package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

// The disk refuses the writes for a moment, while a subscriber is told: a later start must not tell them again.
func TestStatusSubscribersDisk(t *testing.T) {
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	slow := fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free)
	server.fire(slow)
	storage := filepath.Join(t.TempDir(), "kept")
	config := `servers: [{name: main, url: "` + server.URL + `/prefix"}]
storage_path: ` + storage + "\n" + twoProducts + "subscriptions:" + emailSettings(mail, ", require_tls: false")
	b := startProgram(t, status.Run, config)
	b.waitStates("degraded: shop=degraded blog=operational")
	if got := b.subscribed("shop", "alice@example.com"); got != 202 {
		t.Fatal(got)
	}
	block := filepath.Join(storage, "subscriptions.json.tmp")
	if err := os.MkdirAll(filepath.Join(block, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	server.fire()
	waitFor(t, "the failure of the disk", func() bool { return strings.Contains(b.logs.String(), "subscriptions are not saved") })
	if err := os.RemoveAll(block); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the address removed from the disk", func() bool {
		data, err := os.ReadFile(filepath.Join(storage, "subscriptions.json"))
		return err == nil && !strings.Contains(string(data), "alice@")
	})
	b.stop()
	b = startProgram(t, status.Run, config)
	b.waitStates("operational: shop=operational blog=operational")
	time.Sleep(3 * time.Second)
	if _, messages := mail.all(); len(messages) != 1 {
		t.Errorf("%d messages to the same person", len(messages))
	}
}
