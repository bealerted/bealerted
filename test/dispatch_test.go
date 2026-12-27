package test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/alertstore"
	"github.com/bealerted/bealerted/internal/dispatch"
)

// grouping is a dispatcher in simulated time. It records the notifications.
type grouping struct {
	t          *testing.T
	start      time.Time
	store      *alertstore.Store
	dispatcher *dispatch.Dispatcher
	logs       *safeBuffer

	mu    sync.Mutex
	sent  []string
	send  func(ctx context.Context, n dispatch.Notification) error
	extra func(n dispatch.Notification) string
	// muted has the names of the alerts to mute.
	muted map[string]bool
}

func parseRouting(t *testing.T, text string) *alertmanager.Config {
	t.Helper()
	c, err := alertmanager.Parse("am.yml", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newGrouping(t *testing.T, config string) *grouping {
	t.Helper()
	g := &grouping{t: t, start: time.Now(), logs: &safeBuffer{}}
	g.dispatcher = dispatch.New(parseRouting(t, config), g.record, func(a *alert.Alert) bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.muted[string(a.Labels["alertname"])]
	}, slog.New(slog.NewTextHandler(g.logs, nil)))
	g.store = alertstore.New(g.dispatcher.Add)
	t.Cleanup(g.dispatcher.Close)
	return g
}

func (g *grouping) record(ctx context.Context, n dispatch.Notification) error {
	var names []string
	for _, a := range n.Alerts {
		text := string(a.Labels["alertname"])
		if !a.EndsAt.IsZero() {
			text += "!"
		}
		names = append(names, text)
	}
	slices.Sort(names)
	text := fmt.Sprintf("%s %s %s: %s", time.Since(g.start), n.Receiver, strings.Join(names, ","), n.Reason)
	g.mu.Lock()
	if g.extra != nil {
		text += " " + g.extra(n)
	}
	g.sent = append(g.sent, text)
	send := g.send
	g.mu.Unlock()
	if send != nil {
		return send(ctx, n)
	}
	return nil
}

// fire receives alerts, as name or name:label=value. A name with ! is resolved.
func (g *grouping) fire(alerts ...string) {
	g.t.Helper()
	var list []model.Alert
	for _, text := range alerts {
		alertName, rest, _ := strings.Cut(text, ":")
		a := model.Alert{Labels: model.LabelSet{"alertname": model.LabelValue(strings.TrimSuffix(alertName, "!"))}}
		if strings.HasSuffix(alertName, "!") {
			a.EndsAt = time.Now()
		}
		for pair := range strings.SplitSeq(rest, ",") {
			if label, value, ok := strings.Cut(pair, "="); ok {
				a.Labels[model.LabelName(label)] = model.LabelValue(value)
			}
		}
		list = append(list, a)
	}
	if errs := g.store.Receive(list, 1000*time.Hour); len(errs) > 0 {
		g.t.Fatal(errs)
	}
}

// want waits, then checks the notifications since the last call.
func (g *grouping) want(wait time.Duration, want ...string) {
	g.t.Helper()
	time.Sleep(wait)
	synctest.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	slices.Sort(g.sent)
	slices.Sort(want)
	if !slices.Equal(g.sent, want) {
		g.t.Errorf("at %s, notifications:\n%s\nwant:\n%s", time.Since(g.start), strings.Join(g.sent, "\n"), strings.Join(want, "\n"))
	}
	g.sent = nil
}

// routing has a receiver "ops" with a webhook, and "quiet" that does not want the end of
// the alerts.
func routing(route string) string {
	return `
receivers:
  - {name: ops, webhook_configs: [{url: "http://a"}]}
  - {name: quiet, webhook_configs: [{url: "http://b", send_resolved: false}]}
  - {name: two, webhook_configs: [{url: "http://a"}, {url: "http://b"}], slack_configs: [{api_url: "http://c", channel: x}]}
  - {name: none}
time_intervals:
  - {name: night, time_intervals: [{times: [{start_time: "00:00", end_time: "01:00"}]}]}
  - {name: later, time_intervals: [{times: [{start_time: "02:00", end_time: "03:00"}]}]}
route:
  receiver: ops
  group_by: [team]
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 1h
` + route
}

func TestDispatch(t *testing.T) {
	const second, minute = time.Second, time.Minute
	for _, tt := range []struct {
		name, route string
		run         func(g *grouping)
	}{
		{"group wait and interval", "", func(g *grouping) {
			g.fire("A:team=db")
			g.want(10 * second)
			g.fire("B:team=db", "C:team=web", "D")
			g.want(19 * second)
			g.want(second, "30s ops A,B: first notification")
			g.want(10*second, "40s ops C: first notification", "40s ops D: first notification")
			g.fire("E:team=db")
			g.want(4*minute + 49*second)
			g.want(second, "5m30s ops A,B,E: new alerts added")
		}},
		{"repeat", "", func(g *grouping) {
			g.fire("A")
			g.want(minute, "30s ops A: first notification")
			g.want(59 * minute)
			g.want(minute, "1h0m30s ops A: repeat interval elapsed")
			g.want(time.Hour, "2h0m30s ops A: repeat interval elapsed")
		}},
		{"resolved", "", func(g *grouping) {
			g.fire("A", "B")
			g.want(minute, "30s ops A,B: first notification")
			g.fire("A!")
			g.want(5*minute, "5m30s ops A!,B: some alerts resolved")
			g.want(20 * minute)
			g.fire("B!")
			g.want(5*minute, "30m30s ops B!: all alerts resolved")
			if n := g.dispatcher.Count(); n != 0 {
				g.t.Errorf("%d groups", n)
			}
			g.want(2 * time.Hour)
			g.fire("A")
			g.want(minute, "2h31m30s ops A: first notification")
		}},
		{"resolved before the notification", "", func(g *grouping) {
			g.fire("A")
			g.want(second)
			g.fire("A!")
			g.want(time.Hour)
		}},
		{"without the end", "  routes: [{matchers: [x=y], receiver: quiet}]", func(g *grouping) {
			g.fire("A:x=y", "B:x=y")
			g.want(minute, "30s quiet A,B: first notification")
			g.fire("A!:x=y")
			g.want(10 * minute)
			g.fire("A:x=y")
			g.want(5 * minute) // The channel does not know that it was resolved.
			g.fire("A!:x=y", "B!:x=y")
			g.want(10 * minute)
			g.fire("A:x=y")
			g.want(minute, "26m30s quiet A: first notification")
		}},
		{"fires again during the interval", "", func(g *grouping) {
			g.fire("A")
			g.want(minute, "30s ops A: first notification")
			g.fire("A!")
			g.want(minute)
			g.fire("A")
			g.want(30 * minute)
		}},
		{"old alert", "", func(g *grouping) {
			g.store.Receive([]model.Alert{{Labels: model.LabelSet{"alertname": "A"}, StartsAt: time.Now().Add(-31 * second)}}, time.Hour)
			g.want(0, "0s ops A: first notification")
		}},
		{"group by all", "  routes: [{group_by: ['...']}]", func(g *grouping) {
			g.fire("A:x=1", "B:x=1")
			g.want(minute, "30s ops A: first notification", "30s ops B: first notification")
		}},
		{"continue", "  routes: [{matchers: [x=y], receiver: quiet, continue: true, group_wait: 1s}, {matchers: [x=y], receiver: none}, {receiver: two}]", func(g *grouping) {
			g.fire("A:x=y")
			g.want(minute, "1s quiet A: first notification")
			if n := g.dispatcher.Count(); n != 2 {
				g.t.Errorf("%d groups", n)
			}
		}},
		{"failure of a channel", "  routes: [{receiver: two}]", func(g *grouping) {
			g.extra = func(n dispatch.Notification) string { return n.Channel.String() }
			g.send = func(_ context.Context, n dispatch.Notification) error {
				if n.Channel.String() == "webhook[1]" {
					return errors.New("refused")
				}
				return nil
			}
			g.fire("A", "B")
			g.want(minute, "30s two A,B: first notification slack[0]", "30s two A,B: first notification webhook[0]", "30s two A,B: first notification webhook[1]")
			g.fire("A!")
			g.want(5*minute, "5m30s two A!,B: some alerts resolved webhook[0]", "5m30s two A!,B: first notification webhook[1]")
			g.mu.Lock()
			g.send = nil
			g.mu.Unlock()
			g.want(5*minute, "10m30s two A!,B: first notification webhook[1]")
			g.want(5 * minute)
			if text := g.logs.String(); strings.Count(text, "notification failed") != 2 || !strings.Contains(text, "channel=webhook[1]") {
				g.t.Errorf("logs: %s", text)
			}
		}},
		{"slow channel", "", func(g *grouping) {
			g.send = func(ctx context.Context, _ dispatch.Notification) error {
				<-ctx.Done()
				return ctx.Err()
			}
			g.fire("A")
			g.want(5*minute, "30s ops A: first notification")
			g.want(minute, "5m30s ops A: first notification")
		}},
		{"slow channel and short interval", "  routes: [{group_interval: 1s}]", func(g *grouping) {
			g.send = func(ctx context.Context, _ dispatch.Notification) error {
				select {
				case <-time.After(9 * second):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			g.fire("A")
			g.want(minute, "30s ops A: first notification")
		}},
		{"fires again during the notification", "", func(g *grouping) {
			g.fire("A")
			g.want(minute, "30s ops A: first notification")
			g.send = func(context.Context, dispatch.Notification) error {
				time.Sleep(minute)
				return nil
			}
			g.fire("A!")
			g.want(4*minute+31*second, "5m30s ops A!: all alerts resolved")
			g.fire("A")
			g.want(5*minute, "10m30s ops A: first notification")
		}},
		{"muted", "  routes: [{matchers: [x=y], mute_time_intervals: [night]}]", func(g *grouping) {
			g.fire("A:x=y", "Gone:x=y", "B")
			g.want(minute, "30s ops B: first notification")
			g.fire("Gone!:x=y")
			g.want(58*minute + 59*second)
			g.want(minute, "1h0m30s ops A: first notification", "1h0m30s ops B: repeat interval elapsed")
		}},
		{"active", "  routes: [{active_time_intervals: [night, later], repeat_interval: 10m}]", func(g *grouping) {
			g.fire("A")
			g.want(12*minute, "30s ops A: first notification", "10m30s ops A: repeat interval elapsed")
			g.want(38*minute, "20m30s ops A: repeat interval elapsed", "30m30s ops A: repeat interval elapsed", "40m30s ops A: repeat interval elapsed")
			g.want(11*minute, "50m30s ops A: repeat interval elapsed")
			g.want(58 * minute)
			// Alertmanager forgets a notification after twice the repeat interval.
			g.want(2*minute, "2h0m30s ops A: first notification")
		}},
		{"route labels", "  labels: {who: 'team {{ .CommonLabels.team }}', both: '{{ routeLabels \"who\" }}/{{ .Status }}', bad: '{{ index .Alerts 9 }}'}", func(g *grouping) {
			g.extra = func(n dispatch.Notification) string {
				return n.RouteLabels.String() + n.GroupLabels.String() + n.GroupKey
			}
			g.fire("A:team=db")
			g.want(minute, `30s ops A: first notification {both="team db/firing", who="team db"}{team="db"}{}:{team="db"}`)
			if text := g.logs.String(); !strings.Contains(text, "label=bad") {
				g.t.Errorf("logs: %s", text)
			}
		}},
		{"key of a group", "  routes: [{matchers: [x=y], routes: [{matchers: ['a!=b', 'c=~\"d|e\"']}]}]", func(g *grouping) {
			g.extra = func(n dispatch.Notification) string { return n.GroupKey }
			g.fire("A:x=y,c=d,team=db")
			g.want(minute, `30s ops A: first notification {}/{x="y"}/{a!="b",c=~"d|e"}:{team="db"}`)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGrouping(t, routing(tt.route))
				tt.run(g)
			})
		})
	}
}

func TestDispatchUpdate(t *testing.T) {
	const second, minute = time.Second, time.Minute
	update := func(g *grouping, route string) {
		g.t.Helper()
		g.dispatcher.Update(parseRouting(g.t, routing(route)), g.record)
	}
	for name, run := range map[string]func(g *grouping){
		"known": func(g *grouping) {
			g.fire("A")
			g.want(minute, "30s ops A: first notification")
			update(g, "")
			g.want(5 * minute)
			g.want(55*minute, "1h1m0s ops A: repeat interval elapsed")
		},
		"resolved before the reload": func(g *grouping) {
			g.fire("A", "B")
			g.want(minute, "30s ops A,B: first notification")
			g.fire("A!")
			g.want(second)
			update(g, "")
			g.want(second, "1m1s ops A!,B: some alerts resolved")
			g.fire("B!")
			update(g, "")
			g.want(second, "1m2s ops B!: all alerts resolved")
			g.want(second)
			if n := g.dispatcher.Count(); n != 0 {
				g.t.Errorf("%d groups", n)
			}
		},
		"still waiting": func(g *grouping) {
			g.fire("A")
			g.want(10 * second)
			update(g, "")
			g.want(29 * second)
			g.want(second, "40s ops A: first notification")
		},
		"old and new alerts": func(g *grouping) {
			g.fire("A:x=y")
			g.want(minute, "30s ops A: first notification")
			g.fire("B:x=y")
			// The group does not wait, as one of its alerts is old.
			update(g, "  routes: [{matchers: [x=y], receiver: quiet}]")
			g.want(second, "1m0s quiet A,B: first notification")
		},
		"other routes": func(g *grouping) {
			g.fire("A", "B:x=y")
			g.want(minute, "30s ops A,B: first notification")
			update(g, "  routes: [{matchers: [x=y], receiver: quiet}]")
			g.want(second, "1m0s quiet B: first notification")
		},
		"during a notification": func(g *grouping) {
			active, most := 0, 0
			g.send = func(ctx context.Context, _ dispatch.Notification) error {
				g.mu.Lock()
				active++
				most = max(most, active)
				g.mu.Unlock()
				<-ctx.Done()
				time.Sleep(second) // It is slow to stop.
				g.mu.Lock()
				active--
				g.mu.Unlock()
				return ctx.Err()
			}
			g.fire("A")
			g.want(minute, "30s ops A: first notification")
			update(g, "")
			update(g, "")
			g.want(500 * time.Millisecond)
			g.want(second, "1m1s ops A: first notification")
			g.dispatcher.Close()
			g.mu.Lock()
			defer g.mu.Unlock()
			if active != 0 || most != 1 {
				g.t.Errorf("%d notifications after the end, %d at the same time", active, most)
			}
			if text := g.logs.String(); text != "" {
				g.t.Errorf("a reload is logged as a failure: %s", text)
			}
		},
		"closed": func(g *grouping) {
			g.fire("A")
			g.dispatcher.Close()
			g.fire("B")
			update(g, "")
			g.want(time.Hour)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { run(newGrouping(t, routing(""))) })
		})
	}
}

