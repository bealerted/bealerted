package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
)

// steps describes the requests, with their bodies.
func (s *chatServer) steps() []string {
	var list []string
	for _, r := range s.all() {
		body := ""
		if r.body != nil {
			data, _ := json.Marshal(r.body)
			body = " " + strings.ReplaceAll(string(data), groupID, "GROUP")
		}
		list = append(list, r.method+" "+strings.ReplaceAll(r.uri, groupID, "GROUP")+body)
	}
	return list
}

func wantSteps(t *testing.T, server *chatServer, want ...string) {
	t.Helper()
	if got := server.steps(); !reflect.DeepEqual(got, want) {
		t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestOpsgenieUpdate(t *testing.T) {
	ok := chatAnswer(202, "{}")
	server := newChatServer(t, ok, chatAnswer(500, ""), ok)
	n := newChatNotifier(t, "opsgenie_configs: [{api_url: '"+server.URL+"', api_key: a, message: m, description: d, source: s, update_alerts: true}]")
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	// The second attempt does not open the alert again.
	update := `PUT /v2/alerts/GROUP/message?identifierType=alias {"message":"m"}`
	want := []string{
		`POST /v2/alerts {"alias":"GROUP","description":"d","details":{"team":"db"},"message":"m","source":"s"}`, update, update,
		`PUT /v2/alerts/GROUP/description?identifierType=alias {"description":"d"}`,
	}
	wantSteps(t, server, want...)
	n.notification.Alerts = n.notification.Alerts[1:]
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	wantSteps(t, server, append(want, `POST /v2/alerts/GROUP/close?identifierType=alias {"source":"s"}`)...)
}

func TestLongEvents(t *testing.T) {
	const long = `{{ range .Alerts }}{{ printf "%0300000d" 1 }}{{ end }}`
	server := newChatServer(t)
	n := newChatNotifier(t, "pagerduty_configs: [{url: '"+server.URL+"', routing_key: a, details: {a: '"+long+"'}}]")
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	details := server.all()[0].body["payload"].(map[string]any)["custom_details"].(map[string]any)
	if text, _ := details["error"].(string); len(details) != 1 || !strings.Contains(text, "maximum size of 512KB") || !strings.Contains(n.logs.String(), "too long for PagerDuty") {
		t.Errorf("%d details, error = %q", len(details), text)
	}

	server = newChatServer(t)
	n = newChatNotifier(t, "incidentio_configs: [{url: '"+server.URL+"', alert_source_token: a}]")
	for i, a := range n.notification.Alerts {
		one := a.Alert
		one.Annotations = model.LabelSet{"long": model.LabelValue(strings.Repeat("x", 300_000))}
		n.notification.Alerts[i] = alert.New(one, time.Now(), false)
	}
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	body := server.all()[0].body
	if len(body["alerts"].([]any)) != 1 || body["truncatedAlerts"] != 1.0 || !strings.Contains(n.logs.String(), "only its first alert") {
		t.Errorf("%d alerts, truncated = %v", len(body["alerts"].([]any)), body["truncatedAlerts"])
	}
}

func TestJira(t *testing.T) {
	const (
		none     = `{"issues": []}`
		open     = `{"issues": [{"key": "OPS-1", "fields": {"status": {"name": "To do", "statusCategory": {"key": "new"}}}}, {"key": "OPS-2"}]}`
		done     = `{"issues": [{"key": "OPS-1", "fields": {"status": {"name": "Done", "statusCategory": {"key": "done"}}}}]}`
		moves    = `{"transitions": [{"id": "1", "name": "Close"}, {"id": "2", "name": "Reopen"}]}`
		fields   = `"issuetype":{"name":"Bug"},"labels":["ALERT{GROUP}","db"],"priority":{"name":"High"},"project":{"key":"OPS"},"summary":"s"`
		create   = `POST /rest/api/2/issue {"fields":{"customfield_1":{"value":"firing"},"description":"d",` + fields + `}}`
		update   = `PUT /rest/api/2/issue/OPS-1 {"fields":{"customfield_1":{"value":"firing"},"description":"d",` + fields + `}}`
		list     = `GET /rest/api/2/issue/OPS-1/transitions`
		settings = `project: OPS, issue_type: Bug, summary: s, labels: ['{{ .GroupLabels.team }}'], priority: High, fields: {customfield_1: {value: '{{ .Status }}'}}, `
	)
	search := func(more string) string {
		jql, _ := json.Marshal(more + ` and project="OPS" and labels="ALERT{GROUP}" order by status ASC,resolutiondate DESC`)
		return `POST /rest/api/2/search {"fields":["status"],"jql":` + string(jql) + `,"maxResults":2}`
	}
	move := func(id string) string { return `POST ` + list[4:] + ` {"transition":{"id":"` + id + `"}}` }
	active := search("statusCategory != Done")
	all := `description: d, resolve_transition: Close, reopen_transition: Reopen, reopen_duration: 1h, wont_fix_resolution: "Won't do"`
	wontFix := `(resolution is EMPTY or resolution != "Won't do") and `
	resolved := strings.NewReplacer(`"firing"`, `"resolved"`)
	for name, tt := range map[string]struct {
		settings string
		resolved bool
		answers  []string // With a status before, if it is not 200.
		want     []string
		err      string
	}{
		"create":           {"description: d", false, []string{none, "201 {}"}, []string{active, create}, ""},
		"no description":   {"description: ''", false, []string{none, "201 {}"}, []string{active, strings.Replace(create, `"description":"d",`, "", 1)}, ""},
		"update":           {"description: d", false, []string{open, "204 "}, []string{active, update}, ""},
		"update of a part": {"description: {template: d, enable_update: false}", false, []string{open, "204 "}, []string{active, strings.Replace(update, `"description":"d",`, "", 1)}, ""},
		"nothing to close": {"description: d", true, []string{none}, []string{active}, ""},
		"no transition":    {"description: d", true, []string{open, "204 "}, []string{active, resolved.Replace(update)}, ""},
		"close": {all, true, []string{open, "204 ", moves, "204 "}, []string{
			search(wontFix + "statusCategory != Done"), resolved.Replace(update), list, move("1"),
		}, ""},
		"reopen": {all, false, []string{done, "204 ", moves, "204 "}, []string{
			search(wontFix + "(resolutiondate is EMPTY OR resolutiondate >= -60m)"), update, list, move("2"),
		}, ""},
		"still open":         {all, false, []string{open, "204 "}, []string{search(wontFix + "(resolutiondate is EMPTY OR resolutiondate >= -60m)"), update}, ""},
		"unknown transition": {"description: d, resolve_transition: Fix", true, []string{open, "204 ", moves}, []string{active, resolved.Replace(update), list}, `the issue OPS-1 has no transition "Fix"`},
		"again":              {"description: d", false, []string{none, "503 ", open, "204 "}, []string{active, create, active, update}, ""},
		"refused":            {"description: d", false, []string{none, `400 {"errors": {"project": "unknown"}}`}, []string{active, create}, `creation of the issue: HTTP status 400 Bad Request: {"errors": {"project": "unknown"}}`},
		"proxy":              {"description: d", false, []string{"<html>", none, "201 {}"}, []string{active, active, create}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var answers []func(w http.ResponseWriter)
			for _, answer := range tt.answers {
				status := 200
				if _, err := fmt.Sscanf(answer, "%d ", &status); err == nil {
					answer = answer[4:]
				}
				answers = append(answers, chatAnswer(status, answer))
			}
			server := newChatServer(t, answers...)
			n := newChatNotifier(t, "jira_configs: [{api_url: '"+server.URL+"/rest/api/2', "+settings+tt.settings+"}]")
			if tt.resolved {
				n.notification.Alerts = n.notification.Alerts[1:]
			}
			if err := n.send(5 * time.Second); tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Errorf("error = %v, want %q", err, tt.err)
			}
			wantSteps(t, server, tt.want...)
		})
	}

	// Jira Cloud has another search, and the version 3 another format of description.
	for settings, want := range map[string]string{
		"api_url: 'SERVER/rest/api/2', api_type: cloud":      "/rest/api/3/search/jql",
		"api_url: 'SERVER/rest/api/3', api_type: cloud":      "/rest/api/3/search/jql",
		"api_url: 'SERVER/rest/api/3', api_type: datacenter": "/rest/api/3/search",
		"api_url: 'https://me.atlassian.net/rest/api/2/', P": "/rest/api/3/search/jql",
		"api_url: 'https://me.example.org/rest/api/2/', P":   "/rest/api/2/search",
	} {
		server := newChatServer(t, chatAnswer(200, none), chatAnswer(201, "{}"))
		settings = strings.NewReplacer("SERVER", server.URL, ", P", ", "+server.viaProxy(t)).Replace(settings)
		n := newChatNotifier(t, `jira_configs: [{`+settings+`, project: a, issue_type: b, description: '{"type": "doc", "version": 1}'}]`)
		if err := n.send(5 * time.Second); err != nil {
			t.Errorf("%s: %v", settings, err)
			continue
		}
		requests := server.all()
		if requests[0].uri != want {
			t.Errorf("%s: search = %s, want %s", settings, requests[0].uri, want)
		}
		_, structured := requests[1].body["fields"].(map[string]any)["description"].(map[string]any)
		if structured != strings.Contains(settings, "api/3") {
			t.Errorf("%s: body = %v", settings, requests[1].body)
		}
	}
}

