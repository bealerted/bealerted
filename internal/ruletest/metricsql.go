package ruletest

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/VictoriaMetrics/VictoriaMetrics/app/vmselect/netstorage"
	vmprometheus "github.com/VictoriaMetrics/VictoriaMetrics/app/vmselect/prometheus"
	"github.com/VictoriaMetrics/VictoriaMetrics/app/vmselect/promql"
	"github.com/VictoriaMetrics/VictoriaMetrics/app/vmstorage"
	"github.com/VictoriaMetrics/VictoriaMetrics/lib/prompb"
	vmstore "github.com/VictoriaMetrics/VictoriaMetrics/lib/storage"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/remotewrite"
)

// firstVictoria is the first time that VictoriaMetrics can store: it keeps the day before for
// itself.
var firstVictoria = time.Date(1970, 1, 2, 0, 0, 0, 0, time.UTC)

// opened is locked while a VictoriaMetrics runs: its packages only allow one.
var opened sync.Mutex

// victoria evaluates MetricsQL with the storage and the queries of VictoriaMetrics, in a
// temporary directory. The queries go through the same client as those of "bealerted run".
type victoria struct {
	client    *datasource.Client
	directory string
	server    *http.Server
	external  map[string]string
	interval  time.Duration

	// mu protects the rows to write at the next flush, and the first error.
	mu   sync.Mutex
	rows []vmstore.MetricRow
	err  error
}

// settings are set once: a goroutine that VictoriaMetrics never stops reads them. Its packages have no
// other settings than these global ones.
var settings = sync.OnceValue(func() error {
	for name, value := range map[string]string{
		"retentionPeriod": "100y", "loggerLevel": "ERROR", "search.disableCache": "true",
		// The tests are small, and a full disk is an error anyway.
		"storage.minFreeDiskSpaceBytes": "0",
	} {
		if err := flag.Set(name, value); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
	}
	return nil
})

func newVictoria(ctx context.Context, interval time.Duration, external map[string]string) (*victoria, error) {
	opened.Lock()
	v := &victoria{external: external, interval: interval}
	if err := v.open(ctx); err != nil {
		if v.directory != "" {
			_ = os.RemoveAll(v.directory)
		}
		opened.Unlock()
		return nil, fmt.Errorf("cannot start VictoriaMetrics for the tests: %w", err)
	}
	return v, nil
}

func (v *victoria) open(ctx context.Context) error {
	var err error
	if v.directory, err = os.MkdirTemp("", "bealerted-test-rules-"); err != nil {
		return err
	}
	if !flag.Parsed() { // Its packages require it. Those of bealerted are elsewhere.
		if err := flag.CommandLine.Parse(nil); err != nil {
			return err
		}
	}
	if err := settings(); err != nil {
		return err
	}
	if err := flag.Set("storageDataPath", filepath.Join(v.directory, "data")); err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	address := &url.URL{Scheme: "http", Host: listener.Addr().String()}
	v.client, err = datasource.New(datasource.Config{Name: "test", Type: datasource.VictoriaMetrics, Config: httpclient.Config{URL: address, Timeout: time.Minute}}, slog.New(slog.DiscardHandler))
	if err != nil {
		return errors.Join(err, listener.Close())
	}
	vmstorage.Init(4, promql.ResetRollupResultCacheIfNeeded)
	netstorage.InitTmpBlocksDir(filepath.Join(v.directory, "tmp"))
	promql.InitRollupResultCache("")
	v.server = &http.Server{Handler: http.HandlerFunc(v.query), ReadHeaderTimeout: time.Minute}
	go func() { _ = v.server.Serve(listener) }()
	return nil
}

func (*victoria) query(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v1/query" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err := vmprometheus.QueryHandler(nil, time.Now(), w, r); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": err.Error()})
	}
}

func (v *victoria) close() error {
	err := v.server.Close()
	promql.StopRollupResultCache()
	vmstorage.Stop()
	err = errors.Join(err, os.RemoveAll(v.directory))
	opened.Unlock()
	return err
}

func (v *victoria) load(list []inputSeries, start time.Time, interval time.Duration) error {
	last := time.Now().Add(24 * time.Hour)
	for _, one := range list {
		at := start
		for _, value := range one.values {
			switch {
			case value.Omitted:
			case value.Histogram != nil:
				return errors.New("native histograms cannot be used with VictoriaMetrics")
			case at.After(last):
				return errors.New("VictoriaMetrics does not store samples of the future: set an earlier start_timestamp")
			default:
				v.add(one.labels.Map(), at, value.Value)
			}
			at = at.Add(interval)
		}
	}
	v.flush()
	return v.failure()
}

func (v *victoria) add(set map[string]string, at time.Time, value float64) {
	list := make([]prompb.Label, 0, len(set))
	for _, name := range slices.Sorted(maps.Keys(set)) {
		label := prompb.Label{Name: name, Value: set[name]}
		if name == model.MetricNameLabel {
			label.Name = "" // Its name in this storage.
		}
		list = append(list, label)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.rows = append(v.rows, vmstore.MetricRow{MetricNameRaw: vmstore.MarshalMetricNameRaw(nil, list), Timestamp: at.UnixMilli(), Value: value})
}

func (*victoria) until(time.Time) {}

// Write keeps the results of the rules until the end of the group, as a rule cannot read
// at once what the previous one wrote.
func (v *victoria) Write(series ...remotewrite.Series) {
	for _, one := range series {
		set := maps.Clone(v.external)
		if set == nil {
			set = map[string]string{}
		}
		maps.Copy(set, one.Labels)
		for _, s := range one.Samples {
			v.add(set, s.Time, s.Value)
		}
	}
}

func (v *victoria) flush() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.rows) == 0 {
		return
	}
	if err := vmstorage.VMInsertAPI.WriteRows(v.rows); err != nil && v.err == nil {
		v.err = err
	}
	vmstorage.DebugFlush()
	v.rows = nil
}

func (v *victoria) failure() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.err
}

// Query evaluates the expression of a rule.
func (v *victoria) Query(ctx context.Context, q datasource.Query) (datasource.Result, error) {
	if err := v.failure(); err != nil {
		return datasource.Result{}, err
	}
	params := url.Values{}
	maps.Copy(params, q.Params)
	// Without it, the time of a recent query is changed.
	params.Set("nocache", "1")
	q.Params = params
	result, err := v.client.Query(ctx, q)
	if inner := errors.Unwrap(err); inner != nil {
		err = inner // Without the name of the data source, which is not the one of the user.
	}
	return result, err
}

func (v *victoria) samples(ctx context.Context, expr string, at time.Time) ([]sample, error) {
	result, err := v.Query(ctx, datasource.Query{Expr: expr, Time: at, Interval: v.interval})
	list := make([]sample, len(result.Samples))
	for i, s := range result.Samples {
		list[i] = sample{labels: labels.FromMap(s.Labels), value: s.Value}
	}
	return list, err
}
