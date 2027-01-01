package test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertstore"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/silence"
	"github.com/bealerted/bealerted/internal/storage"
)

func openStorage(t *testing.T, path string) *storage.Directory {
	t.Helper()
	d, err := storage.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b")
	d := openStorage(t, path)
	var got []string
	if at, err := d.Read("x", &got); err != nil || !at.IsZero() || got != nil {
		t.Errorf("missing file: %v, %v, %v", at, err, got)
	}
	now := time.Now().Round(0).UTC()
	for _, want := range [][]string{{"a", "long enough"}, {"b"}} {
		if err := d.Write("x", now, want); err != nil {
			t.Fatal(err)
		}
		got = nil
		if at, err := d.Read("x", &got); err != nil || !at.Equal(now) || !slices.Equal(got, want) {
			t.Errorf("read %v at %v, %v, want %v at %v", got, at, err, want, now)
		}
	}
	// The content may be private.
	for name, want := range map[string]os.FileMode{"": 0o700, "x.json": 0o600} {
		if info, err := os.Stat(filepath.Join(path, name)); err != nil || info.Mode().Perm() != want {
			t.Errorf("%q: %v, %v, want %v", name, info.Mode(), err, want)
		}
	}
	// What cannot be written changes nothing.
	if err := d.Write("x", now, func() {}); err == nil {
		t.Error("a function is written")
	}
	if _, err := d.Read("x", &got); err != nil || !slices.Equal(got, []string{"b"}) {
		t.Errorf("read %v, %v", got, err)
	}

	if _, err := storage.Open(path); err == nil || !strings.Contains(err.Error(), "used by another bealerted") {
		t.Errorf("error = %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	d = openStorage(t, path)
	defer func() { _ = d.Close() }()
	for content, want := range map[string]string{
		"":                           "x.json is damaged, move it",
		`{"version": 1, "data": [1`:  "x.json is damaged",
		`{"version": 1, "data": {}}`: "x.json is damaged",
		`{"version": 2, "data": {}}`: "x.json has the format 2",
		`{}`:                         "x.json has the format 0",
	} {
		if err := os.WriteFile(filepath.Join(path, "x.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Read("x", &got); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %s", content, err, want)
		}
	}
	if _, err := storage.Open(filepath.Join(path, "x.json")); err == nil {
		t.Error("a file is used as a directory")
	}
}

func TestSilenceRestore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := &silence.Store{}
		annotated := silenceFor(t, 0, time.Hour, "team=db", "a!=b", "c=~d|e", "f!~g")
		annotated.Annotations, annotated.Comment, annotated.CreatedBy = map[string]string{"k": "v"}, "why", "me"
		setSilence(t, first, annotated)
		setSilence(t, first, silenceFor(t, time.Hour, 200*time.Hour, "team=web"))
		encoded, err := json.Marshal(first.All())
		if err != nil {
			t.Fatal(err)
		}
		restore := func() []*silence.Silence {
			var list []*silence.Silence
			if err := json.Unmarshal(encoded, &list); err != nil {
				t.Fatal(err)
			}
			s := &silence.Store{}
			s.Restore(list)
			return s.All()
		}
		describe := func(list []*silence.Silence) (texts []string) {
			for _, s := range list {
				texts = append(texts, fmt.Sprint(s.ID, s.Matchers, s.StartsAt, s.EndsAt, s.UpdatedAt, s.CreatedBy, s.Comment, s.Annotations))
			}
			return texts
		}
		if got, want := describe(restore()), describe(first.All()); !slices.Equal(got, want) {
			t.Errorf("silences:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		time.Sleep(125 * time.Hour)
		if got := restore(); len(got) != 1 || got[0].Matchers.String() != `{team="web"}` {
			t.Errorf("silences = %v, want only the recent ones", describe(got))
		}
	})
}

func BenchmarkAlertStoreRestoreAfterDowntime(b *testing.B) {
	saved := time.Now().Add(-time.Hour)
	alerts := make([]*alert.Alert, 10000)
	for i := range alerts {
		labels := model.LabelSet{"instance": model.LabelValue(fmt.Sprint(i))}
		alerts[i] = alert.New(model.Alert{Labels: labels, StartsAt: saved, EndsAt: saved.Add(time.Minute)}, saved, false)
	}
	b.ReportAllocs()
	for b.Loop() {
		_, waiting := alertstore.New(nil).Restore(alerts, nil, saved)
		if len(waiting) != len(alerts) {
			b.Fatal(len(waiting))
		}
	}
}

func TestAlertStoreRestore(t *testing.T) {
	const downtime = 10 * time.Minute
	for name, tt := range map[string]struct {
		// end is relative to the last save, before the downtime.
		end time.Duration
		// over is when it is over without news, zero if it already is.
		waits bool
		over  time.Duration
	}{
		"resolved before":      {-time.Second, false, 0},
		"still valid":          {downtime + time.Minute, false, time.Minute},
		"ended meanwhile":      {time.Minute, true, 5 * time.Minute},
		"long interval":        {9 * time.Minute, true, 9 * time.Minute},
		"ends at the start":    {downtime, true, downtime},
		"resolved at the save": {0, false, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				saved := time.Now()
				a := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A"}, StartsAt: saved.Add(-time.Hour), EndsAt: saved.Add(tt.end)}, saved, true)
				time.Sleep(downtime)
				var changed []*alert.Alert
				s := alertstore.New(func(list []*alert.Alert) { changed = append(changed, list...) })
				go s.Run(t.Context())
				known, waiting := s.Restore([]*alert.Alert{a}, nil, saved)
				if len(waiting) != len(s.Waiting()) || (len(waiting) == 1) != tt.waits || len(known)+len(waiting) != 1 || len(changed) != 0 {
					t.Fatalf("known = %v, waiting = %v, changed = %v", known, waiting, changed)
				}
				time.Sleep(max(tt.over-time.Second, 0))
				at, active := s.StartedAt(a.Labels)
				if active != (tt.over > 0) || active && !at.Equal(a.StartsAt) || len(s.Active()) != map[bool]int{true: 1}[active] {
					t.Errorf("active = %v since %v", active, at)
				}
				time.Sleep(2 * time.Minute)
				if _, active := s.StartedAt(a.Labels); active || len(s.Waiting()) != 0 {
					t.Error("the alert is not over")
				}
				// Only then, there is something to notify.
				if (len(changed) == 1) != tt.waits {
					t.Errorf("changed = %v", changed)
				}
			})
		})
	}
	t.Run("limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			saved := time.Now()
			a := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A"}, StartsAt: saved, EndsAt: saved.Add(24 * time.Hour)}, saved, false)
			time.Sleep(48 * time.Hour)
			if _, waiting := alertstore.New(nil).Restore([]*alert.Alert{a}, nil, saved); len(waiting) != 1 || !waiting[0].EndsAt.Equal(time.Now().Add(time.Hour)) {
				t.Errorf("waiting = %v", waiting)
			}
			if !a.EndsAt.Equal(saved.Add(24 * time.Hour)) {
				t.Error("the alert is changed in place")
			}
		})
	})
	t.Run("already waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			saved := time.Now()
			a := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A"}, StartsAt: saved, EndsAt: saved.Add(4 * time.Minute)}, saved, false)
			time.Sleep(time.Minute)
			// It keeps its end, otherwise it would never be over with many restarts.
			if known, waiting := alertstore.New(nil).Restore(nil, []*alert.Alert{a}, saved); len(known) != 0 || len(waiting) != 1 || !waiting[0].EndsAt.Equal(a.EndsAt) {
				t.Errorf("known = %v, waiting = %v", known, waiting)
			}
		})
	})
	t.Run("news", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			saved := time.Now()
			start := saved.Add(-time.Hour)
			a := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A"}, StartsAt: start, EndsAt: saved.Add(time.Minute)}, saved, true)
			time.Sleep(downtime)
			var changed []*alert.Alert
			s := alertstore.New(func(list []*alert.Alert) { changed = append(changed, list...) })
			go s.Run(t.Context())
			s.Restore([]*alert.Alert{a}, nil, saved)
			time.Sleep(time.Minute)
			if errs := s.Receive([]model.Alert{{Labels: a.Labels}}, 20*time.Minute); len(errs) > 0 {
				t.Fatal(errs)
			}
			if len(changed) != 1 || !changed[0].StartsAt.Equal(start) || len(s.Waiting()) != 0 {
				t.Errorf("changed = %v", changed)
			}
			time.Sleep(10 * time.Minute)
			if len(changed) != 1 || len(s.Active()) != 1 {
				t.Errorf("changed = %v, active = %v", changed, s.Active())
			}
		})
	})
}

