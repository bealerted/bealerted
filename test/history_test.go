package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	amlabels "github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/service"
)

// historyTest changes a history, and describes it.
type historyTest struct {
	*history.Store
	t     *testing.T
	start time.Time
}

func openHistory(t *testing.T, directory string, changes ...func(o *history.Options)) *historyTest {
	t.Helper()
	options := history.Options{Directory: directory, Retention: 90 * 24 * time.Hour}
	for _, change := range changes {
		change(&options)
	}
	store, err := history.Open(options)
	if err != nil {
		t.Fatal(err)
	}
	return &historyTest{store, t, time.Now()}
}

// add receives an alert whose times are after the start of the test.
func (h *historyTest) add(name string, start, end time.Duration) {
	h.Add([]*alert.Alert{alert.New(model.Alert{
		Labels: model.LabelSet{"alertname": model.LabelValue(name)}, StartsAt: h.start.Add(start), EndsAt: h.start.Add(end),
	}, time.Now(), false)})
}

func (h *historyTest) flush() {
	h.t.Helper()
	if err := h.Flush(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *historyTest) list(q history.Query) history.Page {
	h.t.Helper()
	if !q.Firing && !q.Resolved {
		q.Firing, q.Resolved = true, true
	}
	if q.Limit == 0 {
		q.Limit = 100
	}
	page, err := h.List(context.Background(), q)
	if err != nil {
		h.t.Fatal(err)
	}
	return page
}

func (h *historyTest) want(q history.Query, want ...string) {
	h.t.Helper()
	h.flush()
	got := []string{}
	for _, a := range h.list(q).Alerts {
		text := fmt.Sprintf("%s %s", a.Labels["alertname"], a.StartsAt.Sub(h.start))
		if !a.EndsAt.IsZero() {
			text += "-" + a.EndsAt.Sub(h.start).String()
		}
		got = append(got, text)
	}
	if !slices.Equal(got, want) {
		h.t.Errorf("after %s: history = %q\nwant %q", time.Since(h.start), got, want)
	}
}

func TestHistoryOccurrences(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := openHistory(t, "")
		all := history.Query{}
		h.want(all)
		h.add("A", 0, 4*time.Minute)
		h.add("B", time.Second, time.Hour)
		h.want(all, "B 1s", "A 0s")
		time.Sleep(3 * time.Minute)
		h.add("A", time.Minute, 7*time.Minute) // Received again: it is the same occurrence.
		time.Sleep(2 * time.Minute)
		h.want(all, "B 1s", "A 0s")
		h.add("A", 0, 5*time.Minute)
		if page := h.list(all); len(page.Alerts) != 2 { // Even before it is stored.
			t.Errorf("history = %v", page.Alerts)
		}
		h.want(all, "B 1s", "A 0s-5m0s")
		// Prometheus repeats the ends.
		time.Sleep(10 * time.Minute)
		h.add("A", 0, 5*time.Minute)
		h.add("A", 0, 6*time.Minute)
		h.want(all, "B 1s", "A 0s-5m0s")
		h.add("A", 15*time.Minute, 20*time.Minute)
		h.want(all, "A 15m0s", "B 1s", "A 0s-5m0s")
		// No news, then another occurrence before the history looks at it.
		time.Sleep(10 * time.Minute)
		h.add("A", 25*time.Minute, 26*time.Minute)
		h.want(all, "A 25m0s", "B 1s", "A 15m0s-20m0s", "A 0s-5m0s")
		time.Sleep(2 * time.Minute)
		h.want(all, "B 1s", "A 25m0s-26m0s", "A 15m0s-20m0s", "A 0s-5m0s")
		// The end of an alert that was never received before.
		h.add("C", 10*time.Minute, 20*time.Minute)
		h.want(all, "B 1s", "C 10m0s-20m0s", "A 25m0s-26m0s", "A 15m0s-20m0s", "A 0s-5m0s")
	})
}

