// Package evaluation evaluates alerting rules at regular intervals and keeps the
// state of their alerts.
package evaluation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/relabel"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// State is the state of an alert.
type State string

// States of an alert. An alert that is neither pending, firing nor resolved does
// not exist.
const (
	Pending  State = "pending"
	Firing   State = "firing"
	Resolved State = "resolved"
)

// resolvedRetention is how long resolved alerts are kept, so that their
// resolution can be sent several times. Same duration as Prometheus and vmalert.
const resolvedRetention = 15 * time.Minute

// Alert is an alert produced by a rule. It is identified by its labels.
type Alert struct {
	Labels map[string]string
	// Annotations are those of the last evaluation that gave this alert.
	Annotations map[string]string
	State       State
	// Value is the last value of the expression.
	Value float64
	// ActiveAt is when the expression started to match.
	ActiveAt time.Time
	// FiredAt is when the alert started to fire. Zero if it has not.
	FiredAt time.Time
	// KeepFiringSince is when the expression stopped to match, for an alert that
	// keeps firing because of keep_firing_for. Zero otherwise.
	KeepFiringSince time.Time
	// ResolvedAt is when the alert was resolved. Zero if it is not.
	ResolvedAt time.Time
	// size is what its texts take, and labelsSize its labels, if the rule has an account.
	size, labelsSize int
}

// Change is a change of state. From is empty for a new alert, To is empty for a
// pending alert that disappeared.
type Change struct {
	Alert    Alert
	From, To State
}

// Querier evaluates expressions. *datasource.Client implements it.
type Querier interface {
	Query(ctx context.Context, q datasource.Query) (datasource.Result, error)
}

// AlertingRule evaluates an alerting rule. It can be used concurrently, but
// evaluations must not overlap.
type AlertingRule struct {
	rule        rules.Rule
	group       string
	groupType   string
	labels      map[string]*template.Template
	annotations map[string]*template.Template
	// account limits the texts of the rules of a namespace, and kept is what the alerts take there. It may
	// be nil.
	account *template.Account
	kept    int
	// keptLabels is the same for their labels.
	keptLabels int
	external   template.External
	limit      int

	// These fields are only used between evaluations and by them.
	toRestore bool
	restored  map[string]restored
	// continued are the alerts that were active at each complete evaluation since the start, while
	// the previous state cannot be read. The others are new problems. It is nil before the first one.
	continued map[string]bool
	// family has the rules whose previous state is the same query.
	family *family
	// fired gives the start of the alerts that fired in a previous run. It is nil after
	// the first evaluation.
	fired FiredFunc
	// written are the labels of the series that are not ended.
	written   map[string]map[string]string
	writtenAt time.Time

	mu     sync.Mutex
	alerts map[string]Alert
	// sent is the last state sent for each alert.
	sent map[string]sending
}

type sending struct {
	at    time.Time
	state State
}

// NewAlertingRule returns a rule of a group, without any alert. It fails if a
// template is invalid.
func NewAlertingRule(group *rules.Group, rule rules.Rule, external template.External) (*AlertingRule, error) {
	r := &AlertingRule{
		rule:        rule,
		group:       group.Name,
		groupType:   cmp.Or(group.Type, rules.TypeMetrics),
		labels:      map[string]*template.Template{},
		annotations: map[string]*template.Template{},
		external:    external,
		alerts:      map[string]Alert{},
		sent:        map[string]sending{},
		written:     map[string]map[string]string{},
	}
	newFamily(r)
	for _, labels := range []map[string]string{group.Labels, rule.Labels} {
		for name, text := range labels {
			parsed, err := group.Templates.ParseLabel(text)
			if err != nil {
				return nil, fmt.Errorf("rule %q: label %q: %w", rule.Alert, name, err)
			}
			r.labels[name] = parsed
		}
	}
	for name, text := range rule.Annotations {
		parsed, err := group.Templates.ParseAnnotation(text)
		if err != nil {
			return nil, fmt.Errorf("rule %q: annotation %q: %w", rule.Alert, name, err)
		}
		r.annotations[name] = parsed
	}
	if group.Limit != nil {
		r.limit = *group.Limit
	}
	return r, nil
}

