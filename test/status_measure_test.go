package test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

// measured is a configuration with these measures of the shop.
func measured(server *fakeServer, metrics *fakeMetrics, measures, more string) string {
	return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
datasources: [{name: hidden-source, type: victoriametrics, url: "` + metrics.URL + `/secret-path"}]
products:
  - name: shop
    title: Shop
    degraded: [{matchers: [alertname="Slow"]}]
    measures:
` + measures + `
  - {name: api, degraded: [{matchers: [alertname="Slow"]}]}
` + more
}

// describeMeasures has the values of the shop.
func describeMeasures(v status.View) string {
	var all []string
	for _, p := range v.Products {
		for _, m := range p.Measures {
			text := p.Name + " " + m.Title + "=null"
			if m.Value != nil {
				text = fmt.Sprintf("%s %s=%v%s", p.Name, m.Title, *m.Value, m.Unit)
			}
			all = append(all, text)
		}
	}
	return strings.Join(all, ", ")
}

func TestStatusMeasures(t *testing.T) {
	metrics := newFakeMetrics(t, map[string]string{"time": "182.4567", "orders": "1234567", "none": "", "two": "1 2", "small": "0.00001234"})
	server := newFakeServer(t, "[]")
	config := measured(server, metrics, `      - {title: "Response <b>time", query: time, unit: ms, decimals: 1, interval: 1s}
      - {title: Orders, query: orders, graph: 0, interval: 1s}
      - {title: None, query: none, graph: 0}
      - {title: Two, query: two, graph: 0}`, "")
	b := startProgram(t, status.Run, config)
	waitFor(t, "the measures", func() bool {
		return describeMeasures(b.products()) == "shop Response <b>time=182.5ms, shop Orders=1.235e+06, shop None=null, shop Two=null"
	})
	page := func() string { _, page := b.ask("GET", "/ba-status/"); return page }
	graph := func() *status.MeasureGraph { return b.products().Products[0].Measures[0].Graph }
	waitFor(t, "the graph", func() bool {
		for _, p := range graph().Points {
			if p == nil {
				return false
			}
		}
		return true
	})
	g := graph()
	if step := g.To.Sub(g.From) / 59; len(g.Points) != 60 || step != 24*time.Minute || time.Since(g.To) < 30*time.Second || time.Since(g.To) > 25*time.Minute || *g.Points[0] != float64(g.From.Unix()) || *g.Points[59] != float64(g.To.Unix()) {
		t.Errorf("graph from %v to %v: %v", g.From, g.To, g.Points)
	}
	// Everything is there without JavaScript, and nothing of what is behind.
	text := page()
	for _, want := range []string{
		"<h3>Response &lt;b&gt;time</h3>", `<p class="now"><data class="number" value="182.5" data-decimals="1">182.5</data> ms</p>`, `>1.235M</data></p>`, `<p class="now">No data</p>`,
		`Lowest <b><data class="number" value="182.5" data-decimals="1">182.5</data> ms</b> · Highest <b>`, `<time datetime="` + g.From.Format(time.RFC3339) + `">`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the page has no %s", want)
		}
	}
	if count := strings.Count(text, `<p class="now">`); count != 4 || strings.Count(text, `viewBox="0 0 300 48"`) != 1 || strings.Count(text, `class="measures"`) != 1 {
		t.Errorf("%d measures: %s", count, text)
	}
	_, view := b.ask("GET", "/api/ba-status/v1/status")
	for _, secret := range []string{"hidden-source", "secret", "127.0.0.1", "query", "instance", "several", "two"} {
		if strings.Contains(text+view, secret) {
			t.Errorf("the customers see %q", secret)
		}
	}
	if strings.Count(view, `"measures"`) != 1 {
		t.Errorf("a product without measures has some: %s", view)
	}
	if want := "want only one"; !strings.Contains(b.logs.String(), want) {
		t.Errorf("the log has no %q", want)
	}
	b.waitMetric(`ba_status_measure_up{measure="Two",product="shop"} 0`)
	b.waitMetric(`ba_status_measure_up{measure="Orders",product="shop"} 1`)

	// An old number leaves with the first failure. The past stays, and the state of the product too.
	metrics.set("time", "!503")
	waitFor(t, "the outage", func() bool { return strings.Contains(describeMeasures(b.products()), "time=null") })
	if text = page(); !strings.Contains(text, `<p class="now">No data</p>
            <svg`) || !strings.Contains(text, "All products are operational") || strings.Contains(text, "182.5") {
		t.Errorf("during the outage: %s", text)
	}
	metrics.set("time", "0")
	waitFor(t, "zero", func() bool { return strings.Contains(describeMeasures(b.products()), "time=0ms") })
	if text = page(); !strings.Contains(text, `value="0" data-decimals="1">0.0</data> ms</p>`) {
		t.Errorf("zero is a number: %s", text)
	}

	// A reload asks for nothing again.
	before, _ := metrics.times("time")
	b.configure(strings.Replace(config, "title: Orders, query: orders", "title: Small, query: small", 1))
	b.reload()
	if v := b.products(); v.Products[0].Measures[0].Value == nil || v.Products[0].Measures[0].Graph.Points[0] == nil {
		t.Error("a reload forgets a measure")
	}
	waitFor(t, "the reload", func() bool { return strings.Contains(describeMeasures(b.products()), "Small=1.234e-05") })
	if !strings.Contains(page(), ">1.23e-05</data>") {
		t.Error("a very small number is not in the page")
	}
	if after, _ := metrics.times("time"); after > before+1 || graph().Points[0] == nil {
		t.Errorf("%d times were asked, then %d", before, after)
	}
}

// The largest number that exists is not rounded up: nothing could write the answer.
func TestStatusMeasureLargest(t *testing.T) {
	metrics := newFakeMetrics(t, map[string]string{"large": "1.7976931348623157e+308", "small": "-1.7976931348623157e+308"})
	b := startProgram(t, status.Run, measured(newFakeServer(t, "[]"), metrics, "      - {title: Large, query: large, graph: 0}\n      - {title: Small, query: small, graph: 0}", ""))
	waitFor(t, "the numbers", func() bool {
		response, body := b.ask("GET", "/api/ba-status/v1/status")
		if response.StatusCode != 200 {
			t.Fatalf("status %d: %s", response.StatusCode, body)
		}
		return describeMeasures(b.products()) == "shop Large=1.7976931348623157e+308, shop Small=-1.7976931348623157e+308"
	})
}

// A hole in the data is a hole in the line.
func TestStatusMeasureHole(t *testing.T) {
	metrics := newFakeMetrics(t, map[string]string{"up": "5"})
	limit := time.Now().Add(-40 * time.Minute).Unix()
	metrics.refuse = func(at int64) bool { return at < limit }
	b := startProgram(t, status.Run, measured(newFakeServer(t, "[]"), metrics, "      - {title: Up, query: up, graph: 1h, interval: 1s}", ""))
	path := regexp.MustCompile(`viewBox="0 0 300 48"[^>]*><path d="([^"]*)"`)
	var line []string
	defer func() {
		if t.Failed() {
			t.Logf("line: %q", line)
		}
	}()
	waitFor(t, "a line of the recent part only", func() bool {
		if _, page := b.ask("GET", "/ba-status/"); page != "" {
			line = path.FindStringSubmatch(page)
		}
		// A minute may pass during the test: the line then has one more point, which the next reading gives.
		return line != nil && strings.Count(line[1], "M") == 1 && (strings.HasPrefix(line[1], "M150.0 ") || strings.HasPrefix(line[1], "M145.1 ")) && strings.HasSuffix(line[1], "L297.0 45.0")
	})
}