// fill adds alerts that are over, one for each minute, and a few that fire.
func (h *historyTest) fill(count int) {
	for i := range count {
		h.Add([]*alert.Alert{alert.New(model.Alert{
			Labels:      model.LabelSet{"alertname": model.LabelValue(fmt.Sprint("A", i)), "team": model.LabelValue([]string{"db", "web"}[i%2])},
			Annotations: model.LabelSet{"summary": model.LabelValue(fmt.Sprintf("Disk %d is Full", i))}, GeneratorURL: "http://g",
			StartsAt: h.start.Add(time.Duration(i-count) * time.Minute), EndsAt: h.start.Add(time.Duration(i-count)*time.Minute + 30*time.Second),
		}, time.Now(), false)})
		h.flush()
	}
}

func TestHistoryPages(t *testing.T) {
	for name, directory := range map[string]string{"memory": "", "files": filepath.Join(t.TempDir(), "history")} {
		t.Run(name, func(t *testing.T) {
			h := openHistory(t, directory, func(o *history.Options) { o.MaxSize = 1 << 17 }) // Several files.
			h.fill(125)
			for i := range 25 {
				h.add(fmt.Sprint("F", i), -time.Duration(i/2)*time.Hour, time.Hour) // Some start together.
			}
			for _, limit := range []int{1, 7, 25, 150, 500} {
				var names []string
				seen := map[string]bool{}
				q := history.Query{Limit: limit}
				for pages := 1; ; pages++ {
					page := h.list(q)
					for _, a := range page.Alerts {
						names = append(names, string(a.Labels["alertname"]))
						seen[names[len(names)-1]] = true
					}
					if page.Next == "" {
						if want := (150 + limit - 1) / limit; pages != want {
							t.Errorf("limit %d: %d pages, want %d", limit, pages, want)
						}
						break
					}
					if len(page.Alerts) != limit {
						t.Fatalf("limit %d: %d alerts in page %d", limit, len(page.Alerts), pages)
					}
					q.Cursor = page.Next
				}
				if len(names) != 150 || len(seen) != 150 || names[25] != "A124" || names[149] != "A0" {
					t.Errorf("limit %d: %d alerts, %d different: %v", limit, len(names), len(seen), names)
				}
			}
			// New alerts do not move the next page.
			first := h.list(history.Query{Resolved: true, Limit: 10})
			h.add("new", -time.Minute, -time.Second)
			h.flush()
			if next := h.list(history.Query{Resolved: true, Limit: 10, Cursor: first.Next}); next.Alerts[0].Labels["alertname"] != "A114" {
				t.Errorf("next page = %v", next.Alerts[0])
			}
			for _, cursor := range []string{"x", "r.1", "f.1", "r.1.2.3", "r.01.2", "f.1.-2"} {
				if _, err := h.List(context.Background(), history.Query{Cursor: cursor, Limit: 1}); !errors.Is(err, history.ErrCursor) {
					t.Errorf("cursor %q: error = %v", cursor, err)
				}
			}
			for _, cursor := range []string{"r.0.0", "r.-1.-1", fmt.Sprintf("r.%d.-5", h.list(history.Query{}).Oldest.UnixMilli())} {
				if page := h.list(history.Query{Cursor: cursor}); len(page.Alerts) != 0 {
					t.Errorf("cursor %q: %d alerts", cursor, len(page.Alerts))
				}
			}
		})
	}
}

