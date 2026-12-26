package test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/service"
)

// activity describes the alerts since a time: the quarters of an hour after the start of the
// test, then the receivers.
func (h *historyTest) activity(since time.Duration) string {
	h.t.Helper()
	a, err := h.Activity(context.Background(), h.start.Add(since))
	if err != nil {
		h.t.Fatal(err)
	}
	var list []string
	for _, at := range slices.Sorted(maps.Keys(a.Slots)) {
		list = append(list, fmt.Sprintf("%s:%d", time.Unix(at, 0).Sub(h.start), a.Slots[at]))
	}
	for _, name := range slices.Sorted(maps.Keys(a.Receivers)) {
		list = append(list, fmt.Sprintf("%s:%d", name, a.Receivers[name]))
	}
	return strings.Join(list, " ")
}

func (h *historyTest) wantActivity(since time.Duration, want string) {
	h.t.Helper()
	if got := h.activity(since); got != want {
		h.t.Errorf("activity since %s = %q, want %q", since, got, want)
	}
}

func named(names ...string) []model.Fingerprint {
	list := make([]model.Fingerprint, len(names))
	for i, name := range names {
		list[i] = model.LabelSet{"alertname": model.LabelValue(name)}.Fingerprint()
	}
	return list
}

func TestActivity(t *testing.T) {
	for name, directory := range map[string]string{"memory": "", "files": filepath.Join(t.TempDir(), "history")} {
		synctest.Test(t, func(t *testing.T) {
			h := openHistory(t, directory)
			h.wantActivity(-time.Hour, "")
			h.add("A", -40*time.Minute, time.Minute)
			h.add("B", -40*time.Minute, time.Minute)
			h.add("C", -5*time.Minute, time.Hour)
			h.Notified("ops", named("A", "B", "unknown"))
			h.Notified("ops", named("A")) // Again, by another channel.
			h.Notified("db", named("A"))
			h.wantActivity(-time.Hour, "-45m0s:2 -15m0s:1 db:1 ops:2")
			h.wantActivity(-15*time.Minute, "-15m0s:1")
			time.Sleep(2 * time.Minute)
			h.wantActivity(-time.Hour, "-45m0s:2 -15m0s:1 db:1 ops:2") // A and B are now stored.
			h.wantActivity(-time.Hour, "-45m0s:2 -15m0s:1 db:1 ops:2") // Nothing is counted twice.
			h.Notified("ops", named("A"))                              // It is over.
			// The next occurrence is another alert.
			h.add("A", 2*time.Minute, time.Hour)
			h.wantActivity(-time.Hour, "-45m0s:2 -15m0s:1 0s:1 db:1 ops:2")
			h.Notified("ops", named("A"))
			h.add("A", 2*time.Minute, 3*time.Hour) // It keeps its receivers.
			h.wantActivity(-time.Hour, "-45m0s:2 -15m0s:1 0s:1 db:1 ops:3")
			if page := h.list(history.Query{Resolved: true}); len(page.Alerts) != 2 || len(page.Alerts[0].Receivers)+len(page.Alerts[1].Receivers) != 3 {
				t.Errorf("%s: list = %+v", name, page.Alerts)
			}
			if directory == "" {
				return
			}
			start := h.start
			h = openHistory(t, directory)
			h.start = start
			h.wantActivity(-time.Hour, "-45m0s:2 db:1 ops:2")
		})
	}
}

