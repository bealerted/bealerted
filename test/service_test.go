package test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/service"
)

// metricServer is a data source where each expression has its own answer. An
// expression without an answer has no result, and "error" fails.
type metricServer struct {
	*httptest.Server
	mu      sync.Mutex
	hosts   map[string][]string
	queries []string
	// times are the distinct times of the queries.
	times map[string]bool
}

func newMetrics(t *testing.T, hosts map[string][]string) *metricServer {
	t.Helper()
	m := &metricServer{hosts: hosts, times: map[string]bool{}}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expr := r.FormValue("query")
		m.mu.Lock()
		defer m.mu.Unlock()
		m.queries = append(m.queries, expr)
		if expr != "1" { // A check of the data source is not an evaluation.
			m.times[r.FormValue("time")] = true
		}
		if expr == "error" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		series := []string{}
		for _, host := range m.hosts[expr] {
			series = append(series, `{"metric":{"host":"`+host+`"},"value":[1,"7"]}`)
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[`+strings.Join(series, ",")+`]}}`)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *metricServer) count(expr string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, q := range m.queries {
		if q == expr {
			count++
		}
	}
	return count
}

// running is a service with its files.
type running struct {
	t       *testing.T
	dir     string
	url     string
	logs    *safeBuffer
	signals chan os.Signal
	stop    func()
}

func startService(t *testing.T, conf string, files map[string]string) *running {
	t.Helper()
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}, signals: make(chan os.Signal)}
	r.write("bealerted.conf", conf)
	options := service.Options{Config: filepath.Join(r.dir, "bealerted.conf"), Rules: []string{filepath.Join(r.dir, "*.yml")}, Version: "v1.2.3"}
	for name, content := range files {
		r.write(name, content)
		if strings.HasSuffix(name, ".tmpl") {
			options.Templates = []string{filepath.Join(r.dir, "*.tmpl")}
		}
	}
	s, err := service.New(options, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	return r
}

// runInBackground returns a function that stops it and waits.
func runInBackground(f func(ctx context.Context)) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f(ctx)
	}()
	return sync.OnceFunc(func() {
		cancel()
		<-done
	})
}

func (r *running) write(name, content string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *running) remove(name string) {
	r.t.Helper()
	if err := os.Remove(filepath.Join(r.dir, name)); err != nil {
		r.t.Fatal(err)
	}
}

func (r *running) request(method, path string) (int, string) {
	r.t.Helper()
	return r.send(method, path, "")
}

func (r *running) do(request *http.Request) (int, string) {
	r.t.Helper()
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return response.StatusCode, string(body)
}

func (r *running) reload() {
	r.t.Helper()
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		r.t.Fatalf("reload: status %d: %s", status, body)
	}
}

type jsonObject = map[string]any

// get returns a list of the data of the API, without the times that change.
func (r *running) get(path, list string) []jsonObject {
	r.t.Helper()
	status, body := r.request("GET", path)
	var answer struct {
		Status string
		Data   map[string][]jsonObject
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != 200 || answer.Status != "success" || answer.Data[list] == nil {
		r.t.Fatalf("%s: status %d, %v: %s", path, status, err, body)
	}
	return answer.Data[list]
}

// alerts describes the active alerts: name/host:state.
func (r *running) alerts() string {
	r.t.Helper()
	var list []string
	for _, a := range r.get("/api/v1/alerts", "alerts") {
		l := a["labels"].(jsonObject)
		list = append(list, fmt.Sprintf("%v/%v:%v", l["alertname"], l["host"], a["state"]))
	}
	slices.Sort(list)
	return strings.Join(list, " ")
}

func (r *running) waitAlerts(want string) {
	r.t.Helper()
	waitFor(r.t, "alerts "+want, func() bool { return r.alerts() == want })
}

func (r *running) metric(line string) bool {
	r.t.Helper()
	_, body := r.request("GET", "/metrics")
	return slices.Contains(strings.Split(body, "\n"), line)
}

// delivered waits for the answers to the notifications of the only channel. Without them, a stop makes
// them unknown, and they are sent again after the restart.
func (r *running) delivered(count int) {
	r.t.Helper()
	waitFor(r.t, "the answers to the notifications", func() bool {
		return r.metric(fmt.Sprintf(`bealerted_receiver_notifications_total{channel="webhook[0]",receiver="ops"} %d`, count))
	})
}

func ruleGroup(name string, list ...string) string {
	return "groups:\n  - name: " + name + "\n    rules:\n      - {" + strings.Join(list, "}\n      - {") + "}\n"
}

func source(address string) string {
	return "evaluation_interval: 50ms\nresend_delay: 1s\ndatasources: [{name: m, type: prometheus, url: '" + address + "'}]\n"
}

func TestServiceAPI(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a", "b"}, "slow": {"c"}})
	r := startService(t, source(m.URL), map[string]string{
		"one.yml": strings.Replace(ruleGroup("one", "alert: Up, expr: up, labels: {severity: page}, annotations: {s: '{{ $value }}'}", "alert: Slow, expr: slow, for: 1h, keep_firing_for: 2m", "alert: None, expr: none", "alert: Broken, expr: error"), "name: one", "name: one\n    limit: 5\n    labels: {team: ops}", 1),
		"two.yml": ruleGroup("two", "alert: Up, expr: up"),
	})
	r.waitAlerts("Slow/c:pending Up/a:firing Up/a:firing Up/b:firing Up/b:firing")
	waitFor(t, "failure", func() bool { return m.count("error") > 1 })

	for _, a := range r.get("/api/v1/alerts", "alerts") {
		at, err := time.Parse(time.RFC3339Nano, a["activeAt"].(string))
		if err != nil || time.Since(at) > time.Minute || a["value"] != "7e+00" || a["keepFiringSince"] != nil {
			t.Errorf("alert = %v, %v", a, err)
		}
	}

	groups := r.get("/api/v1/rules", "groups")
	if len(groups) != 2 || groups[0]["name"] != "one" || groups[0]["file"] != filepath.Join(r.dir, "one.yml") ||
		groups[0]["interval"] != 0.05 || groups[0]["limit"] != 5.0 || groups[0]["datasource"] != "m" {
		t.Fatalf("groups = %v", groups)
	}
	list := groups[0]["rules"].([]any)
	first := list[0].(jsonObject)
	alerts := first["alerts"].([]any)
	for _, name := range []string{"evaluationTime", "lastEvaluation"} {
		if first[name] == nil {
			t.Errorf("no %s", name)
		}
		delete(first, name)
	}
	delete(first, "alerts")
	want := jsonObject{
		"name": "Up", "query": "up", "type": "alerting", "state": "firing", "health": "ok", "duration": 0.0, "keepFiringFor": 0.0,
		"labels": jsonObject{"severity": "page", "team": "ops"}, "annotations": jsonObject{"s": "{{ $value }}"},
	}
	if !reflect.DeepEqual(first, want) || len(alerts) != 2 || alerts[0].(jsonObject)["annotations"].(jsonObject)["s"] != "7" {
		t.Errorf("rule = %v\nwant %v\nalerts = %v", first, want, alerts)
	}
	for i, want := range []string{"firing ok <nil>", "pending ok <nil>", "inactive ok <nil>", `inactive err data source "m": HTTP status 500 Internal Server Error`} {
		rule := list[i].(jsonObject)
		if got := fmt.Sprint(rule["state"], " ", rule["health"], " ", rule["lastError"]); got != want {
			t.Errorf("rule %d: %s, want %s", i, got, want)
		}
	}
	if slow := list[1].(jsonObject); slow["duration"] != 3600.0 || slow["keepFiringFor"] != 120.0 {
		t.Errorf("rule = %v", slow)
	}

	for _, tt := range []struct {
		method, path string
		status       int
		want         string
	}{
		{"GET", "/api/v1/rules?type=x", 400, `"errorType":"bad_data"`},
		{"GET", "/api/v1/rules?exclude_alerts=x", 400, "invalid exclude_alerts"},
		{"GET", "/api/v1/rules?match[]=x", 400, "match[] is not supported"},
		{"GET", "/-/healthy", 200, "OK"},
		{"GET", "/-/ready", 200, "OK"},
		{"GET", "/health", 200, "OK"},
		{"GET", "/-/reload", 405, ""},
		{"GET", "/other", 404, ""},
	} {
		if status, body := r.request(tt.method, tt.path); status != tt.status || !strings.Contains(body, tt.want) {
			t.Errorf("%s %s: status %d: %s", tt.method, tt.path, status, body)
		}
	}
	request, err := http.NewRequest("POST", r.url+"/-/reload", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	if response, err := http.DefaultClient.Do(request); err != nil || response.StatusCode != 403 {
		t.Errorf("reload from another site: %v, %v", response, err)
	}
}

func TestServiceRuleFilters(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	storage := newStorage(t)
	r := startService(t, source(m.URL)+"remote_write: [{name: w, url: '"+storage.URL+"/w'}]\n", map[string]string{
		"one.yml": ruleGroup("one", "alert: A, expr: up", "record: r, expr: up"), "two.yml": ruleGroup("two", "alert: B, expr: up"),
	})
	r.waitAlerts("A/a:firing B/a:firing")
	for query, want := range map[string]string{
		"":                               "one:A,r two:B",
		"type=alert":                     "one:A two:B",
		"type=record":                    "one:r",
		"rule_name[]=A&rule_name[]=B":    "one:A two:B",
		"rule_group[]=two":               "two:B",
		"file[]=" + r.dir + "/one.yml":   "one:A,r",
		"rule_group[]=two&rule_name[]=A": "",
		"exclude_alerts=true&type=alert": "one:A two:B",
	} {
		var texts []string
		for _, g := range r.get("/api/v1/rules?"+query, "groups") {
			var names []string
			for _, rule := range g["rules"].([]any) {
				names = append(names, rule.(jsonObject)["name"].(string))
				if alerts, ok := rule.(jsonObject)["alerts"].([]any); ok && (len(alerts) == 0) != strings.Contains(query, "exclude") {
					t.Errorf("%s: alerts = %v", query, alerts)
				}
			}
			texts = append(texts, g["name"].(string)+":"+strings.Join(names, ","))
		}
		if got := strings.Join(texts, " "); got != want {
			t.Errorf("%s: %s, want %s", query, got, want)
		}
	}
}

func TestServiceMetrics(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a", "b"}, "slow": {"c"}})
	am, storage := newAlertmanager(t, 500), newStorage(t, 400)
	r := startService(t, strings.Replace(source(m.URL), "resend_delay: 1s", "resend_delay: 1h", 1)+"alertmanagers: [{name: am, url: '"+am.URL+"'}]\nremote_write: [{name: w, url: '"+storage.URL+"/w'}]\n", map[string]string{
		"r.yml": ruleGroup("g", "alert: A, expr: up", "alert: A, expr: slow, for: 1h", "record: r, expr: error"),
	})
	id := `file="` + filepath.Join(r.dir, "r.yml") + `",group="g"`
	for _, line := range []string{
		`bealerted_alerts{` + id + `,rule="A",state="firing"} 2`,
		`bealerted_alerts{` + id + `,rule="A",state="pending"} 1`,
		`bealerted_rule_last_evaluation_samples{` + id + `,rule="A"} 3`,
		`bealerted_group_interval_seconds{` + id + `} 0.05`,
		`bealerted_config_last_reload_successful 1`,
		`bealerted_notifications_failed_requests_total{alertmanager="am"} 1`,
		`bealerted_notifications_sent_total{alertmanager="am"} 2`,
		`bealerted_notifications_pending{alertmanager="am"} 0`,
	} {
		waitFor(t, line, func() bool { return r.metric(line) })
	}
	for _, query := range []string{"", "?exclude_alerts=true"} {
		group := r.get("/api/v1/rules"+query, "groups")[0]
		var states []string
		for _, entry := range group["rules"].([]any) {
			if state, ok := entry.(jsonObject)["state"].(string); ok {
				states = append(states, state)
			}
		}
		if got := strings.Join(states, " "); got != "firing pending" {
			t.Errorf("rule states for %q: %s", query, got)
		}
	}
	_, body := r.request("GET", "/metrics")
	for _, want := range []string{
		`bealerted_build_info{goversion="go`, `version="v1.2.3"} 1`, `bealerted_rule_evaluation_failures_total{` + id + `,rule="r"} `,
		`bealerted_group_evaluations_total{` + id + `} `, `bealerted_group_evaluations_missed_total{` + id + `} `,
		`bealerted_remote_write_refused_total{remote_write="w"} `, `bealerted_remote_write_sent_total{remote_write="w"} `, "go_goroutines ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in the metrics:\n%s", want, body)
		}
	}
	if strings.Contains(body, `bealerted_alerts{`+id+`,rule="r"`) {
		t.Error("alerts of a recording rule")
	}
}

