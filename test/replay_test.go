package test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// pastServer is a data source with the same history for instant and range queries. The
// expression names the hosts that its result may have, such as a + b.
type pastServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []url.Values
	paths    []string
	header   http.Header
	// answers replace the first ones, as a status and a body.
	answers []string
}

var hostWords = regexp.MustCompile(`\b[a-h]\b`)

// past returns the value of a series, which exists about two times out of three, for
// several minutes.
func past(expr, host string, at time.Time) (int, bool) {
	h := fnv.New32a()
	_, _ = fmt.Fprint(h, expr, host, at.Unix()/240)
	return int(at.Unix()/60) % 1000, h.Sum32()%3 > 0
}

func newPast(t *testing.T, answers ...string) *pastServer {
	t.Helper()
	p := &pastServer{answers: answers}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.mu.Lock()
		defer p.mu.Unlock()
		p.requests, p.paths, p.header = append(p.requests, r.Form), append(p.paths, r.URL.Path), r.Header
		if len(p.answers) > 0 {
			var next string
			next, p.answers = p.answers[0], p.answers[1:]
			if next != "" {
				status, body, _ := strings.Cut(next, " ")
				code, _ := strconv.Atoi(status)
				w.WriteHeader(code)
				_, _ = w.Write([]byte(body))
				return
			}
		}
		expr := r.Form.Get("query")
		hosts := hostWords.FindAllString(expr, -1)
		result := []any{}
		if at := r.Form.Get("time"); at != "" {
			when, _ := time.Parse(time.RFC3339Nano, at)
			for _, host := range hosts {
				if v, ok := past(expr, host, when); ok {
					result = append(result, jsonObject{"metric": labels{"host": host}, "value": []any{when.Unix(), fmt.Sprint(v)}})
				}
			}
			_ = json.NewEncoder(w).Encode(jsonObject{"status": "success", "data": jsonObject{"resultType": "vector", "result": result}})
			return
		}
		start, _ := time.Parse(time.RFC3339Nano, r.Form.Get("start"))
		end, _ := time.Parse(time.RFC3339Nano, r.Form.Get("end"))
		step, _ := strconv.ParseFloat(r.Form.Get("step"), 64)
		for _, host := range hosts {
			values := []any{}
			for at := start; !at.After(end); at = at.Add(time.Duration(step * float64(time.Second))) {
				if v, ok := past(expr, host, at); ok {
					values = append(values, []any{float64(at.UnixMilli()) / 1000, fmt.Sprint(v)})
				}
			}
			if len(values) > 0 {
				result = append(result, jsonObject{"metric": labels{"host": host}, "values": values})
			}
		}
		_ = json.NewEncoder(w).Encode(jsonObject{"status": "success", "data": jsonObject{"resultType": "matrix", "result": result}})
	}))
	t.Cleanup(p.Close)
	return p
}

