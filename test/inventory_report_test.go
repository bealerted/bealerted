package test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/inventory"
)

// courier is a bealerted that receives messages.
type courier struct {
	*httptest.Server
	mu       sync.Mutex
	status   int // 0 closes the connection once the message is read.
	answer   string
	messages []courierMessage
}

type courierMessage struct {
	Receiver, Title, Text, URL string
	Channels                   []string
}

const allSent = `[{"channel":"email[0]","sent":true,"unknown":false,"error":""},{"channel":"slack[0]","sent":true,"unknown":false,"error":""}]`

func newCourier(t *testing.T) *courier {
	t.Helper()
	c := &courier{status: 200, answer: allSent}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch r.URL.Path {
		case "/api/bealerted/v1/receivers":
			_, _ = io.WriteString(w, `[{"name":"team","channels":["email[0]","slack[0]"]},{"name":"empty","channels":[]}]`)
		case "/api/bealerted/v1/messages":
			var m courierMessage
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
				t.Errorf("message: %v", err)
			}
			c.messages = append(c.messages, m)
			if c.status == 0 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.answer)
		case "/api/v2/alerts":
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *courier) set(status int, answer string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status, c.answer = status, answer
}

func (c *courier) received() []courierMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]courierMessage{}, c.messages...)
}

// reportPlan is a report that was due yesterday, and is due again in a year.
type reportPlan struct {
	t         *testing.T
	directory string
	schedule  string
	due       time.Time
}

func newReportPlan(t *testing.T) *reportPlan {
	t.Helper()
	due := time.Now().UTC().AddDate(0, 0, -1).Truncate(24 * time.Hour).Add(9 * time.Hour)
	if due.Month() == time.February && due.Day() == 29 {
		due = due.AddDate(0, 0, -1)
	}
	return &reportPlan{t, filepath.Join(t.TempDir(), "state"), fmt.Sprintf("0 9 %d %d *", due.Day(), due.Month()), due}
}

// configuration has a report to the receiver team, unless the fields tell something else.
func (p *reportPlan) configuration(server, services, fields string) string {
	return fmt.Sprintf(`servers: [{name: main, url: %q}]
storage_path: %q
report: {schedule: %q, timezone: UTC, receiver: team%s}
%s`, server, p.directory, p.schedule, fields, services)
}

// change edits the state on the disk, as if time had passed. The program must be stopped.
func (p *reportPlan) change(f func(state map[string]any)) {
	p.t.Helper()
	path := filepath.Join(p.directory, "report.json")
	var file struct {
		Version int            `json:"version"`
		SavedAt time.Time      `json:"savedAt"`
		Data    map[string]any `json:"data"`
	}
	if content, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(content, &file); err != nil {
			p.t.Fatal(err)
		}
	}
	if file.Data == nil {
		file.Version, file.Data = 1, map[string]any{"schedule": p.schedule + " UTC", "since": p.due.AddDate(0, 0, -7), "from": p.due.AddDate(0, 0, -7)}
	}
	f(file.Data)
	content, err := json.Marshal(file)
	if err == nil {
		err = os.MkdirAll(p.directory, 0o700)
	}
	if err == nil {
		err = os.WriteFile(path, content, 0o600)
	}
	if err != nil {
		p.t.Fatal(err)
	}
}

// later makes the last attempt older.
func (p *reportPlan) later(d time.Duration) {
	p.change(func(state map[string]any) {
		last := state["last"].(map[string]any)
		for _, name := range []string{"at", "firstAt"} {
			at, err := time.Parse(time.RFC3339Nano, last[name].(string))
			if err != nil {
				p.t.Fatal(err)
			}
			last[name] = at.Add(-d)
		}
	})
}

func (b *board) report() inventory.ReportPreview {
	b.t.Helper()
	response, body := b.ask("GET", inventoryAPI+"report")
	var one inventory.ReportPreview
	if err := json.Unmarshal([]byte(body), &one); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return one
}