// Drawing never gives a number that a browser refuses, and a point that is alone is there.
func TestStatusMeasureDrawing(t *testing.T) {
	number := func(n float64) *float64 { return &n }
	for name, c := range map[string]struct {
		points []*float64
		value  *float64
		line   string
	}{
		"nothing":  {[]*float64{nil, nil}, nil, ""},
		"flat":     {[]*float64{number(7), number(7)}, number(7), "M3.0 24.0h0L150.0 24.0L297.0 24.0"},
		"holes":    {[]*float64{number(1), nil, number(3), nil}, number(2), "M3.0 45.0h0M150.0 3.0h0M297.0 24.0h0"},
		"no value": {[]*float64{number(1), number(3)}, nil, "M3.0 45.0h0L150.0 3.0"},
		"huge":     {[]*float64{number(-1.7e308), number(0)}, number(1.7e308), "M3.0 45.0h0L150.0 24.0L297.0 3.0"},
	} {
		d := status.MeasureView{Value: c.value, Graph: &status.MeasureGraph{Points: c.points}}.Drawing()
		if d == nil && c.line != "" || d != nil && d.Line != c.line {
			t.Errorf("%s: %+v", name, d)
		}
	}
	two := 2
	for want, m := range map[string]struct {
		n        float64
		decimals *int
	}{"0": {0, nil}, "999.9": {999.9, nil}, "1K": {1000, nil}, "-12.35K": {-12345, nil}, "1.5B": {1.5e9, nil}, "12T": {12e12, nil}, "0.0001": {0.0001, nil}, "1234567.00": {1234567, &two}} {
		if got := (status.MeasureView{Decimals: m.decimals}).Written(m.n); got != want {
			t.Errorf("%v is %q, want %q", m.n, got, want)
		}
	}
}

