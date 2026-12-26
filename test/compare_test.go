package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/simulate"
)

// changedRoutes changes some texts of the routes of simulatedRoutes, and returns both files.
func changedRoutes(t *testing.T, changes ...string) (before, after string) {
	t.Helper()
	directory := t.TempDir()
	before, after = filepath.Join(directory, "old.yml"), filepath.Join(directory, "new.yml")
	changed := simulatedRoutes
	for i := 0; i < len(changes); i += 2 {
		if !strings.Contains(changed, changes[i]) {
			t.Fatalf("no %q", changes[i])
		}
		changed = strings.ReplaceAll(changed, changes[i], changes[i+1])
	}
	for path, text := range map[string]string{before: simulatedRoutes, after: changed} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return before, after
}

func TestCompareLabels(t *testing.T) {
	const toOps = "receiver: phone, repeat"
	for _, tt := range []struct {
		name, labels, at string
		changes          []string
		code             int
		want             string
	}{
		{"nothing changes", "Slow team=db", monday, nil, 0, "Alerts that would go to other receivers: 0 of 1\n"},
		{"another alert", "Slow team=db", monday, []string{toOps, "receiver: ops, repeat"}, 0, "0 of 1\n"},
		{"another receiver", "Slow team=db severity=page", sunday, []string{toOps, "receiver: ops, repeat"}, 1, "1 of 1\n\nphone -> ops: 1\n  {alertname=\"Slow\", severity=\"page\", team=\"db\"}\n"},
		{"one more", "Slow team=both", monday, []string{`team="both"`, `team=~"both|x"`, "receiver: dba, group_by: ['...']}", "receiver: phone}"}, 1, "\ndba -> phone: 1\n"},
		{"open hours", "Slow team=db", monday, []string{"start_time: \"08:00\"", "start_time: \"11:00\""}, 1, "dba, office -> dba: 1\n"},
		{"at another time", "Slow team=db", "2026-01-05T12:00:00Z", []string{"start_time: \"08:00\"", "start_time: \"11:00\""}, 0, "0 of 1\n"},
		{"nobody is left", "Slow", monday, []string{"  receiver: ops\n", "  receiver: \"null\"\n"}, 1, "ops -> nobody: 1\n"},
		{"muted", "Slow team=past", monday, []string{"active_time_intervals: [past]", "active_time_intervals: []"}, 1, "nobody (muted by the time interval past) -> office: 1\n"},
		{"order of the routes", "Slow team=db", monday, []string{"receiver: dba\n", "receiver: x\n", "      receiver: office\n", "      receiver: dba\n", "receiver: x\n", "receiver: office\n", "      active_time_intervals: [office]\n", ""}, 0, "0 of 1\n"},
		{"other channels", "Slow", monday, []string{`{name: ops, webhook_configs: [{url: "http://127.0.0.1:1"}, {url: "http://127.0.0.1:1"}]}`, `{name: ops, email_configs: [{to: a@example.com, from: b@example.com, smarthost: "localhost:25"}]}`}, 0,
			"0 of 1\n\nThe channels of the receiver ops change: webhook[0], webhook[1] -> email[0]\n"},
	} {
		before, after := changedRoutes(t, tt.changes...)
		args := append([]string{"compare", "--old-alertmanager-config", before, "--alertmanager-config", after, "--at", tt.at}, strings.Fields(tt.labels)...)
		if code, stdout, stderr := baTool(args...); code != tt.code || stderr != "" || !strings.Contains(stdout, tt.want) {
			t.Errorf("%s: code %d, want %d %q:\n%s%s", tt.name, code, tt.code, tt.want, stdout, stderr)
		}
	}
}

