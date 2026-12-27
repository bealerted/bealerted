package test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/query"
)

// inSource returns a configuration with a valid data source that has the given
// extra lines.
func inSource(lines ...string) string {
	return "datasources:\n  - name: a\n    type: prometheus\n    url: https://a\n    " + strings.Join(lines, "\n    ") + "\n"
}

func TestConfigParse(t *testing.T) {
	t.Setenv("BEALERTED_TEST_PASSWORD", "from-env")
	got, err := config.Parse("c.yml", []byte(`
datasources:
  - name: metrics
    type: victoriametrics
    url: https://vm:8428/prefix
    timeout: 5s
    headers: ["AccountID: 1"]
    basic_auth:
      username: user
      password: "%{BEALERTED_TEST_PASSWORD}"
    tls:
      ca_file: ca.pem
      cert_file: cert.pem
      key_file: key.pem
      server_name: vm.internal
      insecure_skip_verify: true
  - name: logs
    type: victorialogs
    url: http://vl:9428
    bearer_token_file: /run/token
  - name: prom
    type: prometheus
    url: http://prom:9090
`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got.Datasources) != 3 {
		t.Fatalf("got %d data sources, want 3", len(got.Datasources))
	}
	first := got.Datasources[0]
	if first.URL.String() != "https://vm:8428/prefix" {
		t.Errorf("url = %s", first.URL)
	}
	first.URL = nil
	want := datasource.Config{
		Name: "metrics", Type: datasource.VictoriaMetrics, Config: httpclient.Config{Timeout: 5 * time.Second,
			Headers:  []document.Header{{Name: "AccountID", Value: "1"}},
			Username: "user", Password: "from-env",
			TLS: httpclient.TLS{CAFile: "ca.pem", CertFile: "cert.pem", KeyFile: "key.pem", ServerName: "vm.internal", InsecureSkipVerify: true}},
	}
	if !reflect.DeepEqual(first, want) {
		t.Errorf("got  %+v\nwant %+v", first, want)
	}
	if logs := got.Datasources[1]; logs.Type != datasource.VictoriaLogs || logs.BearerTokenFile != "/run/token" || logs.Timeout != 30*time.Second {
		t.Errorf("unexpected data source: %+v", logs)
	}
	if prom := got.Datasources[2]; prom.Type != datasource.Prometheus || prom.Name != "prom" {
		t.Errorf("unexpected data source: %+v", prom)
	}
}

func TestConfigParseErrors(t *testing.T) {
	tests := []struct {
		name, content, want string
	}{
		{"empty", "", "c.yml: datasources must have at least one data source"},
		{"no data source", "datasources: []\n", "c.yml:1:1: datasources must have at least one data source"},
		{"null", "datasources:\n", "datasources must have at least one data source"},
		{"not a list", "datasources: {}\n", "datasources must be a list"},
		{"unknown field", "sources: []\ndatasources: [{name: a, type: prometheus, url: 'http://a'}]\n", `c.yml:1:1: unknown field "sources" in configuration`},
		{"two documents", inSource() + "---\n" + inSource(), "must be a single YAML document"},
		{"YAML syntax", "datasources: [\n", "c.yml:"},
		{"not a mapping", "datasources: [a]\n", "data source must be a mapping"},
		{"no name", "datasources: [{type: prometheus, url: 'http://a'}]\n", "c.yml:1:15: name is required"},
		{"empty name", "datasources: [{name: '', type: prometheus, url: 'http://a'}]\n", "name must not be empty"},
		{"duplicate name", "datasources:\n  - &a {name: a, type: prometheus, url: 'http://a'}\n  - *a\n", `data source "a" is defined twice`},
		{"no type", "datasources: [{name: a, url: 'http://a'}]\n", `data source "a": type is required`},
		{"unknown type", "datasources: [{name: a, type: sql, url: 'http://a'}]\n", `unknown type "sql", want victoriametrics, victorialogs, prometheus or loki`},
		{"no url", "datasources: [{name: a, type: prometheus}]\n", "url is required"},
		{"url without scheme", "datasources: [{name: a, type: prometheus, url: 'a:9090'}]\n", "invalid url"},
		{"url with a fragment", "datasources: [{name: a, type: prometheus, url: 'http://a/#b'}]\n", "must not have a fragment"},
		{"credentials in the url", "datasources: [{name: a, type: prometheus, url: 'http://u:s3cret@a'}]\n", "must not hold credentials"},
		{"invalid url with a password", "datasources: [{name: a, type: prometheus, url: 'http://u:s3cret@a:b'}]\n", "invalid url"},
		{"unknown source field", inSource("uri: a"), `unknown field "uri" in data source`},
		{"zero interval", "evaluation_interval: 0s\n" + inSource(), "c.yml:1:22: evaluation_interval must be positive"},
		{"zero timeout", inSource("timeout: 0s"), "timeout must be positive"},
		{"invalid timeout", inSource("timeout: 5x"), `invalid duration "5x"`},
		{"invalid header", inSource("headers: [s3cret]"), "invalid header in headers"},
		{"no username", inSource("basic_auth: {password: s3cret}"), "username is required"},
		{"two passwords", inSource("basic_auth: {username: u, password: s3cret, password_file: f}"), "password_file cannot be used with password"},
		{"two tokens", inSource("bearer_token: s3cret", "bearer_token_file: f"), "bearer_token_file cannot be used with bearer_token"},
		{"two authentications", inSource("basic_auth: {username: u}", "bearer_token: s3cret"), "bearer_token cannot be used with basic_auth"},
		{"token not a text", inSource("bearer_token: [s3cret]"), `invalid value for "bearer_token"`},
		{"certificate without key", inSource("tls: {cert_file: c}"), "cert_file and key_file must be set together"},
		{"tls over http", "datasources: [{name: a, type: prometheus, url: 'http://a', tls: {ca_file: c}}]\n", "tls requires an https url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := config.Parse("c.yml", []byte(tt.content))
			if err == nil {
				t.Fatalf("no error, want %q", tt.want)
			}
			if got != nil {
				t.Error("configuration returned with an error")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want %q", err, tt.want)
			}
			if lines := strings.Count(err.Error(), "\n") + 1; lines != 1 {
				t.Errorf("got %d errors, want 1:\n%v", lines, err)
			}
			if strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the error shows a secret: %v", err)
			}
		})
	}
}

func TestConfigLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.yml")
	if _, err := config.Load(path); !os.IsNotExist(err) {
		t.Errorf("error = %v, want a missing file", err)
	}
	if err := os.WriteFile(path, []byte(inSource()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestConfigResolve(t *testing.T) {
	vm := datasource.Config{Name: "vm", Type: datasource.VictoriaMetrics}
	vl := datasource.Config{Name: "vl", Type: datasource.VictoriaLogs}
	prom := datasource.Config{Name: "prom", Type: datasource.Prometheus}
	loki := datasource.Config{Name: "loki", Type: datasource.Loki}
	tests := []struct {
		name             string
		sources          []datasource.Config
		source, kind     string
		wantSource       string
		wantLanguage     query.Language
		wantErrorMessage string
	}{
		{"by name", []datasource.Config{vm, prom, vl}, "prom", "", "prom", query.PromQL, ""},
		{"by name, logs", []datasource.Config{vm, vl}, "vl", "vlogs", "vl", query.LogsQL, ""},
		{"single", []datasource.Config{prom}, "", "", "prom", query.PromQL, ""},
		{"single, logs", []datasource.Config{vl}, "", "", "vl", query.LogsQL, ""},
		{"metrics by default", []datasource.Config{vl, vm}, "", "", "vm", query.MetricsQL, ""},
		{"logs by type", []datasource.Config{vl, vm}, "", "vlogs", "vl", query.LogsQL, ""},
		{"by name, Loki", []datasource.Config{vm, loki}, "loki", "loki", "loki", query.LogQL, ""},
		{"Loki by type", []datasource.Config{vl, vm, loki}, "", "loki", "loki", query.LogQL, ""},
		{"Loki does not count", []datasource.Config{vl, vm, loki}, "", "vlogs", "vl", query.LogsQL, ""},
		{"Loki alone", []datasource.Config{loki}, "", "", "loki", query.LogQL, ""},
		{"wrong logs", []datasource.Config{vl, loki}, "loki", "vlogs", "loki", "", `cannot use the data source "loki", of type loki`},
		{"ambiguous", []datasource.Config{vm, vl, prom}, "", "", "", "", "set datasource to one of: vm, prom"},
		{"none for the type", []datasource.Config{vm}, "", "vlogs", "", "", "no data source"},
		{"unknown name", []datasource.Config{vm}, "x", "", "x", "", `unknown data source "x"`},
		{"wrong type", []datasource.Config{vm, vl}, "vm", "vlogs", "vm", "", `cannot use the data source "vm", of type victoriametrics`},
		{"unknown type", []datasource.Config{vm}, "", "graphite", "", "", "unsupported group type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := config.Config{Datasources: tt.sources}
			source, language, err := c.Resolve(tt.source, tt.kind)
			if source != tt.wantSource || language != tt.wantLanguage {
				t.Errorf("got %q, %q, want %q, %q", source, language, tt.wantSource, tt.wantLanguage)
			}
			if tt.wantErrorMessage == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErrorMessage) {
				t.Errorf("error = %v, want %q", err, tt.wantErrorMessage)
			}
		})
	}
}
