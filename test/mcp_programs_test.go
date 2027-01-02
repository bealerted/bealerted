package test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/action"
	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/inventory"
	"github.com/bealerted/bealerted/internal/status"
	"github.com/bealerted/bealerted/internal/watch"
)

// checkAccess tries the tools of an editor, alice, and of a viewer, bob.
func checkAccess(t *testing.T, b *board, reading, changes string) (alice, bob *assistant) {
	t.Helper()
	if _, err := connect(t, b.url, "", ""); err == nil {
		t.Error("without a password, the assistant is connected")
	}
	alice, bob = newAssistant(t, b.url, "alice", "one"), newAssistant(t, b.url, "bob", "two")
	if got := bob.tools(); got != reading {
		t.Errorf("tools of a viewer: %s", got)
	}
	got := map[string]bool{}
	for name := range strings.FieldsSeq(alice.tools()) {
		got[name] = true
	}
	want := strings.Fields(reading + " " + changes)
	for _, name := range want {
		if !got[name] {
			t.Errorf("an editor does not have %s", name)
		}
	}
	if len(got) != len(want) {
		t.Errorf("tools of an editor: %v", got)
	}
	return alice, bob
}

func TestMCPDashboard(t *testing.T) {
	paris, lyon := startReceiver(t), startReceiver(t)
	paris.post(`[{"labels":{"alertname":"A","team":"db"}},{"labels":{"alertname":"B"}}]`)
	lyon.post(`[{"labels":{"alertname":"A","team":"db"}}]`)
	servers := `servers: [{name: paris, url: "` + paris.url + `"}, {name: lyon, url: "` + lyon.url + `"}, {name: gone, url: "http://127.0.0.1:1"}]` + "\n" + localAccounts(t) + "views: [{name: databases, matchers: [team=db]}]\n"
	b := startBoard(t, servers+allowSilences)
	alice, bob := checkAccess(t, b, "alert_history list_alerts list_changes list_servers list_silences list_views", "create_silence! end_silence!")
	type alerts struct {
		Total    int
		Items    []watch.Alert
		Problems []string
	}
	var list alerts
	waitFor(t, "the alerts", func() bool {
		bob.read("list_alerts", nil, &list)
		return list.Total == 2 && len(list.Problems) == 1
	})
	if !strings.Contains(list.Problems[0], `"gone" does not answer`) {
		t.Errorf("problems: %v", list.Problems)
	}
	for _, c := range []struct {
		arguments map[string]any
		want      int
	}{
		{map[string]any{"filters": []string{"team=db"}}, 1}, {map[string]any{"server": "lyon"}, 1}, {map[string]any{"server": "gone"}, 0}, {map[string]any{"view": "databases"}, 1}, {map[string]any{"view": "databases", "state": "muted"}, 0}, {map[string]any{"state": "muted"}, 0}, {map[string]any{"state": "firing"}, 2},
	} {
		if bob.read("list_alerts", c.arguments, &list); list.Total != c.want {
			t.Errorf("%v: %d alerts, want %d", c.arguments, list.Total, c.want)
		}
	}
	for _, arguments := range []map[string]any{{"server": "rome"}, {"view": "x"}, {"state": "x"}, {"filters": []string{"{"}}} {
		if got := bob.call("list_alerts", arguments); !strings.HasPrefix(got, "error: ") {
			t.Errorf("%v: %s", arguments, got)
		}
	}
	if got := bob.call("list_views", nil); !strings.Contains(got, `{"name":"databases","title":"databases","matchers":"{team=\"db\"}","alerts":1}`) || !strings.Contains(got, `"problems":["`) || !strings.Contains(got, `\"gone\" does not answer`) {
		t.Errorf("views: %s", got)
	}
	if got := bob.call("list_servers", nil); strings.Count(got, `"state":"up"`) != 2 || strings.Count(got, `"state":"down"`) != 1 {
		t.Errorf("servers: %s", got)
	}

	silence := map[string]any{"matchers": []string{"alertname=A", `team=~"d.+"`}, "minutes": 5, "comment": "known", "servers": []string{"paris", "lyon", "gone"}}
	var results struct{ Results []dashboard.ChangeResult }
	alice.read("create_silence", silence, &results)
	if r := results.Results; len(r) != 3 || r[0].Error != "" || r[1].Error != "" || r[2].Error == "" {
		t.Fatalf("results: %+v", r)
	}
	if bob.read("list_alerts", map[string]any{"state": "muted"}, &list); list.Total != 1 || list.Items[0].Labels["alertname"] != "A" {
		t.Errorf("muted alerts: %+v", list)
	}
	var silences struct{ Items []watch.MergedSilence }
	if bob.read("list_silences", map[string]any{"server": "lyon"}, &silences); len(silences.Items) != 1 || silences.Items[0].CreatedBy != "alice" || silences.Items[0].Comment != "known (through an assistant)" || len(silences.Items[0].Targets) != 2 {
		t.Fatalf("silences: %+v", silences)
	}
	targets := map[string]any{"targets": silences.Items[0].Targets}
	if got := bob.call("end_silence", targets); !strings.HasPrefix(got, "error: ") {
		t.Errorf("a viewer ended a silence: %s", got)
	}
	if alice.read("end_silence", targets, &results); len(results.Results) != 2 || results.Results[0].Error != "" {
		t.Errorf("end: %+v", results)
	}
	if got := bob.call("list_changes", map[string]any{"user": "alice"}); !strings.Contains(got, "silence created") || !strings.Contains(got, "silence ended") {
		t.Errorf("changes: %s", got)
	}
	delete(silence, "servers")
	silence["matchers"] = []string{`alertname=~".+"`}
	silence["servers"] = []string{"paris"}
	if got := alice.call("create_silence", silence); !strings.Contains(got, "must be an exact value") {
		t.Errorf("a silence of everything: %s", got)
	}

	// The settings of ba-dashboard remain above those of the assistants.
	b.configure(servers + allowSilences + "read_only: true\n")
	b.reload()
	silence["matchers"] = []string{"alertname=A"}
	waitFor(t, "read_only", func() bool { return strings.Contains(alice.call("create_silence", silence), "read-only") })
	b.configure(servers + "mcp: {enabled: false}\n")
	b.reload()
	waitFor(t, "no assistant", func() bool {
		response, body := b.logged(nil, "GET", "/api/ba-dashboard/v1/alerts", "")
		_, err := connect(t, b.url, "alice", "one")
		return err != nil && response.StatusCode == 401 && body != ""
	})
}