// all returns the requests. The server may still receive some that were canceled.
func (p *pastServer) all() []url.Values {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

// replayRules replays rules, and returns the logs.
func replayRules(t *testing.T, conf, text string, options evaluation.ReplayOptions) (string, error) {
	t.Helper()
	c, err := config.Parse("c.yml", []byte(conf))
	if err != nil {
		t.Fatal(err)
	}
	groups, err := rules.Parse("r.yml", []byte(text), c.Resolve, nil)
	if err != nil {
		t.Fatal(err)
	}
	if options.MaxPoints == 0 {
		options.MaxPoints = 1000
	}
	options.RetryWait = time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var logs bytes.Buffer
	err = evaluation.Replay(ctx, c, []rules.File{{Path: "r.yml", Groups: groups}}, options, slog.New(slog.NewTextHandler(&logs, nil)))
	return logs.String(), err
}

func pastConf(kind, address, storage string) string {
	return "datasources: [{name: m, type: " + kind + ", url: '" + address + "'}]\nremote_write: [{name: w, url: '" + storage + "/w'}]\n"
}

// eachSample splits series into samples, sorted.
func eachSample(series []string) []string {
	list := []string{}
	for _, s := range series {
		name, samples, _ := strings.Cut(s, "} ")
		for sample := range strings.FieldsSeq(samples) {
			list = append(list, name+"} "+sample)
		}
	}
	slices.Sort(list)
	return list
}

var replayStart = evalTime.Truncate(time.Hour)

// A replay must write what the normal evaluations would have written.
func TestReplayMatchesRun(t *testing.T) {
	for kind, group := range map[string]string{
		"victoriametrics": `
  - name: g
    interval: 1m
    labels: {src: g}
    rules:
      - {record: 'a:b', expr: 'a + b + c', labels: {k: v}}
      - {alert: Now, expr: 'a + b'}
      - {alert: For, expr: 'a + b + c + d', for: 3m, keep_firing_for: 2m, annotations: {q: '{{ query "never" }}'}}
      - {alert: Label, expr: 'a', labels: {odd: '{{ if eq (query "h" | len) 0 }}none{{ else }}{{ query "h" | first | value }}{{ end }}'}}
      - {alert: Other, expr: 'e + f + g', for: 2m}
`,
		"victorialogs": `
  - name: g
    interval: 1m
    rules:
      - {record: 'a:b', expr: 'a | stats count() n'}
      - {alert: For, expr: '_time:5m b | stats count() n', for: 2m}
`,
		"loki": `
  - name: g
    interval: 1m
    rules:
      - {record: 'a:b', expr: 'count_over_time({a="b"}[1m])'}
      - {alert: For, expr: 'rate({a="b"}[5m]) > 0', for: 2m}
`,
	} {
		t.Run(kind, func(t *testing.T) {
			server, storage := newPast(t), newStorage(t)
			conf := pastConf(kind, server.URL, storage.URL)
			const minutes = 100
			if logs, err := replayRules(t, conf, "groups:"+group, evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(minutes * time.Minute), MaxPoints: 7}); err != nil {
				t.Fatalf("%v\n%s", err, logs)
			}
			// Nobody reads the annotations.
			if slices.ContainsFunc(server.all(), func(r url.Values) bool { return r.Get("query") == "never" }) {
				t.Error("query of an annotation")
			}
			var got []string
			for _, request := range storage.all() {
				got = append(got, request...)
			}
			got = eachSample(got)

			c, err := config.Parse("c.yml", []byte(conf))
			if err != nil {
				t.Fatal(err)
			}
			groups, err := rules.Parse("r.yml", []byte("groups:"+group), c.Resolve, nil)
			if err != nil {
				t.Fatal(err)
			}
			client, err := datasource.New(c.Datasources[0], slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			expected := &memory{}
			normal, err := evaluation.NewGroup("r.yml", groups[0], evaluation.Options{Writer: expected, External: template.External{}}, client, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			for i := range minutes + 1 {
				normal.Eval(context.Background(), replayStart.Add(time.Duration(i)*time.Minute))
			}
			want := eachSample(expected.texts())
			if len(want) < minutes || !reflect.DeepEqual(got, want) {
				t.Errorf("%d samples, want %d\n%v\n%v", len(got), len(want), got, want)
			}
		})
	}
}

func TestReplayRequests(t *testing.T) {
	const group = "groups:\n  - {name: g, interval: 30s, headers: ['X-Tenant: t'], params: {extra: [e], step: [9]}, rules: [{record: r, expr: 'a'}]}\n"
	at := func(d time.Duration) string { return replayStart.Add(d).UTC().Format(time.RFC3339) }
	for _, tt := range []struct {
		name, kind, group string
		from, to          time.Duration
		want              []string // Start and end of each query.
	}{
		{"split", "prometheus", group, 0, 100 * time.Second, []string{at(0), at(30 * time.Second), at(time.Minute), at(90 * time.Second)}},
		{"aligned", "prometheus", group, 10 * time.Second, time.Minute, []string{at(30 * time.Second), at(time.Minute)}},
		{"offset", "prometheus", strings.Replace(group, "interval: 30s", "interval: 30s, eval_offset: 5s", 1), 0, time.Minute, []string{at(5 * time.Second), at(35 * time.Second)}},
		{"negative offset", "prometheus", strings.Replace(group, "interval: 30s", "interval: 30s, eval_offset: -5s", 1), 0, time.Minute, []string{at(25 * time.Second), at(55 * time.Second)}},
		{"too short", "prometheus", group, time.Second, 2 * time.Second, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, storage := newPast(t), newStorage(t)
			logs, err := replayRules(t, pastConf(tt.kind, server.URL, storage.URL), tt.group, evaluation.ReplayOptions{From: replayStart.Add(tt.from), To: replayStart.Add(tt.to), MaxPoints: 2})
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for i, r := range server.all() {
				got = append(got, r.Get("start"), r.Get("end"))
				if server.paths[i] != "/api/v1/query_range" || r.Get("step") != "30" || r.Get("extra") != "e" || server.header.Get("X-Tenant") != "t" || r.Has("nocache") {
					t.Errorf("request %s %v, %v", server.paths[i], r, server.header)
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("queries = %v, want %v", got, tt.want)
			}
			if tt.want == nil && !strings.Contains(logs, "no evaluation in this period") {
				t.Errorf("logs = %s", logs)
			}
		})
	}
}

// VictoriaMetrics receives the same queries as with Run: its range queries give other results.
func TestReplayInstants(t *testing.T) {
	for params, step := range map[string]string{"": "5m", "params: {extra: [e], step: [9]}, ": "9"} {
		server, storage := newPast(t), newStorage(t)
		group := "groups:\n  - {name: g, interval: 30s, " + params + "rules: [{record: r, expr: 'a'}]}\n"
		if _, err := replayRules(t, pastConf("victoriametrics", server.URL, storage.URL), group, evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(100 * time.Second), MaxPoints: 3}); err != nil {
			t.Fatal(err)
		}
		var got []string
		for i, r := range server.all() {
			got = append(got, r.Get("time"))
			if server.paths[i] != "/api/v1/query" || r.Get("step") != step || r.Get("nocache") != "1" || r.Has("extra") != (params != "") {
				t.Errorf("request %s %v", server.paths[i], r)
			}
		}
		slices.Sort(got)
		var want []string
		for i := range 4 {
			want = append(want, replayStart.Add(time.Duration(i)*30*time.Second).UTC().Format(time.RFC3339))
		}
		if !slices.Equal(got, want) {
			t.Errorf("times = %v, want %v", got, want)
		}
	}
}

// The storage does not have the most recent data yet, as for Run.
func TestReplayUntilNow(t *testing.T) {
	server, storage := newPast(t), newStorage(t)
	now := time.Now()
	if _, err := replayRules(t, pastConf("victoriametrics", server.URL, storage.URL), "groups: [{name: g, interval: 1s, rules: [{record: r, expr: 'a'}]}]",
		evaluation.ReplayOptions{From: now.Add(-time.Minute), To: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var end time.Time
	for _, r := range server.all() {
		if at, err := time.Parse(time.RFC3339, r.Get("time")); err == nil && at.After(end) {
			end = at
		}
	}
	if delay := now.Sub(end); delay < 29*time.Second || delay > 32*time.Second {
		t.Errorf("end = %s, now = %s, want 30s before", end, now)
	}
}

func TestReplayErrors(t *testing.T) {
	const (
		rule    = "groups: [{name: g, interval: 1m, rules: [{record: r, expr: 'a + b'}, {record: s, expr: 'a'}]}]"
		label   = `groups: [{name: g, interval: 1m, rules: [{alert: A, expr: 'a + b + c + d + e', labels: {l: '{{ query "x" | len }}'}}]}]`
		partial = `200 {"status":"success","isPartial":true,"data":{"resultType":"matrix","result":[]}}`
	)
	matrix := func(result string) string {
		return `200 {"status":"success","data":{"resultType":"matrix","result":[` + result + `]}}`
	}
	many := func(answer string, count int) []string { return slices.Repeat([]string{answer}, count) }
	for _, tt := range []struct {
		name, group string
		answers     []string
		storage     []int
		want        string // Empty if the replay succeeds.
		queries     int
	}{
		{"query again", rule, []string{"503 ", "500 x", partial}, nil, "", 5},
		{"query down", rule, many("503 ", 5), nil, `group "g": rule "r": data source "m": HTTP status 503`, 5},
		{"partial", rule, many(partial, 5), nil, "the result is partial", 5},
		{"wrong time", rule, many(matrix(`{"metric":{},"values":[[1,"1"]]}`), 5), nil, "the server gives a value at 1970-01-01T00:00:01Z, which was not asked", 5},
		{"between", rule, many(matrix(fmt.Sprintf(`{"metric":{},"values":[[%d,"1"]]}`, replayStart.Unix()+30)), 5), nil, ":30Z, which was not asked", 5},
		{"vector", rule, many(`200 {"status":"success","data":{"resultType":"vector","result":[]}}`, 5), nil, "want a matrix", 5},
		{"histogram", rule, many(matrix(`{"metric":{},"histograms":[]}`), 5), nil, "native histograms are not supported", 5},
		{"invalid point", rule, many(matrix(`{"metric":{},"values":[[1]]}`), 5), nil, "a value must be a pair", 5},
		{"storage again", rule, nil, []int{503, 429, 500}, "", 2},
		{"storage down", rule, nil, slices.Repeat([]int{503}, 5), `remote write "w": HTTP status 503`, 1},
		{"storage refuses", rule, nil, []int{400}, `remote write "w": HTTP status 400`, 1},
		{"query of a label", label, append([]string{""}, many("503 ", 5)...), nil, `rule "A": data source "m": HTTP status 503`, 6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server, storage := newPast(t, tt.answers...), newStorage(t, tt.storage...)
			_, err := replayRules(t, pastConf("prometheus", server.URL, storage.URL), tt.group, evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(10 * time.Minute)})
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("error = %v, want %q", err, tt.want)
			}
			if len(server.all()) != tt.queries {
				t.Errorf("%d queries, want %d", len(server.all()), tt.queries)
			}
			if tt.want != "" && len(tt.storage) == 0 && storage.count() > 0 {
				t.Errorf("series written after an error: %v", storage.all())
			}
		})
	}
}