func TestAlertGroupsAPI(t *testing.T) {
	r := startReceiver(t)
	r.write("am.yml", `
time_intervals: [{name: always, time_intervals: [{times: [{start_time: "00:00", end_time: "24:00"}]}]}]
route:
  receiver: all
  group_by: [team]
  labels: {who: "{{ .GroupLabels.team }}"}
  routes:
    - {matchers: [team=db], receiver: db, group_by: [alertname], continue: true, mute_time_intervals: [always]}
    - {matchers: [severity=page], receiver: pager}
receivers: [{name: all}, {name: db}, {name: pager, webhook_configs: [{url: "http://127.0.0.1:1"}]}]`)
	r.reload()
	if status, body := r.post(`[{"labels": {"alertname": "A", "team": "db", "severity": "page"}, "startsAt": "2026-01-01T00:00:00Z"},
		{"labels": {"alertname": "B", "team": "db"}}, {"labels": {"alertname": "C"}}, {"labels": {"alertname": "D"}, "startsAt": "2026-01-01T00:00:00Z", "endsAt": "2026-01-02T00:00:00Z"}]`); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	for query, want := range map[string]string{
		"":                            `all {} {who=} C(all) active []; pager {team=db} {who=db} A(db,pager) active []; db {alertname=A} {who=} A(db,pager) suppressed [always]; db {alertname=B} {who=} B(db) suppressed [always]`,
		"?muted=false":                `all {} {who=} C(all) active []; pager {team=db} {who=db} A(db,pager) active []`,
		"?receiver=p.*":               `pager {team=db} {who=db} A(pager) active []`,
		"?filter=alertname=B":         `db {alertname=B} {who=} B(db) suppressed [always]`,
		"?active=false":               ``,
		"?receiver_matchers=name=all": `all {} {who=} C(all) active []`,
	} {
		var groups []struct {
			Alerts []struct {
				Labels    model.LabelSet
				Receivers []struct{ Name string }
				Status    struct {
					State   string
					MutedBy []string
				}
			}
			Labels, RouteLabels model.LabelSet
			Receiver            struct{ Name string }
		}
		r.getJSON("/api/v2/alerts/groups"+query, &groups)
		var texts []string
		for _, g := range groups {
			text := fmt.Sprintf("%s %s %s", g.Receiver.Name, g.Labels, g.RouteLabels)
			for _, a := range g.Alerts {
				var names []string
				for _, receiver := range a.Receivers {
					names = append(names, receiver.Name)
				}
				text += fmt.Sprintf(" %s(%s) %s %v", a.Labels["alertname"], strings.Join(names, ","), a.Status.State, a.Status.MutedBy)
			}
			texts = append(texts, text)
		}
		if got := strings.ReplaceAll(strings.Join(texts, "; "), `"`, ""); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", query, got, want)
		}
	}
	if status, body := r.request("GET", "/api/v2/alerts/groups?muted=x"); status != 400 || !strings.Contains(body, "invalid muted") {
		t.Errorf("status %d: %s", status, body)
	}
	if !r.metric("bealerted_alert_groups 4") {
		t.Error("no metric of the groups")
	}
	waitFor(t, "notification", func() bool {
		return strings.Contains(r.logs.String(), `msg="notification not sent, only logged" receiver=pager channel=webhook[0] group="{}/{severity=\"page\"}:{team=\"db\"}" reason="first notification" firing=1 resolved=0`)
	})
}

