package test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// allocated returns how many MB a function allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return (after.TotalAlloc - before.TotalAlloc) >> 20
}

// Nothing stops a template from outside, so each one stops alone.
func TestLimitsTemplates(t *testing.T) {
	const double = `{{$a := "0123456789"}}{{range 40}}{{$a = %s}}{{end}}{{len $a}}`
	long := strings.Repeat("a", 200_000)
	const ten = `{{$a := printf "%200000d" 1}}`
	large := `{{$b := args` + strings.Repeat(" 1", 21) + `}}{{range 3}}{{$b = args $b $b $b $b $b $b $b $b}}{{end}}`
	for name, text := range map[string]string{
		"loop":                 `{{range 100000000000000}}{{end}}`,
		"loop with content":    `{{range 100000000000000}}a{{end}}`,
		"loop inside":          `{{range 100000000}}{{range 100000000}}{{end}}{{end}}`,
		"loop in a condition":  `{{if true}}{{with 1}}{{range 100000000000000}}{{if false}}a{{end}}{{end}}{{end}}{{end}}`,
		"loop after else":      `{{range 0}}{{else}}{{range 100000000000000}}{{end}}{{end}}`,
		"loop with continue":   `{{range 100000000000000}}{{continue}}{{end}}`,
		"loop of a template":   `{{define "x"}}{{range 100000000000000}}{{end}}{{end}}{{template "x"}}`,
		"itself":               `{{define "x"}}{{template "x"}}{{end}}{{template "x"}}`,
		"itself twice":         `{{define "x"}}{{if lt (len .) 40}}{{template "x" (print . "a")}}{{template "x" (print . "a")}}{{end}}{{end}}{{template "x" ""}}`,
		"templates twice":      templatesTwice(40),
		"print":                fmt.Sprintf(double, `print $a $a`),
		"println":              fmt.Sprintf(double, `println $a $a`),
		"printf":               fmt.Sprintf(double, `printf "%s%s" $a $a`),
		"printf index":         fmt.Sprintf(double, `printf "%[1]s%[1]s" $a`),
		"html":                 fmt.Sprintf(double, `html $a $a`),
		"js":                   fmt.Sprintf(double, `js $a "'"  $a`),
		"urlquery":             fmt.Sprintf(double, `urlquery $a $a`),
		"json":                 strings.Replace(fmt.Sprintf(double, `jsonEscape $a`), "0123456789", "<", 1),
		"quotes":               strings.Replace(fmt.Sprintf(double, `quotesEscape $a`), "0123456789", "<", 1) + `{{range 20}}{{end}}`,
		"query escape":         strings.Replace(fmt.Sprintf(double, `printf "%s%s" (queryEscape $a) $a`), "0123456789", "é", 1),
		"replace":              fmt.Sprintf(double, `reReplaceAll "." "$0$0" $a`),
		"replace by much":      ten + `{{len (reReplaceAll "." $a $a)}}`,
		"replace nothing":      ten + `{{len (reReplaceAll "" $a $a)}}`,
		"format of a time":     fmt.Sprintf(strings.Replace(double, "40", "400", 1), `$activeAt.Format (print $a "2006")`),
		"format of a time 2":   fmt.Sprintf(strings.Replace(double, "40", "400", 1), `(toTime 1700000000).Format (print $a "2006")`),
		"piped format":         fmt.Sprintf(strings.Replace(double, "40", "400", 1), `print $a "2006" | $activeAt.Format`),
		"formatTime":           fmt.Sprintf(strings.Replace(double, "40", "400", 1), `formatTime (print $a "2006") 1700000000`),
		"args":                 `{{$a := args "0123456789"}}{{range 40}}{{$a = args $a $a}}{{end}}{{len (print $a)}}`,
		"args alone":           `{{$a := args "0123456789"}}{{range 40}}{{$a = args $a $a}}{{end}}{{$a}}`,
		"width":                `{{len (printf "%999999999d" 1)}}`,
		"groups":               `{{$t := printf "%1450d" 0}}{{$x := reReplaceAll "(?:` + strings.Repeat("()", 30_000) + `)(?: {0,1000} {0,1000})1" "$1" $t}}`,
		"folded":               `{{range 30000}}{{$x := match "(?i)[B-𞤿]" "a"}}{{end}}`,
		"classes":              `{{range 30000}}{{$x := match "[` + strings.Repeat(`\\pL`, 190) + `]" "a"}}{{end}}`,
		"type of args":         large + `{{range 30000}}{{$x := printf "%T" $b}}{{end}}`,
		"print of args":        large + `{{range 30000}}{{$x := print $b}}{{end}}`,
		"result":               `{{printf "%70000d" 1}}`,
		"precision":            `{{len (printf "%.[1]*[2]f%[1]*.300000[2]f" 1 2.5)}}`,
		"many widths":          `{{len (printf "` + strings.Repeat("%999999d", 1000) + `" 1)}}`,
		"width as an argument": `{{len (printf "` + strings.Repeat("%[1]*d", 1000) + `" 999999)}}`,
		"many times":           ten + `{{len (printf "` + strings.Repeat("%[1]s", 1000) + `" $a)}}`,
		"many arguments":       ten + `{{len (print ` + strings.Repeat("$a ", 1000) + `)}}`,
		"written many times":   ten + strings.Repeat("{{$a}}", 1000),
		"written in a loop":    `{{range 1000000}}0123456789{{end}}`,
		"large pattern":        `{{match "` + strings.Repeat("x{1000}", 1000) + `" "a"}}`,
		"patterns":             `{{range 1000000}}{{match "(x{10}){100}" "a"}}{{end}}`,
		"slow pattern":         ten + `{{range 1000000}}{{match "(a*)*(b*)*[a-z ]{0,1000}c" $a}}{{end}}`,
		"queries":              `{{range 1000000}}{{query "up"}}{{end}}`,
		"sorts":                `{{range 100000000}}{{sortByLabel "a" (query "up")}}{{end}}`,
		"long text":            `{{"a"}}` + long + long,
		"in a template file":   `{{template "file"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			set := templateFile(t, `{{define "file"}}{{range 100000000000000}}{{end}}{{end}}`)
			parsed, err := set.ParseAnnotation(text)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			used := allocated(func() {
				_, err = parsed.ExpandAnnotation(t.Context(), templateEnv, template.AnnotationData{ActiveAt: time.Unix(1700000000, 0)})
			})
			spent := time.Since(start)
			if err == nil || !strings.HasPrefix(err.Error(), "the text ") && !strings.Contains(err.Error(), "the regular expressions are too large") {
				t.Errorf("not refused: %.300v", err)
			}
			if spent > 20*time.Second || used > 4000 { // The race detector empties the pools of the package regexp.
				t.Errorf("after %s and %d MB", spent, used)
			}
			if spent > 500*time.Millisecond || used > 50 {
				t.Logf("%s, %d MB", spent.Round(time.Millisecond), used)
			}
		})
	}
}

func templatesTwice(levels int) string {
	var b strings.Builder
	for i := range levels {
		fmt.Fprintf(&b, `{{define "x%d"}}{{template "x%d"}}{{template "x%[2]d"}}{{end}}`, i, i+1)
	}
	return b.String() + fmt.Sprintf(`{{define "x%d"}}{{end}}{{template "x0"}}`, levels)
}

func templatePath(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "limits.tmpl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func templateFile(t *testing.T, content string) *template.Set {
	t.Helper()
	set, err := template.Load(templatePath(t, content))
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// What people write still works, and the next text starts with nothing counted.
func TestLimitsTemplatesAccepted(t *testing.T) {
	samples := make([]datasource.Sample, 2000)
	for i := range samples {
		samples[i] = sample(float64(i), labels{"host": fmt.Sprintf("server-%d.example.com", i)})
	}
	env := templateEnv
	env.Query = func(context.Context, string) ([]datasource.Sample, error) { return samples, nil }
	set := templateFile(t, `{{define "line"}}{{.Labels.host | reReplaceAll "\\..*" ""}}={{.Value | humanize}} {{end}}`)
	for text, want := range map[string]string{
		`{{range query "up"}}{{template "line" .}}{{end}}`:                                            "server-0=0 server-1=1 ",
		`{{range $i, $s := sortByLabel "host" (query "up")}}{{if lt $i 2}}{{.Value}} {{end}}{{end}}`:  "0 1 ",
		`{{range 3}}{{.}}{{end}}{{range 0}}a{{else}}b{{end}}`:                                         "012b",
		`{{$activeAt.Format "2006-01-02"}} {{($activeAt.Add $for).Year}}`:                             "2023-11-14 2023",
		`{{"2006" | $activeAt.Format | len}}`:                                                         "4",
		`{{printf "%5.1f|%-10s|%*d|%%" 1.25 "a" 4 7}}`:                                                "  1.2|a         |   7|%",
		`{{args "a" (args 1 2.5) nil}}`:                                                               "map[arg0:a arg1:map[arg0:1 arg1:2.5] arg2:<nil>]",
		`{{print 1 2 "a" nil}} {{html "<a>"}} {{js "'"}} {{urlquery "a b"}}`:                          `1 2a<nil> &lt;a&gt; \' a+b`,
		`{{printf "https://wiki.example/?pageId=12345678&host=%s%%123456789d" "a"}}`:                  "https://wiki.example/?pageId=12345678&host=a%123456789d",
		"{{printf \"/d/123456/" + strings.Repeat("%s", 35) + "\"" + strings.Repeat(` "a"`, 35) + "}}": "/d/123456/aaa",
		`{{len (printf "%200000d" 1)}}`:                                                               "200000",
	} {
		parsed, err := set.ParseAnnotation(text)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		for range 3 {
			got, err := parsed.ExpandAnnotation(t.Context(), env, template.AnnotationData{ActiveAt: time.Unix(1700000000, 0).UTC(), For: time.Hour})
			if err != nil || !strings.HasPrefix(got, want) {
				t.Errorf("%s: %.100q, %v", text, got, err)
			}
		}
	}
	// Nobody calls the functions that count.
	for _, name := range []string{"bealerted_step -1000000", "bealerted_call -1000", "bealerted_keep 1"} {
		if _, err := set.ParseAnnotation("{{" + name + "}}"); err == nil || !strings.Contains(err.Error(), "not defined") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := template.Load(templatePath(t, `{{bealerted_step -1000000}}`)); err == nil {
		t.Error("a file can call them")
	}
}

// A reload does not wait for a long text.
func TestLimitsTemplateStops(t *testing.T) {
	parsed, err := (*template.Set)(nil).ParseAnnotation(`{{range 50000}}{{end}}`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var failure *template.QueryError // The result is unknown.
	if _, err := parsed.ExpandAnnotation(ctx, templateEnv, template.AnnotationData{}); !errors.As(err, &failure) || !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if _, err := parsed.ExpandAnnotation(t.Context(), templateEnv, template.AnnotationData{}); err != nil {
		t.Error(err)
	}
}

// The rules of a team with a text that never ends do not stop those of the others.
func TestLimitsKubernetes(t *testing.T) {
	k, metrics := newKubernetes(t), newMetrics(t, map[string][]string{"up": {"a"}, "file": {"f"}})
	k.put(ruleObjects, "team/long", alertObject("Long", strings.Repeat("-(", 200_000)+"up"+strings.Repeat(")", 200_000)))
	var many []string
	for range 300 {
		many = append(many, `{"alert":"Many","expr":"`+strings.Repeat("a+", 2400)+`a"}`)
	}
	k.put(ruleObjects, "team/many", `{"spec":{"groups":[{"name":"g","rules":[`+strings.Join(many, ",")+`]}]}}`)
	// Each rule is short, and takes long.
	many = nil
	for i := range 1000 {
		many = append(many, fmt.Sprintf(`{"alert":"Many%d","expr":"up{a=~\"x{1000}x{1000}%[1]d\"}"}`, i))
	}
	k.put(ruleObjects, "team/patterns", `{"spec":{"groups":[{"name":"g","rules":[`+strings.Join(many, ",")+`]}]}}`)
	start := time.Now()
	r := startService(t, kubernetesConf(metrics.URL, k.URL, ""), map[string]string{"file.yml": ruleGroup("file", "alert: File, expr: file")})
	// It waits 10 s at most for these rules. The race detector on a busy machine needs more.
	if spent := time.Since(start); spent > 30*time.Second {
		t.Errorf("the start takes %s", spent)
	}
	r.waitAlerts("File/f:firing")
	if log := r.logs.String(); !strings.Contains(log, "the expression is too long") || strings.Count(log, "too long together") < 2 {
		t.Error("the objects are not refused")
	}
	k.put(ruleObjects, "team/many", `{"spec":{}}`) // It is read again at each change, slowly with the race detector.
	k.put(ruleObjects, "team/evil", strings.Replace(alertObject("Evil", "up"), "%{HOME}", "{{range 100000000000000}}{{end}}", 1))
	r.waitAlerts("Evil/a:firing File/f:firing")
	k.put(ruleObjects, "other/good", alertObject("Good", "up"))
	r.waitAlerts("Evil/a:firing File/f:firing Good/a:firing")
	if _, body := r.request("GET", "/api/v1/alerts"); !strings.Contains(body, "the text has too much to do") && !strings.Contains(body, "the text takes too long") {
		t.Errorf("the alert does not tell why: %s", body)
	}
}

// A short request does not use much memory, whoever sends it.
func TestLimitsRequests(t *testing.T) {
	b := startBealerted(t, freeAddress(t), localAccounts(t))
	alice, bob := b.loginAt(ownAPI, "alice", "one"), b.loginAt(ownAPI, "bob", "two")
	large := strings.Repeat("x{1000}", 1000)
	const refused = "the regular expressions are too large"
	for _, filter := range []string{`a=~"` + large + `"`, `a=~` + large, `a!~"` + large + `"`, ` a =~ "` + large + `"`, `"a=~b"=~"` + large + `"`, `"a\"=~b"=~"` + large + `"`, `a=~"` + strings.ReplaceAll(large, "{", `\x7b`) + `"`} {
		for _, address := range []string{"/api/v2/alerts?filter=", "/api/v2/alerts/groups?filter=", "/api/v2/silences?filter=", "/api/v2/alerts?receiver_matchers=", "/api/bealerted/v1/history?filter="} {
			used := allocated(func() {
				response, body := b.logged(bob, "GET", address+url.QueryEscape(filter), "")
				if escaped := strings.Contains(filter, `\x7b`); response.StatusCode != 400 || !escaped && !strings.Contains(body, refused) {
					t.Errorf("%s%.20s: status %d: %.200s", address, filter, response.StatusCode, body)
				}
			})
			if used > 30 {
				t.Errorf("%s%.20s: %d MB", address, filter, used)
			}
		}
	}
	// Many short ones, and the name of a receiver.
	many := strings.Repeat("&filter="+url.QueryEscape(`a=~"x{1000}"`), 150)
	for _, address := range []string{"/api/v2/alerts?receiver=" + url.QueryEscape(large), "/api/v2/alerts?active=true" + many} {
		if response, body := b.logged(bob, "GET", address, ""); response.StatusCode != 400 || !strings.Contains(body, refused) {
			t.Errorf("%.50s: status %d: %.200s", address, response.StatusCode, body)
		}
	}
	silence := strings.Replace(strings.Replace(silenceBody, `"value":"b","isRegex":false`, `"value":"%s","isRegex":true`, 1), "someone", "alice", 1)
	if response, body := b.logged(alice, "POST", "/api/v2/silences", fmt.Sprintf(silence, large)); response.StatusCode != 400 || !strings.Contains(body, refused) {
		t.Errorf("silence: status %d: %.200s", response.StatusCode, body)
	}
	// A short one that would be slow for each alert: the message tells what to write instead.
	var words []string
	for i := range 200 {
		words = append(words, fmt.Sprintf(".*w%d.*", i))
	}
	if response, body := b.logged(alice, "POST", "/api/v2/silences", fmt.Sprintf(silence, strings.Join(words, "|"))); response.StatusCode != 400 || !strings.Contains(body, "Write .*(a|b).* instead of") {
		t.Errorf("slow silence: status %d: %.300s", response.StatusCode, body)
	}
	// A silence for many servers.
	var servers []string
	for i := range 2000 {
		servers = append(servers, fmt.Sprintf("server-%d.example.com:9100", i))
	}
	if response, body := b.logged(alice, "POST", "/api/v2/silences", fmt.Sprintf(silence, strings.Join(servers, "|"))); response.StatusCode != 200 {
		t.Errorf("long silence: status %d: %.200s", response.StatusCode, body)
	}
	if response, body := b.logged(bob, "GET", "/api/v2/alerts?filter="+url.QueryEscape(`a=~"[a-z]{1,63}"`)+"&receiver="+url.QueryEscape(".*"), ""); response.StatusCode != 200 {
		t.Errorf("status %d: %.200s", response.StatusCode, body)
	}
}

// The texts of a namespace are limited together, and those of the others are not touched.
func TestLimitsNamespace(t *testing.T) {
	rule := func(account *template.Account, count int, text string) *evaluation.AlertingRule {
		annotations := map[string]string{"short": "{{$value}}"}
		for i := range count {
			annotations[fmt.Sprintf("a%d", i)] = text
		}
		config := rules.Group{Name: "g", Rules: []rules.Rule{{Alert: "A", Expr: "1", Annotations: annotations}}}
		g, err := evaluation.NewGroup("f", config, evaluation.Options{Interval: time.Minute, Account: account}, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return g.Rules()[0]
	}
	eval := func(ctx context.Context, r *evaluation.AlertingRule, series int) (evaluation.Outcome, error) {
		var result datasource.Result
		for i := range series {
			result.Samples = append(result.Samples, sample(1, labels{"n": strconv.Itoa(i)}))
		}
		return r.Eval(ctx, time.Now(), result, nil)
	}
	// A description that waits for slow queries does not stop the alerts.
	late, done := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer done()
	slow := rules.Rule{Alert: "A", Expr: "1", Labels: map[string]string{"x": "{{$value}}"}, Annotations: map[string]string{"a": `{{query "up"}}`}}
	slowRule, err := evaluation.NewAlertingRule(&rules.Group{Name: "g"}, slow, template.External{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := slowRule.Eval(late, time.Now(), datasource.Result{Samples: []datasource.Sample{sample(1, labels{"n": "1"}), sample(1, labels{"n": "2"}), sample(1, labels{"n": "3"})}}, func(context.Context, string) ([]datasource.Sample, error) {
		time.Sleep(300 * time.Millisecond)
		return nil, context.DeadlineExceeded
	})
	if err != nil || len(out.Changes) != 3 {
		t.Errorf("%d alerts, %v", len(out.Changes), err)
	}

	// Memory: many evaluations of the same alerts are counted once.
	account := template.NewAccount()
	kept := rule(account, 100, `{{printf "%60000d" 1}}`)
	for range 20 {
		if out, err := eval(t.Context(), kept, 1); err != nil || len(out.TemplateErrors) > 0 {
			t.Fatal(out.TemplateErrors, err)
		}
	}
	// On a slow machine, the limit of the time may come first.
	if out, err := eval(t.Context(), rule(account, 1000, `{{printf "%60000d" 1}}`), 20); err != nil || len(out.Changes) != 20 || !strings.Contains(fmt.Sprint(out.TemplateErrors), "of this namespace") {
		t.Errorf("want alerts without their texts, got %d alerts, %v", len(out.Changes), err)
	}
	if out, err := eval(t.Context(), rule(template.NewAccount(), 100, `{{printf "%60000d" 1}}`), 1); err != nil || len(out.TemplateErrors) > 0 {
		t.Errorf("another namespace: %v, %v", out.TemplateErrors, err)
	}
	// The alerts that ended are still there for a while.
	account = template.NewAccount()
	ended, now, full := rule(account, 300, `{{printf "%60000d" 1}}`), time.Now(), 0
	for i := range 30 {
		at := now.Add(time.Duration(i) * time.Minute)
		out, err := ended.Eval(t.Context(), at, datasource.Result{Samples: []datasource.Sample{sample(1, labels{"n": strconv.Itoa(i)})}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.TemplateErrors) > 0 {
			full++
		}
		size := 0
		for _, alert := range ended.Alerts() {
			if text := alert.Annotations["a1"]; len(text) == 60_000 {
				size += 300 * 60_000
			}
		}
		if size > 130<<20 { // The last one ends after it was counted.
			t.Fatalf("%d MB are kept", size>>20)
		}
	}
	if full == 0 || full > 25 {
		t.Errorf("%d evaluations without texts", full)
	}

	// Time: short texts count too, and the next version of the rules does not have more.
	account = template.NewAccount()
	long := make([]*evaluation.AlertingRule, 4)
	for i := range long {
		long[i] = rule(account, 4000, `{{range 2300}}{{end}}`)
	}
	start := time.Now()
	var wait sync.WaitGroup
	for _, r := range long {
		wait.Go(func() {
			if out, err := eval(t.Context(), r, 20); err != nil || !strings.Contains(fmt.Sprint(out.TemplateErrors), "the texts of this namespace take too long together") {
				t.Errorf("%d errors, %v", len(out.TemplateErrors), err)
			}
		})
	}
	wait.Wait()
	// About 10 s with the limit, and 40 min without it: a slow machine must not fail.
	if spent := time.Since(start); spent > 2*time.Minute {
		t.Errorf("after %s", spent)
	}
	if out, err := eval(t.Context(), rule(account, 1, `{{range 249000}}{{end}}`), 1); err != nil || len(out.TemplateErrors) == 0 {
		t.Errorf("the new rules have more time: %v", err)
	}
	if out, err := eval(t.Context(), rule(template.NewAccount(), 1, `{{range 20000}}{{end}}ok`), 1); err != nil || len(out.Changes) != 1 || out.Changes[0].Alert.Annotations["a0"] != "ok" {
		t.Errorf("another namespace: %v, %v", out, err)
	}

	// Once the evaluation stops, nothing goes on.
	many := rule(nil, 1500, `{{range 2300}}{{end}}`)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)
	start = time.Now()
	if _, err := eval(ctx, many, 20); !errors.Is(err, context.Canceled) {
		t.Errorf("want the end of the context, got %v", err)
	}
	ctx, cancel = context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if out, err := eval(ctx, many, 20); err != nil || len(out.Changes) != 20 || len(out.TemplateErrors) == 0 {
		t.Errorf("the alerts are lost: %d changes, %v", len(out.Changes), err)
	}
	if spent := time.Since(start); spent > 5*time.Second {
		t.Errorf("it goes on for %s", spent)
	}
}

func TestLimitsObjectives(t *testing.T) {
	for query, want := range map[string]string{
		`{{range 100000000000}}{{end}}x[{{.window}}]`:                         "the text has too much to do",
		`{{printf "%999999d" 1}}x[{{.window}}]`:                               "the text is too long",
		`x[{{.windows}}]`:                                                     "only {{.window}} is known",
		`x[{{bealerted_step 1}}]`:                                             "not defined",
		`x[{{if eq .window "5m"}}5m{{else}}{{.window | printf "%s"}}{{end}}]`: "",
	} {
		text := "version: prometheus/v1\nservice: s\nslos:\n- name: a\n  objective: 99\n  sli:\n    raw:\n      error_ratio_query: '" + query + "'\n  alerting: {page_alert: {disable: true}, ticket_alert: {disable: true}}\n"
		if _, err := rules.Parse("f", []byte(text), nil, nil); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", query, err)
		}
	}
}