func TestMCPIncident(t *testing.T) {
	server := startReceiver(t)
	server.post(`[{"labels":{"alertname":"DiskFull","host":"a"}},{"labels":{"alertname":"Slow"}}]`)
	conf := `servers: [{name: main, url: "` + server.url + `"}]` + "\n" + localAccounts(t) + "database: {type: sqlite, path: " + filepath.Join(t.TempDir(), "i.db") + "}\n"
	b := startProgram(t, incident.Run, conf+"mcp: {allow: [create_incident, add_message]}\n")
	alice, bob := checkAccess(t, b, "get_incident get_review get_statistics list_alerts list_changes list_incidents list_maintenances list_tasks similar_incidents", "add_message! create_incident!")
	var alerts struct {
		Total int
		Items []incident.PageAlert
	}
	waitFor(t, "the alert", func() bool {
		bob.read("list_alerts", map[string]any{"filters": []string{"alertname=DiskFull"}}, &alerts)
		return alerts.Total == 1
	})
	open := func() (created struct {
		ID     int64
		Status string
	}) {
		t.Helper()
		alice.read("create_incident", map[string]any{"title": "Disk of a", "level": "high", "text": "looking", "alerts": []string{alerts.Items[0].ID}}, &created)
		return created
	}
	first := open()
	if first.ID == 0 || first.Status != "investigating" {
		t.Fatalf("created: %+v", first)
	}
	if got := alice.call("create_incident", map[string]any{"title": "Again", "alerts": []string{alerts.Items[0].ID}}); !strings.HasPrefix(got, "error: ") {
		t.Errorf("an alert in two incidents: %s", got)
	}
	number := map[string]any{"id": first.ID}
	if got := alice.call("add_message", map[string]any{"id": first.ID, "text": "old logs removed"}); strings.HasPrefix(got, "error") {
		t.Fatal(got)
	}
	if got := bob.call("add_message", map[string]any{"id": first.ID, "text": "x"}); !strings.HasPrefix(got, "error: ") {
		t.Errorf("a viewer wrote: %s", got)
	}
	for _, arguments := range []map[string]any{{"id": first.ID, "text": " "}, {"id": 99, "text": "x"}, {"id": first.ID, "text": "x", "public": true}, {"id": first.ID, "text": "x", "status": "resolved"}} {
		if got := alice.call("add_message", arguments); !strings.HasPrefix(got, "error: ") {
			t.Errorf("%v: %s", arguments, got)
		}
	}
	var i incident.Incident
	bob.read("get_incident", number, &i)
	var texts []string
	for _, e := range i.Entries {
		if e.Text != "" {
			texts = append(texts, fmt.Sprintf("%s: %s %t", e.Author, e.Text, e.Public))
		}
	}
	if got := strings.Join(texts, "\n"); !strings.Contains(got, "an assistant, through alice: looking false") || !strings.Contains(got, "an assistant, through alice: old logs removed false") || i.Status != "investigating" {
		t.Errorf("incident %s:\n%s", i.Status, got)
	}
	if got := bob.call("list_alerts", nil); !strings.Contains(got, fmt.Sprintf(`"incident":%d`, first.ID)) {
		t.Errorf("alerts: %s", got)
	}
	if got := bob.call("list_changes", map[string]any{"user": "alice"}); strings.Count(got, `"author":"an assistant"`) != 2 {
		t.Errorf("changes: %s", got)
	}
	if got := bob.call("get_review", number); !strings.Contains(got, `"timeline":`) {
		t.Errorf("review: %s", got)
	}

	// The next one looks like the first.
	b.user, b.passwd = "alice", "one"
	b.must("POST", fmt.Sprintf("incidents/%d/messages", first.ID), incident.Change{Status: "resolved", Text: "bigger disk"})
	second := open()
	if got := bob.call("similar_incidents", map[string]any{"id": second.ID}); !strings.Contains(got, "bigger disk") {
		t.Errorf("similar incidents: %s", got)
	}
	var list incident.List
	if bob.read("list_incidents", nil, &list); len(list.Incidents) != 1 || list.Incidents[0].ID != second.ID {
		t.Errorf("open incidents: %+v", list)
	}
	if bob.read("list_incidents", map[string]any{"resolved": true, "search": "disk"}, &list); len(list.Incidents) != 1 || list.Incidents[0].ID != first.ID {
		t.Errorf("resolved incidents: %+v", list)
	}
	if got := bob.call("list_maintenances", nil); got != `{"maintenances":[],"more":false}` {
		t.Errorf("maintenances: %s", got)
	}
	if got := bob.call("get_incident", map[string]any{"id": 99}); !strings.HasPrefix(got, "error: ") || strings.Contains(got, "{") {
		t.Errorf("unknown incident: %s", got)
	}
}

