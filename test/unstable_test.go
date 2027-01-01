package test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertstore"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/unstable"
)

// Three starts in one hour, then 30 minutes of calm.
var threeStarts = unstable.Settings{Starts: 3, Within: time.Hour, Calm: 30 * time.Minute}

func BenchmarkUnstableUnchanged(b *testing.B) {
	tracker := unstable.New(threeStarts)
	now := time.Now()
	saved := make([]unstable.Saved, 10000)
	for i := range saved {
		saved[i] = unstable.Saved{Labels: model.LabelSet{"instance": model.LabelValue(fmt.Sprint(i))}, ChangedAt: now, Since: now}
	}
	tracker.Restore(saved, nil)
	list, version := tracker.Since(0)
	if len(list) != len(saved) {
		b.Fatal("missing initial changes")
	}
	for b.Loop() {
		next, v := tracker.Since(version)
		if next != nil || v != version {
			b.Fatal("unexpected change")
		}
	}
}

func newUnstableGrouping(t *testing.T, config string) (*grouping, *unstable.Tracker) {
	t.Helper()
	g := newGrouping(t, config)
	tracker := unstable.New(threeStarts)
	g.dispatcher.Hold(tracker.Explain)
	g.store = alertstore.New(func(alerts []*alert.Alert) {
		tracker.Add(alerts)
		g.dispatcher.Add(alerts)
	})
	g.extra = func(n dispatch.Notification) string {
		text := ""
		for _, a := range n.Unstable {
			text += "+" + a.Name()
			if !strings.Contains(string(a.Annotations["unstable"]), "times in 1h") {
				t.Errorf("annotations = %v", a.Annotations)
			}
		}
		for _, a := range n.Calm {
			text += "-" + a.Name()
			if _, exists := a.Annotations["unstable"]; exists {
				t.Errorf("a stable alert has the annotation: %v", a.Annotations)
			}
		}
		return text
	}
	return g, tracker
}

func unstableRouting(receiver string) string {
	return "receivers: [{name: ops, webhook_configs: [{url: 'http://a'}]}, {name: quiet, webhook_configs: [{url: 'http://b', send_resolved: false}]}]\n" +
		"route: {receiver: " + receiver + ", group_by: [team], group_wait: 0s, group_interval: 1m, repeat_interval: 4h}\n"
}

