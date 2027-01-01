package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
)

// limitRouting has a receiver with 3 messages in one hour, and one group for each name.
func limitRouting(more string) string {
	return `
receivers:
  - {name: ops, limit: {messages: 3, within: 1h}, webhook_configs: [{url: "http://a"}]}
  - {name: quiet, limit: {messages: 3, within: 1h}, webhook_configs: [{url: "http://a", send_resolved: false}]}
  - {name: backed, fallback: spare, limit: {messages: 3, within: 1h}, webhook_configs: [{url: "http://a"}]}
  - {name: spare, webhook_configs: [{url: "http://b"}]}
  - {name: two, limit: {messages: 1, within: 1h}, webhook_configs: [{url: "http://a"}, {url: "http://b"}]}
route: {receiver: ops, group_by: [alertname], group_wait: 0s, group_interval: 5m, repeat_interval: 24h` + more + "}\n"
}

func newLimitGrouping(t *testing.T, more string) *grouping {
	t.Helper()
	g := newGrouping(t, limitRouting(more))
	g.extra = func(n dispatch.Notification) string {
		if n.Summary == nil {
			return ""
		}
		return fmt.Sprintf("messages=%d resolved=%d missed=%d", n.Summary.Messages, n.Summary.Resolved, n.Summary.Missed)
	}
	return g
}

const (
	limitFirst    = "first notification "
	limitResolved = "all alerts resolved "
)