func TestReplayLogErrors(t *testing.T) {
	const rule = "groups: [{name: g, interval: 1m, rules: [{record: r, expr: 'a | stats count() n'}]}]"
	options := evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(20 * time.Minute)}
	// The queries of a period run together: one failure is enough to send them again.
	server, storage := newPast(t, "", "", "503 "), newStorage(t)
	if _, err := replayRules(t, pastConf("victorialogs", server.URL, storage.URL), rule, options); err != nil || storage.count() != 1 {
		t.Errorf("error = %v, %d requests to the storage, want 1", err, storage.count())
	}
	server, storage = newPast(t, slices.Repeat([]string{"503 "}, 1000)...), newStorage(t)
	if _, err := replayRules(t, pastConf("victorialogs", server.URL, storage.URL), rule, options); err == nil || !strings.Contains(err.Error(), "HTTP status 503") || storage.count() > 0 {
		t.Errorf("error = %v, %d requests to the storage", err, storage.count())
	}
	if len(server.all()) > 5*8 {
		t.Errorf("%d queries, want none after the first failure of a period", len(server.all()))
	}
}

// The error of the server explains the problem, not those of the queries that it cancels.
func TestReplayLogFirstError(t *testing.T) {
	start := replayStart.UTC().Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("time") != start {
			<-r.Context().Done()
			return
		}
		time.Sleep(20 * time.Millisecond) // The others are on their way.
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	_, err := replayRules(t, pastConf("victorialogs", server.URL, newStorage(t).URL), "groups: [{name: g, interval: 1m, rules: [{record: r, expr: 'a | stats count() n'}]}]",
		evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(20 * time.Minute)})
	if err == nil || !strings.Contains(err.Error(), "HTTP status 503") {
		t.Errorf("error = %v, want the one of the server", err)
	}
}

