package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/service"
)

// chatServer records requests. The answers are used in order, and the last one again.
type chatServer struct {
	*httptest.Server
	mu       sync.Mutex
	answers  []func(w http.ResponseWriter)
	requests []chatRequest
}

type chatRequest struct {
	at     time.Time
	method string
	uri    string
	header http.Header
	body   map[string]any
	raw    string
}

func chatAnswer(status int, body string, headers ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		for i := 0; i < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func newChatServer(t *testing.T, answers ...func(w http.ResponseWriter)) *chatServer {
	t.Helper()
	s := &chatServer{answers: answers}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request := chatRequest{at: time.Now(), method: r.Method, uri: r.RequestURI, header: r.Header}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		request.raw = string(raw)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			err = r.ParseForm()
			request.body = map[string]any{}
			for name, values := range r.PostForm {
				request.body[name] = values[0]
			}
		} else if r.Method != http.MethodGet {
			err = json.NewDecoder(r.Body).Decode(&request.body)
		}
		if err != nil {
			t.Errorf("%s %s: %v", r.Method, r.RequestURI, err)
		}
		s.mu.Lock()
		s.requests = append(s.requests, request)
		reply := chatAnswer(200, "")
		if n := len(s.answers); n > 0 {
			reply = s.answers[min(len(s.requests), n)-1]
		}
		s.mu.Unlock()
		reply(w)
	}))
	t.Cleanup(s.Close)
	return s
}

// viaProxy returns HTTP settings with which any address in HTTPS leads to the server.
func (s *chatServer) viaProxy(t *testing.T) string {
	t.Helper()
	secure := httptest.NewTLSServer(s.Config.Handler)
	t.Cleanup(secure.Close)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("the request %s is not encrypted", r.Method)
			return
		}
		to, err := net.Dial("tcp", secure.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(http.StatusOK)
		from, read, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		go func() {
			_, _ = io.Copy(to, read) // The server may already have read the first byte.
			_ = to.Close()
		}()
		_, _ = io.Copy(from, to)
		_ = from.Close()
	}))
	t.Cleanup(proxy.Close)
	return "http_config: {proxy_url: '" + proxy.URL + "', tls_config: {insecure_skip_verify: true}}"
}

func (s *chatServer) all() []chatRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[:len(s.requests):len(s.requests)]
}

// chatNotifier has the channels of a receiver.
type chatNotifier struct {
	t    *testing.T
	set  *channels.Set
	logs *safeBuffer
	// notification is the one to send.
	notification dispatch.Notification
}

