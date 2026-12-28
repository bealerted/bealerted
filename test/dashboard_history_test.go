package test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/watch"
)

const dashboardHistory = "/api/ba-dashboard/v1/history"

// historyServer is a bealerted whose history is a list of pages: the cursor is the place of the next one.
type historyServer struct {
	*httptest.Server
	pages  atomic.Pointer[[]string]
	oldest atomic.Pointer[string]
	status atomic.Int32
	asked  atomic.Int32
	last   atomic.Pointer[string]
	slow   time.Duration
}

func newHistoryServer(t *testing.T, oldest string, pages ...string) *historyServer {
	t.Helper()
	p := &historyServer{}
	p.pages.Store(&pages)
	p.oldest.Store(&oldest)
	p.status.Store(200)
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/bealerted/v1/status":
			_, _ = io.WriteString(w, `{"version":"0.18.0","notifications":true}`)
		case "/api/v2/alerts/groups", "/api/v2/silences":
			_, _ = io.WriteString(w, "[]")
		case "/api/bealerted/v1/history":
			p.asked.Add(1)
			p.last.Store(&r.URL.RawQuery)
			time.Sleep(p.slow)
			if status := int(p.status.Load()); status != 200 {
				w.WriteHeader(status)
				return
			}
			n := 0
			_, _ = fmt.Sscan(r.URL.Query().Get("cursor"), &n)
			next, oldest := "", ""
			if n+1 < len(*p.pages.Load()) {
				next = fmt.Sprint(n + 1)
			}
			if text := *p.oldest.Load(); text != "" {
				oldest = `,"oldest":"` + text + `"`
			}
			_, _ = io.WriteString(w, `{"alerts":[`+(*p.pages.Load())[n]+`],"next":"`+next+`"`+oldest+`}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(p.Close)
	return p
}

// pastOne writes an alert of the history. The end may be empty.
func pastOne(labels, start, end, receivers string) string {
	state := "firing"
	if end != "" {
		state, end = "resolved", `,"endsAt":"`+end+`"`
	}
	return `{"labels":` + labels + `,"annotations":{"summary":"text"},"state":"` + state + `","startsAt":"` + start + `"` + end + `,"receivers":[` + receivers + `]}`
}

func (b *board) pastAlerts(query string) dashboard.History {
	b.t.Helper()
	response, body := b.ask("GET", dashboardHistory+query)
	var h dashboard.History
	if err := json.Unmarshal([]byte(body), &h); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return h
}

// hoursAgo is a time of the period, to the second.
func hoursAgo(hours float64) string {
	return time.Now().Add(-time.Duration(hours * float64(time.Hour))).UTC().Truncate(time.Second).Format(time.RFC3339)
}

func TestDashboardHistory(t *testing.T) {
	long := hoursAgo(1000)
	at := map[string]string{}
	for _, h := range []float64{30, 12, 11.9, 11, 10.9, 10, 9, 8, 7, 6, 5, 4} {
		at[fmt.Sprint(h)] = hoursAgo(h)
	}
	paris := newHistoryServer(t, long,
		pastOne(`{"alertname":"Now","severity":"page"}`, at["4"], "", `"ops"`)+","+pastOne(`{"alertname":"Old"}`, at["30"], "", "")+","+pastOne(`{"alertname":"Ending"}`, at["5"], "", ""),
		pastOne(`{"alertname":"Ending"}`, at["5"], at["4"], ""), // It ended between the two pages.
		pastOne(`{"alertname":"Both","team":"web"}`, at["12"], at["11"], `"ops"`)+","+
			pastOne(`{"alertname":"Twice"}`, at["9"], at["8"], "")+","+pastOne(`{"alertname":"Twice"}`, at["8"], at["7"], ""),
	)
	lyon := newHistoryServer(t, long, pastOne(`{"team":"web","alertname":"Both"}`, at["11.9"], at["10.9"], `"dba"`)+","+
		pastOne(`{"alertname":"Both","team":"web"}`, at["10"], at["9"], "")+","+pastOne(`{"alertname":"Now","severity":"page"}`, at["6"], at["5"], ""))
	b := startBoard(t, `servers: [{name: paris, url: "`+paris.URL+`"}, {name: lyon, url: "`+lyon.URL+`"}]
views:
  - {name: web, matchers: [team=~"we."]}
  - {name: serious, min_level: high}
  - {name: lyon, servers: [lyon]}
`)
	waitFor(t, "the servers", func() bool { return b.states() == "paris=up lyon=up" })
	h := b.pastAlerts("")
	names := map[string]string{}
	for hour, text := range at {
		names[text] = hour
	}
	show := func(at time.Time) string {
		if at.IsZero() {
			return "now"
		}
		return names[at.Format(time.RFC3339)]
	}
	lines := func(h dashboard.History) string {
		var all []string
		for _, a := range h.Alerts {
			line := a.Labels["alertname"] + " " + show(a.StartsAt) + "-" + show(a.EndsAt)
			for _, s := range a.Servers {
				line += " " + s.Name + ":" + show(s.StartsAt) + "-" + show(s.EndsAt) + fmt.Sprint(s.Receivers)
			}
			all = append(all, line)
		}
		return strings.Join(all, "\n")
	}
	want := strings.Join([]string{
		"Now 4-now paris:4-now[ops]",
		"Ending 5-4 paris:5-4[]",
		"Now 6-5 lyon:6-5[]",
		"Twice 8-7 paris:8-7[]",
		"Twice 9-8 paris:9-8[]",
		"Both 10-9 lyon:10-9[]",
		"Both 12-10.9 paris:12-11[ops] lyon:11.9-10.9[dba]",
		"Old 30-now paris:30-now[]",
	}, "\n")
	if got := lines(h); got != want {
		t.Errorf("history:\n%s\nwant:\n%s", got, want)
	}
	if got := h.Alerts[0]; got.Level != "critical" || got.Annotations["summary"] != "text" || got.ID == "" {
		t.Errorf("alert: %+v", got)
	}
	if got, want := fmt.Sprint(h.Views), "[{web [5 6]} {serious [0 2]} {lyon [2 5 6]}]"; got != want {
		t.Errorf("views %s, want %s", got, want)
	}
	for _, s := range h.Servers {
		if s.State != "complete" || !s.Since.IsZero() {
			t.Errorf("server: %+v", s)
		}
	}
	if period := h.ReadAt.Sub(h.From); period != 24*time.Hour {
		t.Errorf("period %s", period)
	}

	// Everyone has the same answer for a while: the servers are not asked again.
	asked := lyon.asked.Load()
	if got := lines(b.pastAlerts("?hours=24")); got != want || lyon.asked.Load() != asked {
		t.Errorf("asked again: %d then %d: %s", asked, lyon.asked.Load(), got)
	}
	if h := b.pastAlerts("?hours=168"); h.ReadAt.Sub(h.From) != 168*time.Hour || lyon.asked.Load() == asked {
		t.Errorf("a week: from %s", h.From)
	}
	if query := *lyon.last.Load(); !strings.Contains(query, "from=20") || !strings.Contains(query, "limit=500") {
		t.Errorf("query: %s", query)
	}
	for _, query := range []string{"?hours=x", "?hours=0", "?hours=-24", "?hours=25"} {
		if response, _ := b.ask("GET", dashboardHistory+query); response.StatusCode != 400 {
			t.Errorf("%s: status %d", query, response.StatusCode)
		}
	}
}

// What is missing is always told.
func TestDashboardHistoryMissing(t *testing.T) {
	recent := hoursAgo(3)
	one := pastOne(`{"alertname":"A"}`, hoursAgo(2), hoursAgo(1), "")
	partial, empty := newHistoryServer(t, recent, one), newHistoryServer(t, "", "")
	broken, disabled := newHistoryServer(t, recent, one), newHistoryServer(t, recent, one)
	broken.status.Store(500)
	disabled.status.Store(404)
	strange := newHistoryServer(t, recent, one)
	strange.status.Store(204)
	old := newFakeServer(t, "[]")
	// One of the instances of a cluster was stopped, the other one has everything.
	stopped, complete := newHistoryServer(t, recent, pastOne(`{"alertname":"C"}`, hoursAgo(2), "", `"b","a"`)), newHistoryServer(t, hoursAgo(100), pastOne(`{"alertname":"C"}`, hoursAgo(2.1), "", `"a"`))
	// The end of one of the instances is a failure.
	half := newHistoryServer(t, hoursAgo(100), one)
	b := startBoard(t, fmt.Sprintf(`servers:
  - {name: partial, url: "%s"}
  - {name: empty, url: "%s"}
  - {name: broken, url: "%s"}
  - {name: disabled, url: "%s"}
  - {name: strange, url: "%s"}
  - {name: old, url: "%s/prefix"}
  - {name: cluster, urls: ["%s", "%s"]}
  - {name: half, urls: ["%s", "http://127.0.0.1:1"]}
`, partial.URL, empty.URL, broken.URL, disabled.URL, strange.URL, old.URL, stopped.URL, complete.URL, half.URL)+localAccounts(t))
	if response, body := b.ask("GET", dashboardHistory); response.StatusCode != 401 {
		t.Errorf("without an account: status %d: %s", response.StatusCode, body)
	}
	b.user, b.passwd = "bob", "two"
	// Even before the first answer of an Alertmanager.
	for range 2 {
		if s := b.pastAlerts("").Servers[5]; s.State != "none" {
			t.Errorf("Alertmanager: %+v", s)
		}
		old.status.Store(200)
		waitFor(t, "the servers", func() bool {
			return !strings.Contains(b.states(), "unknown") && !strings.Contains(b.states(), "old=down")
		})
	}
	h := b.pastAlerts("")
	got := ""
	for _, s := range h.Servers {
		got += s.Name + "=" + s.State + " "
		if s.Silent > 0 {
			got += fmt.Sprintf("(%d silent) ", s.Silent)
		}
		if (s.State == "partial") == s.Since.IsZero() || (s.State == "unknown" || s.Silent > 0) != (s.Error != "") || strings.Contains(s.Error, "http://127.0.0.1") {
			t.Errorf("server: %+v", s)
		}
	}
	if want := "partial=partial empty=empty broken=unknown disabled=disabled strange=unknown old=none cluster=complete half=complete (1 silent) "; got != want {
		t.Errorf("servers %s, want %s", got, want)
	}
	i := slices.IndexFunc(h.Servers, func(s watch.PastServer) bool { return s.Name == "partial" })
	if since := h.Servers[i].Since.Format(time.RFC3339); since != recent {
		t.Errorf("since %s, want %s", since, recent)
	}
	for _, a := range h.Alerts {
		if a.Labels["alertname"] == "C" && (len(a.Servers) != 1 || fmt.Sprint(a.Servers[0].Receivers) != "[a b]") {
			t.Errorf("the instances are one server: %+v", a.Servers)
		}
	}
	assistant := newAssistant(t, b.url, "bob", "two")
	answer := assistant.call("alert_history", map[string]any{"hours": 24, "filters": []string{`alertname="A"`}, "server": "partial"})
	if !strings.Contains(answer, `"total":1`) || !strings.Contains(answer, "is only complete since "+recent) || strings.Contains(answer, "Alertmanager") {
		t.Errorf("assistant: %s", answer)
	}
	if answer := assistant.call("alert_history", map[string]any{"server": "half"}); !strings.Contains(answer, "what only they saw is missing") {
		t.Errorf("assistant: %s", answer)
	}
	if answer := assistant.call("alert_history", nil); strings.Count(answer, "the server ") < 6 || !strings.Contains(answer, "is an Alertmanager") {
		t.Errorf("assistant: %s", answer)
	}
}

func TestDashboardHistoryLong(t *testing.T) {
	// 5,000 alerts are read on a server, the last ends first: before them, nobody knows.
	var pages []string
	for i := range 12 {
		var page []string
		for j := range 500 {
			n := i*500 + j
			page = append(page, pastOne(fmt.Sprintf(`{"alertname":"A","n":"%d"}`, n), hoursAgo(20), time.Now().Add(-time.Duration(n)*time.Second).UTC().Format(time.RFC3339), ""))
		}
		pages = append(pages, strings.Join(page, ","))
	}
	server := newHistoryServer(t, hoursAgo(1000), pages...)
	server.slow = 20 * time.Millisecond
	b := startBoard(t, `servers: [{name: a, url: "`+server.URL+`"}]`+"\n")
	waitFor(t, "the server", func() bool { return b.states() == "a=up" })
	// Several people at once ask the server once.
	results := make(chan int, 5)
	for range cap(results) {
		go func() { results <- len(b.pastAlerts("").Alerts) }()
	}
	for range cap(results) {
		if n := <-results; n != 5000 {
			t.Errorf("%d alerts", n)
		}
	}
	if n := server.asked.Load(); n != 10 {
		t.Errorf("%d requests", n)
	}
	s := b.pastAlerts("").Servers[0]
	if since := time.Since(s.Since); s.State != "partial" || since < 4990*time.Second || since > 5100*time.Second {
		t.Errorf("server: %+v", s)
	}
}
