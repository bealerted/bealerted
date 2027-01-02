package test

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/cli"
	"github.com/bealerted/bealerted/internal/command"
	"github.com/bealerted/bealerted/internal/tool"
)

func TestCLI(t *testing.T) {
	tests := []struct {
		name       string
		run        command.Runner // bealerted by default.
		args       []string
		wantCode   int
		wantStdout string
		wantUsage  bool
	}{
		{name: "version", args: []string{"version"}, wantStdout: "bealerted 1.2.3\n"},
		{name: "version option", args: []string{"--version"}, wantStdout: "bealerted 1.2.3\n"},
		{name: "version of a command", args: []string{"run", "--version"}, wantCode: 2, wantUsage: true},
		{name: "no argument", wantCode: 2, wantUsage: true},
		{name: "unknown command", args: []string{"unknown"}, wantCode: 2, wantUsage: true},
		{name: "command of ba-tool", args: []string{"check", "x.yml"}, wantCode: 2, wantUsage: true},
		{name: "tool: version", run: tool.Run, args: []string{"version"}, wantStdout: "ba-tool 1.2.3\n"},
		{name: "tool: version option", run: tool.Run, args: []string{"--version"}, wantStdout: "ba-tool 1.2.3\n"},
		{name: "tool: version of a command", run: tool.Run, args: []string{"check", "--version"}, wantCode: 2, wantUsage: true},
		{name: "tool: no argument", run: tool.Run, wantCode: 2, wantUsage: true},
		{name: "tool: command of bealerted", run: tool.Run, args: []string{"run"}, wantCode: 2, wantUsage: true},
		{name: "extra argument", args: []string{"version", "x"}, wantCode: 2, wantUsage: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer

			if tt.run == nil {
				tt.run = cli.Run
			}
			code := tt.run(context.Background(), tt.args, "1.2.3", &stdout, &stderr)

			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d", code, tt.wantCode)
			}
			if stdout.String() != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			if got := strings.Contains(stderr.String(), "Usage"); got != tt.wantUsage {
				t.Errorf("usage shown = %t, want %t (stderr = %q)", got, tt.wantUsage, stderr.String())
			}
		})
	}
}

// runProgram runs bealerted, or ba-tool if the command is one of its own.
func runProgram(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	if len(args) > 0 && slices.Contains([]string{"check", "replay", "test-rules", "test-receiver", "alerts", "send-alert", "silences", "add-silence", "update-silence",
		"end-silence", "import-silences", "route", "status"}, args[0]) {
		return tool.Run(ctx, args, version, stdout, stderr)
	}
	return cli.Run(ctx, args, version, stdout, stderr)
}

func runCLI(ctx context.Context, stderr io.Writer, args ...string) int {
	return runProgram(ctx, args, "", io.Discard, stderr)
}

// TestCLIBuild checks the version of the real programs, with and without the one of the Makefile.
func TestCLIBuild(t *testing.T) {
	for name, tt := range map[string]struct {
		flags []string
		want  string
	}{
		"make":       {[]string{"-ldflags", "-X main.version=1.2.3"}, `1\.2\.3`},
		"no version": {[]string{"-buildvcs=false"}, `dev`},
		"commit":     {[]string{"-buildvcs=auto"}, `(dev|\d+\.\d+\.\d+.*)`}, // The code may be without git.
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			programs := []string{"bealerted", "ba-tool", "ba-dashboard"}
			args := append([]string{"build", "-o", dir}, tt.flags...)
			for _, program := range programs {
				args = append(args, "../cmd/"+program)
			}
			if output, err := exec.Command("go", args...).CombinedOutput(); err != nil { //nolint:gosec // Fixed arguments.
				t.Fatalf("%v: %s", err, output)
			}
			for _, program := range programs {
				t.Run(program, func(t *testing.T) {
					file := filepath.Join(dir, program)
					output, err := exec.Command(file, "--version").Output() //nolint:gosec // The program above.
					if want := "^" + program + " " + tt.want + `\n$`; err != nil || !regexp.MustCompile(want).Match(output) {
						t.Errorf("version = %q, %v, want %s", output, err, want)
					}
				})
			}
		})
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestCLIVersionWriteError(t *testing.T) {
	if code := runProgram(context.Background(), []string{"version"}, "1.2.3", failingWriter{}, io.Discard); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
}

