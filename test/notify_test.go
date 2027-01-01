package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/delivery"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/rules"
)

// safeBuffer can be read while it is written.
type safeBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func (b *safeBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buffer.Reset()
}

type sentAlert struct {
	Labels       labels
	Annotations  labels
	StartsAt     time.Time
	EndsAt       time.Time
	GeneratorURL string
}

// fakeAlertmanager records the requests and answers with the given statuses, then
// with 200.
type fakeAlertmanager struct {
	*httptest.Server
	mu       sync.Mutex
	statuses []int
	requests [][]sentAlert
	headers  []http.Header
	path     string
}

func newAlertmanager(t *testing.T, statuses ...int) *fakeAlertmanager {
	t.Helper()
	am := &fakeAlertmanager{statuses: statuses}
	am.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var alerts []sentAlert
		if err := json.NewDecoder(r.Body).Decode(&alerts); err != nil {
			t.Error(err)
		}
		am.mu.Lock()
		defer am.mu.Unlock()
		am.path = r.Method + " " + r.URL.Path
		am.requests = append(am.requests, alerts)
		am.headers = append(am.headers, r.Header)
		if len(am.statuses) > 0 {
			w.WriteHeader(am.statuses[0])
			am.statuses = am.statuses[1:]
		}
	}))
	t.Cleanup(am.Close)
	return am
}

func (am *fakeAlertmanager) count() int {
	am.mu.Lock()
	defer am.mu.Unlock()
	return len(am.requests)
}

// all returns the requests. The server may still receive some.
func (am *fakeAlertmanager) all() [][]sentAlert {
	am.mu.Lock()
	defer am.mu.Unlock()
	return slices.Clone(am.requests)
}

func newNotifier(t *testing.T, log *slog.Logger, edit func(*notify.Config), addresses ...string) *notify.Manager {
	t.Helper()
	var configs []notify.Config
	for i, address := range addresses {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		c := notify.Config{Name: fmt.Sprint("am", i), Config: httpclient.Config{URL: u, Timeout: 5 * time.Second}}
		if edit != nil {
			edit(&c)
		}
		configs = append(configs, c)
	}
	m, err := notify.New(configs, labels{"region": "eu", "host": "external"}, nil, "https://alerts.example.com", log)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func firing(host string) notify.Alert {
	now := time.Now()
	return notify.Alert{Labels: labels{"alertname": "A", "host": host}, StartsAt: now, EndsAt: now.Add(time.Hour), ExpiresAt: now.Add(time.Hour)}
}

// waitFor waits for a condition that depends on real servers.
// patience is how long a test waits for what must come. It is much more than what it takes: the machines of the
// CI are sometimes very slow, and only a test that fails waits until then.
const patience = 20 * time.Second

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for limit := time.Now().Add(patience); time.Now().Before(limit); time.Sleep(5 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("timeout: %s", what)
}

// start runs a manager and returns a function that stops it and waits.
func start(m *notify.Manager) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		m.Run(ctx)
		m.Flush()
		close(done)
	}()
	return func() {
		cancel()
		<-done
	}
}

func TestNotifyRequest(t *testing.T) {
	am := newAlertmanager(t)
	m := newNotifier(t, slog.New(slog.DiscardHandler), func(c *notify.Config) {
		c.Username, c.Password = "user", "secret"
	}, am.URL+"/prefix")
	alert := firing("a")
	alert.Annotations = labels{"summary": "s"}
	alert.Headers = []rules.Header{{Name: "X-Tenant", Value: "1"}}
	m.Send(alert)
	m.Flush() // Not start: its stop may cut the request, which is then sent again.
	if am.path != "POST /prefix/api/v2/alerts" || len(am.all()) != 1 {
		t.Fatalf("got %d requests, last one: %s", len(am.all()), am.path)
	}
	got := am.all()[0][0]
	if !got.StartsAt.Equal(alert.StartsAt) || !got.EndsAt.Equal(alert.EndsAt) {
		t.Errorf("times = %s, %s", got.StartsAt, got.EndsAt)
	}
	got.StartsAt, got.EndsAt = time.Time{}, time.Time{}
	// An external label does not replace the one of the alert.
	want := sentAlert{
		Labels:      labels{"alertname": "A", "host": "a", "region": "eu"},
		Annotations: labels{"summary": "s"}, GeneratorURL: "https://alerts.example.com/ba-ui/#/rules?group=&rule=A",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("alert = %+v, want %+v", got, want)
	}
	h := am.headers[0]
	if h.Get("X-Tenant") != "1" || h.Get("Content-Type") != "application/json" || !strings.HasPrefix(h.Get("Authorization"), "Basic ") {
		t.Errorf("headers = %v", h)
	}
}