// The texts of the alerts cannot change the counts.
func TestActivityTexts(t *testing.T) {
	directory := t.TempDir()
	h := openHistory(t, directory)
	attack := `x,"startsAt":"2020-01-01T00:00:00Z","receivers":["fake"]}`
	at := time.Now().Truncate(time.Hour).Add(-time.Hour)
	labels := model.LabelSet{"alertname": "A", "startsAt": "2020-01-01T00:00:00Z", "receivers": model.LabelValue(attack)}
	receiver := `a "b"], c}` + attack + "é\n"
	set := func(end time.Time) {
		h.Add([]*alert.Alert{alert.New(model.Alert{Labels: labels, Annotations: model.LabelSet{"startsAt": model.LabelValue(attack)}, StartsAt: at, EndsAt: end, GeneratorURL: attack}, time.Now(), false)})
	}
	set(time.Now().Add(time.Hour))
	h.Notified(receiver, []model.Fingerprint{labels.Fingerprint()})
	set(time.Now())
	h.flush()
	check := func() {
		t.Helper()
		a, err := h.Activity(context.Background(), time.Unix(0, 0))
		if err != nil || !maps.Equal(a.Slots, map[int64]int{at.Unix(): 1}) || !maps.Equal(a.Receivers, map[string]int{receiver: 1}) || a.Oldest.IsZero() {
			t.Errorf("activity = %+v, %v", a, err)
		}
	}
	check()
	// A damaged line does not hide the others.
	files, err := filepath.Glob(filepath.Join(directory, "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	content, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	broken := `{"labels":{},"startsAt":"x"}` + "\n" + `{"labels":{},"startsAt":` + "\nx\n"
	if err := os.WriteFile(files[0], []byte(string(content)+broken), 0o600); err != nil {
		t.Fatal(err)
	}
	h = openHistory(t, directory)
	check()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.Activity(ctx, time.Time{}); err == nil {
		t.Error("no error once canceled")
	}
}

// The files that are removed are not counted any more.
func TestActivityRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := openHistory(t, filepath.Join(t.TempDir(), "history"), func(o *history.Options) { o.Retention = 48 * time.Hour })
		for day := range 5 {
			h.add("A", time.Duration(day)*24*time.Hour, time.Duration(day)*24*time.Hour+time.Minute)
			time.Sleep(24*time.Hour + time.Second)
			h.flush()
		}
		h.wantActivity(0, "72h0m0s:1 96h0m0s:1")
	})
}

type homeCount struct {
	Name          string
	Alerts, Rules int
}

type homeAnswer struct {
	Firing     int
	Unsilenced *int
	Levels     []homeCount
	Rules      *struct{ Firing, Total int }
	Sources    []homeCount
	Activity   *struct {
		Days, Receivers []homeCount
		Oldest          time.Time
	}
}

func (r *running) home(query string) homeAnswer {
	r.t.Helper()
	status, body := r.request("GET", "/api/ui/v1/home?"+query)
	var answer homeAnswer
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != 200 {
		r.t.Fatalf("status %d, %v: %s", status, err, body)
	}
	return answer
}

func (a homeAnswer) receivers() string {
	if a.Activity == nil {
		return "none"
	}
	return fmt.Sprint(a.Activity.Receivers)
}