func TestLimit(t *testing.T) {
	const minute = time.Minute
	three := []string{"0s ops A: " + limitFirst, "0s ops B: " + limitFirst, "0s ops C: " + limitFirst}
	reach := func(g *grouping) {
		g.t.Helper()
		g.fire("A", "B", "C")
		g.want(time.Second, three...)
	}
	for name, tt := range map[string]struct {
		route string
		run   func(g *grouping)
	}{
		"below": {"", func(g *grouping) {
			reach(g)
			if l := g.dispatcher.Limits()[0]; l.Sent != 3 || !l.Reached() || l.Waiting != 0 {
				t.Errorf("limit = %+v", l)
			}
			g.want(3 * time.Hour)
			if l := g.dispatcher.Limits()[0]; l.Sent != 0 || l.Reached() {
				t.Errorf("limit = %+v", l)
			}
		}},
		"summary": {"", func(g *grouping) {
			reach(g)
			g.fire("D", "E:host=1", "E:host=2")
			g.want(30 * time.Second)
			if l := g.dispatcher.Limits()[0]; l.Sent != 3 || !l.Reached() || l.Waiting != 2 || time.Until(l.SummaryAt) != 30*time.Second {
				t.Errorf("limit = %+v", l)
			}
			g.want(30*time.Second, "1m1s ops D,E,E: limit of messages reached messages=2 resolved=0 missed=0")
			// They are notified: only a change is told, in the next summary.
			g.want(14 * minute)
			g.fire("D!", "F")
			g.want(20*minute, "16m1s ops F: limit of messages reached messages=1 resolved=0 missed=0", "31m1s ops : limit of messages reached messages=1 resolved=1 missed=0")
			// The limit counts the messages of the last hour.
			g.want(30 * minute)
			g.fire("E!:host=1", "E!:host=2", "F!")
			g.want(6*minute, "1h10m1s ops E!,E!: "+limitResolved, "1h10m1s ops F!: "+limitResolved)
			if strings.Count(g.logs.String(), "the limit of messages is reached") != 3 {
				t.Errorf("logs = %s", g.logs)
			}
		}},
		// The period ends before the next summary.
		"messages again": {"", func(g *grouping) {
			reach(g)
			g.want(50 * minute)
			g.fire("D")
			g.want(minute, "51m1s ops D: limit of messages reached messages=1 resolved=0 missed=0")
			g.want(minute)
			g.fire("E")
			g.want(20*minute, "1h2m1s ops E: "+limitFirst)
		}},
		"missed": {"", func(g *grouping) {
			reach(g)
			g.fire("D")
			g.want(2*minute, "1m1s ops D: limit of messages reached messages=1 resolved=0 missed=0")
			g.fire("E", "F")
			time.Sleep(time.Second)
			g.fire("E!")
			g.want(20*minute, "16m1s ops F: limit of messages reached messages=1 resolved=0 missed=1")
			g.fire("G")
			time.Sleep(time.Second)
			g.fire("G!")
			g.want(20*minute, "31m1s ops : limit of messages reached messages=0 resolved=0 missed=1")
			if l := g.dispatcher.Limits()[0]; l.Waiting != 0 {
				t.Errorf("limit = %+v", l)
			}
		}},
		"muted meanwhile": {"", func(g *grouping) {
			reach(g)
			g.fire("D")
			time.Sleep(time.Second)
			g.mu.Lock()
			g.muted = map[string]bool{"D": true}
			g.mu.Unlock()
			g.want(10 * minute)
			g.mu.Lock()
			g.muted = nil
			g.mu.Unlock()
			g.want(10*minute, "16m1s ops D: limit of messages reached messages=1 resolved=0 missed=0")
		}},
		"without ends": {", routes: [{receiver: quiet}]", func(g *grouping) {
			g.fire("A", "B", "C")
			g.want(time.Second, "0s quiet A: "+limitFirst, "0s quiet B: "+limitFirst, "0s quiet C: "+limitFirst)
			g.fire("A!", "B!", "D")
			g.want(10*minute, "1m1s quiet D: limit of messages reached messages=1 resolved=0 missed=0")
			g.fire("D!")
			g.want(time.Hour)
		}},
		// Each channel has its own limit.
		"two channels": {", routes: [{receiver: two}]", func(g *grouping) {
			g.fire("A")
			g.want(time.Second, "0s two A: "+limitFirst, "0s two A: "+limitFirst)
			g.fire("B")
			g.want(minute, "1m1s two B: limit of messages reached messages=1 resolved=0 missed=0", "1m1s two B: limit of messages reached messages=1 resolved=0 missed=0")
		}},
		"summary fails": {", routes: [{receiver: backed}]", func(g *grouping) {
			g.fire("A", "B", "C")
			g.want(time.Second, "0s backed A: "+limitFirst, "0s backed B: "+limitFirst, "0s backed C: "+limitFirst)
			broken := errors.New("broken")
			g.mu.Lock()
			g.send = func(_ context.Context, n dispatch.Notification) error {
				if n.Receiver == "backed" {
					return broken
				}
				return nil
			}
			g.mu.Unlock()
			g.fire("D")
			summary := "limit of messages reached messages=1 resolved=0 missed=0"
			g.want(3*minute, "1m1s backed D: "+summary, "2m1s backed D: "+summary, "3m1s backed D: "+summary)
			// The fallback has it at the next look at the group.
			g.want(3*minute, "4m1s backed D: "+summary, "5m1s backed D: "+summary, "5m1s spare D: "+limitFirst, "6m1s backed D: "+summary)
			g.mu.Lock()
			g.send = nil
			g.mu.Unlock()
			g.want(3*minute, "7m1s backed D: "+summary)
			g.fire("D!")
			g.want(20*minute, "10m1s spare D!: "+limitResolved, "22m1s backed : limit of messages reached messages=1 resolved=1 missed=0")
		}},
		// Each attempt lasts as long as possible: there is always one in progress.
		"server without answer": {", routes: [{receiver: backed}]", func(g *grouping) {
			g.fire("A", "B", "C")
			g.want(time.Second, "0s backed A: "+limitFirst, "0s backed B: "+limitFirst, "0s backed C: "+limitFirst)
			g.mu.Lock()
			g.send = func(ctx context.Context, n dispatch.Notification) error {
				if n.Receiver == "backed" {
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			g.mu.Unlock()
			g.fire("D")
			time.Sleep(12 * minute)
			g.mu.Lock()
			defer g.mu.Unlock()
			if all := strings.Join(g.sent, "\n"); strings.Count(all, "spare D: "+limitFirst) != 1 {
				g.t.Errorf("notifications:\n%s", all)
			}
			g.sent = nil
		}},
		// The fallback is not needed anymore.
		"reload that repairs": {", routes: [{receiver: backed}]", func(g *grouping) {
			g.fire("A", "B", "C")
			g.want(time.Second, "0s backed A: "+limitFirst, "0s backed B: "+limitFirst, "0s backed C: "+limitFirst)
			g.mu.Lock()
			g.send = func(_ context.Context, n dispatch.Notification) error {
				if n.Receiver == "backed" {
					return errors.New("broken")
				}
				return nil
			}
			g.mu.Unlock()
			g.fire("D")
			summary := "limit of messages reached messages=1 resolved=0 missed=0"
			g.want(2*minute, "1m1s backed D: "+summary, "2m1s backed D: "+summary)
			g.mu.Lock()
			g.send = nil
			g.mu.Unlock()
			g.dispatcher.Update(parseRouting(g.t, limitRouting(", routes: [{receiver: backed}]")), g.record)
			g.fire("E")
			g.want(2*minute, "3m1s backed D,E: limit of messages reached messages=2 resolved=0 missed=0")
		}},
		// What was missed is still told after a reload, and the messages still count.
		"reload": {"", func(g *grouping) {
			reach(g)
			g.fire("D")
			g.want(2*minute, "1m1s ops D: limit of messages reached messages=1 resolved=0 missed=0")
			g.fire("E", "F")
			time.Sleep(time.Second)
			g.fire("E!")
			time.Sleep(5 * minute)
			g.dispatcher.Update(parseRouting(g.t, limitRouting("")), g.record)
			g.want(20*minute, "16m1s ops F: limit of messages reached messages=1 resolved=0 missed=1")
		}},
		"reload just after an end": {"", func(g *grouping) {
			reach(g)
			g.fire("D")
			time.Sleep(10 * time.Second)
			g.fire("D!")
			time.Sleep(10 * time.Second)
			g.dispatcher.Update(parseRouting(g.t, limitRouting("")), g.record)
			g.want(20*minute, "1m21s ops : limit of messages reached messages=0 resolved=0 missed=1")
		}},
		"limit removed": {"", func(g *grouping) {
			reach(g)
			g.fire("D")
			time.Sleep(time.Second)
			g.dispatcher.Update(parseRouting(g.t, strings.ReplaceAll(limitRouting(""), "limit: {messages: 3, within: 1h}, ", "")), g.record)
			g.want(10*minute, "2s ops D: "+limitFirst)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := newLimitGrouping(t, tt.route)
				tt.run(g)
				g.dispatcher.Close()
			})
		})
	}
}

