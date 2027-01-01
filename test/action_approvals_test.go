package test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/incident"
)

// editors are users with the password one.
func editors(t *testing.T, names ...string) string {
	t.Helper()
	hash := hashed(t, "one")
	all := make([]string, len(names))
	for i, name := range names {
		all[i] = fmt.Sprintf("{name: %s, password_hash: %q, role: editor}", name, hash)
	}
	return "accounts: {users: [" + strings.Join(all, ", ") + "]}\n"
}

// as answers with the account of someone.
func (b *board) as(user, id string, approve bool, more string) string {
	b.t.Helper()
	b.user, b.passwd = user, "one"
	status, text := b.answer(id, approve, more)
	return fmt.Sprintf("%d %s", status, strings.TrimSpace(text))
}

func names(all []approval.Agreement) string {
	var texts []string
	for _, one := range all {
		texts = append(texts, strings.TrimSuffix(one.Name+"/"+one.Through, "/"))
	}
	return strings.Join(texts, " ")
}

func TestActionTwoApprovals(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	directory := t.TempDir()
	users := editors(t, "ann", "bob", "Cid", "board")
	config := func(people int, more string) string {
		return "storage_path: " + directory + "\n" + users + "on_behalf_of: [board]\n" +
			s.config(fmt.Sprintf("  - {name: a, title: Restart it, approval: %d, when: [{matchers: [alertname=QueueStuck]}], runs: 3, wait: 1s, reset_after: 1s, command: [%s]%s}\n", people, path, more))
	}
	b := startAction(t, config(2, ""))
	b.user, b.passwd = "ann", "one"
	agreed := func() string {
		t.Helper()
		one := b.actions()["a"].Approval
		if one == nil {
			return "nothing waits"
		}
		var all []approval.Agreement
		for _, a := range one.Agreed {
			if a.At.IsZero() {
				t.Error("an approval has no time")
			}
			all = append(all, approval.Agreement{Name: a.Name, Through: a.Through})
		}
		return fmt.Sprintf("%d %s", one.Needed, names(all))
	}
	expectAgreed := func(what, want string) {
		t.Helper()
		if got := agreed(); got != want {
			t.Errorf("%s: approvals = %q, want %q", what, got, want)
		}
	}
	expect := func(what, got, want string) {
		t.Helper()
		if !strings.Contains(got, want) {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	first := b.waitAction("a", "approval 0/3").Approval.ID
	waitFor(t, "the alert", func() bool { return s.alert("a") != "" })
	s.change(func() {
		if got := s.received["a"].Annotations["summary"]; got != "Restart it waits for the approval of 2 people" {
			t.Errorf("alert: %s", got)
		}
	})
	expectAgreed("nobody yet", "2 ")

	// The same person, with the same account, another one or another case, is never two people.
	expect("the first one", b.as("ann", first, true, ""), `200 {"missing":1}`)
	for user, more := range map[string]string{"ann": "", "board": `,"onBehalfOf":" ANN "`} {
		expect("ann again", b.as(user, first, true, more), "409 \"you already approved it")
	}
	// Nor someone who gives the name of others, nor a program that does not tell for whom.
	expect("another name", b.as("ann", first, true, `,"onBehalfOf":"bob"`), `409 "ba-action does not know that \"ann\" answers for other people`)
	expect("no name", b.as("board", first, true, ""), `409 "this account answers for other people`)
	time.Sleep(1200 * time.Millisecond) // The other looks at the conditions keep it.
	if got := agreed(); got != "2 ann" || runs() != 0 {
		t.Fatalf("%s, %d runs", got, runs())
	}

	// Several people agree at the same time: it runs once.
	var wg sync.WaitGroup
	answers := make([]string, 6)
	b.user = "board"
	for i := range answers {
		wg.Go(func() {
			status, text := b.answer(first, true, fmt.Sprintf(`,"onBehalfOf":"p%d"`, i))
			answers[i] = fmt.Sprintf("%d %s", status, strings.TrimSpace(text))
		})
	}
	wg.Wait()
	slices.Sort(answers)
	if answers[0] != `200 {"missing":0}` || !strings.HasPrefix(answers[1], "409 ") {
		t.Errorf("answers: %q", answers)
	}
	second := b.waitAction("a", "approval 1/3 success")
	if by := second.History[0].By; !strings.HasPrefix(by, "ann; p") || !strings.HasSuffix(by, ", through board") || runs() != 1 {
		t.Errorf("%d runs, by %s", runs(), by)
	}
	expectAgreed("the next run", "2 ")

	// Something else is found: who agreed did not see it.
	expect("one of two", b.as("bob", second.Approval.ID, true, ""), `{"missing":1}`)
	s.fire(stuck, `{"alertname":"QueueStuck","instance":"node-2"}`)
	waitFor(t, "another request", func() bool { one := b.actions()["a"].Approval; return one != nil && one.ID != second.Approval.ID })
	expectAgreed("after a change", "2 ")
	expect("the old page", b.as("Cid", second.Approval.ID, true, ""), "409 \"this run no longer waits")
	// During an outage, an approval does not count.
	third := b.actions()["a"].Approval.ID
	expect("one of two", b.as("bob", third, true, ""), `{"missing":1}`)
	s.change(func() { s.alerts = "500" })
	b.waitAction("a", "unknown 1/3 success")
	expect("outage", b.as("Cid", third, true, ""), "409 \"nobody knows")
	s.fire(stuck)
	b.waitAction("a", "approval 1/3 success")
	expectAgreed("after the outage", "2 bob")
	// The conditions are looked at again with the last approval.
	s.fire()
	b.waitAction("a", "unmet 0/3 success") // After reset_after.
	expect("no longer met", b.as("Cid", third, true, ""), "409 \"this run no longer waits")
	if runs() != 1 {
		t.Fatalf("%d runs", runs())
	}

	// One refusal is enough, also from who had approved.
	s.fire(stuck)
	b.waitAction("a", "approval 0/3 success")
	fourth := b.actions()["a"].Approval.ID
	expect("one of two", b.as("ann", fourth, true, ""), `{"missing":1}`)
	expect("a refusal", b.as("ann", fourth, false, ""), "200")
	b.waitAction("a", "stopped 0/3 refused")
	expect("too late", b.as("bob", fourth, true, ""), "409")
	s.fire()
	b.waitAction("a", "unmet 0/3 refused")
	waitFor(t, "the end of the refusal", func() bool { return b.actions()["a"].ResetAt.IsZero() })
	s.fire(stuck)

	// A restart asks again: it does not know who had the right to agree.
	b.waitAction("a", "approval 0/3 refused")
	expect("one of two", b.as("ann", b.actions()["a"].Approval.ID, true, ""), `{"missing":1}`)
	if logs := b.logs.String(); !strings.Contains(logs, "someone approves the run") || !strings.Contains(logs, "the approvals no longer count") {
		t.Errorf("logs: %s", logs)
	}
	b.stop()
	b = startAction(t, config(2, ""))
	b.user, b.passwd = "ann", "one"
	b.waitAction("a", "approval 0/3 refused")
	expectAgreed("after a restart", "2 ")
	// The old agreement no longer counts, but the audit log still records it and the refusal.
	checkTold(t, told(b.audited("ba-action", "?limit=2"), "approvals"),
		"approval given [ann|] Restart it; approvals=1 of 2\nrun refused [ann|] Restart it")

	// Only a reload that changes who can agree resets the approvals.
	expect("one of two", b.as("ann", b.actions()["a"].Approval.ID, true, ""), `{"missing":1}`)
	b.configure(config(2, ", timeout: 9s"))
	b.reload()
	b.waitAction("a", "approval 0/3 refused")
	expectAgreed("after a reload", "2 ann")
	b.configure(strings.Replace(config(2, ""), "on_behalf_of: [board]\n", "", 1))
	b.reload()
	waitFor(t, "another request", func() bool { return agreed() == "2 " })
	expect("not declared", b.as("board", b.actions()["a"].Approval.ID, true, `,"onBehalfOf":"zoe"`), `add it to on_behalf_of`)
	// A refusal stops it, whoever gives it.
	expect("a refusal", b.as("board", b.actions()["a"].Approval.ID, false, `,"onBehalfOf":"zoe"`), "200")
	if runs() != 1 {
		t.Errorf("%d runs", runs())
	}
}

// TestTwoApprovalsElsewhere: two people agree in ba-dashboard and in ba-action.
func TestTwoApprovalsElsewhere(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	acting := startAction(t, editors(t, "board", "bob")+"on_behalf_of: [board]\n"+s.config("  - {name: a, title: Restart it, approval: 2, when: [{matchers: [alertname=QueueStuck]}], command: ["+path+"]}\n"))
	acting.user, acting.passwd = "bob", "one"
	config := editors(t, "ann", "bob") + fmt.Sprintf("servers: [{name: main, url: %q}]\nactions: [{name: x, url: %q, basic_auth: {username: board, password: one}}]\n", s.URL, acting.url)
	b := startBoard(t, config)
	b.user, b.passwd = "ann", "one"
	waitFor(t, "the run", func() bool { return len(b.page().Actions.Waiting) == 1 })
	one := b.page().Actions.Waiting[0]
	if one.Needed != 2 || one.Agreed == nil || len(one.Agreed) != 0 {
		t.Errorf("waiting: %+v", one)
	}
	press := func(user string) string {
		b.user = user
		status, text := b.post("approvals", fmt.Sprintf(`{"server":"x","id":%q,"approve":true}`, one.ID))
		return fmt.Sprintf("%d %s", status, strings.TrimSpace(text))
	}
	if got := press("ann"); got != `200 {"missing":1}` {
		t.Errorf("the first: %s", got)
	}
	if left := b.page().Actions.Waiting; len(left) != 1 || names(left[0].Agreed) != "ann/board" { // Without any wait.
		t.Errorf("waiting: %+v", left)
	}
	if got := press("ann"); !strings.HasPrefix(got, `502 "you already approved it`) {
		t.Errorf("again: %s", got)
	}
	// A read-only dashboard can still show the pending run. It cannot
	// supply the last approval or refuse the run on Bob's behalf.
	b.configure(config + "read_only: true\n")
	b.reload()
	waitFor(t, "the pending run in read-only mode", func() bool {
		page := b.page()
		return page.ReadOnly && len(page.Actions.Waiting) == 1 && page.Actions.Waiting[0].ID == one.ID
	})
	b.user = "bob"
	for _, approve := range []bool{true, false} {
		status, text := b.post("approvals", fmt.Sprintf(`{"server":"x","id":%q,"approve":%t}`, one.ID, approve))
		if status != 403 || !strings.Contains(text, "read-only") {
			t.Fatalf("approve=%t: status %d: %s", approve, status, text)
		}
		pending := acting.actions()["a"].Approval
		if pending == nil || pending.ID != one.ID || len(pending.Agreed) != 1 || runs() != 0 {
			t.Fatalf("approve=%t: pending %+v, %d runs", approve, pending, runs())
		}
		if first := pending.Agreed[0]; first.Name != "ann" || first.Through != "board" {
			t.Fatalf("approve=%t: first agreement %+v", approve, first)
		}
	}

	// Bob can still approve directly in ba-action.
	if got := acting.as("bob", one.ID, true, ""); got != `200 {"missing":0}` {
		t.Errorf("the second: %s", got)
	}
	if got := acting.waitAction("a", "stopped 1/1 success"); got.History[0].By != "ann, through board; bob" || runs() != 1 {
		t.Errorf("%d runs: %+v", runs(), got)
	}
	checkTold(t, told(b.audited("ba-dashboard", ""), "approvals"), "approval given [ann|] Restart it; approvals=1 of 2")
	checkTold(t, told(acting.audited("ba-action", ""), "approvals"), "run approved [bob|] Restart it; approvals=2 of 2\napproval given [board|ann] Restart it; approvals=1 of 2")

	var session struct{ CanApprove bool }
	for user, want := range map[string]bool{"bob": true, "board": false} {
		acting.user = user
		if _, body := acting.ask("GET", "/api/ba-action/v1/session"); json.Unmarshal([]byte(body), &session) != nil || session.CanApprove != want {
			t.Errorf("%s: %s", user, body)
		}
	}
}

// TestIncidentTwoApprovals: the log of the incident tells who agreed, and how many are still needed.
func TestIncidentTwoApprovals(t *testing.T) {
	s := newSite(t, stuck)
	path, runs := script(t, "")
	acting := startAction(t, editors(t, "tickets")+"on_behalf_of: [tickets]\n"+s.config("  - {name: a, title: Restart it, approval: 2, when: [{matchers: [alertname=QueueStuck]}], command: ["+path+"]}\n"))
	acting.user, acting.passwd = "tickets", "one"
	b := startProgram(t, incident.Run, editors(t, "ann", "bob")+fmt.Sprintf("servers: [{name: main, url: %q}]\ndatabase: {path: %q}\nactions: [{name: x, url: %q, basic_auth: {username: tickets, password: one}}]\n",
		s.URL, filepath.Join(t.TempDir(), "a.db"), acting.url))
	b.user, b.passwd = "ann", "one"
	waitFor(t, "the alert", func() bool { return len(b.incidentAlerts().Alerts) == 1 })
	id := b.must("POST", "incidents", incident.Change{Title: "x", Alerts: []string{b.incidentAlerts().Alerts[0].ID}}).ID
	at := fmt.Sprintf("%sincidents/%d/actions", incidentAPI, id)
	waiting := func() []approval.Waiting {
		var found struct{ Waiting []approval.Waiting }
		if _, body := b.ask("GET", at); json.Unmarshal([]byte(body), &found) != nil {
			t.Fatal(body)
		}
		return found.Waiting
	}
	waitFor(t, "the run", func() bool { return len(waiting()) == 1 })
	press := func(user string) int {
		b.user = user
		response, _ := b.logged(nil, "POST", at, fmt.Sprintf(`{"server":"x","id":%q,"approve":true}`, waiting()[0].ID))
		return response.StatusCode
	}
	if code := press("ann"); code != 200 || runs() != 0 {
		t.Fatalf("status %d, %d runs", code, runs())
	}
	if left := waiting(); len(left) != 1 || left[0].Needed != 2 || names(left[0].Agreed) != "ann/tickets" {
		t.Errorf("waiting: %+v", left)
	}
	if code := press("ann"); code == 200 {
		t.Error("the same person approved twice")
	}
	if code := press("bob"); code != 200 {
		t.Errorf("status %d", code)
	}
	if got := acting.waitAction("a", "stopped 1/1 success").History[0].By; got != "ann, through tickets; bob, through tickets" {
		t.Errorf("by %s", got)
	}
	log := incidentLog(b.must("GET", fmt.Sprintf("incidents/%d", id), incident.Change{}))
	if !strings.HasSuffix(log, "\naction-approved by ann: Restart it (approval 1 of 2)\naction-approved by bob: Restart it (approval 2 of 2)") {
		t.Errorf("log: %s", log)
	}
	checkTold(t, told(b.audited("ba-incident", ""), "approvals"), "run approved [bob|] x; approvals=2 of 2\napproval given [ann|] x; approvals=1 of 2\nincident created [ann|] x")
}