// A group is only looked at after each group_interval: a short repeat_interval must not make
// it forget what was notified.
func TestDispatchShortRepeat(t *testing.T) {
	for _, repeat := range []string{"10s", "1m", "2m30s"} {
		t.Run(repeat, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newGrouping(t, strings.Replace(routing(""), "repeat_interval: 1h", "repeat_interval: "+repeat, 1))
				g.fire("A:team=db")
				g.want(6*time.Minute, "30s ops A: first notification", "5m30s ops A: repeat interval elapsed")
				// Even if a notification fails.
				g.mu.Lock()
				g.send = func(context.Context, dispatch.Notification) error { return errors.New("down") }
				g.mu.Unlock()
				g.want(5*time.Minute, "10m30s ops A: repeat interval elapsed")
				g.mu.Lock()
				g.send = nil
				g.mu.Unlock()
				g.fire("A!:team=db")
				g.want(time.Hour, "15m30s ops A!: all alerts resolved")
			})
		})
	}
}

// Many notifications at once must not each read all the others. Ten times more of them take about
// ten times longer, and took a hundred times: a ratio does not depend on the load of the machine.
func TestDispatchManyGroups(t *testing.T) {
	c := parseRouting(t, strings.NewReplacer("group_by: [team]", "group_by: ['...']", "group_wait: 30s", "group_wait: 0s").Replace(routing("")))
	notify := func(count int) time.Duration {
		d := dispatch.New(c, func(context.Context, dispatch.Notification) error { return nil }, func(*alert.Alert) bool { return false }, slog.New(slog.DiscardHandler))
		defer d.Close()
		now := time.Now()
		alerts := make([]*alert.Alert, count)
		for i := range alerts {
			alerts[i] = alert.New(model.Alert{Labels: model.LabelSet{"alertname": model.LabelValue(fmt.Sprint(i))}, StartsAt: now, EndsAt: now.Add(time.Hour)}, now, false)
		}
		start := time.Now()
		d.Add(alerts)
		for d.Changes() < uint64(count) { //nolint:gosec // It is positive.
			if time.Since(start) > 2*time.Minute {
				t.Fatalf("%d notifications in 2 minutes, want %d", d.Changes(), count)
			}
			time.Sleep(time.Millisecond)
		}
		return time.Since(start)
	}
	var tries []string
	for range 3 { // Another program may take the processor during one of them.
		few, many := notify(500), notify(5000)
		if many < 30*few {
			return
		}
		tries = append(tries, fmt.Sprintf("%s then %s", few, many))
	}
	t.Errorf("ten times more notifications take more than 30 times longer: %s", strings.Join(tries, ", "))
}

