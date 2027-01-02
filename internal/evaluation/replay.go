package evaluation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
)

const (
	// replayAttempts limits the attempts of each request of a replay.
	replayAttempts = 5
	// maxPush limits the samples of a request to the storage.
	maxPush = 10_000
	// progressInterval is how often a long rule tells where it is.
	progressInterval = 10 * time.Second
)

// ReplayOptions tells what to replay.
type ReplayOptions struct {
	// From and To limit the evaluation times, included.
	From, To time.Time
	// MaxPoints is the number of evaluations of a query.
	MaxPoints int
	// RulesDelay is the wait after each rule, until the storage shows its series to the
	// next rules.
	RulesDelay time.Duration
	// RetryWait is the wait before the second attempt of a request. It doubles after each
	// one.
	RetryWait time.Duration
}

// Replay evaluates the rules in the past, one after the other, and writes the series that
// Run would have written: those of the recording rules and the states of the alerts. It
// sends no alert.
//
// It stops at the first request that fails after several attempts.
func Replay(ctx context.Context, c *config.Config, files []rules.File, options ReplayOptions, log *slog.Logger) error {
	if len(c.RemoteWrite) == 0 {
		return errors.New("a replay needs remote_write in the configuration, to write its results")
	}
	if !options.From.Before(options.To) {
		return errors.New("the start of the replay must be before its end")
	}
	// The state starts empty: the one of the storage may be more recent.
	past := *c
	past.RestoreFrom = ""
	// The warnings of New are about Run.
	e, err := New(&past, files, slog.New(slog.DiscardHandler))
	if err != nil {
		return err
	}
	var finders sync.WaitGroup
	defer finders.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	for _, s := range e.sources {
		finders.Go(func() { s.client.Run(ctx) })
	}
	failures := 0
	for i, group := range e.groups {
		r := &replay{ReplayOptions: options, group: group, writer: e.writer, log: log.With("group", group.config.Name)}
		for j, rule := range group.entries {
			count, err := r.rule(ctx, rule)
			if err != nil {
				return fmt.Errorf("group %q: rule %q: %w", group.config.Name, rule.config.Name(), err)
			}
			failures += count
			if i < len(e.groups)-1 || j < len(group.entries)-1 {
				if err := sleep(ctx, options.RulesDelay); err != nil {
					return err
				}
			}
		}
	}
	if failures > 0 {
		return fmt.Errorf("%d evaluations failed, their results are missing", failures)
	}
	return nil
}

// replay replays the rules of a group.
type replay struct {
	ReplayOptions
	group  *Group
	writer *remotewrite.Writer
	log    *slog.Logger
}

// rule replays a rule. It returns the number of evaluations that failed because of the
// rule itself, such as those over its limit.
func (r *replay) rule(ctx context.Context, rule *entry) (int, error) {
	g := r.group
	log := r.log.With("rule", rule.config.Name())
	if rule.alerting != nil {
		// Nobody reads them, and they may have queries.
		rule.alerting.annotations = nil
	}
	// Same times as Run with an aligned group, and never more recent.
	end := r.To
	if last := time.Now().Add(-g.delay); last.Before(end) {
		end = last
	}
	at := r.From.UTC().Truncate(g.interval)
	if g.config.EvalOffset != nil {
		at = at.Add(*g.config.EvalOffset % g.interval)
	}
	for at.Before(r.From) {
		at = at.Add(g.interval)
	}
	if at.After(end) {
		log.Warn("no evaluation in this period, it is shorter than the interval of the group", "interval", g.interval)
		return 0, nil
	}
	var (
		started, told      = time.Now(), time.Now()
		problems           problems
		samples, evaluated int
	)
	for !at.After(end) {
		count := min(r.MaxPoints, int(end.Sub(at)/g.interval)+1)
		series, err := r.period(ctx, rule, at, count, &problems)
		if err != nil {
			return 0, err
		}
		for _, s := range series {
			samples += len(s.Samples)
		}
		if err := r.push(ctx, series, log); err != nil {
			return 0, err
		}
		evaluated += count
		at = at.Add(time.Duration(count) * g.interval)
		if time.Since(told) >= progressInterval && !at.After(end) {
			told = time.Now()
			log.Info("replaying", "until", at, "samples", samples)
		}
	}
	if problems.evaluations > 0 {
		log.Error("evaluations failed, their results are missing", "count", problems.evaluations, "first_error", problems.first, "first_time", problems.firstAt)
	}
	if problems.templates > 0 {
		log.Error("template failed, its error replaces the text", "count", problems.templates, "first_error", problems.firstTemplate)
	}
	log.Info("rule replayed", "evaluations", evaluated, "samples", samples, "duration", time.Since(started).Round(time.Millisecond))
	return problems.evaluations, nil
}

