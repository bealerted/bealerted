package test

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/watch"
)

func TestIncidentAudit(t *testing.T) {
	testIncidentAudit(t, `{path: "`+filepath.Join(t.TempDir(), "a.db")+`"}`)
}

func testIncidentAudit(t *testing.T, database string) {
	const at = "2026-01-01T10:00:00Z"
	server := newFakeServer(t, "["+fakeGroup("ops", fakeAlert(`{"alertname":"Volume","host":"1"}`, at, free), fakeAlert(`{"alertname":"Volume","host":"2"}`, at, free), fakeAlert(`{"alertname":"Wait"}`, at, free))+"]")
	users := `accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}, {name: board, password_hash: "` + hashed(t, "one") + `", role: editor}, {name: bob, password_hash: "` + hashed(t, "one") + `"}]}` + "\n"
	config := `servers: [{name: a, url: "` + server.URL + `/prefix"}]` + "\ndatabase: " + database + "\nbackups: {directory: \"" + t.TempDir() + "\"}\n"
	var before time.Time
	t.Run("changes", func(t *testing.T) {
		b := startProgram(t, incident.Run, config+users)
		b.user, b.passwd = "alice", "one"
		waitFor(t, "the alerts", func() bool { return len(b.incidentAlerts().Alerts) == 3 })
		var keys []string
		for _, a := range b.incidentAlerts().Alerts {
			keys = append(keys, a.ID)
		}
		time.Sleep(5 * time.Millisecond)
		before = time.Now()
		i := b.must("POST", "incidents", incident.Change{Title: "Full 100% É", Level: "high", Text: "Hidden words", Alerts: keys[:2]})
		path := fmt.Sprintf("incidents/%d", i.ID)
		i = b.must("POST", path+"/messages", incident.Change{Text: "We look", Status: "identified"})
		message := fmt.Sprintf("%s/messages/%d", path, i.Entries[len(i.Entries)-1].ID)
		b.must("PUT", message, incident.Change{Text: "We repair"})
		b.must("PUT", message, incident.Change{Text: "We repair"}) // Nothing changes.
		b.must("PUT", path, incident.Change{Title: "Disks 100% É", Level: "low"})
		b.must("PUT", path, incident.Change{Title: "Disks 100% É", Level: "low"})
		i = b.must("POST", path+"/alerts", incident.Change{Alerts: keys[2:]})
		b.must("DELETE", fmt.Sprintf("%s/alerts/%d", path, i.Alerts[2].ID), incident.Change{})
		b.must("POST", path+"/messages", incident.Change{Status: "resolved"})
		b.review("PUT", i.ID, incident.Change{Summary: "First"})
		b.review("PUT", i.ID, incident.Change{Summary: "Second", Cause: "Logs", Version: 1})
		b.review("PUT", i.ID, incident.Change{Summary: "Late", Version: 1}) // Refused, like the next ones.
		b.call("POST", path+"/messages", incident.Change{})
		b.call("PUT", path+"/messages/999999", incident.Change{Text: "x"})
		b.call("POST", "incidents", incident.Change{Title: " "})

		b.user = "board" // Another program, for someone.
		plan := incident.Change{Title: "Upgrade", Servers: []string{"a"}, Matchers: []watch.Matcher{{Name: "host", Value: "1"}}, StartsAt: time.Now().Add(time.Hour), EndsAt: time.Now().Add(2 * time.Hour), OnBehalfOf: "zoe"}
		m := b.maintain("POST", "maintenances", plan)
		plan.Title, plan.EndsAt = "Upgrade 2", plan.EndsAt.Add(time.Hour)
		one := fmt.Sprintf("maintenances/%d", m.ID)
		b.maintain("PUT", one, plan)
		b.maintain("POST", one+"/end", incident.Change{OnBehalfOf: "zoe"})
		b.user = "alice"
		b.logged(nil, "POST", incidentAPI+"backups", "{}")

		since := "&from=" + before.UTC().Format("2006-01-02T15:04:05.000Z")
		page := b.audited("ba-incident", "?limit=1000"+since)
		checkTold(t, told(page, "level", "previous level", "status", "previous status", "message", "previous message", "alerts", "alert", "summary", "previous summary", "cause", "labels", "previous target", "servers"),
			strings.Join([]string{
				`backup asked [alice|] `,
				`maintenance canceled [board|zoe] Upgrade 2`,
				`maintenance changed [board|zoe] Upgrade 2; labels={host="1"}; previous target=Upgrade; servers=a`,
				`maintenance planned [board|zoe] Upgrade; labels={host="1"}; servers=a`,
				`review changed [alice|] Disks 100% É; summary=Second; previous summary=First; cause=Logs`,
				`review written [alice|] Disks 100% É; summary=First`,
				`status changed [alice|] Disks 100% É; status=resolved; previous status=identified`,
				`alert removed [alice|] Disks 100% É; alert=Wait; labels={"alertname":"Wait"}`,
				`alerts added [alice|] Disks 100% É; alerts=Wait`,
				`incident changed [alice|] Disks 100% É; level=low; previous level=high; previous target=Full 100% É`,
				`message changed [alice|] Full 100% É; message=We repair; previous message=We look`,
				`message written [alice|] Full 100% É; status=identified; previous status=investigating`,
				`incident created [alice|] Full 100% É; level=high; status=investigating; alerts=Volume (2)`,
			}, "\n"))
		if !page.Stored || page.Retention != 365*86400 || page.Oldest.IsZero() || page.Next != "" || len(page.Actions) < 13 || page.Events[12].TargetID != fmt.Sprint(i.ID) {
			t.Errorf("page = %+v", page)
		}

		// The filters, and the pages.
		for query, want := range map[string]int{
			"user=zoe": 3, "user=board": 3, "user=alice": 10, "action=review+written": 1, "action=x": 0, "word=UPGRADE&word=zoe": 3, "word=100%25+%C3%89": 9, "word=1%25": 0, "word=%27": 0, "word=hidden": 0,
			"to=" + before.Add(-time.Second).UTC().Format(time.RFC3339): 0,
		} {
			if got := len(b.audited("ba-incident", "?"+query+since).Events); got != want {
				t.Errorf("%s: %d events, want %d", query, got, want)
			}
		}
		var ids []string
		for cursor := ""; ; {
			part := b.audited("ba-incident", "?limit=5"+since+"&cursor="+cursor)
			for _, e := range part.Events {
				ids = append(ids, e.ID)
			}
			if cursor = part.Next; cursor == "" {
				break
			}
		}
		for n, e := range page.Events {
			if len(ids) != 13 || ids[n] != e.ID {
				t.Fatalf("pages = %v", ids)
			}
		}
		for _, query := range []string{"cursor=x", "limit=0", "from=x"} {
			if response, body := b.ask("GET", incidentAPI+"audit?"+query); response.StatusCode != 400 || !strings.Contains(body, `{"error":"invalid `) {
				t.Errorf("%s: status %d: %s", query, response.StatusCode, body)
			}
		}
		// Who can read the incidents can read it too.
		b.user = "bob"
		if n := len(b.audited("ba-incident", "?limit=1000"+since).Events); n != 13 {
			t.Errorf("a viewer: %d events", n)
		}
		b.user = ""
		if response, _ := b.ask("GET", incidentAPI+"audit"); response.StatusCode != 401 {
			t.Errorf("nobody: status %d", response.StatusCode)
		}
	})
	t.Run("retention", func(t *testing.T) {
		b := startProgram(t, incident.Run, config) // Without accounts, nobody checks the names.
		b.must("POST", "incidents", incident.Change{Title: "More\nlines", Author: "someone"})
		page := b.audited("ba-incident", "?limit=2")
		checkTold(t, told(page), "incident created [|someone] More lines\nbackup asked [alice|] ")
		if _, body := b.ask("GET", incidentAPI+"session"); !strings.Contains(body, `"audit":true`) {
			t.Errorf("session = %s", body)
		}
		b.configure(config + "audit_retention: 0\n")
		b.reload()
		if response, body := b.ask("GET", incidentAPI+"audit"); response.StatusCode != 404 || !strings.Contains(body, `{"error":"the audit log is disabled"}`) {
			t.Errorf("status %d: %s", response.StatusCode, body)
		}
		b.must("POST", "incidents", incident.Change{Title: "Not recorded"})
		time.Sleep(300 * time.Millisecond)
		b.configure(config + "audit_retention: 2s\n")
		b.reload()
		if n := len(b.audited("ba-incident", "").Events); n != 0 {
			t.Errorf("%d events remain", n)
		}
		b.must("POST", "incidents", incident.Change{Title: "Short"})
		if n := len(b.audited("ba-incident", "").Events); n != 1 {
			t.Errorf("%d events", n)
		}
		time.Sleep(2100 * time.Millisecond)
		b.reload() // Otherwise, once an hour.
		waitFor(t, "the end of the event", func() bool { return len(b.audited("ba-incident", "").Events) == 0 })
	})
}