func TestHistoryCanceledFiring(t *testing.T) {
	h := openHistory(t, "")
	h.add("A", -time.Minute, time.Hour)
	h.add("B", -time.Minute, time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, q := range []history.Query{{Firing: true, Limit: 10}, {Firing: true, Resolved: true, Limit: 1}} {
		if _, err := h.List(ctx, q); !errors.Is(err, context.Canceled) {
			t.Errorf("query %+v: %v", q, err)
		}
	}
}

func TestHistoryFilters(t *testing.T) {
	h := openHistory(t, t.TempDir())
	h.fill(20)
	h.Add([]*alert.Alert{alert.New(model.Alert{Labels: model.LabelSet{"alertname": "F", "team": "db"}, StartsAt: h.start.Add(-5 * time.Minute), EndsAt: h.start.Add(time.Hour)}, time.Now(), false)})
	at := func(minutes float64) time.Time { return h.start.Add(time.Duration(minutes * float64(time.Minute))) }
	matcher := func(kind amlabels.MatchType, name, value string) amlabels.Matchers {
		m, err := amlabels.NewMatcher(kind, name, value)
		if err != nil {
			t.Fatal(err)
		}
		return amlabels.Matchers{m}
	}
	for name, tt := range map[string]struct {
		query history.Query
		want  string
	}{
		"label":      {history.Query{Matchers: matcher(amlabels.MatchEqual, "team", "db"), From: at(-9)}, "F A18 A16 A14 A12"},
		"expression": {history.Query{Matchers: matcher(amlabels.MatchRegexp, "alertname", "A1?3|F")}, "F A13 A3"},
		"words":      {history.Query{Words: []string{"FULL", "disk 7"}}, "A7"},
		"label name": {history.Query{Words: []string{"team: db", "alertname: a18"}}, "A18"},
		"firing":     {history.Query{Firing: true}, "F"},
		"resolved":   {history.Query{Resolved: true, From: at(-2)}, "A19 A18"},
		// An alert is in the period if it fired at some time of it.
		"period":        {history.Query{From: at(-10.75), To: at(-8.75)}, "A11 A10 A9"},
		"during a fire": {history.Query{From: at(-4.75), To: at(-4.25)}, "F A15"},
		"nothing":       {history.Query{Words: []string{"nothing"}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var names []string
			for _, a := range h.list(tt.query).Alerts {
				names = append(names, string(a.Labels["alertname"]))
			}
			if got := strings.Join(names, " "); got != tt.want {
				t.Errorf("alerts = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestHistoryFiles(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "history")
	h := openHistory(t, directory)
	h.add("A", -2*time.Minute, -time.Minute)
	h.flush()
	h.add("B", -2*time.Minute, -time.Minute/2)
	h.want(history.Query{}, "B -2m0s--30s", "A -2m0s--1m0s")
	files, err := filepath.Glob(filepath.Join(directory, "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %v, %v", files, err)
	}
	if info, err := os.Stat(files[0]); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("file = %v, %v", info, err)
	}
	change := func(edit func(string) string) {
		t.Helper()
		content, err := os.ReadFile(files[0])
		if err == nil {
			err = os.WriteFile(files[0], []byte(edit(string(content))), 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() {
		t.Helper()
		start := h.start
		h = openHistory(t, directory)
		h.start = start
	}
	// A crash in the middle of a line. The end of B, received again, is already there.
	change(func(s string) string { return s + `{"labels":{"alertname":"C` + strings.Repeat("c", 1000) })
	reopen()
	h.add("B", -2*time.Minute, -time.Minute/2)
	h.add("D", -time.Minute, -time.Second)
	h.want(history.Query{}, "D -1m0s--1s", "B -2m0s--30s", "A -2m0s--1m0s")
	if content, err := os.ReadFile(files[0]); err != nil || strings.Contains(string(content), "ccc") {
		t.Errorf("file = %s, %v", content, err)
	}
	// A damaged line does not hide the others.
	change(func(s string) string { return strings.Replace(s, `"alertname":"B"`, `"alertname":"B`, 1) })
	reopen()
	h.want(history.Query{}, "D -1m0s--1s", "A -2m0s--1m0s")
	change(func(s string) string { return strings.Replace(s, `"version":1`, `"version":2`, 1) })
	if _, err := history.Open(history.Options{Directory: directory, Retention: time.Hour}); err == nil || !strings.Contains(err.Error(), "has a format that this version") {
		t.Errorf("error = %v", err)
	}
	// A crash at the creation of the file.
	change(func(string) string { return `{"ver` })
	reopen()
	h.want(history.Query{})
}

func TestHistoryRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		directory := filepath.Join(t.TempDir(), "history")
		h := openHistory(t, directory, func(o *history.Options) { o.Retention = 72 * time.Hour })
		if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("history directory: %v, %v", info, err)
		}
		day := 24 * time.Hour
		for i := range 5 {
			at := time.Duration(i) * day
			h.add(fmt.Sprint("A", i), at, at+time.Minute)
			time.Sleep(time.Hour)
			h.flush()
			time.Sleep(23 * time.Hour)
		}
		h.want(history.Query{}, "A4 96h0m0s-96h1m0s", "A3 72h0m0s-72h1m0s", "A2 48h0m0s-48h1m0s")
		files, err := os.ReadDir(directory)
		if err != nil || len(files) != 3 {
			t.Fatalf("history files: %v, %v", files, err)
		}
		for _, file := range files {
			if info, err := file.Info(); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("history file %s: %v, %v", file.Name(), info, err)
			}
		}
		time.Sleep(4 * day)
		h.want(history.Query{}) // Even if nothing is written.
		// Expired segments must be gone from disk even if the next start
		// allows a much longer history.
		if files, err := os.ReadDir(directory); err != nil || len(files) != 0 {
			t.Errorf("after expiry: %v, %v", files, err)
		}
		openHistory(t, directory).want(history.Query{})
	})
}

func TestHistorySize(t *testing.T) {
	for name, directory := range map[string]string{"memory": "", "files": t.TempDir()} {
		t.Run(name, func(t *testing.T) {
			const size = 16 << 10
			h := openHistory(t, directory, func(o *history.Options) { o.MaxSize = size })
			h.fill(400)
			names := h.list(history.Query{Limit: 500}).Alerts
			if len(names) < 40 || len(names) > 150 || names[0].Labels["alertname"] != "A399" {
				t.Errorf("%d alerts, the first is %v", len(names), names[0])
			}
			if directory == "" {
				return
			}
			var total int64
			files, _ := os.ReadDir(directory)
			for _, f := range files {
				info, err := f.Info()
				if err != nil {
					t.Fatal(err)
				}
				total += info.Size()
			}
			if total > size {
				t.Errorf("%d bytes in %d files", total, len(files))
			}
		})
	}
}

// A search without result does not read everything in one request.
func TestHistoryLongSearch(t *testing.T) {
	h := openHistory(t, "")
	const count = 50_010
	list := make([]*alert.Alert, count)
	for i := range list {
		at := h.start.Add(time.Duration(i-count) * time.Second)
		list[i] = alert.New(model.Alert{Labels: model.LabelSet{"n": model.LabelValue(fmt.Sprint(i))}, StartsAt: at, EndsAt: at}, at, false)
	}
	for one := range slices.Chunk(list, 1000) {
		h.Add(one)
		h.flush() // To keep the order.
	}
	page := h.list(history.Query{Words: []string{"nothing"}})
	if len(page.Alerts) != 0 || page.Next == "" || page.Reached.IsZero() {
		t.Fatalf("page = %+v", page)
	}
	if page = h.list(history.Query{Words: []string{"nothing"}, Cursor: page.Next}); page.Next != "" || !page.Reached.IsZero() {
		t.Errorf("last page = %+v", page)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.List(ctx, history.Query{Resolved: true, Limit: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v", err)
	}
}

// The alerts wait if the disk refuses them.
func TestHistoryFailure(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "history")
	h := openHistory(t, directory)
	if err := os.RemoveAll(directory); err != nil {
		t.Fatal(err)
	}
	h.add("A", -2*time.Minute, -time.Minute)
	if err := h.Flush(); err == nil {
		t.Fatal("no error")
	}
	h.add("B", -2*time.Minute, -time.Minute)
	if err := h.Flush(); err == nil {
		t.Fatal("no error")
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	h.want(history.Query{}, "B -2m0s--1m0s", "A -2m0s--1m0s")
}

type pastAlerts struct {
	Alerts []struct {
		Labels, Annotations map[string]string
		State               string
		StartsAt, EndsAt    time.Time
	}
	Next string
}

func (r *running) history(query string) pastAlerts {
	r.t.Helper()
	status, body := r.request("GET", "/api/ui/v1/history?"+query)
	var page pastAlerts
	if err := json.Unmarshal([]byte(body), &page); err != nil || status != 200 {
		r.t.Fatalf("status %d, %v: %s", status, err, body)
	}
	return page
}

func withHistory(o *service.Options) { o.HistoryRetention = 24 * time.Hour }

// The history remains after a restart, and an alert that still fires is not cut in two.
func TestHistoryService(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	startStored(t, r, withHistory)
	post := func(text string) {
		t.Helper()
		if status, body := r.post(text); status != 200 {
			t.Fatalf("status %d: %s", status, body)
		}
	}
	start := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	over := fmt.Sprintf(`{"labels":{"alertname":"Over","team":"db"},"annotations":{"summary":"It was full"},"startsAt":%q,"endsAt":%q}`, start.Format(time.RFC3339), start.Add(time.Minute).Format(time.RFC3339))
	post(fmt.Sprintf(`[{"labels":{"alertname":"Still","team":"db"},"startsAt":%q},%s]`, start.Format(time.RFC3339), over))
	waitFor(t, "history", func() bool { return len(r.history("").Alerts) == 2 })
	r.stop()
	startStored(t, r, withHistory)
	post("[" + over + "]")
	if page := r.history(""); len(page.Alerts) != 2 || page.Alerts[0].State != "firing" || !page.Alerts[0].StartsAt.Equal(start) || page.Alerts[1].Annotations["summary"] != "It was full" {
		t.Errorf("history = %+v", page)
	}
	post(`[{"labels":{"alertname":"Still","team":"db"},"endsAt":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}]`)
	waitFor(t, "end", func() bool {
		page := r.history("state=resolved&filter=" + url.QueryEscape(`alertname="Still"`))
		return len(page.Alerts) == 1 && page.Alerts[0].StartsAt.Equal(start)
	})
	first := r.history("limit=1")
	if next := r.history("limit=1&cursor=" + first.Next); len(first.Alerts) != 1 || len(next.Alerts) != 1 || next.Alerts[0].Labels["alertname"] != "Over" || next.Next != "" {
		t.Errorf("pages = %+v, %+v", first, next)
	}
	if page := r.history("word=full&from=" + start.Format(time.RFC3339) + "&to=" + start.Format(time.RFC3339)); len(page.Alerts) != 1 {
		t.Errorf("search = %+v", page)
	}
	if !r.metric(`bealerted_storage_last_save_successful{file="history"} 1`) {
		t.Error("no metric")
	}
	for query, want := range map[string]string{
		"cursor=x": "invalid cursor", "state=x": "invalid state", "limit=0": "invalid limit", "limit=501": "invalid limit", "from=x": "invalid from", "to=1": "invalid to",
		"filter=" + url.QueryEscape(`a=~"("`): "invalid filter",
	} {
		if status, body := r.request("GET", "/api/ui/v1/history?"+query); status != 400 || !strings.Contains(body, want) {
			t.Errorf("%s: status %d: %s", query, status, body)
		}
	}
	r.stop()
	startStored(t, r)
	if status, body := r.request("GET", "/api/ui/v1/history"); status != 404 || !strings.Contains(body, "disabled") {
		t.Errorf("without history: status %d: %s", status, body)
	}
}

// Without the configuration of an Alertmanager, the history has the alerts of the rules.
func TestHistoryRules(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a", "b"}})
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}, signals: make(chan os.Signal)}
	r.write("bealerted.conf", source(m.URL))
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up"))
	rules := func(o *service.Options) {
		o.Alertmanager, o.Config, o.Rules = "", filepath.Join(r.dir, "bealerted.conf"), []string{filepath.Join(r.dir, "r.yml")}
	}
	startStored(t, r, rules, withHistory)
	waitFor(t, "alerts", func() bool { return len(r.history("state=firing").Alerts) == 2 })
	m.mu.Lock()
	m.hosts = map[string][]string{"up": {"b"}}
	m.mu.Unlock()
	waitFor(t, "end", func() bool { return len(r.history("state=resolved").Alerts) == 1 })
	r.stop()
	startStored(t, r, rules, withHistory)
	if page := r.history("state=resolved"); len(page.Alerts) != 1 || page.Alerts[0].Labels["host"] != "a" || !page.Alerts[0].EndsAt.After(page.Alerts[0].StartsAt) {
		t.Errorf("history = %+v", page)
	}
	if _, body := r.uiStatus(); !strings.Contains(body, `"history":{"stored":true,"retention":86400}`) || !strings.Contains(body, `"storage":[{"name":"history","saved":true`) {
		t.Errorf("status = %s", body)
	}
	r.stop()
	// In memory, a restart starts again.
	startStored(t, r, rules, withHistory, func(o *service.Options) { o.Storage = "" })
	if page := r.history("state=resolved"); len(page.Alerts) != 0 {
		t.Errorf("history in memory = %+v", page)
	}
	if _, body := r.uiStatus(); !strings.Contains(body, `"stored":false`) {
		t.Errorf("status = %s", body)
	}
}

// The alerts that fire are given together, so that none is given twice, or missed, if it ends
// between two pages.
func TestHistoryAllFiring(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := openHistory(t, t.TempDir())
		h.add("old", 0, time.Second)
		time.Sleep(time.Minute)
		h.fill(5)
		for i := range 5 {
			h.add(fmt.Sprint("F", i), time.Minute, 2*time.Minute)
		}
		seen := map[string]int{}
		q := history.Query{Firing: true, Resolved: true, Limit: 2, AllFiring: true}
		for {
			page := h.list(q)
			for _, a := range page.Alerts {
				seen[string(a.Labels["alertname"])+a.StartsAt.String()]++
			}
			if q.Cursor == "" && len(page.Alerts) < 5 {
				t.Errorf("first page: %d alerts, want all those that fire", len(page.Alerts))
			}
			if q.Cursor = page.Next; q.Cursor == "" {
				break
			}
			time.Sleep(2 * time.Minute) // They end.
			h.flush()
		}
		if len(seen) != 11 {
			t.Errorf("%d alerts, want 11: %v", len(seen), seen)
		}
		for name, count := range seen {
			if count != 1 {
				t.Errorf("%s is given %d times", name, count)
			}
		}
	})
}

// The retention must make room even if nothing can be written.
func TestHistoryFullDisk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		directory := t.TempDir()
		h := openHistory(t, directory, func(o *history.Options) { o.Retention = 48 * time.Hour })
		h.add("A", 0, time.Second)
		time.Sleep(time.Minute)
		h.flush()
		files, err := filepath.Glob(filepath.Join(directory, "*.jsonl"))
		if err != nil || len(files) != 1 {
			t.Fatalf("files = %v, %v", files, err)
		}
		time.Sleep(100 * time.Hour)
		// A directory with the name of the next file: it cannot be written.
		if err := os.Mkdir(filepath.Join(directory, fmt.Sprintf("%d.jsonl", time.Now().UnixMilli())), 0o700); err != nil {
			t.Fatal(err)
		}
		h.add("B", 100*time.Hour, 100*time.Hour)
		if err := h.Flush(); err == nil {
			t.Error("no error")
		}
		if _, err := os.Stat(files[0]); !os.IsNotExist(err) {
			t.Errorf("the old file remains: %v", err)
		}
	})
}