func TestUnstable(t *testing.T) {
	const minute = time.Minute
	// flap starts and ends A twice, then starts it a third time, at 20m.
	flap := func(g *grouping) {
		g.t.Helper()
		g.fire("A")
		g.want(5*minute+time.Second, "0s ops A: first notification ")
		g.fire("A!")
		g.want(5*minute, "6m0s ops A!: all alerts resolved ")
		g.fire("A")
		g.want(5*minute, "10m1s ops A: first notification ")
		g.fire("A!")
		g.want(5*minute, "16m1s ops A!: all alerts resolved ")
		g.fire("A")
		g.want(minute, "20m1s ops A: first notification +A")
	}
	for name, run := range map[string]func(g *grouping, tracker *unstable.Tracker){
		"ends": func(g *grouping, tracker *unstable.Tracker) {
			flap(g)
			for range 10 {
				g.fire("A!")
				time.Sleep(5 * minute)
				g.fire("A")
				time.Sleep(5 * minute)
			}
			g.fire("A!") // At 2h1m1s.
			g.want(20 * minute)
			if list, _ := tracker.List(); len(list) != 1 || list[0].Firing || time.Until(list[0].CalmAt).Round(time.Second) != 10*minute {
				t.Errorf("unstable = %+v", list)
			}
			g.want(20*minute, "2h31m1s ops A!: all alerts resolved -A")
			// It is an alert like the others again.
			g.fire("A")
			g.want(minute, "2h41m1s ops A: first notification ")
			g.fire("A!")
			g.want(2*minute, "2h43m1s ops A!: all alerts resolved ")
		},
		"fires at last": func(g *grouping, tracker *unstable.Tracker) {
			flap(g)
			// The same alert again is not a start.
			for range 5 {
				g.fire("A")
				time.Sleep(5 * minute)
			}
			g.want(5*minute, "50m1s ops A: unstable alerts changed -A")
			if list, _ := tracker.List(); len(list) != 0 {
				t.Errorf("unstable = %+v", list)
			}
			g.fire("A!")
			g.want(2*minute, "52m1s ops A!: all alerts resolved ")
		},
		"others": func(g *grouping, _ *unstable.Tracker) {
			flap(g)
			g.fire("B")
			g.want(minute, "22m1s ops A,B: new alerts added ")
			g.fire("A!", "B!")
			g.want(minute, "23m1s ops A,B!: some alerts resolved ")
			g.fire("B")
			g.want(minute, "24m1s ops A,B: new alerts added ")
		},
		"becomes so in a group": func(g *grouping, _ *unstable.Tracker) {
			g.fire("B")
			g.want(time.Second, "0s ops B: first notification ")
			// It is so fast that no one would know.
			for range 5 {
				g.fire("A")
				g.fire("A!")
				time.Sleep(time.Millisecond)
			}
			g.want(minute, "1m0s ops A,B: new alerts added +A")
			g.want(40*minute, "31m0s ops A!,B: some alerts resolved -A")
		},
		"already notified": func(g *grouping, _ *unstable.Tracker) {
			g.fire("A")
			g.want(time.Second, "0s ops A: first notification ")
			for range 2 {
				g.fire("A!")
				g.fire("A")
			}
			g.want(minute, "1m0s ops A: unstable alerts changed +A")
		},
		"slow": func(g *grouping, tracker *unstable.Tracker) {
			for range 6 {
				g.fire("A")
				time.Sleep(20 * minute)
				g.fire("A!")
				time.Sleep(15 * minute)
			}
			if list, _ := tracker.List(); len(list) != 0 {
				t.Errorf("unstable = %+v", list)
			}
			g.mu.Lock()
			g.sent = nil
			g.mu.Unlock()
		},
		"muted": func(g *grouping, _ *unstable.Tracker) {
			g.muted = map[string]bool{"A": true}
			for range 4 {
				g.fire("A")
				g.fire("A!")
			}
			g.want(10 * minute)
			g.mu.Lock()
			g.muted = nil
			g.mu.Unlock()
			// It is still unstable at the end of the silence.
			g.want(minute, "11m0s ops A: first notification +A")
		},
		"disabled": func(g *grouping, tracker *unstable.Tracker) {
			flap(g)
			g.fire("A!")
			g.want(5 * minute)
			tracker.Update(unstable.Settings{})
			g.want(minute, "27m1s ops A!: all alerts resolved -A")
			for range 4 {
				g.fire("A")
				time.Sleep(2 * minute)
				g.fire("A!")
				time.Sleep(2 * minute)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if len(g.sent) != 8 || strings.ContainsAny(strings.Join(g.sent, ""), "+-") {
				t.Errorf("notifications = %q", g.sent)
			}
			g.sent = nil
		},
		// The source is lost: nobody tells the end.
		"timeout": func(g *grouping, tracker *unstable.Tracker) {
			for range 3 {
				_ = g.store.Receive([]model.Alert{{Labels: model.LabelSet{"alertname": "A"}}}, minute)
				time.Sleep(2 * minute)
			}
			g.want(0, "0s ops A: first notification ", "1m0s ops A!: all alerts resolved ", "2m0s ops A: first notification ", "3m0s ops A!: all alerts resolved ", "4m0s ops A: first notification +A")
			g.want(40*minute, "35m0s ops A!: all alerts resolved -A")
			if list, _ := tracker.List(); len(list) != 0 {
				t.Errorf("unstable = %+v", list)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g, tracker := newUnstableGrouping(t, unstableRouting("ops"))
				run(g, tracker)
				g.dispatcher.Close()
			})
		})
	}
}