func BenchmarkNotifyMerge(b *testing.B) {
	c, err := config.Parse("c.yml", []byte("alert_relabel_configs: [{action: labeldrop, regex: host}]\n"+inSource()))
	if err != nil {
		b.Fatal(err)
	}
	m, err := notify.New(nil, nil, c.AlertRelabel, "", slog.New(slog.DiscardHandler), func(batch []notify.Alert) {
		if len(batch) != 100 {
			b.Fatalf("got %d alerts", len(batch))
		}
	})
	if err != nil {
		b.Fatal(err)
	}
	list := make([]notify.Alert, 1000)
	end := time.Now().Add(time.Hour)
	for i := range list {
		list[i] = notify.Alert{Labels: map[string]string{"alertname": "Down", "host": fmt.Sprint(i), "job": fmt.Sprint(i % 100)}, EndsAt: end}
	}
	for b.Loop() {
		m.Send(list...)
	}
}

func TestNotifyBatches(t *testing.T) {
	am := newAlertmanager(t)
	m := newNotifier(t, slog.New(slog.DiscardHandler), nil, am.URL)
	var alerts []notify.Alert
	for i := range 600 {
		alerts = append(alerts, firing(fmt.Sprint(i)))
	}
	other := firing("other")
	other.Headers = []rules.Header{{Name: "X-Tenant", Value: "2"}}
	expired := firing("expired")
	expired.ExpiresAt = time.Now().Add(-time.Second)
	m.Send(append(alerts, other, expired)...)
	m.Send()
	start(m)()

	if status := m.Status(); len(status) != 1 || status[0].Dropped != 1 || status[0].Pending != 0 {
		t.Errorf("status after draining the queue = %+v", status)
	}
	var sizes []int
	hosts := map[string]bool{}
	for i, request := range am.all() {
		sizes = append(sizes, len(request))
		for _, alert := range request {
			hosts[alert.Labels["host"]] = true
			if tenant := am.headers[i].Get("X-Tenant"); (tenant == "2") != (alert.Labels["host"] == "other") {
				t.Errorf("alert of %s sent with tenant %q", alert.Labels["host"], tenant)
			}
		}
	}
	slices.Sort(sizes)
	if !reflect.DeepEqual(sizes, []int{1, 88, 256, 256}) || len(hosts) != 601 || hosts["expired"] {
		t.Errorf("sizes = %v, %d different alerts", sizes, len(hosts))
	}
}

func TestNotifyRetry(t *testing.T) {
	var logs safeBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	down := newAlertmanager(t, 503, 429)
	up := newAlertmanager(t)
	m := newNotifier(t, log, nil, down.URL, up.URL)
	stop := start(m)
	m.Send(firing("a"), firing("b"))
	waitFor(t, "first requests", func() bool { return down.count() == 1 && up.count() == 1 })
	// The last state replaces the one that waits.
	resolved := firing("a")
	resolved.EndsAt = resolved.StartsAt
	m.Send(resolved)
	waitFor(t, "retries", func() bool { return down.count() == 3 && up.count() == 2 })
	waitFor(t, "end of the failure", func() bool { return strings.Contains(logs.String(), "alerts are sent again") })
	stop()
	last := down.all()[2]
	if len(last) != 2 || !last[0].EndsAt.Equal(resolved.EndsAt) || last[0].Labels["host"] != "a" {
		t.Errorf("last request = %+v, want the resolved alert and the other one", last)
	}
	if len(up.all()[1]) != 1 {
		t.Errorf("second request = %+v, want only the alert that changed", up.all()[1])
	}
	for _, want := range []string{"alertmanager=am0", "HTTP status 503", "retry_in=1s", "HTTP status 429", "retry_in=2s", "alerts are sent again"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("no %q in the logs:\n%s", want, &logs)
		}
	}
	if strings.Contains(logs.String(), "am1") {
		t.Errorf("error for the server that works:\n%s", &logs)
	}
}