func TestHistoryInvalidLimit(t *testing.T) {
	h := openHistory(t, "")
	h.add("F", -time.Minute, time.Hour)
	h.add("R", -time.Hour, -time.Minute)
	for _, limit := range []int{0, -1} {
		for _, firing := range []bool{false, true} {
			q := history.Query{Limit: limit, Firing: firing, Resolved: !firing}
			if _, err := h.List(t.Context(), q); err == nil {
				t.Errorf("accepted limit %d for firing=%t", limit, firing)
			}
		}
	}
}

func BenchmarkHistoryWords(b *testing.B) {
	store, err := history.Open(history.Options{Retention: 24 * time.Hour})
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now()
	for i := range 2000 {
		store.Add([]*alert.Alert{alert.New(model.Alert{Labels: model.LabelSet{"alertname": "DiskFull", "team": "ops", "host": model.LabelValue(fmt.Sprint(i))}, StartsAt: now, EndsAt: now.Add(time.Hour)}, now, false)})
	}
	q := history.Query{Firing: true, Words: []string{"DISKFULL", "TEAM: OPS", "MISSING"}, Limit: 10}
	b.ReportAllocs()
	for b.Loop() {
		if page, err := store.List(b.Context(), q); err != nil || len(page.Alerts) != 0 {
			b.Fatal(err)
		}
	}
}

