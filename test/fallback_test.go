package test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/service"
)

const fallbackRouting = `
receivers:
  - {name: ops, fallback: spare, webhook_configs: [{url: "http://a"}]}
  - {name: spare, fallback: last, webhook_configs: [{url: "http://b"}]}
  - {name: last, webhook_configs: [{url: "http://c", send_resolved: false}]}
route: {receiver: ops, group_by: [team], group_wait: 30s, group_interval: 5m, repeat_interval: 1h}
`

func TestFallbackConfig(t *testing.T) {
	for name, tt := range map[string]struct{ receivers, want string }{
		"unknown":    {`[{name: ops, fallback: x, webhook_configs: [{url: "http://a"}]}]`, `unknown fallback receiver "x"`},
		"itself":     {`[{name: ops, fallback: ops, webhook_configs: [{url: "http://a"}]}]`, `the fallback receivers make a loop: ops, then ops`},
		"loop":       {`[{name: ops, fallback: b, webhook_configs: [{url: "http://a"}]}, {name: b, fallback: ops, webhook_configs: [{url: "http://a"}]}]`, `the fallback receivers make a loop: b, then ops, then b`},
		"no channel": {`[{name: ops, fallback: b, webhook_configs: [{url: "http://a"}]}, {name: b}]`, `the fallback receiver "b" has no channel`},
		"useless":    {`[{name: ops, fallback: b}, {name: b, webhook_configs: [{url: "http://a"}]}]`, `a receiver without channel cannot fail`},
		// The loop is after this receiver: only its own members are reported.
		"loop further": {`[{name: ops, fallback: b, webhook_configs: [{url: "http://a"}]}, {name: b, fallback: b, webhook_configs: [{url: "http://a"}]}]`, `receiver "b": the fallback receivers make a loop: b, then b`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := alertmanager.Parse("am.yml", []byte("route: {receiver: ops}\nreceivers: "+tt.receivers))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
			if name == "loop further" && strings.Contains(fmt.Sprint(err), `receiver "ops"`) {
				t.Errorf("reported twice: %v", err)
			}
		})
	}
	var names []string
	for _, r := range parseRouting(t, fallbackRouting).Fallbacks("ops") {
		names = append(names, r.Name)
	}
	if !slices.Equal(names, []string{"ops", "spare", "last"}) {
		t.Errorf("fallbacks: %v", names)
	}
}

// The receivers of the configuration may use one of the file of an Alertmanager, and the reverse.
func TestFallbackTwoFiles(t *testing.T) {
	dir := t.TempDir()
	am := writeRules(t, dir, "am.yml", "route: {receiver: ops}\nreceivers: [{name: ops, fallback: b, webhook_configs: [{url: 'http://a'}]}, {name: c, webhook_configs: [{url: 'http://a'}]}]")
	own := writeRules(t, dir, "bealerted.yml", "receivers: [{name: b, fallback: c, webhook_configs: [{url: 'http://a'}]}]")
	if _, text, problem := baTool("route", "--config", own, "--alertmanager-config", am, "A"); !strings.Contains(text, "If a channel fails: b, then c") {
		t.Errorf("got:\n%s%s", text, problem)
	}
}

