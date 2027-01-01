package measure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// graphPart is how many times are asked together: what was read before a failure remains.
	graphPart = 15
	// settled is how old a time must be before it is in a line: a data source does not have at once all that it
	// receives, and a time is only read once.
	settled = 30 * time.Second
	// timeout limits how long an old number can stay while the next one is awaited, whatever the timeout
	// of the data source.
	timeout = 30 * time.Second
	// askAgain is the default of Reader.AskAgain.
	askAgain = 10 * time.Minute
)

// The states of a measure. Only the first one has a number.
const (
	Up      = "up"
	Waiting = "waiting"
	Empty   = "empty"
	Several = "several"
	Partial = "partial"
	Down    = "down"
)

// Reading is what is known of a measure.
type Reading struct {
	State string
	// Since is when the data source stopped to answer.
	Since time.Time
	// Number is nil unless the last answer has it: an old one is never here.
	Number *float64
	// Points are at regular times, from First to Last. One is nil when nothing is known. Without a graph,
	// there is none.
	Points      []*float64
	First, Last time.Time
}

// reading is a measure and what is known of it. The lock of the reader protects what changes.
type reading struct {
	Measure
	source   datasource.Config
	state    string
	number   float64
	failedAt time.Time
	// points are by number of steps since 1970.
	points map[int64]point
	// graphFailed tells that the log has the failure.
	graphFailed bool
}

// point is what the data source told about a time of the past.
type point struct {
	// number is nil without a value.
	number *float64
	readAt time.Time
}

// Reader reads measures again and again.
type Reader struct {
	// AskAgain is how long a time of the past without a value stays so: data can come late, such as after an
	// outage. One that has a value is never asked again.
	AskAgain time.Duration

	log *slog.Logger
	// what is the word of the program for a measure, in the logs.
	what string
	// changed is called soon after a change, once for several of them.
	changed func()
	// graphs has a place for each one that is read at the same time: it can take many queries.
	graphs chan struct{}

	loops sync.WaitGroup
	stop  context.CancelFunc

	mu      sync.Mutex
	all     map[string]*reading
	pending bool
}

// NewReader returns a reader, which reads nothing before its first update.
func NewReader(log *slog.Logger, what string, changed func()) *Reader {
	return &Reader{AskAgain: askAgain, log: log, what: what, changed: changed, graphs: make(chan struct{}, 2)}
}

// clients returns those of the data sources, by name.
func clients(sources []datasource.Config) (map[string]*datasource.Client, error) {
	all := map[string]*datasource.Client{}
	var errs []error
	for _, d := range sources {
		client, err := datasource.New(d, slog.New(slog.DiscardHandler))
		errs = append(errs, err)
		all[d.Name] = client
	}
	return all, errors.Join(errs...)
}

// Update follows these measures until the end of the context. Those that did not change keep what is known.
// A data source that does not answer is asked again after retry.
func (r *Reader) Update(ctx context.Context, sources []datasource.Config, measures []Measure, retry time.Duration) error {
	known, err := clients(sources)
	if err != nil {
		return err
	}
	if r.stop != nil {
		r.stop()
		r.loops.Wait()
	}
	ctx, r.stop = context.WithCancel(ctx)
	r.mu.Lock()
	defer r.mu.Unlock()
	before := r.all
	r.all = map[string]*reading{}
	for _, one := range measures {
		source := sources[slices.IndexFunc(sources, func(d datasource.Config) bool { return d.Name == one.Datasource })]
		m := &reading{Measure: one, source: source, state: Waiting, points: map[int64]point{}}
		if old := before[one.Name]; old != nil && old.Query == one.Query && reflect.DeepEqual(old.source, source) {
			m.state, m.number, m.failedAt = old.state, old.number, old.failedAt
			if old.Graph == one.Graph {
				m.points = old.points
			}
		}
		r.all[one.Name] = m
		r.loops.Go(func() { r.follow(ctx, m, known[one.Datasource], retry) })
	}
	return nil
}

// Wait returns once nothing is read, after the end of the context.
func (r *Reader) Wait() { r.loops.Wait() }

func (r *Reader) follow(ctx context.Context, m *reading, client *datasource.Client, retry time.Duration) {
	for {
		start := time.Now()
		state := r.read(ctx, m, client)
		if ctx.Err() != nil {
			return
		}
		r.tell()
		if m.Graph > 0 && state != Down {
			r.draw(ctx, m, client)
		}
		wait := m.Interval
		if state == Down {
			wait = min(wait, retry)
		}
		select {
		case <-time.After(time.Until(start.Add(wait))):
		case <-ctx.Done():
			return
		}
	}
}

// tell calls changed once for the measures that change together.
func (r *Reader) tell() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending {
		return
	}
	r.pending = true
	time.AfterFunc(100*time.Millisecond, func() {
		r.mu.Lock()
		r.pending = false
		r.mu.Unlock()
		r.changed()
	})
}

