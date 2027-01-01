package test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/snappy"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// fields decodes a protocol buffers message: the values of each field.
func fields(t *testing.T, data []byte) map[protowire.Number][]any {
	t.Helper()
	found := map[protowire.Number][]any{}
	for len(data) > 0 {
		number, kind, n := protowire.ConsumeTag(data)
		if n < 0 {
			t.Fatal(protowire.ParseError(n))
		}
		data = data[n:]
		var value any
		switch kind {
		case protowire.BytesType:
			value, n = protowire.ConsumeBytes(data)
		case protowire.Fixed64Type:
			value, n = protowire.ConsumeFixed64(data)
		case protowire.VarintType:
			value, n = protowire.ConsumeVarint(data)
		default:
			t.Fatalf("unexpected type %d", kind)
		}
		if n < 0 {
			t.Fatal(protowire.ParseError(n))
		}
		data = data[n:]
		found[number] = append(found[number], value)
	}
	return found
}

// describe writes a series as name{label="value"} value@time ... with the time in
// milliseconds after evalTime.
func describe(names [][2]string, samples []remotewrite.Sample) string {
	name := ""
	var others []string
	for _, l := range names {
		if l[0] == "__name__" {
			name = l[1]
		} else {
			others = append(others, l[0]+"="+l[1])
		}
	}
	text := name + "{" + strings.Join(others, ",") + "}"
	for _, s := range samples {
		value := fmt.Sprint(s.Value)
		if math.Float64bits(s.Value) == 0x7ff0000000000002 {
			value = "stale"
		}
		text += fmt.Sprintf(" %s@%d", value, s.Time.Sub(evalTime).Milliseconds())
	}
	return text
}

func describeAll(series []remotewrite.Series) []string {
	texts := []string{}
	for _, s := range series {
		var names [][2]string
		for name, value := range s.Labels {
			names = append(names, [2]string{name, value})
		}
		slices.SortFunc(names, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) })
		texts = append(texts, describe(names, s.Samples))
	}
	slices.Sort(texts)
	return texts
}

// fakeStorage records the series received, and answers with the given statuses,
// then with 204.
type fakeStorage struct {
	*httptest.Server
	mu       sync.Mutex
	statuses []int
	requests [][]string
	header   http.Header
	path     string
}