func TestFallback(t *testing.T) {
	const second, minute = time.Second, time.Minute
	broken := func(names ...string) func(context.Context, dispatch.Notification) error {
		return func(_ context.Context, n dispatch.Notification) error {
			if slices.Contains(names, n.Receiver) {
				return errors.New("refused")
			}
			return nil
		}
	}
	set := func(g *grouping, send func(context.Context, dispatch.Notification) error) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.send = send
	}
	mute := func(g *grouping, names map[string]bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.muted = names
	}
	for name, run := range map[string]func(g *grouping){
		"not used": func(g *grouping) {
			g.fire("A")
			g.want(minute, "30s ops A: first notification")
			g.fire("A!")
			g.want(time.Hour, "5m30s ops A!: all alerts resolved")
		},
		"refused": func(g *grouping) {
			g.extra = func(n dispatch.Notification) string { return "for " + n.FallbackFor }
			g.send = broken("ops")
			g.fire("A")
			g.want(minute, "30s ops A: first notification for ", "30s spare A: first notification for ops")
			// The first one is tried again, but the fallback already has the notification.
			g.want(5*minute, "5m30s ops A: first notification for ")
			g.fire("B")
			g.want(5*minute, "10m30s ops A,B: first notification for ", "10m30s spare A,B: new alerts added for ops")
		},
		"all refused": func(g *grouping) {
			g.extra = func(n dispatch.Notification) string { return "for " + n.FallbackFor }
			g.send = broken("ops", "spare")
			g.fire("A")
			g.want(minute, "30s last A: first notification for ops", "30s ops A: first notification for ", "30s spare A: first notification for ops")
		},
		// The fallback knows the alert: it must know its end too, but nothing else.
		"works again": func(g *grouping) {
			g.send = broken("ops")
			g.fire("A")
			g.want(minute, "30s ops A: first notification", "30s spare A: first notification")
			set(g, nil)
			g.fire("B")
			g.want(5*minute, "5m30s ops A,B: first notification")
			g.fire("A!")
			g.want(5*minute, "10m30s ops A!,B: some alerts resolved", "10m30s spare A!: all alerts resolved")
			g.fire("B!")
			g.want(5*minute, "15m30s ops B!: all alerts resolved")
			g.want(5 * time.Hour)
		},
		// It is told once, when all the alerts that it knows are over.
		"works again, two alerts": func(g *grouping) {
			g.send = broken("ops")
			g.fire("A", "B")
			g.want(minute, "30s ops A,B: first notification", "30s spare A,B: first notification")
			set(g, nil)
			g.fire("C")
			g.want(5*minute, "5m30s ops A,B,C: first notification")
			g.fire("A!")
			g.want(5*minute, "10m30s ops A!,B,C: some alerts resolved")
			g.fire("B!")
			g.want(5*minute, "15m30s ops B!,C: some alerts resolved", "15m30s spare B!: all alerts resolved")
			g.want(2*time.Hour, "1h15m30s ops C: repeat interval elapsed", "2h15m30s ops C: repeat interval elapsed")
			// It fails again: the fallback knows nothing any more.
			set(g, broken("ops"))
			g.fire("D")
			g.want(5*minute, "2h20m30s ops C,D: new alerts added", "2h20m30s spare C,D: first notification")
		},
		// A muted alert is not over.
		"works again, muted": func(g *grouping) {
			g.send = broken("ops")
			g.fire("A")
			g.want(minute, "30s ops A: first notification", "30s spare A: first notification")
			set(g, nil)
			g.fire("B")
			g.want(5*minute, "5m30s ops A,B: first notification")
			mute(g, map[string]bool{"A": true})
			g.want(30 * minute)
			mute(g, nil)
			g.fire("A!")
			g.want(5*minute, "40m30s ops A!,B: some alerts resolved", "40m30s spare A!: all alerts resolved")
		},
		// Without being told again, a notification is forgotten after some hours.
		"works again for days": func(g *grouping) {
			g.send = broken("ops")
			g.fire("A")
			g.want(minute, "30s ops A: first notification", "30s spare A: first notification")
			set(g, nil)
			time.Sleep(72 * time.Hour)
			g.mu.Lock()
			g.sent = nil
			g.mu.Unlock()
			g.fire("A!")
			g.want(5*minute, "72h5m30s ops A!: all alerts resolved", "72h5m30s spare A!: all alerts resolved")
		},
		// The channel does not want the end of the alerts, but forgets them.
		"without the end": func(g *grouping) {
			g.send = broken("ops", "spare")
			g.fire("A")
			g.want(minute, "30s last A: first notification", "30s ops A: first notification", "30s spare A: first notification")
			set(g, nil)
			g.fire("A!")
			g.want(time.Hour)
			set(g, broken("ops", "spare"))
			g.fire("A")
			g.want(minute, "1h1m30s last A: first notification", "1h1m30s ops A: first notification", "1h1m30s spare A: first notification")
		},
		// The attempts of the first receiver go on for the whole interval, but not the wait.
		"slow": func(g *grouping) {
			g.send = func(ctx context.Context, n dispatch.Notification) error {
				if n.Receiver != "ops" {
					return nil
				}
				<-ctx.Done()
				return ctx.Err()
			}
			g.fire("A")
			g.want(minute+29*second, "30s ops A: first notification")
			g.want(second, "1m30s spare A: first notification")
			g.want(3 * minute)
		},
		"slow, then sent": func(g *grouping) {
			g.send = func(_ context.Context, n dispatch.Notification) error {
				if n.Receiver == "ops" {
					time.Sleep(2 * minute)
				}
				return nil
			}
			g.fire("A")
			g.want(4*minute, "1m30s spare A: first notification", "30s ops A: first notification")
			g.want(50 * minute)
		},
		// The reload is not a failure.
		"reload": func(g *grouping) {
			g.send = func(ctx context.Context, n dispatch.Notification) error {
				if n.Receiver == "ops" && ctx.Err() == nil && time.Since(g.start) < 40*second {
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}
			g.fire("A")
			g.want(40*second, "30s ops A: first notification")
			g.dispatcher.Update(parseRouting(g.t, fallbackRouting), g.record)
			g.want(5*minute, "40s ops A: first notification")
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { run(newGrouping(t, fallbackRouting)) })
		})
	}
}