// Name returns the name of the alert.
func (r *AlertingRule) Name() string { return r.rule.Alert }

// Alerts returns the current alerts, sorted by labels.
func (r *AlertingRule) Alerts() []Alert {
	r.mu.Lock()
	defer r.mu.Unlock()
	alerts := make([]Alert, 0, len(r.alerts))
	for _, key := range slices.Sorted(maps.Keys(r.alerts)) {
		alerts = append(alerts, r.alerts[key])
	}
	return alerts
}

// Outcome is the effect of an evaluation.
type Outcome struct {
	Changes []Change
	// TemplateErrors are the templates that could not be expanded. The label or
	// annotation holds the error instead.
	TemplateErrors []error
}

// Eval updates the alerts with the result of the expression at the given time.
// The query function is the one of the templates.
//
// If it returns an error, the alerts are unchanged: a data source that is not
// available must not resolve alerts. In the same way, a partial result can start
// alerts but not end them.
//
// A query that fails in the template of a label is also an error: with another
// value, the label would give another alert and resolve the current one.
func (r *AlertingRule) Eval(ctx context.Context, at time.Time, result datasource.Result, query template.QueryFunc) (Outcome, error) {
	// Only this function changes the alerts, and it does not run concurrently.
	r.mu.Lock()
	next := maps.Clone(r.alerts)
	r.mu.Unlock()

	var outcome Outcome
	env := template.Env{Query: query, Now: at, External: r.external, Account: r.account}
	ended := r.ended(ctx)
	texts := &texts{rule: r}
	defer func() { texts.close(r.alerts) }()
	maps.DeleteFunc(next, func(_ string, a Alert) bool {
		return r.account != nil && a.State == Resolved && at.Sub(a.ResolvedAt) > resolvedRetention
	})
	for key, alert := range next {
		// The clock was in advance, and went back: these times would hold the alert until they come.
		changed := false
		for _, one := range []*time.Time{&alert.ActiveAt, &alert.FiredAt, &alert.KeepFiringSince, &alert.ResolvedAt} {
			if one.After(at) {
				*one, changed = at, true
			}
		}
		if changed {
			next[key] = alert
		}
	}
	texts.open(next)
	active := make(map[string]Alert, len(result.Samples))
	// Every sample overwrites the same rule labels. The alert and its
	// annotations each get their own labels before the next sample.
	replaced := make(map[string]string, len(r.labels)+2)
	for _, sample := range result.Samples {
		before, labelsBefore := texts.kept, texts.labels
		if err := texts.keepLabels(r.labelsSize(sample.Labels)); err != nil {
			return Outcome{}, err
		}
		if err := r.expandLabels(ctx, env, sample, replaced, texts, &outcome); err != nil {
			return Outcome{}, err
		}
		labels := mergeLabels(sample.Labels, replaced)
		key := labelsKey(labels)
		if _, ok := active[key]; ok {
			return Outcome{}, fmt.Errorf("several series give the same alert %v: they only differ by a label that is removed or replaced", labels)
		}
		activeAt := at
		if alert, ok := next[key]; ok && alert.State != Resolved {
			activeAt = alert.ActiveAt
		}
		if previous, ok := r.previousStart(labels); ok && previous.Before(activeAt) {
			activeAt = previous
		}
		if previous, ok := r.previousFiring(labels); ok && previous.Before(activeAt) {
			activeAt = previous
		}
		var annotations map[string]string
		if len(r.annotations) > 0 {
			env.Ended = ended
			annotations = r.expandAnnotations(ctx, env, template.AnnotationData{
				Labels:    annotationLabels(sample.Labels, replaced),
				Value:     sample.Value,
				Expr:      r.rule.Expr,
				Type:      r.groupType,
				ActiveAt:  activeAt.UTC(),
				For:       r.rule.For,
				IsPartial: result.Partial,
			}, texts, &outcome)
			env.Ended = nil
		} else {
			annotations = map[string]string{}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			// The program stops: the queries of the templates did not end.
			return Outcome{}, ctx.Err()
		}
		active[key] = Alert{Labels: labels, Annotations: annotations, State: Pending, Value: sample.Value, ActiveAt: activeAt, size: texts.kept - before, labelsSize: texts.labels - labelsBefore}
	}

	// Keep the keys already computed for the alerts. Rebuilding them for
	// every comparison would sort and format the labels many times.
	type change struct {
		key   string
		value Change
	}
	var changes []change
	for key, seen := range active {
		alert, ok := next[key]
		from := alert.State
		if !ok || alert.State == Resolved {
			alert, from = seen, ""
		}
		alert.Value, alert.Annotations, alert.size, alert.labelsSize = seen.Value, seen.Annotations, seen.size, seen.labelsSize
		alert.ActiveAt = seen.ActiveAt
		alert.KeepFiringSince = time.Time{}
		if alert.State == Pending && at.Sub(alert.ActiveAt) >= r.rule.For {
			alert.State, alert.FiredAt = Firing, at
		}
		next[key] = alert
		if alert.State != from {
			changes = append(changes, change{key, Change{Alert: alert, From: from, To: alert.State}})
		}
	}
	for key, alert := range next {
		if _, ok := active[key]; ok {
			continue
		}
		if alert.State == Resolved {
			if at.Sub(alert.ResolvedAt) > resolvedRetention {
				delete(next, key)
			}
			continue
		}
		if result.Partial {
			continue
		}
		if alert.State == Pending {
			delete(next, key)
			changes = append(changes, change{key, Change{Alert: alert, From: Pending}})
			continue
		}
		if alert.KeepFiringSince.IsZero() {
			alert.KeepFiringSince = at
		}
		if at.Sub(alert.KeepFiringSince) >= r.rule.KeepFiringFor {
			alert.State, alert.ResolvedAt, alert.KeepFiringSince = Resolved, at, time.Time{}
			changes = append(changes, change{key, Change{Alert: alert, From: Firing, To: Resolved}})
		}
		next[key] = alert
	}

	if count := countActive(next); r.limit > 0 && count > r.limit {
		return Outcome{}, fmt.Errorf("the rule gives %d alerts, more than the limit of %d", count, r.limit)
	}
	r.mu.Lock()
	r.alerts = next
	r.mu.Unlock()
	if !result.Partial {
		r.fired = nil
		r.endRestore()
		if r.toRestore {
			still := map[string]bool{}
			for key := range active {
				if r.continued == nil || r.continued[key] {
					still[key] = true
				}
			}
			r.continued = still
		}
	}
	slices.SortFunc(changes, func(a, b change) int { return cmp.Compare(a.key, b.key) })
	if len(changes) > 0 {
		outcome.Changes = make([]Change, len(changes))
		for i, c := range changes {
			outcome.Changes[i] = c.value
		}
	}
	return outcome, nil
}

