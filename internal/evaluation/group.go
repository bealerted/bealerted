package evaluation

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/query"
	"github.com/bealerted/bealerted/internal/remotewrite"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// maxStartDelay limits how long a group with a long interval waits before its
// first evaluation.
const maxStartDelay = 5 * time.Minute

// Notifier sends alerts without waiting. *notify.Manager implements it.
type Notifier interface {
	Send(alerts ...notify.Alert)
}

// Writer stores series without waiting. *remotewrite.Writer implements it.
type Writer interface {
	Write(series ...remotewrite.Series)
}

// Options are the settings of the program for a group. The interval, the delay
// and the alignment are only options.
type Options struct {
	Interval time.Duration
	// Delay is how far in the past the expressions are evaluated.
	Delay time.Duration
	// Align rounds the query time down to a multiple of the interval.
	Align bool
	// External describes this instance to the templates.
	External template.External
	// Account limits the texts of the rules. It may be nil.
	Account *template.Account
	// Notifier receives the alerts. Nil if they are not sent.
	Notifier Notifier
	// ResendDelay is how often an alert that does not change is sent again. It is
	// required with a notifier.
	ResendDelay time.Duration
	// Writer receives the series of the recording rules and the state of the
	// alerts. Without it, recording rules are not evaluated.
	Writer Writer
	// Restorer reads the state of the alerts of a previous run, in PromQL. Nil if
	// it is not possible.
	Restorer Querier
	// MissingData is the language of the expressions if the rules without data are looked for.
	MissingData query.Language
	// DataQuerier is only used for that. Nil means the one of the rules.
	DataQuerier Querier
}

// Group evaluates the rules of a group.
type Group struct {
	file     string
	config   rules.Group
	interval time.Duration
	delay    time.Duration
	align    bool
	querier  Querier
	notifier Notifier
	resend   time.Duration
	// maxResponse limits the answers to the queries of the rules. Zero means the default.
	maxResponse int64
	log         *slog.Logger
	writer      Writer
	restorer    Querier
	// entries has the rules in the order of the file, rules the alerting ones.
	entries []*entry
	rules   []*AlertingRule
	sending sync.Mutex
	// data is nil if the data of the rules is not checked.
	data *dataCheck
	// at is the time of the next evaluation, or of the current one. Only Run uses
	// it.
	at time.Time

	mu     sync.Mutex
	status counters
}

// entry is a rule: either alerting or recording is set.
type entry struct {
	config    rules.Rule
	alerting  *AlertingRule
	recording *RecordingRule
	// evaluated is the time of the last complete evaluation.
	evaluated time.Time
	// needs is what the expression cannot work without. It is empty if it is not checked.
	needs []query.Need

	mu     sync.Mutex
	status counters
	// missing has the selectors of the needs that no longer find anything.
	missing []string
}

// counters describe the evaluations of a group or a rule.
type counters struct {
	Evaluations uint64
	// Missed is only used for groups, the next fields for rules.
	Missed    uint64
	Failures  uint64
	Samples   int
	LastError string
	// LastEvaluation is zero before the first one.
	LastEvaluation time.Time
	Duration       time.Duration
}

// NewGroup returns a group that is not started.
// It fails if a template is invalid.
func NewGroup(file string, config rules.Group, options Options, querier Querier, log *slog.Logger) (*Group, error) {
	g := &Group{
		file:     file,
		config:   config,
		interval: config.Interval,
		delay:    options.Delay,
		align:    options.Align,
		querier:  querier,
		notifier: options.Notifier,
		resend:   options.ResendDelay,
		writer:   options.Writer,
		restorer: options.Restorer,
		log:      log.With("group", config.Name),
	}
	if g.interval == 0 {
		g.interval = options.Interval
	}
	if options.Account != nil {
		g.maxResponse = ownedResponse
	}
	if config.EvalDelay != nil {
		g.delay = *config.EvalDelay
	}
	if config.EvalAlignment != nil {
		g.align = *config.EvalAlignment
	}
	if config.EvalOffset != nil {
		// The evaluation time is chosen by the user: do not change it.
		g.delay, g.align = 0, false
	}
	if options.MissingData != "" {
		g.data = &dataCheck{language: options.MissingData, querier: options.DataQuerier}
		if g.data.querier == nil {
			g.data.querier = querier
		}
	}
	for _, rule := range config.Rules {
		if rule.Record != "" {
			if g.writer != nil {
				g.entries = append(g.entries, &entry{config: rule, recording: NewRecordingRule(&config, rule), needs: g.needs(&rule)})
			}
			continue
		}
		alerting, err := NewAlertingRule(&config, rule, options.External)
		if err != nil {
			return nil, fmt.Errorf("%s: group %q: %w", file, config.Name, err)
		}
		alerting.account = options.Account
		if g.writer != nil && g.restorer != nil {
			alerting.EnableRestore()
		}
		g.rules = append(g.rules, alerting)
		g.entries = append(g.entries, &entry{config: rule, alerting: alerting, needs: g.needs(&rule)})
	}
	joinFamilies([]*Group{g})
	return g, nil
}