func TestHome(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a", "b"}, "slow": {"c"}})
	server := newChatServer(t)
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}, signals: make(chan os.Signal)}
	routing := `route: {receiver: ops, group_wait: 0s, group_interval: 100ms, routes: [{matchers: [team="db"], receiver: db}, {matchers: [team="lost"], receiver: broken}]}
inhibit_rules: [{source_matchers: [alertname=Up], target_matchers: [alertname=Hidden]}]
receivers:
  - {name: broken, webhook_configs: [{url: '` + gone + `'}]}
  - {name: db, webhook_configs: [{url: '` + server.URL + `'}, {url: '` + server.URL + `/2'}]}
  - {name: ops, webhook_configs: [{url: '` + server.URL + `'}]}
`
	r.write("am.yml", routing)
	r.write("bealerted.conf", "evaluation_interval: 50ms\ndatasources: [{name: one, type: prometheus, url: '"+m.URL+"'}, {name: two, type: prometheus, url: '"+m.URL+"'}]\nremote_write: [{name: w, url: '"+m.URL+"/write'}]\nrestore_from: one\n")
	in := func(name, source string, list ...string) string {
		return strings.Replace(ruleGroup(name, list...), "    rules:", "    datasource: "+source+"\n    rules:", 1)
	}
	r.write("one.yml", in("one", "one", "alert: Up, expr: up, labels: {level: High}", "alert: Slow, expr: slow, for: 1h, labels: {level: low}", "record: r, expr: up"))
	r.write("two.yml", in("two", "two", "alert: Two, expr: slow"))
	rules := func(o *service.Options) {
		o.Config = filepath.Join(r.dir, "bealerted.conf")
		o.Rules = []string{filepath.Join(r.dir, "one.yml"), filepath.Join(r.dir, "two.yml")}
	}
	startStored(t, r, rules, withHistory)
	start := time.Now().Add(-49 * time.Hour).UTC()
	post := func(name, team, more, end string) {
		t.Helper()
		if status, body := r.post(fmt.Sprintf(`[{"labels":{"alertname":%q,"team":%q%s},"startsAt":%q%s}]`, name, team, more, start.Format(time.RFC3339Nano), end)); status != 200 {
			t.Fatalf("status %d: %s", status, body)
		}
	}
	post("Disk", "db", `,"level":"critical"`, "")
	post("Lost", "lost", `,"level":"other"`, "")
	post("Hidden", "db", "", "") // Muted by Up, but not by a silence.
	post("Over", "db", "", fmt.Sprintf(`,"endsAt":%q`, start.Add(time.Minute).Format(time.RFC3339Nano)))
	r.silence(silenceJSON("", 0, time.Hour, `{"name": "alertname", "value": "Disk", "isRegex": false}`))
	waitFor(t, "home", func() bool { return r.home("").receivers() == "[{ops 3 0} {db 1 0} {broken 0 0}]" })
	answer := r.home("days=3&zone=UTC")
	if answer.Firing != 6 || answer.Unsilenced == nil || *answer.Unsilenced != 5 || *answer.Rules != (struct{ Firing, Total int }{2, 4}) {
		t.Errorf("home = %+v, unsilenced %d", answer, *answer.Unsilenced)
	}
	if got := fmt.Sprint(answer.Levels); got != "[{critical 1 0} {high 2 0} {medium 0 0} {low 0 0}]" {
		t.Errorf("levels = %s", got)
	}
	if got := fmt.Sprint(answer.Sources); got != "[{one 2 3} {two 1 1}]" {
		t.Errorf("sources = %s", got)
	}
	total := 0
	for i, day := range answer.Activity.Days {
		if want := time.Now().UTC().AddDate(0, 0, i-2).Format(time.DateOnly); day.Name != want {
			t.Errorf("day %d = %s, want %s", i, day.Name, want)
		}
		if day.Name == start.Format(time.DateOnly) && day.Alerts != 4 {
			t.Errorf("days = %v", answer.Activity.Days)
		}
		total += day.Alerts
	}
	if want := 3 + 4*b2i(answer.Activity.Days[0].Name <= start.Format(time.DateOnly)); len(answer.Activity.Days) != 3 || total != want {
		t.Errorf("days = %v, want %d alerts", answer.Activity.Days, want)
	}
	if page := r.history("filter=" + url.QueryEscape(`alertname="Disk"`)); len(page.Alerts) != 1 {
		t.Errorf("history = %+v", page)
	}

	for _, query := range []string{"days=0", "days=367", "days=x", "zone=Nowhere", "zone=../x"} {
		if status, body := r.request("GET", "/api/ui/v1/home?"+query); status != 400 {
			t.Errorf("%s: status %d: %s", query, status, body)
		}
	}
	if days := len(r.home("days=366&zone=Europe/Paris").Activity.Days); days != 366 {
		t.Errorf("%d days", days)
	}

	// The receivers are known after a restart and a reload.
	r.stop()
	startStored(t, r, rules, withHistory)
	if got := r.home("").receivers(); got != "[{ops 3 0} {db 1 0} {broken 0 0}]" {
		t.Errorf("after a restart: %s", got)
	}
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Fatalf("reload: status %d: %s", status, body)
	}
	if got := r.home("").receivers(); got != "[{ops 3 0} {db 1 0} {broken 0 0}]" {
		t.Errorf("after a reload: %s", got)
	}
	r.stop()
	startStored(t, r)
	if answer = r.home(""); answer.Activity != nil || answer.Rules != nil || len(answer.Sources) != 0 {
		t.Errorf("without history and rules = %+v", answer)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// The days depend on the time zone, and one may have 23 or 25 hours.
func TestHomeZones(t *testing.T) {
	r := storedRunning(t, newChatServer(t).URL)
	startStored(t, r, withHistory, func(o *service.Options) { o.HistoryRetention = 400 * 24 * time.Hour })
	var list []string
	starts := map[string]int{}
	for i := range 370 * 2 {
		at := time.Now().Add(-time.Duration(i) * 12 * time.Hour).Add(-time.Hour)
		starts[at.Format(time.RFC3339Nano)]++
		list = append(list, fmt.Sprintf(`{"labels":{"alertname":"A%d"},"startsAt":%q,"endsAt":%q}`, i, at.Format(time.RFC3339Nano), at.Add(time.Minute).Format(time.RFC3339Nano)))
	}
	if status, body := r.post("[" + strings.Join(list, ",") + "]"); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	for _, name := range []string{"UTC", "Europe/Paris", "America/New_York", "Asia/Kathmandu", "Pacific/Kiritimati", "America/Santiago"} {
		zone, err := time.LoadLocation(name)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]int{}
		for text := range starts {
			at, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				t.Fatal(err)
			}
			want[at.In(zone).Format(time.DateOnly)]++
		}
		var answer homeAnswer
		waitFor(t, "alerts", func() bool {
			answer = r.home("days=366&zone=" + name)
			return answer.Activity.Days[1].Alerts > 0
		})
		seen := map[string]bool{}
		for _, day := range answer.Activity.Days {
			if seen[day.Name] || day.Alerts != want[day.Name] {
				t.Errorf("%s: %s has %d alerts, want %d", name, day.Name, day.Alerts, want[day.Name])
			}
			seen[day.Name] = true
		}
	}
}

