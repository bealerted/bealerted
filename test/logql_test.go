package test

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/query"
)

// validLogQL are expressions that Loki accepts in a rule.
var validLogQL = []string{
	`count_over_time({app="shop"}[5m])`,
	`sum by (app, level) (count_over_time({app="shop", env!="test", host=~"db.+", zone!~"x"} |= "error" [5m])) > 10`,
	`sum(rate({app="shop"} |= "a" or "b" or ip("10.0.0.0/8") !~ "debug.*" |> "<_> x" !> "y <_>" != ip("10.0.0.1") [1m] offset 1h30m)) without (host)`,
	`sum(rate({app="shop"} | json [5m])) / sum(rate({app="shop"}[5m])) > 0.05`,
	`sum(rate({app="shop"}[5m] offset 5m | logfmt | status >= 500))`,
	`avg_over_time({app="shop"} | json first="a.b[0]", second | unwrap second | __error__="" [5m]) by (host)`,
	`quantile_over_time(0.99, {app="shop"} | logfmt --strict --keep-empty a, b="c" | unwrap duration_seconds(latency) [1h]) without (pod)`,
	`max_over_time(({app="shop"} | unpack | unwrap bytes(size))[1d]) > 1e6`,
	`first_over_time(({app="shop"})[5m] offset 1m | unwrap x)`,
	`last_over_time({app="shop"}[5m] | unwrap x | y > 5)`,
	`count_over_time((({app="shop"} |= "x" [5m])))`,
	`count_over_time({app="shop"} | regexp "(?P<method>\\w+) (?P<path>.*)" | pattern "<ip> - <_> [<date>]" [5m])`,
	"count_over_time({app=`shop`} | line_format `{{.a}} {{ToUpper .b | future \"x\"}}` | label_format a=b, c=\"{{.d}}\" | decolorize [5m])",
	`count_over_time({app="shop"} | drop a, b="c", d=~"e.*" | keep level [5m])`,
	`count_over_time({app="shop"} | a="b" and (c=~"d" or e!="f"), g>5 h<=2.5m i==10MB j!=ip("10.0.0.1") k=-3 | l < 1.5GiB [5m])`,
	`topk(5, sum by (app) (rate({app=~".+"}[5m])))`,
	`bottomk by (app) (2, rate({app="shop"}[5m]))`,
	`sort_desc(sum by () (bytes_rate({app="shop"}[5m])))`,
	`rate({a="b"}[5m]) > bool on (app) group_left (team) rate({c="d"}[5m]) unless ignoring () rate({e="f"}[5m])`,
	`label_replace(rate({app="shop"}[5m]), "to", "$1", "app", "(.*)")`,
	`absent_over_time({app="shop"}[10m]) == 1`,
	`vector(1) or vector(0)`,
	`vector(1_000) > 1_000.5`,
	`count_over_time({app="a"} | size > 1_000 [5m])`,
	`SUM(Count_Over_Time({count="x", rate="y", ip="z"}[5m])) # a comment`,
	"# first\nsum(\n  rate({app=\"shop\"}[5m]) # inside\n)\n> -1",
	`-1 + 2 * 3 ^ 2 % 4`,
	`count_over_time({été="chaud"}[5m])`,
}

