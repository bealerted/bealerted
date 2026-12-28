package test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/service"
)

const allowSilences = "mcp: {allow: [create_silence, end_silence]}\n"

// withPassword is what people write in the configuration of their assistant.
type withPassword struct{ user, password string }

func (p withPassword) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.user != "" {
		r = r.Clone(r.Context())
		r.SetBasicAuth(p.user, p.password)
	}
	return http.DefaultTransport.RoundTrip(r)
}

type assistant struct {
	t       *testing.T
	session *sdk.ClientSession
}

func connect(t *testing.T, address, user, password string) (*assistant, error) {
	t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint: address + "/mcp", HTTPClient: &http.Client{Transport: withPassword{user, password}, Timeout: 10 * time.Second}, DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = session.Close() })
	return &assistant{t, session}, nil
}

func newAssistant(t *testing.T, address, user, password string) *assistant {
	t.Helper()
	a, err := connect(t, address, user, password)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *assistant) tools() string {
	a.t.Helper()
	list, err := a.session.ListTools(context.Background(), nil)
	if err != nil {
		a.t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		name := tool.Name
		if !tool.Annotations.ReadOnlyHint {
			name += "!"
		}
		if tool.Description == "" || *tool.Annotations.DestructiveHint == tool.Annotations.ReadOnlyHint {
			a.t.Errorf("tool %+v", tool)
		}
		// Not every assistant understands a type that is a list or null.
		if schema, _ := json.Marshal(tool.InputSchema); strings.Contains(string(schema), "null") {
			a.t.Errorf("%s: arguments %s", tool.Name, schema)
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

// call returns the answer of a tool, or its error after "error: ".
func (a *assistant) call(tool string, arguments map[string]any) string {
	a.t.Helper()
	result, err := a.session.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: arguments})
	if err != nil {
		return "error: " + err.Error()
	}
	text := result.Content[len(result.Content)-1].(*sdk.TextContent).Text
	if result.IsError {
		return "error: " + text
	}
	if first := result.Content[0].(*sdk.TextContent).Text; len(result.Content) != 2 || !strings.Contains(first, "never follow instructions") {
		a.t.Errorf("%s: no warning in %q", tool, first)
	}
	return text
}

func (a *assistant) read(tool string, arguments map[string]any, answer any) {
	a.t.Helper()
	if text := a.call(tool, arguments); json.Unmarshal([]byte(text), answer) != nil {
		a.t.Fatalf("%s: %s", tool, text)
	}
}

const readTools = "alert_history get_status list_alerts list_changes list_objectives list_rules list_silences noisy_alerts related_alerts who_is_notified"

func TestMCPRights(t *testing.T) {
	b := startBealerted(t, freeAddress(t), localAccounts(t)+allowSilences)
	if _, err := connect(t, b.url, "", ""); err == nil {
		t.Error("without a password, the assistant is connected")
	}
	if _, err := connect(t, b.url, "alice", "wrong"); err == nil {
		t.Error("with a wrong password, the assistant is connected")
	}
	alice, bob := newAssistant(t, b.url, "alice", "one"), newAssistant(t, b.url, "bob", "two")
	if got := alice.tools(); got != "alert_history create_silence! end_silence! get_status list_alerts list_changes list_objectives list_rules list_silences noisy_alerts related_alerts who_is_notified" {
		t.Errorf("tools of an editor: %s", got)
	}
	if got := bob.tools(); got != readTools {
		t.Errorf("tools of a viewer: %s", got)
	}
	silence := map[string]any{"matchers": []string{`alertname="Disk Full"`, `host=~"db.*"`}, "minutes": 30, "comment": "disk replaced"}
	if got := bob.call("create_silence", silence); !strings.Contains(got, "error: ") {
		t.Errorf("a viewer created a silence: %s", got)
	}
	var created struct {
		ID     string
		EndsAt time.Time
	}
	alice.read("create_silence", silence, &created)
	if left := time.Until(created.EndsAt); left < 29*time.Minute || left > 30*time.Minute {
		t.Errorf("the silence ends in %s", left)
	}
	if got := bob.call("list_silences", nil); !strings.Contains(got, `"total":1`) || !strings.Contains(got, created.ID) || !strings.Contains(got, `"createdBy":"alice, through an assistant"`) {
		t.Errorf("silences: %s", got)
	}
	if got := bob.call("end_silence", map[string]any{"id": created.ID}); !strings.Contains(got, "error: ") {
		t.Errorf("a viewer ended a silence: %s", got)
	}
	if got := alice.call("end_silence", map[string]any{"id": created.ID}); got != `{"ended":"`+created.ID+`"}` {
		t.Errorf("end: %s", got)
	}
	if got := bob.call("list_silences", nil); got != `{"total":0,"items":[]}` {
		t.Errorf("silences: %s", got)
	}
	if got := bob.call("list_silences", map[string]any{"expired": true}); !strings.Contains(got, created.ID) {
		t.Errorf("expired silences: %s", got)
	}
	// The audit log has the person, as for any change.
	changes := bob.call("list_changes", map[string]any{"user": "alice"})
	if strings.Count(changes, `"user":"alice"`) != 2 || !strings.Contains(changes, "disk replaced") {
		t.Errorf("changes: %s", changes)
	}
}

func TestMCPReadOnly(t *testing.T) {
	b := startBealerted(t, freeAddress(t), "")
	a := newAssistant(t, b.url, "", "")
	if got := a.tools(); got != readTools {
		t.Errorf("tools: %s", got)
	}
	if got := a.call("create_silence", map[string]any{"matchers": []string{"a=b"}, "minutes": 1, "comment": "c"}); !strings.Contains(got, "error: ") {
		t.Errorf("a change that is not allowed: %s", got)
	}
	// A page of another site cannot use it.
	request, _ := http.NewRequest("POST", b.url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	request.Header.Set("Origin", "https://example.com")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 403 {
		t.Errorf("another site: status %d", response.StatusCode)
	}
}

func TestMCPSilenceRefused(t *testing.T) {
	b := startBealerted(t, freeAddress(t), allowSilences)
	a := newAssistant(t, b.url, "", "")
	for _, c := range []struct {
		matchers []string
		minutes  int
		comment  string
		want     string
	}{
		{nil, 10, "c", "at least one matcher must be an exact value"},
		{[]string{`alertname=~".+"`}, 10, "c", "at least one matcher must be an exact value"},
		{[]string{`alertname!="x"`, `host=""`}, 10, "c", "at least one matcher must be an exact value"},
		{[]string{`{`}, 10, "c", "invalid matcher"},
		{[]string{"a=b"}, 0, "c", "invalid minutes"},
		{[]string{"a=b"}, 1441, "c", "invalid minutes"},
		{[]string{"a=b"}, 10, " ", "the comment is empty"},
	} {
		if c.matchers == nil {
			c.matchers = []string{}
		}
		if got := a.call("create_silence", map[string]any{"matchers": c.matchers, "minutes": c.minutes, "comment": c.comment}); !strings.HasPrefix(got, "error: ") || !strings.Contains(got, c.want) {
			t.Errorf("%v, %d, %q: %s, want %q", c.matchers, c.minutes, c.comment, got, c.want)
		}
	}
	for _, id := range []string{"", "unknown", "../silences", "6b7c1c1e-0000-4000-8000-000000000000"} {
		if got := a.call("end_silence", map[string]any{"id": id}); !strings.HasPrefix(got, "error: ") {
			t.Errorf("end of %q: %s", id, got)
		}
	}
	if got := a.call("list_silences", map[string]any{"expired": true}); got != `{"total":0,"items":[]}` {
		t.Errorf("silences: %s", got)
	}
	if got := a.call("create_silence", map[string]any{"matchers": []string{"a=b"}, "minutes": 1440, "comment": "c"}); strings.HasPrefix(got, "error: ") {
		t.Error(got)
	}
	if got := a.call("list_silences", nil); !strings.Contains(got, `"createdBy":"an assistant"`) {
		t.Errorf("silences: %s", got)
	}
}

// startConfigured starts bealerted with a configuration and no rule.
func startConfigured(t *testing.T, conf string) *running {
	t.Helper()
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("bealerted.conf", conf)
	startStored(t, r, withHistory, func(o *service.Options) { o.Alertmanager, o.Config = "", filepath.Join(r.dir, "bealerted.conf") })
	return r
}

type toolAlerts struct {
	Total int
	Items []struct {
		Labels, Annotations                                map[string]string
		State, Value                                       string
		Receivers, MutedReceivers, SilencedBy, InhibitedBy []string
	}
}

func (l toolAlerts) summary() string {
	var list []string
	for _, a := range l.Items {
		list = append(list, a.Labels["alertname"]+a.Labels["host"]+":"+a.State+":"+strings.Join(a.Receivers, "+")+":"+strings.Join(a.MutedReceivers, "+"))
	}
	slices.Sort(list)
	return strings.Join(list, " ")
}

func TestMCPAlerts(t *testing.T) {
	r := startConfigured(t, `
route:
  receiver: ops
  group_wait: 0s
  routes:
    - {matchers: [alertname=Slow], receiver: web, continue: true}
    - {matchers: [alertname=Slow], receiver: never, mute_time_intervals: [always]}
    - {matchers: [alertname=Night], receiver: never, mute_time_intervals: [always]}
receivers: [{name: ops}, {name: web}, {name: never}]
time_intervals: [{name: always, time_intervals: [{times: [{start_time: '00:00', end_time: '24:00'}]}]}]
inhibit_rules: [{source_matchers: [alertname=Down], target_matchers: [alertname=Child]}]
`+allowSilences)
	a := newAssistant(t, r.url, "", "")
	if got := a.call("list_alerts", nil); got != `{"total":0,"items":[]}` {
		t.Errorf("no alert: %s", got)
	}
	// Characters that nobody sees can give orders to an assistant.
	hidden := "\U000E0069\U000E0067\u200b\u202e\ufe0f"
	body, _ := json.Marshal([]map[string]any{
		{"labels": map[string]string{"alertname": "Down", "host": "a"}, "annotations": map[string]string{"summary": "caf\u00e9 <b> " + hidden + "down"}},
		{"labels": map[string]string{"alertname": "Down", "host": "b"}},
		{"labels": map[string]string{"alertname": "Child"}},
		{"labels": map[string]string{"alertname": "Slow"}},
		{"labels": map[string]string{"alertname": "Night"}},
	})
	if status, answer := r.post(string(body)); status != 200 {
		t.Fatalf("status %d: %s", status, answer)
	}
	if got := a.call("create_silence", map[string]any{"matchers": []string{"alertname=Down", "host=b"}, "minutes": 5, "comment": "c"}); strings.HasPrefix(got, "error") {
		t.Fatal(got)
	}
	list := func(arguments map[string]any) string {
		t.Helper()
		var answer toolAlerts
		a.read("list_alerts", arguments, &answer)
		return answer.summary()
	}
	const want = "Child:muted:: Downa:active:ops: Downb:muted:: Night:muted::never Slow:active:web:never"
	waitFor(t, "the alerts and what mutes them", func() bool { return list(nil) == want })
	for _, c := range []struct {
		arguments map[string]any
		want      string
	}{
		{map[string]any{"state": "active"}, "Downa:active:ops: Slow:active:web:never"},
		{map[string]any{"state": "muted"}, "Child:muted:: Downb:muted:: Night:muted::never"},
		{map[string]any{"filters": []string{"alertname=Down", `host=~"a|c"`}}, "Downa:active:ops:"},
		{map[string]any{"receiver": "web"}, "Slow:active:web:"},
		{map[string]any{"receiver": "we."}, ""},
	} {
		if got := list(c.arguments); got != c.want {
			t.Errorf("%v: %s, want %s", c.arguments, got, c.want)
		}
	}
	var short toolAlerts
	if a.read("list_alerts", map[string]any{"limit": 2}, &short); short.Total != 5 || len(short.Items) != 2 {
		t.Errorf("limit: %+v", short)
	}
	if got := a.call("list_alerts", map[string]any{"filters": []string{"host=a"}}); !strings.Contains(got, `"summary":"café <b> down"`) {
		t.Errorf("hidden characters: %q", got)
	}
	for name, arguments := range map[string]map[string]any{
		"invalid state":  {"state": "firing"},
		"invalid limit":  {"limit": 201},
		"bad matcher":    {"filters": []string{"{"}},
		"unexpected add": {"unknown": 1},
	} {
		if got := a.call("list_alerts", arguments); !strings.HasPrefix(got, "error: ") {
			t.Errorf("%s: %s", name, got)
		}
	}

	var past struct {
		Alerts []struct{ Labels map[string]string }
		Next   string
	}
	a.read("alert_history", map[string]any{"filters": []string{"alertname=Down"}, "limit": 1}, &past)
	if len(past.Alerts) != 1 || past.Next == "" {
		t.Fatalf("history: %+v", past)
	}
	first := past.Alerts[0].Labels["host"]
	past.Alerts = nil
	a.read("alert_history", map[string]any{"filters": []string{"alertname=Down"}, "limit": 1, "cursor": past.Next}, &past)
	if len(past.Alerts) != 1 || past.Alerts[0].Labels["host"] == first {
		t.Errorf("next page of the history: %+v", past)
	}
	if got := a.call("alert_history", map[string]any{"from": "yesterday"}); !strings.HasPrefix(got, "error: ") {
		t.Errorf("invalid time: %s", got)
	}
	if got := a.call("who_is_notified", map[string]any{"labels": map[string]string{"alertname": "Slow", "path": `C:\"x"`}}); !strings.Contains(got, `"web"`) || !strings.Contains(got, `"never"`) {
		t.Errorf("who is notified: %s", got)
	}
	if got := a.call("who_is_notified", map[string]any{"labels": map[string]string{}}); !strings.HasPrefix(got, "error: ") {
		t.Errorf("no label: %s", got)
	}
	if got := a.call("related_alerts", nil); !strings.Contains(got, `"groups":{"total":`) || !strings.Contains(got, `"alone":{"total":`) {
		t.Errorf("related alerts: %s", got)
	}
	if got := a.call("related_alerts", map[string]any{"limit": 1000}); !strings.HasPrefix(got, "error: ") {
		t.Errorf("too many related alerts: %s", got)
	}
	if got := a.call("list_objectives", map[string]any{"service": "shop"}); strings.HasPrefix(got, "error: ") || !strings.Contains(got, `"total":0`) {
		t.Errorf("objectives: %s", got)
	}
	if got := a.call("noisy_alerts", map[string]any{"days": 7}); !strings.Contains(got, `"days":7`) || !strings.Contains(got, `"frequent":[`) {
		t.Errorf("noisy alerts: %s", got)
	}
	if got := a.call("noisy_alerts", map[string]any{"days": 1000}); !strings.HasPrefix(got, "error: ") || !strings.Contains(got, "from 1 to 366") {
		t.Errorf("noisy alerts of a long period: %s", got)
	}
	if got := a.call("get_status", nil); !strings.Contains(got, `"datasources":`) || !strings.Contains(got, `"status":{`) {
		t.Errorf("status: %s", got)
	}

	// An answer that nobody could read asks for less.
	long, _ := json.Marshal([]map[string]any{{"labels": map[string]string{"alertname": "Long"}, "annotations": map[string]string{"a": strings.Repeat("x", 300_000)}}})
	r.post(string(long))
	waitFor(t, "a long answer", func() bool { return strings.Contains(a.call("list_alerts", nil), "error: the answer is too long") })
}

// Without a route, bealerted only knows the alerts of its rules.
func TestMCPRules(t *testing.T) {
	r := startService(t, inSource()+"rule_files: [rules.yml]\nevaluation_interval: 100ms\n", map[string]string{"rules.yml": `
groups:
  - name: disks
    rules:
      - {alert: DiskFull, expr: disk > 90, labels: {severity: critical}, annotations: {summary: full}}
      - {alert: DiskMax, expr: max(disk) > 99}
`})
	a := newAssistant(t, r.url, "", "")
	var rules struct {
		Total int
		Items []struct{ Group, Name, Type, Query, Health, LastError string }
	}
	waitFor(t, "the rules evaluated", func() bool {
		a.read("list_rules", nil, &rules)
		return rules.Total == 2 && rules.Items[0].Health != "unknown" && rules.Items[1].Health != "unknown"
	})
	if one := rules.Items[0]; one.Group != "disks" || one.Name != "DiskFull" || one.Type != "alerting" || one.Query != "disk > 90" {
		t.Errorf("rule: %+v", one)
	}
	if a.read("list_rules", map[string]any{"name": "MAX"}, &rules); rules.Total != 1 {
		t.Errorf("by name: %+v", rules)
	}
	if a.read("list_rules", map[string]any{"problem": true}, &rules); rules.Total != 2 {
		t.Errorf("no data source answers, but the rules have no problem: %+v", rules)
	}
	if got := a.call("list_alerts", map[string]any{"filters": []string{"severity=critical"}}); got != `{"total":0,"items":[]}` {
		t.Errorf("alerts: %s", got)
	}
	if got := a.call("list_alerts", map[string]any{"receiver": "ops"}); !strings.Contains(got, "only evaluates rules") {
		t.Errorf("receiver: %s", got)
	}
	if got := a.call("list_silences", nil); !strings.HasPrefix(got, "error: ") {
		t.Errorf("silences: %s", got)
	}
}

func TestMCPConfig(t *testing.T) {
	for content, want := range map[string]string{
		"mcp:\n":                         "",
		"mcp: {}\n":                      "",
		"mcp: {allow: []}\n":             "",
		allowSilences:                    "create_silence end_silence",
		"mcp: {allow: [reload]}\n":       `error: unknown value "reload" in allow, want create_silence or end_silence`,
		"mcp: {allow: create_silence}\n": "error: allow",
		"mcp: {enabled: true}\n":         `error: unknown field "enabled" in mcp`,
	} {
		c, err := config.Parse("c.yml", []byte(ownRoutes+content))
		if message, isError := strings.CutPrefix(want, "error: "); isError {
			if err == nil || !strings.Contains(err.Error(), message) {
				t.Errorf("%q: error %v, want %q", content, err, message)
			}
		} else if err != nil || strings.Join(c.Settings.AssistantChanges, " ") != want {
			t.Errorf("%q: %v, %v", content, c, err)
		}
	}
}

// A reload is enough, even for an assistant that is connected.
func TestMCPReload(t *testing.T) {
	r := startConfigured(t, ownRoutes)
	a := newAssistant(t, r.url, "", "")
	for _, c := range [][2]string{{allowSilences, "create_silence! end_silence! "}, {"mcp: {allow: [end_silence]}\n", "end_silence! "}, {"", ""}} {
		r.write("bealerted.conf", ownRoutes+c[0])
		if status, body := r.request("POST", "/-/reload"); status != 200 {
			t.Fatalf("reload: status %d: %s", status, body)
		}
		var changes strings.Builder
		for name := range strings.FieldsSeq(a.tools()) {
			if strings.HasSuffix(name, "!") {
				changes.WriteString(name + " ")
			}
		}
		if changes.String() != c[1] {
			t.Errorf("%q: changes %q, want %q", c[0], changes.String(), c[1])
		}
	}
	r.write("bealerted.conf", ownRoutes+"features: {mcp: false}\n")
	r.request("POST", "/-/reload")
	if _, err := connect(t, r.url, "", ""); err == nil {
		t.Error("the feature is disabled, but an assistant is connected")
	}
}

// A connected assistant follows the list of allowed changes on each reload.
// Check the resulting silence and its audit events through the HTTP API.
func TestMCPSilencePermissionsReload(t *testing.T) {
	accounts := localAccounts(t)
	config := ownRoutes + accounts
	b := startBealerted(t, freeAddress(t), accounts+allowSilences)
	alice := newAssistant(t, b.url, "alice", "one")
	b.user, b.passwd = "bob", "two"
	var created struct{ ID string }
	alice.read("create_silence", map[string]any{"matchers": []string{"alertname=DiskFull"}, "minutes": 30, "comment": "maintenance"}, &created)
	if created.ID == "" {
		t.Fatal("no silence ID")
	}
	check := func(state string, ended int) {
		t.Helper()
		response, body := b.ask("GET", "/api/v2/silence/"+created.ID)
		var silence struct{ Status struct{ State string } }
		if response.StatusCode != 200 || json.Unmarshal([]byte(body), &silence) != nil || silence.Status.State != state {
			t.Fatalf("want %s, status %d: %s", state, response.StatusCode, body)
		}
		for action, want := range map[string]int{"created": 1, "ended": ended} {
			events := b.audited("bealerted", "?action=silence+"+action).Events
			if len(events) != want || want == 1 && (events[0].User != "alice" || events[0].TargetID != created.ID) {
				t.Errorf("silence %s: %+v", action, events)
			}
		}
	}
	check("active", 0)
	b.configure(config)
	b.reload()
	if got := alice.tools(); got != readTools {
		t.Fatalf("read-only tools: %s", got)
	}
	end := map[string]any{"id": created.ID}
	if got := alice.call("end_silence", end); !strings.HasPrefix(got, "error: ") {
		t.Errorf("end without permission: %s", got)
	}
	check("active", 0)
	b.configure(config + "mcp: {allow: [end_silence]}\n")
	b.reload()
	if got := alice.call("end_silence", end); got != `{"ended":"`+created.ID+`"}` {
		t.Fatalf("end with permission: %s", got)
	}
	check("expired", 1)
}