// waitReport waits for the state of the last report.
func (b *board) waitReport(want string) inventory.ReportPreview {
	b.t.Helper()
	waitFor(b.t, "the report "+want, func() bool { last := b.report().Last; return last != nil && last.State == want })
	return b.report()
}

func TestInventoryReport(t *testing.T) {
	server := newCourier(t)
	p := newReportPlan(t)
	p.change(func(state map[string]any) {
		state["versions"] = map[string][]string{"grafana": {"11.1.0"}, "gitea": {"1.23.0"}, "loki": {"3.1.0"}, "redis": {"7.0.1"}, "gone": {"1.0"}}
	})
	osv := newOSV(t, map[string][]string{"Bitnami redis": {osvEntry("BIT-1", "CVE-2026-1", "Critical", "Bitnami redis", "introduced 7.0.0, fixed 7.0.5", "")}})
	project := newProjects(t, map[string]string{
		"/grafana": "11.2.0", "/grafana/latest": "12.0.0", "/gitea": "1.22.0", "/gitea/latest": "1.22.0", "/loki": "500", "/loki/latest": "3.1.0",
		"/redis": "7.0.1", "/redis/latest": "7.0.5", "/shop": "4.0", "/postgres": "12.3", "/odd": "today", "/odd/latest": "1.0",
	})
	one := func(name, title, more string) string {
		return fmt.Sprintf("  - {name: %s, title: %s, version: {url: \"%s/%s\"}%s}\n", name, title, project.URL, name, more)
	}
	latest := func(name string) string { return fmt.Sprintf(", latest: {url: \"%s/%s/latest\"}", project.URL, name) }
	config := p.configuration(server.URL, `osv: {url: "`+osv.URL+`"}
services:
`+one("grafana", "Grafana", latest("grafana"))+one("gitea", "Gitea", latest("gitea"))+one("loki", "Loki", latest("loki"))+
		one("redis", "Redis", latest("redis")+", vulnerabilities: {ecosystem: Bitnami, package: redis}")+one("shop", "Shop", "")+
		one("postgres", "PostgreSQL", `, support: {dates: {"12": 2024-11-21}}`)+one("odd", "Odd", latest("odd")), ", url: https://versions.example.com")
	b := startProgram(t, inventory.Run, config)
	got := b.waitReport(inventory.Sent)

	all := server.received()
	if len(all) != 1 {
		t.Fatalf("%d messages: %+v", len(all), all)
	}
	m := all[0]
	if want := "Services: 1 vulnerable, 2 to update, 1 at the end of the maintenance, 2 not known, 2 updated"; m.Title != want {
		t.Errorf("title %q, want %q", m.Title, want)
	}
	_, body, _ := strings.Cut(m.Text, "\n\n")
	if want := `Updated (2):
- Gitea: from 1.23.0 to 1.22.0, an older version
- Grafana: from 11.1.0 to 11.2.0

With known vulnerabilities (1):
- Redis: 7.0.1 has a known vulnerability, critical: CVE-2026-1. Fixed in 7.0.5

To update (2):
- Grafana: 11.2.0 runs, 12.0.0 is the latest (major update)
- Redis: 7.0.1 runs, 7.0.5 is the latest (patch)

With a version whose maintenance ends (1):
- PostgreSQL: 12.3 is no longer maintained since 2024-11-21

Not known (2):
- Loki: the version that runs was never read (HTTP status 500 Internal Server Error)
- Odd: "today" cannot be compared

Up to date, without any known problem: 1 service.

Without any known problem, but nobody looks for the latest version: 1 service.`; body != want {
		t.Errorf("text:\n%s\nwant:\n%s", body, want)
	}
	if want := "From " + p.due.AddDate(0, 0, -7).Format("2006-01-02 15:04") + " to "; !strings.HasPrefix(m.Text, want) {
		t.Errorf("text %q, want %q", m.Text, want)
	}
	if m.Receiver != "team" || m.URL != "https://versions.example.com" || len(m.Channels) != 0 {
		t.Errorf("message %+v", m)
	}
	if !got.Last.Due.Equal(p.due) || !got.Next.Equal(p.due.AddDate(1, 0, 0)) || got.Problem != "" || got.SentAt.IsZero() || !got.From.Equal(got.Last.At) {
		t.Errorf("status %+v, last %+v", got, got.Last)
	}
	if strings.Contains(got.Title, "updated") || !strings.Contains(got.Text, "No version changed.") {
		t.Errorf("the next period starts with %q: %s", got.Title, got.Text)
	}
	b.waitMetric("ba_inventory_report_problem 0")
	if metrics := b.metrics(); !strings.Contains(metrics, "ba_inventory_report_last_sent_timestamp_seconds 1.") {
		t.Errorf("no time of the last report in %s", metrics)
	}
	if info, err := os.Stat(filepath.Join(p.directory, "report.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("state: %v, %v", info, err)
	}

	// Neither a reload nor a restart sends it again, and the next one tells what changed since.
	b.reload()
	b.stop()
	project.set("/loki", "3.2.0")
	project.set("/grafana", "12.0.0")
	b = startProgram(t, inventory.Run, config)
	waitFor(t, "the changes", func() bool {
		text := b.report().Text
		return strings.Contains(text, "Updated (2):\n- Grafana: from 11.2.0 to 12.0.0\n- Loki: from 3.1.0 to 3.2.0\n")
	})
	if n := len(server.received()); n != 1 {
		t.Errorf("%d messages after a restart", n)
	}
}

func TestInventoryReportFailures(t *testing.T) {
	const (
		partial = `[{"channel":"email[0]","sent":true,"unknown":false,"error":""},{"channel":"slack[0]","sent":false,"unknown":false,"error":"HTTP status 403"}]`
		doubt   = `[{"channel":"email[0]","sent":true,"unknown":false,"error":""},{"channel":"slack[0]","sent":false,"unknown":true,"error":"timeout"}]`
	)
	for name, c := range map[string]struct {
		status        int
		answer        string
		state, reason string
		// again are the channels of the second attempt, or "never".
		again string
	}{
		"refused":       {400, `"unknown receiver"`, inventory.Failed, "main: HTTP status 400 Bad Request: \"unknown receiver", ""},
		"old bealerted": {404, "", inventory.Failed, "main cannot send messages: it needs bealerted 0.10.0 or later, with its feature messages", ""},
		"no channel":    {200, "[]", inventory.Failed, "main did not send it to any channel", ""},
		"one channel":   {200, partial, inventory.Failed, "slack[0]: HTTP status 403", "slack[0]"},
		"doubt":         {200, doubt, inventory.MaybeSent, "slack[0]: timeout", "never"},
		"lost":          {0, "", inventory.MaybeSent, "main did not answer, the report may be sent: ", "never"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, project, p := newCourier(t), newProjects(t, map[string]string{"/a": "1.1"}), newReportPlan(t)
			server.set(c.status, c.answer)
			p.change(func(state map[string]any) { state["versions"] = map[string][]string{"a": {"1.0"}} })
			config := p.configuration(server.URL, `services: [{name: a, version: {url: "`+project.URL+`/a"}}]`, "")
			b := startProgram(t, inventory.Run, config)
			if got := b.waitReport(c.state); !strings.Contains(got.Last.Error, c.reason) {
				t.Errorf("error %q, want %q", got.Last.Error, c.reason)
			}
			b.waitMetric("ba_inventory_report_problem 1")

			// Not before some minutes, even after a restart.
			b.stop()
			server.set(200, `[{"channel":"slack[0]","sent":true,"unknown":false,"error":""}]`)
			b = startProgram(t, inventory.Run, config)
			b.waitReport(c.state)
			b.stop()
			if n := len(server.received()); n != 1 {
				t.Fatalf("%d messages after a restart", n)
			}
			project.set("/a", "1.2")
			p.later(6 * time.Minute)
			b = startProgram(t, inventory.Run, config)
			if c.again == "never" {
				b.waitReport(c.state)
				waitFor(t, "the versions", func() bool { return strings.Contains(b.report().Text, "a: from 1.1 to 1.2") })
				if n := len(server.received()); n != 1 {
					t.Errorf("%d messages, but people may have the first one", n)
				}
				return
			}
			b.waitReport(inventory.Sent)
			all := server.received()
			if len(all) != 2 || strings.Join(all[1].Channels, ",") != c.again {
				t.Fatalf("messages %+v", all)
			}
			want := "a: from 1.0 to 1.2" // Nobody has the first one: this one is written again.
			if c.again != "" {
				want = "a: from 1.0 to 1.1" // The others have this one.
			}
			if !strings.Contains(all[1].Text, want) {
				t.Errorf("no %q in %s", want, all[1].Text)
			}
			if channels := b.report().Last.Channels; c.again != "" && len(channels) != 2 {
				t.Errorf("channels %+v", channels)
			}
		})
	}
}