func TestCLICheck(t *testing.T) {
	dir := t.TempDir()
	good := writeRules(t, dir, "good.yml", inRule("alert: A", "expr: up == 0"))
	bad := writeRules(t, dir, "bad.yml", inRule("alert: A", "expr: sum("))

	t.Run("valid", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := runProgram(context.Background(), []string{"check", good}, "", &stdout, &stderr); code != 0 {
			t.Errorf("exit code = %d, want 0", code)
		}
		if want := good + ": valid, groups: 1, rules: 1\n"; stdout.String() != want {
			t.Errorf("stdout = %q, want %q", stdout.String(), want)
		}
		if stderr.Len() > 0 {
			t.Errorf("stderr = %q, want nothing", stderr.String())
		}
	})
	t.Run("invalid", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := runProgram(context.Background(), []string{"check", good, bad}, "", &stdout, &stderr); code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
		if !strings.Contains(stdout.String(), good) || strings.Contains(stdout.String(), bad) {
			t.Errorf("stdout = %q, want only the valid file", stdout.String())
		}
		if !strings.Contains(stderr.String(), bad+":5:15:") {
			t.Errorf("stderr = %q, want the position of the error", stderr.String())
		}
	})
	t.Run("no file", func(t *testing.T) {
		var stderr bytes.Buffer
		if code := runProgram(context.Background(), []string{"check"}, "", io.Discard, &stderr); code != 2 {
			t.Errorf("exit code = %d, want 2", code)
		}
		if !strings.Contains(stderr.String(), "Usage") {
			t.Errorf("stderr = %q, want the usage", stderr.String())
		}
	})
	t.Run("configuration", func(t *testing.T) {
		config := writeRules(t, dir, "config.yml", inSource())
		metricsql := writeRules(t, dir, "metricsql.yml", inRule("alert: A", "expr: rate(errors_total) > 0"))
		if code := runProgram(context.Background(), []string{"check", metricsql}, "", io.Discard, io.Discard); code != 0 {
			t.Errorf("without a configuration: exit code = %d, want 0", code)
		}
		var stdout, stderr bytes.Buffer
		if code := runProgram(context.Background(), []string{"check", "--config", config, metricsql}, "", &stdout, &stderr); code != 1 {
			t.Errorf("MetricsQL for Prometheus: exit code = %d, want 1", code)
		}
		if want := config + ": valid, data sources: 1, Alertmanagers: 0\n"; stdout.String() != want {
			t.Errorf("stdout = %q, want %q", stdout.String(), want)
		}
		if !strings.Contains(stderr.String(), "invalid expr") {
			t.Errorf("stderr = %q", stderr.String())
		}
		if code := runProgram(context.Background(), []string{"check", "--config", config}, "", io.Discard, io.Discard); code != 0 {
			t.Errorf("configuration alone: exit code = %d, want 0", code)
		}
		if code := runProgram(context.Background(), []string{"check", "--config", config}, "", failingWriter{}, io.Discard); code != 1 {
			t.Errorf("write error: exit code = %d, want 1", code)
		}
		if code := runProgram(context.Background(), []string{"check", "--config", bad, good}, "", io.Discard, io.Discard); code != 1 {
			t.Errorf("invalid configuration: exit code = %d, want 1", code)
		}
		if code := runProgram(context.Background(), []string{"check", "--foo", good}, "", io.Discard, io.Discard); code != 2 {
			t.Errorf("unknown option: exit code = %d, want 2", code)
		}
	})
	t.Run("write error", func(t *testing.T) {
		if code := runProgram(context.Background(), []string{"check", good}, "", failingWriter{}, io.Discard); code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
	})
}