// single returns the only number of an answer, or why there is none.
func single(result datasource.Result) (state string, number float64, err error) {
	switch {
	case len(result.Warnings) > 0: // Thanos tells in this way that its answer is partial.
		return Partial, 0, fmt.Errorf("the data source has a warning: %s", result.Warnings[0])
	case result.Partial:
		return Partial, 0, errors.New("the answer of the data source is partial")
	case len(result.Samples) > 1:
		return Several, 0, fmt.Errorf("the query gives %d series, want only one, for example with sum", len(result.Samples))
	case len(result.Samples) == 0:
		return Empty, 0, errors.New("the query gives no series")
	}
	if number = result.Samples[0].Value; math.IsNaN(number) || math.IsInf(number, 0) {
		return Empty, 0, fmt.Errorf("the query gives %v, which is not a number to show", number)
	}
	return Up, number, nil
}

// read asks for the value of now, and returns its state.
func (r *Reader) read(ctx context.Context, m *reading, client *datasource.Client) string {
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result, err := client.Query(limited, datasource.Query{Expr: m.Query, Time: time.Now(), Interval: m.Interval})
	state, number := Down, 0.0
	if err == nil {
		state, number, err = single(result)
	}
	if ctx.Err() != nil {
		return state
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case state == m.state:
	case err != nil:
		r.log.Error("a "+r.what+" cannot be shown", r.what, m.Name, "error", watch.OneLine(err.Error()))
	case m.state != Waiting:
		r.log.Info("a "+r.what+" is shown again", r.what, m.Name)
	}
	if state != Down {
		m.failedAt = time.Time{}
	} else if m.failedAt.IsZero() {
		m.failedAt = time.Now()
	}
	m.state, m.number = state, number
	return state
}

// draw reads the points of the graph that are not known yet, the most recent ones first.
func (r *Reader) draw(ctx context.Context, m *reading, client *datasource.Client) {
	// The value of now cannot wait for all the graph, nor for the ones of the other measures.
	limited, cancel := context.WithTimeout(ctx, min(m.Interval, timeout))
	defer cancel()
	select {
	case r.graphs <- struct{}{}:
		defer func() { <-r.graphs }()
	case <-limited.Done():
		return
	}
	step := m.step()
	for progress := false; ; progress = true {
		r.mu.Lock()
		last := lastPoint(time.Now(), step)
		maps.DeleteFunc(m.points, func(i int64, _ point) bool { return i <= last-graphPoints })
		from, to := missing(m.points, last, time.Now().Add(-r.AskAgain))
		r.mu.Unlock()
		if to < from {
			return
		}
		results, err := client.QueryRange(limited, datasource.Query{
			Expr: m.Query, Time: time.Unix(from*int64(step/time.Second), 0), Step: step, Interval: m.Interval,
		}, int(to-from+1))
		if err == nil && slices.ContainsFunc(results, func(answer datasource.Result) bool { return answer.Partial || len(answer.Warnings) > 0 }) {
			err = errors.New("the answer of the data source is partial")
		}
		if ctx.Err() != nil || err != nil && progress && limited.Err() != nil { // The next time goes on.
			return
		}
		r.mu.Lock()
		if err != nil {
			if !m.graphFailed {
				r.log.Error("the graph of a "+r.what+" is not complete", r.what, m.Name, "error", watch.OneLine(err.Error()))
			}
			m.graphFailed = true
			r.mu.Unlock()
			return
		}
		m.graphFailed = false
		for i, answer := range results {
			read := point{readAt: time.Now()}
			if _, number, err := single(answer); err == nil {
				read.number = &number
			}
			m.points[from+int64(i)] = read
		}
		r.mu.Unlock()
		r.tell()
	}
}

// lastPoint is the most recent time that is in a line.
func lastPoint(now time.Time, step time.Duration) int64 {
	return now.Add(-settled).Unix() / int64(step/time.Second)
}

// missing returns the last times that are not known, which follow each other. The first one is after the last
// one if there is none. What had no value before old may have one now.
func missing(points map[int64]point, last int64, old time.Time) (from, to int64) {
	unknown := func(i int64) bool {
		one, known := points[i]
		return i > last-graphPoints && (!known || one.number == nil && one.readAt.Before(old))
	}
	to = last
	for to > last-graphPoints && !unknown(to) {
		to--
	}
	from = to
	for unknown(from-1) && to-from+1 < graphPart {
		from--
	}
	if !unknown(to) {
		return to + 1, to
	}
	return from, to
}

// Current returns what is known of the measures, by name.
func (r *Reader) Current(now time.Time) map[string]Reading {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := map[string]Reading{}
	for name, m := range r.all {
		one := Reading{State: m.state, Since: m.failedAt}
		if m.state == Up {
			number := m.number
			one.Number = &number
		}
		if m.Graph > 0 {
			seconds := int64(m.step() / time.Second)
			last := lastPoint(now, m.step())
			first := last - graphPoints + 1
			one.First, one.Last = time.Unix(first*seconds, 0).UTC(), time.Unix(last*seconds, 0).UTC()
			for i := first; i <= last; i++ {
				one.Points = append(one.Points, m.points[i].number)
			}
		}
		all[name] = one
	}
	return all
}