func TestInventoryReportStops(t *testing.T) {
	server, project, p := newCourier(t), newProjects(t, map[string]string{"/a": "1.1"}), newReportPlan(t)
	config := p.configuration(server.URL, `services: [{name: a, version: {url: "`+project.URL+`/a"}}]`, "")

	// The first start has nothing to catch up on.
	b := startProgram(t, inventory.Run, config)
	waitFor(t, "the first version", func() bool { return strings.Contains(b.report().Text, "No version changed") })
	if got := b.report(); got.Last != nil || len(server.received()) != 0 {
		t.Errorf("a new report is sent at once: %+v", got.Last)
	}
	waitFor(t, "the state", func() bool {
		content, _ := os.ReadFile(filepath.Join(p.directory, "report.json"))
		return strings.Contains(string(content), `"a":["1.1"]`)
	})
	b.stop()

	// A stop during the answer: people may have it.
	p.change(func(state map[string]any) {
		now := time.Now()
		state["since"] = p.due.AddDate(0, 0, -7)
		state["last"] = map[string]any{"due": p.due, "at": now, "firstAt": now, "state": "sending", "receiver": "team", "versions": map[string][]string{"a": {"1.1"}}}
	})
	b = startProgram(t, inventory.Run, config)
	if got := b.waitReport(inventory.MaybeSent); got.Last.Error != "ba-inventory stopped before the answer" {
		t.Errorf("error %q", got.Last.Error)
	}
	b.stop()

	// Without its state, a report could be sent twice.
	p.change(func(state map[string]any) { delete(state, "last") })
	b = startProgram(t, inventory.Run, config)
	b.waitReport(inventory.Sent)
	if n := len(server.received()); n != 1 {
		t.Errorf("%d messages", n)
	}
	b.configure(strings.Replace(config, p.directory, p.directory+"2", 1))
	b.reloadFails("a restart is needed to change storage_path")

	// Another receiver is checked before the report.
	for receiver, want := range map[string]string{"nobody": `main has no receiver "nobody"`, "empty": `the receiver "empty" of main has no channel for a message`} {
		b.configure(strings.Replace(config, "receiver: team", "receiver: "+receiver, 1))
		b.reload()
		waitFor(t, want, func() bool { return b.report().Problem == want })
		b.waitMetric("ba_inventory_report_problem 1")
	}

	// Without a report, nothing remains of it.
	b.configure(`services: [{name: a, version: {url: "` + project.URL + `/a"}}]`)
	b.reload()
	if response, body := b.ask("GET", inventoryAPI+"report"); response.StatusCode != 404 || !strings.Contains(body, "the configuration has no report") {
		t.Errorf("status %d: %s", response.StatusCode, body)
	}
	if strings.Contains(b.metrics(), "ba_inventory_report_") {
		t.Error("the metrics have a report")
	}
	b.configure(config)
	b.reload()
	time.Sleep(1500 * time.Millisecond)
	if n := len(server.received()); n != 1 {
		t.Errorf("%d messages once the report is back", n)
	}
}

