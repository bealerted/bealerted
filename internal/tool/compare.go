package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/simulate"
)

const (
	// maxExamples is how many alerts the text shows for each change.
	maxExamples = 10
	// historyPage is how many alerts of the history are asked for together.
	historyPage = "500"
)

// compare fails with the code 1 if an alert would go to other receivers, and 2 if this is unknown.
func compare(ctx context.Context, c *call) (int, bool) {
	oldConfig, oldFile := c.flags.String("old-config", "", ""), c.flags.String("old-alertmanager-config", "", "")
	newConfig, newFile := c.flags.String("config", "", ""), c.flags.String("alertmanager-config", "", "")
	file := c.flags.String("alerts", "", "")
	var past time.Duration
	c.flags.Func("history", "", func(text string) (err error) {
		if past, err = document.ParseDuration(text); err != nil || past <= 0 {
			return errors.New("want a duration such as 7d")
		}
		return nil
	})
	at := c.time("at")
	output := c.choice("output", "text", "json")
	args, err := c.parse()
	if err != nil {
		return c.wrong(err)
	}
	if *oldConfig == "" && *oldFile == "" || *newConfig == "" && *newFile == "" {
		return c.wrong(errors.New("two configurations are needed: --old-config or --old-alertmanager-config, and --config or --alertmanager-config"))
	}
	sources := 0
	for _, used := range []bool{len(args) > 0, *file != "", past > 0 || c.set("url") || c.set("http-config-file")} {
		if used {
			sources++
		}
	}
	if sources > 1 {
		return c.wrong(errors.New("use the labels of an alert, --alerts, or a server, not several of them"))
	}
	before, err := loadRouting(*oldConfig, *oldFile)
	if err != nil {
		return c.wrong(fmt.Errorf("the old configuration: %w", err))
	}
	after, err := loadRouting(*newConfig, *newFile)
	if err != nil {
		return c.wrong(fmt.Errorf("the new configuration: %w", err))
	}
	when := func(start time.Time) time.Time {
		if !at.IsZero() {
			return *at
		}
		return start
	}

	var comparer *simulate.Comparer
	switch {
	case len(args) > 0:
		set, _, err := givenLabels(args)
		if err != nil {
			return c.wrong(err)
		}
		comparer = simulate.NewComparer(before, after, nil)
		comparer.Add(set, when(c.now))
	case past > 0:
		comparer = simulate.NewComparer(before, after, nil)
		if err := c.pastAlerts(ctx, past, func(a simulate.Alert) { comparer.Add(a.Labels, when(a.StartsAt)) }); err != nil {
			return c.wrong(err)
		}
	default:
		list, err := c.alertsNow(ctx, *file)
		if err != nil {
			return c.wrong(err)
		}
		comparer = simulate.NewComparer(before, after, list)
		for _, a := range list {
			comparer.Add(a.Labels, when(c.now))
		}
	}
	result := comparer.Result()
	if *output == "json" {
		if code, _ := c.json(result); code != 0 {
			return 2, true
		}
	} else {
		c.printComparison(result)
	}
	if len(result.Changes) > 0 {
		return 1, true
	}
	return 0, true
}

// alertsNow reads the alerts of a file, made by "alerts --output json", or else those of the server.
// The result is never nil.
func (c *call) alertsNow(ctx context.Context, file string) ([]simulate.Alert, error) {
	var list []struct {
		Labels model.LabelSet `json:"labels"`
	}
	if file == "" {
		server, err := c.client()
		if err != nil {
			return nil, err
		}
		if err := server.Get(ctx, "/api/v2/alerts", nil, &list); err != nil {
			return nil, err
		}
	} else {
		data, name, err := readInput(file)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("%s: it is not a list of alerts made by \"ba-tool alerts --output json\": %w", name, err)
		}
	}
	all := make([]simulate.Alert, 0, len(list))
	for i, a := range list {
		if len(a.Labels) == 0 {
			return nil, fmt.Errorf("the alert %d has no labels", i+1)
		}
		all = append(all, simulate.Alert{Labels: a.Labels})
	}
	return all, nil
}

// readInput reads a file, or the standard input for -, and returns the name for the errors.
func readInput(file string) (data []byte, name string, err error) {
	if file == "-" {
		data, err = io.ReadAll(os.Stdin)
		return data, "standard input", err
	}
	data, err = os.ReadFile(file)
	return data, file, err
}

// pastAlerts gives the alerts of the history that were active since some time.
func (c *call) pastAlerts(ctx context.Context, since time.Duration, use func(a simulate.Alert)) error {
	server, err := c.client()
	if err != nil {
		return err
	}
	query := url.Values{"from": {c.now.Add(-since).UTC().Format(time.RFC3339)}, "to": {c.now.UTC().Format(time.RFC3339)}, "limit": {historyPage}}
	for {
		var page struct {
			Alerts []struct {
				Labels   model.LabelSet `json:"labels"`
				StartsAt time.Time      `json:"startsAt"`
			} `json:"alerts"`
			Next string `json:"next"`
		}
		if err := server.Get(ctx, "/api/bealerted/v1/history", query, &page); err != nil {
			return needs(err, "0.15.0")
		}
		for _, a := range page.Alerts {
			use(simulate.Alert{Labels: a.Labels, StartsAt: a.StartsAt})
		}
		if page.Next == "" {
			return nil
		}
		query.Set("cursor", page.Next)
	}
}

func (c *call) printComparison(r simulate.Comparison) {
	if r.Compared == 0 {
		c.line("There is no alert to compare.")
	} else {
		changed := 0
		for _, one := range r.Changes {
			changed += one.Count
		}
		c.line("Alerts that would go to other receivers: %d of %d", changed, r.Compared)
	}
	for i := 0; i < len(r.Changes); {
		title, end, total := r.Changes[i].String(), i, 0
		for ; end < len(r.Changes) && r.Changes[end].String() == title; end++ {
			total += r.Changes[end].Count
		}
		c.line("")
		c.line("%s: %d", title, total)
		for _, one := range r.Changes[i:min(end, i+maxExamples)] {
			times := ""
			if one.Count > 1 {
				times = fmt.Sprintf(", %d times", one.Count)
			}
			c.line("  %s%s", one.Labels, times)
		}
		if more := end - i - maxExamples; more > 0 {
			c.line("  and %d other alerts: --output json shows all of them", more)
		}
		i = end
	}
	if len(r.Channels) > 0 {
		c.line("")
	}
	for _, one := range r.Channels {
		c.line("The channels of the receiver %s change: %s -> %s", one.Receiver, listed(one.Old), listed(one.New))
	}
}

func listed(channels []string) string {
	if len(channels) == 0 {
		return "none"
	}
	return strings.Join(channels, ", ")
}
