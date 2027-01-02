package test

import (
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"

	"github.com/bealerted/bealerted/internal/dispatch"
)

// startsAgain is an instance that starts again with some alerts, while another one tells the end of A just
// before the silences of an alert are read for the nth time. It tells whether this time came.
func startsAgain(t *testing.T, g *grouping, config string, nth int32, known, news []dispatch.Sent, alerts []*alert.Alert, then func()) func() bool {
	g.t, g.start, g.logs = t, time.Now(), &safeBuffer{}
	var calls atomic.Int32
	g.dispatcher = dispatch.New(parseRouting(t, config), g.record, func(*alert.Alert) bool {
		if calls.Add(1) == nth {
			for i := range news {
				news[i].At = time.Now()
			}
			g.dispatcher.Merge(news)
			then()
		}
		return false
	}, slog.New(slog.NewTextHandler(g.logs, nil)))
	t.Cleanup(g.dispatcher.Close)
	apart := true
	g.dispatcher.Join(turns{0, g, nil, &apart})
	g.dispatcher.Merge(known)
	g.dispatcher.Resume(alerts, nil)
	return func() bool { return calls.Load() >= nth }
}

// received gives the alerts as a dispatcher has them.
func received(t *testing.T, names ...string) []*alert.Alert {
	g := newGrouping(t, routing(""))
	g.fire(names...)
	alerts, _ := g.dispatcher.Snapshot()
	g.dispatcher.Close()
	return alerts
}

func channelOf(n dispatch.Notification) string { return n.Channel.String() }

// An instance that starts again learns that an alert is over just after it read the alerts of the group: it
// does not notify that this alert fires, whatever the channel.
func TestClusterStaleAlerts(t *testing.T) {
	one := routing("")
	two := strings.Replace(one, `{name: ops, webhook_configs: [{url: "http://a"}]}`, `{name: ops, webhook_configs: [{url: "http://a"}, {url: "http://b"}]}`, 1)
	const first, second = "30s ops A: first notification webhook[0]", "30s ops A: first notification webhook[1]"
	for name, tt := range map[string]struct {
		config string
		alerts []string
		// nth is the alert, counted from the start, whose silences are read when the news arrive.
		nth int32
		// other tells that the other instance notified that B fires, on the first channel.
		other bool
		// known is how many channels notified A before.
		known int
		want  []string
	}{
		"nothing to notify":        {one, []string{"A"}, 2, false, 1, nil},
		"a new alert too":          {one, []string{"A", "B"}, 3, true, 1, nil},
		"before the decision":      {one, []string{"A"}, 1, false, 1, nil},
		"before the turn ends":     {one, []string{"A", "B"}, 2, true, 1, nil},
		"two channels":             {two, []string{"A"}, 2, false, 2, nil},
		"a channel without A":      {two, []string{"A"}, 2, false, 1, nil},
		"B for the second channel": {two, []string{"A", "B"}, 3, true, 2, []string{"5m30s ops B: new alerts added webhook[1]"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := newGrouping(t, tt.config)
				before.extra = channelOf
				before.fire("A")
				if tt.config == two {
					before.want(time.Minute, first, second)
				} else {
					before.want(time.Minute, first)
				}
				known, _ := before.dispatcher.Since(0)
				slices.SortFunc(known, func(a, b dispatch.Sent) int { return a.Index - b.Index })

				alerts := received(t, tt.alerts...)
				ended := known[0]
				ended.Firing = nil
				for _, a := range alerts {
					if tt.other && a.Labels["alertname"] == "B" {
						ended.Firing = append(ended.Firing, a.Fingerprint().String())
					}
				}
				g := &grouping{extra: channelOf}
				came := startsAgain(t, g, tt.config, tt.nth, known[:tt.known], []dispatch.Sent{ended}, alerts, func() {})
				g.want(50*time.Minute, tt.want...)
				if !came() {
					t.Error("the news never came")
				}
			})
		})
	}
}

// The same for the summaries of a limit, whenever the news come.
func TestClusterStaleSummary(t *testing.T) {
	config := strings.Replace(routing(""), `{name: ops, webhook_configs: [{url: "http://a"}]}`, `{name: ops, limit: {messages: 1, within: 1d, summary: 10m}, webhook_configs: [{url: "http://a"}]}`, 1)
	config = strings.Replace(config, "group_by: [team]", "group_by: [alertname]", 1)
	summaries := 0
	for nth, came := int32(1), true; came; nth++ {
		synctest.Test(t, func(t *testing.T) {
			before := newGrouping(t, config)
			before.fire("A")
			before.want(time.Minute, "30s ops A: first notification")
			known, _ := before.dispatcher.Since(0)
			news := slices.Clone(known)
			news[0].Firing = nil

			var late atomic.Bool
			g := &grouping{extra: func(dispatch.Notification) string {
				if late.Load() {
					return "late"
				}
				return ""
			}}
			// The message of B is the only one: the next one of A is in a summary.
			arrived := startsAgain(t, g, config, nth, known, news, received(t, "A", "B"), func() { late.Store(true) })
			time.Sleep(100 * time.Minute)
			synctest.Wait()
			g.mu.Lock()
			defer g.mu.Unlock()
			for _, text := range g.sent {
				if strings.Contains(text, "A") && strings.HasSuffix(text, "late") {
					t.Errorf("news %d: %s", nth, text)
				} else if strings.Contains(text, "A") {
					summaries++
				}
			}
			came = arrived()
		})
	}
	if summaries == 0 {
		t.Error("A was never in a summary")
	}
}