func TestNotifyRefused(t *testing.T) {
	var logs bytes.Buffer
	am := newAlertmanager(t, 400)
	m := newNotifier(t, slog.New(slog.NewTextHandler(&logs, nil)), nil, am.URL)
	m.Send(firing("a"))
	// Immediate cancellation can interrupt the first response and make Flush retry.
	m.Flush()
	if am.count() != 1 || !strings.Contains(logs.String(), "alerts refused") {
		t.Errorf("%d requests, logs = %s", am.count(), &logs)
	}
}

func TestNotifyStop(t *testing.T) {
	t.Run("unreachable", func(t *testing.T) {
		var logs bytes.Buffer
		m := newNotifier(t, slog.New(slog.NewTextHandler(&logs, nil)), nil, gone)
		m.Send(firing("a"))
		start(m)()
		if !strings.Contains(logs.String(), "the last alerts are not sent") {
			t.Errorf("logs = %s", &logs)
		}
	})
	t.Run("during the wait", func(t *testing.T) {
		am := newAlertmanager(t, 500)
		m := newNotifier(t, slog.New(slog.DiscardHandler), nil, am.URL)
		stop := start(m)
		m.Send(firing("a"))
		waitFor(t, "first request", func() bool { return am.count() == 1 })
		stop()
		if am.count() != 2 {
			t.Errorf("got %d requests, want a last one", am.count())
		}
	})
}

func TestAlertsDue(t *testing.T) {
	const delay, validity = time.Minute, 4 * time.Minute
	at := func(seconds int) time.Time { return evalTime.Add(time.Duration(seconds) * time.Second) }
	rule := newRule(t, &rules.Group{Name: "g"}, rules.Rule{Alert: "A", For: 30 * time.Second, Annotations: labels{"a": "b"}})
	check := func(seconds int, r *datasource.Result, starts, ends int, want bool) {
		t.Helper()
		if r != nil {
			if _, err := evalRule(rule, at(seconds), *r); err != nil {
				t.Fatal(err)
			}
		}
		due := rule.Due(at(seconds), delay, validity)
		if !want {
			if len(due) != 0 {
				t.Errorf("at %d: due = %+v, want nothing", seconds, due)
			}
			return
		}
		if len(due) != 1 || !due[0].StartsAt.Equal(at(starts)) || !due[0].EndsAt.Equal(at(ends)) || due[0].Annotations["a"] != "b" || due[0].Labels["host"] != "a" {
			t.Errorf("at %d: due = %+v, want start %d, end %d", seconds, due, starts, ends)
		}
	}
	check(0, &up, 0, 0, false) // Pending.
	check(30, &up, 30, 270, true)
	check(40, &up, 0, 0, false)
	check(89, nil, 0, 0, false)
	check(90, nil, 30, 330, true) // Without an evaluation.
	check(80, nil, 30, 320, true) // The clock went back.
	check(100, &none, 30, 100, true)
	check(110, &none, 0, 0, false)
	check(160, &none, 30, 100, true) // Resolved alerts are also sent again.
	check(170, &up, 0, 0, false)
	check(200, &up, 200, 440, true)
	check(210, &none, 200, 210, true)
	due := rule.Due(at(300), delay, time.Hour)
	if len(due) != 1 || !due[0].ExpiresAt.Equal(at(210).Add(time.Hour)) {
		t.Errorf("due = %+v, want an expiration after the validity", due)
	}
	check(210+901, &none, 0, 0, false) // Forgotten.
}

// recorder is a notifier that keeps the alerts.
type recorder struct {
	mu     sync.Mutex
	alerts []notify.Alert
	times  []time.Time
}

func (r *recorder) Send(alerts ...notify.Alert) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, alert := range alerts {
		r.alerts = append(r.alerts, alert)
		r.times = append(r.times, time.Now())
	}
}

