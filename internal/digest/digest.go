// Package digest sends, at the times of a cron expression, a summary of the alerts of the
// history to a receiver.
package digest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	amtemplate "github.com/prometheus/alertmanager/template"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/history"
)

// Digest is the configuration of a digest.
type Digest struct {
	Name     string
	Schedule Schedule
	Receiver string
	// Period is how long before its time a digest looks for alerts.
	Period   time.Duration
	Matchers labels.Matchers
	// GroupBy has the labels that gather the alerts.
	GroupBy []string
	// SendEmpty sends a digest even if there was no alert.
	SendEmpty bool
	// Title and Text are templates, and HTML one for the channels that can show it. If HTML is
	// empty, they show the text.
	Title, Text, HTML string
	// Position is where the digest is in the configuration, for the errors.
	Position document.Error
}

// The default templates, which the template files of the notifications can replace.
const (
	DefaultTitle = `{{ template "digest.default.title" . }}`
	DefaultText  = `{{ template "digest.default.text" . }}`
	DefaultHTML  = `{{ template "digest.default.html" . }}`
)

const (
	pageSize = 500
	// maxAlerts is how many alerts the templates get. The numbers count all of them.
	maxAlerts = 1000
)

// Data is what the templates get.
type Data struct {
	Name string `json:"name"`
	// From and To are the period, in the time zone of the schedule.
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// Total counts the alerts that fired at some time of the period, and Firing those that
	// still fired at its end.
	Total  int `json:"total"`
	Firing int `json:"firing"`
	// Groups has the numbers of alerts by labels, the largest first.
	Groups []Group `json:"groups"`
	// Alerts has the last alerts, the most recent first.
	Alerts []Alert `json:"alerts"`
	// URL is the page of these alerts in the history of ba-ui.
	URL         string `json:"url"`
	ExternalURL string `json:"externalURL"`
}

// Group has the alerts that have the same labels, among those of GroupBy.
type Group struct {
	Labels amtemplate.KV `json:"labels"`
	Count  int           `json:"count"`
	Firing int           `json:"firing"`
}

// Name returns the values of the labels.
func (g Group) Name() string {
	var values []string
	for _, pair := range g.Labels.SortedPairs() {
		if pair.Value != "" {
			values = append(values, pair.Value)
		}
	}
	return cmp.Or(strings.Join(values, ", "), "(no name)")
}

// Alert is one occurrence of an alert.
type Alert struct {
	// Status is firing or resolved, at the end of the period.
	Status      string        `json:"status"`
	Labels      amtemplate.KV `json:"labels"`
	Annotations amtemplate.KV `json:"annotations"`
	StartsAt    time.Time     `json:"startsAt"`
	// EndsAt is zero if the alert still fires.
	EndsAt       time.Time `json:"endsAt,omitzero"`
	GeneratorURL string    `json:"generatorURL"`
	// Receivers are those that were notified.
	Receivers []string `json:"receivers"`
}

// Top returns the first groups.
func (d Data) Top(n int) []Group { return d.Groups[:min(max(n, 0), len(d.Groups))] }

// Others counts the groups that Top leaves.
func (d Data) Others(n int) int { return len(d.Groups) - len(d.Top(n)) }

// Message is a digest ready to be sent.
type Message struct {
	Title, Text, HTML string
	Data              Data
}

// Lister reads the history.
type Lister interface {
	List(ctx context.Context, q history.Query) (history.Page, error)
}

