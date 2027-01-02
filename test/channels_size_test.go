package test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"
)

// longRequest sends many alerts, and returns what the service receives.
func longRequest(t *testing.T, config, text string, count int, group model.LabelSet) []byte {
	server := newChatServer(t, chatAnswer(200, `{"ok": true, "code": 0, "errcode": 0, "status": 1, "errors": []}`))
	n := newChatNotifier(t, strings.ReplaceAll(config, "SERVER", server.URL))
	n.notification.Alerts = nil
	for i := range count {
		at := time.Now()
		n.notification.Alerts = append(n.notification.Alerts, alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A", "i": model.LabelValue(rune('a' + i%26))}, Annotations: model.LabelSet{"summary": model.LabelValue(text)}, StartsAt: at, GeneratorURL: "http://p:9090/graph?g0.expr=up&g0.tab=1"}, at, false))
	}
	if group != nil {
		n.notification.GroupLabels = group
	}
	if err := n.send(10 * time.Second); err != nil {
		t.Fatal(err)
	}
	if len(server.all()) == 0 {
		t.Fatal("nothing sent")
	}
	return []byte(server.all()[0].raw)
}

// A service refuses a request that is too long: its size counts once in JSON.
func TestChannelsRequestSize(t *testing.T) {
	table := strings.Repeat(`<tr><td>db1</td><td>95%</td></tr>`, 30)
	for _, c := range []struct {
		name, config string
		limit        int
	}{
		{"ntfy", "ntfy_configs: [{url: SERVER, topic: x}]", 8192},
		{"dingtalk", "dingtalk_configs: [{webhook_url: SERVER}]", 20000},
		{"feishu", "feishu_configs: [{webhook_url: SERVER}]", 20 << 10},
		{"msteams", "msteams_configs: [{webhook_url: SERVER}]", 28 << 10},
		{"msteamsv2", "msteamsv2_configs: [{webhook_url: SERVER}]", 28 << 10},
	} {
		for what, text := range map[string]string{"plain": "The disk will be full soon", "table": table, "JSON": strings.Repeat(`{"path": "C:\\x"}`, 30), "emoji": strings.Repeat("é😀", 200), "invisible": strings.Repeat("\x01", 200)} {
			t.Run(c.name+"/"+what, func(t *testing.T) {
				raw := longRequest(t, c.config, text, 400, nil)
				if size := len(raw); size > c.limit || size < c.limit/3 || !json.Valid(raw) || strings.Contains(string(raw), "\uFFFD") {
					t.Errorf("request of %d bytes, limit %d: %.100s", size, c.limit, raw)
				}
			})
		}
	}
	t.Run("ntfy/title", func(t *testing.T) {
		if size := len(longRequest(t, "ntfy_configs: [{url: SERVER, topic: x}]", "x", 40, model.LabelSet{"job": model.LabelValue(strings.Repeat("abcdefghij ", 400))})); size > 8192 {
			t.Errorf("request of %d bytes, limit 8192", size)
		}
	})
}