func TestMCPInventory(t *testing.T) {
	server := newProjects(t, map[string]string{"/old": "1.0.0", "/new": "1.1.0"})
	b := startProgram(t, inventory.Run, localAccounts(t)+`services:
  - {name: web, title: The shop, version: {url: "`+server.URL+`/old"}, latest: {url: "`+server.URL+`/new"}}
  - {name: db, version: {url: "`+server.URL+`/new"}, support: {dates: {1: 2020-01-31}}, latest: {url: "`+server.URL+`/new"}}
  - {name: lost, version: {url: "`+server.URL+`/gone"}, latest: {url: "`+server.URL+`/new"}}
`)
	_, bob := checkAccess(t, b, "get_release_notes get_report list_found_services list_services", "")
	if got := bob.call("get_release_notes", map[string]any{"service": "web"}); !strings.HasPrefix(got, "error: ") || !strings.Contains(got, "does not read the release notes of this service") {
		t.Errorf("notes: %s", got)
	}
	if got := bob.call("list_found_services", nil); !strings.HasPrefix(got, "error: ") || !strings.Contains(got, "it has no find") {
		t.Errorf("found services: %s", got)
	}
	names := func(arguments map[string]any) string {
		t.Helper()
		var list struct{ Items []inventory.Status }
		bob.read("list_services", arguments, &list)
		var all []string
		for _, s := range list.Items {
			all = append(all, s.Name+"="+s.State)
		}
		return strings.Join(all, " ")
	}
	waitFor(t, "the versions", func() bool { return names(nil) == "db=current lost=unknown web=update" })
	for want, arguments := range map[string]map[string]any{"web=update": {"name": "SHOP"}, "lost=unknown": {"state": "unknown"}, "": {"vulnerable": true}, "db=current": {"support": "ended"}} {
		if got := names(arguments); got != want {
			t.Errorf("%v: %s, want %s", arguments, got, want)
		}
	}
	if got := bob.call("list_services", map[string]any{"state": "old"}); !strings.HasPrefix(got, "error: invalid state") {
		t.Errorf("invalid state: %s", got)
	}
	if got := bob.call("list_services", map[string]any{"support": "old"}); !strings.HasPrefix(got, "error: invalid support") {
		t.Errorf("invalid support: %s", got)
	}
}

