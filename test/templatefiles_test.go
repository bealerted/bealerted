package test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/files"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// writeTree writes files in a new directory, and returns it.
func writeTree(t *testing.T, contents map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range contents {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestFilesMatch(t *testing.T) {
	dir := writeTree(t, map[string]string{"a.yml": "", "b.yaml": "", "z.yml": "", "x/c.yml": "", "x/y/d.yml": "", "x/y/e.txt": "", "[f].yml": ""})
	for pattern, want := range map[string]string{
		"*.yml":        "[f].yml a.yml z.yml",
		"**/*.yml":     "[f].yml a.yml x/c.yml x/y/d.yml z.yml",
		"*.{yml,yaml}": "[f].yml a.yml b.yaml z.yml",
		"x/*":          "x/c.yml", // Not the directory.
		"[f].yml":      "[f].yml",
		"./a.yml":      "a.yml",
		"*/y/*":        "x/y/d.yml x/y/e.txt",
	} {
		paths, err := files.Match(filepath.Join(dir, pattern))
		for i := range paths {
			paths[i], _ = filepath.Rel(dir, paths[i])
		}
		if got := strings.Join(paths, " "); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", pattern, got, err, want)
		}
	}
	for pattern, want := range map[string]string{"x": "is a directory", "none*": "none*: no such file", "[": "syntax error in pattern", "none.yml": "no such file"} {
		if _, err := files.Match(filepath.Join(dir, pattern)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", pattern, err, want)
		}
	}
}

func TestTemplateFiles(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"a.tmpl": `{{ define "host" }}{{ .host | toUpper }}{{ end }}
{{ define "twice" }}first{{ end }}
{{ define "nested" }}<{{ template "host" . }}>{{ end }}
{{ define "link" }}{{ externalURL }}/{{ .arg0 }}/{{ .arg1 }}{{ end }}
{{ define "count" }}{{ query "up" | len }}{{ end }}
{{ define "missing" }}{{ .none }}{{ end }}
{{ define "layout" }}[{{ template "content" . }}]{{ end }}
{{ define "failing" }}{{ index . "host" 3 }}{{ end }}
{{ define "text" }}named text{{ end }}`,
		"z.tmpl":     `{{ define "twice" }}second{{ end }}`,
		"sub/c.tmpl": `{{ define "twice" }}nested{{ end }}The content of {{ .host }}`,
	})
	set, err := template.Load(filepath.Join(dir, "**/*.tmpl"), filepath.Join(dir, "a.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "a.tmpl"), filepath.Join(dir, "sub/c.tmpl"), filepath.Join(dir, "z.tmpl")}
	if !reflect.DeepEqual(set.Files, want) {
		t.Errorf("files = %v, want %v", set.Files, want)
	}
	data := template.AnnotationData{Labels: labels{"host": "db"}, Value: 3}
	for text, want := range map[string]string{
		`{{ template "host" $labels }}`:                                            "DB",
		`{{ template "nested" .Labels }} {{ template "host" .Labels }}`:            "<DB> DB",
		`{{ template "twice" }}`:                                                   "second",
		`{{ template "link" (args $labels.host $value) }}`:                         templateEnv.External.URL + "/db/3",
		`{{ template "count" }}`:                                                   "2",
		`{{ template "missing" $labels }}`:                                         "",
		`{{ template "c.tmpl" $labels }}`:                                          "The content of db",
		`{{ define "content" }}here{{ end }}{{ template "layout" . }}`:             "[here]",
		`{{ define "host" }}mine{{ end }}{{ template "nested" $labels }}`:          "<mine>",
		`{{ if true }}{{ range $labels }}{{ template "twice" }}{{ end }}{{ end }}`: "second",
		`{{ template "text" }}`:                                                    "named text",
		"no template":                                                              "no template",
	} {
		parsed, err := set.ParseAnnotation(text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		// Twice, as a template is expanded at each evaluation.
		for range 2 {
			if got, err := parsed.ExpandAnnotation(context.Background(), templateEnv, data); err != nil || got != want {
				t.Errorf("%s: %q, %v, want %q", text, got, err, want)
			}
		}
	}
	for text, want := range map[string]string{
		`{{ template "none" }}`:   `template "none" is not defined`,
		`{{ template "layout" }}`: `in template "layout": template "content" is not defined`,
	} {
		if _, err := set.ParseLabel(text); err == nil || err.Error() != want {
			t.Errorf("%s: error = %v, want %q", text, err, want)
		}
	}
	parsed, err := set.ParseLabel(`{{ template "failing" $labels }}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parsed.ExpandLabel(context.Background(), templateEnv, template.LabelData{Labels: data.Labels}); err == nil || !strings.HasPrefix(err.Error(), `template: a.tmpl:8:25: executing "failing" at <index`) {
		t.Errorf("error = %v, want the position in the file", err)
	}
}

func TestTemplateFileErrors(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"good.tmpl":     `{{ define "a" }}{{ end }}`,
		"unclosed.tmpl": "line\n{{ define \"b\" }}{{ .x",
		"function.tmpl": `{{ define "c" }}{{ foo }}{{ end }}`,
		// The variables of the rules do not exist there.
		"variable.tmpl": `{{ define "d" }}{{ $labels.x }}{{ end }}`,
	})
	_, err := template.Load(filepath.Join(dir, "*.tmpl"), filepath.Join(dir, "none"))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		filepath.Join(dir, "unclosed.tmpl") + ":2: unclosed action",
		filepath.Join(dir, "function.tmpl") + `:1: function "foo" not defined`,
		filepath.Join(dir, "variable.tmpl") + `:1: undefined variable "$labels"`,
		filepath.Join(dir, "none") + ": no such file",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "good.tmpl") {
		t.Errorf("error = %q for a valid file", err)
	}
	if set, err := template.Load(); set != nil || err != nil {
		t.Errorf("without pattern: %v, %v", set, err)
	}
}

func TestTemplateFilesInRules(t *testing.T) {
	dir := writeTree(t, map[string]string{"a.tmpl": `{{ define "team" }}ops{{ end }}`})
	set, err := template.Load(filepath.Join(dir, "a.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	rule := []byte(inRule("alert: A", "expr: up", `labels: {team: '{{ template "team" }}'}`, `annotations: {a: '{{ template "other" }}'}`))
	_, err = rules.Parse("f.yml", rule, nil, set)
	if err == nil || !strings.Contains(err.Error(), `template "other" is not defined`) || strings.Contains(err.Error(), "team") {
		t.Errorf("error = %v, want only the unknown template", err)
	}
}

func TestServiceTemplateFiles(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	am := newAlertmanager(t)
	conf := source(m.URL) + "alertmanagers: [{name: a, url: '" + am.URL + "'}]\n"
	r := startService(t, conf, map[string]string{
		"r.yml":  ruleGroup("g", `alert: A, expr: up, labels: {team: '{{ template "team" $labels }}'}, annotations: {summary: '{{ template "summary" . }}'}`),
		"t.tmpl": `{{ define "team" }}ops-{{ .host }}{{ end }}{{ define "summary" }}{{ .Labels.host }} is {{ .Value }}{{ end }}`,
	})
	describe := func() string {
		list := []string{}
		for _, a := range r.get("/api/v1/alerts", "alerts") {
			list = append(list, a["labels"].(jsonObject)["team"].(string)+": "+a["annotations"].(jsonObject)["summary"].(string))
		}
		return strings.Join(list, ", ")
	}
	waitFor(t, "alert", func() bool { return describe() == "ops-a: a is 7" })

	// An invalid file changes nothing.
	r.write("t.tmpl", `{{ define "team" }}`)
	if status, body := r.request("POST", "/-/reload"); status != 500 || !strings.Contains(body, "t.tmpl:1: unexpected EOF") {
		t.Errorf("status %d: %s", status, body)
	}
	if got := describe(); got != "ops-a: a is 7" {
		t.Errorf("alerts = %s", got)
	}
	// Nor a template that a rule needs and that is removed.
	r.write("t.tmpl", `{{ define "team" }}x{{ end }}`)
	if status, body := r.request("POST", "/-/reload"); status != 500 || !strings.Contains(body, `template "summary" is not defined`) {
		t.Errorf("status %d: %s", status, body)
	}
	r.write("t.tmpl", `{{ define "team" }}net{{ end }}{{ define "summary" }}new{{ end }}`)
	r.reload()
	waitFor(t, "new templates", func() bool { return describe() == "net: new" })
}

func TestCLITemplates(t *testing.T) {
	dir := writeTree(t, map[string]string{
		"a.tmpl": `{{ define "a" }}{{ end }}`, "bad.tmpl": `{{ define "b" }}`,
		"r.yml": ruleGroup("g", `alert: A, expr: up, annotations: {a: '{{ template "a" }}'}`),
	})
	good, bad, rule := filepath.Join(dir, "a.tmpl"), filepath.Join(dir, "bad.tmpl"), filepath.Join(dir, "r.yml")
	for _, tt := range []struct {
		args           []string
		code           int
		stdout, stderr string
	}{
		{[]string{"check", "--templates", good, rule}, 0, good + ": valid\n" + rule + ": valid, groups: 1, rules: 1\n", ""},
		{[]string{"check", "--templates", good}, 0, good + ": valid\n", ""},
		{[]string{"check", "--templates", good, "--templates", bad, rule}, 1, "", bad + ":1: unexpected EOF\n"},
		{[]string{"check", rule}, 1, "", `template "a" is not defined`},
		{[]string{"run", "--alertmanager-config", "x", "--templates", good}, 2, "", "--templates needs --config"},
	} {
		var stdout, stderr bytes.Buffer
		code := runProgram(context.Background(), tt.args, "1", &stdout, &stderr)
		if code != tt.code || stdout.String() != tt.stdout || !strings.Contains(stderr.String(), tt.stderr) || tt.stderr == "" && stderr.Len() > 0 {
			t.Errorf("%v: code %d, stdout %q, stderr %q", tt.args, code, &stdout, &stderr)
		}
	}
}

func BenchmarkTemplateFiles(b *testing.B) {
	dir := b.TempDir()
	const count = 1000
	for i := range count {
		path := filepath.Join(dir, fmt.Sprintf("file%04d.tmpl", i))
		if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	patterns := slices.Repeat([]string{filepath.Join(dir, "*.tmpl")}, 5)
	for b.Loop() {
		set, err := template.Load(patterns...)
		if err != nil {
			b.Fatal(err)
		}
		if len(set.Files) != count {
			b.Fatalf("loaded %d files", len(set.Files))
		}
	}
}