func TestWeChat(t *testing.T) {
	const (
		login = "GET /cgi-bin/gettoken?corpid=c&corpsecret=secret"
		body  = ` {"agentid":"1","markdown":{"content":""},"msgtype":"text","safe":"0","text":{"content":"firing"},"touser":"db"}`
	)
	send := func(token string) string { return "POST /cgi-bin/message/send?access_token=" + token + body }
	token := func(text string) func(w http.ResponseWriter) {
		return chatAnswer(200, `{"errcode": 0, "access_token": "`+text+`"}`)
	}
	ok := chatAnswer(200, `{"errcode": 0, "errmsg": "ok"}`)
	server := newChatServer(t, token("TOKEN1"), ok, ok, chatAnswer(200, `{"errcode": 42001, "errmsg": "expired"}`), token("TOKEN2"), ok,
		chatAnswer(200, `{"errcode": -1}`), ok, chatAnswer(200, `{"errcode": 81013, "errmsg": "no user"}`))
	n := newChatNotifier(t, "wechat_configs: [{api_url: '"+server.URL+"/cgi-bin', api_secret: secret, corp_id: c, agent_id: 1, to_user: '{{ .GroupLabels.team }}', message: '{{ .Status }}'}]")
	for i, want := range [][]string{
		{login, send("TOKEN1")}, {send("TOKEN1")}, {send("TOKEN1"), login, send("TOKEN2")}, {send("TOKEN2"), send("TOKEN2")}, {send("TOKEN2")},
	} {
		before := len(server.all())
		err := n.send(5 * time.Second)
		if i < 4 && err != nil || i == 4 && (err == nil || !strings.Contains(err.Error(), "refused by WeChat: no user (81013) (attempts: 1)")) {
			t.Errorf("notification %d: error = %v", i, err)
		}
		if got := server.steps()[before:]; !reflect.DeepEqual(got, want) {
			t.Errorf("notification %d:\n%s\nwant:\n%s", i, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	if strings.Contains(n.logs.String(), "secret") || strings.Contains(n.logs.String(), "TOKEN1") {
		t.Errorf("secret in the logs: %s", n.logs)
	}

	server = newChatServer(t, token("T"), ok)
	n = newChatNotifier(t, "wechat_configs: [{api_url: '"+server.URL+"', api_secret: s, corp_id: c, message: '{{ .Status }}', message_type: markdown}]")
	if err := n.send(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if got := server.steps()[1]; !strings.HasSuffix(got, ` {"markdown":{"content":"firing"},"msgtype":"markdown","safe":"0","text":{"content":""}}`) {
		t.Error(got)
	}

	for answer, want := range map[string]string{
		`{"errcode": 40013, "errmsg": "invalid corpid"}`: "refused by WeChat: invalid corpid (40013)",
		`{}`: "gives no token",
	} {
		server := newChatServer(t, chatAnswer(200, answer))
		n := newChatNotifier(t, "wechat_configs: [{api_url: '"+server.URL+"', api_secret: s, corp_id: c}]")
		if err := n.send(5 * time.Second); err == nil || !strings.Contains(err.Error(), want) || len(server.all()) != 1 {
			t.Errorf("error = %v, want %s", err, want)
		}
	}
}

func snsAnswer(status int, content string) func(w http.ResponseWriter) {
	return chatAnswer(status, content, "Content-Type", "text/xml")
}

func TestSNS(t *testing.T) {
	// Nothing comes from the real settings of the machine.
	for _, variable := range os.Environ() {
		if name, _, _ := strings.Cut(variable, "="); strings.HasPrefix(name, "AWS_") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	published := snsAnswer(200, `<PublishResponse><PublishResult><MessageId>1</MessageId></PublishResult></PublishResponse>`)
	refused := func(status int, code string) func(w http.ResponseWriter) {
		return snsAnswer(status, "<ErrorResponse><Error><Type>Sender</Type><Code>"+code+"</Code><Message>why</Message></Error></ErrorResponse>")
	}
	const keys = "sigv4: {region: eu-west-3, access_key: KEY, secret_key: secret}"
	send := func(settings string, answers ...func(w http.ResponseWriter)) (*chatServer, *chatNotifier, error) {
		t.Helper()
		server := newChatServer(t, answers...)
		n := newChatNotifier(t, "sns_configs: [{"+strings.NewReplacer("SERVER", server.URL, "PROXY", server.viaProxy(t)).Replace(settings)+"}]")
		err := n.send(5 * time.Second)
		if strings.Contains(n.logs.String()+fmt.Sprint(err), "secret") {
			t.Errorf("secret in the logs: %v %s", err, n.logs)
		}
		return server, n, err
	}
	check := func(settings string, want map[string]any) chatRequest {
		t.Helper()
		server, _, err := send(settings, published)
		if err != nil {
			t.Fatalf("%s: %v", settings, err)
		}
		r := server.all()[0]
		for name, value := range want {
			if got := r.body[name]; !reflect.DeepEqual(got, value) {
				t.Errorf("%s: %s = %.200v, want %v", settings, name, got, value)
			}
		}
		return r
	}

	r := check("topic_arn: 'arn:{{ .GroupLabels.team }}', api_url: SERVER, subject: \"a\\n {{ .Status }}\", message: '{{ .Status }}', attributes: {'{{ .Status }}': '{{ len .Alerts }}'}, "+keys, map[string]any{
		"Action": "Publish", "TopicArn": "arn:db", "Subject": "a firing", "Message": "firing", "MessageGroupId": nil, "MessageDeduplicationId": nil,
		"MessageAttributes.entry.1.Name": "firing", "MessageAttributes.entry.1.Value.DataType": "String", "MessageAttributes.entry.1.Value.StringValue": "2",
	})
	if auth := r.header.Get("Authorization"); !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=KEY/") || !strings.Contains(auth, "/eu-west-3/sns/aws4_request") {
		t.Errorf("authorization = %q", auth)
	}
	// Amazon refuses a message with an empty attribute.
	check("topic_arn: a, api_url: SERVER, attributes: {severity: '{{ .CommonLabels.none }}', '{{ .CommonLabels.none }}': x, team: db}, "+keys, map[string]any{
		"MessageAttributes.entry.1.Name": "team", "MessageAttributes.entry.2.Name": nil,
	})
	// Without api_url, the address is the one of the region.
	if r := check("phone_number: '+331', message: '{{ printf \"%01700d\" 1 }}', PROXY, "+keys, map[string]any{
		"PhoneNumber": "+331", "Message": strings.Repeat("0", 1597) + "…", "MessageAttributes.entry.1.Name": "truncated", "MessageAttributes.entry.1.Value.StringValue": "true",
	}); r.uri != "/" {
		t.Errorf("address = %s", r.uri)
	}
	check("target_arn: t, subject: '', api_url: SERVER, "+keys, map[string]any{"TargetArn": "t", "Subject": nil})
	check("target_arn: t, subject: '{{ printf \"%0120d\" 1 }}', api_url: SERVER, "+keys, map[string]any{"Subject": strings.Repeat("0", 98) + "…"})

	// A topic without duplicates must not remove the next notifications.
	var ids []any
	server := newChatServer(t, published)
	n := newChatNotifier(t, "sns_configs: [{topic_arn: a.fifo, api_url: '"+server.URL+"', "+keys+"}]")
	for range 2 {
		if err := n.send(5 * time.Second); err != nil {
			t.Fatal(err)
		}
	}
	n.notification.Alerts[0].EndsAt = n.notification.Alerts[1].EndsAt
	for range 2 {
		if err := n.send(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		n.notification.Alerts = n.notification.Alerts[1:]
	}
	for _, r := range server.all() {
		if r.body["MessageGroupId"] != groupID {
			t.Errorf("group = %v", r.body["MessageGroupId"])
		}
		ids = append(ids, r.body["MessageDeduplicationId"])
	}
	if ids[0] == nil || ids[0] != ids[1] || ids[0] == ids[2] || ids[2] == ids[3] {
		t.Errorf("identifiers = %v", ids)
	}

	// Nor the next summary, whose alerts may be the same.
	ids, n.notification.Alerts, n.notification.Reason = nil, nil, dispatch.LimitReached
	n.notification.GroupKey, n.notification.GroupLabels = "limit/ops/sns[0]", model.LabelSet{}
	for _, resolved := range []int{3, 3, 7} {
		n.notification.Summary = &dispatch.Summary{Limit: alertmanager.Limit{Messages: 10, Within: time.Minute, Summary: time.Minute}, Messages: resolved, Resolved: resolved}
		if err := n.send(5 * time.Second); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range server.all()[4:] {
		ids = append(ids, r.body["MessageDeduplicationId"])
	}
	if ids[0] != ids[1] || ids[0] == ids[2] {
		t.Errorf("identifiers of the summaries = %v", ids)
	}

	for _, tt := range []struct {
		answers  []func(w http.ResponseWriter)
		attempts int
		err      string
	}{
		{[]func(w http.ResponseWriter){refused(500, "InternalError"), published}, 2, ""},
		{[]func(w http.ResponseWriter){refused(400, "Throttling"), published}, 2, ""},
		// The message is sent, even if its answer cannot be read.
		{[]func(w http.ResponseWriter){snsAnswer(200, "<Publish")}, 1, ""},
		{[]func(w http.ResponseWriter){refused(404, "NotFound")}, 1, "refused by AWS: NotFound: why (attempts: 1)"},
	} {
		server, _, err := send("topic_arn: a, api_url: SERVER, "+keys, tt.answers...)
		if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) || len(server.all()) != tt.attempts {
			t.Errorf("error = %v, want %q, after %d attempts", err, tt.err, len(server.all()))
		}
	}
	if _, _, err := send("topic_arn: a, sigv4: {access_key: a, secret_key: b}"); err == nil || !strings.Contains(err.Error(), "the region is missing") {
		t.Errorf("no region: error = %v", err)
	}

	// The settings of AWS, then a role.
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "ENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	if auth := check("topic_arn: a, api_url: SERVER", nil).header.Get("Authorization"); !strings.Contains(auth, "Credential=ENV/") || !strings.Contains(auth, "/us-east-1/") {
		t.Errorf("authorization = %q", auth)
	}
	role := newChatServer(t, snsAnswer(200, `<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>ROLE</AccessKeyId><SecretAccessKey>b</SecretAccessKey>
		<SessionToken>c</SessionToken><Expiration>2100-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`), refused(403, "AccessDenied"))
	t.Setenv("AWS_ENDPOINT_URL_STS", role.URL)
	const assume = "topic_arn: a, api_url: SERVER, sigv4: {role_arn: 'arn:role', external_id: e, session_name: me, tags: {a: b}}"
	if auth := check(assume, nil).header.Get("Authorization"); !strings.Contains(auth, "Credential=ROLE/") {
		t.Errorf("authorization = %q", auth)
	}
	body := role.all()[0].body
	for name, want := range map[string]string{"RoleArn": "arn:role", "ExternalId": "e", "RoleSessionName": "me", "Tags.member.1.Key": "a", "Tags.member.1.Value": "b"} {
		if body[name] != want {
			t.Errorf("%s = %v, want %s", name, body[name], want)
		}
	}
	if server, _, err := send(assume, published); err == nil || !strings.Contains(err.Error(), "refused by AWS: AccessDenied: why") || len(server.all()) != 0 {
		t.Errorf("role refused: error = %v", err)
	}

	// The certificates of the AWS configuration need its own client.
	check("topic_arn: a, use_aws_http_client: true, PROXY", nil)
}