// Without the configuration of an Alertmanager, there are no silences and no receivers.
func TestHomeRules(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a", "b"}})
	r := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up", "alert: B, expr: none")})
	waitFor(t, "alerts", func() bool { return r.home("").Firing == 2 })
	status, body := r.request("GET", "/api/ui/v1/home")
	if want := `{"firing":2,"unsilenced":null,"levels":null,"rules":{"firing":1,"total":2,"missingData":0},"sources":[{"name":"m","alerts":2,"rules":2}],"notifiers":null,"activity":null}`; status != 200 || strings.TrimSpace(body) != want {
		t.Errorf("home = %s, want %s", body, want)
	}
}

// Each instance of a cluster knows the receivers, even if another one notified them.
func TestHomeCluster(t *testing.T) {
	m := newMembers(t, 2, func(_ int, o *service.Options) { withHistory(o) })
	m.connected(2)
	for _, r := range m.list {
		content, err := os.ReadFile(filepath.Join(r.dir, "am.yml"))
		if err != nil {
			t.Fatal(err)
		}
		r.write("am.yml", strings.Replace(string(content), "group_wait: 0s", "group_wait: 500ms", 1))
		if status, body := r.request("POST", "/-/reload"); status != 200 {
			t.Fatalf("reload: status %d: %s", status, body)
		}
	}
	m.post(`[{"labels":{"alertname":"A"}}]`)
	m.want("A:firing")
	for i, r := range m.list {
		waitFor(t, fmt.Sprintf("receiver of the instance %d", i), func() bool { return r.home("").receivers() == "[{ops 1 0}]" })
	}
}

func TestHomeSkippedMidnight(t *testing.T) {
	zone, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Fatal(err)
	}
	today := time.Now().In(zone)
	// Find the most recent day on which the clock skipped midnight.
	for days := 1; days <= 366; days++ {
		noon := time.Date(today.Year(), today.Month(), today.Day()-days+1, 12, 0, 0, 0, zone)
		start, _ := noon.ZoneBounds()
		if start.Hour() != 1 || start.Format(time.DateOnly) != noon.Format(time.DateOnly) || start.Add(-time.Second).Day() == noon.Day() {
			continue
		}
		r := storedRunning(t, newChatServer(t).URL)
		startStored(t, r, withHistory)
		got := r.home(fmt.Sprintf("days=%d&zone=America/Santiago", days)).Activity.Days
		if got[0].Name != noon.Format(time.DateOnly) || got[len(got)-1].Name != today.Format(time.DateOnly) {
			t.Errorf("got %s through %s, want %s through %s", got[0].Name, got[len(got)-1].Name, noon.Format(time.DateOnly), today.Format(time.DateOnly))
		}
		return
	}
	t.Skip("no skipped midnight in the last year")
}
