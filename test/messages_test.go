package test

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/service"
)

func (r *running) message(body string) (int, string) {
	r.t.Helper()
	request, err := http.NewRequest(http.MethodPost, r.url+"/api/bealerted/v1/messages", strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	return r.do(request)
}

func TestMessages(t *testing.T) {
	server, refused := newChatServer(t), newChatServer(t, chatAnswer(403, "no"))
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", `route: {receiver: ops}
receivers:
  - name: ops
    webhook_configs: [{url: "`+server.URL+`/s3cret"}, {url: "`+refused.URL+`/s3cret", send_resolved: false}]
    pagerduty_configs: [{routing_key: a, url: "`+server.URL+`"}]
  - name: calls
    pagerduty_configs: [{routing_key: a, url: "`+server.URL+`"}]
  - name: nobody
`)
	startStored(t, r)
	if _, body := r.request("GET", "/api/bealerted/v1/receivers"); strings.TrimSpace(body) != `[{"name":"ops","channels":["webhook[0]","webhook[1]"]},{"name":"calls","channels":[]},{"name":"nobody","channels":[]}]` {
		t.Errorf("receivers = %s", body)
	}
	for _, tt := range []struct {
		body string
		code int
		want string
	}{
		{`{"receiver":"ops","title":" Slow\npayments ","text":"We work on {{ it }}\n<b>","url":"https://example.com/","details":{"incident":"12"}}`, 200,
			`[{"channel":"webhook[0]","sent":true,"unknown":false,"error":""},{"channel":"webhook[1]","sent":false,"unknown":false,"error":"HTTP status 403`},
		{`{"receiver":"ops","channels":["webhook[0]"],"title":"a","text":"b"}`, 200, `[{"channel":"webhook[0]","sent":true,"unknown":false,"error":""}]`},
		{`{"receiver":"ops","channels":["webhook[0]","pagerduty[0]"],"title":"a","text":"b"}`, 400, `has no channel \"pagerduty[0]\" for a message, it has: webhook[0], webhook[1]`},
		{`{"receiver":"x","title":"a","text":"b"}`, 400, `unknown receiver \"x\"`},
		{`{"receiver":"calls","title":"a","text":"b"}`, 400, "has no channel for a message"},
		{`{"receiver":"nobody","title":"a","text":"b"}`, 400, "has no channel for a message"},
		{`{"receiver":"ops","title":" ","text":"b"}`, 400, "needs a title and a text"},
		{`{"receiver":"ops","title":"a","text":"\n"}`, 400, "needs a title and a text"},
		{`{"receiver":"ops","title":"a","text":"b","url":"javascript:alert(1)"}`, 400, "invalid url"},
		{`{`, 400, "invalid message"},
		{`{"text":"` + strings.Repeat("x", 1<<20) + `"}`, 400, "too large"},
	} {
		if code, body := r.message(tt.body); code != tt.code || !strings.Contains(body, tt.want) || strings.Contains(body, "s3cret") {
			t.Errorf("%.90s: %d %s, want %d %s", tt.body, code, body, tt.code, tt.want)
		}
	}
	if all := server.all(); len(all) != 2 || strings.TrimSpace(all[0].raw) != `{"version":"1","type":"message","title":"Slow payments","text":"We work on {{ it }}\n\u003cb\u003e","url":"https://example.com/","details":{"incident":"12"}}` {
		t.Errorf("%d requests: %s", len(all), all[0].raw)
	}
	if n := len(refused.all()); n != 1 {
		t.Errorf("a refusal is tried %d times", n)
	}
	// A message is not an alert, nor a notification of the metrics.
	if _, body := r.request("GET", "/api/v2/alerts"); strings.TrimSpace(body) != "[]" {
		t.Errorf("alerts = %s", body)
	}
	if !r.metric(`bealerted_receiver_notifications_total{channel="webhook[0]",receiver="ops"} 0`) {
		t.Error("the messages are counted")
	}
	if logs := r.logs.String(); !strings.Contains(logs, "message sent") || !strings.Contains(logs, "message not sent") || strings.Contains(logs, "s3cret") {
		t.Errorf("logs = %s", logs)
	}

	// Another site cannot send a message, and a bealerted that only logs refuses it.
	request, err := http.NewRequest(http.MethodPost, r.url+"/api/bealerted/v1/messages", strings.NewReader(`{"receiver":"ops","title":"a","text":"b"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	if code, _ := r.do(request); code != http.StatusForbidden {
		t.Errorf("from another site: %d", code)
	}
	if code, body := startReceiver(t).message(`{"receiver":"team","title":"a","text":"b"}`); code != 409 {
		t.Errorf("only logged: %d %s", code, body)
	}
	m := newMetrics(t, nil)
	rules := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	if code, body := rules.message(`{}`); code != 409 {
		t.Errorf("only rules: %d %s", code, body)
	}
	if _, body := rules.request("GET", "/api/bealerted/v1/receivers"); strings.TrimSpace(body) != "[]" {
		t.Errorf("only rules: %s", body)
	}
}

// Some people have an e-mail and others do not: it is sent, with the reason.
func TestMessagePartial(t *testing.T) {
	server := newChatServer(t, chatAnswer(200, "{}"), chatAnswer(400, `{"message": "no such number"}`))
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", "route: {receiver: ops}\nreceivers: [{name: ops, sms_configs: [{twilio: {account_sid: a, auth_token: b, from: c}, to: '+1, +2', "+server.viaProxy(t)+"}]}]\n")
	startStored(t, r, func(o *service.Options) { o.Alertmanager = filepath.Join(r.dir, "am.yml") })
	code, body := r.message(`{"receiver":"ops","title":"a","text":"b"}`)
	if code != 200 || !strings.Contains(body, `"sent":true,"unknown":false,"error":"`) || !strings.Contains(body, "no such number") || len(server.all()) != 2 {
		t.Errorf("%d: %s, %d requests", code, body, len(server.all()))
	}
}

// Like TestMessagePartial, with OVHcloud.
func TestMessagePartialOVH(t *testing.T) {
	s := newChatServer(t, chatAnswer(200, `{"validReceivers": ["+1"], "invalidReceivers": ["+2"]}`))
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", "route: {receiver: ops}\nreceivers: [{name: ops, sms_configs: [{ovh: {service_name: a, application_key: b, application_secret: c, consumer_key: d}, to: '+1, +2', "+s.viaProxy(t)+"}]}]\n")
	startStored(t, r, func(o *service.Options) { o.Alertmanager = filepath.Join(r.dir, "am.yml") })
	if code, body := r.message(`{"receiver":"ops","title":"a","text":"b"}`); !strings.Contains(body, `"sent":true,"unknown":false,"error":"refused by OVHcloud: some phone numbers are not valid (1)`) {
		t.Errorf("%d: %s", code, body)
	}
}

// Nobody must receive a message twice: it is only sent again if it certainly did not arrive.
func TestMessageOnce(t *testing.T) {
	lost := func(http.ResponseWriter) { panic(http.ErrAbortHandler) }
	ok, busy := chatAnswer(200, "{}"), chatAnswer(503, "busy")
	const sms = "sms_configs: [{twilio: {account_sid: a, auth_token: b, from: c}, to: '%s', PROXY}]"
	for name, tt := range map[string]struct {
		answers  []func(http.ResponseWriter)
		config   string
		requests int
		want     []string
	}{
		"gotify priority":    {nil, "gotify_configs: [{url: URL, token: t, priority: '{{ .CommonLabels.priority }}'}]", 1, []string{`"sent":true`}},
		"ntfy priority":      {nil, "ntfy_configs: [{url: URL, topic: x, priority: '{{ .CommonLabels.priority }}'}]", 1, []string{`"sent":true`}},
		"lost":               {[]func(http.ResponseWriter){lost, ok}, "webhook_configs: [{url: URL}]", 1, []string{`"sent":false,"unknown":true`, "EOF (attempts: 1)"}},
		"behind a proxy":     {[]func(http.ResponseWriter){chatAnswer(502, "x"), ok}, "webhook_configs: [{url: URL}]", 1, []string{`"sent":false,"unknown":true`, "502"}},
		"busy":               {[]func(http.ResponseWriter){busy, ok}, "webhook_configs: [{url: URL}]", 2, []string{`"sent":true,"unknown":false,"error":""`}},
		"busy, then lost":    {[]func(http.ResponseWriter){busy, lost, ok}, "webhook_configs: [{url: URL}]", 2, []string{`"sent":false,"unknown":true`, "EOF (attempts: 2)"}},
		"refused":            {[]func(http.ResponseWriter){chatAnswer(400, "x")}, "webhook_configs: [{url: URL}]", 1, []string{`"sent":false,"unknown":false`}},
		"broken Telegram":    {[]func(http.ResponseWriter){chatAnswer(500, `{"ok":false,"error_code":500,"description":"Internal Server Error"}`), ok}, "telegram_configs: [{api_url: URL, bot_token: t, chat_id: 1}]", 1, []string{`"sent":false,"unknown":true`, "Internal Server Error"}},
		"broken Slack":       {[]func(http.ResponseWriter){chatAnswer(200, `{"ok":false,"error":"internal_error"}`, "Content-Type", "application/json"), ok}, "slack_configs: [{api_url: URL, channel: c}]", 1, []string{`"sent":false,"unknown":true`, "internal_error"}},
		"invalid":            {nil, "sms_configs: [{twilio: {account_sid: a, auth_token: b, from: c}, to: '{{ .CommonLabels.x }}', PROXY}]", 0, []string{`"sent":false,"unknown":false`, "no recipient"}},
		"one of two":         {[]func(http.ResponseWriter){ok, lost, ok}, fmt.Sprintf(sms, "+1, +2"), 2, []string{`"sent":true,"unknown":false,"error":"EOF`}},
		"two lost":           {[]func(http.ResponseWriter){lost, lost, ok}, fmt.Sprintf(sms, "+1, +2"), 2, []string{`"sent":false,"unknown":true`}},
		"one lost, one busy": {[]func(http.ResponseWriter){lost, busy, ok, ok}, fmt.Sprintf(sms, "+1, +2"), 3, []string{`"sent":true,"unknown":false,"error":"EOF`}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newChatServer(t, tt.answers...)
			r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
			config := strings.NewReplacer("URL", `"`+server.URL+`"`, "PROXY", server.viaProxy(t)).Replace(tt.config)
			r.write("am.yml", "route: {receiver: ops}\nreceivers: [{name: ops, "+config+"}]\n")
			startStored(t, r)
			code, body := r.message(`{"receiver":"ops","title":"a","text":"b"}`)
			for _, want := range tt.want {
				if code != 200 || !strings.Contains(body, want) {
					t.Errorf("%d %s, want %s", code, body, want)
				}
			}
			if n := len(server.all()); n != tt.requests {
				t.Errorf("%d requests, want %d", n, tt.requests)
			}
		})
	}
	t.Run("never reached", func(t *testing.T) {
		t.Parallel()
		r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
		r.write("am.yml", `{route: {receiver: ops}, receivers: [{name: ops, webhook_configs: [{url: "http://127.0.0.1:1", timeout: 1s}]}]}`)
		startStored(t, r)
		ctx, cancel := context.WithTimeout(t.Context(), 28*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url+"/api/bealerted/v1/messages", strings.NewReader(`{"receiver":"ops","title":"a","text":"b"}`))
		if err != nil {
			t.Fatal(err)
		}
		if code, body := r.do(request); code != 200 || !strings.Contains(body, `"sent":false,"unknown":false`) || strings.Contains(body, "attempts: 1)") {
			t.Errorf("%d %s", code, body)
		}
	})
}

// A channel without a place for the address has it after the text.
func TestMessageURL(t *testing.T) {
	server := newChatServer(t)
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", `route: {receiver: ops}
receivers: [{name: ops, discord_configs: [{webhook_url: "`+server.URL+`"}], slack_configs: [{api_url: "`+server.URL+`", channel: a}]}]
`)
	startStored(t, r)
	for channel, want := range map[string]string{"discord[0]": `"b\n\nhttps://example.com/"`, "slack[0]": `"title_link":"https://example.com/"`} {
		if code, body := r.message(`{"receiver":"ops","channels":["` + channel + `"],"title":"a","text":"b","url":"https://example.com/"}`); code != 200 {
			t.Fatal(body)
		}
		if raw := server.all()[len(server.all())-1].raw; !strings.Contains(raw, want) || strings.Count(raw, "https://example.com/") != 1 {
			t.Errorf("%s: %s", channel, raw)
		}
	}
}

// An answer of a proxy, in JSON, in front of the API of Telegram.
func TestTelegramBehindProxy(t *testing.T) {
	s := newChatServer(t, chatAnswer(502, `{"message": "upstream timed out"}`), chatAnswer(200, `{"ok": true}`))
	n := newChatNotifier(t, "telegram_configs: [{api_url: '"+s.URL+"', bot_token: t, chat_id: 1}]")
	_, err := n.set.SendText(t.Context(), "ops", n.notification.Channel, channels.Text{Title: "a", Text: "b"})
	if len(s.all()) != 1 || !channels.MaybeSent(err) {
		t.Errorf("%d requests, %v\n%s", len(s.all()), err, n.logs)
	}
}
