package tool

import (
	"context"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
)

type receiver struct {
	Name string `json:"name"`
}

// listedAlert is an alert as the server gives it.
type listedAlert struct {
	sortKey      string
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt"`
	UpdatedAt    time.Time         `json:"updatedAt"`
	Fingerprint  string            `json:"fingerprint"`
	GeneratorURL string            `json:"generatorURL,omitempty"`
	Receivers    []receiver        `json:"receivers"`
	Status       struct {
		State       string   `json:"state"`
		SilencedBy  []string `json:"silencedBy"`
		InhibitedBy []string `json:"inhibitedBy"`
		MutedBy     []string `json:"mutedBy"`
	} `json:"status"`
}

// Only alerts with the same name need their full label text for sorting.
func (a *listedAlert) labelKey() string {
	if a.sortKey == "" {
		a.sortKey = labelText(a.Labels)
	}
	return a.sortKey
}

func (a *listedAlert) state() string {
	switch {
	case len(a.Status.SilencedBy) > 0:
		return "silenced"
	case len(a.Status.InhibitedBy) > 0:
		return "inhibited"
	case len(a.Status.MutedBy) > 0:
		return "muted"
	}
	return "firing"
}

func listAlerts(ctx context.Context, c *call) (int, bool) {
	state := c.choice("state", "", "firing", "silenced", "inhibited", "muted")
	name := c.flags.String("receiver", "", "")
	output := c.choice("output", "text", "json")
	args, err := c.parse()
	if err != nil {
		return c.wrong(err)
	}
	matchers, err := readMatchers(args)
	if err != nil {
		return c.wrong(err)
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}
	query := url.Values{"filter": texts(matchers)}
	if *name != "" {
		query.Set("receiver", regexp.QuoteMeta(*name))
	}
	// Only the groups tell which alerts a time interval mutes.
	var groups []struct{ Alerts []*listedAlert }
	if err := server.Get(ctx, "/api/v2/alerts/groups", query, &groups); err != nil {
		return c.fail(err)
	}
	found := map[string]*listedAlert{}
	for _, group := range groups {
		for _, a := range group.Alerts {
			// An alert that one receiver gets is not muted.
			if other := found[a.Fingerprint]; other == nil || len(a.Status.MutedBy) == 0 {
				found[a.Fingerprint] = a
			} else if len(other.Status.MutedBy) > 0 {
				other.Status.MutedBy = append(other.Status.MutedBy, a.Status.MutedBy...)
			}
		}
	}
	list := slices.Collect(maps.Values(found))
	list = slices.DeleteFunc(list, func(a *listedAlert) bool { return *state != "" && a.state() != *state })
	slices.SortFunc(list, func(a, b *listedAlert) int {
		if order := strings.Compare(a.Labels["alertname"], b.Labels["alertname"]); order != 0 {
			return order
		}
		return strings.Compare(a.labelKey(), b.labelKey())
	})
	if *output == "json" {
		for _, a := range list {
			slices.Sort(a.Status.MutedBy)
			a.Status.MutedBy = slices.Compact(a.Status.MutedBy)
		}
		return c.json(append([]*listedAlert{}, list...))
	}
	lines := [][]string{{"STATE", "SINCE", "ALERT", "LABELS", "SUMMARY"}}
	for _, a := range list {
		others := maps.Clone(a.Labels)
		delete(others, "alertname")
		lines = append(lines, []string{a.state(), short(c.now.Sub(a.StartsAt)), a.Labels["alertname"], labelText(others), a.Annotations["summary"]})
	}
	return c.table(lines)
}

// labelText writes labels in the order of their names, as matchers.
func labelText(set map[string]string) string {
	var list []string
	for _, name := range slices.Sorted(maps.Keys(set)) {
		list = append(list, (&labels.Matcher{Type: labels.MatchEqual, Name: name, Value: set[name]}).String())
	}
	return strings.Join(list, " ")
}

func sendAlert(ctx context.Context, c *call) (int, bool) {
	var annotations map[string]string
	c.flags.Func("annotation", "", pairs(&annotations))
	start, end := c.time("start"), c.time("end")
	generator := c.flags.String("generator-url", "", "")
	args, err := c.parse()
	if err != nil {
		return c.wrong(err)
	}
	if len(args) == 0 {
		return 0, false
	}
	set, err := labelArgs(args)
	if err != nil {
		return c.wrong(err)
	}
	server, err := c.client()
	if err != nil {
		return c.wrong(err)
	}
	alert := struct {
		Labels       map[string]string `json:"labels"`
		Annotations  map[string]string `json:"annotations"`
		StartsAt     time.Time         `json:"startsAt,omitzero"`
		EndsAt       time.Time         `json:"endsAt,omitzero"`
		GeneratorURL string            `json:"generatorURL,omitempty"`
	}{set, annotations, *start, *end, *generator}
	if err := server.Send(ctx, http.MethodPost, "/api/v2/alerts", []any{alert}, nil); err != nil {
		return c.fail(err)
	}
	c.line("sent: %s", labelText(set))
	return 0, true
}