// data reads the alerts of the period that ends at a time.
func (r *Digest) data(ctx context.Context, from Lister, at time.Time, external *url.URL) (Data, error) {
	at = at.In(r.Schedule.location)
	d := Data{Name: r.Name, From: at.Add(-r.Period), To: at, Groups: []Group{}, ExternalURL: external.String()}
	d.URL = r.address(d, external)
	groups := map[string]*Group{}
	var latest []history.Alert
	var cutoff time.Time
	q := history.Query{Matchers: r.Matchers, From: d.From, To: d.To, Firing: true, Resolved: true, Limit: pageSize, AllFiring: true}
	for {
		page, err := from.List(ctx, q)
		if err != nil {
			return d, fmt.Errorf("the history cannot be read: %w", err)
		}
		if latest == nil && len(page.Alerts) > 0 {
			latest = make([]history.Alert, 0, min(len(page.Alerts), 2*maxAlerts))
		}
		for _, a := range page.Alerts {
			r.count(&d, groups, a)
			a.StartsAt = a.StartsAt.In(d.To.Location())
			// Earlier arrivals win ties at the cutoff.
			if !cutoff.IsZero() && !a.StartsAt.After(cutoff) {
				continue
			}
			latest = append(latest, a)
			if len(latest) == 2*maxAlerts {
				latest = keepLast(latest)
				cutoff = latest[maxAlerts-1].StartsAt
			}
		}
		if page.Next == "" {
			break
		}
		q.Cursor = page.Next
	}
	d.renderAlerts(keepLast(latest))
	// Different label sets can have the same display name. Use the full
	// grouping key as a final tie-breaker, independent of map iteration order.
	type ranked struct {
		group     *Group
		name, key string
	}
	list := make([]ranked, 0, len(groups))
	for key, g := range groups {
		list = append(list, ranked{g, g.Name(), key})
	}
	slices.SortFunc(list, func(a, b ranked) int {
		return cmp.Or(b.group.Count-a.group.Count, cmp.Compare(a.name, b.name), cmp.Compare(a.key, b.key))
	})
	d.Groups = make([]Group, len(list))
	for i, g := range list {
		d.Groups[i] = *g.group
	}
	return d, nil
}

func (r *Digest) count(d *Data, groups map[string]*Group, a history.Alert) {
	var key []byte
	for _, name := range r.GroupBy {
		key = strconv.AppendQuote(key, string(a.Labels[model.LabelName(name)]))
	}
	g := groups[string(key)]
	if g == nil {
		g = &Group{Labels: amtemplate.KV{}}
		for _, name := range r.GroupBy {
			g.Labels[name] = string(a.Labels[model.LabelName(name)])
		}
		groups[string(key)] = g
	}
	d.Total++
	g.Count++
	if d.firing(a) {
		d.Firing++
		g.Firing++
	}
}

func (d *Data) firing(a history.Alert) bool {
	// It may have ended since, if the digest is late.
	return a.EndsAt.IsZero() || a.EndsAt.After(d.To)
}

func keepLast(alerts []history.Alert) []history.Alert {
	slices.SortStableFunc(alerts, func(a, b history.Alert) int { return b.StartsAt.Compare(a.StartsAt) })
	if len(alerts) > maxAlerts {
		clear(alerts[maxAlerts:])
		alerts = alerts[:maxAlerts]
	}
	return alerts
}

// Only copy labels, annotations and receivers for the alerts the templates get.
func (d *Data) renderAlerts(alerts []history.Alert) {
	d.Alerts = make([]Alert, len(alerts))
	for i, a := range alerts {
		one := Alert{
			Status: string(model.AlertResolved), Labels: texts(a.Labels), Annotations: texts(a.Annotations), StartsAt: a.StartsAt,
			GeneratorURL: a.GeneratorURL, Receivers: append([]string{}, a.Receivers...),
		}
		if d.firing(a) {
			one.Status = string(model.AlertFiring)
		} else {
			one.EndsAt = a.EndsAt.In(d.To.Location())
		}
		d.Alerts[i] = one
	}
}

func texts(set model.LabelSet) amtemplate.KV {
	all := make(amtemplate.KV, len(set))
	for name, value := range set {
		all[string(name)] = string(value)
	}
	return all
}

