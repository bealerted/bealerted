package test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/display"
)

func TestDisplayRotation(t *testing.T) {
	const at, later = "2026-01-01T10:00:00Z", "2026-01-01T11:00:00Z"
	server := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(`{"alertname":"Disk","team":"infra","level":"critical"}`, at, free),
		fakeAlert(`{"alertname":"Net","team":"infra","level":"critical"}`, later, free),
		fakeAlert(`{"alertname":"Slow","team":"web","level":"high"}`, at, free),
		fakeAlert(`{"alertname":"Quiet","team":"lab","level":"critical"}`, at, oneSilence),
		fakeAlert(`{"alertname":"Odd","team":"lab"}`, at, free),
	)+"]")
	config := `servers: [{name: a, url: "` + server.URL + `/prefix"}]
screens:
  - {name: infra, matchers: ['team="infra"']}
  - {name: web, title: Web, matchers: ['team="web"']}
  - {name: lab, matchers: ['team="lab"']}
`
	b := startProgram(t, display.Run, config+`rotations:
  - {name: wall, screens: [{name: infra, for: 10s}, {name: web, for: 1m}, {name: infra}, {name: lab}]}
  - {name: high, alert_level: high, screens: [{name: web}, {name: lab}]}
  - {name: never, alert_level: none, screens: [{name: infra}, {name: lab}]}
`)
	read := func(name string) (v display.RotationView, text string) {
		t.Helper()
		response, body := b.ask("GET", "/api/ba-display/v1/screens/"+name)
		if err := json.Unmarshal([]byte(body), &v); err != nil || response.StatusCode != 200 {
			t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
		}
		for _, turn := range v.Turns {
			text += fmt.Sprintf("%s %v ", turn.Screen, turn.Seconds)
		}
		for _, s := range v.Screens {
			text += fmt.Sprintf("| %s %d", s.View.Name, s.Serious)
			if !s.SeriousAt.IsZero() {
				text += s.SeriousAt.Format(" 15:04")
			}
		}
		return v, text
	}
	want := map[string]string{
		"wall":  "infra 10 web 60 infra 30 lab 30 | infra 2 11:00| web 0| lab 0",
		"high":  "web 30 lab 30 | web 1 10:00| lab 0",
		"never": "infra 30 lab 30 | infra 0| lab 0",
	}
	waitFor(t, "the alerts", func() bool { _, text := read("wall"); return text == want["wall"] })
	for name, text := range want {
		v, got := read(name)
		if got != text || v.Name != name || v.Version != "1.2.3" {
			t.Errorf("%s: %q, want %q", name, got, text)
		}
		for _, s := range v.Screens { // The same as the screen alone.
			alone, _ := json.Marshal(b.view(s.View.Name))
			if one, _ := json.Marshal(s.View); string(one) != string(alone) {
				t.Errorf("%s: %s, want %s", name, one, alone)
			}
		}
		if response, body := b.ask("GET", "/ba-display/"+name); response.StatusCode != 200 || !strings.Contains(body, "screen.js") {
			t.Errorf("the page %s: status %d", name, response.StatusCode)
		}
	}
	// An alert whose server no longer answers may still fire.
	server.status.Store(500)
	waitFor(t, "the outage", func() bool { v, _ := read("wall"); return v.Screens[0].View.Servers[0].State == "down" })
	if _, text := read("wall"); text != want["wall"] {
		t.Errorf("outage: %q", text)
	}
	b.configure(config)
	b.reload()
	for _, path := range []string{"/ba-display/wall", "/api/ba-display/v1/screens/wall"} {
		if response, _ := b.ask("GET", path); response.StatusCode != 404 {
			t.Errorf("%s after its removal: status %d", path, response.StatusCode)
		}
	}
}
