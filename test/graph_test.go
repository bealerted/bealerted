package test

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/remotewrite"
)

func TestThreshold(t *testing.T) {
	const none = "none"
	for _, tt := range []struct {
		expr, prom, metrics string // An empty metrics is the same as prom.
	}{
		{"cpu > 0.9", "cpu | > 0.9", ""},
		{"(cpu >= 0.9)", "cpu | >= 0.9", ""},
		{"0.9 < cpu", "cpu | > 0.9", ""},
		{"10 >= sum by (job) (up)", "sum by (job) (up) | <= 10", "sum(up) by(job) | <= 10"},
		{"up == 0", "up | == 0", ""},
		{"up != 1", "up | != 1", ""},
		{"rate(errors[5m]) / rate(all[5m]) > 5 / 100", "rate(errors[5m]) / rate(all[5m]) | > 0.05", ""},
		{"time() - last > (2 * -3600) + 1", "time() - last | > -7199", ""},
		{"cpu > 0.9 and on (host) load > 5", "cpu | > 0.9 others", ""},
		{"(cpu > 0.9 unless maintenance) and up", "cpu | > 0.9 others", ""},
		{"cpu > 0.9 > 0.5", "cpu > 0.9 | > 0.5", ""},
		{"cpu > limit", none, ""},
		{"cpu > bool 0.9", none, ""},
		{"cpu > 0.9 or load > 5", none, ""},
		{"sum(cpu > 0.9)", none, ""},
		{"(cpu > 0.9) * 100", none, ""},
		{"absent(up)", none, ""},
		{"cpu > 1 / 0", none, ""},
		{"vector(1)", none, ""},
		{"cpu >", none, ""},
		{"sum(rate(x)) > 1k", none, "sum(rate(x)) | > 1000"},
	} {
		for language, want := range map[query.Language]string{query.PromQL: tt.prom, query.MetricsQL: tt.metrics} {
			if want == "" {
				want = tt.prom
			}
			got := none
			if found, ok := language.Threshold(tt.expr); ok {
				got = fmt.Sprintf("%s | %s %v", found.Expr, found.Op, found.Value)
				if found.Others {
					got += " others"
				}
			}
			if got != want {
				t.Errorf("%s, %s: %q, want %q", language, tt.expr, got, want)
			}
		}
	}
	if _, ok := query.LogsQL.Threshold("* | stats count() n | filter n:>5"); ok {
		t.Error("LogsQL has a threshold")
	}
}

// graphServer has series whose values change with the time.
type graphServer struct {
	*httptest.Server
	mu    sync.Mutex
	asked []url.Values
	fail  bool
	hang  chan struct{}
}

// valueAt gives the minutes of the hour, and nothing for the first ten.
func valueAt(at time.Time) (float64, bool) {
	m := at.UTC().Minute()
	return float64(m), m >= 10
}

