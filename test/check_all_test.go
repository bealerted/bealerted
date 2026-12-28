package test

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/tool"
)

// checkAll runs the command in a new directory with these files.
func checkAll(t *testing.T, files map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	directory := t.TempDir()
	t.Chdir(directory)
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i, arg := range args {
		args[i] = strings.ReplaceAll(arg, "$DIR", directory)
	}
	var out, errs strings.Builder
	code = tool.Run(t.Context(), append([]string{"check-all"}, args...), "1", &out, &errs)
	return code, out.String(), errs.String()
}

const (
	oneServer   = "servers: [{name: main, url: \"http://localhost:9093\"}]\n"
	oneProduct  = "products: [{name: shop, title: Shop, unavailable: [{matchers: [alertname=Down]}]}]\n"
	oneSource   = "datasources: [{name: vm, type: victoriametrics, url: \"http://localhost:8428\"}]\n"
	oneRoute    = "route: {receiver: ops}\nreceivers: [{name: ops}]\n"
	oneRule     = "groups: [{name: g, rules: [{alert: Down, expr: up == 0}]}]\n"
	wrongRule   = "groups:\n  - name: g\n    rules:\n      - {alert: Down, expr: up == 0, for: 5x}\n"
	oneTest     = "rule_files: [rules.yml]\ntests: [{interval: 1m}]\n"
	oneAction   = "actions: [{name: clean, when: [{matchers: [alertname=Full]}], command: [/bin/true]}]\n"
	oneService  = "services: [{name: grafana, version: {url: \"http://localhost:3000/api/health\", json: version}}]\n"
	oneDatabase = "database: {type: sqlite}\n"
)

func TestCheckAllFinds(t *testing.T) {
	for name, c := range map[string]struct {
		path, content, kind string
	}{
		"name of the program":              {"ba-dashboard.yml", oneServer, "ba-dashboard"},
		"name that starts with it":         {"ba-display-office.yaml", oneServer, "ba-display"},
		"with a dot":                       {"ba-incident.prod.yml", oneServer, "ba-incident"},
		"directory":                        {"prod/ba-dashboard/config.yml", oneServer, "ba-dashboard"},
		"content of ba-status":             {"a.yml", oneServer + oneProduct, "ba-status"},
		"content of ba-incident":           {"a.yml", oneServer + oneDatabase, "ba-incident"},
		"content of ba-display":            {"a.yml", oneServer + "screens: [{name: office}]\n", "ba-display"},
		"content of ba-action":             {"a.yml", oneServer + oneAction, "ba-action"},
		"content of ba-inventory":          {"a.yml", oneService, "ba-inventory"},
		"content of bealerted":             {"a.yml", oneSource, "bealerted"},
		"content of Alertmanager":          {"a.yml", oneRoute, "alertmanager"},
		"a route in bealerted.yml":         {"bealerted.yml", oneRoute, "bealerted"},
		"Alertmanager next to bealerted":   {"bealerted/alertmanager.yml", oneRoute, "alertmanager"},
		"rules":                            {"a.yml", oneRule, "rules"},
		"objectives":                       {"a.yml", objectiveFile, "rules"},
		"rules next to bealerted":          {"bealerted/bealerted-rules.yml", oneRule, "rules"},
		"web configuration":                {"bealerted/web.yml", "http_server_config: {http2: true}\nbasic_auth_users: {}\n", "web"},
		"content that wins over directory": {"ba-status/am.yml", oneRoute, "alertmanager"},

		"other file with a version": {"a.yml", "version: 2\nslos: {}\n", ""},
		"nothing":                   {"a.yml", "a: 1\n", ""},
		"a list":                    {"a.yml", "[1, 2]\n", ""},
		"empty":                     {"a.yml", "", ""},
		"not YAML":                  {"ba-dashboard.txt", oneServer, ""},
		"hidden":                    {".github/ba-dashboard.yml", oneServer, ""},
		"Kubernetes":                {"ba-status.yaml", "apiVersion: v1\nkind: ConfigMap\n", ""},
		"Docker Compose":            {"ba-status.yml", "services: {status: {image: x}}\n", ""},
		"Prometheus":                {"prometheus.yml", "global: {}\nrule_files: []\nstorage: {}\nscrape_configs: []\n", ""},
		"OpenAPI":                   {"openapi.yaml", "openapi: 3.1.0\ninfo: {}\npaths: {}\nservers: [{url: /}]\n", ""},
		"same name, package":        {"packaging/bealerted.yaml", "name: bealerted\narch: amd64\ncontents: []\n", ""},
		"templates of a chart":      {"templates/a.yaml", "{{ if .Values.a }}\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{c.path: c.content}
			if name == "templates of a chart" {
				files["Chart.yaml"] = "apiVersion: v2\nname: a\n"
			}
			code, out, errs := checkAll(t, files, "--output", "json")
			var got struct {
				Files    []struct{ File, Program string }
				Problems []any
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if len(got.Problems) > 0 || (c.kind == "") != (code == 1) {
				t.Errorf("code %d: %s%s", code, out, errs)
			}
			if c.kind == "" {
				if len(got.Files) > 0 || !strings.Contains(errs, "no file of these programs") {
					t.Errorf("files = %v, stderr = %s", got.Files, errs)
				}
			} else if len(got.Files) != 1 || got.Files[0].File != c.path || got.Files[0].Program != c.kind {
				t.Errorf("files = %v, want %s", got.Files, c.kind)
			}
		})
	}
}