// restart returns a new dispatcher with the state of this one, once encoded.
// The functions prepare it before it receives the alerts.
func (g *grouping) restart(config string, downtime time.Duration, before ...func(next *grouping)) *grouping {
	g.t.Helper()
	g.dispatcher.Close()
	alerts, sent := g.dispatcher.Snapshot()
	encoded, err := json.Marshal(sent)
	if err != nil {
		g.t.Fatal(err)
	}
	time.Sleep(downtime)
	next := newGrouping(g.t, config)
	next.start = g.start
	var decoded []dispatch.Sent
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		g.t.Fatal(err)
	}
	next.dispatcher.Restore(decoded)
	for _, prepare := range before {
		prepare(next)
	}
	next.dispatcher.Add(alerts)
	return next
}

// describe adds a text to the notifications recorded.
func (g *grouping) describe(extra func(n dispatch.Notification) string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.extra = extra
}

func TestDispatchRestore(t *testing.T) {
	for name, test := range map[string]func(t *testing.T){
		"nothing is repeated": func(t *testing.T) {
			g := newGrouping(t, routing(""))
			g.fire("A:team=db", "B:team=db", "C:team=web")
			g.want(time.Minute, "30s ops A,B: first notification", "30s ops C: first notification")
			g = g.restart(routing(""), time.Minute)
			g.want(10 * time.Minute)
			// The rest goes on as before.
			g.fire("D:team=db", "C!:team=web")
			g.want(5*time.Minute, "17m0s ops A,B,D: new alerts added", "17m0s ops C!: all alerts resolved")
			g = g.restart(routing(""), 0)
			g.want(time.Hour, "1h17m0s ops A,B,D: repeat interval elapsed")
		},
		"end not notified yet": func(t *testing.T) {
			g := newGrouping(t, routing(""))
			g.fire("A:team=db", "B:team=db", "C:team=web")
			g.want(time.Minute, "30s ops A,B: first notification", "30s ops C: first notification")
			g.fire("A!:team=db", "C!:team=web")
			g = g.restart(routing(""), time.Minute)
			g.want(time.Second, "2m0s ops A!,B: some alerts resolved", "2m0s ops C!: all alerts resolved")
			g = g.restart(routing(""), time.Minute)
			g.want(30 * time.Minute)
		},
		"new alert not notified yet": func(t *testing.T) {
			g := newGrouping(t, routing(""))
			g.fire("A:team=db")
			g.want(10 * time.Second)
			g = g.restart(routing(""), time.Second)
			g.want(time.Minute, "41s ops A: first notification")
		},
		"failure": func(t *testing.T) {
			g := newGrouping(t, routing(""))
			g.send = func(context.Context, dispatch.Notification) error { return fmt.Errorf("down") }
			g.fire("A:team=db")
			g.want(time.Minute, "30s ops A: first notification")
			if g.dispatcher.Changes() != 0 {
				t.Error("a failure is remembered")
			}
			var before uint64
			g = g.restart(routing(""), 0, func(next *grouping) { before = next.dispatcher.Changes() })
			g.want(time.Second, "1m0s ops A: first notification")
			if g.dispatcher.Changes() != before+1 {
				t.Error("the change is not counted")
			}
		},
		"each channel": func(t *testing.T) {
			two := strings.Replace(routing(""), "receiver: ops", "receiver: two", 1)
			g := newGrouping(t, two)
			g.describe(func(n dispatch.Notification) string { return n.Channel.String() })
			g.send = func(_ context.Context, n dispatch.Notification) error {
				if n.Channel.String() == "webhook[0]" {
					return fmt.Errorf("down")
				}
				n.Memory["id"] = n.Channel.String()
				return nil
			}
			g.fire("A:team=db")
			g.want(time.Minute, "30s two A: first notification slack[0]", "30s two A: first notification webhook[0]", "30s two A: first notification webhook[1]")
			g = g.restart(two, 0, func(next *grouping) {
				next.describe(func(n dispatch.Notification) string { return n.Channel.String() + " " + n.Memory["id"] })
			})
			g.want(time.Second, "1m0s two A: first notification webhook[0] ")
			g.fire("B:team=db")
			g.want(5*time.Minute, "6m0s two A,B: new alerts added slack[0] slack[0]", "6m0s two A,B: new alerts added webhook[0] ", "6m0s two A,B: new alerts added webhook[1] webhook[1]")
			// The end is only repeated to the channel that failed.
			g.mu.Lock()
			g.send = func(_ context.Context, n dispatch.Notification) error {
				if n.Channel.String() == "webhook[0]" {
					return fmt.Errorf("down")
				}
				return nil
			}
			g.mu.Unlock()
			g.describe(func(n dispatch.Notification) string { return n.Channel.String() })
			g.fire("B!:team=db")
			g.want(5*time.Minute, "11m0s two A,B!: some alerts resolved webhook[0]", "11m0s two A,B!: some alerts resolved webhook[1]")
			g = g.restart(two, 0, func(next *grouping) {
				next.describe(func(n dispatch.Notification) string { return n.Channel.String() })
			})
			g.want(time.Second, "11m1s two A,B!: some alerts resolved webhook[0]")
		},
		"too old": func(t *testing.T) {
			g := newGrouping(t, routing(""))
			g.fire("A:team=db")
			g.want(time.Minute, "30s ops A: first notification")
			g = g.restart(routing(""), 3*time.Hour)
			g.want(time.Second, "3h1m0s ops A: first notification")
		},
	} {
		t.Run(name, func(t *testing.T) { synctest.Test(t, test) })
	}
}