// problems are those that do not stop a replay, because Run would have them too.
type problems struct {
	evaluations, templates int
	first, firstTemplate   error
	firstAt                time.Time
}

// period evaluates a rule at several times and returns the series to write.
func (r *replay) period(ctx context.Context, rule *entry, start time.Time, count int, problems *problems) ([]remotewrite.Series, error) {
	g := r.group
	query := datasource.Query{
		Expr: rule.config.Expr, Time: start, Interval: g.interval,
		Headers: g.config.Headers, Params: url.Values(g.config.Params),
	}
	source, ok := g.querier.(*source)
	if !ok {
		return nil, errors.New("the data source cannot be replayed")
	}
	var results []datasource.Result
	err := r.retry(ctx, func() (bool, error) {
		var err error
		results, err = source.client.QueryRange(ctx, query, count)
		if err != nil {
			return true, err
		}
		return true, checkComplete(results...)
	})
	if err != nil {
		return nil, err
	}
	var all merged
	for i, result := range results {
		at := start.Add(time.Duration(i) * g.interval)
		if rule.recording != nil {
			series, err := rule.recording.Eval(at, result)
			problems.add(err, at)
			all.add(series)
			continue
		}
		// A label with an error would be another alert.
		var failure error
		answers := &answers{known: map[string]answer{}, query: func(ctx context.Context, expr string) (datasource.Result, error) {
			q := query
			q.Expr, q.Time = expr, at
			var answer datasource.Result
			err := r.retry(ctx, func() (bool, error) {
				var err error
				answer, err = source.client.Query(ctx, q)
				if err != nil {
					return true, err
				}
				return true, checkComplete(answer)
			})
			if err != nil {
				failure = err
			}
			return answer, err
		}}
		outcome, err := rule.alerting.Eval(ctx, at, result, answers.get)
		if failure != nil {
			return nil, failure
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		problems.add(err, at)
		if count := len(outcome.TemplateErrors); count > 0 {
			if problems.templates == 0 {
				problems.firstTemplate = outcome.TemplateErrors[0]
			}
			problems.templates += count
		}
		all.add(rule.alerting.Series(at))
	}
	return all.series, nil
}

func (p *problems) add(err error, at time.Time) {
	if err == nil {
		return
	}
	if p.evaluations == 0 {
		p.first, p.firstAt = err, at
	}
	p.evaluations++
}

func checkComplete(results ...datasource.Result) error {
	for _, result := range results {
		if result.Partial {
			return errors.New("the result is partial")
		}
	}
	return nil
}

// push writes series in requests of a reasonable size.
func (r *replay) push(ctx context.Context, series []remotewrite.Series, log *slog.Logger) error {
	for len(series) > 0 {
		var batch []remotewrite.Series
		samples := 0
		if len(series[0].Samples) > maxPush {
			// A single series can exceed the limit when --max-points is large.
			first := series[0]
			first.Samples = first.Samples[:maxPush]
			batch, samples = []remotewrite.Series{first}, maxPush
			series[0].Samples = series[0].Samples[maxPush:]
		} else {
			count := 0
			for count < len(series) && samples+len(series[count].Samples) <= maxPush {
				samples += len(series[count].Samples)
				count++
			}
			batch, series = series[:count], series[count:]
		}
		err := r.retry(ctx, func() (bool, error) {
			err := r.writer.Push(ctx, batch)
			return remotewrite.IsTemporary(err), err
		})
		if err != nil {
			return err
		}
		log.Debug("samples written", "samples", samples)
	}
	return nil
}

// retry calls a function until it succeeds, or tells that another try is useless.
func (r *replay) retry(ctx context.Context, f func() (bool, error)) error {
	wait := r.RetryWait
	for attempt := 1; ; attempt++ {
		again, err := f()
		if err == nil || !again || attempt == replayAttempts || ctx.Err() != nil {
			return err
		}
		r.log.Warn("request failed, it will be sent again", "error", err, "retry_in", wait)
		if err := sleep(ctx, wait); err != nil {
			return err
		}
		wait *= 2
	}
}

func sleep(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// merged groups the samples of the same series.
type merged struct {
	series []remotewrite.Series
	index  map[string]int
}

func (m *merged) add(list []remotewrite.Series) {
	if m.index == nil {
		m.index = map[string]int{}
	}
	for _, s := range list {
		key := labelsKey(s.Labels)
		i, ok := m.index[key]
		if !ok {
			i = len(m.series)
			m.index[key] = i
			m.series = append(m.series, remotewrite.Series{Labels: s.Labels})
		}
		m.series[i].Samples = append(m.series[i].Samples, s.Samples...)
	}
}