func TestCheckAllText(t *testing.T) {
	code, out, errs := checkAll(t, map[string]string{
		"bealerted.yml":          oneSource + "rule_files: [rules.yml]\n",
		"rules.yml":              oneRule,
		"tests.yml":              oneTest,
		"ba-status.yml":          oneServer + oneProduct,
		"docker/docker.yml":      "services: {}\n",
		"node_modules/a/bad.yml": wrongRule,
	})
	want := []string{
		"ba-status.yml: valid, servers: 1, products: 1", "bealerted.yml: valid, data sources: 1", "rules.yml: valid, groups: 1, rules: 1",
		"tests.yml: valid, tests: 1", "files: 4, errors: 0, warnings: 0, other YAML files: 1\n",
	}
	if code != 0 || errs != "" || slices.ContainsFunc(want, func(text string) bool { return !strings.Contains(out, text) }) {
		t.Errorf("code %d\n%s%s", code, out, errs)
	}
	if strings.Count(out, "rules.yml: valid") != 1 {
		t.Errorf("the rules are checked twice:\n%s", out)
	}
}

func TestCheckAllProblems(t *testing.T) {
	for name, c := range map[string]struct {
		files map[string]string
		args  []string
		code  int
		want  string
	}{
		"position":    {map[string]string{"ba-status.yml": oneServer + "products:\n  - {name: shop, titel: Shop, unavailable: [{matchers: [alertname=Down]}]}\n"}, nil, 1, "ba-status.yml:3:18: product \"shop\": unknown field \"titel\" in product\n"},
		"once":        {map[string]string{"bealerted.yml": oneSource + "rule_files: [rules.yml]\n", "rules.yml": wrongRule}, nil, 1, "rules.yml:4:43: group \"g\": rule \"Down\": invalid \"for\": invalid duration \"5x\"\n"},
		"absolute":    {map[string]string{"rules.yml": wrongRule}, []string{"$DIR"}, 1, "rules.yml:4:43: group \"g\": rule \"Down\": invalid \"for\": invalid duration \"5x\"\n"},
		"other file":  {map[string]string{"bealerted.yml": oneSource + "rule_files: [rules.yml]\n", "rules.yml": "groups: [{name: g, rules: [{record: a, expr: up}]}]\n"}, nil, 1, "rules.yml: recording rules require remote_write in the configuration\n"},
		"no rule":     {map[string]string{"bealerted.yml": oneSource + "# no/*.yml\nrule_files:\n  - no/*.yml\n"}, []string{"--allow-missing"}, 1, "bealerted.yml:4: no/*.yml: no such file\n"},
		"missing":     {map[string]string{"bealerted.yml": oneSource + "web:\n  tls_server_config:\n    cert_file: c.pem\n    key_file: k.pem\n"}, nil, 1, "bealerted.yml:4:16: invalid cert_file: open c.pem: no such file or directory\n"},
		"not here":    {map[string]string{"bealerted.yml": oneSource + "web:\n  tls_server_config:\n    cert_file: c.pem\n    key_file: k.pem\n"}, []string{"--allow-missing"}, 0, "bealerted.yml:4:16: warning: invalid cert_file: open c.pem: no such file or directory\n"},
		"source":      {map[string]string{"bealerted.yml": "datasources:\n  - {name: vm, type: victoriametrics, url: \"https://vm\", tls: {ca_file: ca.pem}}\n"}, nil, 1, "bealerted.yml:2: data source \"vm\": "},
		"ambiguous":   {map[string]string{"a.yml": oneServer, "rules.yml": oneRule}, nil, 0, "a.yml: warning: not checked, it can be for ba-action, "},
		"bad YAML":    {map[string]string{"a.yml": "a: [\n", "rules.yml": oneRule}, nil, 0, "a.yml:1: warning: not checked, it is not valid YAML: "},
		"bad, named":  {map[string]string{"ba-status.yml": "a: [\n"}, nil, 1, "ba-status.yml:1: "},
		"empty":       {map[string]string{"ba-status.yml": ""}, nil, 1, "ba-status.yml: the configuration is empty\n"},
		"no language": {map[string]string{"bealerted.yml": oneSource + "x: 1\n", "rules.yml": oneRule}, nil, 1, "rules.yml: warning: not checked, as bealerted.yml is invalid"},
		"given":       {map[string]string{"a.yml": oneServer}, []string{"ba-status=a.yml"}, 1, "a.yml:1:1: products must have at least one product\n"},
		"unknown":     {map[string]string{"a.yml": "a: 1\n"}, []string{"a.yml"}, 1, "a.yml: nothing tells which program this file is for"},
		"no file":     {nil, []string{"a.yml"}, 1, "a.yml: stat "},
		"no file, =":  {nil, []string{"--allow-missing", "ba-status=a.yml"}, 1, "a.yml: open a.yml: no such file"},
		"nothing":     {nil, nil, 1, "no file of these programs in .\n"},
		"output":      {nil, []string{"--output", "xml"}, 2, "want text, github, gitlab or json"},
		"option":      {nil, []string{"--nope"}, 2, "nope"},
	} {
		t.Run(name, func(t *testing.T) {
			code, out, errs := checkAll(t, c.files, c.args...)
			if code != c.code || strings.Count(errs, c.want) != 1 {
				t.Errorf("code %d, want %d and %q\n%s%s", code, c.code, c.want, out, errs)
			}
		})
	}
}

