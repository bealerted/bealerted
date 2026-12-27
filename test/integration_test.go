package test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/notify"
)

// These tests run against real servers. Each one is skipped unless its variable
// holds the URL of an empty server.

func serverURL(t *testing.T, variable string) string {
	t.Helper()
	address := os.Getenv(variable)
	if address == "" {
		t.Skip(variable + " is not set")
	}
	return strings.TrimSuffix(address, "/")
}

func post(t *testing.T, address, body string) {
	t.Helper()
	response, err := http.Post(address, "application/json", strings.NewReader(body)) //nolint:gosec // Test server.
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode >= 300 {
		t.Fatalf("%s: %s", address, response.Status)
	}
}

// eventually queries until there is a result, as new data takes time to appear.
func eventually(t *testing.T, client *datasource.Client, q datasource.Query) []datasource.Sample {
	t.Helper()
	for range 120 {
		result, err := client.Query(context.Background(), q)
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Samples) > 0 {
			return result.Samples
		}
		time.Sleep(250 * time.Millisecond)
		q.Time = time.Now()
	}
	t.Fatalf("no result for %s", q.Expr)
	return nil
}

func TestIntegrationVictoriaMetrics(t *testing.T) {
	address := serverURL(t, "BEALERTED_TEST_VICTORIAMETRICS_URL")
	// VictoriaMetrics hides the samples of the last 30 seconds by default.
	at := strconv.FormatInt(time.Now().Add(-time.Minute).UnixMilli(), 10)
	post(t, address+"/api/v1/import/prometheus", `bealerted_test{job="a"} 42 `+at+"\n")
	client := newClient(t, datasource.VictoriaMetrics, address, nil)
	got := eventually(t, client, datasource.Query{Expr: "last_over_time(bealerted_test) keep_metric_names", Time: time.Now(), Interval: time.Minute})
	if len(got) != 1 || got[0].Value != 42 || got[0].Labels["job"] != "a" {
		t.Errorf("got %+v", got)
	}
	checkScalarAndError(t, client)
	checkRange(t, client)
}

func TestIntegrationPrometheus(t *testing.T) {
	client := newClient(t, datasource.Prometheus, serverURL(t, "BEALERTED_TEST_PROMETHEUS_URL"), nil)
	got := eventually(t, client, datasource.Query{Expr: "vector(42)", Time: time.Now(), Interval: time.Minute})
	if len(got) != 1 || got[0].Value != 42 {
		t.Errorf("got %+v", got)
	}
	checkScalarAndError(t, client)
	checkRange(t, client)
}

// The values must be at the times asked, or a replay would write them elsewhere.
func checkRange(t *testing.T, client *datasource.Client) {
	t.Helper()
	const count = 100
	start := time.Now().Add(-3 * time.Hour).Truncate(time.Minute)
	results, err := client.QueryRange(context.Background(), datasource.Query{Expr: "time()", Time: start, Interval: time.Minute}, count)
	if err != nil {
		t.Fatal(err)
	}
	for i, result := range results {
		if want := float64(start.Unix() + int64(i)*60); len(result.Samples) != 1 || result.Samples[0].Value != want {
			t.Fatalf("result %d = %+v, want %v", i, result, want)
		}
	}
}

func checkScalarAndError(t *testing.T, client *datasource.Client) {
	t.Helper()
	if got := eventually(t, client, datasource.Query{Expr: "1 + 1", Time: time.Now()}); len(got) != 1 || got[0].Value != 2 {
		t.Errorf("1 + 1 = %+v", got)
	}
	_, err := client.Query(context.Background(), datasource.Query{Expr: "sum(", Time: time.Now()})
	if err == nil || !strings.Contains(err.Error(), "HTTP status 4") {
		t.Errorf("error = %v, want a status 4xx", err)
	}
}

func TestIntegrationVictoriaLogs(t *testing.T) {
	address := serverURL(t, "BEALERTED_TEST_VICTORIALOGS_URL")
	now := time.Now().UTC()
	line := func(age time.Duration, host string) string {
		return `{"_msg":"error","_time":"` + now.Add(-age).Format(time.RFC3339Nano) + `","host":"` + host + `"}` + "\n"
	}
	post(t, address+"/insert/jsonline?_stream_fields=host", line(10*time.Second, "a")+line(20*time.Second, "a")+line(10*time.Minute, "a"))
	client := newClient(t, datasource.VictoriaLogs, address, nil)

	// The old log is outside of the interval.
	got := eventually(t, client, datasource.Query{Expr: "error | stats by (host) count() n", Time: now, Interval: 5 * time.Minute})
	if len(got) != 1 || got[0].Value != 2 || got[0].Labels["host"] != "a" || got[0].Labels["stats_result"] != "n" {
		t.Errorf("got %+v, want 2 logs", got)
	}
	got = eventually(t, client, datasource.Query{Expr: "_time:1h error | stats count() n", Time: now, Interval: time.Minute})
	if len(got) != 1 || got[0].Value != 3 {
		t.Errorf("got %+v, want 3 logs", got)
	}
}

func TestIntegrationAlertmanager(t *testing.T) {
	address := serverURL(t, "BEALERTED_TEST_ALERTMANAGER_URL")
	m := newNotifier(t, slog.New(slog.DiscardHandler), nil, address)
	now := time.Now()
	send := func(ends time.Time) {
		m.Send(notify.Alert{
			Labels: labels{"alertname": "Integration", "utf8 é": "x"}, Annotations: labels{"summary": "s"},
			StartsAt: now.Add(-time.Minute), EndsAt: ends, ExpiresAt: now.Add(time.Hour),
		})
		m.Flush()
	}
	active := func() string {
		response, err := http.Get(address + "/api/v2/alerts?filter=alertname%3D%22Integration%22") //nolint:gosec // Test server.
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	send(now.Add(time.Minute))
	if got := active(); !strings.Contains(got, `"summary":"s"`) || !strings.Contains(got, `"region":"eu"`) {
		t.Errorf("alerts = %s, want the one sent", got)
	}
	send(now)
	if got := strings.TrimSpace(active()); got != "[]" {
		t.Errorf("alerts = %s, want none once resolved", got)
	}
}

// The checks of the data sources must be accepted by all of them.
func TestIntegrationSources(t *testing.T) {
	for name, variable := range map[string]string{
		"victoriametrics": "BEALERTED_TEST_VICTORIAMETRICS_URL", "victorialogs": "BEALERTED_TEST_VICTORIALOGS_URL", "prometheus": "BEALERTED_TEST_PROMETHEUS_URL", "loki": "BEALERTED_TEST_LOKI_URL",
	} {
		t.Run(name, func(t *testing.T) {
			conf := "datasources: [{name: a, type: " + name + ", url: '" + serverURL(t, variable) + "'}]\n"
			expr := "up"
			switch name {
			case "victorialogs":
				expr = "'* | stats count() a'"
			case "loki":
				expr = "'count_over_time({a=\"b\"}[1m])'"
			}
			r := startService(t, conf, map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: "+expr)})
			waitFor(t, "check", func() bool { return r.sources()["a"].State != "unknown" })
			if s := r.sources()["a"]; s.State != "up" {
				t.Errorf("state = %+v", s)
			}
		})
	}
}
