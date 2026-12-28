package test

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/display"
)

// fakeMetrics answers to the queries of the tests as a data source, and remembers the times it was asked for.
type fakeMetrics struct {
	*httptest.Server
	mu sync.Mutex
	// answers are the values by query, "" for no series, or a JSON answer. A number of three digits after "!" is a status.
	answers map[string]string
	// asked are the times of each query, without the ones of now.
	asked map[string][]int64
	// refuse tells the times of the past that have an error.
	refuse func(int64) bool
	// empty tells those that have no value.
	empty func(int64) bool
}

func newFakeMetrics(t *testing.T, answers map[string]string) *fakeMetrics {
	t.Helper()
	f := &fakeMetrics{answers: answers, asked: map[string][]int64{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		expr := r.Form.Get("query")
		answer := f.answers[expr]
		if status, found := strings.CutPrefix(answer, "!"); found {
			code, _ := strconv.Atoi(status)
			http.Error(w, "secret-answer", code)
			return
		}
		at := func(name string) int64 {
			if one, err := time.Parse(time.RFC3339Nano, r.Form.Get(name)); err == nil && one.Nanosecond() == 0 {
				return one.Unix()
			}
			return 0
		}
		if strings.HasSuffix(r.URL.Path, "/query_range") {
			step, _ := strconv.ParseInt(r.Form.Get("step"), 10, 64)
			var points []string
			for one := at("start"); one <= at("end"); one += step {
				f.asked[expr] = append(f.asked[expr], one)
				points = append(points, fmt.Sprintf(`[%d,"%d"]`, one, one))
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[%s]}]}}`, strings.Join(points, ","))
			return
		}
		if past := at("time"); past != 0 {
			if f.refuse != nil && f.refuse(past) {
				http.Error(w, "", http.StatusServiceUnavailable)
				return
			}
			f.asked[expr] = append(f.asked[expr], past)
			if answer = strconv.FormatInt(past, 10); f.empty != nil && f.empty(past) {
				answer = ""
			}
		}
		if !strings.HasPrefix(answer, "{") {
			if answer != "" {
				answer = `{"metric":{"instance":"secret-label"},"value":[1767225600,"` + strings.ReplaceAll(answer, " ", `"]},{"metric":{"a":"b"},"value":[1767225600,"`) + `"]}`
			}
			answer = `{"status":"success","data":{"resultType":"vector","result":[` + answer + `]}}`
		}
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeMetrics) set(query, answer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[query] = answer
}

// times returns how many times of the past were asked, and how many are different.
func (f *fakeMetrics) times(query string) (all, different int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[int64]bool{}
	for _, one := range f.asked[query] {
		seen[one] = true
	}
	return len(f.asked[query]), len(seen)
}

// describeValue is a value of a view in a few words.
func describeValue(v display.ValueView) string {
	text := v.State
	if v.Value != nil {
		text += " " + strconv.FormatFloat(*v.Value, 'g', -1, 64) + v.Unit
	}
	if v.Threshold != nil {
		text += fmt.Sprintf(" %s %s %v", v.Threshold.Level, v.Threshold.Op, v.Threshold.Limit)
	}
	if !v.Since.IsZero() {
		text += " since"
	}
	return text
}

func TestDisplayValues(t *testing.T) {
	partial := `{"status":"success","isPartial":true,"data":{"resultType":"vector","result":[{"metric":{},"value":[1,"5"]}]}}`
	warning := `{"status":"success","warnings":["secret-store is missing"],"data":{"resultType":"vector","result":[{"metric":{},"value":[1,"5"]}]}}`
	scalar := `{"status":"success","data":{"resultType":"scalar","result":[1,"12.5"]}}`
	metrics := newFakeMetrics(t, map[string]string{
		"orders": "42", "disk": "95", "none": "", "two": "1 2", "nan": "NaN", "inf": "+Inf", "down": "!500", "partial": partial, "warning": warning, "scalar": scalar, "zero": "0",
	})
	server := newFakeServer(t, "[]")
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]
datasources: [{name: vm, type: victoriametrics, url: "`+metrics.URL+`/secret-path"}]
values:
  - {name: orders, title: Orders, query: orders, unit: /min, decimals: 1, thresholds: {critical: "< 10", high: "<= 42"}}
  - {name: disk, query: disk, unit: "%", thresholds: {low: ">50", critical: ">= 95"}}
  - {name: zero, query: zero, thresholds: {critical: "> 0"}}
  - {name: scalar, query: scalar}
  - {name: none, query: none}
  - {name: two, query: two}
  - {name: nan, query: nan}
  - {name: inf, query: inf}
  - {name: down, query: down}
  - {name: partial, query: partial}
  - {name: warning, query: warning}
  - {name: unused, query: unused}
screens:
  - {name: one, values: [disk, orders, zero, scalar]}
  - {name: two, values: [none, two, nan, inf, down, partial, warning]}
  - {name: empty, values: []}
`)
	texts := func(screen string) string {
		var all []string
		for _, v := range b.view(screen).Values {
			all = append(all, v.Name+" "+describeValue(v))
		}
		return strings.Join(all, ", ")
	}
	for screen, want := range map[string]string{
		"one":   "disk up 95% critical >= 95, orders up 42/min high <= 42, zero up 0, scalar up 12.5",
		"two":   "none empty, two several, nan empty, inf empty, down down since, partial partial, warning partial",
		"empty": "",
	} {
		waitFor(t, "the values of "+screen, func() bool { return texts(screen) == want })
	}
	if v := b.view("one").Values[1]; v.Title != "Orders" || *v.Decimals != 1 || v.Graph != nil || len(v.Thresholds) != 2 {
		t.Errorf("orders: %+v", v)
	}
	if v := b.view("one").Values[0]; v.Title != "disk" || v.Decimals != nil {
		t.Errorf("disk: %+v", v)
	}
	// An old value leaves with the first failure, and nobody who passes by reads why.
	metrics.set("orders", "!503")
	waitFor(t, "the outage", func() bool { return strings.Contains(texts("one"), "orders down since") })
	for _, screen := range []string{"one", "two"} {
		_, body := b.ask("GET", "/api/ba-display/v1/screens/"+screen)
		for _, secret := range []string{"secret", "query", "vm", "127.0.0.1"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s has %q: %s", screen, secret, body)
			}
		}
	}
	since := b.view("one").Values[1].Since
	time.Sleep(1500 * time.Millisecond)
	if v := b.view("one").Values[1]; !v.Since.Equal(since) || v.Value != nil {
		t.Errorf("during the outage: %+v", v)
	}
	metrics.set("orders", "7")
	waitFor(t, "the end of the outage", func() bool { return strings.Contains(texts("one"), "orders up 7/min critical < 10,") })
	if all, _ := metrics.times("unused"); all != 0 || strings.Contains(texts("one"), "unused") {
		t.Error("a value that no screen shows is read")
	}
}

