package test

import (
	"testing"
	"time"
)

// Ann agreed about a problem. During an outage it ended, and maybe another one began: her approval does not count
// for it. TestActionTwoApprovals has the same alert after an outage: there, it counts.
func TestActionApprovalAfterOutage(t *testing.T) {
	again := func(s *site) { s.fire(fakeAlert(stuck, time.Now().UTC().Format(time.RFC3339), free)) }
	for name, tt := range map[string]struct {
		when              string
		outage, afterward func(s *site)
	}{
		"alert":             {whenStuck, func(s *site) { s.alerts = "503" }, again},
		"without an outage": {whenStuck, nil, again},
		"series":            {"when: [{query: up}], ", func(s *site) { s.query = "503" }, func(s *site) { s.change(func() { s.query = oneSeries }) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSite(t, stuck)
			path, runs := script(t, "")
			b := startAction(t, editors(t, "ann", "bob")+s.config("  - {name: a, approval: 2, "+tt.when+"command: ["+path+"]}\n"))
			b.user, b.passwd = "ann", "one"
			id := b.waitAction("a", "approval 0/1").Approval.ID
			if status, text := b.answer(id, true, ""); status != 200 {
				t.Fatalf("%d %s", status, text)
			}
			if tt.outage != nil {
				s.change(func() { tt.outage(s) })
				b.waitAction("a", "unknown 0/1")
			}
			tt.afterward(s)
			waitFor(t, "another request", func() bool { one := b.actions()["a"].Approval; return one != nil && one.ID != id })
			got := b.waitAction("a", "approval 0/1")
			b.user = "bob"
			status, text := b.answer(got.Approval.ID, true, "")
			time.Sleep(300 * time.Millisecond)
			if runs() != 0 {
				t.Errorf("agreed: %v; bob: %d %s, %d runs", got.Approval.Agreed, status, text, runs())
			}
		})
	}
}