// A receiver that does not want the ends has no message about an alert that is over.
func TestUnstableWithoutEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, _ := newUnstableGrouping(t, strings.Replace(unstableRouting("quiet"), "group_wait: 0s", "group_wait: 10s", 1))
		for range 3 {
			g.fire("A")
			g.fire("A!")
		}
		g.want(2*time.Hour, "10s quiet A: first notification +A")
		g.dispatcher.Close()
	})
}

// A restart neither forgets an unstable alert nor counts as a start.
func TestUnstableRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		names := func(tracker *unstable.Tracker) string {
			list, _ := tracker.List()
			var all []string
			for _, a := range list {
				all = append(all, fmt.Sprintf("%s:%t:%d", a.Labels["alertname"], a.Firing, a.Starts))
			}
			slices.Sort(all)
			return strings.Join(all, " ")
		}
		one := func(name string, end time.Time) []*alert.Alert {
			return []*alert.Alert{alert.New(model.Alert{Labels: model.LabelSet{"alertname": model.LabelValue(name)}, StartsAt: time.Now(), EndsAt: end}, time.Now(), false)}
		}
		far := time.Now().Add(1000 * time.Hour)
		tracker := unstable.New(threeStarts)
		for _, name := range []string{"A", "A", "A", "B", "B", "C"} {
			tracker.Add(one(name, time.Now()))
			tracker.Add(one(name, far))
		}
		if got := names(tracker); got != "A:true:3" {
			t.Fatalf("unstable = %s", got)
		}
		for range 3 {
			data, err := json.Marshal(tracker.Save())
			if err != nil {
				t.Fatal(err)
			}
			var saved []unstable.Saved
			if err := json.Unmarshal(data, &saved); err != nil || len(saved) != 2 {
				t.Fatalf("%v: %s", err, data)
			}
			time.Sleep(time.Minute)
			tracker = unstable.New(threeStarts)
			known := slices.Concat(one("A", far), one("B", far), one("C", far))
			tracker.Restore(saved, known)
			tracker.Add(known)
			if got := names(tracker); got != "A:true:3" {
				t.Fatalf("after a restart, unstable = %s", got)
			}
		}
		tracker.Add(one("B", time.Now()))
		tracker.Add(one("B", far))
		if got := names(tracker); got != "A:true:3 B:true:3" {
			t.Errorf("unstable = %s", got)
		}
		time.Sleep(30 * time.Minute)
		if got := names(tracker); got != "" {
			t.Errorf("after some calm, unstable = %s", got)
		}

		// The clock was 10 days in advance when this was saved.
		ahead := time.Now().Add(240 * time.Hour)
		tracker = unstable.New(threeStarts)
		tracker.Restore([]unstable.Saved{{Labels: model.LabelSet{"alertname": "D"}, Starts: []time.Time{ahead, ahead, ahead}, ChangedAt: ahead, Since: ahead}}, one("D", far))
		time.Sleep(31 * time.Minute)
		if got := names(tracker); got != "" {
			t.Errorf("31 minutes after a clock that was in advance, unstable = %s", got)
		}
	})
}

func TestUnstableMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		here, there := unstable.New(threeStarts), unstable.New(threeStarts)
		labels := model.LabelSet{"alertname": "A"}
		add := func(tracker *unstable.Tracker, end time.Time) bool {
			return tracker.Add([]*alert.Alert{alert.New(model.Alert{Labels: labels, StartsAt: time.Now(), EndsAt: end}, time.Now(), false)})
		}
		far := time.Now().Add(1000 * time.Hour)
		add(there, far) // It has only seen the last start.
		for i := range 3 {
			add(here, time.Now())
			if changed := add(here, far); changed != (i == 2) {
				t.Errorf("start %d: changed = %t", i, changed)
			}
		}
		list, position := here.Since(0)
		if len(list) != 1 || !there.Merge(list) || there.Explain(labels.Fingerprint()) == "" {
			t.Fatalf("the other instance does not know %+v", list)
		}
		if there.Merge(list) {
			t.Error("the same state is new twice")
		}
		if back, _ := there.Since(0); here.Merge(back) {
			t.Error("an instance learns its own state")
		}
		if again, _ := here.Since(position); len(again) != 0 {
			t.Errorf("nothing changed, but %+v", again)
		}
		time.Sleep(20 * time.Minute)
		add(there, time.Now())
		if list, _ = there.Since(0); !here.Merge(list) {
			t.Error("the end is not shared")
		}
		time.Sleep(20 * time.Minute) // It would be calm without it.
		if here.Explain(labels.Fingerprint()) == "" || there.Explain(labels.Fingerprint()) == "" {
			t.Error("the instances do not agree")
		}
		time.Sleep(10 * time.Minute)
		if here.Explain(labels.Fingerprint()) != "" || there.Explain(labels.Fingerprint()) != "" || here.Merge(list) {
			t.Error("it is still unstable")
		}
	})
}

