package test

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
)

const emptyVector = `{"status":"success","data":{"resultType":"vector","result":[]}}`

var evalTime = time.Date(2026, 1, 2, 3, 4, 5, 500_000_000, time.UTC)

func newClient(t testing.TB, kind datasource.Type, address string, edit func(*datasource.Config)) *datasource.Client {
	t.Helper()
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	config := datasource.Config{Name: "test", Type: kind, Config: httpclient.Config{URL: u, Timeout: 5 * time.Second}}
	if edit != nil {
		edit(&config)
	}
	client, err := datasource.New(config, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// answer starts a server that always gives the same answer.
func answer(t *testing.T, status int, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestDatasourceRequest(t *testing.T) {
	tests := []struct {
		name  string
		kind  datasource.Type
		query datasource.Query
		path  string
		form  url.Values
	}{
		{
			"Prometheus", datasource.Prometheus,
			datasource.Query{Expr: "up", Time: evalTime, Interval: time.Minute},
			"/prefix/api/v1/query",
			url.Values{"query": {"up"}, "time": {"2026-01-02T03:04:05.5Z"}},
		},
		{
			"VictoriaMetrics", datasource.VictoriaMetrics,
			datasource.Query{Expr: "up", Time: evalTime, Interval: 1500 * time.Millisecond, Params: url.Values{"nocache": {"1"}, "query": {"other"}}},
			"/prefix/api/v1/query",
			url.Values{"query": {"up"}, "time": {"2026-01-02T03:04:05.5Z"}, "step": {"5m"}, "nocache": {"1"}},
		},
		{
			"VictoriaMetrics with another step", datasource.VictoriaMetrics,
			datasource.Query{Expr: "up", Time: evalTime, Interval: time.Minute, Params: url.Values{"step": {"30s"}}},
			"/prefix/api/v1/query",
			url.Values{"query": {"up"}, "time": {"2026-01-02T03:04:05.5Z"}, "step": {"30s"}},
		},
		{
			"Loki", datasource.Loki,
			datasource.Query{Expr: "vector(1)", Time: evalTime, Interval: time.Minute},
			"/prefix/loki/api/v1/query",
			url.Values{"query": {"vector(1)"}, "time": {"2026-01-02T03:04:05.5Z"}},
		},
		{
			"VictoriaLogs", datasource.VictoriaLogs,
			datasource.Query{Expr: "error | stats count() n", Time: evalTime, Interval: time.Minute},
			"/prefix/select/logsql/stats_query",
			url.Values{"query": {"error | stats count() n"}, "time": {"2026-01-02T03:04:05.5Z"}, "start": {"2026-01-02T03:03:05.5Z"}, "end": {"2026-01-02T03:04:05.5Z"}},
		},
		{
			"VictoriaLogs with a time filter", datasource.VictoriaLogs,
			datasource.Query{Expr: "_time:5m error | stats count() n", Time: evalTime, Interval: time.Minute},
			"/prefix/select/logsql/stats_query",
			url.Values{"query": {"_time:5m error | stats count() n"}, "time": {"2026-01-02T03:04:05.5Z"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var path string
			var form url.Values
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				path, form = r.URL.Path, r.PostForm
				_, _ = io.WriteString(w, emptyVector)
			}))
			defer server.Close()
			result, err := newClient(t, tt.kind, server.URL+"/prefix/", nil).Query(context.Background(), tt.query)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(result.Samples) != 0 {
				t.Errorf("samples = %v, want none", result.Samples)
			}
			if path != tt.path {
				t.Errorf("path = %s, want %s", path, tt.path)
			}
			if !reflect.DeepEqual(form, tt.form) {
				t.Errorf("form = %v\nwant   %v", form, tt.form)
			}
		})
	}
}

func TestDatasourceHeaders(t *testing.T) {
	var got http.Header
	var host string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, host = r.Header, r.Host
		_, _ = io.WriteString(w, emptyVector)
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "secret")
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	query := func(client *datasource.Client, headers ...document.Header) {
		t.Helper()
		if _, err := client.Query(context.Background(), datasource.Query{Expr: "up", Headers: headers}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	t.Run("basic", func(t *testing.T) {
		query(newClient(t, datasource.Prometheus, server.URL, func(c *datasource.Config) { c.Username, c.Password = "u", "p" }))
		if got.Get("Authorization") != "Basic dTpw" {
			t.Errorf("Authorization = %q", got.Get("Authorization"))
		}
	})
	t.Run("bearer", func(t *testing.T) {
		query(newClient(t, datasource.Prometheus, server.URL, func(c *datasource.Config) { c.BearerToken = "abc" }))
		if got.Get("Authorization") != "Bearer abc" {
			t.Errorf("Authorization = %q", got.Get("Authorization"))
		}
	})
	t.Run("renewed file", func(t *testing.T) {
		client := newClient(t, datasource.Prometheus, server.URL, func(c *datasource.Config) { c.BearerTokenFile = file })
		for _, token := range []string{"one", "two"} {
			write(token)
			query(client)
			if got.Get("Authorization") != "Bearer "+token {
				t.Errorf("Authorization = %q, want the token %s", got.Get("Authorization"), token)
			}
		}
	})
	t.Run("missing file", func(t *testing.T) {
		for _, edit := range []func(*datasource.Config){
			func(c *datasource.Config) { c.BearerTokenFile = file + "x" },
			func(c *datasource.Config) { c.Username, c.PasswordFile = "u", file+"x" },
		} {
			_, err := newClient(t, datasource.Prometheus, server.URL, edit).Query(context.Background(), datasource.Query{Expr: "up"})
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("error = %v, want a missing file", err)
			}
		}
	})
	t.Run("custom", func(t *testing.T) {
		client := newClient(t, datasource.Prometheus, server.URL, func(c *datasource.Config) {
			c.Headers = []document.Header{{Name: "X-A", Value: "source"}, {Name: "X-B", Value: "source"}, {Name: "host", Value: "vm.internal"}}
		})
		query(client, document.Header{Name: "X-B", Value: "group"})
		if got.Get("X-A") != "source" || got.Get("X-B") != "group" || host != "vm.internal" {
			t.Errorf("X-A = %q, X-B = %q, Host = %q", got.Get("X-A"), got.Get("X-B"), host)
		}
		if _, sent := got["Idempotency-Key"]; sent {
			t.Error("Idempotency-Key was sent")
		}
	})
}

func TestDatasourceResult(t *testing.T) {
	query := func(kind datasource.Type, body string) (datasource.Result, error) {
		return newClient(t, kind, answer(t, http.StatusOK, body), nil).Query(context.Background(),
			datasource.Query{Expr: "* | stats count() n", Interval: time.Minute})
	}

	t.Run("vector", func(t *testing.T) {
		got, err := query(datasource.VictoriaMetrics, `{"status":"success","isPartial":true,"warnings":["slow"],"data":{"resultType":"vector","result":[
			{"metric":{"__name__":"up","job":"a"},"value":[1.5,"0.25"]},{"metric":{},"value":[1,"+Inf"]},{"value":[1,"-1e3"]}]}}`)
		if err != nil {
			t.Fatal(err)
		}
		want := datasource.Result{Partial: true, Warnings: []string{"slow"}, Samples: []datasource.Sample{
			{Labels: map[string]string{"__name__": "up", "job": "a"}, Value: 0.25},
			{Labels: map[string]string{}, Value: math.Inf(1)},
			{Labels: map[string]string{}, Value: -1000},
		}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %+v\nwant %+v", got, want)
		}
	})
	t.Run("partial", func(t *testing.T) {
		none := `{"status":"success","warnings":["%s"],"data":{"resultType":"vector","result":[]}}`
		for warning, want := range map[string]bool{
			`receive series from Addr: store:10901: rpc error: code = Unavailable`:                               true, // Thanos.
			`remote_read: remote server http://a returned HTTP status 500`:                                       true,
			`PromQL warning: encountered a mix of histograms and floats for aggregation (1:1)`:                   false,
			`PromQL info: metric might not be a counter, name does not end in _total/_sum/_count/_bucket: \"a\"`: false,
			`3 more warning annotations omitted`:                                                                 false,
		} {
			if got, err := query(datasource.Prometheus, fmt.Sprintf(none, warning)); err != nil || got.Partial != want || len(got.Warnings) != 1 {
				t.Errorf("%s: %+v, %v", warning, got, err)
			}
			if got, err := query(datasource.VictoriaMetrics, fmt.Sprintf(none, warning)); err != nil || got.Partial {
				t.Errorf("VictoriaMetrics: %s: %+v, %v", warning, got, err)
			}
		}
	})
	t.Run("scalar", func(t *testing.T) {
		got, err := query(datasource.Prometheus, `{"status":"success","data":{"resultType":"scalar","result":[1,"NaN"]}}`)
		if err != nil || len(got.Samples) != 1 || !math.IsNaN(got.Samples[0].Value) || len(got.Samples[0].Labels) != 0 {
			t.Errorf("got %+v, %v, want NaN", got, err)
		}
	})
	t.Run("logs", func(t *testing.T) {
		got, err := query(datasource.VictoriaLogs, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"n","host":"a"},"value":[1,"3"]}]}}`)
		want := []datasource.Sample{{Labels: map[string]string{"stats_result": "n", "host": "a"}, Value: 3}}
		if err != nil || !reflect.DeepEqual(got.Samples, want) {
			t.Errorf("got %+v, %v, want %+v", got.Samples, err, want)
		}
	})
}

func TestDatasourceErrors(t *testing.T) {
	vector := func(series string) string {
		return `{"status":"success","data":{"resultType":"vector","result":[` + series + `]}}`
	}
	tests := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"error of the server", 422, `{"status":"error","errorType":"execution","error":"too many series"}`, `data source "test": HTTP status 422 Unprocessable Entity: too many series`},
		{"HTML page", 502, "<h1>Bad\n  gateway</h1>", "HTTP status 502 Bad Gateway: <h1>Bad gateway</h1>"},
		{"empty error", 401, "", "HTTP status 401 Unauthorized"},
		{"redirection", 302, "", "HTTP status 302 Found"},
		{"no content", 204, "", "HTTP status 204"},
		{"not JSON", 200, "hello", "invalid response"},
		{"empty", 200, "", "invalid response"},
		{"error with status 200", 200, `{"status":"error","error":"oops"}`, "oops"},
		{"JSON of something else", 200, `{}`, "the query failed"},
		{"matrix", 200, `{"status":"success","data":{"resultType":"matrix","result":[]}}`, `unexpected result type "matrix"`},
		{"histogram", 200, vector(`{"metric":{"a":"b"},"histogram":[1,{}]}`), "native histograms are not supported"},
		{"vector not a list", 200, `{"status":"success","data":{"resultType":"vector","result":{}}}`, "invalid response"},
		{"scalar not a pair", 200, `{"status":"success","data":{"resultType":"scalar","result":[1]}}`, "a value must be a pair"},
		{"value not a list", 200, vector(`{"value":1}`), "invalid response"},
		{"value not a string", 200, vector(`{"value":[1,2]}`), "a value must be a string"},
		{"value not a number", 200, vector(`{"value":[1,"a"]}`), "invalid syntax"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newClient(t, datasource.Prometheus, answer(t, tt.status, tt.body), nil).Query(context.Background(), datasource.Query{Expr: "up"})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
			if got.Samples != nil {
				t.Errorf("samples returned with an error: %v", got.Samples)
			}
		})
	}
}

func TestDatasourceLogsWithoutRange(t *testing.T) {
	client := newClient(t, datasource.VictoriaLogs, "http://127.0.0.1:1", nil)
	for expr, want := range map[string]string{
		"error | stats count() n": "no time filter",
		"error":                   "stats",
	} {
		if _, err := client.Query(context.Background(), datasource.Query{Expr: expr}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", expr, err, want)
		}
	}
}

func TestDatasourceNetworkErrors(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer server.Close()
		defer close(release)
		client := newClient(t, datasource.Prometheus, server.URL, func(c *datasource.Config) { c.Timeout = 20 * time.Millisecond })
		_, err := client.Query(context.Background(), datasource.Query{Expr: "up"})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no response within 20ms") {
			t.Errorf("error = %v, want a timeout", err)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := newClient(t, datasource.Prometheus, "http://127.0.0.1:1", nil).Query(ctx, datasource.Query{Expr: "up"})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want canceled", err)
		}
	})
	t.Run("unreachable, token in the URL", func(t *testing.T) {
		_, err := newClient(t, datasource.Prometheus, "http://127.0.0.1:1/?token=s3cret", nil).Query(context.Background(), datasource.Query{Expr: "up"})
		if err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("error = %v, want one without the token", err)
		}
	})
	t.Run("truncated answer", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "1000")
			_, _ = io.WriteString(w, emptyVector)
		}))
		defer server.Close()
		_, err := newClient(t, datasource.Prometheus, server.URL, nil).Query(context.Background(), datasource.Query{Expr: "up"})
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("error = %v, want an unexpected EOF", err)
		}
	})
}

func TestDatasourceRedirectKeepsSecrets(t *testing.T) {
	var reached atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	defer other.Close()
	server := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer server.Close()
	_, err := newClient(t, datasource.Prometheus, server.URL, nil).Query(context.Background(), datasource.Query{Expr: "up"})
	if err == nil || reached.Load() {
		t.Errorf("error = %v, redirection followed = %t", err, reached.Load())
	}
}

func TestDatasourceTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, emptyVector)
	}))
	defer server.Close()
	server.Config.ErrorLog = nil
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	query := func(settings httpclient.TLS) error {
		client := newClient(t, datasource.Prometheus, server.URL, func(c *datasource.Config) { c.TLS = settings })
		_, err := client.Query(context.Background(), datasource.Query{Expr: "up"})
		return err
	}
	if err := query(httpclient.TLS{}); err == nil {
		t.Error("an unknown certificate was accepted")
	}
	if err := query(httpclient.TLS{CAFile: ca}); err != nil {
		t.Errorf("with the CA: %v", err)
	}
	if err := query(httpclient.TLS{CAFile: ca, ServerName: "other.test"}); err == nil {
		t.Error("a certificate for another name was accepted")
	}
	if err := query(httpclient.TLS{InsecureSkipVerify: true}); err != nil {
		t.Errorf("without verification: %v", err)
	}

	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, settings := range map[string]httpclient.TLS{
		"missing CA":     {CAFile: ca + "x"},
		"CA without PEM": {CAFile: empty},
		"missing key":    {CertFile: ca, KeyFile: ca + "x"},
	} {
		if _, err := datasource.New(datasource.Config{Name: "a", Config: httpclient.Config{TLS: settings}}, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), `data source "a"`) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

func TestDatasourceCanceledRange(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := newClient(t, datasource.VictoriaMetrics, "http://localhost", nil)
	if _, err := client.QueryRange(ctx, datasource.Query{Expr: "up", Time: evalTime, Interval: time.Minute}, 1000); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled range: %v", err)
	}
}

func BenchmarkCanceledRange(b *testing.B) {
	ctx, cancel := context.WithCancel(b.Context())
	cancel()
	client := newClient(b, datasource.VictoriaMetrics, "http://localhost", nil)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := client.QueryRange(ctx, datasource.Query{Expr: "up", Time: evalTime, Interval: time.Minute}, 10000); !errors.Is(err, context.Canceled) {
			b.Fatal(err)
		}
	}
}