// startStored starts a service that keeps its state. The changes modify its options.
func startStored(t *testing.T, r *running, changes ...func(o *service.Options)) {
	t.Helper()
	options := service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), Storage: filepath.Join(r.dir, "state")}
	for _, change := range changes {
		change(&options)
	}
	s, err := service.New(options, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
}

func storedRunning(t *testing.T, server string) *running {
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", "route: {receiver: ops, group_by: [alertname], group_wait: 0s, group_interval: 1s}\nreceivers: [{name: ops, webhook_configs: [{url: '"+server+"'}]}]\n"+
		"inhibit_rules: [{source_matchers: [alertname=Down], target_matchers: [alertname=Slow]}]")
	return r
}

// notified lists the notifications received: name:status.
func (s *chatServer) notified() string {
	var list []string
	for _, r := range s.all() {
		labels, _ := r.body["groupLabels"].(map[string]any)
		list = append(list, fmt.Sprintf("%v:%v", labels["alertname"], r.body["status"]))
	}
	slices.Sort(list)
	return strings.Join(list, " ")
}

func TestRestart(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	startStored(t, r)
	id := r.silence(silenceJSON("", 0, time.Hour, `{"name": "alertname", "value": "Quiet", "isRegex": false}`))
	// The silence is already stored.
	if content, err := os.ReadFile(filepath.Join(r.dir, "state", "silences.json")); err != nil || !strings.Contains(string(content), id) {
		t.Errorf("silences = %s, %v", content, err)
	}
	const labels = `{"alertname": "A", "with-dash.é": "\u003cé\"\n"}`
	post := func(body string) {
		t.Helper()
		if status, text := r.post(body); status != 200 {
			t.Fatalf("status %d: %s", status, text)
		}
	}
	post(`[{"labels": {"alertname": "Down"}}]`)
	post(`[{"labels": ` + labels + `, "annotations": {"text": "x"}, "generatorURL": "http://source"}, {"labels": {"alertname": "Slow"}}, {"labels": {"alertname": "Quiet"}}]`)
	waitFor(t, "notifications", func() bool { return server.notified() == "A:firing Down:firing" })
	r.delivered(2)
	list := func() any {
		var alerts any
		r.getJSON("/api/v2/alerts", &alerts)
		return alerts
	}
	before := list()
	r.stop()

	startStored(t, r)
	if after := list(); !reflect.DeepEqual(after, before) {
		t.Errorf("alerts = %v\nwant %v", after, before)
	}
	var one struct{ Comment string }
	if r.getJSON("/api/v2/silence/"+id, &one); one.Comment != "why" {
		t.Errorf("silence = %v", one)
	}
	time.Sleep(1500 * time.Millisecond)
	if got := server.notified(); got != "A:firing Down:firing" {
		t.Errorf("after the restart, notifications = %s", got)
	}
	// The end that only comes from the timeout is still replaced by a real one.
	post(`[{"labels": ` + labels + `, "endsAt": "` + time.Now().Add(time.Minute).Format(time.RFC3339Nano) + `"}]`)
	var known []struct{ EndsAt time.Time }
	if r.getJSON("/api/v2/alerts?filter=alertname=A", &known); len(known) != 1 || time.Until(known[0].EndsAt) > time.Minute {
		t.Errorf("alerts = %v", known)
	}
	post(`[{"labels": ` + labels + `, "endsAt": "` + time.Now().Format(time.RFC3339Nano) + `"}]`)
	waitFor(t, "end of the alert", func() bool { return server.notified() == "A:firing A:resolved Down:firing" })
	if status, _ := r.request("DELETE", "/api/v2/silence/"+id); status != 200 {
		t.Errorf("status %d", status)
	}
	waitFor(t, "end of the silence", func() bool { return server.notified() == "A:firing A:resolved Down:firing Quiet:firing" })
	for _, line := range []string{`bealerted_storage_last_save_successful{file="silences"} 1`, `bealerted_storage_last_save_successful{file="alerts"} 1`} {
		if !r.metric(line) {
			t.Errorf("no metric %s", line)
		}
	}
	if !strings.Contains(r.logs.String(), `msg="state restored" silences=1 alerts=4 notifications=2`) {
		t.Errorf("logs = %s", r.logs)
	}
}