func TestUnstableConfig(t *testing.T) {
	for section, want := range map[string]string{
		"":                               "5 1h0m0s 30m0s",
		"unstable_alerts:\n":             "5 1h0m0s 30m0s",
		"unstable_alerts: {starts: 3}\n": "3 1h0m0s 30m0s",
		"unstable_alerts: {starts: 10, within: 1d, calm: 2h}\n":              "10 24h0m0s 2h0m0s",
		"features: {unstable_alerts: false}\nunstable_alerts: {starts: 3}\n": "0 0s 0s",
		"unstable_alerts: {starts: 1}\n":                                     "error: starts must be from 2 to 1000",
		"unstable_alerts: {within: 0s}\n":                                    "error: within must be at least 1s",
		"unstable_alerts: {calm: 0s}\n":                                      "error: calm must be at least 1s",
		"unstable_alerts: {count: 3}\n":                                      `error: unknown field "count" in unstable_alerts`,
		"unstable_alerts: false\n":                                           "error: unstable_alerts must be a mapping",
	} {
		c, err := config.Parse("c.yml", []byte(ownRoutes+section))
		if message, isError := strings.CutPrefix(want, "error: "); isError {
			if err == nil || !strings.Contains(err.Error(), message) {
				t.Errorf("%q: error %v, want %q", section, err, message)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", section, err)
			continue
		}
		if s := c.UnstableAlerts(); fmt.Sprintf("%d %s %s", s.Starts, s.Within, s.Calm) != want {
			t.Errorf("%q: %+v, want %s", section, s, want)
		}
	}
	if s := (*config.Config)(nil).UnstableAlerts(); s != unstable.Default {
		t.Errorf("with the file of an Alertmanager only: %+v", s)
	}
}

// From the reception to the message, with a restart in the middle.
func TestUnstableService(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	r.write("own.yml", "unstable_alerts: {starts: 3, within: 1h, calm: 3s}\n")
	start := func() {
		startStored(t, r, withHistory, func(o *service.Options) { o.Config = r.dir + "/own.yml" })
	}
	start()
	flap := func() {
		t.Helper()
		r.post(`[{"labels":{"alertname":"A"}}]`)
		r.post(fmt.Sprintf(`[{"labels":{"alertname":"A"},"endsAt":%q}]`, time.Now().Format(time.RFC3339Nano)))
	}
	type answer struct {
		Alerts []struct {
			Labels map[string]string
			Firing bool
			Starts int
		}
		Within, Calm float64
	}
	list := func() (a answer) {
		t.Helper()
		r.getJSON("/api/bealerted/v1/unstable-alerts", &a)
		return a
	}
	if a := list(); a.Alerts == nil || len(a.Alerts) != 0 || a.Within != 3600 || a.Calm != 3 {
		t.Errorf("answer = %+v", a)
	}
	for range 3 {
		flap()
	}
	if a := list(); len(a.Alerts) != 1 || a.Alerts[0].Labels["alertname"] != "A" || a.Alerts[0].Firing || a.Alerts[0].Starts != 3 {
		t.Errorf("answer = %+v", a)
	}
	if _, body := r.request("GET", "/metrics"); !strings.Contains(body, "\nbealerted_unstable_alerts 1\n") {
		t.Error("the metric is wrong")
	}
	waitFor(t, "the message about it", func() bool {
		all := server.all()
		if len(all) == 0 {
			return false
		}
		last, _ := json.Marshal(all[len(all)-1].body)
		return strings.Contains(string(last), `"unstable":"This alert started 3 times in 1h.`) && strings.Contains(string(last), `"status":"firing"`)
	})
	count := len(server.all())
	r.delivered(count)
	r.stop()
	start()
	if a := list(); len(a.Alerts) != 1 {
		t.Errorf("after a restart: %+v", a)
	}
	flap()
	time.Sleep(1500 * time.Millisecond)
	if n := len(server.all()); n != count {
		t.Errorf("%d notifications of an unstable alert, want %d", n, count)
	}
	waitForLong(t, "the end", func() bool { return strings.HasSuffix(server.notified(), "A:resolved") })
	if n := len(server.all()); n != count+1 {
		t.Errorf("%d notifications in all, want %d: %s", n, count+1, server.notified())
	}
}

// All the instances agree, even if only one has seen the starts.
func TestUnstableCluster(t *testing.T) {
	m := newMembers(t, 2, func(i int, o *service.Options) {
		o.Config = writeRules(t, t.TempDir(), "own.yml", "unstable_alerts: {starts: 3, within: 1h, calm: 6s}\n")
	})
	m.connected(2)
	for range 3 {
		m.list[0].post(`[{"labels":{"alertname":"A"}}]`)
		m.list[0].post(fmt.Sprintf(`[{"labels":{"alertname":"A"},"endsAt":%q}]`, time.Now().Format(time.RFC3339Nano)))
	}
	for i, r := range m.list {
		waitFor(t, fmt.Sprintf("the unstable alert on the instance %d", i), func() bool {
			_, body := r.request("GET", "/api/bealerted/v1/unstable-alerts")
			return strings.Contains(body, `"alertname":"A"`)
		})
	}
	m.post(`[{"labels":{"alertname":"A"}}]`)
	m.post(fmt.Sprintf(`[{"labels":{"alertname":"A"},"endsAt":%q}]`, time.Now().Format(time.RFC3339Nano)))
	waitForLong(t, "the end", func() bool { return strings.HasSuffix(m.server.notified(), "A:resolved") })
	time.Sleep(3 * memberTurn)
	if got := m.server.notified(); strings.Count(got, "A:resolved") != 1 || strings.Count(got, "A:firing") > 2 {
		t.Errorf("notifications = %s", got)
	}
}

// The message says which alerts changed, even with the texts of the user.
func TestUnstableTexts(t *testing.T) {
	s := newChatServer(t)
	n := newChatNotifier(t, "ntfy_configs: [{url: "+s.URL+", topic: x, title: T}]")
	named := func(names ...string) (list []*alert.Alert) {
		for _, name := range names {
			list = append(list, alert.New(model.Alert{Labels: model.LabelSet{"alertname": model.LabelValue(name)}}, time.Now(), false))
		}
		return list
	}
	for _, c := range []struct {
		fallback       string
		unstable, calm []*alert.Alert
		want           string
	}{
		{"", nil, nil, "T"},
		{"", named("{{ A }}"), nil, "[Unstable: {{ A }}] T"},
		{"", named("A", "A", "B"), named("C"), "[Unstable: A, B] [Stable again: C] T"},
		{"", nil, named("A", "B", "C", "D", "E"), "[Stable again: A, B, C, and 2 more] T"},
		{"ops", named(""), nil, "[Fallback for ops] [Unstable: alert without name] T"},
	} {
		n.notification.FallbackFor, n.notification.Unstable, n.notification.Calm = c.fallback, c.unstable, c.calm
		if err := n.send(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		all := s.all()
		if got := all[len(all)-1].body["title"]; got != c.want {
			t.Errorf("got %q, want %q", got, c.want)
		}
	}
}

// An instance of a previous version does not ask for them: it must not get an answer at once.
func TestUnstableOldInstance(t *testing.T) {
	m := newMembers(t, 1, nil)
	r := m.list[0]
	var known struct {
		ID       string
		Position struct{ Silences, Notifications, Recurring, Audit, Digests uint64 }
	}
	r.getJSON("/api/cluster/v1/changes?silences=0&notifications=0", &known)

	for range 5 {
		r.post(`[{"labels":{"alertname":"X"}}]`)
		r.post(fmt.Sprintf(`[{"labels":{"alertname":"X"},"endsAt":%q}]`, time.Now().Format(time.RFC3339Nano)))
	}
	waitFor(t, "the notifications", func() bool { return strings.Contains(m.server.notified(), "X:firing") })
	time.Sleep(1500 * time.Millisecond)
	r.getJSON("/api/cluster/v1/changes?silences=0&notifications=0", &known)
	p := known.Position
	started := time.Now()
	status, body := r.request("GET", fmt.Sprintf("/api/cluster/v1/changes?known=%s&silences=%d&notifications=%d&recurring=%d&audit=%d&digests=%d&wait=300ms", known.ID, p.Silences, p.Notifications, p.Recurring, p.Audit, p.Digests))
	if status != 200 || time.Since(started) < 250*time.Millisecond || strings.Contains(body, `"alertname":"X"`) {
		t.Errorf("status %d after %s: %s", status, time.Since(started), body)
	}
}

func BenchmarkUnstableList(b *testing.B) {
	for _, tc := range []struct {
		name  string
		group int
	}{
		{"tied=false", 1},
		{"tied=true", 1000},
		{"groups-of-10", 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			tracker := unstable.New(threeStarts)
			now := time.Now()
			saved := make([]unstable.Saved, 1000)
			for i := range saved {
				since := now.Add(-time.Duration(i/tc.group) * time.Second)
				saved[i] = unstable.Saved{Labels: model.LabelSet{"alertname": "Down", "instance": model.LabelValue(fmt.Sprintf("%04d", i))}, ChangedAt: now, Since: since}
			}
			tracker.Restore(saved, nil)
			for b.Loop() {
				alerts, _ := tracker.List()
				if len(alerts) != 1000 || alerts[0].Labels["instance"] != "0000" || alerts[999].Labels["instance"] != "0999" {
					b.Fatal("unexpected order")
				}
			}
		})
	}
}

func TestUnstableListTies(t *testing.T) {
	tracker := unstable.New(threeStarts)
	now := time.Now()
	var saved []unstable.Saved
	for i, name := range []string{"z", "x", "b", "a", "c"} {
		saved = append(saved, unstable.Saved{Labels: model.LabelSet{"instance": model.LabelValue(name)}, ChangedAt: now, Since: now.Add(-time.Duration(i/2) * time.Minute)})
	}
	tracker.Restore(saved, nil)
	list, _ := tracker.List()
	var got string
	for _, a := range list {
		got += string(a.Labels["instance"])
	}
	if got != "xzabc" {
		t.Errorf("order = %q", got)
	}
}

// Grow and reuse the sort keys across groups. Each alert must keep its own
// change time even when many labels move within the same group.
func TestUnstableListGroups(t *testing.T) {
	tracker := unstable.New(threeStarts)
	now := time.Now()
	var saved []unstable.Saved
	for group, size := range []int{3, 32, 1, 5} {
		since := now.Add(-time.Duration(group+1) * time.Minute)
		for i := range size {
			name := model.LabelValue(fmt.Sprintf("%02d-%d", i, group))
			saved = append(saved, unstable.Saved{
				Labels:    model.LabelSet{"instance": name},
				Since:     since,
				ChangedAt: now.Add(-time.Duration(len(saved)) * time.Second),
			})
		}
	}
	tracker.Restore(saved, nil)
	list, _ := tracker.List()
	if len(list) != len(saved) {
		t.Fatalf("got %d alerts, want %d", len(list), len(saved))
	}
	for i, want := range saved {
		got := list[i]
		if got.Labels["instance"] != want.Labels["instance"] || !got.Since.Equal(want.Since) || !got.ChangedAt.Equal(want.ChangedAt) {
			t.Errorf("alert %d: got %+v, want %+v", i, got, want)
		}
	}
}
