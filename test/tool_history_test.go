package test

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/tool"
)

type exported struct {
	Labels, Annotations map[string]string
	State               string
	StartsAt, EndsAt    time.Time
	Receivers           []string
}

func readExport(t *testing.T, text string) []exported {
	t.Helper()
	var list []exported
	if err := json.Unmarshal([]byte(text), &list); err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return list
}

// The export stages alert data in a temporary file until every page has arrived.
func historyTempDir(t *testing.T) func() {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	if runtime.GOOS == "windows" {
		t.Setenv("TMP", dir)
		t.Setenv("TEMP", dir)
	}
	return func() {
		t.Helper()
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Errorf("history export files left: %v, %v", left, err)
		}
	}
}

func TestToolHistory(t *testing.T) {
	server := newChatServer(t)
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", `route: {receiver: ops, group_wait: 0s, routes: [{matchers: [team="db"], receiver: dba}]}
receivers: [{name: ops, webhook_configs: [{url: "`+server.URL+`"}]}, {name: dba, webhook_configs: [{url: "`+server.URL+`"}]}]`)
	startStored(t, r, func(o *service.Options) { o.HistoryRetention = 90 * 24 * time.Hour })
	start := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Hour)
	at := func(after time.Duration) string { return start.Add(after).Format(time.RFC3339) }
	list := []string{
		fmt.Sprintf(`{"labels":{"alertname":"Full","team":"db"},"annotations":{"summary":"The disk\nis <full>"},"startsAt":%q,"endsAt":%q}`, at(0), time.Now().Add(time.Hour).Format(time.RFC3339)),
		fmt.Sprintf(`{"labels":{"alertname":"Old","team":"db"},"startsAt":%q,"endsAt":%q}`, at(-48*time.Hour), at(-47*time.Hour)),
	}
	// More than a page.
	for i := range 700 {
		list = append(list, fmt.Sprintf(`{"labels":{"alertname":"Slow","n":"%03d"},"startsAt":%q,"endsAt":%q}`, i, at(time.Hour), at(90*time.Minute)))
	}
	if status, body := r.post("[" + strings.Join(list, ",") + "]"); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	checkEmpty := historyTempDir(t)
	waitFor(t, "the receivers", func() bool {
		return len(readExport(t, r.tool("history", "--receiver", "dba", "--output", "json"))) == 1
	})

	all := readExport(t, r.tool("history", "--output", "json"))
	seen := map[string]bool{}
	for _, a := range all {
		seen[a.Labels["n"]] = true
	}
	if len(all) != 701 || len(seen) != 701 || all[0].State != "firing" || !slices.Equal(all[0].Receivers, []string{"dba"}) || all[0].Annotations["summary"] != "The disk\nis <full>" {
		t.Errorf("%d alerts, %d different: %+v", len(all), len(seen), all[0])
	}
	for args, want := range map[string]int{
		"--state firing":                        1,
		"--state resolved":                      700,
		"Slow n=~00.":                           10,
		"Slow n=001":                            1,
		"Nothing":                               0,
		"--receiver nobody":                     0,
		"--last 5h":                             1,
		"--last 24h --to " + at(30*time.Minute): 1,
		"--last 60h --to " + at(-24*time.Hour):  1,
		"--from " + at(-time.Hour) + " --to " + at(0): 1,
		"--from " + at(2*time.Hour) + " --to now":     1,
	} {
		// The history of this server is younger than its alerts: this is only a warning.
		code, stdout, stderr := baTool(append(strings.Fields("history --output json --url "+r.url), strings.Fields(args)...)...)
		if got := len(readExport(t, stdout)); code != 0 || got != want {
			t.Errorf("%s: code %d, %d alerts, want %d: %s", args, code, got, want, stderr)
		}
		if warned := strings.Contains(stderr, "the history of this server starts at"); warned != (strings.Contains(args, "--from") || strings.Contains(args, "--last")) {
			t.Errorf("%s: stderr %q", args, stderr)
		}
	}
	if got := r.tool("history", "--output", "json", "Nothing"); got != "[]\n" {
		t.Errorf("no alert: %q", got)
	}

	text := r.tool("history", "team=db")
	if lines := strings.Split(text, "\n"); len(lines) != 3 || !strings.HasPrefix(lines[0], "START ") || !strings.HasPrefix(lines[1], at(0)+"  10h") ||
		!strings.HasSuffix(lines[1], `firing  Full   team="db"  dba       The disk is <full>`) {
		t.Errorf("text:\n%s", text)
	}

	rows, err := csv.NewReader(strings.NewReader(r.tool("history", "--output", "csv", "--columns", "team,n"))).ReadAll()
	if err != nil || len(rows) != 702 {
		t.Fatalf("%d lines: %v", len(rows), err)
	}
	if got := strings.Join(rows[0], " "); got != "start_utc end_utc duration_seconds state alertname team n summary receivers labels annotations" {
		t.Errorf("columns: %s", got)
	}
	full := rows[1]
	if got := strings.Join(append(slices.Clone(full[:2]), full[3:]...), "|"); got != start.Format(time.DateTime)+`||firing|Full|db||The disk is <full>|dba|{"alertname":"Full","team":"db"}|{"summary":"The disk\nis <full>"}` {
		t.Errorf("firing: %s", got)
	}
	if slow := rows[2]; slow[0] != start.Add(time.Hour).Format(time.DateTime) || slow[1] != start.Add(90*time.Minute).Format(time.DateTime) || slow[2] != "1800" || slow[3] != "resolved" || slow[10] != "{}" {
		t.Errorf("resolved: %q", slow)
	}

	checkEmpty()
	var stderr bytes.Buffer
	if code := tool.Run(t.Context(), []string{"history", "--url", r.url, "--output", "csv"}, "test", failingWriter{}, &stderr); code != 1 || !strings.Contains(stderr.String(), "the output is not complete") {
		t.Errorf("write failure: code %d, stderr %q", code, stderr.String())
	}
	checkEmpty()
}

// A text of an alert is never a formula, even if the spreadsheet separates the values with
// semicolons.
func TestToolHistoryFormula(t *testing.T) {
	for value, want := range map[string]string{
		"=1+1":                    "'=1+1",
		"+1":                      "'+1",
		"-5":                      "'-5",
		"@SUM(A1)":                "'@SUM(A1)",
		"\t=1":                    "' =1",
		"\r\n=1":                  "'  =1",
		` "=1`:                    `' "=1`,
		"＝1":                      "'＝1",
		"\u200b=1":                "' =1",
		"a;=1+1;@x":               "a;'=1+1;'@x",
		"a\n=1":                   "a =1",
		"=cmd|'/c calc'!A0":       "'=cmd|'/c calc'!A0",
		"5 - 3 = 2, a@b.example;": "5 - 3 = 2, a@b.example;",
		"":                        "",
	} {
		one, err := json.Marshal(map[string]any{"alerts": []any{map[string]any{
			"labels": map[string]string{"alertname": value, "team": value}, "annotations": map[string]string{"summary": value},
			"startsAt": time.Now(), "state": value, "receivers": []string{value},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(one) }))
		code, stdout, stderr := baTool("history", "--url", server.URL, "--output", "csv", "--columns", "team,=x")
		server.Close()
		rows, err := csv.NewReader(strings.NewReader(stdout)).ReadAll()
		if code != 0 || err != nil || len(rows) != 2 {
			t.Fatalf("%q: code %d, %v: %s%s", value, code, err, stdout, stderr)
		}
		if rows[0][6] != "'=x" {
			t.Errorf("column: %q", rows[0][6])
		}
		for _, i := range []int{3, 4, 5, 7, 8} {
			if rows[1][i] != want {
				t.Errorf("%q: %s = %q, want %q", value, rows[0][i], rows[1][i], want)
			}
		}
		if !json.Valid([]byte(rows[1][9])) {
			t.Errorf("%q: labels = %s", value, rows[1][9])
		}
	}
}

// A history that is not read to its end is never shown.
func TestToolHistoryIncomplete(t *testing.T) {
	checkEmpty := historyTempDir(t)
	const first = `{"alerts":[{"labels":{"alertname":"A"},"state":"firing","startsAt":"2026-01-01T00:00:00Z"}],"next":"2","oldest":"2026-01-01T00:00:00Z"}`
	for name, test := range map[string]struct {
		second, want string
		status       int
	}{
		"error":       {`"the history cannot be read, see the logs"`, "see the logs", 500},
		"restart":     {`"invalid cursor"`, "invalid cursor", 400},
		"cut":         {`{"alerts":[`, "does not answer like bealerted", 200},
		"empty alert": {`{"alerts":[null],"oldest":"2026-01-01T00:00:00Z"}`, "without any content", 200},
		"same page":   {`{"alerts":[],"next":"2","oldest":"2026-01-01T00:00:00Z"}`, "the same page", 200},
		"removed":     {`{"alerts":[],"oldest":"2026-01-02T00:00:00Z"}`, "some alerts may be missing", 200},
		"other":       {`{"alerts":[]}`, "some alerts may be missing", 200},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("cursor") == "" {
				_, _ = w.Write([]byte(first))
				return
			}
			w.WriteHeader(test.status)
			_, _ = w.Write([]byte(test.second))
		}))
		for _, output := range []string{"text", "json", "csv"} {
			if code, stdout, stderr := baTool("history", "--url", server.URL, "--output", output); code != 1 || stdout != "" || !strings.Contains(stderr, test.want) {
				t.Errorf("%s, %s: code %d, stdout %q, stderr %q", name, output, code, stdout, stderr)
			}
			checkEmpty()
		}
		server.Close()
	}

	// An alert that ends between two pages is there twice, and one of them is enough.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") == "" {
			_, _ = w.Write([]byte(first))
			return
		}
		// On Unix the temporary file already has no name while the next page is read.
		if runtime.GOOS != "windows" {
			checkEmpty()
		}
		_, _ = w.Write([]byte(`{"alerts":[
			{"labels":{"alertname":"A"},"state":"resolved","startsAt":"2026-01-01T00:00:00Z","endsAt":"2026-01-01T01:00:00Z"},
			{"labels":{"alertname":"A"},"state":"resolved","startsAt":"2025-12-31T00:00:00Z","endsAt":"2025-12-31T01:00:00Z"}],"oldest":"2026-01-01T00:00:00Z"}`))
	}))
	defer server.Close()
	if code, stdout, stderr := baTool("history", "--url", server.URL, "--output", "json"); code != 0 || len(readExport(t, stdout)) != 2 {
		t.Errorf("code %d: %s%s", code, stdout, stderr)
	}
	checkEmpty()
}

func TestToolHistoryErrors(t *testing.T) {
	for args, want := range map[string]string{
		"--last x":                             "want a duration",
		"--last 0s":                            "want a duration",
		"--last 1h --from now":                 "not both",
		"--from yesterday":                     "want now, or a time",
		"--from now --to 2026-01-01T00:00:00Z": "--to is before --from",
		"--state silenced":                     "want firing, resolved",
		"--output xml":                         "want text, json, csv",
		"--columns team":                       "only for --output csv",
		"--columns a,,b --output csv":          "names of labels",
		"team=~(":                              "invalid matcher",
	} {
		if code, stdout, stderr := baTool(append([]string{"history"}, strings.Fields(args)...)...); code != 2 || stdout != "" || !strings.Contains(stderr, want) {
			t.Errorf("%s: code %d: %s%s", args, code, stdout, stderr)
		}
	}
	older := httptest.NewServer(http.NotFoundHandler())
	defer older.Close()
	if code, _, stderr := baTool("history", "--url", older.URL); code != 1 || !strings.Contains(stderr, "needs bealerted 0.15.0") {
		t.Errorf("code %d: %s", code, stderr)
	}
	disabled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`"the history is disabled"`))
	}))
	defer disabled.Close()
	if code, _, stderr := baTool("history", "--url", disabled.URL); code != 1 || strings.TrimSpace(stderr) != "the history is disabled" {
		t.Errorf("code %d: %s", code, stderr)
	}
}

// An alert that ends just before the last page of those that fire is in the next ones.
func TestHistoryEndBetweenPages(t *testing.T) {
	h := openHistory(t, "")
	for i, name := range []string{"C", "B", "A"} {
		h.add(name, -time.Duration(i+1)*time.Minute, time.Hour)
	}
	q := history.Query{Limit: 1}
	names := map[string]int{}
	for page := range 10 {
		answer := h.list(q)
		for _, a := range answer.Alerts {
			names[string(a.Labels["alertname"])]++
		}
		if page == 0 {
			h.add("A", -3*time.Minute, -time.Second)
		}
		if q.Cursor = answer.Next; q.Cursor == "" {
			break
		}
	}
	if len(names) != 3 || names["A"] != 1 {
		t.Errorf("alerts = %v", names)
	}
}

func BenchmarkToolHistoryJSON(b *testing.B) {
	const alert = `{"labels":{"alertname":"Slow","team":"db","instance":"%d"},"annotations":{"summary":"Duration > 1s"},"state":"firing","startsAt":"2026-01-01T00:00:00Z"}`
	alerts := make([]string, 500)
	for i := range alerts {
		alerts[i] = fmt.Sprintf(alert, i)
	}
	page := `{"alerts":[` + strings.Join(alerts, ",") + `],"oldest":"2026-01-01T00:00:00Z"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, page)
	}))
	defer server.Close()
	args := []string{"history", "--url", server.URL, "--output", "json"}
	b.ReportAllocs()
	for b.Loop() {
		if code := tool.Run(b.Context(), args, "test", io.Discard, io.Discard); code != 0 {
			b.Fatalf("history: exit code %d", code)
		}
	}
}
