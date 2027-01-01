package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertstore"
	"github.com/bealerted/bealerted/internal/service"
)

func TestAlertStore(t *testing.T) {
	const timeout = 5 * time.Minute
	named := func(name string, start, end time.Duration) model.Alert {
		a := model.Alert{Labels: model.LabelSet{"alertname": model.LabelValue(name)}}
		if start != 0 {
			a.StartsAt = time.Now().Add(start)
		}
		if end != 0 {
			a.EndsAt = time.Now().Add(end)
		}
		return a
	}
	receive := func(t *testing.T, s *alertstore.Store, alerts ...model.Alert) {
		t.Helper()
		if errs := s.Receive(alerts, timeout); len(errs) > 0 {
			t.Fatal(errs)
		}
	}
	for name, test := range map[string]func(t *testing.T, s *alertstore.Store){
		"timeout": func(t *testing.T, s *alertstore.Store) {
			start := time.Now()
			receive(t, s, named("a", 0, 0))
			time.Sleep(4 * time.Minute)
			receive(t, s, named("a", 0, 0))
			time.Sleep(4 * time.Minute)
			if active := s.Active(); len(active) != 1 || !active[0].StartsAt.Equal(start) || !active[0].EndsAt.Equal(start.Add(9*time.Minute)) {
				t.Errorf("active = %+v", active)
			}
			time.Sleep(61 * time.Second)
			if active := s.Active(); len(active) != 0 {
				t.Errorf("active without news = %+v", active)
			}
		},
		"end": func(t *testing.T, s *alertstore.Store) {
			receive(t, s, named("a", -time.Hour, 10*time.Minute), named("b", -time.Hour, time.Hour))
			time.Sleep(time.Minute)
			receive(t, s, named("a", -61*time.Minute, -time.Second))
			if active := s.Active(); len(active) != 1 || active[0].Name() != "b" {
				t.Errorf("active = %+v", active)
			}
		},
		"end of an alert without start": func(t *testing.T, s *alertstore.Store) {
			// Only the ends are given: like in Alertmanager, it starts at its first end, which is in the future.
			receive(t, s, named("a", 0, time.Hour))
			time.Sleep(time.Minute)
			receive(t, s, named("a", 0, -time.Second))
			if active := s.Active(); len(active) != 0 {
				t.Errorf("active = %+v", active)
			}
		},
		"new occurrence": func(t *testing.T, s *alertstore.Store) {
			receive(t, s, named("a", -time.Hour, -time.Minute))
			receive(t, s, named("a", 0, 0))
			if active := s.Active(); len(active) != 1 || !active[0].StartsAt.Equal(time.Now()) {
				t.Errorf("the alert keeps the start of the previous one: %+v", active)
			}
		},
		"late resolution of a previous occurrence": func(t *testing.T, _ *alertstore.Store) {
			var updates int
			s := alertstore.New(func(batch []*alert.Alert) { updates += len(batch) })
			current := named("a", -time.Minute, time.Hour)
			receive(t, s, current)
			receive(t, s, named("a", -10*time.Minute, -7*time.Minute), named("b", -time.Minute, time.Hour))
			if start, ok := s.StartedAt(current.Labels); !ok || !start.Equal(current.StartsAt) || updates != 2 || len(s.Active()) != 2 {
				t.Errorf("current start = %v, active = %v, updates = %d", start, s.Active(), updates)
			}
		},
		"late state": func(t *testing.T, s *alertstore.Store) {
			// A server knows its end, another one does not.
			receive(t, s, named("a", -time.Minute, time.Hour))
			receive(t, s, named("a", 0, 0))
			if active := s.Active(); !active[0].EndsAt.Equal(time.Now().Add(time.Hour)) || !active[0].StartsAt.Equal(time.Now().Add(-time.Minute)) {
				t.Errorf("active = %+v", active)
			}
		},
		"known end": func(t *testing.T, s *alertstore.Store) {
			// It starts before the known occurrence, and ends during it.
			receive(t, s, named("a", -time.Minute, time.Hour))
			receive(t, s, named("a", -10*time.Minute, 10*time.Minute))
			if active := s.Active(); !active[0].EndsAt.Equal(time.Now().Add(time.Hour)) || !active[0].StartsAt.Equal(time.Now().Add(-10*time.Minute)) {
				t.Errorf("active = %+v", active)
			}
		},
		"end after timeout": func(t *testing.T, s *alertstore.Store) {
			// A real end replaces the one that comes from the timeout.
			receive(t, s, named("a", 0, 0))
			time.Sleep(time.Minute)
			receive(t, s, named("a", 0, time.Minute))
			if active := s.Active(); !active[0].EndsAt.Equal(time.Now().Add(time.Minute)) {
				t.Errorf("active = %+v", active)
			}
		},
		"invalid": func(t *testing.T, s *alertstore.Store) {
			empty := named("", 0, 0)
			badName := named("c", 0, 0)
			badName.Annotations = model.LabelSet{"": "x"}
			withEmpty := named("d", 0, 0)
			withEmpty.Labels["empty"] = ""
			errs := s.Receive([]model.Alert{empty, named("b", 0, -time.Minute), named("e", time.Minute, time.Second), badName, withEmpty}, timeout)
			if len(errs) != 3 {
				t.Errorf("errors = %v", errs)
			}
			if active := s.Active(); len(active) != 1 || !reflect.DeepEqual(active[0].Labels, model.LabelSet{"alertname": "d"}) {
				t.Errorf("active = %+v", active)
			}
			if len(withEmpty.Labels) != 2 {
				t.Error("the labels of the caller are changed")
			}
		},
		"cleanup": func(t *testing.T, s *alertstore.Store) {
			receive(t, s, named("a", -time.Hour, 30*time.Second), named("b", -time.Hour, time.Hour))
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { s.Run(ctx); close(done) }()
			time.Sleep(2 * time.Minute)
			// If it was still there, this one would be merged with it.
			receive(t, s, named("a", -100*time.Second, time.Minute))
			for _, a := range s.Active() {
				if a.Name() == "a" && !a.StartsAt.Equal(time.Now().Add(-100*time.Second)) {
					t.Errorf("the resolved alert is not forgotten: %+v", a)
				}
			}
			cancel()
			<-done
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, alertstore.New(nil)) })
		})
	}
}