func TestHistorySearchWords(t *testing.T) {
	h := openHistory(t, "")
	h.add("Échec", -time.Minute, time.Hour)
	h.add("Success", -2*time.Minute, time.Hour)
	if got := h.list(history.Query{Words: []string{"Échec", "Success"}}); len(got.Alerts) != 0 {
		t.Fatal("words from different alerts matched")
	}
	words := []string{"ALERTNAME", "ÉCHEC"}
	if page := h.list(history.Query{Words: words}); len(page.Alerts) != 1 || !slices.Equal(words, []string{"ALERTNAME", "ÉCHEC"}) {
		t.Errorf("words %v, page %+v", words, page)
	}
}

func TestHistorySearchMixedCase(t *testing.T) {
	h := openHistory(t, "")
	h.add("CPU-ÉLEVÉ-K", -time.Minute, time.Hour)
	h.add("CPU-HIGH", -5*time.Minute, time.Hour)
	h.Add([]*alert.Alert{alert.New(model.Alert{
		Labels:      model.LabelSet{"alertname": "CPU-LOW"},
		Annotations: model.LabelSet{"summary": "CHECK Température"},
		StartsAt:    h.start.Add(-2 * time.Minute), EndsAt: h.start.Add(time.Hour),
	}, h.start, false)})
	h.add("OLD-CPU-ÉLEVÉ-K", -4*time.Minute, -3*time.Minute)
	// The Kelvin sign becomes a single byte. Search both current and
	// resolved alerts, keeping the original label values in the results.
	h.want(history.Query{Words: []string{"cpu-élevé-k"}}, "CPU-ÉLEVÉ-K -1m0s", "OLD-CPU-ÉLEVÉ-K -4m0s--3m0s")
	h.want(history.Query{Words: []string{"alertname: cpu-low", "check température"}}, "CPU-LOW -2m0s")
	h.want(history.Query{Words: []string{"alertname: cpu-high"}}, "CPU-HIGH -5m0s")
}