func TestReloadKeepsAlerts(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}, "up2": {"a", "b"}, "slow": {"c"}})
	am, storage := newAlertmanager(t), newStorage(t)
	conf := source(m.URL) + "alertmanagers: [{name: am, url: '" + am.URL + "'}]\nremote_write: [{name: w, url: '" + storage.URL + "/w'}]\n"
	r := startService(t, conf, map[string]string{
		"one.yml": ruleGroup("one", "alert: Up, expr: up", "alert: Slow, expr: slow, for: 1h", "alert: Gone, expr: up", "record: gone, expr: up"),
		"two.yml": ruleGroup("two", "alert: Two, expr: up"),
	})
	r.waitAlerts("Gone/a:firing Slow/c:pending Two/a:firing Up/a:firing")
	starts := func() map[string]any {
		found := map[string]any{}
		for _, a := range r.get("/api/v1/alerts", "alerts") {
			found[a["labels"].(jsonObject)["alertname"].(string)+a["labels"].(jsonObject)["host"].(string)] = a["activeAt"]
		}
		return found
	}
	before := starts()
	// It is the last rule of its group: the alerts are known before its first result.
	waitFor(t, "the result of the recording rule", func() bool {
		return slices.ContainsFunc(storage.all(), func(request []string) bool {
			return slices.ContainsFunc(request, func(series string) bool { return strings.HasPrefix(series, "gone{") })
		})
	})

	// The expression changes, the annotations too, a file is renamed, and a rule is
	// removed.
	r.write("new.yml", ruleGroup("one", "alert: Slow, expr: slow, for: 1h, annotations: {a: b}", "alert: Up, expr: up2"))
	r.remove("one.yml")
	r.reload()
	r.waitAlerts("Slow/c:pending Two/a:firing Up/a:firing Up/b:firing")
	after := starts()
	for _, key := range []string{"Slowc", "Twoa", "Upa"} {
		if before[key] == nil || after[key] != before[key] {
			t.Errorf("%s: active at %v, want %v", key, after[key], before[key])
		}
	}
	// The group of the second file is removed.
	r.remove("two.yml")
	r.reload()
	r.waitAlerts("Slow/c:pending Up/a:firing Up/b:firing")
	r.stop()

	resolved := map[string]bool{}
	for _, request := range am.all() {
		for _, alert := range request {
			if !alert.EndsAt.After(time.Now()) {
				resolved[alert.Labels["alertname"]] = true
			}
		}
	}
	if want := map[string]bool{"Gone": true, "Two": true}; !reflect.DeepEqual(resolved, want) {
		t.Errorf("resolved alerts = %v, want %v", resolved, want)
	}
	ended := map[string]bool{}
	for _, request := range storage.all() {
		for _, series := range request {
			if strings.Contains(series, " stale@") {
				ended[series[:strings.Index(series, "}")+1]] = true
			}
		}
	}
	want := map[string]bool{"gone{host=a}": true}
	for name, group := range map[string]string{"Gone": "one", "Two": "two"} {
		want["ALERTS{alertgroup="+group+",alertname="+name+",alertstate=firing,host=a}"] = true
		want["ALERTS_FOR_STATE{alertgroup="+group+",alertname="+name+",host=a}"] = true
	}
	if !reflect.DeepEqual(ended, want) {
		t.Errorf("ended series = %v\nwant %v", ended, want)
	}
	if !strings.Contains(r.logs.String(), "alert resolved, its rule is removed") {
		t.Errorf("logs = %s", r.logs)
	}
}