const routingFile = `
global: {resolve_timeout: 3m}
route:
  receiver: all
  routes:
    - {matchers: [team=db], receiver: db, continue: true}
    - {matchers: [severity=page], receiver: pager}
receivers: [{name: all}, {name: db, labels: {owner: x}}, {name: pager}]
`

// startReceiver starts a service without rules.
func startReceiver(t *testing.T) *running {
	t.Helper()
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", routingFile)
	s, err := service.New(service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), LogNotifications: true, Version: "v1.2.3"}, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	return r
}

func (r *running) post(body string) (int, string) {
	r.t.Helper()
	response, err := http.Post(r.url+"/api/v2/alerts", "application/json", strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	text, err := io.ReadAll(response.Body)
	if err != nil {
		r.t.Fatal(err)
	}
	return response.StatusCode, string(text)
}

// received lists the alerts: name>receiver,receiver.
func (r *running) received(query string) string {
	r.t.Helper()
	status, body := r.request("GET", "/api/v2/alerts"+query)
	var alerts []struct {
		Labels    map[string]string
		Receivers []struct{ Name string }
	}
	if err := json.Unmarshal([]byte(body), &alerts); err != nil || status != 200 || alerts == nil {
		r.t.Fatalf("status %d, %v: %s", status, err, body)
	}
	found := map[string]string{}
	for _, a := range alerts {
		var names []string
		for _, receiver := range a.Receivers {
			names = append(names, receiver.Name)
		}
		found[a.Labels["alertname"]] = strings.Join(names, ",")
	}
	var list []string
	for _, name := range slices.Sorted(maps.Keys(found)) {
		list = append(list, name+">"+found[name])
	}
	return strings.Join(list, " ")
}

func TestReceiveAlerts(t *testing.T) {
	r := startReceiver(t)
	before := time.Now()
	status, body := r.post(`[
		{"labels": {"alertname": "A", "team": "db", "severity": "page", "empty": ""}, "annotations": {"s": "text"}, "startsAt": "2026-01-02T03:04:05.678Z", "generatorURL": "http://source", "other": 1},
		{"labels": {"alertname": "B", "team": "db"}, "startsAt": "", "endsAt": "2099-01-01T00:00:00Z"},
		{"labels": {"alertname": "C"}},
		{"labels": {"alertname": "D"}, "startsAt": "2026-01-02T03:04:05Z", "endsAt": "2026-01-02T04:04:05Z"}]`)
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	for query, want := range map[string]string{
		"":              "A>db,pager B>db C>all",
		"?active=false": "",
		"?silenced=false&inhibited=false&unprocessed=false": "A>db,pager B>db C>all",
		"?filter=team=db&filter=alertname!=A":               "B>db",
		"?filter=team%3D%22%22":                             "C>all",
		"?receiver=pag.*":                                   "A>db,pager",
		"?receiver=pag":                                     "",
		"?receiver_matchers=owner%3Dx":                      "A>db,pager B>db",
		"?receiver_matchers=name%3Dall":                     "C>all",
		"?receiver_matchers=owner%3Dx&receiver=pager":       "",
	} {
		if got := r.received(query); got != want {
			t.Errorf("%s: %q, want %q", query, got, want)
		}
	}
	_, body = r.request("GET", "/api/v2/alerts?filter=alertname=A")
	var alerts []map[string]any
	if err := json.Unmarshal([]byte(body), &alerts); err != nil || len(alerts) != 1 {
		t.Fatalf("%v: %s", err, body)
	}
	end, err := time.Parse(time.RFC3339, alerts[0]["endsAt"].(string))
	if err != nil || end.Before(before.Add(3*time.Minute)) || end.After(time.Now().Add(3*time.Minute)) {
		t.Errorf("end = %s, %v", end, err)
	}
	delete(alerts[0], "endsAt")
	delete(alerts[0], "updatedAt")
	want := map[string]any{
		"labels": jsonObject{"alertname": "A", "team": "db", "severity": "page"}, "annotations": jsonObject{"s": "text"},
		"startsAt": "2026-01-02T03:04:05.678Z", "generatorURL": "http://source",
		"fingerprint": model.LabelSet{"alertname": "A", "team": "db", "severity": "page"}.Fingerprint().String(),
		"receivers":   []any{jsonObject{"name": "db"}, jsonObject{"name": "pager"}},
		"status":      jsonObject{"state": "active", "silencedBy": []any{}, "inhibitedBy": []any{}, "mutedBy": []any{}},
	}
	if !reflect.DeepEqual(alerts[0], want) {
		t.Errorf("alert = %v\nwant %v", alerts[0], want)
	}

	// The valid alerts are kept.
	if status, body := r.post(`[{"labels": {}}, {"labels": {"alertname": "E"}}]`); status != 400 || !strings.Contains(body, "it has no label") {
		t.Errorf("status %d: %s", status, body)
	}
	if got := r.received("?filter=alertname=E"); got != "E>all" {
		t.Errorf("alerts = %s", got)
	}
	for _, line := range []string{
		`bealerted_active_alerts 4`, `bealerted_received_alerts_total{status="firing"} 5`, `bealerted_received_alerts_total{status="resolved"} 1`, `bealerted_received_alerts_invalid_total 1`,
	} {
		if !r.metric(line) {
			t.Errorf("no metric %s", line)
		}
	}

	// The alerts remain after a reload, with the new routes.
	r.write("am.yml", "route: {receiver: new}\nreceivers: [{name: new}]")
	r.reload()
	if got := r.received(""); got != "A>new B>new C>new E>new" {
		t.Errorf("alerts = %s", got)
	}
	r.write("am.yml", "route: {}")
	if status, body := r.request("POST", "/-/reload"); status != 500 || !strings.Contains(body, "receiver is required") {
		t.Errorf("status %d: %s", status, body)
	}
	if got := r.received("?receiver=new"); got != "A>new B>new C>new E>new" {
		t.Errorf("alerts = %s", got)
	}
	if !strings.Contains(r.logs.String(), "only logged, not sent") {
		t.Errorf("no warning: %s", r.logs)
	}
}

func TestReceiveAPI(t *testing.T) {
	r := startReceiver(t)
	for _, body := range []string{"", "{}", "[1]", `[{"labels": {"a": 1}}]`, `[{"labels": {"a": "b"}, "startsAt": "yesterday"}]`, `[{"labels": {"a": "b"}, "startsAt": "2026-01-02T00:00:00Z", "endsAt": "2026-01-01T00:00:00Z"}]`} {
		if status, answer := r.post(body); status != 400 || !strings.HasPrefix(answer, `"`) {
			t.Errorf("%s: status %d: %s", body, status, answer)
		}
	}
	for _, body := range []string{"[]", "null", `[{"labels": {"a": "b"}, "startsAt": "2026-01-02", "endsAt": "2026-01-02T10:00:00+0100"}]`} {
		if status, answer := r.post(body); status != 200 {
			t.Errorf("%s: status %d: %s", body, status, answer)
		}
	}
	// The client has the whole error, but a large one does not fill the logs.
	before := len(r.logs.String())
	large := strings.Repeat("é", 100_000)
	if status, answer := r.post(`[{"labels": {"": "` + large + `"}}, {"labels": {}}]`); status != 400 || !strings.Contains(answer, large) || !strings.Contains(answer, "it has no label") {
		t.Errorf("status %d, %d bytes", status, len(answer))
	}
	var logged string // The program may still tell that it starts.
	for line := range strings.Lines(r.logs.String()[before:]) {
		if strings.Contains(line, "refused") || len(line) > 1000 {
			logged += line
		}
	}
	if !strings.Contains(logged, "alerts refused") || len(logged) > 2000 || strings.Count(logged, "\n") != 1 {
		t.Errorf("%d bytes logged: %.300s", len(logged), logged)
	}
	if status, _ := r.post("[" + strings.Repeat(" ", 33<<20) + "]"); status != 413 {
		t.Errorf("large request: status %d", status)
	}
	for _, tt := range []struct {
		method, path string
		status       int
		want         string
	}{
		{"GET", "/api/v2/alerts?active=x", 400, "invalid active"},
		{"GET", "/api/v2/alerts?filter=x", 400, "invalid filter"},
		{"GET", "/api/v2/alerts?filter=%7Ba%3D%22b%22%7D", 400, "without braces"},
		{"GET", "/api/v2/alerts?filter=a%3D%22b%22,c%3D%22d%22", 400, "invalid filter"},
		{"GET", "/api/v2/alerts?receiver=[", 400, "invalid receiver"},
		{"GET", "/api/v2/alerts?receiver_matchers=x", 400, "invalid receiver_matchers"},
		{"GET", "/api/v2/receivers?receiver_matchers=x", 400, "invalid receiver_matchers"},
		{"GET", "/api/v2/receivers", 200, `[{"name":"all","labels":{"name":"all"}},{"name":"db","labels":{"name":"db","owner":"x"}},{"name":"pager"`},
		{"GET", "/api/v2/receivers?receiver_matchers=owner%3Dy", 200, "[]"},
		{"GET", "/api/v2/status", 200, `"version":"v1.2.3"`},
		{"GET", "/api/v2/status", 200, `"status":"disabled"`},
		{"GET", "/api/v2/alerts/groups", 200, "[]"},
		{"GET", "/api/v1/alerts", 200, `"alerts":[]`},
		{"GET", "/api/v1/rules", 200, `"groups":[]`},
	} {
		if status, body := r.request(tt.method, tt.path); status != tt.status || !strings.Contains(body, tt.want) {
			t.Errorf("%s: status %d: %s", tt.path, status, body)
		}
	}
	if status, body := r.request("GET", "/api/v2/status"); strings.Contains(body, "receiver") {
		t.Errorf("the configuration is shown: status %d: %s", status, body)
	}
}

func TestReceiveRules(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	r := &running{t: t, dir: t.TempDir(), logs: &safeBuffer{}}
	r.write("am.yml", routingFile)
	r.write("bealerted.conf", source(m.URL)+"external_url: https://bealerted\nexternal_labels: {team: db}\n")
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up", "alert: Gone, expr: up"))
	s, err := service.New(service.Options{
		Config: filepath.Join(r.dir, "bealerted.conf"), Rules: []string{filepath.Join(r.dir, "r.yml")}, Alertmanager: filepath.Join(r.dir, "am.yml"),
	}, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	r.serve(s)
	waitFor(t, "alerts", func() bool { return r.received("") == "A>db Gone>db" })
	if _, body := r.request("GET", "/api/v2/alerts"); !strings.Contains(body, `"generatorURL":"https://bealerted/ba-ui/#/rules?group=g\u0026rule=A"`) {
		t.Errorf("alerts = %s", body)
	}
	// The alert of a removed rule is resolved.
	r.write("r.yml", ruleGroup("g", "alert: A, expr: up"))
	r.reload()
	if got := r.received(""); got != "A>db" {
		t.Errorf("alerts = %s", got)
	}
	m.mu.Lock()
	delete(m.hosts, "up")
	m.mu.Unlock()
	waitFor(t, "end of the alert", func() bool { return r.received("") == "" })
}

func TestReceiveDisabled(t *testing.T) {
	m := newMetrics(t, nil)
	r := startService(t, source(m.URL), map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	if status, body := r.post(`[{"labels": {"a": "b"}}]`); status != 404 || !strings.Contains(body, "--alertmanager-config") {
		t.Errorf("status %d: %s", status, body)
	}
	if _, body := r.request("GET", "/metrics"); strings.Contains(body, "bealerted_active_alerts") {
		t.Error("there are metrics of alerts that cannot be received")
	}
}

func TestReceiveCLI(t *testing.T) {
	dir := t.TempDir()
	am, rule := writeRules(t, dir, "am.yml", routingFile), writeRules(t, dir, "r.yml", ruleGroup("g", "alert: A, expr: up"))
	for _, tt := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--alertmanager-config", am, "--listen", ""}, 1, "--listen must have an address"},
		{[]string{"--alertmanager-config", rule, "--listen", "127.0.0.1:0", "--storage-path", ""}, 1, `unknown field "groups"`},
		{[]string{"--alertmanager-config", am, rule}, 2, "Usage"},
		{[]string{"--alertmanager-config", am, "--config", rule}, 1, `unknown field "groups"`},
	} {
		var stderr bytes.Buffer
		if code := runCLI(context.Background(), &stderr, append([]string{"run"}, tt.args...)...); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%v: exit code = %d: %s", tt.args, code, &stderr)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stderr safeBuffer
	done := make(chan int)
	go func() {
		done <- runCLI(ctx, &stderr, "run", "--alertmanager-config", am, "--listen", "127.0.0.1:0", "--storage-path", filepath.Join(dir, "state"))
	}()
	waitFor(t, "start", func() bool { return strings.Contains(stderr.String(), "msg=started") })
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("exit code = %d: %s", code, stderr.String())
	}
}

// serve runs the service until the end of the test.
func (r *running) serve(s *service.Service) {
	r.t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	r.url = "http://" + listener.Addr().String()
	r.stop = runInBackground(func(ctx context.Context) { s.Run(ctx, r.signals, listener) })
	r.t.Cleanup(r.stop)
}

func (r *running) getJSON(path string, result any) {
	r.t.Helper()
	status, body := r.request("GET", path)
	if err := json.Unmarshal([]byte(body), result); err != nil || status != 200 {
		r.t.Fatalf("status %d, %v: %s", status, err, body)
	}
}

func BenchmarkAlertStoreConcurrentReceive(b *testing.B) {
	s := alertstore.New(nil)
	list := make([]model.Alert, 5000)
	for i := range list {
		list[i] = model.Alert{Labels: model.LabelSet{"alertname": "Down", "instance": model.LabelValue(fmt.Sprint(i))}}
	}
	if errs := s.Receive(list, time.Hour); len(errs) != 0 {
		b.Fatal(errs)
	}
	stop := make(chan struct{})
	done := make(chan int)
	go func() {
		for n := 0; ; n++ {
			select {
			case <-stop:
				done <- n
				return
			default:
				s.Active()
			}
		}
	}()
	for b.Loop() {
		if errs := s.Receive(list[:1], time.Hour); len(errs) != 0 {
			b.Error(errs)
			break
		}
	}
	close(stop)
	b.ReportMetric(float64(<-done)/b.Elapsed().Seconds(), "listings/s")
}