// A file may need options of run: the check tells which ones, and only then.
func TestCLICheckAlone(t *testing.T) {
	dir := t.TempDir()
	writeRules(t, dir, "r.yml", "groups: [{name: a, rules: [{alert: A, expr: up}]}]\n")
	const (
		source = "datasources: [{name: m, type: prometheus, url: 'http://127.0.0.1:1'}]\n"
		rules  = source + "rule_files: [r.yml]\n"
		route  = "route: {receiver: a}\nreceivers: [{name: a}]\n"
		peers  = "cluster: {peers: ['http://127.0.0.1:2']}\n"
		open   = "web: {listen: '127.0.0.1:0'}\n"
		closed = "web: {listen: ''}\n"
	)
	for name, tt := range map[string]struct{ text, want string }{
		"rules":               {rules + open, ""},
		"rules, no address":   {rules + closed, ""},
		"cluster":             {route + peers + open, ""},
		"source only":         {source + route + open, "data sources: it needs rule_files"},
		"cluster of rules":    {rules + peers + open, "a cluster: it needs route"},
		"cluster, no address": {route + peers + closed, "a cluster: it needs listen"},
		"no address":          {route + closed, "a route without rules: it needs listen"},
		"log":                 {rules + open + "log_notifications: true\n", "log_notifications: it needs route"},
		"no token":            {route + peers + open + localAccounts(t), "a cluster with accounts or passwords: it needs token_file"},
		"no token, passwords": {route + peers + "web: {listen: '127.0.0.1:0', basic_auth_users: {a: '" + hashed(t, "a") + "'}}\n", "a cluster with accounts or passwords: it needs token_file"},
		"nothing":             {open, "nothing to do: it needs rule_files"},
		"accounts":            {rules + closed + localAccounts(t), "accounts: it needs listen"},
	} {
		path := writeRules(t, dir, "c.yml", tt.text)
		var stdout, stderr bytes.Buffer
		code := runProgram(t.Context(), []string{"check", "--config", path}, "", &stdout, &stderr)
		if told := strings.Contains(stdout.String(), "does not start with this file alone"); code != 0 || told != (tt.want != "") || !strings.Contains(stdout.String(), tt.want) {
			t.Errorf("%s: exit code = %d, stdout = %s, stderr = %s", name, code, &stdout, &stderr)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		if code := runProgram(ctx, []string{"run", "--config", path, "--storage-path", ""}, "", io.Discard, &stderr); (code == 0) != (tt.want == "") {
			t.Errorf("%s: run: exit code = %d, %s", name, code, &stderr)
		}
		cancel()
	}
}

// What run would refuse must not be valid.
func TestCLICheckFiles(t *testing.T) {
	dir := t.TempDir()
	const receiver = "route: {receiver: a}\nreceivers: [{name: a, webhook_configs: [{url: 'http://a', http_config: {tls_config: {ca_file: CA}}}]}]\n"
	certificate := httptest.NewTLSServer(nil)
	defer certificate.Close()
	writeRules(t, dir, "ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate().Raw})))
	empty := writeRules(t, dir, "empty.pem", "")
	writeRules(t, dir, "invalid.pem", "not a certificate")
	writeRules(t, dir, "token", "secret")
	for name, tt := range map[string]struct{ text, want string }{
		"valid":         {strings.Replace(receiver, "CA", "ca.pem", 1) + "cluster: {peers: ['http://b'], token_file: token, tls: {ca_file: ca.pem}}\n", ""},
		"channel":       {strings.Replace(receiver, "CA", "absent.pem", 1), "absent.pem"},
		"data source":   {"datasources: [{name: a, type: prometheus, url: 'https://a', tls: {ca_file: absent.pem}}]\n", "absent.pem"},
		"token":         {"cluster: {peers: ['http://b'], token_file: absent}\n", "absent"},
		"certificate":   {"cluster: {peers: ['http://b'], tls: {ca_file: absent.pem}}\n", "absent.pem"},
		"empty CA":      {"datasources: [{name: a, type: prometheus, url: 'https://a', tls: {ca_file: \"" + empty + "\"}}]\n", "empty.pem: no certificate found"},
		"invalid CA":    {"cluster: {peers: ['http://b'], tls: {ca_file: invalid.pem}}\n", "invalid.pem: no certificate found"},
		"notifications": {"cluster: {peers: ['http://b']}\nlog_notifications: true\n", "a cluster cannot be used with --log-notifications"},
	} {
		var stdout, stderr bytes.Buffer
		code := runProgram(context.Background(), []string{"check", "--config", writeRules(t, dir, "c.yml", tt.text)}, "", &stdout, &stderr)
		if (code == 0) != (tt.want == "") || !strings.Contains(stderr.String(), tt.want) || strings.Contains(stdout.String(), "valid, data sources") != (tt.want == "") {
			t.Errorf("%s: exit code = %d, stdout = %s, stderr = %s", name, code, &stdout, &stderr)
		}
	}
}