func newGraphServer(t *testing.T) *graphServer {
	t.Helper()
	s := &graphServer{}
	parse := func(text string) time.Time {
		if at, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return at
		}
		return time.Time{}
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		expr := r.Form.Get("query")
		s.mu.Lock()
		fail, hang := s.fail, s.hang
		if expr != "1" {
			form := url.Values{"path": {r.URL.Path}, "tenant": {r.Header.Get("Tenant")}}
			for name, values := range r.Form {
				form[name] = values
			}
			s.asked = append(s.asked, form)
		}
		s.mu.Unlock()
		if hang != nil && expr != "1" {
			select {
			case <-hang:
			case <-r.Context().Done():
			}
		}
		if fail {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var hosts []string
		if strings.HasPrefix(expr, "cpu") {
			hosts = []string{`"__name__":"cpu","host":"a","severity":"raw"`, `"__name__":"cpu","host":"b","severity":"raw"`}
		}
		var series []string
		kind := "vector"
		for _, labels := range hosts {
			if strings.HasSuffix(r.URL.Path, "/query") {
				at := parse(r.Form.Get("time"))
				if v, ok := valueAt(at); ok {
					series = append(series, fmt.Sprintf(`{"metric":{%s},"value":[%d,"%v"]}`, labels, at.Unix(), v))
				}
				continue
			}
			kind = "matrix"
			step, _ := strconv.ParseFloat(r.Form.Get("step"), 64)
			var values []string
			for at := parse(r.Form.Get("start")); !at.After(parse(r.Form.Get("end"))); at = at.Add(time.Duration(step * float64(time.Second))) {
				if v, ok := valueAt(at); ok {
					values = append(values, fmt.Sprintf(`[%.3f,"%v"]`, float64(at.UnixMilli())/1000, v))
				}
			}
			series = append(series, fmt.Sprintf(`{"metric":{%s},"values":[%s]}`, labels, strings.Join(values, ",")))
		}
		if strings.HasSuffix(r.URL.Path, "_range") {
			kind = "matrix"
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"`+kind+`","result":[`+strings.Join(series, ",")+`]}}`)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *graphServer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = nil
}

type graphAnswer struct {
	Datasource, Query, Expr string
	Threshold               *struct {
		Op     string
		Value  float64
		Others bool
	}
	For, Step float64
	From      time.Time
	Points    int
	Series    []struct {
		Labels map[string]string
		Values []*float64
	}
}

func graphPath(start time.Time, more string, labels ...string) string {
	query := url.Values{"start": {start.Format(time.RFC3339Nano)}}
	for _, one := range labels {
		name, value, _ := strings.Cut(one, "=")
		query.Add("label", name+"="+strconv.Quote(value))
	}
	return "/api/bealerted/v1/alert-graph?" + query.Encode() + more
}

func (r *running) graph(path string) graphAnswer {
	r.t.Helper()
	var answer graphAnswer
	if status, body := r.request("GET", path); status != 200 || json.Unmarshal([]byte(body), &answer) != nil {
		r.t.Fatalf("%s: status %d: %s", path, status, body)
	}
	return answer
}

// The groups are never evaluated during the test, and do not look for missing data, so that only the queries of
// the graphs are seen.
const graphRules = `
groups:
  - name: g
    interval: 10m
    eval_offset: 9m
    missing_data: false
    datasource: %[1]s
    params: {extra: [one]}
    headers: ["Tenant: seven"]
    labels: {team: "{{ $labels.host }}-team"}
    rules:
      - {alert: Cpu, expr: cpu > 50, labels: {severity: page}, for: 20m}
      - {alert: Cpu, expr: cpu > 20, labels: {severity: warning}}
      - {alert: Two, expr: "cpu > limit"}
      - {alert: Nothing, expr: nothing > 1}
`

func TestAlertGraph(t *testing.T) {
	server := newGraphServer(t)
	r := startService(t, "datasources: [{name: prom, type: prometheus, url: '"+server.URL+"'}, {name: vm, type: victoriametrics, url: '"+server.URL+"'}]\n",
		map[string]string{"r.yml": fmt.Sprintf(graphRules, "prom"), "vm.yml": strings.Replace(fmt.Sprintf(graphRules, "vm"), "name: g", "name: other", 1)})
	start := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Hour).Add(20*time.Minute + 123456789)
	labels := []string{"alertname=Cpu", "alertgroup=g", "severity=page", "host=a", "team=a-team", "exported_severity=raw", "cluster=added-later"}
	server.reset()
	end := start.Add(3 * time.Hour)
	g := r.graph(graphPath(start, "&end="+url.QueryEscape(end.Format(time.RFC3339Nano)), labels...))
	if g.Datasource != "prom" || g.Query != "cpu > 50" || g.Expr != "cpu" || g.Threshold == nil || g.Threshold.Op != ">" || g.Threshold.Value != 50 || g.For != 1200 {
		t.Errorf("graph = %+v", g)
	}
	// 3 hours, with a quarter of them on both sides, and the 20 minutes of the for before.
	if want := start.Add(-60 * time.Minute); !g.From.Equal(want) || g.Step != 600 || g.Points != 29 {
		t.Errorf("times: from %v, want %v, step %v, %d points", g.From, want, g.Step, g.Points)
	}
	if len(g.Series) != 1 || g.Series[0].Labels["host"] != "a" || len(g.Series[0].Values) != g.Points {
		t.Fatalf("series = %+v", g.Series)
	}
	for i, got := range g.Series[0].Values {
		want, ok := valueAt(g.From.Add(time.Duration(i) * 10 * time.Minute))
		if ok != (got != nil) || ok && *got != want {
			t.Errorf("value %d: %v, want %v, %t", i, got, want, ok)
		}
	}
	server.mu.Lock()
	if len(server.asked) != 1 || server.asked[0].Get("path") != "/api/v1/query_range" || server.asked[0].Get("extra") != "one" || server.asked[0].Get("tenant") != "seven" || server.asked[0].Get("query") != "cpu" {
		t.Errorf("queries = %v", server.asked)
	}
	server.mu.Unlock()

	// The severity tells which rule it is.
	labels[2] = "severity=warning"
	if g := r.graph(graphPath(start, "&range=1h", labels...)); g.Threshold.Value != 20 || g.Points != 7 || !g.From.Equal(start.Add(-30*time.Minute)) {
		t.Errorf("other rule: %+v", g)
	}
	// It still fires: nothing is asked in the future.
	if g := r.graph(graphPath(start, "", labels...)); g.Points > 120 || g.From.Add(time.Duration(float64(g.Points-1)*g.Step)*time.Second).After(time.Now()) || g.Points < 60 {
		t.Errorf("firing: %+v points from %v", g.Points, g.From)
	}
	// A comparison with another series has no threshold: the values are those of the rule.
	if g := r.graph(graphPath(start, "&range=1h", "alertname=Two", "alertgroup=g", "host=b", "severity=raw")); g.Threshold != nil || g.Expr != "cpu > limit" || len(g.Series) != 1 {
		t.Errorf("without threshold: %+v", g)
	}
	if g := r.graph(graphPath(start, "&range=1h", "alertname=Nothing", "alertgroup=g")); g.Series == nil || len(g.Series) != 0 {
		t.Errorf("without data: %+v", g)
	}
	if g := r.graph(graphPath(start, "&range=1h", append(labels[:3:3], "host=c")...)); len(g.Series) != 0 {
		t.Errorf("another host: %+v", g)
	}

	// VictoriaMetrics receives the same queries as for the rule.
	server.reset()
	labels[1] = "alertgroup=other"
	g = r.graph(graphPath(start, "&range=1d", labels...))
	server.mu.Lock()
	defer server.mu.Unlock()
	if g.Step != 1800 || g.Points > 60 || len(server.asked) != g.Points || server.asked[0].Get("path") != "/api/v1/query" || server.asked[0].Get("step") != "5m" || server.asked[0].Get("nocache") != "1" {
		t.Errorf("step %v, %d points, %d queries such as %v", g.Step, g.Points, len(server.asked), server.asked[0])
	}
}

func TestAlertGraphErrors(t *testing.T) {
	server := newGraphServer(t)
	r := startService(t, "datasources: [{name: prom, type: prometheus, url: '"+server.URL+"/secret-path'}]\n", map[string]string{"r.yml": fmt.Sprintf(graphRules, "prom")})
	start := time.Now().Add(-time.Hour)
	labels := []string{"alertname=Cpu", "alertgroup=g", "severity=page", "host=a"}
	good := graphPath(start, "", labels...)
	for _, tt := range []struct {
		path string
		code int
		want string
	}{
		{"/api/bealerted/v1/alert-graph", 400, "invalid label"},
		{strings.Replace(good, "start=", "begin=", 1), 400, "invalid start"},
		{graphPath(time.Now().Add(time.Hour), "", labels...), 400, "in the future"},
		{good + "&end=2020-01-01T00:00:00Z", 400, "invalid end"},
		{good + "&end=x", 400, "invalid end"},
		{good + "&range=1s", 400, "invalid range"},
		{good + "&range=32d", 400, "invalid range"},
		{good + "&range=x", 400, "invalid range"},
		{good + "&label=" + url.QueryEscape(`host=~"a"`), 400, "is not a label"},
		{graphPath(start, "", "alertname=Cpu", "host=a"), 404, "no rule of this bealerted"},
		{graphPath(start, "", "alertname=Other", "alertgroup=g"), 404, "no rule of this bealerted"},
		{graphPath(start, "", "alertname=Cpu", "alertgroup=g", "severity=low"), 404, "no rule of this bealerted"},
	} {
		if code, body := r.request("GET", tt.path); code != tt.code || !strings.Contains(body, tt.want) {
			t.Errorf("%s: status %d: %s, want %d: %s", tt.path, code, body, tt.code, tt.want)
		}
	}
	// Nobody can ask for something else than what a rule has.
	server.reset()
	r.graph(good + "&query=password&expr=password")
	server.mu.Lock()
	if len(server.asked) != 1 || server.asked[0].Get("query") != "cpu" {
		t.Errorf("queries = %v", server.asked)
	}
	server.fail = true
	server.mu.Unlock()
	if code, body := r.request("GET", good); code != 502 || !strings.Contains(body, `"data source \"prom\"`) || strings.Contains(body, "secret-path") {
		t.Errorf("source in error: status %d: %s", code, body)
	}
	server.CloseClientConnections()
	server.Close()
	if code, body := r.request("GET", good); code != 502 || strings.Contains(body, "secret-path") {
		t.Errorf("source down: status %d: %s", code, body)
	}

	receiver := storedRunning(t, server.URL)
	startStored(t, receiver)
	if code, body := receiver.request("GET", good); code != 404 || !strings.Contains(body, "does not evaluate rules") {
		t.Errorf("without rules: status %d: %s", code, body)
	}
}