func TestReloadInvalid(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	good := ruleGroup("g", "alert: A, expr: up")
	r := startService(t, source(m.URL), map[string]string{"r.yml": good})
	r.waitAlerts("A/a:firing")
	for name, change := range map[string]func(){
		"rule":          func() { r.write("r.yml", ruleGroup("g", "alert: B, expr: 'sum('")) },
		"remote write":  func() { r.write("r.yml", ruleGroup("g", "record: b, expr: up")) },
		"configuration": func() { r.write("bealerted.conf", "datasources: []") },
	} {
		change()
		if status, body := r.request("POST", "/-/reload"); status != 500 || body == "" {
			t.Errorf("%s: status %d: %s", name, status, body)
		}
		if !r.metric("bealerted_config_last_reload_successful 0") {
			t.Errorf("%s: the metric does not show the failure", name)
		}
		count := m.count("up")
		waitFor(t, "evaluation", func() bool { return m.count("up") > count+1 })
		if got := r.alerts(); got != "A/a:firing" {
			t.Errorf("%s: alerts = %s", name, got)
		}
		r.write("bealerted.conf", source(m.URL))
		r.write("r.yml", good)
	}
	// A signal does the same as a request.
	r.signals <- syscall.SIGHUP
	waitFor(t, "reload", func() bool { return r.metric("bealerted_config_last_reload_successful 1") })
}