// Without a proper stop, what was notified is known after a few seconds.
func TestCrash(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	startStored(t, r)
	if status, _ := r.post(`[{"labels": {"alertname": "A"}}]`); status != 200 {
		t.Fatalf("status %d", status)
	}
	state := filepath.Join(r.dir, "state", "alerts.json")
	waitForLong(t, "save", func() bool {
		content, _ := os.ReadFile(state)
		return strings.Contains(string(content), `"firing":["`)
	})
	content, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	r.stop()
	r.write("state/alerts.json", string(content))
	startStored(t, r)
	if got := r.received(""); got != "A>ops" {
		t.Errorf("alerts = %s", got)
	}
	time.Sleep(time.Second)
	if got := server.notified(); got != "A:firing" {
		t.Errorf("notifications = %s", got)
	}
}

func waitForLong(t *testing.T, what string, done func() bool) {
	t.Helper()
	for limit := time.Now().Add(2 * patience); time.Now().Before(limit); time.Sleep(50 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Fatalf("timeout: %s", what)
}

// A trial that only logs must not hide the notifications of a later run.
func TestRestartAfterLogs(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	startStored(t, r, func(o *service.Options) { o.LogNotifications = true })
	r.silence(silenceJSON("", 0, time.Hour, `{"name": "alertname", "value": "Quiet", "isRegex": false}`))
	post := func() {
		if status, _ := r.post(`[{"labels": {"alertname": "A"}}, {"labels": {"alertname": "Quiet"}}]`); status != 200 {
			t.Fatalf("status %d", status)
		}
	}
	post()
	waitFor(t, "notification", func() bool { return strings.Contains(r.logs.String(), "only logged") })
	if r.metric(`bealerted_storage_last_save_successful{file="alerts"} 1`) || !r.metric(`bealerted_storage_last_save_successful{file="silences"} 1`) {
		t.Error("wrong metrics")
	}
	r.stop()
	startStored(t, r)
	post()
	waitFor(t, "notification", func() bool { return server.notified() == "A:firing" })
	r.delivered(1)
	r.stop()
	// A trial starts without the alerts of the real run, and does not change them.
	r.logs = &safeBuffer{}
	startStored(t, r, func(o *service.Options) { o.LogNotifications = true })
	if got := r.received(""); got != "" {
		t.Errorf("alerts = %s", got)
	}
	r.stop()
	startStored(t, r)
	if got := r.received(""); got != "A>ops Quiet>ops" {
		t.Errorf("alerts = %s", got)
	}
}

func TestStorageFailures(t *testing.T) {
	r := storedRunning(t, "http://127.0.0.1:1")
	startStored(t, r)
	options := service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), Storage: filepath.Join(r.dir, "state")}
	if _, err := service.New(options, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "another bealerted") {
		t.Errorf("error = %v", err)
	}
	// A silence that cannot be stored works nevertheless.
	blocked := filepath.Join(r.dir, "state", "silences.json.tmp")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	const matcher = `{"name": "a", "value": "b", "isRegex": false}`
	id := r.silence(silenceJSON("", 0, time.Hour, matcher))
	r.silence(silenceJSON("", 0, time.Hour, matcher))
	if n := strings.Count(r.logs.String(), "the state is not saved"); n != 1 || !r.metric(`bealerted_storage_last_save_successful{file="silences"} 0`) {
		t.Errorf("%d errors are logged: %s", n, r.logs)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	waitForLong(t, "new attempt", func() bool { return strings.Contains(r.logs.String(), "the state is saved again") })
	if content, err := os.ReadFile(filepath.Join(r.dir, "state", "silences.json")); err != nil || !strings.Contains(string(content), id) {
		t.Errorf("silences = %s, %v", content, err)
	}
	r.stop()

	for _, name := range []string{"silences", "alerts"} {
		r.write("state/"+name+".json", "{")
		for range 2 { // The directory is not locked after a failure.
			if _, err := service.New(options, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), name+".json is damaged") {
				t.Errorf("error = %v", err)
			}
		}
		r.remove("state/" + name + ".json")
	}
}

