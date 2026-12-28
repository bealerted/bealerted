package test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/measure"
)

// A time without a value is asked again later, as data can come late, and a known one never is.
func TestMeasureLateData(t *testing.T) {
	metrics := newFakeMetrics(t, map[string]string{"up": "1"})
	limit := time.Now().Add(-30 * time.Minute).Unix()
	metrics.empty = func(at int64) bool { return at < limit }
	r := measure.NewReader(slog.New(slog.NewTextHandler(io.Discard, nil)), "measure", func() {})
	if r.AskAgain != 10*time.Minute {
		t.Errorf("a time is asked again after %v", r.AskAgain)
	}
	r.AskAgain = 2 * time.Second
	ctx, cancel := context.WithCancel(t.Context())
	defer func() { cancel(); r.Wait() }()
	address, err := url.Parse(metrics.URL)
	if err != nil {
		t.Fatal(err)
	}
	source := datasource.Config{Name: "m", Type: datasource.VictoriaMetrics, Config: httpclient.Config{URL: address, Timeout: 5 * time.Second}}
	one := measure.Measure{Name: "up", Datasource: "m", Query: "up", Graph: time.Hour, Interval: 100 * time.Millisecond}
	if err := r.Update(ctx, []datasource.Config{source}, []measure.Measure{one}, time.Second); err != nil {
		t.Fatal(err)
	}
	known := func() (count int) {
		for _, p := range r.Current(time.Now())["up"].Points {
			if p != nil {
				count++
			}
		}
		return count
	}
	asked := func() int { all, _ := metrics.times("up"); return all }
	waitFor(t, "all the times", func() bool { return asked() >= 60 })
	time.Sleep(500 * time.Millisecond)
	if all, count := asked(), known(); all > 61 || count < 28 || count > 32 {
		t.Errorf("%d times were asked, %d have a value", all, count)
	}
	metrics.mu.Lock()
	metrics.empty = nil
	metrics.mu.Unlock()
	waitFor(t, "the late data", func() bool { return known() == 60 })
	all := asked()
	time.Sleep(2500 * time.Millisecond)
	if after := asked(); all > 95 || after > all+1 {
		t.Errorf("%d times were asked, then %d", all, after)
	}
}

// The graphs that are slow keep neither their own numbers nor those of the others from being read.
func TestMeasureSlowGraphs(t *testing.T) {
	var down atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch {
		case strings.HasSuffix(r.URL.Path, "/query_range"):
			<-r.Context().Done()
		case down.Load():
			http.Error(w, "", http.StatusServiceUnavailable)
		default:
			_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1767225600,"1"]}]}}`)
		}
	}))
	t.Cleanup(server.Close)
	logs := &safeBuffer{}
	r := measure.NewReader(slog.New(slog.NewTextHandler(logs, nil)), "measure", func() {})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() { cancel(); r.Wait() })
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	var all []measure.Measure
	for i := range 12 {
		all = append(all, measure.Measure{Name: fmt.Sprint("m", i), Datasource: "m", Query: "up", Graph: time.Hour, Interval: time.Second})
	}
	if err := r.Update(ctx, []datasource.Config{{Name: "m", Type: datasource.Prometheus, Config: httpclient.Config{URL: address, Timeout: 5 * time.Second}}}, all, time.Second); err != nil {
		t.Fatal(err)
	}
	states := func() (up, off int) {
		for _, one := range r.Current(time.Now()) {
			switch one.State {
			case measure.Up:
				up++
			case measure.Down:
				off++
			}
		}
		return up, off
	}
	waitFor(t, "the numbers", func() bool { up, _ := states(); return up == len(all) })
	down.Store(true)
	time.Sleep(2500 * time.Millisecond) // Each number is read each second.
	if up, off := states(); off != len(all) {
		t.Errorf("%d old numbers are still there, and %d left", up, off)
	}
	if !strings.Contains(logs.String(), "the graph of a measure is not complete") {
		t.Errorf("nothing tells why there is no graph: %s", logs)
	}
}