// The instances of a cluster must not use the fallback twice.
func TestFallbackCluster(t *testing.T) {
	for name, slow := range map[string]bool{"refused": false, "slow": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first, second, apart := newGrouping(t, fallbackRouting), newGrouping(t, fallbackRouting), new(bool)
				first.dispatcher.Join(turns{0, first, []*grouping{second}, apart})
				second.dispatcher.Join(turns{1, second, []*grouping{first}, apart})
				var works bool
				for _, g := range []*grouping{first, second} {
					g.send = func(ctx context.Context, n dispatch.Notification) error {
						if n.Receiver != "ops" || works {
							return nil
						}
						if slow {
							<-ctx.Done()
						}
						return errors.New("no network")
					}
				}
				fire := func(alert string) {
					first.fire(alert)
					second.fire(alert)
				}
				fire("A")
				at := "30s"
				if slow {
					at = "1m30s"
				}
				first.want(4*time.Minute, "30s ops A: first notification", at+" spare A: first notification")
				second.want(0, "45s ops A: first notification")
				first.mu.Lock()
				second.mu.Lock()
				works = true
				second.mu.Unlock()
				first.mu.Unlock()
				time.Sleep(4 * time.Minute)
				first.want(0, "5m30s ops A: first notification")
				second.want(0)
				fire("A!")
				first.want(5*time.Minute, "10m30s ops A!: all alerts resolved", "10m30s spare A!: all alerts resolved")
				second.want(time.Hour)
			})
		})
	}
}