// Without remote_write, an alert that fires does not wait again after a restart.
func TestRestartRules(t *testing.T) {
	t.Run("nominal", func(t *testing.T) { restartRules(t, "") })
	t.Run("relabeled", func(t *testing.T) {
		restartRules(t, "alert_relabel_configs: [{action: labeldrop, regex: 'host|site'}, {target_label: env, replacement: prod}]\n")
	})
}

func restartRules(t *testing.T, relabeling string) {
	server := newChatServer(t)
	metrics := newMetrics(t, map[string][]string{"up": {"a"}})
	r := storedRunning(t, server.URL)
	r.write("bealerted.conf", source(metrics.URL)+"external_labels: {site: x}\n"+relabeling)
	with := func(o *service.Options) {
		o.Config, o.Rules = filepath.Join(r.dir, "bealerted.conf"), []string{filepath.Join(r.dir, "r.yml")}
	}
	state := func() (string, string) {
		for _, a := range r.get("/api/v1/alerts", "alerts") {
			at, _ := a["activeAt"].(string)
			return fmt.Sprint(a["state"]), at
		}
		return "", ""
	}
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up"))
	startStored(t, r, with)
	// Once it is noted: a message whose answer is not known yet is sent again after a restart.
	waitFor(t, "notification", func() bool { return strings.Contains(r.logs.String(), "notification sent") })
	r.stop()
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up, for: 1h", "alert: New, expr: other, for: 1h"))
	startStored(t, r, with)
	waitFor(t, "alert", func() bool { name, _ := state(); return name != "" })
	if name, at := state(); name != "firing" {
		t.Errorf("the alert is %s since %s", name, at)
	}
	// Once it is over, it waits as usual.
	set := func(hosts map[string][]string) {
		metrics.mu.Lock()
		defer metrics.mu.Unlock()
		metrics.hosts = hosts
	}
	set(nil)
	waitFor(t, "end", func() bool { return server.notified() == "A:firing A:resolved" })
	set(map[string][]string{"up": {"a"}, "other": {"a"}})
	waitFor(t, "alerts", func() bool { return len(r.get("/api/v1/alerts", "alerts")) == 2 })
	for _, a := range r.get("/api/v1/alerts", "alerts") {
		if a["state"] != "pending" {
			t.Errorf("alert = %v", a)
		}
	}
}

