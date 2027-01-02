package test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/action"
)

// The problem ended while ba-action was stopped or blind, then another one came: first has done nothing for it.
func TestActionNextForAnotherProblem(t *testing.T) {
	t.Parallel()
	for _, how := range []string{"restart", "outage"} {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, stuck)
			first, firsts := script(t, "")
			second, seconds := script(t, "")
			config := func(hours string) string {
				return "storage_path: " + filepath.Join(filepath.Dir(first), "state") + "\n" + s.config(`  - {name: first, `+whenStuck+`for: 5s, command: [`+first+`], check: {after: 1s, otherwise: second}}
  - {name: second, command: [`+second+`]`+hours+`}
`)
			}
			b := startAction(t, config(", hours: [{years: ['2000']}]"))
			b.waitEffect("first", action.Unsolved)
			b.waitAction("second", "held 0/1")
			fresh := func() { // The first problem is over, and another one has just begun.
				s.fire(fakeAlert(stuck, time.Now().UTC().Format(time.RFC3339), free))
			}
			if how == "restart" {
				b.stop()
				fresh()
				b = startAction(t, config(""))
			} else {
				s.change(func() { s.alerts = "503" })
				b.waitAction("first", "unknown 1/1 success")
				b.stop() // Only to open the hours, still blind.
				b = startAction(t, config(""))
				b.waitAction("first", "unknown 1/1 success")
				fresh()
			}
			began := time.Now()
			for time.Since(began) < 7*time.Second {
				if seconds() > 0 {
					t.Fatalf("second ran %s after a new problem, for is 5s, first ran %d times: %q", time.Since(began).Round(100*time.Millisecond), firsts(), b.actions()["second"].History[0].Reasons)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

// After a maintenance, for starts again, also for the next action.
func TestActionNextAfterMaintenance(t *testing.T) {
	t.Parallel()
	var answer atomic.Value
	answer.Store(`{"maintenances":[]}`)
	incidents := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer.Load().(string))) }))
	t.Cleanup(incidents.Close)
	s := newSite(t)
	first, _ := script(t, "")
	second, seconds := script(t, "")
	b := startAction(t, fmt.Sprintf("incidents: {url: %q}\n", incidents.URL)+s.config(`  - {name: first, when: [{query: up}], for: 5s, command: [`+first+`], check: {after: 3s, otherwise: second}}
  - {name: second, command: [`+second+`]}
`))
	b.waitAction("first", "checking 1/1 success")
	answer.Store(`{"maintenances":[{"id":7,"title":"Cables","matchers":[{"name":"instance","value":"q:1"}],"startsAt":"2020-01-01T00:00:00Z","endsAt":"2999-01-01T00:00:00Z"}]}`)
	b.waitEffect("first", action.Unsolved)
	waitFor(t, "the maintenance", func() bool { return strings.Contains(b.actions()["second"].Hold, "#7") })
	answer.Store(`{"maintenances":[]}`)
	began := time.Now()
	for time.Since(began) < 4*time.Second {
		if seconds() > 0 {
			t.Fatalf("second ran %s after the maintenance, for is 5s", time.Since(began).Round(100*time.Millisecond))
		}
		time.Sleep(50 * time.Millisecond)
	}
	waitFor(t, "the next action", func() bool { return seconds() == 1 }) // It is still the same problem.
}