// Each type of channel tells that it is a fallback, even with the texts of the user.
func TestFallbackTexts(t *testing.T) {
	const mark = "[Fallback for {{db}} \"1\"] "
	s := newChatServer(t, chatAnswer(200, `{"ok": true, "success": true, "errcode": 0, "code": 0, "status": 0, "result": "success"}`, "Content-Type", "application/json"))
	proxy := s.viaProxy(t)
	for name, tt := range map[string]struct {
		settings string
		path     []any
		want     string
	}{
		"discord":          {"discord_configs: [{webhook_url: SERVER/, title: T}]", []any{"embeds", 0, "title"}, mark + "T"},
		"mattermost":       {"mattermost_configs: [{webhook_url: SERVER/, title: T}]", []any{"attachments", 0, "title"}, mark + "T"},
		"mattermost lists": {"mattermost_configs: [{webhook_url: SERVER/, text: T, attachments: [{title: x}]}]", []any{"text"}, mark + "T"},
		"msteams":          {"msteams_configs: [{webhook_url: SERVER/, title: T}]", []any{"title"}, mark + "T"},
		"opsgenie":         {"opsgenie_configs: [{api_url: SERVER/, api_key: k, message: T}]", []any{"message"}, mark + "T"},
		"pagerduty":        {"pagerduty_configs: [{url: SERVER/, routing_key: k, description: T}]", []any{"payload", "summary"}, mark + "T"},
		"pushover":         {"pushover_configs: [{user_key: u, token: t, title: T, PROXY}]", []any{"title"}, mark + "T"},
		"rocketchat":       {"rocketchat_configs: [{api_url: SERVER/, token: t, token_id: i, title: T}]", []any{"attachments", 0, "title"}, mark + "T"},
		"slack":            {"slack_configs: [{api_url: SERVER/, channel: c, title: T}]", []any{"attachments", 0, "title"}, mark + "T"},
		"telegram":         {"telegram_configs: [{api_url: SERVER, bot_token: t, chat_id: 1, message: T, parse_mode: ''}]", []any{"text"}, mark + "T"},
		"telegram html":    {"telegram_configs: [{api_url: SERVER, bot_token: t, chat_id: 1, message: <b>T</b>}]", []any{"text"}, "[Fallback for {{db}} &#34;1&#34;] <b>T</b>"},
		"telegram old":     {"telegram_configs: [{api_url: SERVER, bot_token: t, chat_id: 1, message: '*T*', parse_mode: Markdown}]", []any{"text"}, `\[Fallback for {{db}} "1"] *T*`},
		"telegram markup":  {"telegram_configs: [{api_url: SERVER, bot_token: t, chat_id: 1, message: '*T*', parse_mode: MarkdownV2}]", []any{"text"}, `\[Fallback for \{\{db\}\} "1"\] *T*`},
		"victorops":        {"victorops_configs: [{api_url: SERVER/, api_key: k, routing_key: r, state_message: T}]", []any{"state_message"}, mark + "T"},
		"webex":            {"webex_configs: [{api_url: SERVER/, room_id: r, message: T, http_config: {authorization: {credentials: x}}}]", []any{"markdown"}, mark + "T"},
		"webhook":          {"webhook_configs: [{url: SERVER/}]", []any{"routeLabels", "fallback_for"}, `{{db}} "1"`},
		"webhook payload":  {"webhook_configs: [{url: SERVER/, payload: {text: '{{ .RouteLabels.fallback_for }}'}}]", []any{"text"}, `{{db}} "1"`},
		"apprise":          {"apprise_configs: [{url: SERVER/, key: k, title: T}]", []any{"title"}, mark + "T"},
		"googlechat":       {"googlechat_configs: [{webhook_url: SERVER/, text: T}]", []any{"text"}, mark + "T"},
		"gotify":           {"gotify_configs: [{url: SERVER/, token: t, title: T}]", []any{"title"}, mark + "T"},
		"line":             {"line_configs: [{access_token: t, to: u, message: T, PROXY}]", []any{"messages", 0, "text"}, mark + "T"},
		"ntfy":             {"ntfy_configs: [{url: SERVER, topic: x, title: T}]", []any{"title"}, mark + "T"},
		"signal":           {"signal_configs: [{url: SERVER/, number: '+33600000000', to: '+33600000001', message: T}]", []any{"message"}, mark + "T"},
		"zulip":            {"zulip_configs: [{url: SERVER/, bot_email: b@x.y, api_key: k, channel: c, topic: t, message: T}]", []any{"content"}, mark + "T"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newChatNotifier(t, strings.NewReplacer("SERVER", s.URL, "PROXY", proxy).Replace(tt.settings))
			n.notification.FallbackFor = `{{db}} "1"`
			before := len(s.all())
			if err := n.send(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			requests := s.all()[before:]
			if len(requests) != 1 {
				t.Fatalf("%d requests", len(requests))
			}
			var got any = requests[0].body
			for _, step := range tt.path {
				switch step := step.(type) {
				case string:
					got, _ = got.(map[string]any)[step]
				case int:
					list, _ := got.([]any)
					if len(list) <= step {
						t.Fatalf("got %s", requests[0].raw)
					}
					got = list[step]
				}
			}
			if got != tt.want {
				t.Errorf("got %q, want %q in %s", got, tt.want, requests[0].raw)
			}
			// Without a failure, nothing changes.
			n.notification.FallbackFor = ""
			if err := n.send(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			if raw := s.all()[before+1].raw; strings.Contains(raw, "allback for") || strings.Contains(raw, "fallback_for") {
				t.Errorf("marked without a failure: %s", raw)
			}
			if status := n.set.Status()[0]; status.Sent != 2 {
				t.Errorf("sent: %d", status.Sent)
			}
		})
	}
}

// TestFallbackService uses a server that fails, with the whole program.
func TestFallbackService(t *testing.T) {
	down := newChatServer(t, chatAnswer(http.StatusBadRequest, ""))
	works := newChatServer(t, chatAnswer(200, "ok"))
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", `
receivers:
  - {name: ops, fallback: spare, webhook_configs: [{url: "`+down.URL+`"}]}
  - {name: spare, slack_configs: [{api_url: "`+works.URL+`", channel: x}]}
route: {receiver: ops, group_wait: 1ms}
`)
	s, err := service.New(service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), HistoryRetention: time.Hour}, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	if status, body := r.post(`[{"labels": {"alertname": "A"}}]`); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	waitFor(t, "notification of the fallback", func() bool { return len(works.all()) == 1 })
	if raw := works.all()[0].raw; !strings.Contains(raw, "[Fallback for ops] [FIRING:1]") {
		t.Errorf("message: %s", raw)
	}
	waitFor(t, "history", func() bool {
		_, body := r.request("GET", "/api/ui/v1/history")
		return strings.Contains(body, `"receivers":["spare"]`)
	})
	if _, body := r.request("GET", "/api/ui/v1/status"); !strings.Contains(body, `"name":"ops","fallback":"spare"`) {
		t.Errorf("status: %s", body)
	}
	if text := r.tool("route", "A"); !strings.Contains(text, "If a channel fails: spare\n") {
		t.Errorf("route: %s", text)
	}
}

// The mark of a fallback must be in every message.
func TestTelegramMarkOfLongMessage(t *testing.T) {
	s := newChatServer(t, chatAnswer(200, `{"ok": true}`))
	n := newChatNotifier(t, "telegram_configs: [{api_url: '"+s.URL+"', bot_token: t, chat_id: 1, message: '{{ printf \"%05000d\" 1 }}'}]")
	n.notification.FallbackFor = "db"
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if text := fmt.Sprint(s.all()[0].body["text"]); !strings.Contains(text, "[Fallback for db] [FIRING:") {
		t.Error(text)
	}
}
