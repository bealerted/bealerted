package test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/service"
)

// trialFile has a receiver for each case.
func trialFile(ok, refused string) string {
	return `route: {receiver: ops}
receivers:
  - name: ops
    webhook_configs: [{url: '` + ok + `/hook'}, {url: '` + ok + `/firing', send_resolved: false}]
  - name: incidents
    pagerduty_configs: [{url: '` + ok + `/pd', routing_key: s3cret}]
    webhook_configs: [{url: '` + refused + `/s3cret'}]
  - name: end
    webhook_configs: [{url: '` + refused + `/s3cret'}]
  - name: template
    ntfy_configs: [{topic: t, url: '` + ok + `', message: '{{ template "ntfy.default.message" 1 2 }}'}]
  - name: nobody
  - name: broken
    webhook_configs: [{url: 'https://a', http_config: {tls_config: {ca_file: /does/not/exist}}}]
`
}

func testReceiver(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errs bytes.Buffer
	code = runProgram(context.Background(), append([]string{"test-receiver"}, args...), "1", &out, &errs)
	return code, out.String(), errs.String()
}

func TestCLITestReceiver(t *testing.T) {
	server, refused := newChatServer(t), newChatServer(t, chatAnswer(200, ""), chatAnswer(400, "no"))
	file := writeRules(t, t.TempDir(), "am.yml", trialFile(server.URL, refused.URL))
	config := []string{"--alertmanager-config", file}

	code, stdout, stderr := testReceiver(t, append(config, "--external-url", "https://ba.example", "--label", "team=db", "--label", "severity=", "--annotation", "summary=a=b", "ops")...)
	if code != 0 || stdout != "webhook[0]: sent, with the end of the alert\nwebhook[1]: sent\n" || stderr != "" {
		t.Fatalf("code = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	seen := map[string][]map[string]any{}
	for _, r := range server.all() {
		seen[r.uri] = append(seen[r.uri], r.body)
	}
	if len(seen["/hook"]) != 2 || len(seen["/firing"]) != 1 {
		t.Fatalf("requests = %v", seen)
	}
	firing, resolved := seen["/hook"][0], seen["/hook"][1]
	if firing["status"] != "firing" || resolved["status"] != "resolved" || firing["groupKey"] != resolved["groupKey"] || firing["groupKey"] == "" || firing["externalURL"] != "https://ba.example" {
		t.Errorf("firing = %v\nresolved = %v", firing, resolved)
	}
	one := func(m map[string]any) map[string]any { return m["alerts"].([]any)[0].(map[string]any) }
	want := `{"alertname":"BealertedTest","instance":"bealerted","team":"db"}`
	if got, _ := json.Marshal(one(firing)["labels"]); string(got) != want {
		t.Errorf("labels = %s, want %s", got, want)
	}
	annotations := one(firing)["annotations"].(map[string]any)
	if annotations["summary"] != "a=b" || !strings.Contains(annotations["description"].(string), `"ops"`) {
		t.Errorf("annotations = %v", annotations)
	}
	if one(firing)["fingerprint"] != one(resolved)["fingerprint"] || one(firing)["startsAt"] != one(resolved)["startsAt"] {
		t.Errorf("the end is the one of another alert: %v", resolved)
	}

	// Another test is another group: it does not depend on the first one.
	if code, stdout, _ := testReceiver(t, append(config, "--channel", "webhook[1]", "ops")...); code != 0 || stdout != "webhook[1]: sent\n" {
		t.Errorf("code = %d, stdout = %q", code, stdout)
	}
	if all := server.all(); len(all) != 4 || all[3].body["groupKey"] == firing["groupKey"] {
		t.Errorf("%d requests, last = %v", len(all), all[len(all)-1])
	}

	// The channels do not depend on each other. The incident is opened, then closed.
	if code, stdout, _ = testReceiver(t, append(config, "incidents")...); code != 1 || !strings.Contains(stdout, "pagerduty[0]: sent, with the end of the alert\n") ||
		!strings.Contains(stdout, "webhook[0]: failed: the alert is sent, but not its end: HTTP status 400") {
		t.Errorf("code = %d, stdout = %q", code, stdout)
	}
	incidents := server.all()[4:]
	if len(incidents) != 2 || incidents[0].body["event_action"] != "trigger" || incidents[1].body["event_action"] != "resolve" || incidents[0].body["dedup_key"] != incidents[1].body["dedup_key"] {
		t.Errorf("incidents = %v", incidents)
	}
	// Only one attempt, and the end is not sent without the alert.
	before := len(refused.all())
	code, stdout, stderr = testReceiver(t, append(config, "end")...)
	if code != 1 || !strings.HasPrefix(stdout, "webhook[0]: failed: HTTP status 400") || len(refused.all()) != before+1 || strings.Contains(stdout+stderr, "s3cret") {
		t.Errorf("code = %d, stdout = %q, %d requests", code, stdout, len(refused.all())-before)
	}
	if code, stdout, _ := testReceiver(t, append(config, "template")...); code != 1 || !strings.Contains(stdout, "ntfy[0]: failed: invalid template") {
		t.Errorf("code = %d, stdout = %q", code, stdout)
	}

	// Someone who does not receive it is not hidden by those who do.
	numbers := newChatServer(t, chatAnswer(201, "{}"), chatAnswer(400, `{"message": "not a number"}`))
	sms := writeRules(t, t.TempDir(), "am.yml", "route: {receiver: ops}\nreceivers: [{name: ops, sms_configs: [{send_resolved: false, twilio: {account_sid: a, auth_token: b, from: c}, to: '+1, +2', "+numbers.viaProxy(t)+"}]}]\n")
	if code, stdout, _ := testReceiver(t, "--alertmanager-config", sms, "ops"); code != 1 || !strings.HasPrefix(stdout, "sms[0]: failed: sent, but not to all the recipients: HTTP status 400") || !strings.Contains(stdout, "not a number") {
		t.Errorf("code = %d, stdout = %q", code, stdout)
	}

	count := len(server.all())
	for want, args := range map[string][]string{
		`unknown receiver "x", the configuration has: ops, incidents, end, template, nobody, broken`: {"x"},
		`the receiver "nobody" has no channel`:                                                       {"nobody"},
		`the receiver "ops" has no channel "slack[0]", it has: webhook[0], webhook[1]`:               {"--channel", "slack[0]", "ops"},
		"the alert must have a label":                                                                {"--label", "alertname=", "--label", "severity=", "--label", "instance=", "ops"},
		"invalid test: labels:":                                                                      {"--label", "a=\xff", "ops"},
		"invalid test: annotations:":                                                                 {"--annotation", "a=\xff", "ops"},
		"/does/not/exist":                                                                            {"broken"},
	} {
		if code, stdout, stderr := testReceiver(t, append(config, args...)...); code != 1 || stdout != "" || !strings.Contains(stderr, want) {
			t.Errorf("%v: code = %d, stdout = %q, stderr = %q, want %q", args, code, stdout, stderr, want)
		}
	}
	for want, args := range map[string][]string{
		"want name=value":        append(config, "--label", "a", "ops"),
		"invalid --external-url": append(config, "--external-url", "a", "ops"),
		"Usage":                  config,
		"Usage: ":                {"ops"},
		"Usage: ba-tool":         append(config, "ops", "incidents"),
		"not defined":            append(config, "--unknown", "ops"),
	} {
		if code, _, stderr := testReceiver(t, args...); code != 2 || !strings.Contains(stderr, want) {
			t.Errorf("%v: code = %d, stderr = %q, want %q", args, code, stderr, want)
		}
	}
	if code, _, _ := testReceiver(t, "--alertmanager-config", "/does/not/exist", "ops"); code != 1 {
		t.Errorf("no file: code = %d", code)
	}
	if len(server.all()) != count {
		t.Error("an invalid test sends something")
	}
}

func (r *running) test(body string) (int, string) {
	r.t.Helper()
	request, err := http.NewRequest(http.MethodPost, r.url+"/api/ui/v1/receivers/test", strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	return r.do(request)
}

func TestServiceTestReceiver(t *testing.T) {
	server, refused := newChatServer(t), newChatServer(t, chatAnswer(503, "no"))
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", strings.Split(trialFile(server.URL, refused.URL), "  - name: broken")[0])
	s, err := service.New(service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), Version: "1"}, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	for _, tt := range []struct {
		body string
		code int
		want string
	}{
		{`{"receiver": "ops", "labels": {"team": "db"}, "annotations": {"summary": "x"}}`, 200,
			`[{"channel":"webhook[0]","sendResolved":true,"firing":true,"resolved":true,"error":""},{"channel":"webhook[1]","sendResolved":false,"firing":true,"resolved":false,"error":""}]`},
		{`{"receiver": "end", "channel": "webhook[0]"}`, 200, `[{"channel":"webhook[0]","sendResolved":true,"firing":false,"resolved":false,"error":"HTTP status 503`},
		{`{"receiver": "x"}`, 404, `unknown receiver \"x\"`},
		{`{"receiver": "nobody"}`, 400, "has no channel"},
		{`{`, 400, "invalid test"},
		{`{"receiver": "` + strings.Repeat("x", 1<<20) + `"}`, 400, "too large"},
	} {
		if code, body := r.test(tt.body); code != tt.code || !strings.Contains(body, tt.want) {
			t.Errorf("%.60s: %d %s, want %d %s", tt.body, code, body, tt.code, tt.want)
		}
	}
	if first := server.all()[0].raw; !strings.Contains(first, `"team":"db"`) || !strings.Contains(first, `"summary":"x"`) {
		t.Errorf("request = %s", first)
	}
	// A test is not an alert, nor a notification of the metrics.
	if _, body := r.request("GET", "/api/v2/alerts"); strings.TrimSpace(body) != "[]" {
		t.Errorf("alerts = %s", body)
	}
	if !r.metric(`bealerted_receiver_notifications_total{channel="webhook[0]",receiver="ops"} 0`) || !r.metric(`bealerted_receiver_failed_requests_total{channel="webhook[0]",receiver="end"} 0`) {
		t.Error("the tests are counted")
	}
	if logs := r.logs.String(); !strings.Contains(logs, "test notification sent") || !strings.Contains(logs, "test notification not sent") || strings.Contains(logs, "s3cret") {
		t.Errorf("logs = %s", logs)
	}

	// Another site cannot send a test, and a bealerted that only logs refuses it.
	request, err := http.NewRequest(http.MethodPost, r.url+"/api/ui/v1/receivers/test", strings.NewReader(`{"receiver": "ops"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	if code, _ := r.do(request); code != http.StatusForbidden {
		t.Errorf("from another site: %d", code)
	}
	if code, body := startReceiver(t).test(`{"receiver": "team"}`); code != 409 {
		t.Errorf("only logged: %d %s", code, body)
	}
	m := newMetrics(t, nil)
	if code, body := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")}).test(`{}`); code != 409 {
		t.Errorf("only rules: %d %s", code, body)
	}
}