func TestMCPAction(t *testing.T) {
	s := newSite(t, stuck)
	path, _ := script(t, "")
	b := startAction(t, localAccounts(t)+s.config(`  - {name: a, title: Restart it, approval: true, when: [{matchers: [alertname=QueueStuck]}], command: [`+path+", secret-argument]}\n"))
	alice, bob := checkAccess(t, b, "list_actions list_changes", "")
	waitFor(t, "a run that waits", func() bool {
		return strings.Contains(bob.call("list_actions", map[string]any{"name": "restart", "state": "approval"}), `"total":1`)
	})
	if got := bob.call("list_actions", nil); strings.Contains(got, "secret-argument") {
		t.Errorf("the arguments are shown: %s", got)
	}
	// Nothing in the tools answers it.
	if got := alice.call("approve", nil); !strings.HasPrefix(got, "error: ") {
		t.Errorf("approve: %s", got)
	}
	if got := alice.call("list_changes", nil); !strings.Contains(got, `"events":[]`) {
		t.Errorf("changes: %s", got)
	}
}

func TestMCPStatus(t *testing.T) {
	server := newFakeServer(t, "[]")
	products := "servers: [{name: a, url: '" + server.URL + "/prefix'}]\nproducts: [{name: shop, title: The shop, degraded: [{matchers: [alertname=X]}]}, {name: db, internal: true, degraded: [{matchers: [alertname=Y]}]}]\n"
	b := startProgram(t, status.Run, products+localAccounts(t)+"storage_path: "+filepath.Join(t.TempDir(), "kept")+"\n")
	_, bob := checkAccess(t, b, "get_availability get_public_page list_changes list_products", "")
	if got := bob.call("list_products", nil); !strings.Contains(got, `"name":"db"`) || !strings.Contains(got, `"name":"shop"`) {
		t.Errorf("products: %s", got)
	}
	if got := bob.call("get_availability", nil); strings.Contains(got, `"db"`) || !strings.Contains(got, `"name":"shop","title":"The shop","percent":100,"days":[]`) {
		t.Errorf("availability: %s", got)
	}
	if got := bob.call("get_public_page", nil); strings.Contains(got, `"name":"db"`) || !strings.Contains(got, `"name":"shop"`) {
		t.Errorf("public page: %s", got)
	}
	if got := bob.call("list_changes", nil); !strings.Contains(got, `"events":[]`) {
		t.Errorf("changes: %s", got)
	}
	// Without accounts, the program only talks to the customers.
	open := startProgram(t, status.Run, products+"storage_path: "+filepath.Join(t.TempDir(), "kept")+"\n")
	response, body := open.logged(nil, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if response.StatusCode != 403 || strings.Contains(body, "list_") || strings.Contains(body, "1.2.3") {
		t.Errorf("a customer: status %d: %s", response.StatusCode, body)
	}
}

func TestMCPProgramsConfig(t *testing.T) {
	const servers = "servers: [{name: a, url: 'http://127.0.0.1:1'}]\n"
	for _, c := range []struct {
		run                   command.Runner
		config, section, want string
	}{
		{dashboard.Run, servers, "mcp: {allow: [create_silence]}", ""},
		{dashboard.Run, servers, "mcp: {enabled: true}", ""},
		{dashboard.Run, servers, "mcp:", ""},
		{dashboard.Run, servers, "mcp: {allow: [create_incident]}", `unknown value "create_incident" in allow, want create_silence or end_silence`},
		{incident.Run, servers, "mcp: {allow: [resolve]}", `unknown value "resolve" in allow, want create_incident or add_message`},
		{action.Run, servers + "actions: [{name: a, when: [{matchers: [a=b]}], command: [/bin/true]}]\n", "mcp: {allow: [approve]}", `unknown field "allow" in mcp`},
		{inventory.Run, "services: [{name: a, version: {url: 'http://127.0.0.1:1'}}]\n", "mcp: {allow: []}", `unknown field "allow" in mcp`},
		{inventory.Run, "services: [{name: a, version: {url: 'http://127.0.0.1:1'}}]\n", "mcp: {enabled: false}", ""},
	} {
		code, output := checkProgram(t, c.run, c.config+c.section+"\n")
		if (code == 0) != (c.want == "") || !strings.Contains(output, c.want) {
			t.Errorf("%s: code %d: %s, want %q", c.section, code, output, c.want)
		}
	}
}

func checkProgram(t *testing.T, run command.Runner, config string) (int, string) {
	t.Helper()
	r := &running{t: t, dir: t.TempDir()}
	r.write("c.yml", config)
	var output safeBuffer
	code := run(t.Context(), []string{"check", "--config", filepath.Join(r.dir, "c.yml")}, "1.2.3", &output, &output)
	return code, output.String()
}
