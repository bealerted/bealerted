package test

import (
	"context"
	"io"
	"log/slog"
	"net/url"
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