func TestDisplayValueGraph(t *testing.T) {
	for _, kind := range []string{"prometheus", "victoriametrics"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			metrics := newFakeMetrics(t, map[string]string{"up": "1", "up + 1": "2"})
			server := newFakeServer(t, "[]")
			config := func(query, title string) string {
				return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
datasources: [{name: vm, type: ` + kind + `, url: "` + metrics.URL + `"}]
values: [{name: v, title: ` + title + `, query: ` + query + `, graph: 1h}]
`
			}
			// Without screens, the only one has all the values.
			b := startProgram(t, display.Run, config("up", "First"))
			points := func() (known int, graph *display.Graph) {
				values := b.view("main").Values
				if len(values) != 1 || values[0].Graph == nil {
					t.Fatalf("values: %+v", values)
				}
				for _, p := range values[0].Graph.Points {
					if p != nil {
						known++
					}
				}
				return known, values[0].Graph
			}
			// A new point, each minute, is empty until it is read: the checks need the same answer.
			var graph *display.Graph
			waitFor(t, "the graph", func() bool { known, now := points(); graph = now; return known == 60 })
			// A part that takes too long is asked again, so only what comes after counts.
			before, _ := metrics.times("up")
			for i, p := range graph.Points { // Each point has its own time as its value.
				if age := float64(time.Now().Unix()) - *p; math.Mod(*p, 60) != 0 || i > 0 && *p-*graph.Points[i-1] != 60 || age < 29 || age > 3760 {
					t.Fatalf("point %d is %v, %v seconds ago", i, *p, age)
				}
			}
			if graph.Seconds != 3600 {
				t.Errorf("seconds: %v", graph.Seconds)
			}
			b.configure(config("up", "Second"))
			b.reload()
			if known, _ := points(); known < 59 { // It may be the time of a new one.
				t.Errorf("%d points after a reload", known)
			}
			time.Sleep(1200 * time.Millisecond)
			if all, _ := metrics.times("up"); all > before+1 {
				t.Errorf("%d times were asked again", all-before)
			}
			if title := b.view("main").Values[0].Title; title != "Second" {
				t.Errorf("title: %q", title)
			}
			// Nothing remains of another query.
			b.configure(config("up + 1", "Second"))
			b.reload()
			// The page is written a moment after the reload: until then, it has the 60 points of the first one.
			waitFor(t, "the other query", func() bool {
				known, _ := points()
				v := b.view("main").Values[0].Value
				return known == 60 && v != nil && *v == 2
			})
		})
	}
}

// A part of the past that cannot be read is a hole, and is read later.
func TestDisplayValueGraphOutage(t *testing.T) {
	metrics := newFakeMetrics(t, map[string]string{"up": "1"})
	limit := time.Now().Add(-40 * time.Minute).Unix()
	metrics.refuse = func(at int64) bool { return at < limit }
	server := newFakeServer(t, "[]")
	b := startProgram(t, display.Run, `servers: [{name: a, url: "`+server.URL+`/prefix"}]
datasources: [{name: vm, type: victoriametrics, url: "`+metrics.URL+`"}]
values: [{name: v, query: up, graph: 1h}]
`)
	known := func() (text string) {
		if values := b.view("main").Values; len(values) == 1 && values[0].State == "up" {
			for _, p := range values[0].Graph.Points {
				if p == nil {
					text += "."
				} else {
					text += "x"
				}
			}
		}
		return text
	}
	// Two parts of 15 points are known, and the next one has times that are refused. A minute later, there is
	// another recent point, and an old one less.
	recent := regexp.MustCompile(`^\.{29,30}x{30,31}$`)
	waitFor(t, "the recent points", func() bool { return recent.MatchString(known()) })
	metrics.mu.Lock()
	metrics.refuse = nil
	metrics.mu.Unlock()
	waitFor(t, "the other ones", func() bool { return known() == strings.Repeat("x", 60) })
	// Without the server, the number leaves and the past remains.
	metrics.set("up", "!502")
	waitFor(t, "the outage", func() bool { return b.view("main").Values[0].State == "down" })
	if v := b.view("main").Values[0]; v.Value != nil || v.Graph.Points[10] == nil {
		data, _ := json.Marshal(v)
		t.Errorf("outage: %s", data)
	}
}