func BenchmarkDispatchGroups(b *testing.B) {
	c, err := alertmanager.Parse("am.yml", []byte("route: {receiver: ops, group_wait: 1h}\nreceivers: [{name: ops}]"))
	if err != nil {
		b.Fatal(err)
	}
	d := dispatch.New(c, nil, nil, slog.New(slog.DiscardHandler))
	b.Cleanup(d.Close)
	now := time.Now()
	for i := range 2000 {
		labels := model.LabelSet{"alertname": "Disk", "instance": model.LabelValue(fmt.Sprint(i))}
		d.Add([]*alert.Alert{alert.New(model.Alert{Labels: labels, StartsAt: now, EndsAt: now.Add(time.Hour)}, now, false)})
	}
	for b.Loop() {
		groups := d.Groups(func(string) bool { return true }, func(*alert.Alert) bool { return true })
		if len(groups) != 1 || len(groups[0].Alerts) != 2000 {
			b.Fatal("missing alerts")
		}
	}
}

func TestDispatchFilteredGroupLabels(t *testing.T) {
	g := newGrouping(t, routing("  labels: {total: '{{ len .Alerts }}'}"))
	g.fire("Disk:instance=z", "Disk:instance=a", "Disk:instance=m")
	groups := g.dispatcher.Groups(func(string) bool { return true }, func(a *alert.Alert) bool {
		return a.Labels["instance"] != "m"
	})
	if len(groups) != 1 || groups[0].RouteLabels["total"] != "3" {
		t.Fatalf("route labels must see all alerts: %v", groups)
	}
	if got := groups[0].Alerts; len(got) != 2 || got[0].Labels["instance"] != "a" || got[1].Labels["instance"] != "z" {
		t.Errorf("filtered alerts: %v", got)
	}
}
