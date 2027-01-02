package test

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/incident"
)

// cutCommit is between the program and PostgreSQL. It loses the answer to the COMMIT of the first change with a statement:
// the database has the change, and the program cannot know it.
func cutCommit(t *testing.T, address, statement string) (string, *atomic.Int64) {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	cuts := &atomic.Int64{}
	serve := func(client net.Conn) {
		defer func() { _ = client.Close() }()
		server, err := (&net.Dialer{Timeout: 5 * time.Second}).Dial("tcp", address)
		if err != nil {
			return
		}
		defer func() { _ = server.Close() }()
		var cut atomic.Bool
		go func() {
			defer func() { _ = server.Close() }()
			changing, buffer := false, make([]byte, 1<<16)
			for {
				n, err := client.Read(buffer)
				if err != nil {
					return
				}
				text := bytes.ToUpper(buffer[:n])
				changing = changing || cuts.Load() == 0 && bytes.Contains(text, []byte(statement))
				if changing && bytes.Contains(text, []byte("COMMIT")) {
					cut.Store(true)
				}
				if _, err := server.Write(buffer[:n]); err != nil {
					return
				}
			}
		}()
		buffer := make([]byte, 1<<16)
		for {
			n, err := server.Read(buffer)
			if err != nil {
				return
			}
			if cut.Load() {
				cuts.Add(1)
				return
			}
			if _, err := client.Write(buffer[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(client)
		}
	}()
	return listener.Addr().String(), cuts
}

// The message of an incident that the database has, although it could not tell it, was never sent: it can be.
func testIncidentLostAnswer(t *testing.T, address string) {
	proxy, cuts := cutCommit(t, address, "INSERT INTO SENDS")
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", "route: {receiver: customers}\nreceivers: [{name: customers, webhook_configs: [{url: \""+newChatServer(t).URL+"\"}]}]\n")
	startStored(t, r)
	b := startProgram(t, incident.Run, fmt.Sprintf(`servers: [{name: a, url: %q}]
public_receivers: [{receiver: customers}]
database: {type: postgresql, address: %q, name: bealerted, username: bealerted, password: bealerted}
`, r.url, proxy))
	change := incident.Change{Title: "Lost answer", Text: "Slow", Public: true, PublicTitle: "Shop", Destinations: []string{"customers"}}
	if code, _, answer := b.call("POST", "incidents", change); code != 503 || cuts.Load() != 1 {
		t.Fatalf("%d %s, %d cuts", code, answer, cuts.Load())
	}
	list := b.incidents("").Incidents
	if len(list) != 1 || list[0].Title != change.Title {
		t.Fatalf("incidents: %+v", list)
	}
	i := b.incident(list[0].ID)
	if got := sendState(i); !strings.Contains(got, "failed") || !strings.Contains(got, "nothing was sent") {
		t.Errorf("the send: %s", got)
	}
	b.waitMetric("ba_incident_unsaved_results 1")
	b.must("POST", fmt.Sprintf("incidents/%d/messages/%d/send", i.ID, i.Entries[len(i.Entries)-1].ID), incident.Change{Destinations: []string{"customers"}})
	b.sent(i.ID)
	if got := sendState(b.incident(i.ID)); !strings.Contains(got, "sent") || strings.Contains(got, "failed") {
		t.Errorf("sent again: %s", got)
	}
	// What succeeds is not remembered.
	for range 5 {
		b.must("POST", fmt.Sprintf("incidents/%d/messages", i.ID), change)
		b.sent(i.ID)
	}
	b.waitMetric("ba_incident_unsaved_results 0")
}

// The log tells only once that an issue was created, even if the answer of the database to this change is lost.
func testIncidentLostIssue(t *testing.T, address string) {
	proxy, cuts := cutCommit(t, address, "REFERENCE = $")
	tracker := newFakeTracker(t)
	b := startProgram(t, incident.Run, "servers: [{name: a, url: 'http://127.0.0.1:1'}]\n"+tracker.configuration()+
		fmt.Sprintf("database: {type: postgresql, address: %q, name: bealerted, username: bealerted, password: bealerted}\n", proxy))
	i := b.must("POST", "incidents", incident.Change{Title: "Lost issue"})
	b.call("POST", fmt.Sprintf("incidents/%d/issues", i.ID), incident.Change{Tracker: "app", Title: "Disk", Text: "Full"})
	waitFor(t, "the lost answer", func() bool { return cuts.Load() == 1 })
	time.Sleep(2 * time.Second) // The program tries again after one second.
	i = b.incident(i.ID)
	if len(tracker.received()) != 1 || len(i.Issues) != 1 || i.Issues[0].State != "created" {
		t.Errorf("%d requests, issues %+v", len(tracker.received()), i.Issues)
	}
	if log := incidentLog(i); strings.Count(log, "issue-created") != 1 {
		t.Errorf("the log:\n%s", log)
	}
}