// Due returns the alerts to send now, and considers that they are sent: those
// whose state changed, and the others when the delay has passed.
//
// Without news of a firing alert, Alertmanager resolves it after the given
// validity.
func (r *AlertingRule) Due(now time.Time, delay, validity time.Duration) []notify.Alert {
	r.mu.Lock()
	defer r.mu.Unlock()
	maps.DeleteFunc(r.sent, func(key string, _ sending) bool {
		_, ok := r.alerts[key]
		return !ok
	})
	var due []notify.Alert
	for key, alert := range r.alerts {
		if alert.State == Pending {
			continue
		}
		last, ok := r.sent[key]
		// The clock of the system may go back.
		recent := now.Sub(last.at) < delay && !now.Before(last.at)
		if ok && recent && last.state == alert.State {
			continue
		}
		r.sent[key] = sending{at: now, state: alert.State}
		a := notify.Alert{Labels: alert.Labels, Annotations: alert.Annotations, StartsAt: alert.FiredAt}
		if alert.State == Resolved {
			// After the validity, Alertmanager has resolved the alert by itself.
			a.EndsAt, a.ExpiresAt = alert.ResolvedAt, alert.ResolvedAt.Add(max(validity, resolvedRetention))
		} else {
			a.EndsAt = now.Add(validity)
			a.ExpiresAt = a.EndsAt
		}
		due = append(due, a)
	}
	return due
}