func TestLogQL(t *testing.T) {
	for _, expr := range validLogQL {
		if err := query.LogQL.Check(expr); err != nil {
			t.Errorf("%s: %v", expr, err)
		}
	}
	for expr, want := range map[string]string{
		"":                                                     `1:1: parse error: unexpected end of the expression, want a selector`,
		`{app="shop"}`:                                         "the result is log lines, want numbers",
		`{app="shop"} |= "x" | json`:                           "the result is log lines, want numbers",
		`count_over_time({app="shop"})`:                        `1:29: parse error: unexpected ")", want a range such as [5m]`,
		`count_over_time({app="shop"}[5m]`:                     `1:33: parse error: unexpected end of the expression, want )`,
		`count_over_time({app="shop"}[5m]))`:                   `1:34: parse error: unexpected ")"`,
		"sum(\n  rate({app=}[5m]))":                            `2:13: parse error: unexpected "}", want a text in quotes`,
		`rate({app="shop"}[5 minutes])`:                        `unknown unit " minutes"`,
		`rate({app="shop"}[5m)`:                                "missing ] after the range",
		`rate({app="shop}[5m])`:                                `unexpected character "\""`,
		`rate({}[5m])`:                                         "at least one label that cannot be empty",
		`rate({app=~".*", b=""}[5m])`:                          "at least one label that cannot be empty",
		`rate({app=~"("}[5m])`:                                 "missing closing )",
		`rate({app="a",}[5m])`:                                 "want a name",
		`rate({app="a" b="c"}[5m])`:                            "want ,",
		`rate({by="a"}[5m])`:                                   "want a name",
		`rate({a="b"} |~ "(" [5m])`:                            "missing closing )",
		`rate({a="b"} | nothing [5m])`:                         "want a comparison",
		`rate({a="b"} | c > "d" [5m])`:                         "want a number",
		`rate({a="b"} | c == "d" [5m])`:                        "want a number",
		`rate({a="b"} | offset [5m])`:                          `unknown step "offset"`,
		`rate({a="b"} | regexp "x" [5m])`:                      "at least one named capture",
		`rate({a="b"} | regexp "(?P<x>a)(?P<x>b)" [5m])`:       "same name",
		`rate({a="b"} | pattern "<_>" [5m])`:                   "at least one named capture",
		`rate({a="b"} | pattern "<a><b>" [5m])`:                "without any text between",
		`rate({a="b"} | line_format "{{.a" [5m])`:              "unclosed action",
		`rate({a="b"} | label_format a=b, a=c [5m])`:           "changes it twice",
		`sum_over_time({a="b"}[5m])`:                           "sum_over_time needs unwrap",
		`count_over_time({a="b"} | unwrap c [5m])`:             "count_over_time does not accept unwrap",
		`avg_over_time({a="b"} | unwrap c | json [5m])`:        "want a name",
		`rate({a="b"}[5m]) by (c)`:                             "rate does not accept by or without",
		`rate(5, {a="b"}[5m])`:                                 "want {",
		`quantile_over_time({a="b"} | unwrap c [5m])`:          "want a number",
		`topk(rate({a="b"}[5m]))`:                              "want a number",
		`topk(0, rate({a="b"}[5m]))`:                           "a whole number above 0",
		`sum(5, rate({a="b"}[5m]))`:                            "want )",
		`sort(rate({a="b"}[5m])) by (a)`:                       "sort does not accept by",
		`sum({a="b"})`:                                         "needs numbers, not log lines",
		`{a="b"} > 5`:                                          "needs numbers on its left",
		`5 < {a="b"}`:                                          "needs numbers on its right",
		`rate({a="b"}[5m]) and 1`:                              "needs series on both sides",
		`rate({a="b"}[5m]) group_left rate({a="b"}[5m])`:       `unexpected "group_left"`,
		`label_replace(rate({a="b"}[5m]), "a", "b", "c", "(")`: "missing closing )",
		`increase({a="b"}[5m])`:                                `unknown function "increase"`,
		`variants(rate({a="b"}[5m])) of ({a="b"}[5m])`:         "variants is experimental",
		`rate({a="b"}[5m]) & 1`:                                `unexpected character "&"`,
		"rate({a=\"\xff\"}[5m])":                               "invalid UTF-8",
		`rate({a="\q"}[5m])`:                                   "invalid text",
		strings.Repeat(" ", 131072) + "1":                      "Loki accepts less than",
	} {
		if err := query.LogQL.Check(expr); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.100s: %v, want %q", expr, err, want)
		}
	}
	if !query.LogQL.Logs() || query.PromQL.Logs() {
		t.Error("the languages of logs are wrong")
	}
	if needs, err := query.LogQL.Needs(validLogQL[0]); err != nil || len(needs) > 0 {
		t.Errorf("series needed: %v, %v", needs, err)
	}
}