// Two graphs at most are read at the same time, and the next one waits.
func TestAlertGraphLimit(t *testing.T) {
	server := newGraphServer(t)
	r := startService(t, "datasources: [{name: prom, type: prometheus, url: '"+server.URL+"'}]\n", map[string]string{"r.yml": fmt.Sprintf(graphRules, "prom")})
	server.reset()
	server.mu.Lock()
	server.hang = make(chan struct{})
	server.mu.Unlock()
	path := graphPath(time.Now().Add(-time.Hour), "", "alertname=Cpu", "alertgroup=g", "severity=page", "host=a")
	var all sync.WaitGroup
	for range 5 {
		all.Go(func() {
			if code, body := r.request("GET", path); code != 200 {
				t.Errorf("status %d: %s", code, body)
			}
		})
	}
	asked := func() int {
		server.mu.Lock()
		defer server.mu.Unlock()
		return len(server.asked)
	}
	waitFor(t, "two queries", func() bool { return asked() == 2 })
	time.Sleep(50 * time.Millisecond)
	if n := asked(); n != 2 {
		t.Errorf("%d queries together", n)
	}
	close(server.hang)
	all.Wait()
	if n := asked(); n != 5 {
		t.Errorf("%d queries", n)
	}
}

// On real servers, a value of the graph is beyond the threshold when the rule matches, and only then.
func TestIntegrationAlertGraph(t *testing.T) {
	for kind, variable := range map[datasource.Type]string{datasource.VictoriaMetrics: "BEALERTED_TEST_VICTORIAMETRICS_URL", datasource.Prometheus: "BEALERTED_TEST_PROMETHEUS_URL"} {
		t.Run(string(kind), func(t *testing.T) {
			address := serverURL(t, variable)
			client := newClient(t, kind, address, nil)
			metric := fmt.Sprintf("graph_%d", time.Now().UnixNano())
			var series []remotewrite.Series
			end := time.Now().Add(-31 * time.Second)
			for n, host := range []string{"a", "b"} {
				one := remotewrite.Series{Labels: labels{"__name__": metric, "host": host}}
				// Without samples for 12 minutes, the series disappears.
				for i := range 100 {
					if i > 40 && i < 64 {
						continue
					}
					one.Samples = append(one.Samples, remotewrite.Sample{Time: end.Add(time.Duration(i-99) * 30 * time.Second), Value: float64(i * (n + 1) % 60)})
				}
				series = append(series, one)
			}
			if err := newWriter(t, slog.New(slog.DiscardHandler), address+"/api/v1/write").Push(t.Context(), series); err != nil {
				t.Fatal(err)
			}
			eventually(t, client, datasource.Query{Expr: metric, Time: time.Now(), Interval: time.Minute})
			exprs := []string{metric + " > 30", "20 >= max by (host) (" + metric + ")", "delta(" + metric + "[3m]) != 0 and " + metric + " > 10"}
			if kind == datasource.VictoriaMetrics {
				exprs = append(exprs, "increase("+metric+") > 5")
			}
			content := "groups:\n  - name: g\n    interval: 1m\n    eval_delay: 0s\n    eval_alignment: false\n    rules:\n"
			for i, expr := range exprs {
				content += fmt.Sprintf("      - {alert: A%d, expr: %q}\n", i, expr)
			}
			r := startService(t, fmt.Sprintf("datasources: [{name: m, type: %s, url: '%s'}]\n", kind, address), map[string]string{"r.yml": content})
			for i, expr := range exprs {
				g := r.graph(graphPath(end.Add(-20*time.Minute), "&range=40m", fmt.Sprintf("alertname=A%d", i), "alertgroup=g", "host=b", "region=eu"))
				if g.Threshold == nil || g.Step != 60 || len(g.Series) != 1 {
					t.Fatalf("%s: %+v", expr, g)
				}
				matched, missing := 0, 0
				for n, value := range g.Series[0].Values {
					at := g.From.Add(time.Duration(n) * time.Minute).Truncate(time.Millisecond)
					result, err := client.Query(t.Context(), datasource.Query{Expr: strings.Split(expr, " and ")[0], Time: at, Interval: time.Minute, Params: url.Values{"nocache": {"1"}}})
					if err != nil {
						t.Fatal(err)
					}
					var want *float64
					for _, s := range result.Samples {
						if s.Labels["host"] == "b" {
							want = &s.Value
						}
					}
					limit := g.Threshold.Value
					beyond := value != nil && map[string]bool{">": *value > limit, "<=": *value <= limit, "!=": *value != limit}[g.Threshold.Op]
					if beyond != (want != nil) || beyond && *want != *value {
						t.Errorf("%s at %s: the graph is beyond the threshold: %t, the rule matches: %t", expr, at, beyond, want != nil)
					}
					if beyond {
						matched++
					}
					if value == nil {
						missing++
					}
				}
				if matched == 0 || matched == g.Points || missing == 0 {
					t.Errorf("%s: %d points match and %d are missing of %d: the test is too weak", expr, matched, missing, g.Points)
				}
			}
		})
	}
}