func countActive(alerts map[string]Alert) int {
	count := 0
	for _, alert := range alerts {
		if alert.State != Resolved {
			count++
		}
	}
	return count
}

// expandLabels fills in the labels that the rule adds to a series.
func (r *AlertingRule) expandLabels(ctx context.Context, env template.Env, sample datasource.Sample, labels map[string]string, texts *texts, outcome *Outcome) error {
	data := template.LabelData{Labels: sample.Labels, Value: sample.Value, Expr: r.rule.Expr}
	for name, text := range r.labels {
		value, err := text.ExpandLabel(ctx, env, data)
		if err != nil {
			value = templateFailure(err)
			err = fmt.Errorf("label %q: %w", name, err)
			var queryError *template.QueryError
			if errors.As(err, &queryError) {
				return err
			}
			outcome.TemplateErrors = append(outcome.TemplateErrors, err)
		}
		// Not with the texts: without room for these, an alert must still start.
		if err := texts.keepLabels(r.labelSize(name, value)); err != nil {
			return fmt.Errorf("label %q: %w", name, err)
		}
		labels[name] = value
	}
	// They identify the rule, so they cannot be changed.
	labels["alertname"] = r.rule.Alert
	labels["alertgroup"] = r.group
	return nil
}

func (r *AlertingRule) expandAnnotations(ctx context.Context, env template.Env, data template.AnnotationData, texts *texts, outcome *Outcome) map[string]string {
	if texts.refused != nil {
		return texts.refused
	}
	annotations := make(map[string]string, len(r.annotations))
	for name, text := range r.annotations {
		if errors.Is(ctx.Err(), context.Canceled) {
			break // The result is not used.
		}
		value, err := text.ExpandAnnotation(ctx, env, data)
		if err != nil {
			// An alert without its description is better than no alert.
			value = templateFailure(err)
			outcome.TemplateErrors = append(outcome.TemplateErrors, fmt.Errorf("annotation %q: %w", name, err))
		}
		if err := texts.keep(value); err != nil {
			// The alerts share the same texts from now on.
			outcome.TemplateErrors = append(outcome.TemplateErrors, err)
			texts.refused = make(map[string]string, len(r.annotations))
			for name := range r.annotations {
				texts.refused[name] = templateFailure(err)
			}
			return texts.refused
		}
		annotations[name] = value
	}
	return annotations
}

// ended returns a function that tells when the texts have no time left. Those that are quick are still
// written soon after the time of the evaluation: an alert without its description is less useful.
func (r *AlertingRule) ended(ctx context.Context) func() error {
	var since time.Time
	return func() error {
		err := ctx.Err()
		if err == nil || errors.Is(err, context.Canceled) {
			return err
		}
		if since.IsZero() {
			since = time.Now()
		}
		if time.Since(since) < 200*time.Millisecond {
			return nil
		}
		return fmt.Errorf("the texts of the rule take too long: %w", err)
	}
}

// texts counts those of an evaluation in the account of the rule.
type texts struct {
	rule *AlertingRule
	// kept is what the account counts for this evaluation until its end, and labels the same for the labels.
	kept, labels int
	// refused are the annotations of the alerts once there is too much.
	refused map[string]string
}