func newChatNotifier(t *testing.T, settings string, changes ...func(c *alertmanager.Config)) *chatNotifier {
	t.Helper()
	c := parseRouting(t, "route: {receiver: ops}\nreceivers:\n  - name: ops\n    "+strings.ReplaceAll(strings.TrimSpace(settings), "\n", "\n    "))
	for _, change := range changes {
		change(c)
	}
	n := &chatNotifier{t: t, logs: &safeBuffer{}}
	set, err := channels.New(c, channels.Options{
		ExternalURL: &url.URL{Scheme: "http", Host: "bealerted"}, Version: "1", Log: slog.New(slog.NewTextHandler(n.logs, nil)),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	n.set = set
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	newAlert := func(name string, end time.Time) *alert.Alert {
		return alert.New(model.Alert{
			Labels:      model.LabelSet{"alertname": model.LabelValue(name), "team": "db"},
			Annotations: model.LabelSet{"summary": "a <b> & é"}, StartsAt: at, EndsAt: end, GeneratorURL: "http://source",
		}, at, false)
	}
	n.notification = dispatch.Notification{
		Receiver: "ops", Channel: c.Receiver("ops").Channels()[0], GroupKey: `{}:{team="db"}`, GroupLabels: model.LabelSet{"team": "db"},
		RouteLabels: model.LabelSet{"who": "{{ me }}"}, Reason: dispatch.FirstNotification,
		Alerts: []*alert.Alert{newAlert("A", time.Time{}), newAlert("B", at.Add(time.Hour))}, Memory: map[string]string{},
	}
	return n
}

func (n *chatNotifier) send(timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return n.set.Send(ctx, n.notification)
}

// groupID is the SHA-256 sum of the group key, as in Alertmanager.
const groupID = "477ea16eb80f324f38a10610c2cc2e84879b3b11101f708e0f4ca7d7b11f28fb"

func TestChannels(t *testing.T) {
	const all = `{{ .Status }} {{ .Alerts | len }} {{ .CommonLabels.team }} {{ .CommonAnnotations.summary }} {{ .ExternalURL }} {{ .NotificationReason }}`
	const text = "firing 2 db a <b> & é http://bealerted first notification"
	dir := t.TempDir()
	secretFile := writeRules(t, dir, "secret", " from-file \n")
	chatFile := writeRules(t, dir, "chat", "-42\n")
	for name, tt := range map[string]struct {
		settings string
		answer   func(w http.ResponseWriter)
		uri      string
		headers  map[string]string
		body     string
	}{
		"discord": {
			"discord_configs: [{webhook_url: 'SERVER/hook?wait=true', content: hi, title: '{{ .GroupLabels.team }}', message: '" + all + "', username: me, avatar_url: 'http://a'}]",
			chatAnswer(204, ""), "/hook?wait=true", nil,
			`{"content": "hi", "username": "me", "avatar_url": "http://a", "embeds": [{"title": "db", "description": "` + text + `", "color": 10038562}]}`,
		},
		"msteams": {
			"msteams_configs: [{webhook_url: 'SERVER/hook', title: a, text: '" + all + "', summary: c}]", chatAnswer(200, "1"), "/hook", nil,
			`{"@context": "http://schema.org/extensions", "type": "MessageCard", "title": "a", "summary": "c", "text": "` + text + `", "themeColor": "8C1A1A"}`,
		},
		"msteamsv2": {
			"msteamsv2_configs: [{webhook_url: 'SERVER/hook', title: a, text: '" + all + "'}]", chatAnswer(202, ""), "/hook", nil,
			`{"type": "message", "attachments": [{"contentType": "application/vnd.microsoft.card.adaptive", "contentUrl": null, "content": {
				"$schema": "http://adaptivecards.io/schemas/adaptive-card.json", "type": "AdaptiveCard", "version": "1.2", "msteams": {"width": "full"},
				"body": [{"type": "TextBlock", "text": "a", "weight": "Bolder", "size": "Medium", "wrap": true, "style": "heading", "color": "Attention"},
					{"type": "TextBlock", "text": "` + text + `", "wrap": true}]}}]}`,
		},
		"rocketchat": {
			`rocketchat_configs:
  - api_url: SERVER/prefix
    token_id: me
    token_file: ` + secretFile + `
    channel: '#a'
    title: t
    title_link: http://l
    text: b
    message_text: m
    color: red
    emoji: ':x:'
    icon_url: http://i
    image_url: http://im
    thumb_url: http://th
    short_fields: true
    fields: [{title: f, value: '{{ .Status }}'}, {title: g, value: h, short: false}]
    actions: [{type: button, text: go, url: http://u, imageurl: http://b}]`,
			chatAnswer(200, `{"success": true}`), "/prefix/api/v1/chat.postMessage", map[string]string{"X-User-Id": "me", "X-Auth-Token": "from-file"},
			`{"channel": "#a", "text": "m", "emoji": ":x:", "avatar": "http://i", "attachments": [{"title": "t", "title_link": "http://l", "text": "b", "color": "red",
				"image_url": "http://im", "thumb_url": "http://th", "fields": [{"title": "f", "value": "firing", "short": true}, {"title": "g", "value": "h", "short": false}],
				"actions": [{"type": "button", "text": "go", "url": "http://u", "image_url": "http://b", "is_webview": false, "msg_in_chat_window": false}]}]}`,
		},
		"slack": {
			`slack_configs:
  - api_url: SERVER/hook
    channel: '#a'
    username: u
    title: t
    title_link: http://l
    text: ` + "'" + all + "'" + `
    pretext: p
    fallback: f
    footer: o
    callback_id: c
    color: '{{ .Status }}'
    icon_emoji: ':x:'
    message_text: m
    link_names: true
    fields: [{title: f, value: v}]
    actions: [{type: button, text: go, url: http://u}, {type: button, text: ok, name: n, value: v, confirm: {text: sure}}]`,
			chatAnswer(200, "ok", "Content-Type", "text/html"), "/hook", nil,
			`{"channel": "#a", "username": "u", "icon_emoji": ":x:", "link_names": true, "text": "m", "attachments": [{"title": "t", "title_link": "http://l", "text": "` + text + `",
				"pretext": "p", "fallback": "f", "footer": "o", "callback_id": "c", "color": "firing", "mrkdwn_in": ["fallback", "pretext", "text"], "fields": [{"title": "f", "value": "v", "short": false}],
				"actions": [{"type": "button", "text": "go", "url": "http://u"}, {"type": "button", "text": "ok", "name": "n", "value": "v", "confirm": {"text": "sure"}}]}]}`,
		},
		"telegram": {
			"telegram_configs: [{api_url: 'SERVER', bot_token: '12:ab', chat_id_file: " + chatFile + ", message_thread_id: 7, message: '<b>{{ .CommonAnnotations.summary }}</b>', disable_notifications: true}]",
			chatAnswer(200, `{"ok": true, "result": {}}`), "/bot12:ab/sendMessage", nil,
			`{"chat_id": -42, "message_thread_id": 7, "text": "<b>a &lt;b&gt; &amp; é</b>", "parse_mode": "HTML", "disable_web_page_preview": true, "disable_notification": true}`,
		},
		"telegram text": {
			"telegram_configs: [{api_url: 'SERVER', bot_token_file: " + secretFile + ", chat_id: 1, message: '{{ .CommonAnnotations.summary }}', parse_mode: ''}]",
			chatAnswer(200, `{"ok": true}`), "/botfrom-file/sendMessage", nil,
			`{"chat_id": 1, "text": "a <b> & é", "disable_web_page_preview": true, "disable_notification": false}`,
		},
		"webhook payload": {
			"webhook_configs: [{url: 'SERVER/{{ .GroupLabels.team }}', payload: {a: '" + all + "', n: '{{ len .Alerts }}', l: [x, {y: true}]}, http_config: {authorization: {credentials: s}}}]", chatAnswer(200, ""), "/db",
			map[string]string{"Authorization": "Bearer s", "User-Agent": "bealerted/1", "Content-Type": "application/json"},
			`{"a": "` + text + `", "n": 2, "l": ["x", {"y": true}]}`,
		},
		"webhook": {
			"webhook_configs: [{url: SERVER, max_alerts: 1}]", chatAnswer(200, ""), "/", nil,
			`{"version": "4", "groupKey": "{}:{team=\"db\"}", "truncatedAlerts": 1, "receiver": "ops", "status": "firing", "notification_reason": "first notification", "externalURL": "http://bealerted",
				"groupLabels": {"team": "db"}, "commonLabels": {"alertname": "A", "team": "db"}, "commonAnnotations": {"summary": "a <b> & é"}, "routeLabels": {"who": "{{ me }}"},
				"alerts": [{"status": "firing", "labels": {"alertname": "A", "team": "db"}, "annotations": {"summary": "a <b> & é"}, "startsAt": "2026-01-02T03:04:05Z", "endsAt": "0001-01-01T00:00:00Z",
					"generatorURL": "http://source", "fingerprint": "FINGERPRINT"}]}`,
		},
		"googlechat": {
			"googlechat_configs: [{webhook_url: 'SERVER/v1/spaces/a/messages?key=k&token=t%3D', text: '" + all + "', thread_key: '{{ .GroupLabels.team }}'}]", chatAnswer(200, "{}"),
			"/v1/spaces/a/messages?key=k&token=t%3D&messageReplyOption=REPLY_MESSAGE_FALLBACK_TO_NEW_THREAD", nil,
			`{"text": "` + text + `", "thread": {"threadKey": "db"}}`,
		},
		"googlechat without thread": {
			"googlechat_configs: [{webhook_url: 'SERVER/m?key=k', text: a}]", chatAnswer(200, "{}"), "/m?key=k", nil, `{"text": "a"}`,
		},
		"mattermost": {
			`mattermost_configs:
  - webhook_url: SERVER/hooks/a
    channel: ops
    username: me
    icon_url: http://i
    title: '{{ .GroupLabels.team }}'
    title_link: http://l
    text: ` + "'" + all + "'" + `
    fallback: f
    color: '#000'
    author_name: a
    footer: o
    fields: [{title: f, value: '{{ .Status }}', short: true}]
    props: {card: '{{ .Status }}'}
    priority: {priority: '{{ if .Alerts }}Urgent{{ end }}', requested_ack: true, persistent_notifications: true}`,
			chatAnswer(200, "ok"), "/hooks/a", nil,
			`{"channel": "ops", "username": "me", "icon_url": "http://i", "props": {"card": "firing"}, "priority": {"priority": "urgent", "requested_ack": true, "persistent_notifications": true},
				"attachments": [{"title": "db", "title_link": "http://l", "text": "` + text + `", "fallback": "f", "color": "#000", "author_name": "a", "footer": "o", "fields": [{"title": "f", "value": "firing", "short": true}]}]}`,
		},
		"mattermost attachments": {
			`mattermost_configs: [{webhook_url: SERVER, username: null, title: unused, text: t, priority: {priority: high, requested_ack: true},
  attachments: [{title: a, image_url: http://i, fields: [{title: f, value: v}]}, {text: '{{ .Status }}'}]}]`,
			chatAnswer(200, "ok"), "/", nil,
			`{"text": "t", "priority": {"priority": "standard"}, "attachments": [{"title": "a", "image_url": "http://i", "fields": [{"title": "f", "value": "v", "short": false}]}, {"text": "firing"}]}`,
		},
		"webex": {
			"webex_configs: [{api_url: 'SERVER/v1/messages', room_id: '{{ .GroupLabels.team }}', message: '" + all + "', http_config: {authorization: {credentials: s}}}]",
			chatAnswer(200, "{}"), "/v1/messages", map[string]string{"Authorization": "Bearer s"}, `{"roomId": "db", "markdown": "` + text + `"}`,
		},
		"pushover": {
			"pushover_configs: [{user_key: '{{ .GroupLabels.team }}', token_file: " + secretFile + ", title: t, message: '" + all + "', url: 'http://u', url_title: ut, device: d, sound: s, retry: 30s, expire: 2h, ttl: 1h, monospace: true, PROXY}]",
			chatAnswer(200, `{"status": 1}`), "/1/messages.json", map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			`{"user": "db", "token": "from-file", "title": "t", "message": "` + text + `", "url": "http://u", "url_title": "ut", "device": "d", "sound": "s", "priority": "2", "retry": "30", "expire": "7200", "ttl": "3600", "monospace": "1"}`,
		},
		"pushover html": {
			"pushover_configs: [{user_key: u, token: t, title: '', url: '', message: ' <b>{{ .CommonAnnotations.summary }}</b> ', html: true, PROXY}]",
			chatAnswer(200, `{"status": 1}`), "/1/messages.json", nil,
			`{"user": "u", "token": "t", "title": "", "message": "<b>a &lt;b&gt; &amp; é</b>", "url": "", "url_title": "", "device": "", "sound": "", "priority": "2", "retry": "60", "expire": "3600", "html": "1"}`,
		},
		"pushover empty": {
			"pushover_configs: [{user_key: u, token: t, title: a, url: '', message: ' ', priority: 0, PROXY}]",
			chatAnswer(200, `{"status": 1}`), "/1/messages.json", nil,
			`{"user": "u", "token": "t", "title": "a", "message": "(no details)", "url": "", "url_title": "", "device": "", "sound": "", "priority": "0", "retry": "60", "expire": "3600"}`,
		},
		"incidentio": {
			"incidentio_configs: [{url: 'SERVER/v2/alert_events/alertmanager/a', alert_source_token_file: " + secretFile + ", max_alerts: 1, metadata: {team: '{{ .GroupLabels.team }}'}}]",
			chatAnswer(202, "{}"), "/v2/alert_events/alertmanager/a", map[string]string{"Authorization": "Bearer from-file"},
			`{"version": "1", "groupKey": "{}:{team=\"db\"}", "truncatedAlerts": 1, "metadata": {"team": "db"}, "receiver": "ops", "status": "firing", "notification_reason": "first notification", "externalURL": "http://bealerted",
				"groupLabels": {"team": "db"}, "commonLabels": {"alertname": "A", "team": "db"}, "commonAnnotations": {"summary": "a <b> & é"}, "routeLabels": {"who": "{{ me }}"},
				"alerts": [{"status": "firing", "labels": {"alertname": "A", "team": "db"}, "annotations": {"summary": "a <b> & é"}, "startsAt": "2026-01-02T03:04:05Z", "endsAt": "0001-01-01T00:00:00Z",
					"generatorURL": "http://source", "fingerprint": "FINGERPRINT"}]}`,
		},
		"pagerduty": {
			`pagerduty_configs:
  - url: SERVER/v2/enqueue
    routing_key: '{{ .GroupLabels.team }}-key'
    client: me
    client_url: http://c
    description: ` + "'" + all + "'" + `
    severity: '{{ if .Alerts }}critical{{ end }}'
    class: c
    component: ''
    group: '{{ .GroupLabels.team }}'
    details: {firing: null, resolved: x, num_firing: '{{ len .Alerts.Firing }}', deep: {a: ['{{ .Status }}']}}
    images: [{src: http://i, alt: a}, {src: '{{ .CommonLabels.none }}'}]
    links: [{href: http://l, text: '{{ .Status }}'}, {text: none}]`,
			chatAnswer(202, "{}"), "/v2/enqueue", nil,
			`{"routing_key": "db-key", "event_action": "trigger", "dedup_key": "GROUP", "client": "me", "client_url": "http://c", "images": [{"src": "http://i", "alt": "a", "href": ""}], "links": [{"href": "http://l", "text": "firing"}],
				"payload": {"summary": "` + text + `", "source": "me", "severity": "critical", "class": "c", "group": "db",
					"custom_details": {"firing": null, "resolved": "x", "num_firing": 1, "num_resolved": 1, "deep": {"a": ["firing"]}}}}`,
		},
		"pagerduty version 1": {
			"pagerduty_configs: [{service_key_file: " + secretFile + ", routing_key: unused, client: me, client_url: u, description: d, details: {firing: a, resolved: b}, PROXY}]",
			chatAnswer(200, "{}"), "/generic/2010-04-15/create_event.json", nil,
			`{"service_key": "from-file", "event_type": "trigger", "incident_key": "GROUP", "description": "d", "client": "me", "client_url": "u", "details": {"firing": "a", "resolved": "b", "num_firing": 1, "num_resolved": 1}}`,
		},
		"opsgenie": {
			`opsgenie_configs:
  - api_url: SERVER/prefix?a=b
    api_key: '{{ .GroupLabels.team }}-key'
    message: ` + "'" + all + "'" + `
    description: d
    source: s
    details: {team: '{{ .Status }}', more: x}
    entity: e
    actions: a
    tags: ' a, {{ .Status }},,'
    note: n
    priority: P1
    responders: [{name: 'db, web', type: teams}, {username: u, type: User}, {id: '{{ .CommonLabels.none }}', type: team}, {id: i, type: '{{ if .Alerts }}schedule{{ end }}'}]`,
			chatAnswer(202, "{}"), "/prefix/v2/alerts?a=b", map[string]string{"Authorization": "GenieKey db-key"},
			`{"alias": "GROUP", "message": "` + text + `", "description": "d", "source": "s", "details": {"team": "firing", "more": "x"}, "entity": "e", "actions": ["a"], "tags": ["a", "firing"], "note": "n", "priority": "P1",
				"responders": [{"name": "db", "type": "team"}, {"name": "web", "type": "team"}, {"username": "u", "type": "user"}, {"id": "i", "type": "schedule"}]}`,
		},
		"victorops": {
			"victorops_configs: [{api_url: 'SERVER/alert', api_key: a/b, routing_key: '{{ .GroupLabels.team }} x', message_type: '{{ if .Alerts }}WARNING{{ end }}', state_message: '" + all + "', entity_display_name: e, monitoring_tool: m, custom_fields: {more: '{{ .Status }}'}}]",
			chatAnswer(200, "{}"), "/alert/a/b/db%20x", nil,
			`{"message_type": "WARNING", "entity_id": "GROUP", "entity_display_name": "e", "state_message": "` + text + `", "monitoring_tool": "m", "more": "firing"}`,
		},
		"gotify": {
			"gotify_configs: [{url: 'SERVER/prefix/', token: s, title: t, message: '" + all + "', priority: '{{ if eq .Status \"firing\" }}8{{ else }}2{{ end }}', click_url: 'http://c', markdown: true}]",
			chatAnswer(200, "{}"), "/prefix/message", map[string]string{"X-Gotify-Key": "s"},
			`{"title": "t", "message": "` + text + `", "priority": 8, "extras": {"client::display": {"contentType": "text/markdown"}, "client::notification": {"click": {"url": "http://c"}}}}`,
		},
		"ntfy": {
			"ntfy_configs: [{url: SERVER, topic: '{{ .GroupLabels.team }}', token: s, title: t, message: '" + all + "', priority: high, tags: 'a, {{ .Status }},', click_url: 'http://c', icon_url: 'http://i', markdown: true}]",
			chatAnswer(200, "{}"), "/", map[string]string{"Authorization": "Bearer s"},
			`{"topic": "db", "title": "t", "message": "` + text + `", "priority": 4, "tags": ["a", "firing"], "click": "http://c", "icon": "http://i", "markdown": true}`,
		},
		"apprise": {
			"apprise_configs: [{url: 'SERVER/x/', key: '{{ .GroupLabels.team }}', tag: 'a, b', title: t, message: '" + all + "'}]", chatAnswer(200, "{}"), "/x/notify/db", nil,
			`{"title": "t", "body": "` + text + `", "type": "failure", "format": "text", "tag": "a, b"}`,
		},
		"apprise with addresses": {
			"apprise_configs: [{url: SERVER, urls_file: " + secretFile + ", title: t, message: '<b>{{ .CommonAnnotations.summary }}</b>', type: warning, format: html}]", chatAnswer(200, "{}"), "/notify/", nil,
			`{"title": "t", "body": "<b>a &lt;b&gt; &amp; é</b>", "type": "warning", "format": "html", "urls": "from-file"}`,
		},
		"dingtalk": {
			"dingtalk_configs: [{webhook_url: 'SERVER/robot/send?access_token=a', title: t, message: \"" + `a\n{{ .Status }}` + "\", mentions: '+86-1, all,2'}]",
			chatAnswer(200, `{"errcode": 0, "errmsg": "ok"}`), "/robot/send?access_token=a", nil,
			`{"msgtype": "markdown", "markdown": {"title": "t", "text": "### t  \n  \na  \nfiring  \n@+86-1 @2"}, "at": {"atMobiles": ["+86-1", "2"], "isAtAll": true}}`,
		},
		"feishu": {
			"feishu_configs: [{webhook_url: 'SERVER/hook/a', title: t, message: '" + all + "'}]", chatAnswer(200, `{"StatusCode": 0, "code": 0, "msg": "success"}`), "/hook/a", nil,
			`{"msg_type": "interactive", "card": {"header": {"title": {"tag": "plain_text", "content": "t"}, "template": "red"}, "elements": [{"tag": "markdown", "content": "` + text + `"}]}}`,
		},
		"line": {
			"line_configs: [{access_token: s, to: '{{ .GroupLabels.team }}', message: '" + all + "', silent: true, PROXY}]", chatAnswer(200, "{}"), "/v2/bot/message/push",
			map[string]string{"Authorization": "Bearer s"},
			`{"to": "db", "messages": [{"type": "text", "text": "` + text + `"}], "notificationDisabled": true}`,
		},
		"nextcloud talk": {
			"nextcloudtalk_configs: [{url: 'SERVER/cloud/', username: u, password_file: " + secretFile + ", conversation: '{{ .GroupLabels.team }}', message: '" + all + "', silent: true}]",
			chatAnswer(201, "{}"), "/cloud/ocs/v2.php/apps/spreed/api/v1/chat/db", map[string]string{"Authorization": "Basic dTpmcm9tLWZpbGU=", "Ocs-Apirequest": "true"},
			`{"message": "` + text + `", "silent": true}`,
		},
		"signal": {
			"signal_configs: [{url: SERVER, number: '+331', to: '{{ .GroupLabels.team }}', message: '" + all + "', styled: true}]", chatAnswer(201, "{}"), "/v2/send", nil,
			`{"number": "+331", "recipients": ["db"], "message": "` + text + `", "text_mode": "styled"}`,
		},
		"free mobile": {
			"sms_configs: [{freemobile: {user: 12345678, password_file: " + secretFile + "}, message: '" + all + "', PROXY}]", chatAnswer(200, ""), "/sendmsg", nil,
			`{"user": "12345678", "pass": "from-file", "msg": "` + text + `"}`,
		},
		"twilio": {
			"sms_configs: [{twilio: {account_sid: AC1, auth_token: s, from: '+1'}, to: '+33 6 12', message: '{{ .Status }}é', max_length: 5, PROXY}]", chatAnswer(201, "{}"),
			"/2010-04-01/Accounts/AC1/Messages.json", map[string]string{"Authorization": "Basic QUMxOnM="},
			`{"To": "+33612", "From": "+1", "Body": "fi..."}`,
		},
		"twilio service": {
			"sms_configs: [{twilio: {account_sid: AC1, auth_token: s, messaging_service_sid: MG1}, to: '+1', PROXY}]", chatAnswer(201, "{}"), "/2010-04-01/Accounts/AC1/Messages.json", nil,
			`{"To": "+1", "MessagingServiceSid": "MG1", "Body": "[FIRING:1] db \na <b> & é\na <b> & é"}`,
		},
		"zulip": {
			"zulip_configs: [{url: SERVER, bot_email: b@a, api_key: s, channel: '{{ .GroupLabels.team }}', message: '" + all + "'}]", chatAnswer(200, "{}"), "/api/v1/messages",
			map[string]string{"Authorization": "Basic YkBhOnM="},
			`{"type": "stream", "to": "db", "topic": "db", "content": "` + text + `"}`,
		},
		"zulip to users": {
			"zulip_configs: [{url: SERVER, bot_email: b@a, api_key: s, to: 'a@a, b@a', message: a}]", chatAnswer(200, "{}"), "/api/v1/messages", nil,
			`{"type": "private", "to": "[\"a@a\",\"b@a\"]", "content": "a"}`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newChatServer(t, tt.answer)
			n := newChatNotifier(t, strings.NewReplacer("SERVER", server.URL, "PROXY", server.viaProxy(t)).Replace(tt.settings))
			if err := n.send(5 * time.Second); err != nil {
				t.Fatal(err)
			}
			requests := server.all()
			if len(requests) != 1 || requests[0].uri != tt.uri || requests[0].method != http.MethodPost {
				t.Fatalf("requests = %v", requests)
			}
			for header, want := range tt.headers {
				if got := requests[0].header.Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
			var want map[string]any
			if err := json.Unmarshal([]byte(strings.NewReplacer("FINGERPRINT", n.notification.Alerts[0].Fingerprint().String(), "GROUP", groupID).Replace(tt.body)), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(requests[0].body, want) {
				got, _ := json.MarshalIndent(requests[0].body, "", " ")
				t.Errorf("body = %s\nwant %s", got, tt.body)
			}
			status := n.set.Status()
			if want := []channels.Status{{Receiver: "ops", Channel: n.notification.Channel.String(), Sent: 1, LastSent: status[0].LastSent}}; status[0].LastSent.IsZero() || !reflect.DeepEqual(status, want) {
				t.Errorf("status = %v", status)
			}
		})
	}
}

// Alertmanager keeps the text of a date.
func TestWebhookPayloadDate(t *testing.T) {
	s := newChatServer(t)
	n := newChatNotifier(t, "webhook_configs: [{url: '"+s.URL+"', payload: {api_version: 2024-01-01, b: {c: 2024-01-01T10:00:00Z, d: [2024-01-01]}}}]")
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(s.all()[0].body); got != "map[api_version:2024-01-01 b:map[c:2024-01-01T10:00:00Z d:[2024-01-01]]]" {
		t.Error(got)
	}
}

func TestChannelResolved(t *testing.T) {
	for settings, want := range map[string]string{
		"discord_configs: [{webhook_url: SERVER}]":                                   `"color":3066993`,
		"msteams_configs: [{webhook_url: SERVER}]":                                   `"themeColor":"2DC72D"`,
		"msteamsv2_configs: [{webhook_url: SERVER}]":                                 `"color":"Good"`,
		"ntfy_configs: [{url: SERVER, topic: a}]":                                    `"tags":["white_check_mark"]`,
		"gotify_configs: [{url: SERVER, token: a}]":                                  `"title":"[RESOLVED] db (B)"`,
		"googlechat_configs: [{webhook_url: SERVER}]":                                `*[RESOLVED] db (B)*\nResolved:\nLabels:`,
		"webhook_configs: [{url: SERVER}]":                                           `"endsAt":"2026-01-02T04:04:05Z"`,
		"mattermost_configs: [{webhook_url: SERVER}]":                                `"color":"good"`,
		"incidentio_configs: [{url: SERVER, alert_source_token: a}]":                 `"status":"resolved"`,
		"opsgenie_configs: [{api_url: SERVER, api_key: a, source: s, note: unused}]": `{"source":"s"}`,
		"pagerduty_configs: [{url: SERVER, routing_key: a}]":                         `"event_action":"resolve"`,
		"pagerduty_configs: [{service_key: a, PROXY}]":                               `"event_type":"resolve"`,
		"pushover_configs: [{user_key: a, token: b, PROXY}]":                         `"priority":"0"`,
		"victorops_configs: [{api_url: SERVER, api_key: a, routing_key: b}]":         `"message_type":"RECOVERY"`,
		"apprise_configs: [{url: SERVER, key: a}]":                                   `"type":"success"`,
		"feishu_configs: [{webhook_url: SERVER}]":                                    `"template":"green"`,
		"matrix_configs: [{url: SERVER, access_token: a, room: '!a'}]":               `[RESOLVED] db (B)\nResolved:\nLabels:`,
		"zulip_configs: [{url: SERVER, bot_email: a, api_key: b, channel: c}]":       `**[RESOLVED] db (B)**\nResolved:`,
	} {
		server := newChatServer(t, chatAnswer(200, `{"code": 0}`))
		n := newChatNotifier(t, strings.NewReplacer("SERVER", server.URL, "PROXY", server.viaProxy(t)).Replace(settings))
		n.notification.Alerts = n.notification.Alerts[1:]
		if err := n.send(5 * time.Second); err != nil {
			t.Errorf("%s: %v", settings, err)
			continue
		}
		if body, _ := json.Marshal(server.all()[0].body); !strings.Contains(string(body), want) {
			t.Errorf("%s: %s", settings, body)
		}
	}
}

func TestChannelRetry(t *testing.T) {
	const (
		slackAPI = "slack_configs: [{api_url: SERVER/secret, channel: x}]"
		telegram = "telegram_configs: [{api_url: SERVER, bot_token: secret, chat_id: 1}]"
		rocket   = "rocketchat_configs: [{api_url: SERVER, token_id: a, token: secret, channel: x}]"
		webhook  = "webhook_configs: [{url: SERVER/secret}]"
		matrix   = "matrix_configs: [{url: SERVER, access_token: secret, room: '!a'}]"
		zulip    = "zulip_configs: [{url: SERVER, bot_email: a, api_key: secret, channel: b}]"
		signal   = "signal_configs: [{url: SERVER, number: a, to: b}]"
		apprise  = "apprise_configs: [{url: SERVER, key: a}]"
		line     = "line_configs: [{access_token: secret, to: a, PROXY}]"
		ovh      = "sms_configs: [{ovh: {service_name: a, application_key: b, application_secret: secret, consumer_key: secret}, to: '+1', PROXY}]"
	)
	ok, jsonType := chatAnswer(200, "ok"), []string{"Content-Type", "application/json; charset=utf-8"}
	for name, tt := range map[string]struct {
		settings string
		answers  []func(w http.ResponseWriter)
		attempts int
		err      string
		wait     time.Duration
	}{
		"server error":       {webhook, []func(w http.ResponseWriter){chatAnswer(500, "down"), chatAnswer(503, ""), ok}, 3, "", 500 * time.Millisecond},
		"refused":            {webhook, []func(w http.ResponseWriter){chatAnswer(400, "bad\n request")}, 1, "HTTP status 400 Bad Request: bad request (attempts: 1)", 0},
		"redirected":         {webhook, []func(w http.ResponseWriter){chatAnswer(304, "")}, 1, "HTTP status 304", 0},
		"too many requests":  {webhook, []func(w http.ResponseWriter){chatAnswer(429, "", "Retry-After", "1"), ok}, 2, "", time.Second},
		"date":               {webhook, []func(w http.ResponseWriter){chatAnswer(429, "", "Date", "Mon, 02 Jan 2006 15:04:05 GMT", "Retry-After", "Mon, 02 Jan 2006 15:04:06 GMT"), ok}, 2, "", time.Second},
		"too long":           {webhook, []func(w http.ResponseWriter){chatAnswer(429, "wait", "Retry-After", "3600")}, 1, "429 Too Many Requests: wait", 0},
		"slack webhook":      {slackAPI, []func(w http.ResponseWriter){chatAnswer(200, "no_service", "Content-Type", "text/plain")}, 1, "refused by Slack: no_service", 0},
		"slack":              {slackAPI, []func(w http.ResponseWriter){chatAnswer(200, `{"ok": false, "error": "channel_not_found"}`, jsonType...)}, 1, `refused by Slack for the channel "x": channel_not_found`, 0},
		"slack temporary":    {slackAPI, []func(w http.ResponseWriter){chatAnswer(200, `{"ok": false, "error": "internal_error"}`, jsonType...), chatAnswer(200, `{"ok": true}`, jsonType...)}, 2, "", 500 * time.Millisecond},
		"slack proxy":        {slackAPI, []func(w http.ResponseWriter){chatAnswer(200, `<html>`, jsonType...), chatAnswer(200, `{"ok": true}`, jsonType...)}, 2, "", 0},
		"telegram":           {telegram, []func(w http.ResponseWriter){chatAnswer(400, `{"ok": false, "error_code": 400, "description": "Bad Request: chat not found"}`)}, 1, "refused by Telegram: Bad Request: chat not found", 0},
		"telegram slow down": {telegram, []func(w http.ResponseWriter){chatAnswer(429, `{"ok": false, "error_code": 429, "parameters": {"retry_after": 1}}`), chatAnswer(200, `{"ok": true}`)}, 2, "", time.Second},
		"telegram proxy":     {telegram, []func(w http.ResponseWriter){chatAnswer(502, "<html>"), chatAnswer(200, "<html>"), chatAnswer(200, `{"ok": true}`)}, 3, "", 0},
		"rocket.chat":        {rocket, []func(w http.ResponseWriter){chatAnswer(200, `{"success": false, "error": "no channel"}`)}, 1, "refused by Rocket.Chat: no channel", 0},
		"rocket.chat proxy":  {rocket, []func(w http.ResponseWriter){chatAnswer(200, "<html>"), chatAnswer(200, `{"success": true}`)}, 2, "", 0},
		"pagerduty":          {"pagerduty_configs: [{url: SERVER, routing_key: secret}]", []func(w http.ResponseWriter){chatAnswer(403, "no")}, 1, "HTTP status 403 Forbidden: no", 0},
		"pagerduty 1":        {"pagerduty_configs: [{service_key: secret, PROXY}]", []func(w http.ResponseWriter){chatAnswer(403, "slow down"), ok}, 2, "", 500 * time.Millisecond},
		"pagerduty 1 bad":    {"pagerduty_configs: [{service_key: secret, PROXY}]", []func(w http.ResponseWriter){chatAnswer(400, "bad")}, 1, "HTTP status 400 Bad Request: bad", 0},
		"pushover":           {"pushover_configs: [{user_key: secret, token: secret, PROXY}]", []func(w http.ResponseWriter){chatAnswer(500, ""), chatAnswer(429, `{"errors":["quota"]}`)}, 2, "quota", 0},
		"matrix":             {matrix, []func(w http.ResponseWriter){chatAnswer(403, `{"errcode": "M_FORBIDDEN"}`)}, 1, "M_FORBIDDEN", 0},
		"matrix slow down":   {matrix, []func(w http.ResponseWriter){chatAnswer(429, `{"retry_after_ms": 1000}`), ok}, 2, "", time.Second},
		"zulip slow down":    {zulip, []func(w http.ResponseWriter){chatAnswer(429, `{"retry-after": 1.0}`), ok}, 2, "", time.Second},
		"zulip busy":         {zulip, []func(w http.ResponseWriter){chatAnswer(409, `{"code": "IDEMPOTENCY_KEY_IN_USE"}`), ok}, 2, "", 0},
		"zulip refused":      {zulip, []func(w http.ResponseWriter){chatAnswer(400, `{"code": "STREAM_DOES_NOT_EXIST"}`)}, 1, "STREAM_DOES_NOT_EXIST", 0},
		"signal network":     {signal, []func(w http.ResponseWriter){chatAnswer(400, `{"error": "Failed to send message"}`), chatAnswer(201, "")}, 2, "", 0},
		"signal unknown":     {signal, []func(w http.ResponseWriter){chatAnswer(400, `{"error": "Unregistered user"}`)}, 1, "Unregistered user", 0},
		"signal invalid":     {signal, []func(w http.ResponseWriter){chatAnswer(400, `{"error": "Couldn't process request - invalid request"}`)}, 1, "invalid request", 0},
		"nextcloud":          {"nextcloudtalk_configs: [{url: SERVER, username: a, password: secret, conversation: b}]", []func(w http.ResponseWriter){chatAnswer(503, ""), chatAnswer(404, "")}, 2, "404 Not Found", 0},
		"apprise empty":      {apprise, []func(w http.ResponseWriter){chatAnswer(204, "")}, 1, "no configuration for this key", 0},
		"apprise services":   {apprise, []func(w http.ResponseWriter){chatAnswer(424, "discord://secret")}, 1, "failed for at least one service", 0},
		"apprise":            {apprise, []func(w http.ResponseWriter){chatAnswer(503, ""), chatAnswer(401, "")}, 2, "401 Unauthorized", 0},
		"feishu":             {"feishu_configs: [{webhook_url: SERVER/secret}]", []func(w http.ResponseWriter){chatAnswer(200, `{"code": 11232, "msg": "slow"}`), chatAnswer(200, "<html>"), chatAnswer(200, `{"code": 19024, "msg": "Key Words Not Found"}`)}, 3, "refused by Feishu: Key Words Not Found (19024)", 0},
		"dingtalk":           {"dingtalk_configs: [{webhook_url: SERVER/secret}]", []func(w http.ResponseWriter){chatAnswer(200, `{"errcode": 130101, "errmsg": "slow"}`), chatAnswer(200, `{"errcode": -1}`), chatAnswer(200, `{"errcode": 310000, "errmsg": "sign not match"}`)}, 3, "refused by DingTalk: sign not match (310000)", 0},
		"line":               {line, []func(w http.ResponseWriter){chatAnswer(500, ""), chatAnswer(409, "{}", "X-Line-Accepted-Request-Id", "1")}, 2, "", 0},
		"line conflict":      {line, []func(w http.ResponseWriter){chatAnswer(409, "{}")}, 1, "409 Conflict", 0},
		"line quota":         {line, []func(w http.ResponseWriter){chatAnswer(429, `{"message": "You have reached your monthly limit."}`)}, 1, "monthly limit", 0},
		"free mobile":        {"sms_configs: [{freemobile: {user: a, password: secret}, PROXY}]", []func(w http.ResponseWriter){chatAnswer(500, ""), chatAnswer(403, "")}, 2, "the option is not active", 0},
		"ovh numbers":        {ovh, []func(w http.ResponseWriter){chatAnswer(200, `{"validReceivers": [], "invalidReceivers": ["+1"]}`)}, 1, "the phone numbers are not valid", 0},
		"ovh":                {ovh, []func(w http.ResponseWriter){chatAnswer(403, `{"message": "This credential is not valid"}`)}, 1, "This credential is not valid", 0},
		"teams":              {"msteams_configs: [{webhook_url: SERVER/secret}]", []func(w http.ResponseWriter){chatAnswer(200, "Webhook message delivery failed with error: Microsoft Teams endpoint returned HTTP error 429"), ok}, 2, "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := newChatServer(t, tt.answers...)
			n := newChatNotifier(t, strings.NewReplacer("SERVER", server.URL, "PROXY", server.viaProxy(t)).Replace(tt.settings))
			start := time.Now()
			err := n.send(20 * time.Second)
			if tt.err != "" && time.Since(start) > 10*time.Second {
				t.Errorf("it waited for %s without any chance to succeed", time.Since(start))
			}
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("error = %v, want %q", err, tt.err)
			}
			requests := server.all()
			if len(requests) != tt.attempts {
				t.Fatalf("%d attempts, want %d", len(requests), tt.attempts)
			}
			if tt.wait > 0 && requests[1].at.Sub(requests[0].at) < tt.wait-50*time.Millisecond {
				t.Errorf("wait = %s, want %s", requests[1].at.Sub(requests[0].at), tt.wait)
			}
			status := channels.Status{Receiver: "ops", Channel: n.notification.Channel.String(), Sent: 1, FailedRequests: uint64(tt.attempts - 1)}
			if tt.err != "" {
				status.Sent, status.Failed, status.FailedRequests = 0, 1, uint64(tt.attempts)
			}
			got := n.set.Status()[0]
			if (got.LastError != "") != (tt.err != "") || !strings.Contains(got.LastError, tt.err) || got.LastErrorAt.IsZero() != (tt.err == "") || got.LastSent.IsZero() != (tt.err != "") {
				t.Errorf("last results = %+v, want the error %q", got, tt.err)
			}
			got.LastSent, got.LastError, got.LastErrorAt = time.Time{}, "", time.Time{}
			if !reflect.DeepEqual(got, status) {
				t.Errorf("status = %+v, want %+v", got, status)
			}
			if strings.Contains(n.logs.String(), "secret") {
				t.Errorf("secret in the logs: %s", n.logs)
			}
		})
	}
}

func TestChannelErrors(t *testing.T) {
	slow := newChatServer(t, func(http.ResponseWriter) { time.Sleep(300 * time.Millisecond) })
	for name, tt := range map[string]struct{ settings, want string }{
		"template":     {"webhook_configs: [{url: 'http://a/{{ index .Alerts 9 }}'}]", "invalid template"},
		"unavailable":  {"telegram_configs: [{api_url: '" + gone + "', bot_token: secret, chat_id: 1}]", "connection refused"},
		"slow":         {"webhook_configs: [{url: '" + slow.URL + "/secret', timeout: 50ms}]", "no response within 50ms"},
		"no file":      {"discord_configs: [{webhook_url_file: /missing}]", "/missing"},
		"address":      {"webhook_configs: [{url: 'secret{{ .Status }}'}]", "invalid address of the server"},
		"priority":     {"gotify_configs: [{url: 'http://a', token: a, priority: '{{ .Status }}'}]", `invalid priority "firing"`},
		"ntfy":         {"ntfy_configs: [{topic: a, priority: '{{ .Status }}'}]", `invalid priority "firing"`},
		"payload":      {"webhook_configs: [{url: 'http://a', payload: {a: ['{{ index .Alerts 9 }}']}}]", "invalid template"},
		"routing key":  {"pagerduty_configs: [{routing_key: '{{ .CommonLabels.none }}'}]", "the routing key is empty"},
		"service key":  {"pagerduty_configs: [{service_key: '{{ .CommonLabels.none }}'}]", "the service key is empty"},
		"key":          {"opsgenie_configs: [{api_key: 'secret{{ index .Alerts 9 }}'}]", "invalid template in a key"},
		"details":      {"pagerduty_configs: [{routing_key: a, details: {a: ['{{ index .Alerts 9 }}']}}]", "invalid template"},
		"jira 3":       {"jira_configs: [{api_url: 'https://a/rest/api/3', project: a, issue_type: b}]", "wants a description in JSON"},
		"jira fields":  {"jira_configs: [{api_url: 'https://a', project: a, issue_type: b, fields: {c: '{{ index .Alerts 9 }}'}}]", "invalid template"},
		"jira":         {"jira_configs: [{api_url: '" + gone + "', project: a, issue_type: b}]", "search of the issue: "},
		"wechat":       {"wechat_configs: [{api_url: '" + gone + "', api_secret: secret, corp_id: b}]", "connection refused"},
		"sns address":  {"sns_configs: [{topic_arn: a, api_url: 'secret{{ .Status }}'}]", "invalid address of the server"},
		"sns":          {"sns_configs: [{topic_arn: a, api_url: '" + gone + "', sigv4: {region: a, access_key: b, secret_key: secret}}]", "connection refused"},
		"apprise type": {"apprise_configs: [{url: 'http://a', key: a, type: '{{ .Status }}'}]", `invalid type "firing"`},
		"no recipient": {"signal_configs: [{url: 'http://a', number: a, to: '{{ .CommonLabels.none }}'}]", "there is no recipient"},
		"no phone":     {"sms_configs: [{ovh: {service_name: a, application_key: b, application_secret: secret, consumer_key: secret}, to: ' ,'}]", "there is no recipient"},
		"matrix alias": {"matrix_configs: [{url: '" + gone + "', access_token: secret, room: '#a:b'}]", "search of the room: "},
		"matrix":       {"matrix_configs: [{url: '" + gone + "', access_token: secret, room: '!a', html: '{{ index .Alerts 9 }}'}]", "invalid template"},
		"chat":         {"telegram_configs: [{bot_token: secret, chat_id_file: /dev/null}]", "must be a number"},
	} {
		t.Run(name, func(t *testing.T) {
			n := newChatNotifier(t, tt.settings)
			start := time.Now()
			err := n.send(time.Second)
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error()+n.logs.String(), "secret") {
				t.Errorf("error = %v, want %q\n%s", err, tt.want, n.logs)
			}
			if time.Since(start) > 3*time.Second {
				t.Errorf("it took %s", time.Since(start))
			}
			if got := n.set.Status()[0]; got.Failed != 1 || got.Sent != 0 || !strings.Contains(got.LastError, tt.want) || strings.Contains(got.LastError, "secret") {
				t.Errorf("status = %+v", got)
			}
		})
	}
	// Once the time is over, the last answer tells more than the lack of time.
	stuck := newChatServer(t, chatAnswer(500, "broken"), func(http.ResponseWriter) { time.Sleep(time.Second) })
	if err := newChatNotifier(t, "webhook_configs: [{url: '"+stuck.URL+"'}]").send(900 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "broken (attempts: 2)") {
		t.Errorf("error = %v", err)
	}
	n := newChatNotifier(t, "webhook_configs: [{url: '"+gone+"'}]")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := n.set.Send(ctx, n.notification); err == nil || n.set.Status()[0].Failed != 0 || n.set.Status()[0].LastError != "" {
		t.Errorf("a stop is a failure: %v, %+v", err, n.set.Status())
	}
	c := parseRouting(t, "route: {receiver: a}\nreceivers: [{name: a, webhook_configs: [{url: 'http://a', http_config: {tls_config: {ca_file: /missing}}}]}]")
	if _, err := channels.New(c, channels.Options{ExternalURL: &url.URL{}}, nil); err == nil || !strings.Contains(err.Error(), `receiver "a": webhook[0]: `) {
		t.Errorf("error = %v", err)
	}
}