// Messages that fail do not count: nobody has them.
func TestLimitFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newLimitGrouping(t, "")
		g.send = func(context.Context, dispatch.Notification) error { return errors.New("broken") }
		g.fire("A", "B", "C")
		time.Sleep(time.Second)
		if l := g.dispatcher.Limits()[0]; l.Sent != 0 || l.Reached() {
			t.Errorf("limit = %+v", l)
		}
		g.dispatcher.Close()
	})
}

func TestLimitMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		here, there := newLimitGrouping(t, ""), newLimitGrouping(t, "")
		here.fire("A", "B")
		time.Sleep(time.Millisecond)
		there.fire("C")
		time.Sleep(time.Second)
		list, position := here.dispatcher.LimitsSince(0)
		if len(list) != 1 || len(list[0].Sent) != 2 || !there.dispatcher.MergeLimits(list) || there.dispatcher.MergeLimits(list) {
			t.Fatalf("limits = %+v", list)
		}
		if l := there.dispatcher.Limits()[0]; l.Sent != 3 || !l.Reached() {
			t.Errorf("limit = %+v", l)
		}
		if list, _ := here.dispatcher.LimitsSince(position); len(list) != 0 {
			t.Errorf("nothing changed, but %+v", list)
		}
		// Old messages are not new ones.
		time.Sleep(time.Hour)
		if there.dispatcher.MergeLimits(list) || there.dispatcher.Limits()[0].Sent != 0 {
			t.Error("old messages count")
		}
		// Neither do those of a clock that was a day in advance: they would hold all the others.
		for i := range list {
			list[i].SummarizedAt, list[i].ExpiresAt = time.Now().Add(24*time.Hour), time.Now().Add(25*time.Hour)
			for k := range list[i].Sent {
				list[i].Sent[k] = time.Now().Add(24 * time.Hour)
			}
		}
		if there.dispatcher.MergeLimits(list) || there.dispatcher.Limits()[0].Sent != 0 {
			t.Error("messages of the future count")
		}
		here.dispatcher.Close()
		there.dispatcher.Close()
	})
}