func TestGroupKeepsAlertsFiring(t *testing.T) {
	// The data source fails, then does not answer.
	synctest.Test(t, func(t *testing.T) {
		f := &fakeQuerier{}
		f.answer = func(ctx context.Context, _ datasource.Query) (datasource.Result, error) {
			switch {
			case len(f.queries) == 1:
				return up, nil
			case len(f.queries) < 5:
				return none, errors.New("refused")
			}
			<-ctx.Done()
			return none, ctx.Err()
		}
		r := &recorder{}
		group := rules.Group{Name: "g", NotifierHeaders: []rules.Header{{Name: "A", Value: "b"}}}
		runGroup(t, group, evaluation.Options{Notifier: r, ResendDelay: time.Minute}, f, 30*time.Minute)
		if len(r.alerts) < 20 {
			t.Fatalf("sent %d times in 30 minutes", len(r.alerts))
		}
		for i, alert := range r.alerts {
			if !alert.EndsAt.Equal(r.times[i].Add(4*time.Minute)) || len(alert.Headers) != 1 {
				t.Errorf("alert %d at %s = %+v", i, r.times[i], alert)
			}
			if i > 0 && r.times[i].After(r.alerts[i-1].EndsAt) {
				t.Errorf("alert %d sent at %s, after its end %s", i, r.times[i], r.alerts[i-1].EndsAt)
			}
		}
	})
}

func TestConfigAlertmanagers(t *testing.T) {
	c, err := config.Parse("c.yml", []byte("resend_delay: 30s\nalertmanagers:\n  - {name: a, url: 'http://a:9093', bearer_token: t}\n  - {name: b, url: 'http://b', timeout: 3s}\n"+inSource()))
	if err != nil {
		t.Fatal(err)
	}
	if a := c.Alertmanagers; c.ResendDelay != 30*time.Second || len(a) != 2 || a[0].Name != "a" || a[0].URL.Host != "a:9093" ||
		a[0].Timeout != 10*time.Second || a[0].BearerToken != "t" || a[1].Timeout != 3*time.Second {
		t.Errorf("config = %+v", c)
	}
	if c, err := config.Parse("c.yml", []byte(inSource())); err != nil || c.ResendDelay != time.Minute || len(c.Alertmanagers) != 0 {
		t.Errorf("default config = %+v, %v", c, err)
	}
	for text, want := range map[string]string{
		"resend_delay: 500ms":                 "resend_delay must be at least 1s",
		"alertmanagers: [{url: 'http://a'}]":  "name is required",
		"alertmanagers: [{name: a}]":          `Alertmanager "a": url is required`,
		"alertmanagers: [a]":                  "Alertmanager must be a mapping",
		"alertmanagers: [{name: a, type: x}]": `unknown field "type" in Alertmanager`,
		"alertmanagers: [{name: a, url: 'http://a'}, {name: a, url: 'http://b'}]": `Alertmanager "a" is defined twice`,
	} {
		if _, err := config.Parse("c.yml", []byte(text+"\n"+inSource())); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", text, err, want)
		}
	}
	c.Alertmanagers[0].TLS.CAFile = "/does/not/exist"
	if _, err := evaluation.New(c, nil, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), `Alertmanager "a"`) {
		t.Errorf("error = %v for a missing CA", err)
	}
}