func BenchmarkHistoryFiringPage(b *testing.B) {
	store, err := history.Open(history.Options{Retention: 24 * time.Hour})
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now()
	for i := range 10000 {
		labels := model.LabelSet{"alertname": "Disk", "host": model.LabelValue(fmt.Sprint(i))}
		store.Add([]*alert.Alert{alert.New(model.Alert{Labels: labels, StartsAt: now, EndsAt: now.Add(time.Hour)}, now, false)})
	}
	q := history.Query{Firing: true, Limit: 50}
	for b.Loop() {
		page, err := store.List(b.Context(), q)
		if err != nil || len(page.Alerts) != q.Limit || page.Next == "" {
			b.Fatal("incomplete page", err)
		}
	}
}

func TestHistorySmallFiringPages(t *testing.T) {
	h := openHistory(t, "")
	for i := range 503 {
		h.add(fmt.Sprint("F", i), -time.Duration(i%9)*time.Minute, time.Hour)
	}
	all := h.list(history.Query{Firing: true, AllFiring: true, Limit: 17})
	if len(all.Alerts) != 503 {
		t.Fatal("incomplete reference page")
	}
	q := history.Query{Firing: true, Limit: 17}
	offset := 0
	for {
		page := h.list(q)
		for _, a := range page.Alerts {
			if offset >= len(all.Alerts) || !a.Labels.Equal(all.Alerts[offset].Labels) {
				t.Fatalf("unexpected alert at %d", offset)
			}
			offset++
		}
		if page.Next == "" {
			break
		}
		q.Cursor = page.Next
	}
	if offset != len(all.Alerts) {
		t.Fatalf("got %d alerts", offset)
	}
}