// Rules returns the alerting rules of the group.
func (g *Group) Rules() []*AlertingRule { return g.rules }

// Run evaluates the group at each interval until the context is done.
func (g *Group) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	if g.notifier != nil {
		wg.Go(func() { g.resendAlerts(ctx) })
	}
	if g.data != nil {
		wg.Go(func() { g.watchData(ctx) })
	}
	if g.at.IsZero() {
		g.at = g.next(time.Now())
	}
	g.log.Debug("group started", "interval", g.interval, "first_evaluation", g.at)
	for {
		if now := time.Now(); g.at.Sub(now) > g.interval {
			// The clock of the system went back.
			g.at = g.next(now)
		}
		timer := time.NewTimer(time.Until(g.at))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if time.Until(g.at) > time.Second {
			continue // The clock went back during the wait: the data of this time does not exist yet.
		}
		g.Eval(ctx, g.at)
		if ctx.Err() != nil {
			// It may be incomplete: after a reload, it starts again.
			return
		}

		now := time.Now()
		next := g.at.Add(g.interval)
		if missed := now.Sub(next) / g.interval; missed > 0 {
			// Only the most recent evaluation is useful.
			g.log.Warn("evaluations missed, the group takes longer than its interval", "missed", int64(missed), "interval", g.interval)
			next = next.Add(missed * g.interval)
			g.mu.Lock()
			g.status.Missed += uint64(missed) //nolint:gosec // It is positive.
			g.mu.Unlock()
		}
		g.at = next
	}
}

// next returns the first evaluation time that is not before t. Without
// eval_offset, groups are spread over the interval to avoid querying the data
// source for all of them at the same time.
func (g *Group) next(t time.Time) time.Time {
	t = t.Round(0) // Use the wall clock only.
	period := g.interval
	var offset time.Duration
	if g.config.EvalOffset != nil {
		offset = *g.config.EvalOffset % period
		if offset < 0 {
			offset += period
		}
	} else {
		period = min(period, maxStartDelay)
		h := fnv.New64a()
		_, _ = h.Write([]byte(g.file + "\x00" + g.config.Name))
		offset = time.Duration(h.Sum64() % uint64(period)) //nolint:gosec // Both are positive.
	}
	at := t.Truncate(period).Add(offset)
	if at.Before(t) {
		at = at.Add(period)
	}
	return at
}

// Eval evaluates the rules once.
func (g *Group) Eval(ctx context.Context, at time.Time) {
	start := time.Now()
	var wg sync.WaitGroup
	slots := make(chan struct{}, max(g.config.Concurrency, 1))
	for _, rule := range g.entries {
		if rule.evaluated.Equal(at) {
			continue // Before a reload that interrupted the group: a series has one value at a time.
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			g.evalRule(ctx, rule, at)
		})
	}
	wg.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.status.Evaluations++
	g.status.LastEvaluation, g.status.Duration = start, time.Since(start)
}

// resendAlerts sends again the alerts that do not change. It does not depend on
// the evaluations: if they fail or are slow, Alertmanager must not consider that
// the alerts are resolved.
func (g *Group) resendAlerts(ctx context.Context) {
	ticker := time.NewTicker(g.resend / 4)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, rule := range g.rules {
				g.send(rule)
			}
		}
	}
}

func (g *Group) send(rule *AlertingRule) {
	if g.notifier == nil {
		return
	}
	// Otherwise an older state could be sent after a newer one.
	g.sending.Lock()
	defer g.sending.Unlock()
	// Same validity as Prometheus. It also covers a restart of the program.
	alerts := rule.Due(time.Now().Round(0), g.resend, 4*max(g.interval, g.resend))
	for i := range alerts {
		alerts[i].Headers = g.config.NotifierHeaders
	}
	g.notifier.Send(alerts...)
}