// open counts the alerts that stay, such as those that ended not long ago. The texts of the others are
// written again.
func (t *texts) open(alerts map[string]Alert) {
	if t.rule.account == nil {
		return
	}
	t.rule.release()
	for _, alert := range alerts {
		if alert.State == Resolved || !alert.KeepFiringSince.IsZero() {
			t.kept += alert.size
			t.labels += alert.labelsSize
		}
	}
	_ = t.rule.account.Keep(t.kept)
	_ = t.rule.account.Labels().Keep(t.labels)
}

// keep counts a text before the next one is written.
func (t *texts) keep(text string) error {
	if t.rule.account == nil {
		return nil
	}
	size := template.KeptText + len(text)
	t.kept += size
	return t.rule.account.Keep(size)
}

// keepLabels does the same for the labels of a series.
func (t *texts) keepLabels(size int) error {
	t.labels += size
	return t.rule.account.Labels().Keep(size)
}

// labelsSize is what an alert takes with the labels of its series, which are also in its key.
func (r *AlertingRule) labelsSize(labels map[string]string) int {
	if r.account == nil {
		return 0
	}
	return template.KeptAlert + 2*template.LabelsSize(labels)
}

// labelSize is the same for a label that the rule adds.
func (r *AlertingRule) labelSize(name, value string) int {
	if r.account == nil {
		return 0
	}
	return 2 * template.LabelsSize(map[string]string{name: value})
}

// release is for a rule whose alerts are no longer counted, or not yet again.
func (r *AlertingRule) release() {
	r.account.Release(r.kept)
	r.account.Labels().Release(r.keptLabels)
	r.kept, r.keptLabels = 0, 0
}

// count counts the alerts of the rule.
func (r *AlertingRule) count(alerts map[string]Alert) {
	for _, alert := range alerts {
		r.kept += alert.size
		r.keptLabels += alert.labelsSize
	}
	_ = r.account.Keep(r.kept)
	_ = r.account.Labels().Keep(r.keptLabels)
}

// close counts the alerts that the rule has after the evaluation.
func (t *texts) close(alerts map[string]Alert) {
	if t.rule.account == nil {
		return
	}
	t.rule.account.Release(t.kept)
	t.rule.account.Labels().Release(t.labels)
	t.rule.count(alerts)
}

func templateFailure(err error) string { return fmt.Sprintf("<error expanding template: %s>", err) }

// annotationLabels returns the labels available in annotations: those of the
// series, then those of the rule, as in vmalert.
func annotationLabels(series, replaced map[string]string) map[string]string {
	labels := maps.Clone(replaced)
	maps.DeleteFunc(labels, func(_, value string) bool { return value == "" })
	maps.Copy(labels, series)
	return labels
}

// mergeLabels returns the labels of a series with those of the rule. As in vmalert,
// a label of the series that the rule replaces is kept with the prefix exported_,
// and an empty label of the rule removes the one of the series.
func mergeLabels(series, replaced map[string]string) map[string]string {
	labels := maps.Clone(series)
	if labels == nil {
		labels = map[string]string{}
	}
	// They describe the metric, not the alert.
	for _, name := range []string{"__name__", "__type__", "__unit__"} {
		delete(labels, name)
	}
	for name, value := range replaced {
		if value == "" {
			delete(labels, name)
			continue
		}
		if old := series[name]; old != "" && old != value {
			// An explicit rule label, even an empty one, takes precedence
			// regardless of the order in which the map is visited.
			exported := "exported_" + name
			if _, explicit := replaced[exported]; !explicit {
				labels[exported] = old
			}
		}
		labels[name] = value
	}
	// An empty label is the same as no label.
	maps.DeleteFunc(labels, func(_, value string) bool { return value == "" })
	return labels
}

// labelsKey returns a string that identifies a set of labels.
func labelsKey(labels map[string]string) string {
	return relabel.Key(labels)
}