func TestReloadServers(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	down := slices.Repeat([]int{503}, 1000)
	am, storage, other := newAlertmanager(t, down...), newStorage(t, down...), newAlertmanager(t)
	conf := source(m.URL) + "resend_delay: 1h\nremote_write: [{name: w, url: '" + storage.URL + "/w'}]\nalertmanagers:\n  - {name: am, url: '" + am.URL + "'}\n"
	conf = strings.Replace(conf, "resend_delay: 1s\n", "", 1)
	r := startService(t, conf, map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	waitFor(t, "failures", func() bool { return am.count() > 0 && storage.count() > 0 })
	lost := storage.all()[0][0]
	// A request that the reload cuts is not a failure: there must be one before.
	waitFor(t, "a failure that counts", func() bool {
		_, body := r.request("GET", "/metrics")
		return strings.Contains(body, `bealerted_notifications_failed_requests_total{alertmanager="am"} `) && !strings.Contains(body, `bealerted_notifications_failed_requests_total{alertmanager="am"} 0`)
	})

	// The queues are kept, and a new server gets the alerts that were already sent.
	r.write("bealerted.conf", conf+"  - {name: other, url: '"+other.URL+"'}\n")
	am.mu.Lock()
	am.statuses = nil
	am.mu.Unlock()
	storage.mu.Lock()
	storage.statuses, storage.requests = nil, nil
	storage.mu.Unlock()
	r.reload()
	waitFor(t, "deliveries", func() bool {
		return other.count() > 0 && storage.count() > 0 && r.metric(`bealerted_notifications_pending{alertmanager="am"} 0`)
	})
	if storage.all()[0][0] != lost {
		t.Errorf("first series = %s, want %s", storage.all()[0][0], lost)
	}
	if _, body := r.request("GET", "/metrics"); strings.Contains(body, `bealerted_notifications_failed_requests_total{alertmanager="am"} 0`) {
		t.Error("the counters are reset")
	}
}

func TestReloadKeepsSchedule(t *testing.T) {
	m := newMetrics(t, nil)
	// The search for missing data has its own queries, at a time that depends on the path of the file.
	r := startService(t, source(m.URL)+"features: {missing_data: false}\n", map[string]string{"r.yml": strings.Replace(ruleGroup("g", "alert: A, expr: up"), "rules:", "interval: 1s\n    rules:", 1)})
	waitFor(t, "first evaluation", func() bool { return m.count("up") == 1 })
	reloads := 0
	for start := time.Now(); time.Since(start) < 2500*time.Millisecond; time.Sleep(20 * time.Millisecond) {
		r.reload()
		reloads++
		rule := r.get("/api/v1/rules", "groups")[0]["rules"].([]any)[0].(jsonObject)
		if rule["health"] != "ok" {
			t.Fatalf("health = %v, the last evaluation is forgotten", rule["health"])
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// A reload during an evaluation repeats it, for the same time.
	if len(m.times) != 3 {
		t.Errorf("evaluated for %v in 2.5 intervals and %d reloads, want 3 times", m.times, reloads)
	}
}

func TestReloadDuringEvaluation(t *testing.T) {
	queries := make(chan string, 10)
	var blocked atomic.Bool
	blocked.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("query") != "1" { // Not a check of the data source.
			block := blocked.Load() // Read first: the test changes it as soon as it gets the query.
			queries <- r.FormValue("time")
			if block {
				<-r.Context().Done()
				return
			}
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
	}))
	defer server.Close()
	r := startService(t, source(server.URL)+"features: {missing_data: false}\n", map[string]string{"r.yml": strings.Replace(ruleGroup("g", "alert: A, expr: up"), "rules:", "interval: 4s\n    rules:", 1)})
	first := <-queries
	blocked.Store(false)
	start := time.Now()
	r.reload()
	if second := <-queries; second != first || time.Since(start) > 2*time.Second {
		t.Errorf("evaluated for %s after %s, want %s at once", second, time.Since(start), first)
	}
}

func TestReloadKeepsSeries(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	storage := newStorage(t)
	conf := source(m.URL) + "remote_write: [{name: w, url: '" + storage.URL + "/w'}]\n"
	r := startService(t, conf, map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up, for: 1ms", "record: r, expr: up")})
	r.waitAlerts("A/a:firing")
	contains := func(text string) bool {
		storage.mu.Lock()
		defer storage.mu.Unlock()
		return strings.Contains(fmt.Sprint(storage.requests), text)
	}
	waitFor(t, "series", func() bool { return contains("r{host=a}") })
	restores := func() int {
		m.mu.Lock()
		defer m.mu.Unlock()
		count := 0
		for _, q := range m.queries {
			if strings.Contains(q, "ALERTS_FOR_STATE") {
				count++
			}
		}
		return count
	}
	before := restores()

	// The series that the new expression does not give anymore ends.
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up, for: 1ms", "record: r, expr: none"))
	r.reload()
	waitFor(t, "end of the series", func() bool { return contains("r{host=a} stale@") })
	if after := restores(); before == 0 || after != before {
		t.Errorf("the state was read %d times, then %d times after the reload", before, after)
	}
}

func TestReloadRemovedServers(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	am, storage := newAlertmanager(t, 503), newStorage(t, 503)
	r := startService(t, source(m.URL)+"alertmanagers: [{name: am, url: '"+am.URL+"'}]\nremote_write: [{name: w, url: '"+storage.URL+"/w'}]\n", map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	waitFor(t, "failures", func() bool { return am.count() == 1 && storage.count() == 1 })
	// They get what they missed before they are forgotten.
	r.write("bealerted.conf", source(m.URL))
	r.reload()
	r.stop()
	if am.count() < 2 || storage.count() < 2 {
		t.Errorf("got %d requests of alerts and %d of series, want 2", am.count(), storage.count())
	}
}

func TestCLIListen(t *testing.T) {
	m := newMetrics(t, nil)
	dir := t.TempDir()
	conf, file := writeRules(t, dir, "c.yml", source(m.URL)), writeRules(t, dir, "r.yml", ruleGroup("g", "alert: A, expr: up"))
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = busy.Close() }()
	var stderr safeBuffer
	if code := runCLI(context.Background(), &stderr, "run", "--config", conf, "--listen", busy.Addr().String(), file); code != 1 || !strings.Contains(stderr.String(), "address already in use") {
		t.Errorf("exit code = %d: %s", code, stderr.String())
	}
	if code := runCLI(context.Background(), io.Discard, "check", "--listen", "x", file); code != 2 {
		t.Errorf("check accepts --listen: exit code = %d", code)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int)
	go func() { done <- runCLI(ctx, &stderr, "run", "--config", conf, "--listen", "127.0.0.1:0", file) }()
	waitFor(t, "start", func() bool { return strings.Contains(stderr.String(), "started") })
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if err := self.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "reload", func() bool { return strings.Contains(stderr.String(), "configuration reloaded") })
	cancel()
	if code := <-done; code != 0 || !strings.Contains(stderr.String(), "listening") {
		t.Errorf("exit code = %d: %s", code, stderr.String())
	}
}

// Rules with the same name: the one with the same labels gives its state.
func TestReloadSameName(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}, "up2": {"b"}, "up3": {"b"}})
	const labels = ", labels: {severity: "
	r := startService(t, source(m.URL), map[string]string{
		"r.yml": ruleGroup("g", "alert: A, expr: up"+labels+"warning}", "alert: A, expr: up2"+labels+"critical}"),
	})
	r.waitAlerts("A/a:firing A/b:firing")
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up3, for: 1h"+labels+"critical}"))
	r.reload()
	waitFor(t, "evaluation", func() bool { return m.count("up3") > 0 })
	r.waitAlerts("A/b:firing") // It would wait for an hour.
}
