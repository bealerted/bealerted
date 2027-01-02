package test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/incident"
)

// Two people open the same form: the second one does not replace what the first one saved.
func TestIncidentLostEdit(t *testing.T) {
	server := newFakeServer(t, "[]")
	b := startProgram(t, incident.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
database: {path: "`+filepath.Join(t.TempDir(), "a.db")+`"}
`)
	i := b.must("POST", "incidents", incident.Change{Title: "Shop", Level: "low", Text: "First"})
	at := fmt.Sprintf("incidents/%d", i.ID)
	message := fmt.Sprintf("%s/messages/%d", at, i.Entries[1].ID)
	for _, one := range []struct {
		path, want       string
		first, then, now incident.Change
	}{
		{at, "someone changed this incident since you read it",
			incident.Change{Title: "Shop", Level: "critical", Previous: &incident.Previous{Title: "Shop", Level: "low"}},
			incident.Change{Title: "Shop is down", Level: "low", Previous: &incident.Previous{Title: "Shop", Level: "low"}},
			incident.Change{Title: "Shop is down", Level: "critical", Previous: &incident.Previous{Title: "Shop", Level: "critical"}}},
		{message, "someone changed this message since you read it",
			incident.Change{Text: "First, and more", Previous: &incident.Previous{Text: "First"}},
			incident.Change{Text: "Second", Previous: &incident.Previous{Text: "First"}},
			incident.Change{Text: "Second"}}, // Another program may not tell it.
	} {
		b.must("PUT", one.path, one.first)
		if code, _, answer := b.call("PUT", one.path, one.then); code != 409 || !strings.Contains(answer, one.want) {
			t.Errorf("%s: %d %s", one.path, code, answer)
		}
		b.must("PUT", one.path, one.now)
	}
	if i = b.incident(i.ID); i.Title != "Shop is down" || i.Level != "critical" || i.Entries[1].Text != "Second" {
		t.Errorf("incident: %+v", i)
	}
}