func TestLimitConfig(t *testing.T) {
	for limit, want := range map[string]string{
		"{messages: 20, within: 1h}":              "20 1h0m0s 15m0s",
		"{messages: 1, within: 5m}":               "1 5m0s 5m0s",
		"{messages: 20, within: 1d, summary: 2h}": "20 24h0m0s 2h0m0s",
		"":                                       "none",
		"5":                                      "error: limit must be a mapping",
		"{}":                                     "error: messages is required in limit",
		"{messages: 20}":                         "error: within is required in limit",
		"{messages: 0, within: 1h}":              "error: messages must be from 1 to 1000",
		"{messages: 1001, within: 1h}":           "error: messages must be from 1 to 1000",
		"{messages: 2, within: 0s}":              "error: within must be at least 1s",
		"{messages: 2, within: 1h, summary: 0s}": "error: summary must be at least 1s",
		"{messages: 2, within: 1h, count: 1}":    `error: unknown field "count" in limit`,
		"{messages: 2, within: 1h}, pagerduty_configs: [{routing_key: k}]": "error: pagerduty_configs opens an incident",
	} {
		c, err := alertmanager.Parse("am.yml", []byte("route: {receiver: ops}\nreceivers: [{name: ops, webhook_configs: [{url: 'http://a'}], limit: "+limit+"}]\n"))
		if message, isError := strings.CutPrefix(want, "error: "); isError {
			if err == nil || !strings.Contains(err.Error(), message) {
				t.Errorf("%q: error %v, want %q", limit, err, message)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", limit, err)
			continue
		}
		got := "none"
		if l := c.Receivers[0].Limit; l != nil {
			got = fmt.Sprintf("%d %s %s", l.Messages, l.Within, l.Summary)
		}
		if got != want {
			t.Errorf("%q: %s, want %s", limit, got, want)
		}
	}
}

// The text of a summary, on every kind of channel, even with the texts of the user.
func TestLimitTexts(t *testing.T) {
	s := newChatServer(t, chatAnswer(200, `{"ok": true, "success": true, "errcode": 0, "code": 0, "status": 0, "result": "success"}`, "Content-Type", "application/json"))
	proxy := s.viaProxy(t)
	const title = "[Limit reached] 8 alerts firing, 1 alert resolved"
	send := func(t *testing.T, settings string, change func(n *dispatch.Notification)) (string, map[string]any) {
		t.Helper()
		n := newChatNotifier(t, strings.NewReplacer("SERVER", s.URL, "PROXY", proxy).Replace(settings))
		n.notification.Alerts = nil
		for i, name := range []string{"{{ Evil }} <b>", "A", "A", "B", "C", "D", "E", "F"} {
			n.notification.Alerts = append(n.notification.Alerts, alert.New(model.Alert{Labels: model.LabelSet{"alertname": model.LabelValue(name), "i": model.LabelValue(fmt.Sprint(i))}}, time.Now(), false))
		}
		n.notification.Summary = &dispatch.Summary{Limit: alertmanager.Limit{Messages: 20, Within: time.Hour, Summary: 15 * time.Minute}, Messages: 9, Resolved: 1, Missed: 2}
		if change != nil {
			change(&n.notification)
		}
		before := len(s.all())
		if err := n.send(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		if status := n.set.Status()[0]; status.Sent != 1 {
			t.Errorf("sent: %d", status.Sent)
		}
		one := s.all()[before]
		text, _ := json.Marshal(one.body)
		return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(string(text)) + one.raw, one.body
	}
	for _, settings := range []string{
		"discord_configs: [{webhook_url: SERVER/, title: T}]",
		"mattermost_configs: [{webhook_url: SERVER/, title: T}]",
		"msteams_configs: [{webhook_url: SERVER/, title: T}]",
		"msteamsv2_configs: [{webhook_url: SERVER/, title: T}]",
		"pushover_configs: [{user_key: u, token: t, title: T, PROXY}]",
		"rocketchat_configs: [{api_url: SERVER/, token: t, token_id: i, title: T}]",
		"slack_configs: [{api_url: SERVER/, channel: c, title: T}]",
		"telegram_configs: [{api_url: SERVER, bot_token: t, chat_id: 1, message: <b>T</b>}]",
		"webex_configs: [{api_url: SERVER/, room_id: r, message: T, http_config: {authorization: {credentials: x}}}]",
		"webhook_configs: [{url: SERVER/}]",
		"googlechat_configs: [{webhook_url: SERVER/, text: T}]",
		"gotify_configs: [{url: SERVER/, token: t, title: T}]",
		"line_configs: [{access_token: t, to: u, message: T, PROXY}]",
		"ntfy_configs: [{url: SERVER, topic: x, title: T}]",
		"signal_configs: [{url: SERVER/, number: '+33600000000', to: '+33600000001', message: T}]",
		"zulip_configs: [{url: SERVER/, bot_email: b@x.y, api_key: k, channel: c, topic: t, message: T}]",
	} {
		t.Run(settings[:strings.Index(settings, "_")], func(t *testing.T) {
			text, _ := send(t, settings, nil)
			for _, want := range []string{title, "A (2), B (1), C (1), D (1), E (1), and 2 more", "2 alerts started and ended in the meantime.", "This replaces 9 messages.", "The limit is 20 messages in 1h. Next summary in 15m at the earliest.", "/#/alerts?receiver=ops"} {
				if !strings.Contains(text, want) {
					t.Errorf("%q is not in %s", want, text)
				}
			}
		})
	}
	_, body := send(t, "webhook_configs: [{url: SERVER/, payload: {a: T}}]", func(n *dispatch.Notification) {
		n.Alerts, n.FallbackFor, n.Summary.Resolved, n.Summary.Messages = nil, "db", 0, 0
	})
	if body["type"] != "summary" || body["title"] != "[Fallback for db] [Limit reached] 2 alerts started and ended" || body["missed"] != 2.0 || body["firing"] != 0.0 || strings.Contains(fmt.Sprint(body["text"]), "replaces") {
		t.Errorf("webhook = %v", body)
	}
}

// limited adds a limit to the receiver of storedRunning.
func (r *running) limited(limit string) {
	r.t.Helper()
	content, err := os.ReadFile(r.dir + "/am.yml")
	if err != nil {
		r.t.Fatal(err)
	}
	r.write("am.yml", strings.Replace(string(content), "{name: ops, ", "{name: ops, limit: "+limit+", ", 1))
}

// The labels choose the destination: nobody would read a summary without labels.
func TestLimitDestination(t *testing.T) {
	server := newChatServer(t)
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", `route: {receiver: ops, group_by: [alertname, team], group_wait: 0s, group_interval: 1s}
receivers:
  - name: ops
    limit: {messages: 1, within: 1h, summary: 1s}
    ntfy_configs: [{url: "`+server.URL+`", topic: "alerts-{{ .GroupLabels.team }}"}, {url: "`+server.URL+`", topic: all}]
`)
	startStored(t, r)
	r.post(`[{"labels":{"alertname":"A","team":"db"}},{"labels":{"alertname":"B","team":"web"}},{"labels":{"alertname":"C","team":"db"}}]`)
	topics := func() string {
		var all []string
		for _, one := range server.all() {
			if topic := fmt.Sprint(one.body["topic"]); topic != "all" {
				all = append(all, topic)
			}
		}
		slices.Sort(all)
		return strings.Join(all, " ")
	}
	waitForLong(t, "the three alerts", func() bool { return topics() == "alerts-db alerts-db alerts-web" })
	if logs := r.logs.String(); strings.Count(logs, "this channel has no limit of messages") != 1 || !strings.Contains(logs, "channel=ntfy[0]") {
		t.Errorf("logs: %s", logs)
	}
}

// A restart neither forgets what was sent nor what waits.
func TestLimitService(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	r.limited("{messages: 2, within: 1h, summary: 4s}")
	startStored(t, r)
	r.post(`[{"labels":{"alertname":"A"}},{"labels":{"alertname":"B"}}]`)
	waitFor(t, "two messages", func() bool { return strings.Count(r.logs.String(), "notification sent") == 2 })
	type answer struct {
		Receivers []struct {
			Channels []struct {
				Limit *struct {
					Messages, Sent, Waiting int
					Within, Summary         float64
					Reached                 bool
					SummaryAt               string
				}
			}
		}
	}
	r.post(`[{"labels":{"alertname":"C"}},{"labels":{"alertname":"D"}}]`)
	waitFor(t, "two waiting messages", func() bool {
		var a answer
		r.getJSON("/api/bealerted/v1/status", &a)
		l := a.Receivers[0].Channels[0].Limit
		return l != nil && l.Messages == 2 && l.Sent == 2 && l.Waiting == 2 && l.Within == 3600 && l.Summary == 4 && l.Reached && l.SummaryAt != ""
	})
	_, body := r.request("GET", "/metrics")
	for _, want := range []string{`bealerted_receiver_limit_reached{channel="webhook[0]",receiver="ops"} 1`, `bealerted_receiver_limit_waiting_messages{channel="webhook[0]",receiver="ops"} 2`} {
		if !strings.Contains(body, want) {
			t.Errorf("%s is missing", want)
		}
	}
	r.stop()
	if got := len(server.all()); got != 2 {
		t.Errorf("%d messages before the restart: %s", got, server.notified())
	}
	startStored(t, r)
	r.post(`[{"labels":{"alertname":"E"}}]`)
	waitForLong(t, "the summary", func() bool { return len(server.all()) == 3 })
	last := server.all()[2].body
	if last["type"] != "summary" || last["title"] != "[Limit reached] 3 alerts firing" {
		t.Errorf("summary = %v", last)
	}
	time.Sleep(1500 * time.Millisecond)
	if got := len(server.all()); got != 3 {
		t.Errorf("%d messages: %v", got, server.all()[3].body)
	}
}

// The instances count together, and only one sends the summary.
func TestLimitCluster(t *testing.T) {
	m := newMembers(t, 2, nil)
	for i, r := range m.list {
		r.stop()
		r.limited("{messages: 2, within: 1h, summary: 5s}")
		m.start(i)
	}
	m.connected(2)
	m.post(`[{"labels":{"alertname":"A"}},{"labels":{"alertname":"B"}}]`)
	waitFor(t, "two messages", func() bool { return len(m.server.all()) == 2 })
	m.post(`[{"labels":{"alertname":"C"}},{"labels":{"alertname":"D"}}]`)
	waitForLong(t, "the summary", func() bool { return len(m.server.all()) > 2 })
	time.Sleep(4 * memberTurn)
	if all := m.server.all(); len(all) != 3 || all[2].body["title"] != "[Limit reached] 2 alerts firing" {
		t.Errorf("%d messages, the last one: %v", len(all), all[len(all)-1].body)
	}
	// The other one goes on alone, with the same count.
	m.list[0].stop()
	m.list[1].post(`[{"labels":{"alertname":"E"}}]`)
	waitForLong(t, "another summary", func() bool { return len(m.server.all()) > 3 })
	if all := m.server.all(); len(all) != 4 || all[3].body["title"] != "[Limit reached] 1 alert firing" {
		t.Errorf("%d messages, the last one: %v", len(all), all[len(all)-1].body)
	}
}