// The secrets of the files are never shown, whatever is wrong around them.
func TestCheckAllSecrets(t *testing.T) {
	files := map[string]string{
		"bealerted.yml":    "datasources: [{name: vm, type: victoriametrics, url: \"http://u:hidden@x\", basic_auth: {username: u, password: hidden}, x: 1}]\nroute: {receiver: a}\nreceivers: [{name: a, webhook_configs: [{url: \"ftp://x/hidden\"}]}]\n",
		"ba-incident.yml":  "servers: [{name: a, url: \"http://u:hidden@x\"}]\ndatabase: {type: mysql, address: x, name: a, username: u, password: hidden, y: 1}\n",
		"ba-dashboard.yml": "servers: [{name: a, url: \"http://x\", headers: [hidden]}]\n",
		"web.yml":          "basic_auth_users: {ann: hidden}\n",
	}
	for _, output := range []string{"text", "github", "gitlab", "json"} {
		// Check each file alone so an error in one cannot hide a skipped file.
		for name, content := range files {
			t.Run(output+"/"+name, func(t *testing.T) {
				code, out, errs := checkAll(t, map[string]string{name: content}, "--output", output)
				if code != 1 {
					t.Errorf("exit code = %d, want 1", code)
				}
				report := out
				if output == "text" {
					report = errs
				}
				if !strings.Contains(report, name) {
					t.Errorf("the report does not mention %s", name)
				}
				if strings.Contains(out+errs, "hidden") {
					t.Error("the output contains a private value")
				}
			})
		}
	}
}

func TestCheckAllCI(t *testing.T) {
	files := map[string]string{"a,b/rules.yml": wrongRule + "      - {alert: Down, expr: up == 1, for: 5x}\n", "bad.yml": "a: [\n"}
	const message = `group "g": rule "Down": invalid "for": invalid duration "5x"`

	code, out, errs := checkAll(t, files, "--output", "github")
	if want := "::error file=a%2Cb/rules.yml,line=4,col=43::a,b/rules.yml:4:43: " + message + "\n"; code != 1 || errs != "" || !strings.Contains(out, want) || !strings.Contains(out, "\n::warning file=bad.yml,line=1::") {
		t.Errorf("code %d\n%s%s", code, out, errs)
	}

	code, out, errs = checkAll(t, files, "--output", "gitlab")
	var issues []struct {
		Description, Fingerprint, Severity string
		CheckName                          string `json:"check_name"`
		Location                           struct {
			Path  string
			Lines struct{ Begin int }
		}
	}
	if err := json.Unmarshal([]byte(out), &issues); err != nil || code != 1 || len(issues) != 3 {
		t.Fatalf("code %d, %v\n%s", code, err, out)
	}
	first, second := issues[0], issues[1]
	if first.Description != message || first.Location.Path != "a,b/rules.yml" || first.Location.Lines.Begin != 4 || first.Severity != "major" || first.CheckName == "" || issues[2].Severity != "minor" {
		t.Errorf("issues = %+v", issues)
	}
	if first.Fingerprint == "" || first.Fingerprint == second.Fingerprint {
		t.Error("two problems have the same fingerprint")
	}
	if !strings.Contains(errs, "a,b/rules.yml:4:43: "+message) {
		t.Errorf("the log of the job does not have the problems: %s", errs)
	}

	// Without any problem, both are still valid JSON.
	for output, want := range map[string]string{"gitlab": "[]\n", "json": `"problems": []`} {
		if code, out, _ := checkAll(t, map[string]string{"rules.yml": oneRule}, "--output", output); code != 0 || !strings.Contains(out, want) {
			t.Errorf("%s: code %d\n%s", output, code, out)
		}
	}
}

// In Kubernetes, the files of a mounted ConfigMap are links to a hidden directory.
func TestCheckAllLinks(t *testing.T) {
	directory := t.TempDir()
	t.Chdir(directory)
	for _, err := range []error{
		os.Mkdir("..data", 0o700),
		os.WriteFile("..data/ba-dashboard.yml", []byte(oneServer), 0o600),
		os.Symlink("..data/ba-dashboard.yml", "ba-dashboard.yml"),
		os.Symlink(".", "loop"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	if code := tool.Run(t.Context(), []string{"check-all"}, "1", &out, io.Discard); code != 0 || !strings.Contains(out.String(), "files: 1, errors: 0") {
		t.Errorf("code %d: %s", code, out.String())
	}
}