func newStorage(t *testing.T, statuses ...int) *fakeStorage {
	t.Helper()
	f := &fakeStorage{statuses: statuses}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		compressed, err := io.ReadAll(r.Body)
		if err != nil {
			return // The client stops.
		}
		body, err := snappy.Decode(nil, compressed)
		if err != nil {
			t.Error(err)
		}
		var texts []string
		for _, series := range fields(t, body)[1] {
			parts := fields(t, series.([]byte))
			var names [][2]string
			for _, label := range parts[1] {
				l := fields(t, label.([]byte))
				names = append(names, [2]string{string(l[1][0].([]byte)), string(l[2][0].([]byte))})
			}
			if !slices.IsSortedFunc(names, func(a, b [2]string) int { return strings.Compare(a[0], b[0]) }) {
				t.Errorf("labels are not sorted: %v", names)
			}
			var samples []remotewrite.Sample
			for _, sample := range parts[2] {
				s := fields(t, sample.([]byte))
				samples = append(samples, remotewrite.Sample{
					Value: math.Float64frombits(s[1][0].(uint64)), Time: time.UnixMilli(int64(s[2][0].(uint64))), //nolint:gosec // Test.
				})
			}
			texts = append(texts, describe(names, samples))
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.path, f.header = r.URL.Path, r.Header
		f.requests = append(f.requests, texts)
		status := http.StatusNoContent
		if len(f.statuses) > 0 {
			status, f.statuses = f.statuses[0], f.statuses[1:]
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeStorage) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// all returns the requests. The server may still receive some.
func (f *fakeStorage) all() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func newWriter(t testing.TB, log *slog.Logger, addresses ...string) *remotewrite.Writer {
	t.Helper()
	var configs []remotewrite.Config
	for i, address := range addresses {
		u, err := url.Parse(address)
		if err != nil {
			t.Fatal(err)
		}
		configs = append(configs, remotewrite.Config{Name: fmt.Sprint("rw", i), Config: httpclient.Config{URL: u, Timeout: 5 * time.Second}})
	}
	w, err := remotewrite.New(configs, labels{"region": "eu", "host": "external"}, log)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func series(name string, values ...float64) remotewrite.Series {
	s := remotewrite.Series{Labels: labels{"__name__": name}}
	for i, v := range values {
		s.Samples = append(s.Samples, remotewrite.Sample{Time: evalTime.Add(time.Duration(i) * time.Second), Value: v})
	}
	return s
}

// runOnce runs until everything is sent.
func runOnce(w *remotewrite.Writer) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.Run(ctx)
	w.Flush()
}

func BenchmarkRemoteWriteBatch(b *testing.B) {
	w := newWriter(b, slog.New(slog.DiscardHandler), "http://localhost/w")
	many := make([]remotewrite.Series, 1000)
	for i := range many {
		many[i] = series("cpu", 1, 2, 3)
		many[i].Labels["host"] = fmt.Sprint(i)
	}
	for b.Loop() {
		w.Write(many...)
	}
	if w.Status()[0].Pending == 0 {
		b.Fatal("no samples queued")
	}
}

func TestRemoteWriteLabelOverrides(t *testing.T) {
	storage := newStorage(t)
	w := newWriter(t, slog.New(slog.DiscardHandler), storage.URL)
	a, b := series("m", 1), series("n", 2)
	a.Labels["host"] = ""
	a.Labels["long"] = strings.Repeat("x", 130)
	a.Samples[0].Time = time.UnixMilli(-1)
	w.Write(a, b)
	runOnce(w)
	delete(a.Labels, "host")
	a.Labels["region"] = "eu"
	b.Labels["host"], b.Labels["region"] = "external", "eu"
	if got := storage.all(); len(got) != 1 || !slices.Equal(got[0], describeAll([]remotewrite.Series{a, b})) {
		t.Fatalf("requests = %v", got)
	}
}

func TestRemoteWriteRequest(t *testing.T) {
	storage := newStorage(t)
	w := newWriter(t, slog.New(slog.DiscardHandler), storage.URL+"/prefix/api/v1/write")
	s := series("up", 1.5, -2, remotewrite.Stale)
	s.Labels["host"], s.Labels["empty"], s.Labels["Zone"] = "a", "", "é"
	w.Write(s)
	w.Write()
	runOnce(w)
	want := [][]string{{"up{Zone=é,host=a,region=eu} 1.5@0 -2@1000 stale@2000"}}
	if !reflect.DeepEqual(storage.all(), want) {
		t.Errorf("requests = %q, want %q", storage.all(), want)
	}
	h := storage.header
	if storage.path != "/prefix/api/v1/write" || h.Get("Content-Encoding") != "snappy" || h.Get("Content-Type") != "application/x-protobuf" ||
		h.Get("X-Prometheus-Remote-Write-Version") != "0.1.0" {
		t.Errorf("path = %s, headers = %v", storage.path, h)
	}
}

func BenchmarkRemoteWriteDrain(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	w := newWriter(b, slog.New(slog.DiscardHandler), server.URL)
	many := make([]remotewrite.Series, 50000)
	one := series("up", 1)
	one.Labels["instance"] = strings.Repeat("x", 500)
	for i := range many {
		many[i] = one
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for b.Loop() {
		w.Write(many...)
		w.Flush()
		if got := w.Status()[0]; got.Pending != 0 || got.Dropped != 0 {
			b.Fatalf("queue = %+v", got)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(after.HeapAlloc)-float64(before.HeapAlloc), "retained-B")
	runtime.KeepAlive(w)
	runtime.KeepAlive(many)
}

func TestRemoteWriteDrainAfterRetry(t *testing.T) {
	storage := newStorage(t, 503)
	log := slog.New(slog.DiscardHandler)
	first := newWriter(t, log, storage.URL)
	first.Write(series("a", 1))
	first.Flush()
	if got := first.Status()[0].Pending; got != 1 {
		t.Fatalf("pending after 503 = %d", got)
	}
	first.Write(series("b", 2))
	next := newWriter(t, log, storage.URL)
	next.Adopt(first)
	next.Flush()
	next.Write(series("c", 3))
	next.Flush()
	a, b, c := "a{host=external,region=eu} 1@0", "b{host=external,region=eu} 2@0", "c{host=external,region=eu} 3@0"
	if got := storage.all(); !reflect.DeepEqual(got, [][]string{{a}, {a, b}, {c}}) {
		t.Fatalf("requests = %v", got)
	}
}

func TestRemoteWriteQueue(t *testing.T) {
	t.Run("batches in order", func(t *testing.T) {
		storage := newStorage(t)
		w := newWriter(t, slog.New(slog.DiscardHandler), storage.URL+"/w")
		for i := range 5001 {
			w.Write(series("m", float64(i)))
		}
		runOnce(w)
		if len(storage.all()) != 2 || len(storage.all()[0]) != 5000 || !strings.Contains(storage.all()[0][1], " 1@0") || !strings.Contains(storage.all()[1][0], " 5000@0") {
			t.Errorf("got %d requests", len(storage.all()))
		}
	})
	t.Run("retry", func(t *testing.T) {
		var logs safeBuffer
		storage, other := newStorage(t, 503), newStorage(t)
		w := newWriter(t, slog.New(slog.NewTextHandler(&logs, nil)), storage.URL+"/w", other.URL+"/w")
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { w.Run(ctx) })
		w.Write(series("a", 1))
		waitFor(t, "first request", func() bool { return storage.count() == 1 && other.count() == 1 })
		w.Write(series("b", 2))
		waitFor(t, "end of the failure", func() bool { return strings.Contains(logs.String(), "samples are sent again") })
		waitFor(t, "other samples", func() bool { return storage.count() == 3 && other.count() == 2 })
		cancel()
		wg.Wait()
		// The refused batch is sent first, as samples must be in order.
		a, b := []string{"a{host=external,region=eu} 1@0"}, []string{"b{host=external,region=eu} 2@0"}
		if want := [][]string{a, a, b}; !reflect.DeepEqual(storage.all(), want) {
			t.Errorf("requests = %q, want %q", storage.all(), want)
		}
		if want := [][]string{a, b}; !reflect.DeepEqual(other.all(), want) {
			t.Errorf("requests of the other server = %q, want %q", other.all(), want)
		}
	})
	t.Run("refused", func(t *testing.T) {
		var logs bytes.Buffer
		storage := newStorage(t, 400)
		w := newWriter(t, slog.New(slog.NewTextHandler(&logs, nil)), storage.URL+"/w")
		w.Write(series("a", 1))
		runOnce(w)
		if storage.count() != 1 || !strings.Contains(logs.String(), "samples refused") {
			t.Errorf("%d requests, logs = %s", storage.count(), &logs)
		}
	})
	t.Run("full", func(t *testing.T) {
		var logs bytes.Buffer
		storage := newStorage(t)
		w := newWriter(t, slog.New(slog.NewTextHandler(&logs, nil)), storage.URL+"/w")
		many := make([]remotewrite.Series, 200_000)
		for i := range many {
			many[i] = series("m", 0)
		}
		w.Write(series("first", 1), series("second", 2))
		many[0] = series("oldest", 0)
		many[1] = series("kept", 1)
		w.Write(many...)
		w.Write(series("newest", 2))
		if got := w.Status()[0]; got.Pending != len(many) || got.Dropped != 3 {
			t.Fatalf("full queue: %+v", got)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Go(func() { w.Run(ctx) })
		// It is longer than the limit of Flush on a slow computer.
		for start := time.Now(); storage.count() < 40 && time.Since(start) < time.Minute; {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		wg.Wait()
		requests := storage.all()
		if len(requests) != 40 || !strings.Contains(logs.String(), "count=2") {
			t.Fatalf("%d requests, logs = %s", len(requests), &logs)
		}
		last := requests[len(requests)-1]
		if !strings.HasPrefix(requests[0][0], "kept{") || !strings.HasPrefix(last[len(last)-1], "newest{") {
			t.Errorf("unexpected queue order: first %s, last %s", requests[0][0], last[len(last)-1])
		}
	})
}

func BenchmarkRecordingEmpty(b *testing.B) {
	var input datasource.Result
	for i := range 2000 {
		input.Samples = append(input.Samples, sample(1, labels{"host": fmt.Sprint(i)}))
	}
	for _, partial := range []bool{false, true} {
		b.Run(fmt.Sprintf("partial=%t", partial), func(b *testing.B) {
			rule := evaluation.NewRecordingRule(&rules.Group{}, rules.Rule{Record: "job:up"})
			if _, err := rule.Eval(evalTime, input); err != nil {
				b.Fatal(err)
			}
			empty := datasource.Result{Partial: partial}
			for b.Loop() {
				got, err := rule.Eval(evalTime.Add(time.Minute), empty)
				if err != nil || (partial && len(got) != 0) || (!partial && len(got) != 2000) {
					b.Fatal("unexpected empty result", err)
				}
				if !partial {
					if _, err := rule.Eval(evalTime, input); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

func TestRecordingEmptyResult(t *testing.T) {
	rule := evaluation.NewRecordingRule(&rules.Group{}, rules.Rule{Record: "job:up"})
	if _, err := rule.Eval(evalTime, result(sample(1, labels{"host": "a"}), sample(2, labels{"host": "b"}))); err != nil {
		t.Fatal(err)
	}
	if got, err := rule.Eval(evalTime.Add(time.Second), datasource.Result{Partial: true}); err != nil || len(got) != 0 {
		t.Fatalf("partial result = %v, %v", got, err)
	}
	at := evalTime.Add(time.Minute)
	stale, err := rule.Eval(at, none)
	if err != nil || len(stale) != 2 {
		t.Fatal(err)
	}
	if got, want := describeAll(stale), []string{"job:up{host=a} stale@60000", "job:up{host=b} stale@60000"}; !slices.Equal(got, want) {
		t.Fatalf("stale series = %v, want %v", got, want)
	}
	stale[0].Samples = append(stale[0].Samples, remotewrite.Sample{})
	if s := stale[1].Samples[0]; !s.Time.Equal(at) || math.Float64bits(s.Value) != math.Float64bits(remotewrite.Stale) {
		t.Fatalf("unexpected stale sample: %v", s)
	}
	if got, err := rule.Eval(at.Add(time.Minute), none); err != nil || len(got) != 0 {
		t.Fatalf("repeated stale markers = %v, %v", got, err)
	}
}

func TestRecordingRule(t *testing.T) {
	rule := evaluation.NewRecordingRule(&rules.Group{Name: "g", Limit: ptr(2), Labels: labels{"team": "ops", "env": "group"}},
		rules.Rule{Record: "job:up", Labels: labels{"env": "prod", "drop": ""}})
	a, b := sample(1, labels{"__name__": "up", "host": "a", "env": "x", "drop": "y"}), sample(2, labels{"host": "b"})
	const nameA, nameB = "job:up{env=prod,exported_env=x,host=a,team=ops}", "job:up{env=prod,host=b,team=ops}"
	steps := []struct {
		name   string
		result datasource.Result
		want   []string
		err    string
	}{
		{"values", result(a, b), []string{nameA + " 1@0", nameB + " 2@0"}, ""},
		{"limit", result(a, b, sample(3, labels{"host": "c"})), nil, "more than the limit of 2"},
		{"duplicate", result(sample(1, labels{"__name__": "x"}), sample(1, labels{"__name__": "y"})), nil, "same series"},
		{"partial", datasource.Result{Samples: result(b).Samples, Partial: true}, []string{nameB + " 2@0"}, ""},
		{"stale", result(b), []string{nameA + " stale@0", nameB + " 2@0"}, ""},
		{"stale once", result(b), []string{nameB + " 2@0"}, ""},
		{"empty", none, []string{nameB + " stale@0"}, ""},
	}
	for _, s := range steps {
		got, err := rule.Eval(evalTime, s.result)
		if s.err != "" {
			if err == nil || !strings.Contains(err.Error(), s.err) || got != nil {
				t.Errorf("%s: %v, error = %v, want %q", s.name, got, err, s.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(describeAll(got), s.want) {
			t.Errorf("%s: %q, %v, want %q", s.name, describeAll(got), err, s.want)
		}
	}
}

func TestAlertSeries(t *testing.T) {
	rule := newRule(t, &rules.Group{Name: "g"}, rules.Rule{Alert: "A", For: time.Minute})
	const id = "alertgroup=g,alertname=A,"
	start := float64(evalTime.Unix())
	state := "ALERTS_FOR_STATE{" + id + "host=a}"
	for i, s := range []struct {
		result datasource.Result
		want   []string
	}{
		{up, []string{"ALERTS_FOR_STATE", "ALERTS{" + id + "alertstate=pending,host=a} 1@0"}},
		{up, []string{"ALERTS_FOR_STATE", "ALERTS{" + id + "alertstate=firing,host=a} 1@60000", "ALERTS{" + id + "alertstate=pending,host=a} stale@60000"}},
		{none, []string{state + " 0@120000 stale@120001", "ALERTS{" + id + "alertstate=firing,host=a} stale@120000"}},
		{none, []string{}},
	} {
		at := evalTime.Add(time.Duration(i) * time.Minute)
		if _, err := evalRule(rule, at, s.result); err != nil {
			t.Fatal(err)
		}
		if len(s.want) > 0 && s.want[0] == "ALERTS_FOR_STATE" {
			s.want[0] = fmt.Sprintf("%s %v@%d", state, start, i*60000)
		}
		if got := describeAll(rule.Series(at)); !reflect.DeepEqual(got, s.want) {
			t.Errorf("step %d: %q\nwant %q", i, got, s.want)
		}
	}
}

// memory is a storage that answers the query on the state of the alerts.
type memory struct {
	mu     sync.Mutex
	series []remotewrite.Series
}

func (m *memory) Write(series ...remotewrite.Series) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.series = append(m.series, series...)
}

func (m *memory) texts() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return describeAll(m.series)
}

func TestAlertRestore(t *testing.T) {
	ago := func(d time.Duration) float64 { return float64(evalTime.Add(-d).Unix()) }
	external := labels{"region": "eu"}
	previous := func(host string, value float64) datasource.Sample {
		return sample(value, labels{"__name__": "ALERTS_FOR_STATE", "alertname": "A", "alertgroup": "g", "region": "eu", "host": host})
	}
	three := result(sample(1, labels{"host": "a"}), sample(1, labels{"host": "b"}), sample(1, labels{"host": "c"}))
	group := rules.Group{Name: "g", Rules: []rules.Rule{{Alert: "A", Expr: "x", For: 5 * time.Minute, Annotations: labels{"since": "{{ $activeAt.Unix }}"}}}}
	const query = `last_over_time(ALERTS_FOR_STATE{alertname="A",alertgroup="g"}[1h])`

	newGroup := func(t *testing.T, g rules.Group, main, restorer func() (datasource.Result, error), log *slog.Logger) (*evaluation.Group, *memory, *fakeQuerier) {
		t.Helper()
		storage := &memory{}
		state := &fakeQuerier{answer: func(_ context.Context, q datasource.Query) (datasource.Result, error) {
			if q.Expr != query {
				t.Errorf("query = %s, want %s", q.Expr, query)
			}
			return restorer()
		}}
		created, err := evaluation.NewGroup("f", g, evaluation.Options{
			Interval: time.Minute, Writer: storage, Restorer: state, External: template.External{Labels: external},
		}, &fakeQuerier{answer: func(context.Context, datasource.Query) (datasource.Result, error) { return main() }}, log)
		if err != nil {
			t.Fatal(err)
		}
		return created, storage, state
	}
	states := func(g *evaluation.Group) string {
		text := ""
		for _, alert := range g.Rules()[0].Alerts() {
			text += alert.Labels["host"] + ":" + string(alert.State[0]) + fmt.Sprint(int(evalTime.Sub(alert.ActiveAt).Minutes())) + " "
		}
		return text
	}

	t.Run("nominal", func(t *testing.T) {
		four := result(append(three.Samples[:3:3], sample(1, labels{"host": "d"}))...)
		g, storage, state := newGroup(t, group, func() (datasource.Result, error) { return four, nil }, func() (datasource.Result, error) {
			return result(previous("a", ago(10*time.Minute)), previous("b", ago(2*time.Minute)), previous("c", 0), previous("gone", ago(time.Minute)), previous("d", ago(-time.Hour))), nil
		}, slog.New(slog.DiscardHandler))
		g.Eval(context.Background(), evalTime)
		// One fires at once, one keeps waiting, one had ended before, and one has a
		// start in the future.
		if got := states(g); got != "a:f10 b:p2 c:p0 d:p0 " {
			t.Errorf("states = %s", got)
		}
		if got := g.Rules()[0].Alerts()[0].Annotations["since"]; got != fmt.Sprint(int64(ago(10*time.Minute))) {
			t.Errorf("annotation = %s", got)
		}
		if want := "ALERTS_FOR_STATE{alertgroup=g,alertname=A,host=gone,region=eu} 0@0 stale@1"; !slices.Contains(storage.texts(), want) {
			t.Errorf("series = %q, want %s", storage.texts(), want)
		}
		g.Eval(context.Background(), evalTime.Add(time.Minute))
		if len(state.queries) != 1 {
			t.Errorf("got %d queries on the state, want 1", len(state.queries))
		}
	})
	t.Run("failure then success", func(t *testing.T) {
		var logs bytes.Buffer
		calls := 0
		g, storage, _ := newGroup(t, group, func() (datasource.Result, error) { return three, nil }, func() (datasource.Result, error) {
			calls++
			switch calls {
			case 1:
				return none, errors.New("refused")
			case 2:
				return datasource.Result{Partial: true}, nil
			}
			return result(previous("a", ago(10*time.Minute))), nil
		}, slog.New(slog.NewTextHandler(&logs, nil)))
		for i := range 2 {
			g.Eval(context.Background(), evalTime.Add(time.Duration(i)*time.Second))
			if got := states(g); got != "a:p0 b:p0 c:p0 " {
				t.Errorf("states = %s, want them pending", got)
			}
		}
		// The new state would replace the previous one.
		if got := strings.Join(storage.texts(), "\n"); strings.Contains(got, "ALERTS_FOR_STATE") || !strings.Contains(got, "ALERTS{") {
			t.Errorf("series = %s", got)
		}
		if !strings.Contains(logs.String(), "refused") || !strings.Contains(logs.String(), "the result is partial") {
			t.Errorf("logs = %s", &logs)
		}
		g.Eval(context.Background(), evalTime.Add(2*time.Second))
		if got := states(g); got != "a:f10 b:p0 c:p0 " {
			t.Errorf("states = %s", got)
		}
		if got := strings.Join(storage.texts(), "\n"); !strings.Contains(got, "ALERTS_FOR_STATE") {
			t.Errorf("series = %s", got)
		}
	})
	t.Run("partial evaluation", func(t *testing.T) {
		calls := 0
		g, storage, _ := newGroup(t, group, func() (datasource.Result, error) {
			calls++
			if calls == 1 {
				return datasource.Result{Partial: true}, nil
			}
			return three, nil
		}, func() (datasource.Result, error) { return result(previous("a", ago(10*time.Minute))), nil }, slog.New(slog.DiscardHandler))
		g.Eval(context.Background(), evalTime)
		if got := storage.texts(); len(got) != 0 {
			t.Errorf("series = %q, want none: the alert may be active", got)
		}
		g.Eval(context.Background(), evalTime.Add(time.Second))
		if got := states(g); got != "a:f10 b:p0 c:p0 " {
			t.Errorf("states = %s", got)
		}
	})
	t.Run("without for", func(t *testing.T) {
		direct := group
		direct.Rules = []rules.Rule{{Alert: "A", Expr: "x"}}
		g, _, state := newGroup(t, direct, func() (datasource.Result, error) { return three, nil }, func() (datasource.Result, error) { return none, nil }, slog.New(slog.DiscardHandler))
		g.Eval(context.Background(), evalTime)
		if len(state.queries) != 0 {
			t.Error("the state is read for a rule that does not need it")
		}
	})
}

func TestGroupWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		storage := &memory{}
		f := &fakeQuerier{}
		f.answer = func(context.Context, datasource.Query) (datasource.Result, error) {
			if len(f.queries) > 2 {
				return none, errors.New("refused")
			}
			return up, nil
		}
		runGroup(t, rules.Group{Name: "g", Rules: []rules.Rule{{Record: "r", Expr: "first"}, {Alert: "A", Expr: "second"}}},
			evaluation.Options{Writer: storage, Delay: 30 * time.Second}, f, 2*time.Minute)
		if len(f.queries) != 4 || f.queries[0].Expr != "first" {
			t.Fatalf("queries = %+v", f.queries)
		}
		counts := map[string]int{}
		for _, s := range storage.series {
			counts[s.Labels["__name__"]]++
			if s.Labels["__name__"] == "r" && !s.Samples[0].Time.Equal(f.queries[0].Time) {
				t.Errorf("sample at %s, want the time of the query %s", s.Samples[0].Time, f.queries[0].Time)
			}
		}
		// The alert is still active after the failure, the recorded value is unknown.
		if want := map[string]int{"r": 1, "ALERTS": 2, "ALERTS_FOR_STATE": 2}; !reflect.DeepEqual(counts, want) {
			t.Errorf("series = %v, want %v", counts, want)
		}
	})
}

func TestConfigRemoteWrite(t *testing.T) {
	const metrics, logs = "  - {name: m, type: victoriametrics, url: 'http://m'}\n", "  - {name: l, type: victorialogs, url: 'http://l'}\n"
	const write = "remote_write: [{name: w, url: 'http://m/api/v1/write'}]\n"
	sources := func(list ...string) string { return "datasources:\n" + strings.Join(list, "") }
	other := strings.Replace(metrics, "name: m", "name: n", 1)
	for _, tt := range []struct{ name, text, restore, err string }{
		{"none", sources(metrics), "", ""},
		{"single", write + sources(metrics, logs), "m", ""},
		{"only logs", write + sources(logs), "", ""},
		{"chosen", write + "restore_from: n\n" + sources(metrics, other), "n", ""},
		{"ambiguous", write + sources(metrics, other), "", "restore_from is required, to choose where the state of the alerts is read: m, n"},
		{"unknown", write + "restore_from: x\n" + sources(metrics), "", `no data source named "x" holds metrics`},
		{"logs", write + "restore_from: l\n" + sources(metrics, logs), "", `no data source named "l" holds metrics`},
		{"useless", "restore_from: m\n" + sources(metrics), "", "restore_from requires remote_write"},
		{"no path", "remote_write: [{name: w, url: 'http://m/'}]\n" + sources(metrics), "", "must have the path of the remote write API"},
		{"twice", "remote_write: [{name: w, url: 'http://m/w'}, {name: w, url: 'http://m/w'}]\n" + sources(metrics), "", `remote write "w" is defined twice`},
	} {
		c, err := config.Parse("c.yml", []byte(tt.text))
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%s: error = %v, want %q", tt.name, err, tt.err)
			}
			continue
		}
		if err != nil || c.RestoreFrom != tt.restore {
			t.Errorf("%s: %+v, %v, want %q", tt.name, c, err, tt.restore)
		}
	}

	c, err := config.Parse("c.yml", []byte(write+sources(logs)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	files := []rules.File{{Groups: []rules.Group{{Name: "g", Datasource: "l", Rules: []rules.Rule{{Record: "r"}}}}}}
	if engine, err := evaluation.New(c, files, slog.New(slog.NewTextHandler(&out, nil))); err != nil || len(engine.Groups()) != 1 || !strings.Contains(out.String(), "cannot be restored") {
		t.Errorf("engine = %+v, %v, logs = %s", engine, err, &out)
	}
	c.RemoteWrite[0].TLS.CAFile = "/does/not/exist"
	if _, err := evaluation.New(c, files, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), `remote write "w"`) {
		t.Errorf("error = %v for a missing CA", err)
	}
}

func TestCLIRecording(t *testing.T) {
	storage := newStorage(t)
	address := answer(t, 200, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"host":"a"},"value":[1,"3"]}]}}`)
	dir := t.TempDir()
	const source = "datasources: [{name: a, type: prometheus, url: '%s'}]\nevaluation_interval: 50ms\n"
	without := writeRules(t, dir, "without.yml", fmt.Sprintf(source, address))
	with := writeRules(t, dir, "with.yml", fmt.Sprintf(source, address)+"remote_write: [{name: w, url: '"+storage.URL+"/api/v1/write'}]\n")
	file := writeRules(t, dir, "r.yml", inRule("record: 'a:b'", "expr: up"))

	var stderr bytes.Buffer
	if code := runCLI(context.Background(), &stderr, "check", "--config", without, file); code != 1 || !strings.Contains(stderr.String(), "r.yml: recording rules require remote_write") {
		t.Errorf("exit code = %d, %s", code, &stderr)
	}
	if code := runCLI(context.Background(), io.Discard, "check", "--config", with, file); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if code := runCLI(ctx, io.Discard, "run", "--listen", "", "--config", with, file); code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if storage.count() == 0 || !strings.HasPrefix(storage.all()[0][0], "a:b{host=a} 3@") {
		t.Errorf("requests = %q", storage.all())
	}
}

func TestEngineRestore(t *testing.T) {
	started := time.Now().Add(-10 * time.Minute).Unix()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metric, value := `{"host":"a"}`, int64(1)
		if strings.Contains(r.FormValue("query"), "ALERTS_FOR_STATE") {
			metric, value = `{"host":"a","alertname":"A","alertgroup":"g"}`, started
		}
		_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":%s,"value":[1,"%d"]}]}}`, metric, value)
	}))
	defer server.Close()
	c, err := config.Parse("c.yml", []byte("datasources: [{name: a, type: prometheus, url: '"+server.URL+"'}]\nremote_write: [{name: w, url: '"+server.URL+"/w'}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	files := []rules.File{{Groups: []rules.Group{{Name: "g", Datasource: "a", Rules: []rules.Rule{{Alert: "A", Expr: "up", For: 5 * time.Minute}}}}}}
	engine, err := evaluation.New(c, files, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	g := engine.Groups()[0]
	g.Eval(context.Background(), time.Now())
	if alerts := g.Rules()[0].Alerts(); len(alerts) != 1 || alerts[0].State != evaluation.Firing || alerts[0].ActiveAt.Unix() != started {
		t.Errorf("alerts = %+v, want one firing since %d", alerts, started)
	}
}

// Rules with the same name, in groups with the same name, share their previous state: a rule
// only ends the alerts that belong to none of them.
func TestAlertRestoreSharedName(t *testing.T) {
	c, err := config.Parse("c.yml", []byte(inSource()+"remote_write: [{name: w, url: 'http://127.0.0.1:1/api/v1/write'}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	rule := func(severity string, wait time.Duration) rules.Rule {
		return rules.Rule{Alert: "A", Expr: "x", For: wait, Labels: labels{"severity": severity}}
	}
	group := func(list ...rules.Rule) rules.Group { return rules.Group{Name: "g", Datasource: "a", Rules: list} }
	const wait = 10 * time.Minute
	for name, files := range map[string][]rules.File{
		"same group":  {{Path: "a", Groups: []rules.Group{group(rule("warning", wait), rule("critical", wait), rule("info", 0))}}},
		"other files": {{Path: "a", Groups: []rules.Group{group(rule("warning", wait))}}, {Path: "b", Groups: []rules.Group{group(rule("critical", wait), rule("info", 0))}}},
	} {
		t.Run(name, func(t *testing.T) {
			engine, err := evaluation.New(c, files, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			var list []*evaluation.AlertingRule
			for _, g := range engine.Groups() {
				list = append(list, g.Rules()...)
			}
			start := evalTime.Add(-time.Hour).Truncate(time.Second)
			var previous []datasource.Sample
			for _, severity := range []string{"warning", "critical", "info", "gone"} {
				previous = append(previous, sample(float64(start.Unix()), labels{"__name__": "ALERTS_FOR_STATE", "alertname": "A", "alertgroup": "g", "severity": severity}))
			}
			var ended []string
			evaluate := func(r *evaluation.AlertingRule, at time.Time, result datasource.Result) {
				t.Helper()
				if r.NeedsRestore() {
					r.Restore(previous)
				}
				if _, err := evalRule(r, at, result); err != nil {
					t.Fatal(err)
				}
				for _, text := range describeAll(r.Series(at)) {
					if strings.HasPrefix(text, "ALERTS_FOR_STATE") && strings.Contains(text, " 0@") {
						ended = append(ended, text)
					}
				}
			}
			one := result(sample(1, nil))
			evaluate(list[0], evalTime, one)
			evaluate(list[1], evalTime, datasource.Result{Partial: true}) // It is not known yet.
			evaluate(list[2], evalTime, one)
			if len(ended) != 0 {
				t.Errorf("ended = %q before the alerts of all the rules are known", ended)
			}
			evaluate(list[1], evalTime.Add(time.Minute), one)
			for _, r := range list {
				evaluate(r, evalTime.Add(2*time.Minute), one)
			}
			if want := []string{"ALERTS_FOR_STATE{alertgroup=g,alertname=A,severity=gone} 0@60000 stale@60001"}; !reflect.DeepEqual(ended, want) {
				t.Errorf("ended = %q, want %q", ended, want)
			}
			for _, r := range list[:2] {
				if a := r.Alerts()[0]; a.State != evaluation.Firing || !a.ActiveAt.Equal(start) {
					t.Errorf("alert = %+v, want it to fire since %s", a, start)
				}
			}
		})
	}
}

func BenchmarkRemoteWriteFullQueue(b *testing.B) {
	w := newWriter(b, slog.New(slog.DiscardHandler), "http://localhost/w")
	one := series("m", 1)
	many := make([]remotewrite.Series, 200_000)
	for i := range many {
		many[i] = one
	}
	w.Write(many...)
	b.ReportAllocs()
	for b.Loop() {
		w.Write(one)
	}
	if got := w.Status()[0]; got.Pending != len(many) || got.Dropped != uint64(b.N) {
		b.Fatalf("queue after %d writes: %+v", b.N, got)
	}
}

// Two instances with their own external_labels share a storage (docs/rules.html says that they can). Both
// restart, one after the other: the first one must not end the alerts of the second one.
func TestRestoreOtherInstance(t *testing.T) {
	storage := &memory{}
	began := evalTime.Add(-8 * time.Minute).Truncate(time.Second)
	for _, replica := range []string{"a", "b"} { // What the previous runs wrote.
		storage.Write(remotewrite.Series{
			Labels:  labels{"__name__": "ALERTS_FOR_STATE", "alertname": "A", "alertgroup": "g", "host": "h", "replica": replica},
			Samples: []remotewrite.Sample{{Time: evalTime.Add(-time.Minute), Value: float64(began.Unix())}},
		})
	}
	// As last_over_time: the last value of each series, without the stale markers.
	state := &fakeQuerier{answer: func(context.Context, datasource.Query) (datasource.Result, error) {
		storage.mu.Lock()
		defer storage.mu.Unlock()
		last, times := map[string]datasource.Sample{}, map[string]time.Time{}
		for _, s := range storage.series {
			if s.Labels["__name__"] != "ALERTS_FOR_STATE" {
				continue
			}
			key := s.Labels["replica"] + "/" + s.Labels["host"]
			for _, one := range s.Samples {
				if !math.IsNaN(one.Value) && !one.Time.Before(times[key]) {
					last[key], times[key] = sample(one.Value, s.Labels), one.Time
				}
			}
		}
		var all []datasource.Sample
		for _, one := range last {
			all = append(all, one)
		}
		return result(all...), nil
	}}
	start := func(replica string) *evaluation.Group {
		g, err := evaluation.NewGroup("f", rules.Group{Name: "g", Rules: []rules.Rule{{Alert: "A", Expr: "x", For: 10 * time.Minute}}},
			evaluation.Options{Interval: time.Minute, Writer: storage, Restorer: state, External: template.External{Labels: labels{"replica": replica}}},
			&fakeQuerier{answer: func(context.Context, datasource.Query) (datasource.Result, error) {
				return result(sample(1, labels{"host": "h"})), nil
			}},
			slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	for i, replica := range []string{"a", "b"} {
		g := start(replica)
		g.Eval(context.Background(), evalTime.Add(time.Duration(i)*30*time.Second))
		if at := g.Rules()[0].Alerts()[0].ActiveAt; !at.Equal(began) {
			t.Errorf("replica %s: the alert is active since %s, want %s", replica, at, began)
		}
	}
}
