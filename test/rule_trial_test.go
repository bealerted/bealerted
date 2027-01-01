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
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/remotewrite"
)

func trialBody(fields ...string) string {
	posted := map[string]string{}
	for i := 0; i < len(fields); i += 2 {
		posted[fields[i]] = fields[i+1]
	}
	text, _ := json.Marshal(posted)
	return string(text)
}

const trialPath = "/api/bealerted/v1/rule-trial"

func (r *running) try(fields ...string) evaluation.TrialResult {
	r.t.Helper()
	var result evaluation.TrialResult
	if status, body := r.send("POST", trialPath, trialBody(fields...)); status != 200 {
		r.t.Fatalf("%v: status %d: %s", fields, status, body)
	} else if err := json.Unmarshal([]byte(body), &result); err != nil {
		r.t.Fatal(err)
	}
	return result
}

// expected follows a rule in the simplest way: it matches or not at each time.
func expected(from, to time.Time, step, wait, keep time.Duration, matches func(time.Time) bool) (firings []evaluation.Period, short int) {
	var since, ended time.Time
	fires := false
	for at := from.Add(-((wait + keep + step - 1) / step * step)); !at.After(to); at = at.Add(step) {
		match := matches(at)
		switch {
		case match:
			if ended = (time.Time{}); since.IsZero() {
				since = at
			}
			if !fires && at.Sub(since) >= wait {
				fires = true
				firings = append(firings, evaluation.Period{StartsAt: at})
			}
		case fires:
			if ended.IsZero() {
				ended = at
			}
			if at.Sub(ended) >= keep {
				fires, since = false, time.Time{}
				if firings[len(firings)-1].EndsAt = at; !at.After(from) {
					firings = firings[:len(firings)-1]
				}
			}
		case !since.IsZero():
			if since = (time.Time{}); !at.Before(from) {
				short++
			}
		}
	}
	return firings, short
}

func checkFirings(t *testing.T, name string, got evaluation.TrialResult, host string, want []evaluation.Period) {
	t.Helper()
	var found []evaluation.Period
	for _, f := range got.Firings {
		if f.Labels["host"] == host {
			found = append([]evaluation.Period{f.Period}, found...)
		}
	}
	if len(found) != len(want) || len(want) == 0 {
		t.Fatalf("%s: %d firings, want %d", name, len(found), len(want))
	}
	for i, f := range found {
		if start := want[i].StartsAt; !f.StartsAt.Equal(start) && (!f.Before || start.After(got.Start)) || !f.EndsAt.Equal(want[i].EndsAt) {
			t.Errorf("%s: firing %d: %v, want %v", name, i, f, want[i])
		}
	}
}

