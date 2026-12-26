package test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
)

type sourceState struct {
	Name, Type, Language, Address, State, LastError, LastFailure string
	Since, LastCheck, LastFailureAt                              time.Time
	Groups, Rules                                                int
	Queries, Failures, Partial                                   int
}

// gone is the address of a server that is down: nothing listens on this port. The one of a
// closed server may be used again at once.
const gone = "http://127.0.0.1:1"

func (r *running) sources() map[string]sourceState {
	r.t.Helper()
	status, body := r.request("GET", "/api/ui/v1/datasources")
	var list []sourceState
	if err := json.Unmarshal([]byte(body), &list); err != nil || status != 200 {
		r.t.Fatalf("status %d, %v: %s", status, err, body)
	}
	found := map[string]sourceState{}
	for _, s := range list {
		found[s.Name] = s
	}
	return found
}

func TestSources(t *testing.T) {
	const answer = `{"status":"success","data":{"resultType":"vector","result":[]}}`
	var (
		mu       sync.Mutex
		requests []*http.Request
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		requests = append(requests, r)
		mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/private") && r.Header.Get("X-Tenant") != "7":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "no tenant")
		case r.FormValue("query") == "wrong":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"status":"error","error":"bad expression"}`)
		case r.FormValue("query") == "half":
			_, _ = io.WriteString(w, strings.Replace(answer, `{`, `{"isPartial":true,`, 1))
		default:
			_, _ = io.WriteString(w, answer)
		}
	}))
	t.Cleanup(server.Close)

	conf := "evaluation_interval: 50ms\ndatasources:\n" +
		"  - {name: wrong, type: prometheus, url: '" + server.URL + "'}\n" +
		"  - {name: tenant, type: victoriametrics, url: '" + server.URL + "/private/hidden?token=hidden'}\n" +
		"  - {name: refused, type: prometheus, url: '" + server.URL + "/private'}\n" +
		"  - {name: logs, type: victorialogs, url: '" + server.URL + "/logs'}\n" +
		"  - {name: gone, type: prometheus, url: '" + gone + "', bearer_token: hidden}\n"
	group := func(name, source, list string) string {
		return "  - {name: " + name + ", datasource: " + source + ", " + list + "}\n"
	}
	r := startService(t, conf, map[string]string{"r.yml": "groups:\n" +
		group("a", "wrong", "rules: [{alert: A, expr: wrong}, {alert: B, expr: up}]") + group("b", "wrong", "rules: [{alert: C, expr: half}]") +
		group("c", "tenant", "headers: ['X-Tenant: 7'], rules: [{alert: D, expr: up}]") + group("d", "gone", "rules: [{alert: E, expr: up}]")})
	waitFor(t, "checks", func() bool {
		for _, s := range r.sources() {
			if s.State == "unknown" {
				return false
			}
		}
		s := r.sources()
		return s["wrong"].Failures > 1 && s["wrong"].Partial > 0 && s["gone"].Failures > 0
	})
	got := r.sources()
	for name, want := range map[string]sourceState{
		// A wrong rule does not mean that the server is down.
		"wrong": {Type: "prometheus", Language: "PromQL", State: "up", Groups: 2, Rules: 3},
		// The check has the headers of the group.
		"tenant": {Type: "victoriametrics", Language: "MetricsQL", State: "up", Groups: 1, Rules: 1},
		// These have no rule.
		"refused": {Type: "prometheus", Language: "PromQL", State: "down"},
		"logs":    {Type: "victorialogs", Language: "LogsQL", State: "up"},
		"gone":    {Type: "prometheus", Language: "PromQL", State: "down", Groups: 1, Rules: 1},
	} {
		s := got[name]
		if s.Type != want.Type || s.Language != want.Language || s.State != want.State || s.Groups != want.Groups || s.Rules != want.Rules {
			t.Errorf("%s = %+v", name, s)
		}
		if s.LastCheck.IsZero() || !s.Since.Equal(s.LastCheck) || (s.LastError == "") != (s.State == "up") {
			t.Errorf("%s: check = %+v", name, s)
		}
	}
	if s := got["wrong"]; !strings.Contains(s.LastFailure, "bad expression") || s.LastFailureAt.IsZero() || s.Failures >= s.Queries {
		t.Errorf("queries = %+v", s)
	}
	if s := got["refused"]; !strings.Contains(s.LastError, "401") || s.Queries != 0 {
		t.Errorf("refused = %+v", s)
	}
	if !strings.Contains(got["gone"].LastError, "connection refused") {
		t.Errorf("gone = %+v", got["gone"])
	}
	if got["tenant"].Address != server.URL {
		t.Errorf("address = %s", got["tenant"].Address)
	}
	if _, body := r.request("GET", "/api/ui/v1/datasources"); strings.Contains(body, "hidden") {
		t.Errorf("secrets: %s", body)
	}
	for _, line := range []string{
		`bealerted_datasource_up{datasource="wrong"} 1`, `bealerted_datasource_up{datasource="gone"} 0`,
		`bealerted_datasource_queries_total{datasource="logs"} 0`, `bealerted_datasource_query_failures_total{datasource="tenant"} 0`,
	} {
		if !r.metric(line) {
			t.Errorf("no %s", line)
		}
	}
	mu.Lock()
	for _, request := range requests {
		if strings.HasPrefix(request.URL.Path, "/logs") {
			// It must not read all the logs.
			start, _ := time.Parse(time.RFC3339Nano, request.Form.Get("start"))
			end, _ := time.Parse(time.RFC3339Nano, request.Form.Get("end"))
			if request.URL.Path != "/logs/select/logsql/stats_query" || start.IsZero() || end.Sub(start) != time.Second {
				t.Errorf("check of the logs: %s %v", request.URL, request.Form)
			}
		}
	}
	mu.Unlock()

	// A reload keeps what is known, unless the data source changes.
	r.write("bealerted.conf", strings.Replace(conf, "{name: gone, type: prometheus, url: '"+gone, "{name: gone, type: prometheus, url: '"+server.URL, 1))
	r.reload()
	after := r.sources()
	if !after["wrong"].LastCheck.Equal(got["wrong"].LastCheck) || after["wrong"].Queries < got["wrong"].Queries {
		t.Errorf("after a reload: %+v, before: %+v", after["wrong"], got["wrong"])
	}
	waitFor(t, "check of the new address", func() bool { return r.sources()["gone"].State == "up" })
	if s := r.sources()["gone"]; s.LastError != "" || s.Failures != 0 {
		t.Errorf("new address = %+v", s)
	}
}

func TestSourcesNone(t *testing.T) {
	if status, body := startReceiver(t).request("GET", "/api/ui/v1/datasources"); status != 200 || strings.TrimSpace(body) != "[]" {
		t.Errorf("without rules: status %d: %s", status, body)
	}
}

// pipeListener gives connections that stay in the program.
type pipeListener struct {
	connections chan net.Conn
	closed      chan struct{}
}

func (l pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.connections:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l pipeListener) Close() error {
	close(l.closed)
	return nil
}

func (l pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe"} }

// simulateServer answers to all the addresses during a test with a simulated time, in which the
// network does not work.
func simulateServer(t *testing.T, handler http.HandlerFunc) {
	listener := pipeListener{make(chan net.Conn), make(chan struct{})}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		listener.connections <- server
		return client, nil
	}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	server := &http.Server{ReadHeaderTimeout: time.Hour, Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		transport.CloseIdleConnections()
		http.DefaultTransport = previous
	})
}

// TestSourceSchedule checks a data source that stops and comes back, with a simulated time.
func TestSourceSchedule(t *testing.T) {
	var down atomic.Bool
	var checks atomic.Int64
	synctest.Test(t, func(t *testing.T) {
		simulateServer(t, func(w http.ResponseWriter, _ *http.Request) {
			checks.Add(1)
			if down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"scalar","result":[1,"1"]}}`)
		})

		c, err := config.Parse("c.yml", []byte("datasources: [{name: a, type: prometheus, url: 'http://a'}]\n"))
		if err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		// The only rule is not evaluated during the test.
		group := rules.Group{Name: "g", Datasource: "a", Interval: 1000 * time.Hour, Rules: []rules.Rule{{Alert: "A", Expr: "up"}}}
		engine, err := evaluation.New(c, []rules.File{{Groups: []rules.Group{group}}}, slog.New(slog.NewTextHandler(logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		if s := engine.Status().Sources[0]; s.Up() || !s.CheckedAt.IsZero() {
			t.Errorf("before the start: %+v", s)
		}
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { engine.Run(ctx); close(done) }()
		at := func(after time.Duration, up bool, since time.Duration, count int64) {
			t.Helper()
			time.Sleep(time.Until(start.Add(after)))
			synctest.Wait()
			s := engine.Status().Sources[0]
			if s.Up() != up || !s.Since.Equal(start.Add(since)) || checks.Load() != count {
				t.Errorf("after %s: %+v, %d checks, want up %v since %s, %d checks", after, s, checks.Load(), up, since, count)
			}
		}
		at(time.Second, true, 0, 1)
		at(65*time.Second, true, 0, 3)
		down.Store(true)
		at(89*time.Second, true, 0, 3)
		at(125*time.Second, false, 90*time.Second, 5)
		down.Store(false)
		at(151*time.Second, true, 150*time.Second, 6)
		cancel()
		<-done
		if text := logs.String(); strings.Count(text, "the data source is down") != 1 || strings.Count(text, "the data source is up again") != 1 {
			t.Errorf("logs = %s", text)
		}
	})
}