// The errors of a rule itself do not stop the replay: Run has them too.
func TestReplayRuleErrors(t *testing.T) {
	server, storage := newPast(t), newStorage(t)
	logs, err := replayRules(t, pastConf("prometheus", server.URL, storage.URL), `groups:
  - {name: g, interval: 1m, limit: 1, rules: [{record: r, expr: 'a + b'}]}
  - {name: h, interval: 1m, rules: [{alert: A, expr: 'a', labels: {l: '{{ "x" | humanize }}'}}]}`,
		evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(100 * time.Minute)})
	if err == nil || !strings.Contains(err.Error(), "evaluations failed, their results are missing") {
		t.Errorf("error = %v", err)
	}
	for _, want := range []string{"more than the limit of 1", "first_time=", "template failed", "rule=A evaluations=101"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs = %s\nwant %q", logs, want)
		}
	}
	all := fmt.Sprint(storage.all())
	if !strings.Contains(all, "r{host=a}") || !strings.Contains(all, "ALERTS{") {
		t.Errorf("series = %s, want those of the other evaluations", all)
	}
}

// A long period is written in several requests.
func TestReplayBatches(t *testing.T) {
	server, storage := newPast(t), newStorage(t)
	if _, err := replayRules(t, pastConf("prometheus", server.URL, storage.URL), `groups: [{name: g, interval: 1s, rules: [{record: r, expr: 'a + b + c + d'}]}]`,
		evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(2 * time.Hour), MaxPoints: 6000}); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, request := range storage.all() {
		count := len(eachSample(request))
		if count > 10_000 {
			t.Errorf("%d samples in a request", count)
		}
		total += count
	}
	if len(server.all()) != 2 || storage.count() < 3 || total < 15_000 {
		t.Errorf("%d queries, %d requests, %d samples", len(server.all()), storage.count(), total)
	}
}