func TestCLIRunSends(t *testing.T) {
	am := newAlertmanager(t)
	address := answer(t, 200, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"host":"a"},"value":[1,"3"]}]}}`)
	dir := t.TempDir()
	conf := writeRules(t, dir, "c.yml", "evaluation_interval: 50ms\nexternal_labels: {region: eu}\nalertmanagers: [{name: m, url: '"+am.URL+"'}]\ndatasources: [{name: a, type: prometheus, url: '"+address+"'}]\n")
	file := writeRules(t, dir, "r.yml", inRule("alert: A", "expr: up"))
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	var stderr bytes.Buffer
	if code := runCLI(ctx, &stderr, "run", "--listen", "", "--config", conf, file); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if am.count() != 1 || am.all()[0][0].Labels["region"] != "eu" {
		t.Errorf("requests = %+v, want one alert, logs:\n%s", am.all(), &stderr)
	}
	if strings.Contains(stderr.String(), "no Alertmanager") {
		t.Errorf("logs = %s", &stderr)
	}
}

func TestNotifyChangeDuringRequest(t *testing.T) {
	received, release := make(chan struct{}, 2), make(chan struct{})
	am := newAlertmanager(t)
	record := am.Config.Handler
	am.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- struct{}{}
		<-release
		record.ServeHTTP(w, r)
	})
	m := newNotifier(t, slog.New(slog.DiscardHandler), nil, am.URL)
	stop := start(m)
	m.Send(firing("a"))
	<-received
	resolved := firing("a")
	resolved.EndsAt = resolved.StartsAt
	m.Send(resolved)
	close(release)
	waitFor(t, "second request", func() bool { return am.count() == 2 })
	stop()
	if got := am.all()[1]; len(got) != 1 || !got[0].EndsAt.Equal(resolved.EndsAt) {
		t.Errorf("second request = %+v, want the resolved alert", got)
	}
}

func TestDeliveryCancellation(t *testing.T) {
	for _, mode := range []string{"before", "sent", "idle", "retry", "flush"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				var logs bytes.Buffer
				loop := delivery.New("items", slog.New(slog.NewTextHandler(&logs, nil)), func(ctx context.Context) (bool, error) {
					calls++
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					if mode == "flush" {
						time.Sleep(6 * time.Second)
						return true, nil
					}
					cancel()
					return mode == "sent", nil
				})
				if mode == "before" {
					cancel()
				}
				if mode == "retry" {
					loop.Send = func(ctx context.Context) (bool, error) {
						calls++
						if calls == 1 {
							go func() { time.Sleep(time.Millisecond); cancel() }()
						}
						return false, errors.New("retry")
					}
				}
				if mode == "flush" {
					loop.Flush()
					if log := logs.String(); !strings.Contains(log, "level=ERROR") || !strings.Contains(log, "the last items are not sent") || !strings.Contains(log, context.DeadlineExceeded.Error()) {
						t.Errorf("missing flush failure: %s", log)
					}
				} else {
					loop.Run(ctx)
				}
				want := 1
				switch mode {
				case "before":
					want = 0
				case "flush":
					want = 2
				}
				if calls != want {
					t.Errorf("got %d calls, want %d", calls, want)
				}
			})
		})
	}
}

func BenchmarkNotifyLocal(b *testing.B) {
	const count = 1000
	m, err := notify.New(nil, map[string]string{"region": "west"}, nil, "", slog.New(slog.DiscardHandler), func(batch []notify.Alert) {
		if len(batch) != count || batch[0].Labels["region"] != "west" {
			b.Fatal("invalid batch")
		}
	})
	if err != nil {
		b.Fatal(err)
	}
	list := make([]notify.Alert, count)
	for i := range list {
		list[i] = notify.Alert{Labels: map[string]string{"alertname": "Down", "instance": fmt.Sprint(i)}}
	}
	for b.Loop() {
		m.Send(list...)
	}
}

func TestNotifyLocalOnly(t *testing.T) {
	input := notify.Alert{Labels: map[string]string{"alertname": "Down", "alertgroup": "ops", "region": "west"}}
	var got []notify.Alert
	receive := func(batch []notify.Alert) { got = append(got, batch...) }
	m, err := notify.New(nil, map[string]string{"region": "east", "team": "infra"}, nil, "http://ba", slog.New(slog.DiscardHandler), receive, receive)
	if err != nil {
		t.Fatal(err)
	}
	m.Send(input)
	if len(got) != 2 || got[0].Labels["region"] != "west" || got[0].Labels["team"] != "infra" || got[0].GeneratorURL != "http://ba/ba-ui/#/rules?group=ops&rule=Down" {
		t.Fatalf("local notifications: %+v", got)
	}
	got[0].Labels["region"] = "changed"
	if input.Labels["region"] != "west" || input.Labels["team"] != "" {
		t.Fatal("modified original labels")
	}
}