// A failure, then a reload, before the first evaluation do not make the alert wait.
func TestRestartRulesUnavailable(t *testing.T) {
	server := newChatServer(t)
	metrics := newMetrics(t, map[string][]string{"up": {"a"}})
	r := storedRunning(t, server.URL)
	r.write("bealerted.conf", source(metrics.URL))
	with := func(o *service.Options) {
		o.Config, o.Rules = filepath.Join(r.dir, "bealerted.conf"), []string{filepath.Join(r.dir, "r.yml")}
	}
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up"))
	startStored(t, r, with)
	waitFor(t, "notification", func() bool { return server.notified() == "A:firing" })
	r.delivered(1)
	r.stop()
	r.write("r.yml", ruleGroup("g", "alert: A, expr: error, for: 1h"))
	startStored(t, r, with)
	waitFor(t, "failure", func() bool { return metrics.count("error") > 0 })
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up, for: 1h"))
	r.reload()
	waitFor(t, "alert", func() bool { return len(r.get("/api/v1/alerts", "alerts")) == 1 })
	if a := r.get("/api/v1/alerts", "alerts")[0]; a["state"] != "firing" {
		t.Errorf("alert = %v", a)
	}
}

// After a long stop, nobody knows whether the alerts still fire: they wait for news, even
// if bealerted restarts again.
func TestRestartAfterLongStop(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	if err := os.Mkdir(filepath.Join(r.dir, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	at := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339Nano) }
	r.write("state/alerts.json", fmt.Sprintf(`{"version": 1, "savedAt": %q, "data": {"notifications": [], "alerts": [
		{"labels": {"alertname": "A"}, "startsAt": %q, "endsAt": %q, "updatedAt": %q}]}}`, at(time.Hour), at(2*time.Hour), at(59*time.Minute), at(time.Hour)))
	for range 2 {
		startStored(t, r)
		time.Sleep(200 * time.Millisecond)
		if got := r.received(""); got != "A>ops" || server.notified() != "" {
			t.Errorf("alerts = %s, notifications = %s", got, server.notified())
		}
		r.stop()
	}
	startStored(t, r)
	if status, _ := r.post(`[{"labels": {"alertname": "A"}}]`); status != 200 {
		t.Fatalf("status %d", status)
	}
	waitFor(t, "notification", func() bool { return server.notified() == "A:firing" })
}