func TestInventoryReportDisk(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can write everywhere")
	}
	server, project, p := newCourier(t), newProjects(t, map[string]string{"/a": "1.1"}), newReportPlan(t)
	p.change(func(map[string]any) {})
	config := p.configuration(server.URL, `services: [{name: a, version: {url: "`+project.URL+`/a"}}]`, "")
	if err := os.WriteFile(filepath.Join(p.directory, "lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p.directory, 0o500); err != nil { //nolint:gosec // A directory needs it.
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(p.directory, 0o700) }() //nolint:gosec // Idem.
	b := startProgram(t, inventory.Run, config)
	waitFor(t, "the problem", func() bool { return strings.Contains(b.report().Problem, "its state cannot be saved") })
	time.Sleep(500 * time.Millisecond)
	if n := len(server.received()); n != 0 {
		t.Errorf("%d messages that a restart would send again", n)
	}
}

func TestInventoryReportConfiguration(t *testing.T) {
	const services = "\nservices: [{name: a, version: {url: \"http://localhost:1\"}}]\n"
	const one, two = `servers: [{name: main, url: "http://localhost:1"}]`, `servers: [{name: main, url: "http://localhost:1"}, {name: other, url: "http://localhost:2"}]`
	for config, want := range map[string]string{
		one + "\nreport: {schedule: '0 9 * * 1', receiver: team}":                      "",
		two + "\nreport: {schedule: '@weekly', receiver: team, server: other}":         "",
		"report: {schedule: '0 9 * * 1', receiver: team}":                              "report needs servers",
		two + "\nreport: {schedule: '0 9 * * 1', receiver: team}":                      "server is required, as there are several: main, other",
		two + "\nreport: {schedule: '0 9 * * 1', receiver: team, server: third}":       `unknown server "third", want main, other`,
		one + "\nreport: {schedule: '0 9 * *', receiver: team}":                        "invalid schedule",
		one + "\nreport: {receiver: team}":                                             "schedule is required",
		one + "\nreport: {schedule: '0 9 * * 1'}":                                      "receiver is required",
		one + "\nreport: {schedule: '0 9 * * 1', receiver: team, timezone: Mars}":      `unknown timezone "Mars"`,
		one + "\nreport: {schedule: '0 9 * * 1', receiver: team, url: 'ftp://a'}":      "invalid url",
		one + "\nreport: {schedule: '0 9 * * 1', receiver: team, to: 'a@example.com'}": `unknown field "to"`,
	} {
		path := filepath.Join(t.TempDir(), "ba-inventory.yml")
		if err := os.WriteFile(path, []byte(config+services), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := inventory.Load(path)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", config, err, want)
		}
	}
}