// The state of a channel is the one of its last attempt, even before the last retry.
func TestChannelState(t *testing.T) {
	server := newChatServer(t, chatAnswer(500, "broken"), chatAnswer(200, ""), chatAnswer(400, "refused"), chatAnswer(200, ""))
	load := func(settings string, previous *channels.Set) *channels.Set {
		t.Helper()
		c := parseRouting(t, "route: {receiver: ops}\nreceivers: [{name: ops, webhook_configs: [{url: '"+server.URL+"'"+settings+"}]}]")
		set, err := channels.New(c, channels.Options{ExternalURL: &url.URL{}, Log: slog.New(slog.DiscardHandler)}, previous)
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	n := newChatNotifier(t, "webhook_configs: [{url: '"+server.URL+"'}]")
	n.set = load("", nil)
	want := func(when, message string, sent bool) {
		t.Helper()
		if got := n.set.Status()[0]; !strings.Contains(got.LastError, message) || (got.LastError == "") != (message == "") || got.LastSent.IsZero() == sent {
			t.Errorf("%s: %+v, want the error %q", when, got, message)
		}
	}
	want("at the start", "", false)
	done := make(chan error)
	go func() { done <- n.send(20 * time.Second) }()
	waitFor(t, "first error", func() bool { return n.set.Status()[0].LastError != "" })
	want("before the second attempt", "broken", false)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want("after a retry", "", true)
	if err := n.send(20 * time.Second); err == nil {
		t.Fatal("no error")
	}
	want("after a refusal", "refused", true)
	n.set = load("", n.set)
	want("after a reload", "refused", true)
	n.set = load(", max_alerts: 5", n.set)
	want("after a change of the channel", "", false)
	if got := n.set.Status()[0]; got.Sent != 1 || got.Failed != 1 {
		t.Errorf("counters after a change: %+v", got)
	}
}

func TestChannelLongTexts(t *testing.T) {
	const long = `'{{ range .Alerts }}{{ printf "%06000d" 1 }}ééé{{ printf "%020000d" 1 }}{{ end }}'`
	for settings, check := range map[string]func(body map[string]any) (string, int){
		"discord_configs: [{webhook_url: SERVER, title: LONG, message: LONG}]": func(body map[string]any) (string, int) {
			embed := body["embeds"].([]any)[0].(map[string]any)
			if n := len([]rune(embed["title"].(string))); n != 256 {
				return fmt.Sprintf("title of %d", n), 0
			}
			return embed["description"].(string), 4096
		},
		"googlechat_configs: [{webhook_url: SERVER, text: LONG}]":                                                       func(body map[string]any) (string, int) { return body["text"].(string), 4096 },
		"telegram_configs: [{api_url: SERVER, bot_token: a, chat_id: 1, message: LONG, parse_mode: Markdown}]":          func(body map[string]any) (string, int) { return body["text"].(string), 4096 },
		"ntfy_configs: [{url: SERVER, topic: a, message: LONG}]":                                                        func(body map[string]any) (string, int) { return body["message"].(string), 4094 },
		"msteams_configs: [{webhook_url: SERVER, text: LONG}]":                                                          func(body map[string]any) (string, int) { return body["text"].(string), 19995 },
		"webex_configs: [{api_url: SERVER, room_id: a, message: LONG, http_config: {authorization: {credentials: a}}}]": func(body map[string]any) (string, int) { return body["markdown"].(string), 7434 },
		"mattermost_configs: [{webhook_url: SERVER, text: LONG, attachments: [{text: a}]}]":                             func(body map[string]any) (string, int) { return body["text"].(string), 16383 },
		"opsgenie_configs: [{api_url: SERVER, api_key: a, message: LONG, description: LONG}]": func(body map[string]any) (string, int) {
			if n := len([]rune(body["message"].(string))); n != 130 {
				return fmt.Sprintf("message of %d", n), 0
			}
			return body["description"].(string), 15000
		},
		"pagerduty_configs: [{url: SERVER, routing_key: a, description: LONG}]": func(body map[string]any) (string, int) {
			return body["payload"].(map[string]any)["summary"].(string), 1024
		},
		"victorops_configs: [{api_url: SERVER, api_key: a, routing_key: b, state_message: LONG}]": func(body map[string]any) (string, int) { return body["state_message"].(string), 20480 },
		"zulip_configs: [{url: SERVER, bot_email: a, api_key: b, channel: c, topic: LONG, message: LONG}]": func(body map[string]any) (string, int) {
			if n := len([]rune(body["topic"].(string))); n != 60 {
				return fmt.Sprintf("topic of %d", n), 0
			}
			return body["content"].(string), 10000
		},
		"nextcloudtalk_configs: [{url: SERVER, username: a, password: b, conversation: c, message: LONG}]": func(body map[string]any) (string, int) { return body["message"].(string), 32000 },
		"line_configs: [{access_token: a, to: b, message: LONG, PROXY}]": func(body map[string]any) (string, int) {
			return body["messages"].([]any)[0].(map[string]any)["text"].(string), 5000
		},
		"line_configs: [{access_token: a, to: b, message: '{{ printf \"%04998d\" 1 }}😀😀', PROXY}]": func(body map[string]any) (string, int) {
			return body["messages"].([]any)[0].(map[string]any)["text"].(string), 4999
		},
		"dingtalk_configs: [{webhook_url: SERVER, message: LONG}]": func(body map[string]any) (string, int) {
			return body["markdown"].(map[string]any)["text"].(string), 14995
		},
		"feishu_configs: [{webhook_url: SERVER, message: LONG}]": func(body map[string]any) (string, int) {
			return body["card"].(map[string]any)["elements"].([]any)[0].(map[string]any)["content"].(string), 14995
		},
		"matrix_configs: [{url: SERVER, access_token: a, room: '!b', text: LONG, html: LONG}]": func(body map[string]any) (string, int) {
			if body["formatted_body"] != nil {
				return "HTML", 0
			}
			return body["body"].(string), 15995
		},
		`ntfy_configs: [{url: SERVER, topic: a, message: '{{ printf "%04092d" 1 }}éééé'}]`: func(body map[string]any) (string, int) { return body["message"].(string), 4093 },
	} {
		server := newChatServer(t, chatAnswer(200, `{"ok": true, "code": 0, "errcode": 0}`))
		n := newChatNotifier(t, strings.NewReplacer("SERVER", server.URL, "LONG", long, "PROXY", server.viaProxy(t)).Replace(settings))
		if err := n.send(5 * time.Second); err != nil {
			t.Errorf("%s: %v", settings, err)
			continue
		}
		if text, want := check(server.all()[0].body); len([]rune(text)) != want || !strings.HasSuffix(text, "…") {
			t.Errorf("%s: %d characters, want %d", settings, len([]rune(text)), want)
		}
		if !strings.Contains(n.logs.String(), "too long") {
			t.Errorf("%s: not logged", settings)
		}
	}
	for message, kept := range map[string]bool{`<b>{{ printf "%04090d" 1 }}</b>&lt;&amp;`: true, `<b>{{ printf "%04100d" 1 }}</b>`: false} {
		server := newChatServer(t, chatAnswer(200, `{"ok": true}`))
		n := newChatNotifier(t, "telegram_configs: [{api_url: '"+server.URL+"', bot_token: a, chat_id: 1, message: '"+message+"'}]")
		if err := n.send(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		if text := server.all()[0].body["text"].(string); strings.Contains(text, "0001") != kept || !kept && text != "<b>[FIRING:1] db </b>\nThe message is too long for Telegram." {
			t.Errorf("text = %.200s", text)
		}
	}
}

func TestSlackMessages(t *testing.T) {
	posted := chatAnswer(200, `{"ok": true, "channel": "C1", "ts": "1.2"}`, "Content-Type", "application/json")
	for name, tt := range map[string]struct {
		options string
		answers []func(w http.ResponseWriter)
		want    []string
	}{
		"none":   {"", nil, []string{"/api/chat.postMessage #a  ", "/api/chat.postMessage #a  "}},
		"update": {"update_message: true", nil, []string{"/api/chat.postMessage #a  ", "/api/chat.update C1 1.2 "}},
		"thread": {"post_updates_to_thread: true", nil, []string{"/api/chat.postMessage #a  ", "/api/chat.postMessage C1  1.2"}},
		"update, the message was deleted": {
			"update_message: true, post_updates_to_thread: true", []func(w http.ResponseWriter){posted, chatAnswer(200, `{"ok": false, "error": "message_not_found"}`, "Content-Type", "application/json"), chatAnswer(500, ""), posted},
			[]string{"/api/chat.postMessage #a  ", "/api/chat.update C1 1.2 ", "/api/chat.postMessage #a  ", "/api/chat.postMessage #a  "},
		},
		"both, the second one fails once": {
			"update_message: true, post_updates_to_thread: true", []func(w http.ResponseWriter){posted, posted, chatAnswer(500, ""), posted},
			[]string{"/api/chat.postMessage #a  ", "/api/chat.update C1 1.2 ", "/api/chat.postMessage C1  1.2", "/api/chat.postMessage C1  1.2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if tt.answers == nil {
				tt.answers = []func(w http.ResponseWriter){posted}
			}
			server := newChatServer(t, tt.answers...)
			n := newChatNotifier(t, "slack_configs: [{app_token: s, channel: '#a', "+tt.options+"}]", func(c *alertmanager.Config) {
				address, err := url.Parse(server.URL + "/api/chat.postMessage")
				if err != nil {
					t.Fatal(err)
				}
				c.Receivers[0].Slack[0].APIURL = &alertmanager.URL{URL: address}
			})
			for range 2 {
				if err := n.send(5 * time.Second); err != nil {
					t.Fatal(err)
				}
			}
			var got []string
			text := func(v any) string {
				if v == nil {
					return ""
				}
				return v.(string)
			}
			for _, r := range server.all() {
				got = append(got, fmt.Sprintf("%s %s %s %s", r.uri, text(r.body["channel"]), text(r.body["ts"]), text(r.body["thread_ts"])))
				if r.header.Get("Authorization") != "Bearer s" {
					t.Errorf("authorization = %q", r.header.Get("Authorization"))
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("requests = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDispatchMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGrouping(t, routing(""))
		count := 0
		var fail atomic.Bool
		g.extra = func(n dispatch.Notification) string {
			count++
			known := n.Memory["n"]
			n.Memory["n"] = fmt.Sprint(count)
			return "memory " + known
		}
		g.send = func(context.Context, dispatch.Notification) error {
			if fail.Load() {
				return io.EOF
			}
			return nil
		}
		g.fire("A")
		g.want(time.Minute, "30s ops A: first notification memory ")
		fail.Store(true)
		g.fire("B")
		g.want(5*time.Minute, "5m30s ops A,B: new alerts added memory 1")
		fail.Store(false)
		g.want(5*time.Minute, "10m30s ops A,B: new alerts added memory 1")
		g.dispatcher.Update(parseRouting(t, routing("")), g.record)
		synctest.Wait() // The group is checked at once, before the ends arrive.
		g.fire("A!", "B!")
		g.want(5*time.Minute, "16m0s ops A!,B!: all alerts resolved memory 3")
		g.fire("A")
		g.want(time.Minute, "16m30s ops A: first notification memory ")
	})
}

func TestNotifications(t *testing.T) {
	first, second := newChatServer(t), newChatServer(t)
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	config := func(address, extra string) string {
		return "route: {receiver: ops, group_wait: 0s, group_interval: 1s}\nreceivers: [{name: ops, webhook_configs: [{url: '" + address + "'" + extra + "}]}]"
	}
	r.write("am.yml", config(first.URL, ""))
	s, err := service.New(service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), ExternalURL: &url.URL{Scheme: "https", Host: "me"}}, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	if status, body := r.post(`[{"labels": {"alertname": "A"}}]`); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	waitFor(t, "notification", func() bool { return len(first.all()) == 1 })
	if body := first.all()[0].body; body["externalURL"] != "https://me" || body["groupKey"] != "{}:{}" {
		t.Errorf("body = %v", body)
	}
	waitFor(t, "metric", func() bool {
		return r.metric(`bealerted_receiver_notifications_total{channel="webhook[0]",receiver="ops"} 1`)
	})

	// Certificates that cannot be read change nothing.
	r.write("am.yml", config(second.URL, ", http_config: {tls_config: {ca_file: /missing}}"))
	if status, body := r.request("POST", "/-/reload"); status != 500 || !strings.Contains(body, "/missing") {
		t.Errorf("status %d: %s", status, body)
	}
	r.write("am.yml", config(second.URL, ""))
	r.reload()
	if status, _ := r.post(`[{"labels": {"alertname": "B"}}]`); status != 200 {
		t.Fatalf("status %d", status)
	}
	waitFor(t, "notification of the new server", func() bool { return len(second.all()) == 1 })
	if len(first.all()) != 1 {
		t.Error("the old server is still used")
	}
	waitFor(t, "metric", func() bool {
		return r.metric(`bealerted_receiver_notifications_total{channel="webhook[0]",receiver="ops"} 2`)
	})
	for _, line := range []string{`bealerted_receiver_notifications_failed_total{channel="webhook[0]",receiver="ops"} 0`, `bealerted_receiver_failed_requests_total{channel="webhook[0]",receiver="ops"} 0`} {
		if !r.metric(line) {
			t.Errorf("no metric %s", line)
		}
	}
}

func TestNotificationsCLI(t *testing.T) {
	server := newChatServer(t)
	dir := t.TempDir()
	am := writeRules(t, dir, "am.yml", "route: {receiver: ops, group_wait: 0s}\nreceivers: [{name: ops, webhook_configs: [{url: '"+server.URL+"'}]}]")
	metrics := newMetrics(t, map[string][]string{"up": {"a"}})
	conf := writeRules(t, dir, "bealerted.conf", source(metrics.URL)+"external_url: https://from-file\n")
	rule := writeRules(t, dir, "r.yml", ruleGroup("g", "alert: A, expr: up"))
	for _, tt := range []struct{ args, want string }{
		{"run --config " + conf + " --log-notifications " + rule, "needs route and receivers"},
		{"run --config " + conf + " --external-url http://a " + rule, "needs route and receivers"},
		{"run --config " + conf + " --history-retention=1x " + rule, "history-retention"},
		{"run --config " + conf + " --notifier-retention=1x " + rule, "notifier-retention"},
		{"run --alertmanager-config " + am + " --external-url a", "invalid --external-url"},
		{"check --alertmanager-config " + am + " --log-notifications", "Usage"},
	} {
		var stderr safeBuffer
		if code := runCLI(context.Background(), &stderr, strings.Fields(tt.args)...); code != 2 || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%s: exit code %d: %s", tt.args, code, stderr.String())
		}
	}
	run := func(args string, done func(logs string) bool) string {
		var stderr safeBuffer
		stop := runInBackground(func(ctx context.Context) { runCLI(ctx, &stderr, strings.Fields(args)...) })
		defer stop()
		waitFor(t, "end of "+args, func() bool { return done(stderr.String()) })
		return stderr.String()
	}
	all := "run --storage-path= --listen 127.0.0.1:0 --config " + conf + " --alertmanager-config " + am + " --external-url https://from-flag "
	run(all+"--log-notifications "+rule, func(logs string) bool { return strings.Contains(logs, "only logged\" receiver=ops") })
	if n := len(server.all()); n != 0 {
		t.Errorf("%d notifications are sent", n)
	}
	run(all+rule, func(string) bool { return len(server.all()) > 0 })
	// The configuration wins, as the rules use it too.
	if got := server.all()[0].body["externalURL"]; got != "https://from-file" {
		t.Errorf("address = %v", got)
	}
	// By default, the address has the port of the API.
	known := len(server.all())
	conf = writeRules(t, dir, "short.conf", source(metrics.URL))
	run("run --storage-path= --listen 127.0.0.1:0 --config "+conf+" --alertmanager-config "+am+" "+rule, func(string) bool { return len(server.all()) > known })
	if got, _ := server.all()[known].body["externalURL"].(string); !strings.HasPrefix(got, "http://") || !strings.HasSuffix(got, ":0") {
		t.Errorf("address = %v", got)
	}
}

// After some redirects, the message would be replaced by an empty request.
func TestChannelRedirects(t *testing.T) {
	for name, test := range map[string]struct {
		settings string
		// lost and kept are the statuses.
		lost, kept []int
	}{
		"ntfy":     {"ntfy_configs: [{topic: a, url: SERVER}]", []int{301, 302, 303}, []int{307, 308}},
		"gotify":   {"gotify_configs: [{token: a, url: SERVER}]", []int{301, 302, 303}, []int{307, 308}},
		"webhook":  {"webhook_configs: [{url: 'SERVER/secret'}]", []int{301}, []int{302, 303, 307, 308}},
		"disabled": {"webhook_configs: [{url: 'SERVER/secret', http_config: {follow_redirects: false}}]", []int{302, 307}, nil},
	} {
		send := func(status int) (*chatServer, error) {
			final := newChatServer(t)
			server := newChatServer(t, chatAnswer(status, "", "Location", final.URL+"/final"))
			err := newChatNotifier(t, strings.ReplaceAll(test.settings, "SERVER", server.URL)).send(5 * time.Second)
			if len(server.all()) != 1 {
				t.Errorf("%s, %d: %d requests", name, status, len(server.all()))
			}
			return final, err
		}
		for _, status := range test.lost {
			final, err := send(status)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || strings.Contains(err.Error(), "127.0.0.1") || len(final.all()) != 0 {
				t.Errorf("%s, %d: error = %v, %d requests", name, status, err, len(final.all()))
			}
		}
		for _, status := range test.kept {
			if final, err := send(status); err != nil || len(final.all()) != 1 {
				t.Errorf("%s, %d: error = %v, %d requests", name, status, err, len(final.all()))
			}
		}
	}
	// A token does not go to another server.
	for name, settings := range map[string]string{
		"gotify": "gotify_configs: [{token: a, url: SERVER}]", "rocketchat": "rocketchat_configs: [{token_id: a, token: b, channel: c, api_url: SERVER}]",
	} {
		final := newChatServer(t)
		server := newChatServer(t, chatAnswer(307, "", "Location", strings.Replace(final.URL, "127.0.0.1", "localhost", 1)))
		err := newChatNotifier(t, strings.ReplaceAll(settings, "SERVER", server.URL)).send(5 * time.Second)
		if err == nil || !strings.Contains(err.Error(), "must not receive the token") || len(final.all()) != 0 {
			t.Errorf("%s: error = %v, %d requests", name, err, len(final.all()))
		}
	}
	loop := newChatServer(t, chatAnswer(307, "", "Location", "/again"))
	if err := newChatNotifier(t, "webhook_configs: [{url: '"+loop.URL+"'}]").send(time.Second); err == nil || !strings.Contains(err.Error(), "too many redirects") {
		t.Errorf("error = %v", err)
	}
}

// The server accepted the message (status 200): only the end of its answer is lost.
func TestAcceptedOnce(t *testing.T) {
	for _, settings := range []string{"webhook_configs: [{url: SERVER}]", "discord_configs: [{webhook_url: SERVER}]", "msteamsv2_configs: [{webhook_url: SERVER}]",
		"apprise_configs: [{url: SERVER, key: k}]", "sms_configs: [{ovh: {service_name: a, application_key: b, application_secret: c, consumer_key: d}, to: '+1', PROXY}]"} {
		s := newChatServer(t, func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(200)
			_, _ = io.WriteString(w, "ok")
		}, chatAnswer(200, "ok"))
		n := newChatNotifier(t, strings.NewReplacer("SERVER", s.URL, "PROXY", s.viaProxy(t)).Replace(settings))
		err := n.send(5 * time.Second)
		if len(s.all()) != 1 || err != nil {
			t.Errorf("%s: %d requests, error %v\n%s", settings, len(s.all()), err, n.logs)
		}
	}
}

// The same with an answer that never ends.
func TestAcceptedOnceSlowAnswer(t *testing.T) {
	s := newChatServer(t, func(w http.ResponseWriter) {
		w.WriteHeader(200)
		_, _ = io.WriteString(w, "ok")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(1500 * time.Millisecond)
	})
	n := newChatNotifier(t, "webhook_configs: [{url: '"+s.URL+"', timeout: 1s}]")
	err := n.send(6 * time.Second)
	if len(s.all()) != 1 || err != nil {
		t.Errorf("%d requests, error %v\n%s", len(s.all()), err, n.logs)
	}
}