func TestLogQLThreshold(t *testing.T) {
	const logs = `sum(rate({a="b"} |= "x > 5" [5m]))`
	for expr, want := range map[string]string{
		logs + " > 5":                      logs + " > 5",
		"(" + logs + " >= 60 * 2)":         logs + " >= 120",
		"-(1) < " + logs:                   "",
		"-1 < " + logs:                     logs + " > -1",
		logs + " / " + logs + " > 0.05":    logs + " / " + logs + " > 0.05",
		logs + " > 5 and " + logs + " < 2": logs + " > 5 others",
		"(" + logs + ") == 0 # why":        "(" + logs + ") == 0",
		logs + " > 5 or " + logs:           "",
		logs + " > bool 5":                 "",
		logs + " > " + logs:                "",
		"(" + logs + " > 5) * 2":           "",
		logs + " > 1 / 0":                  "",
		logs:                               "",
		logs + " >":                        "",
	} {
		got := ""
		if found, ok := query.LogQL.Threshold(expr); ok {
			got = fmt.Sprintf("%s %s %v", found.Expr, found.Op, found.Value)
			if found.Others {
				got += " others"
			}
		}
		if got != want {
			t.Errorf("%s: %q, want %q", expr, got, want)
		}
	}
}

// Whatever is cut or moved in an expression, Loki and this program must agree.
func TestIntegrationLogQL(t *testing.T) {
	address := serverURL(t, "BEALERTED_TEST_LOKI_URL")
	source := rand.New(rand.NewPCG(1, 2))
	compare := func(expr string) {
		response, err := http.PostForm(address+"/loki/api/v1/format_query", url.Values{"query": {expr}}) //nolint:gosec // Test server.
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		var answer struct{ Status, Error string }
		if err != nil || json.Unmarshal(body, &answer) != nil {
			t.Fatalf("%v: %s", err, body)
		}
		err = query.LogQL.Check(expr)
		ours := err == nil || strings.Contains(err.Error(), "the result is log lines")
		// What Loki only refuses when it runs the query is refused here at once.
		early := err != nil && (strings.Contains(err.Error(), "regexp") || strings.Contains(err.Error(), "template") || strings.Contains(err.Error(), "captures") || strings.Contains(err.Error(), "changes it twice"))
		if ours != (answer.Status == "success") && !early {
			t.Errorf("%s\n  Loki: %s %s\n  here: %v", expr, answer.Status, answer.Error, err)
		}
	}
	parts := func(expr string) []string {
		var list []string
		for _, word := range strings.SplitAfter(expr, " ") {
			for len(word) > 0 {
				i := strings.IndexAny(word, "(){}[]|=,<>\"")
				if i < 0 {
					i = len(word) - 1
				}
				list = append(list, word[:max(i, 1)])
				word = word[max(i, 1):]
			}
		}
		return list
	}
	for _, expr := range validLogQL {
		compare(expr)
		for range 60 {
			list := parts(expr)
			i, j := source.IntN(len(list)), source.IntN(len(list))
			switch source.IntN(3) {
			case 0:
				list[i] = ""
			case 1:
				list[i], list[j] = list[j], list[i]
			case 2:
				list[i] += list[j]
			}
			compare(strings.Join(list, ""))
		}
	}
}

// An error or a partial answer of Loki never ends an alert.
func TestLokiService(t *testing.T) {
	const (
		firing = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"app":"shop"},"value":[1700000000,"7"]}],"stats":{}}}`
		none   = `{"status":"success","data":{"resultType":"vector","result":[]}WARNINGS}`
	)
	var mu sync.Mutex
	status, body := 200, firing
	set := func(code int, text string) {
		mu.Lock()
		defer mu.Unlock()
		status, body = code, text
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/loki/api/v1/query" || r.Header.Get("X-Scope-OrgID") != "shop" {
			http.Error(w, "no org id", http.StatusUnauthorized)
			return
		}
		if r.FormValue("query") == "vector(1)" {
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1700000000,"1"]}]}}`)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	r := startService(t, "evaluation_interval: 50ms\ndatasources: [{name: logs, type: loki, url: '"+server.URL+"', headers: ['X-Scope-OrgID: shop']}]\n", map[string]string{
		"r.yml": "groups: [{name: g, rules: [{alert: Errors, expr: 'sum by (app) (rate({app=\"shop\"} |= \"error\" [5m])) > 5', annotations: {summary: '{{ $labels.app }}: {{ $value }}, {{ $type }}'}}]}]\n",
	})
	alerts := func() string {
		_, text := r.request("GET", "/api/v1/alerts")
		return text
	}
	waitFor(t, "the alert", func() bool { return strings.Contains(alerts(), `"summary":"shop: 7, loki"`) })
	waitFor(t, "the check", func() bool { return r.sources()["logs"].State == "up" })
	if s := r.sources()["logs"]; s.Type != "loki" || s.Language != "LogQL" {
		t.Errorf("source = %+v", s)
	}
	// The errors of Loki are texts.
	set(500, "too many unhealthy instances in the ring\n")
	waitFor(t, "the error", func() bool { return strings.Contains(r.sources()["logs"].LastFailure, "too many unhealthy instances") })
	set(200, strings.Replace(none, "WARNINGS", `,"warnings":["maximum number of series (500) reached for a single query; returning partial results"]`, 1))
	before := r.sources()["logs"].Partial
	waitFor(t, "partial answers", func() bool { return r.sources()["logs"].Partial > before+3 })
	if text := alerts(); !strings.Contains(text, `"state":"firing"`) {
		t.Errorf("the alert ended: %s", text)
	}
	set(200, strings.Replace(none, "WARNINGS", "", 1))
	waitFor(t, "the end", func() bool { return !strings.Contains(alerts(), "Errors") })
}

