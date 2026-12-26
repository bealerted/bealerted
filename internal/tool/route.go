package tool

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/client"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/simulate"
)

func route(ctx context.Context, c *call) (int, bool) {
	configFile, file := c.flags.String("config", "", ""), c.flags.String("alertmanager-config", "", "")
	at, expected := c.time("at"), c.flags.String("expect", "", "")
	output := c.choice("output", "text", "json")
	args, err := c.parse()
	if err != nil {
		return c.wrong(err)
	}
	if len(args) == 0 {
		return 0, false
	}
	local := *configFile != "" || *file != ""
	if local && (c.set("url") || c.set("http-config-file")) {
		return c.wrong(errors.New("use the files, or a server with --url, not both"))
	}
	set, list, err := givenLabels(args)
	if err != nil {
		return c.wrong(err)
	}
	if at.IsZero() {
		*at = c.now
	}
	var result simulate.Result
	if local {
		routing, err := loadRouting(*configFile, *file)
		if err != nil {
			return c.fail(err)
		}
		result = simulate.Run(routing, set, *at)
	} else {
		server, err := c.client()
		if err != nil {
			return c.wrong(err)
		}
		if err := server.Get(ctx, "/api/bealerted/v1/route", url.Values{"label": texts(list), "at": {at.Format(time.RFC3339Nano)}}, &result); err != nil {
			return c.fail(notBealerted(err))
		}
	}
	code := 0
	if *output == "json" {
		code, _ = c.json(result)
	} else {
		c.printRoutes(result)
	}
	if c.set("expect") {
		want := strings.FieldsFunc(*expected, func(r rune) bool { return r == ',' })
		for i := range want {
			want[i] = strings.TrimSpace(want[i])
		}
		slices.Sort(want)
		if got := slices.Sorted(slices.Values(result.Notified)); !slices.Equal(got, slices.Compact(want)) {
			return c.fail(errors.New(client.Clean(fmt.Sprintf("expected %s, got %s", names(want), names(got)))))
		}
	}
	return code, true
}

// givenLabels reads the labels of an alert, also as matchers.
func givenLabels(args []string) (model.LabelSet, labels.Matchers, error) {
	given, err := labelArgs(args)
	if err != nil {
		return nil, nil, err
	}
	var list labels.Matchers
	for name, value := range given {
		list = append(list, &labels.Matcher{Type: labels.MatchEqual, Name: name, Value: value})
	}
	set, err := simulate.Labels(list)
	return set, list, err
}

func names(list []string) string {
	if len(list) == 0 {
		return "nobody"
	}
	return strings.Join(list, ", ")
}

// notBealerted explains why an address that only bealerted has does not exist. An Alertmanager
// answers 501, and bealerted itself tells what is disabled.
func notBealerted(err error) error { return needs(err, "0.7.0") }

func needs(err error, version string) error {
	var refused *client.StatusError
	if !errors.As(err, &refused) || strings.Contains(refused.Error(), "bealerted only") || strings.Contains(refused.Error(), "is disabled") {
		return err
	}
	if refused.Status == http.StatusNotFound || refused.Status == http.StatusNotImplemented {
		return fmt.Errorf("%w: this command needs bealerted %s or later", err, version)
	}
	return err
}

func loadRouting(configFile, file string) (*alertmanager.Config, error) {
	var sections *alertmanager.Sections
	if configFile != "" {
		c, err := config.Load(configFile)
		if err != nil {
			return nil, err
		}
		if sections = c.Sections; sections == nil && file == "" {
			return nil, fmt.Errorf("%s has no route", configFile)
		}
	}
	return alertmanager.Merge(sections, file)
}

func (c *call) printRoutes(r simulate.Result) {
	c.line("Notified: %s", names(r.Notified))
	for _, s := range r.SilencedBy {
		c.line("Silenced until %s by %s: %s (%s)", s.EndsAt.Format(time.RFC3339), s.CreatedBy, s.Comment, s.ID)
	}
	for _, set := range r.InhibitedBy {
		c.line("Inhibited by the alert %s", set)
	}
	seconds := func(value float64) string { return short(time.Duration(value * float64(time.Second))) }
	for _, one := range r.Routes {
		c.line("")
		c.line("Receiver %s", one.Receiver)
		channels := strings.Join(one.Channels, ", ")
		if channels == "" {
			channels = "none, so nobody is notified"
		}
		c.line("  Channels: %s", channels)
		if len(one.Fallbacks) > 0 {
			c.line("  If a channel fails: %s", strings.Join(one.Fallbacks, ", then "))
		}
		c.line("  Route: %s", strings.Join(append([]string{"first route"}, one.Path...), " > "))
		if len(one.MutedBy) > 0 {
			c.line("  Muted by the time interval: %s", strings.Join(one.MutedBy, ", "))
		}
		c.line("  Group: %s", one.GroupLabels)
		c.line("  Times: after %s, then at most every %s, repeated every %s", seconds(one.GroupWait), seconds(one.GroupInterval), seconds(one.RepeatInterval))
	}
}