// Only the pages that show the product have its measures.
func TestStatusMeasurePages(t *testing.T) {
	metrics := newFakeMetrics(t, map[string]string{"up": "5"})
	b := startProgram(t, status.Run, measured(newFakeServer(t, "[]"), metrics, "      - {title: Load, query: up, graph: 0}", `page: {products: [api]}
pages: [{name: one, title: One, products: [shop], language: fr, texts: {no_data: Rien}}]
`))
	waitFor(t, "the measure", func() bool {
		return describeMeasures(b.pageView("/api/ba-status/v1/pages/one/status")) == "shop Load=5"
	})
	_, page := b.ask("GET", "/ba-status/")
	_, view := b.ask("GET", "/api/ba-status/v1/status")
	if strings.Contains(page+view, "Load") || strings.Contains(view, "measures") {
		t.Errorf("another page has it: %s", view)
	}
}

func TestStatusMeasureCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.yml")
	const base = "servers: [{name: a, url: 'http://a'}]\ndatasources: [{name: m, type: prometheus, url: 'http://m'}]\n"
	config := func(measures string) string {
		return base + "products: [{name: b, degraded: [{matchers: [c=d]}], measures: " + measures + "}]\n"
	}
	one := "{title: T, query: up}"
	for content, want := range map[string]string{
		config("[" + one + ", {title: U, query: up, unit: '%', decimals: 2, graph: 31d, interval: 5m, datasource: m}]"): "",
		config("[]"): "",
		config("["+one+"]") + "page: {language: fr, history_days: 0}": "texts still in English: 13",
		config("[]") + "page: {language: fr, history_days: 0}":        "texts still in English: 10",
		config("[" + one + ", " + one + "]"):                          `product "b": measure "T" is defined twice`,
		config("[{query: up}]"):                                       "title is required",
		config("[{title: T}]"):                                        "query is required",
		config("[{title: T, query: 'sum('}]"):                         "invalid query",
		config("[{title: T, query: up, graph: 5m}]"):                  "graph must be between 10m and 31d",
		config("[{title: T, query: up, interval: 1s}]"):               "interval must be at least refresh_interval",
		config("[{title: T, query: up, datasource: z}]"):              `unknown data source "z"`,
		config("[{title: T, query: up, decimals: 9}]"):                "decimals must be between 0 and 6",
		config("[{title: T, query: up, thresholds: {}}]"):             `unknown field "thresholds" in measure`,
		config("[a]"): "measure must be a mapping",
		config("[" + strings.Repeat("{title: T, query: up}, ", 5) + "]"):                                                                                                     "at most 4 measures",
		strings.Replace(config("["+one+"]"), "datasources: [{name: m, type: prometheus, url: 'http://m'}]\n", "", 1):                                                         "datasource is required",
		strings.Replace(config("[]"), "type: prometheus", "type: loki", 1):                                                                                                   `unknown type "loki"`,
		base + "products: [{name: b, internal: true, degraded: [{matchers: [c=d]}], measures: [" + one + "]}, {name: e, depends_on: [{product: b, unavailable: degraded}]}]": "an internal product has no measures",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, stdout := baStatus(t.Context(), logs, "check", "--config", path)
		if valid := want == "" || strings.HasPrefix(want, "texts"); valid {
			if code != 0 || !strings.Contains(stdout, want) {
				t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
			}
		} else if code != 1 || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
		}
	}
	// The answer is what ba-display and others read.
	data, err := json.Marshal(status.ProductView{Name: "a"})
	if err != nil || strings.Contains(string(data), "measures") {
		t.Errorf("%s, %v", data, err)
	}
}