// Two groups replay their rules through the same Loki client. Only one
// overrides the tenant configured on the data source.
func TestLokiRangeTenants(t *testing.T) {
	const (
		header = "X-Scope-OrgID"
		steps  = 6
	)
	groups := map[string]string{
		`count_over_time({app="shop"}[5m])`: "shop",
		`count_over_time({app="mail"}[5m])`: "mail",
	}
	var mu sync.Mutex
	seen := make(map[string]int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expr := r.FormValue("query")
		if got := r.Header.Values(header); len(got) != 1 || got[0] != groups[expr] {
			t.Errorf("%s: tenants = %q, want only %q", expr, got, groups[expr])
		}
		mu.Lock()
		seen[expr]++
		mu.Unlock()
		_, _ = io.WriteString(w, emptyVector)
	}))
	defer server.Close()
	client := newClient(t, datasource.Loki, server.URL, func(c *datasource.Config) {
		c.Headers = []document.Header{{Name: header, Value: "shop"}}
	})
	var wg sync.WaitGroup
	for expr, tenant := range groups {
		wg.Go(func() {
			q := datasource.Query{Expr: expr, Time: evalTime, Step: time.Minute}
			if tenant != "shop" {
				q.Headers = []document.Header{{Name: header, Value: tenant}}
			}
			if _, err := client.QueryRange(t.Context(), q, steps); err != nil {
				t.Errorf("%s: %v", expr, err)
			}
		})
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	for expr := range groups {
		if seen[expr] != steps {
			t.Errorf("%s: got %d requests, want %d", expr, seen[expr], steps)
		}
	}
}

// Many evaluations in the past must give the values of each instant, and the names stay those of Loki.
func TestIntegrationLoki(t *testing.T) {
	address := serverURL(t, "BEALERTED_TEST_LOKI_URL")
	app := fmt.Sprint("test-", time.Now().UnixNano())
	start := time.Now().Add(-10 * time.Minute).Truncate(time.Minute)
	var values []string
	for i := range 60 {
		values = append(values, fmt.Sprintf(`["%d","level=error took=%dms"]`, start.Add(time.Duration(i)*5*time.Second).UnixNano(), i))
	}
	post(t, address+"/loki/api/v1/push", `{"streams":[{"stream":{"app":"`+app+`"},"values":[`+strings.Join(values, ",")+`]}]}`)
	client := newClient(t, datasource.Loki, address, nil)
	q := datasource.Query{Expr: `sum by (level) (count_over_time({app="` + app + `"} | logfmt [1m]))`, Time: start.Add(17 * time.Second), Interval: time.Minute}
	results, err := client.QueryRange(t.Context(), q, 8)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, result := range results {
		text := "none"
		if len(result.Samples) == 1 && result.Samples[0].Labels["level"] == "error" {
			text = fmt.Sprint(result.Samples[0].Value)
		}
		got = append(got, text)
	}
	if text := strings.Join(got, " "); text != "4 12 12 12 12 8 none none" {
		t.Errorf("counts = %s", text)
	}
	for expr, want := range map[string]string{
		`{app="` + app + `"}`: "log queries are not supported as an instant query type",
		`sum_over_time({app="` + app + `"} | logfmt | unwrap took [1h])`: "SampleExtractionErr",
	} {
		q.Expr, q.Time = expr, time.Now()
		if _, err := client.Query(t.Context(), q); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", expr, err)
		}
	}
}