// address returns the page of the history with the same alerts.
func (r *Digest) address(d Data, external *url.URL) string {
	// To the next millisecond, not to lose the last alerts of a digest that is sent by hand.
	const layout = "2006-01-02T15:04:05.999Z07:00"
	q := url.Values{"period": {"custom"}, "from": {d.From.UTC().Format(layout)}, "to": {d.To.Add(time.Millisecond - 1).UTC().Format(layout)}}
	if len(r.Matchers) > 0 {
		q.Set("filter", strings.Join(r.Filters(), ", "))
	}
	return strings.TrimSuffix(external.String(), "/") + "/#/history?" + q.Encode()
}

// Filters returns the matchers as texts.
func (r *Digest) Filters() []string {
	list := make([]string, len(r.Matchers))
	for i, m := range r.Matchers {
		list[i] = m.String()
	}
	return list
}

// message writes a digest with its templates.
func (r *Digest) message(t *amtemplate.Template, d Data) (Message, error) {
	m := Message{Data: d}
	title, titleErr := t.ExecuteTextString(r.Title, d)
	text, textErr := t.ExecuteTextString(r.Text, d)
	m.Title, m.Text = strings.Join(strings.Fields(title), " "), strings.TrimSpace(text)
	var htmlErr error
	if r.HTML == "" {
		m.HTML = strings.ReplaceAll(html.EscapeString(m.Text), "\n", "<br>\n")
	} else {
		m.HTML, htmlErr = t.ExecuteHTMLString(r.HTML, d)
	}
	for what, err := range map[string]error{"title": titleErr, "text": textErr, "html": htmlErr} {
		if err != nil {
			return m, fmt.Errorf("invalid template in %s: %w", what, err)
		}
	}
	return m, nil
}

// Channels returns the channels of a receiver that can have a digest, or any message that is not
// an alert. The others open an incident for each message.
func Channels(r alertmanager.Receiver) []alertmanager.Channel {
	return slices.DeleteFunc(r.Channels(), alertmanager.Channel.OpensIncidents)
}

// Check reports what is wrong in the digests, with the receivers and the templates of the
// notifications. The retention is the one of the history, or zero without history.
func Check(list []Digest, routing *alertmanager.Config, retention time.Duration) error {
	var errs []error
	for _, r := range list {
		problem := func(format string, args ...any) {
			p := r.Position
			p.Err = fmt.Errorf(format, args...)
			errs = append(errs, &p)
		}
		switch {
		case routing == nil:
			problem("a digest needs route and receivers, to be sent")
			continue
		case retention == 0:
			problem("a digest needs the history, which is disabled")
		case r.Period > retention:
			problem("the period is longer than the history, which keeps the alerts for %s", model.Duration(retention))
		}
		i := slices.IndexFunc(routing.Receivers, func(one alertmanager.Receiver) bool { return one.Name == r.Receiver })
		switch {
		case i < 0:
			problem("unknown receiver %q", r.Receiver)
		case len(Channels(routing.Receivers[i])) == 0:
			problem("the receiver %q has no channel for a digest: those that open incidents cannot have one", r.Receiver)
		}
		for _, d := range examples(r) {
			if _, err := r.message(routing.Template, d); err != nil {
				problem("%w", err)
				break
			}
		}
	}
	return errors.Join(errs...)
}

// examples are used to check the templates.
func examples(r Digest) []Data {
	now := time.Now().In(r.Schedule.location)
	full := Data{Name: r.Name, From: now.Add(-r.Period), To: now}
	groups := map[string]*Group{}
	set := model.LabelSet{model.AlertNameLabel: "Example"}
	alerts := []history.Alert{
		{Labels: set, Annotations: model.LabelSet{}, StartsAt: now, Receivers: []string{r.Receiver}},
		{Labels: set, Annotations: model.LabelSet{}, StartsAt: now, EndsAt: now},
	}
	for _, a := range alerts {
		r.count(&full, groups, a)
	}
	full.renderAlerts(alerts)
	for g := range maps.Values(groups) {
		full.Groups = append(full.Groups, *g)
	}
	return []Data{{Name: r.Name, From: full.From, To: now}, full}
}