// The page says "Not trusted", so the report cannot say that there is no known problem.
func TestInventoryReportUntrusted(t *testing.T) {
	other := newAuthority(t)
	secure := newSecureServer(t, other, "127.0.0.1", 30*24*time.Hour, 300*24*time.Hour)
	project, server, p := newProjects(t, map[string]string{"/a": "1.0", "/a/latest": "1.0"}), newCourier(t), newReportPlan(t)
	p.change(func(map[string]any) {})
	b := startProgram(t, inventory.Run, p.configuration(server.URL, `services: [{name: a, version: {url: "`+project.URL+`/a"}, latest: {url: "`+project.URL+`/a/latest"}, certificates: {addresses: ["`+secure.address+`"]}}]`, ""))
	all := b.waitCertificate("a", "valid")
	if all[0].Problem == "" {
		t.Fatalf("the certificate is trusted: %+v", all)
	}
	b.waitReport(inventory.Sent)
	m := server.received()[0]
	if want := "With a certificate that is not trusted (1):\n- a: " + secure.address + ": " + all[0].Problem; m.Title != "Services: 1 with a certificate that is not trusted" || !strings.Contains(m.Text, want) || strings.Contains(m.Text, "without any known problem") {
		t.Errorf("the page tells %q, and the report: %s\n%s", all[0].Problem, m.Title, m.Text)
	}
}