func TestReplayStops(t *testing.T) {
	server, storage := newPast(t), newStorage(t)
	c, err := config.Parse("c.yml", []byte(pastConf("prometheus", server.URL, storage.URL)))
	if err != nil {
		t.Fatal(err)
	}
	groups, err := rules.Parse("r.yml", []byte(ruleGroup("g", `record: r, expr: 'a'`, `record: s, expr: 'a'`)), c.Resolve, nil)
	if err != nil {
		t.Fatal(err)
	}
	files := []rules.File{{Path: "r.yml", Groups: groups}}
	options := evaluation.ReplayOptions{From: replayStart, To: replayStart.Add(time.Hour), MaxPoints: 100, RulesDelay: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- evaluation.Replay(ctx, c, files, options, slog.New(slog.DiscardHandler)) }()
	// The second rule waits for the series of the first one.
	waitFor(t, "first rule", func() bool { return storage.count() > 0 })
	cancel()
	if err := <-done; err == nil || len(server.all()) != 1 {
		t.Errorf("error = %v, %d queries, want 1", err, len(server.all()))
	}
	for text, change := range map[string]func(){
		"the start of the replay must be before its end": func() { options.To = options.From },
		"a replay needs remote_write":                    func() { c.RemoteWrite = nil },
	} {
		if change(); true {
			if err := evaluation.Replay(context.Background(), c, files, options, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "replay") {
				t.Errorf("error = %v, want %q", err, text)
			}
		}
	}
}