func TestRuleTrial(t *testing.T) {
	server := newGraphServer(t)
	// The groups are evaluated in five minutes: their queries and their alerts are not those of the trials.
	offset := (time.Now().Minute() + 5) % 10
	groups := strings.Replace(graphRules, "eval_offset: 9m", fmt.Sprintf("eval_offset: %dm", offset), 1)
	r := startService(t, "evaluation_interval: 1m\ndatasources: [{name: prom, type: prometheus, url: '"+server.URL+"'}, {name: vm, type: victoriametrics, url: '"+server.URL+"'}]\n",
		map[string]string{"r.yml": fmt.Sprintf(groups, "prom"), "vm.yml": strings.Replace(fmt.Sprintf(groups, "vm"), "name: g", "name: other", 1)})
	above := func(limit float64) func(time.Time) bool {
		return func(at time.Time) bool { v, ok := valueAt(at); return ok && v > limit }
	}
	server.reset()
	for _, source := range []string{"prom", "vm"} {
		for _, tt := range []struct {
			wait, keep string
			w, k       time.Duration
		}{
			{"", "", 0, 0},
			{"5m", "", 5 * time.Minute, 0},
			{"20m", "3m", 20 * time.Minute, 3 * time.Minute},
			{"90s", "70m", 90 * time.Second, 70 * time.Minute},
		} {
			name := source + " for " + tt.wait + " keep " + tt.keep
			got := r.try("expr", "cpu", "for", tt.wait, "keepFiringFor", tt.keep, "datasource", source, "range", "1d")
			if got.Every != 60 || got.Interval != 60 || !got.End.Truncate(time.Minute).Equal(got.End) || time.Since(got.End) > 2*time.Minute || got.End.Sub(got.Start) != 24*time.Hour {
				t.Errorf("%s: times: %+v", name, got)
			}
			// The fake server gives values from minute 10 to 59.
			want, short := expected(got.Start, got.End, time.Minute, tt.w, tt.k, above(-1))
			checkFirings(t, name, got, "a", want)
			if got.Fired != 2*len(want) || got.Alerts != 2 || got.Short != 2*short || got.Failed != 0 {
				t.Errorf("%s: %d fired, want %d, %d alerts, %d short, want %d", name, got.Fired, 2*len(want), got.Alerts, got.Short, 2*short)
			}
			if len(got.Periods) != len(want) || !got.Periods[0].EndsAt.Equal(want[0].EndsAt) {
				t.Errorf("%s: %d periods, want %d", name, len(got.Periods), len(want))
			}
			if len(got.Series) != 2 || got.Total != 2 || got.Points > 168 || len(got.Series[0].Values) != got.Points {
				t.Errorf("%s: %d series, %d points", name, len(got.Series), got.Points)
			}
		}
	}
	// Longer than any match: it never fires, and it is told.
	if got := r.try("expr", "cpu", "for", "55m", "datasource", "prom", "range", "1d"); got.Fired != 0 || got.Short < 46 || got.Firings == nil || got.Periods == nil {
		t.Errorf("too long: %+v", got)
	}
	// The graph has the values without the threshold.
	if got := r.try("expr", "cpu > 50", "datasource", "prom", "range", "1h"); got.Expr != "cpu" || got.Query != "cpu > 50" || got.Threshold == nil || got.Threshold.Value != 50 {
		t.Errorf("threshold: %+v", got.Graph)
	}

	// Nothing is created, and the queries of the rules are not counted.
	if status, body := r.request("GET", "/api/v1/alerts"); status != 200 || !strings.Contains(body, `"alerts":[]`) {
		t.Errorf("alerts: %d %s", status, body)
	}

	// A week every minute is a lot of queries for VictoriaMetrics, and few of them for Prometheus.
	server.reset()
	week := r.try("expr", "cpu", "for", "1h", "datasource", "vm", "range", "7d")
	// As for a rule of VictoriaMetrics: the last values may not be visible yet.
	if ago := time.Since(week.End); ago < 30*time.Second {
		t.Errorf("the trial ends %s ago", ago)
	}
	server.mu.Lock()
	asked := len(server.asked)
	server.mu.Unlock()
	if week.Every != 300 || week.Interval != 60 || asked > 2100+168 || asked < 2000 {
		t.Errorf("a week of VictoriaMetrics: every %v, %d queries", week.Every, asked)
	}
	server.reset()
	week = r.try("expr", "cpu", "datasource", "prom", "range", "7d")
	server.mu.Lock()
	asked = len(server.asked)
	server.mu.Unlock()
	if week.Every != 60 || asked != 42 || week.Fired < 2*167 || len(week.Firings) != 200 || week.Firings[0].StartsAt.Before(week.Firings[199].StartsAt) {
		t.Errorf("a week of Prometheus: every %v, %d queries, %d firings, %d given", week.Every, asked, week.Fired, len(week.Firings))
	}

	// The settings of a group: its data source, interval, offset, headers and parameters.
	server.reset()
	file := ""
	var list struct {
		Data struct {
			Groups []struct{ Name, File string }
		}
	}
	if _, body := r.request("GET", "/api/v1/rules"); json.Unmarshal([]byte(body), &list) != nil {
		t.Fatal(body)
	}
	for _, g := range list.Data.Groups {
		if g.Name == "other" {
			file = g.File
		}
	}
	got := r.try("expr", "cpu", "group", "other", "file", file, "range", "1d")
	server.mu.Lock()
	first := server.asked[0]
	server.mu.Unlock()
	if got.Datasource != "vm" || got.Every != 600 || got.Start.Minute()%10 != offset || first.Get("extra") != "one" || first.Get("tenant") != "seven" || first.Get("path") != "/api/v1/query" {
		t.Errorf("group: %+v, %v", got, first)
	}
}