// An alert of a previous run is only written once, even if its notification waits for hours.
func TestHistoryRestore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		directory := t.TempDir()
		h := openHistory(t, directory)
		h.add("Old", 0, time.Second)
		time.Sleep(time.Minute)
		h.flush()
		one := func(name string, start, end time.Duration) *alert.Alert {
			return alert.New(model.Alert{Labels: model.LabelSet{"alertname": model.LabelValue(name)}, StartsAt: h.start.Add(start), EndsAt: h.start.Add(end)}, h.start, false)
		}
		time.Sleep(3 * time.Hour)
		again := openHistory(t, directory)
		again.start = h.start
		// The second one ended while nothing ran.
		again.Restore([]*alert.Alert{one("Old", 0, time.Second), one("Stopped", 0, time.Hour)}, h.start.Add(time.Minute))
		again.want(history.Query{}, "Stopped 0s-1h0m0s", "Old 0s-1s")
	})
}

// A write that fails must not leave a file: the next one has another name, and both would be read.
func TestHistoryFailedFile(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("this system has no /dev/full")
	}
	synctest.Test(t, func(t *testing.T) {
		directory := t.TempDir()
		h := openHistory(t, directory)
		h.add("A", -2*time.Minute, -time.Minute)
		if err := os.Symlink("/dev/full", filepath.Join(directory, fmt.Sprintf("%d.jsonl", time.Now().UnixMilli()))); err != nil {
			t.Fatal(err)
		}
		if err := h.Flush(); err == nil {
			t.Fatal("no error")
		}
		if files, err := os.ReadDir(directory); err != nil || slices.ContainsFunc(files, func(f os.DirEntry) bool { return strings.HasSuffix(f.Name(), ".jsonl") }) {
			t.Errorf("files = %v, %v", files, err)
		}
		time.Sleep(time.Second)
		h.want(history.Query{}, "A -2m0s--1m0s")
	})
}

// Prometheus cannot reach bealerted for ten minutes: the alert ends, then comes back with its first start.
func TestHistoryCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := openHistory(t, "")
		for range 30 { // Prometheus sends each minute, with an end 4 minutes later.
			h.add("A", 0, time.Since(h.start)+4*time.Minute)
			h.flush()
			time.Sleep(time.Minute)
		}
		for range 10 { // The network is cut.
			h.flush()
			time.Sleep(time.Minute)
		}
		for range 30 {
			h.add("A", 0, time.Since(h.start)+4*time.Minute)
			h.flush()
			time.Sleep(time.Minute)
		}
		h.add("A", 0, time.Since(h.start))
		h.want(history.Query{}, "A 33m0s-1h10m0s", "A 0s-33m0s")
	})
}