// The end of a group is not notified while one of its alerts waits for news.
func TestDispatchAwait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGrouping(t, routing(""))
		receive := func(g *grouping, name string, end time.Duration) {
			now := time.Now()
			g.store.Receive([]model.Alert{{Labels: model.LabelSet{"alertname": model.LabelValue(name), "team": "db"}, StartsAt: g.start, EndsAt: now.Add(end)}}, 0)
		}
		restart := func(g *grouping, downtime time.Duration) *grouping {
			g.dispatcher.Close()
			alerts, sent := g.dispatcher.Snapshot()
			stored := time.Now()
			time.Sleep(downtime)
			next := newGrouping(t, routing(""))
			next.start = g.start
			known, waiting := next.store.Restore(alerts, nil, stored)
			next.dispatcher.Restore(sent)
			next.dispatcher.Await(waiting)
			next.dispatcher.Add(known)
			return next
		}
		receive(g, "A", 4*time.Minute)
		receive(g, "B", 4*time.Minute)
		g.want(time.Minute, "30s ops A,B: first notification")
		receive(g, "A", 0)
		receive(g, "B", 4*time.Minute)
		time.Sleep(time.Second)
		back := restart(g, 5*time.Minute) // At 6m1s.
		back.want(time.Minute)
		receive(back, "B", 6*time.Minute)
		back.want(5*time.Minute, "11m1s ops A!,B: some alerts resolved")

		// Without news, the end comes later. New alerts do not wait, and B is not new.
		time.Sleep(time.Second)
		last := restart(back, 5*time.Minute) // At 17m2s.
		receive(last, "C", time.Hour)
		last.want(time.Minute, "17m2s ops C: new alerts added")
		receive(last, "C", 0)
		last.want(5 * time.Minute)
		go last.store.Run(t.Context())
		last.want(10*time.Minute, "27m2s ops B!,C!: all alerts resolved")
	})
}

func TestRestartWaitingGroup(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	if err := os.Mkdir(filepath.Join(r.dir, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	at := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339Nano) }
	print := func(host string) string {
		return model.LabelSet{"alertname": "A", "host": model.LabelValue(host)}.Fingerprint().String()
	}
	r.write("state/alerts.json", fmt.Sprintf(`{"version": 1, "savedAt": %[1]q, "data": {
		"notifications": [{"group": "{}:{alertname=\"A\"}", "receiver": "ops", "channel": "webhook", "index": 0, "at": %[2]q, "expiresAt": %[3]q, "firing": [%[4]q, %[5]q]}],
		"alerts": [
			{"labels": {"alertname": "A", "host": "a"}, "startsAt": %[2]q, "endsAt": %[6]q, "updatedAt": %[6]q},
			{"labels": {"alertname": "A", "host": "b"}, "startsAt": %[2]q, "endsAt": %[7]q, "updatedAt": %[6]q}]}}`,
		at(time.Hour), at(2*time.Hour), at(-time.Hour), print("a"), print("b"), at(61*time.Minute), at(59*time.Minute)))
	startStored(t, r)
	time.Sleep(200 * time.Millisecond)
	if got := server.notified(); got != "" {
		t.Errorf("notifications = %s", got)
	}
	if status, _ := r.post(`[{"labels": {"alertname": "A", "host": "b"}}]`); status != 200 {
		t.Fatalf("status %d", status)
	}
	waitFor(t, "notification", func() bool { return server.notified() == "A:firing" })
}