// The problem ends just before the period: keep_firing_for goes on for 28 minutes of it.
func TestRuleTrialKept(t *testing.T) {
	now := time.Now()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		start, _ := time.Parse(time.RFC3339Nano, r.Form.Get("start"))
		if start.IsZero() {
			f, _ := strconv.ParseFloat(r.Form.Get("start"), 64)
			start = time.Unix(int64(f), 0)
		}
		end, _ := time.Parse(time.RFC3339Nano, r.Form.Get("end"))
		if end.IsZero() {
			f, _ := strconv.ParseFloat(r.Form.Get("end"), 64)
			end = time.Unix(int64(f), 0)
		}
		step, _ := strconv.ParseFloat(r.Form.Get("step"), 64)
		var values []string
		for at := start; step > 0 && !at.After(end); at = at.Add(time.Duration(step) * time.Second) {
			if ago := now.Sub(at); ago >= 62*time.Minute && ago <= 75*time.Minute {
				values = append(values, fmt.Sprintf(`[%d,"1"]`, at.Unix()))
			}
		}
		series := ""
		if len(values) > 0 {
			series = `{"metric":{"host":"a"},"values":[` + strings.Join(values, ",") + `]}`
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"matrix","result":[`+series+`]}}`)
	}))
	defer server.Close()
	r := startService(t, "evaluation_interval: 1m\ndatasources: [{name: prom, type: prometheus, url: '"+server.URL+"'}]\n", map[string]string{"r.yml": "groups: [{name: g, rules: [{alert: a, expr: b}]}]\n"})
	got := r.try("expr", "x", "keepFiringFor", "30m", "datasource", "prom", "range", "1h")
	if got.Fired != 1 || len(got.Firings) != 1 || got.Firings[0].StartsAt.After(got.Start) || got.Firings[0].EndsAt.Sub(got.Start) < 25*time.Minute {
		t.Errorf("fired %d, firings %+v", got.Fired, got.Firings)
	}
}

func TestRuleTrialReload(t *testing.T) {
	m := newMetrics(t, nil)
	conf := "evaluation_interval: 10m\ndatasources: [{name: vm, type: victoriametrics, url: '" + m.URL + "'}]\n"
	r := startService(t, conf, map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	body := trialBody("expr", "cpu", "datasource", "vm", "range", "1h")
	check := func(want int) {
		t.Helper()
		before := m.count("cpu")
		if status, answer := r.send("POST", trialPath, body); status != want {
			t.Fatalf("trial: status %d, want %d: %s", status, want, answer)
		}
		if n := m.count("cpu") - before; (n > 0) != (want == http.StatusOK) {
			t.Errorf("trial: status %d, %d queries reached the data source", want, n)
		}
	}
	check(http.StatusOK)
	r.write("bealerted.conf", conf+"features: {rule_trials: false}\n")
	r.reload()
	check(http.StatusNotFound)
	r.write("bealerted.conf", conf)
	r.reload()
	check(http.StatusOK)
}

func TestRuleTrialGraphLimit(t *testing.T) {
	const count = 15
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expr := r.FormValue("query"); expr == "1" || expr == "up" {
			_, _ = io.WriteString(w, emptyVector)
			return
		}
		from, err := time.Parse(time.RFC3339Nano, r.FormValue("start"))
		if err != nil {
			t.Error(err)
			return
		}
		// Only the last two series fire. The graph also has the ones below the threshold.
		first := count - 2
		if r.FormValue("query") == "cpu" {
			first = 0
		}
		var series []string
		for i := first; i < count; i++ {
			series = append(series, fmt.Sprintf(`{"metric":{"__name__":"cpu","host":"%d"},"values":[[%d,"%d"],[%d,"%d"]]}`, i, from.Unix(), i, from.Add(time.Minute).Unix(), i))
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, strings.Join(series, ","))
	}))
	defer server.Close()
	r := startService(t, "evaluation_interval: 1m\ndatasources: [{name: prom, type: prometheus, url: '"+server.URL+"'}]\n", map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	got := r.try("expr", "cpu > 12", "datasource", "prom", "range", "1h")
	if got.Total != count || len(got.Series) != 10 {
		t.Fatalf("got %d of %d series, graph error %q", len(got.Series), got.Total, got.GraphError)
	}
	for i, host := range []int{13, 14, 0, 1, 2, 3, 4, 5, 6, 7} {
		line := got.Series[i]
		if line.Labels["host"] != strconv.Itoa(host) || len(line.Values) != 61 || line.Values[1] != evaluation.GraphValue(host) {
			t.Errorf("series %d: %+v, want host %d", i, line, host)
		}
	}
}

func TestRuleTrialErrors(t *testing.T) {
	server := newGraphServer(t)
	many := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("query") == "twice > 0" { // Two series that only differ by their name.
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"a"},"value":[1,"1"]},{"metric":{"__name__":"b"},"value":[1,"1"]}]}}`)
			return
		}
		var series []string
		for i := range 501 {
			series = append(series, `{"metric":{"n":"`+strconv.Itoa(i)+`"},"value":[1,"1"]}`)
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[`+strings.Join(series, ",")+`]}}`)
	}))
	t.Cleanup(many.Close)
	r := startService(t, "evaluation_interval: 1m\ndatasources: [{name: prom, type: prometheus, url: '"+server.URL+"/secret-path'}, {name: many, type: victoriametrics, url: '"+many.URL+"'}]\n", map[string]string{"r.yml": fmt.Sprintf(graphRules, "prom")})
	for body, want := range map[string]string{
		"x":                                     "400 invalid request",
		trialBody("expr", "cpu", "range", "1d"): "400 either datasource or group",
		trialBody("expr", "cpu", "range", "1d", "group", "g", "datasource", "prom"):              "400 either datasource or group",
		trialBody("expr", "cpu", "datasource", "prom"):                                           "400 invalid range",
		trialBody("expr", "cpu", "datasource", "prom", "range", "8d"):                            "400 invalid range",
		trialBody("expr", "cpu", "datasource", "prom", "range", "1d", "for", "x"):                "400 invalid for",
		trialBody("expr", "cpu", "datasource", "prom", "range", "1d", "keepFiringFor", "8d"):     "400 invalid keepFiringFor",
		trialBody("expr", "cpu"+strings.Repeat(" ", 70000), "datasource", "prom", "range", "1d"): "400 invalid request",
		trialBody("expr", " ", "datasource", "prom", "range", "1d"):                              "422 the expression is empty",
		trialBody("expr", "cpu >", "datasource", "prom", "range", "1d"):                          "422 invalid expression",
		trialBody("expr", "cpu[5m]", "datasource", "prom", "range", "1d"):                        "422 invalid expression",
		trialBody("expr", "cpu", "datasource", "other", "range", "1d"):                           `422 no data source \"other\"`,
		trialBody("expr", "cpu", "group", "g", "file", "other.yml", "range", "1d"):               `422 no group \"g\"`,
		trialBody("expr", "up", "datasource", "many", "range", "1h"):                             "422 the expression gives 501 alerts",
		trialBody("expr", "nothing", "datasource", "prom", "range", "1h", "for", "0s"):           `200 {"group":""`,
		trialBody("expr", "twice > 0", "datasource", "many", "range", "1h"):                      "200 ",
	} {
		status, answer := r.send("POST", trialPath, body)
		if got := fmt.Sprintf("%d %s", status, strings.TrimPrefix(answer, `"`)); !strings.HasPrefix(got, want) {
			t.Errorf("%.100s: %.300s, want %s", body, got, want)
		}
	}
	// As with a real rule, these evaluations fail, and the others go on.
	if got := r.try("expr", "twice > 0", "datasource", "many", "range", "1h"); got.Failed != 61 || !strings.Contains(got.LastError, "several series give the same alert") || got.Fired != 0 {
		t.Errorf("twice: %+v", got)
	}

	body := trialBody("expr", "cpu", "datasource", "prom", "range", "1h")
	server.mu.Lock()
	server.fail = true
	server.mu.Unlock()
	if status, text := r.send("POST", trialPath, body); status != 502 || !strings.Contains(text, `data source \"prom\"`) || strings.Contains(text, "secret-path") {
		t.Errorf("source in error: %d %s", status, text)
	}
	// One at a time.
	server.mu.Lock()
	server.fail, server.hang, server.asked = false, make(chan struct{}), nil
	server.mu.Unlock()
	answers := make(chan int, 3)
	for range 3 {
		go func() { status, _ := r.send("POST", trialPath, body); answers <- status }()
	}
	asked := func() int { server.mu.Lock(); defer server.mu.Unlock(); return len(server.asked) }
	waitFor(t, "a query", func() bool { return asked() == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := asked(); n != 1 {
		t.Errorf("%d queries together", n)
	}
	close(server.hang)
	for range 3 {
		if status := <-answers; status != 200 {
			t.Errorf("status %d", status)
		}
	}

	receiver := storedRunning(t, server.URL)
	startStored(t, receiver)
	if status, text := receiver.send("POST", trialPath, body); status != 404 || !strings.Contains(text, "does not evaluate rules") {
		t.Errorf("without rules: %d %s", status, text)
	}
}

// On real servers, a trial fires when the queries of the rule tell so.
func TestIntegrationRuleTrial(t *testing.T) {
	for kind, variable := range map[datasource.Type]string{datasource.VictoriaMetrics: "BEALERTED_TEST_VICTORIAMETRICS_URL", datasource.Prometheus: "BEALERTED_TEST_PROMETHEUS_URL"} {
		t.Run(string(kind), func(t *testing.T) {
			address := serverURL(t, variable)
			client := newClient(t, kind, address, nil)
			metric := fmt.Sprintf("trial_%d", time.Now().UnixNano())
			end := time.Now().Add(-31 * time.Second)
			one := remotewrite.Series{Labels: labels{"__name__": metric, "host": "a"}}
			for i := range 100 {
				if i < 40 || i > 63 {
					one.Samples = append(one.Samples, remotewrite.Sample{Time: end.Add(time.Duration(i-99) * 30 * time.Second), Value: float64(i * 7 % 60)})
				}
			}
			if err := newWriter(t, slog.New(slog.DiscardHandler), address+"/api/v1/write").Push(t.Context(), []remotewrite.Series{one}); err != nil {
				t.Fatal(err)
			}
			eventually(t, client, datasource.Query{Expr: metric, Time: time.Now(), Interval: time.Minute})
			r := startService(t, fmt.Sprintf("evaluation_interval: 1m\ndatasources: [{name: m, type: %s, url: '%s'}]\n", kind, address), map[string]string{"r.yml": "groups: [{name: g, rules: [{alert: A, expr: nothing}]}]"})
			for _, expr := range []string{metric + " > 20", "avg_over_time(" + metric + "[3m]) > 25"} {
				for wait, length := range map[string]time.Duration{"0s": 0, "2m": 2 * time.Minute} {
					got := r.try("expr", expr, "for", wait, "datasource", "m", "range", "1h")
					want, short := expected(got.Start, got.End, time.Minute, length, 0, func(at time.Time) bool {
						result, err := client.Query(t.Context(), datasource.Query{Expr: expr, Time: at, Interval: time.Minute, Params: url.Values{"nocache": {"1"}}})
						if err != nil {
							t.Fatal(err)
						}
						return len(result.Samples) > 0
					})
					checkFirings(t, expr+" for "+wait, got, "a", want)
					if got.Short != short {
						t.Errorf("%s for %s: %d short, want %d", expr, wait, got.Short, short)
					}
				}
			}
		})
	}
}