func TestCompareErrors(t *testing.T) {
	before, after := changedRoutes(t)
	directory := filepath.Dir(before)
	write := func(name, text string) string {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	invalid := write("invalid.yml", "route: {receiver: gone}\nreceivers: [{name: a, webhook_configs: [{url: 'http://hidden-secret:x'}]}]\n")
	both := "--old-alertmanager-config " + before + " --alertmanager-config " + after
	for args, want := range map[string]string{
		"":               "two configurations are needed",
		"--config x a=b": "two configurations are needed",
		"--old-alertmanager-config " + directory + "/none --alertmanager-config " + after + " A": "the old configuration: open",
		"--old-alertmanager-config " + before + " --alertmanager-config " + invalid + " A":       "the new configuration: ",
		both + " --alerts x A":                          "not several of them",
		both + " --history 1d A":                        "not several of them",
		both + " --url http://127.0.0.1:1 A":            "not several of them",
		both + " --history 1d --alerts x":               "not several of them",
		both + " --history now":                         "want a duration",
		both + " --at x A":                              "want now, or a time",
		both + " a=":                                    "at least one label",
		both + " --url http://127.0.0.1:1":              "does not answer",
		both + " --history 1d --url http://127.0.0.1:1": "does not answer",
		both + " --alerts " + directory + "/none":       "no such file",
		both + " --alerts " + invalid:                   "not a list of alerts",
		both + " --alerts " + write("a.json", `[{"labels":{"a":"b"}},{"x":1}]`): "the alert 2 has no labels",
		both + " --alerts " + write("null.json", `{"labels":{"a":"b"}}`):        "not a list of alerts",
	} {
		code, stdout, stderr := baTool(append([]string{"compare"}, strings.Fields(args)...)...)
		if code != 2 || stdout != "" || !strings.Contains(stderr, want) || strings.Contains(stderr, "hidden-secret") {
			t.Errorf("%s: code %d, want %q: %s%s", args, code, want, stdout, stderr)
		}
	}
	// Nothing to compare is not an error, but it is said.
	if code, stdout, _ := baTool("compare", "--old-alertmanager-config", before, "--alertmanager-config", after, "--alerts", write("empty.json", "[]")); code != 0 || stdout != "There is no alert to compare.\n" {
		t.Errorf("code %d: %s", code, stdout)
	}
}

func TestCompareServer(t *testing.T) {
	r := startRoutes(t)
	r.tool("send-alert", "Down", "host=a")
	for i := range 12 {
		r.tool("send-alert", "Slow", "team=x", fmt.Sprintf("host=h%02d", i))
	}
	r.tool("send-alert", "Slow", "host=a", "team=x")
	same, routed := changedRoutes(t, `{matchers: [team="nobody"], receiver: "null"}`, `{matchers: [team=x], receiver: dba}`)
	compare := func(want int, args ...string) string {
		t.Helper()
		code, stdout, stderr := baTool(append([]string{"compare", "--old-alertmanager-config", same}, args...)...)
		if code != want || stderr != "" {
			t.Fatalf("code %d, want %d: %s%s", code, want, stdout, stderr)
		}
		return stdout
	}
	compare(0, "--alertmanager-config", same, "--url", r.url)
	// The alert that Down inhibits goes to nobody, before and after.
	got := compare(1, "--alertmanager-config", routed, "--url", r.url)
	if !strings.HasPrefix(got, "Alerts that would go to other receivers: 12 of 14\n\nops -> dba: 12\n  {alertname=\"Slow\", host=\"h00\", team=\"x\"}\n") ||
		!strings.HasSuffix(got, "host=\"h09\", team=\"x\"}\n  and 2 other alerts: --output json shows all of them\n") || strings.Contains(got, `host="a"`) {
		t.Errorf("compare = %s", got)
	}
	// The same alerts in a file.
	file := filepath.Join(t.TempDir(), "alerts.json")
	if err := os.WriteFile(file, []byte(r.tool("alerts", "--output", "json")), 0o600); err != nil {
		t.Fatal(err)
	}
	if again := compare(1, "--alertmanager-config", routed, "--alerts", file); again != got {
		t.Errorf("compare = %s, want %s", again, got)
	}
	// The inhibition rules are compared too.
	_, free := changedRoutes(t, "equal: [host]", "equal: [host, team]")
	if got := compare(1, "--alertmanager-config", free, "--alerts", file); !strings.Contains(got, "1 of 14\n\nnobody (inhibited) -> ops: 1\n  {alertname=\"Slow\", host=\"a\", team=\"x\"}\n") {
		t.Errorf("compare = %s", got)
	}
	var result simulate.Comparison
	if err := json.Unmarshal([]byte(compare(1, "--alertmanager-config", free, "--alerts", file, "--output", "json")), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Changes) != 1 || result.Changes[0].Old.InhibitedBy["alertname"] != "Down" || !result.Inhibition || result.Compared != 14 || len(result.Changes[0].Old.Receivers) != 0 {
		t.Errorf("result: %+v", result)
	}
}

func TestCompareHistory(t *testing.T) {
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", simulatedRoutes)
	startStored(t, r, func(o *service.Options) { o.LogNotifications, o.HistoryRetention = true, 30*24*time.Hour })
	// More than a page of alerts that started on a Monday.
	send := func(at string, count int) {
		start, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		var list []string
		for i := range count {
			list = append(list, fmt.Sprintf(`{"labels":{"alertname":"Slow","team":"db","n":"%03d"},"startsAt":%q,"endsAt":%q}`, i, start.Format(time.RFC3339), time.Now().Add(time.Hour).Format(time.RFC3339)))
		}
		if status, body := r.send("POST", "/api/v2/alerts", "["+strings.Join(list, ",")+"]"); status != 200 {
			t.Fatalf("status %d: %s", status, body)
		}
	}
	const count = 501
	monday := time.Now().UTC().Truncate(24 * time.Hour)
	for monday.Weekday() != time.Monday {
		monday = monday.Add(-24 * time.Hour)
	}
	send(monday.Add(-7*24*time.Hour+10*time.Hour).Format(time.RFC3339), count)
	waitFor(t, "the history", func() bool {
		_, body := r.request("GET", "/api/bealerted/v1/history?limit=1")
		return strings.Contains(body, "Slow")
	})
	before, after := changedRoutes(t, "active_time_intervals: [office]", "mute_time_intervals: [office]")
	args := []string{"compare", "--old-alertmanager-config", before, "--alertmanager-config", after, "--history", "15d", "--url", r.url}
	code, stdout, stderr := baTool(args...)
	if code != 1 || !strings.HasPrefix(stdout, "Alerts that would go to other receivers: 501 of 501\n\ndba, office -> dba: 501\n") {
		t.Errorf("code %d: %s%s", code, stdout, stderr)
	}
	// Another time for all of them.
	if code, stdout, stderr := baTool(append(args, "--at", sunday)...); code != 1 || !strings.Contains(stdout, "\ndba -> dba, office: 501\n") {
		t.Errorf("code %d: %s%s", code, stdout, stderr)
	}
	// An older bealerted does not have this address.
	older := httptest.NewServer(http.NotFoundHandler())
	defer older.Close()
	args[len(args)-1] = older.URL
	if code, _, stderr := baTool(args...); code != 2 || !strings.Contains(stderr, "needs bealerted 0.15.0") {
		t.Errorf("code %d: %s", code, stderr)
	}
}