func (g *Group) evalRule(ctx context.Context, rule *entry, at time.Time) {
	log := g.log.With("rule", rule.config.Name())
	queryTime := g.queryTime(at)
	query := func(ctx context.Context, expr string) (datasource.Result, error) {
		return g.querier.Query(ctx, datasource.Query{
			Expr:     expr,
			Time:     queryTime,
			Interval: g.interval,
			Headers:  g.config.Headers,
			Params:   url.Values(g.config.Params),

			MaxResponse: g.maxResponse,
		})
	}
	start := time.Now()
	result, err := query(ctx, rule.config.Expr)
	if err == nil {
		for _, warning := range result.Warnings {
			log.Warn("warning from the data source", "warning", warning)
		}
		if result.Partial {
			log.Warn("partial result, what is missing from it is unchanged")
		}
		if rule.recording != nil {
			err = g.record(rule.recording, queryTime, result)
		} else {
			err = g.alert(ctx, rule.alerting, at, result, query, log)
		}
	}
	if err != nil && ctx.Err() != nil && errors.Is(err, context.Canceled) {
		return
	}
	if rule.alerting != nil && g.writer != nil {
		// Even after a failure, as the alerts are still active.
		g.writer.Write(rule.alerting.Series(queryTime)...)
	}
	rule.evaluated = at
	rule.done(start, len(result.Samples), err)
	if err != nil {
		log.Error("evaluation failed, nothing is changed", "error", err)
		return
	}
	debug := g.config.Debug
	if rule.config.Debug != nil {
		debug = *rule.config.Debug
	}
	if debug {
		log.Info("rule evaluated", "series", len(result.Samples), "query_time", queryTime, "duration", time.Since(start))
	}
}

func (e *entry) done(start time.Time, samples int, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status.Evaluations++
	e.status.LastEvaluation, e.status.Duration = start, time.Since(start)
	e.status.Samples, e.status.LastError = samples, ""
	if err != nil {
		e.status.Failures++
		e.status.LastError = err.Error()
	}
}

func (g *Group) record(rule *RecordingRule, at time.Time, result datasource.Result) error {
	series, err := rule.Eval(at, result)
	if err == nil {
		g.writer.Write(series...)
	}
	return err
}

type queryFunc func(ctx context.Context, expr string) (datasource.Result, error)

func (g *Group) alert(ctx context.Context, rule *AlertingRule, at time.Time, result datasource.Result, query queryFunc, log *slog.Logger) error {
	if rule.NeedsRestore() {
		g.restore(ctx, rule, at, log)
	}
	// Many alerts with slow queries must not block the group forever.
	templateCtx, cancel := context.WithTimeout(ctx, g.interval)
	defer cancel()
	answers := &answers{query: query, account: rule.account, known: map[string]answer{}}
	defer answers.close()
	outcome, err := rule.Eval(templateCtx, at, result, answers.get)
	if err != nil {
		return err
	}
	if count := len(outcome.TemplateErrors); count > 0 {
		// The same error is likely to happen for every alert.
		log.Error("template failed, its error replaces the text", "count", count, "first_error", outcome.TemplateErrors[0])
	}
	g.send(rule)
	for _, change := range outcome.Changes {
		message := "alert " + string(change.To)
		if change.To == "" {
			message = "pending alert ended before firing"
		}
		log.Info(message, "labels", change.Alert.Labels, "annotations", change.Alert.Annotations, "value", change.Alert.Value, "active_at", change.Alert.ActiveAt)
	}
	return nil
}

// restore reads the state of a previous run. After a failure, the rule is evaluated
// without it and the next evaluation tries again.
func (g *Group) restore(ctx context.Context, rule *AlertingRule, at time.Time, log *slog.Logger) {
	previous, err := g.restorer.Query(ctx, datasource.Query{Expr: rule.restoreQuery(), Time: at, Interval: g.interval})
	if err == nil && previous.Partial {
		err = errors.New("the result is partial")
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Error("the previous state of the alerts is not restored yet", "error", err)
		}
		return
	}
	rule.Restore(previous.Samples)
}

// ownedResponse is the largest answer, in bytes, to a query of a rule whose author is not trusted.
const ownedResponse = 32 << 20

// maxAnswers limits the memory of the answers that the templates of a rule use in one evaluation.
const maxAnswers = 50 << 20

var errAnswers = fmt.Errorf("the queries of the templates of this rule give too much, %d MB at most", maxAnswers>>20)

// answers are those of the templates of a rule during one evaluation. Alerts often need the same query: it is
// only sent once.
type answers struct {
	query queryFunc
	// account is the one of the rule, and may be nil. It counts size until the end of the evaluation.
	account *template.Account
	size    int
	known   map[string]answer
}

type answer struct {
	samples []datasource.Sample
	err     error
}

func (all *answers) get(ctx context.Context, expr string) ([]datasource.Sample, error) {
	if a, ok := all.known[expr]; ok {
		return a.samples, a.err
	}
	if all.size > maxAnswers {
		return nil, errAnswers
	}
	result, err := all.query(ctx, expr)
	if err == nil && result.Partial {
		err = errors.New("the result is partial")
	}
	size := template.KeptText + len(expr)
	if err == nil {
		for _, sample := range result.Samples {
			size += template.KeptText + template.LabelsSize(sample.Labels)
		}
	}
	all.size += size
	if full := all.account.Keep(size); err == nil {
		err = full
	}
	if err == nil && all.size > maxAnswers {
		err = errAnswers
	}
	a := answer{err: err}
	if err == nil {
		a.samples = result.Samples
	}
	all.known[expr] = a
	return a.samples, a.err
}

func (all *answers) close() { all.account.Release(all.size) }