func TestCLIReplay(t *testing.T) {
	server, storage := newPast(t), newStorage(t)
	dir := writeTree(t, map[string]string{
		"c.yml": pastConf("prometheus", server.URL, storage.URL), "none.yml": "datasources: [{name: m, type: prometheus, url: '" + server.URL + "'}]\n",
		"t.tmpl": `{{ define "t" }}here{{ end }}`,
		"r.yml":  "groups: [{name: g, interval: 1m, rules: [{alert: A, expr: 'a + b', labels: {l: '{{ template \"t\" }}'}}]}]\n",
	})
	file := func(name string) string { return filepath.Join(dir, name) }
	from, to := replayStart.UTC().Format(time.RFC3339), replayStart.Add(time.Hour).Format(time.RFC3339)
	for _, tt := range []struct {
		args string
		code int
		want string
	}{
		{"--config c.yml --from FROM --to TO --templates t.tmpl r.yml", 0, "rule replayed"},
		{"--config c.yml --from FROM --to TO r.yml", 1, `template "t" is not defined`},
		{"--config c.yml --from FROM --to TO --templates none r.yml", 1, "no such file"},
		{"--config none.yml --from FROM --to TO --templates t.tmpl r.yml", 1, "a replay needs remote_write"},
		{"--config missing.yml --from FROM r.yml", 1, "no such file"},
		{"--config c.yml --from TO --to FROM r.yml", 2, "--from must be before --to"},
		{"--config c.yml --from yesterday r.yml", 2, "want a time such as 2026-01-31T08:00:00Z"},
		{"--config c.yml --from FROM --max-points 0 r.yml", 2, "--max-points must be at least 1"},
		{"--config c.yml --from FROM --rules-delay -1s r.yml", 2, "--rules-delay must not be negative"},
		{"--config c.yml r.yml", 2, "Usage"},
		{"--from FROM r.yml", 2, "Usage"},
		{"--config c.yml --from FROM", 2, "no rule file is given"},
	} {
		args := []string{"replay"}
		for arg := range strings.FieldsSeq(tt.args) {
			if strings.Contains(arg, ".") || arg == "none" {
				arg = file(arg)
			}
			args = append(args, strings.NewReplacer("FROM", from, "TO", to).Replace(arg))
		}
		var stderr bytes.Buffer
		if code := runCLI(context.Background(), &stderr, args...); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%s: code %d, %s, want %d, %q", tt.args, code, &stderr, tt.code, tt.want)
		}
	}
	if all := fmt.Sprint(storage.all()); storage.count() != 1 || !strings.Contains(all, "l=here") {
		t.Errorf("series = %s", all)
	}
}

func TestReplayLongSeries(t *testing.T) {
	const points = 10_001
	values := make([][2]any, points)
	for i := range values {
		values[i] = [2]any{replayStart.Unix() + int64(i), "1"}
	}
	data, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	server := newPast(t, "200 "+`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"host":"a"},"values":`+string(data)+`}]}}`)
	storage := newStorage(t)
	_, err = replayRules(t, pastConf("prometheus", server.URL, storage.URL), `groups: [{name: g, interval: 1s, rules: [{record: r, expr: a}]}]`,
		evaluation.ReplayOptions{From: replayStart, To: replayStart.Add((points - 1) * time.Second), MaxPoints: points})
	if err != nil {
		t.Fatal(err)
	}
	requests := storage.all()
	if len(requests) != 2 || len(eachSample(requests[0])) != 10_000 || len(eachSample(requests[1])) != 1 {
		t.Fatalf("want batches of 10000 and 1 samples, got %d requests", len(requests))
	}
	last := replayStart.Add((points - 1) * time.Second).Sub(evalTime).Milliseconds()
	if got := eachSample(requests[1])[0]; got != fmt.Sprintf("r{host=a} 1@%d", last) {
		t.Errorf("last sample = %s", got)
	}
}
