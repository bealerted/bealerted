package action

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/timeinterval"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	maintenanceTimeout = 10 * time.Second
	maxMaintenances    = 32 << 20
)

// hold tells why an action does not run, although its conditions are met.
type hold struct {
	// reason is empty if nothing holds it.
	reason string
	// withdraw tells that a request for an approval no longer makes sense.
	withdraw bool
	// maintenance tells that someone works on what the conditions found.
	maintenance bool
	// standby tells that it is the turn of another action.
	standby bool
	// until is when it ends, if it is known.
	until time.Time
}

// Maintenances tells whether those of ba-incident are known.
type Maintenances struct {
	Error string `json:"error"`
}

// planned are the maintenances that are not over.
type planned struct {
	// err tells why they are not known, or is empty.
	err string
	all []maintenance
}

type maintenance struct {
	id               int64
	title            string
	matchers         labels.Matchers
	startsAt, endsAt time.Time
}

// look finds what holds the action. Before is what held it the last time. The lock must be held.
func (a *actions) look(e *entry, before hold, now time.Time) {
	e.hold = a.holds(e, now, false)
	if e.hold.reason != before.reason && e.hold.reason != "" && !e.hold.standby {
		a.Log.Info("the conditions are met, but the action does not run now", "action", e.action.Name, "reason", e.hold.reason)
	}
	if e.hold.withdraw {
		e.request = nil // Nobody can approve it now.
	}
	if e.hold.maintenance {
		e.metSince = time.Time{} // Start the full delay on the first evaluation after the work.
	}
}

// holds must be called with the lock. ByHand is for someone who starts the action.
func (a *actions) holds(e *entry, now time.Time, byHand bool) hold {
	if p := e.progress; p.running() || p.Refused || e.spent() {
		return hold{} // It would not run anyway.
	}
	// A maintenance restarts the delay even when it overlaps closed hours.
	checkMaintenance := a.config.Incidents != nil && !e.action.DuringMaintenance && len(e.action.When) > 0
	if checkMaintenance && a.planned.err == "" {
		for _, m := range a.planned.all {
			if !now.Before(m.startsAt) && now.Before(m.endsAt) && e.input.concerns(m.matchers, byHand) {
				return hold{reason: fmt.Sprintf("the maintenance #%d is in progress: %s", m.id, m.title), withdraw: true, maintenance: true}
			}
		}
	}
	if turn := a.turn(e, byHand); turn.reason != "" {
		return turn
	}
	// Without a location, a time interval is in UTC.
	if hours := e.action.Hours; len(hours) > 0 && !slices.ContainsFunc(hours, func(t timeinterval.TimeInterval) bool { return t.ContainsTime(now.UTC()) }) {
		return hold{reason: "it is outside its hours", withdraw: true}
	}
	if checkMaintenance && a.planned.err != "" {
		return hold{reason: "nobody knows whether a maintenance is in progress: " + a.planned.err}
	}
	return a.limited(e, now)
}

// concerns tells whether one of the alerts or series can be a part of a maintenance. A label that is
// missing proves nothing: a sum has none. ByHand is for someone who starts the action: the maintenance itself
// mutes its alerts, so they meet no condition. If a condition is not known and nothing tells what it is about, it
// can be that work too.
func (in *input) concerns(matchers labels.Matchers, byHand bool) bool {
	can := func(found map[string]string) bool {
		return !slices.ContainsFunc(matchers, func(m *labels.Matcher) bool {
			value, exists := found[m.Name]
			return exists && !m.Matches(value)
		})
	}
	return slices.ContainsFunc(in.Alerts, func(one inputAlert) bool { return can(one.Labels) }) || byHand && (in.blind || slices.ContainsFunc(in.muted, can)) ||
		slices.ContainsFunc(in.Queries, func(q inputQuery) bool {
			return slices.ContainsFunc(q.Series, func(one inputSeries) bool { return can(one.Labels) })
		})
}

// followMaintenances reads them again and again, until the end of the context.
func (a *actions) followMaintenances(ctx context.Context, client *httpclient.Client, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		all, err := readMaintenances(ctx, client)
		if ctx.Err() != nil {
			return
		}
		a.mu.Lock()
		if a.planned = (planned{all: all}); err != nil { // One may have started since: the last ones say nothing.
			a.planned.err = "ba-incident does not answer: " + watch.OneLine(err.Error())
		}
		switch after := a.planned.err; {
		case after != "" && a.silent == "":
			a.Log.Error("the maintenances are unknown, the actions do not run", "error", after)
		case after == "" && a.silent != "":
			a.Log.Info("ba-incident answers again")
		}
		a.silent = a.planned.err
		a.render()
		a.mu.Unlock()
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func readMaintenances(ctx context.Context, client *httpclient.Client) ([]maintenance, error) {
	response, err := client.Do(ctx, httpclient.Request{Method: http.MethodGet, Path: "/api/ba-incident/v1/maintenances", MaxResponse: maxMaintenances})
	if err != nil {
		return nil, err
	}
	// Another program would not have the field maintenances.
	var answer struct {
		Maintenances *[]struct {
			ID               int64
			Title            string
			Matchers         []watch.Matcher
			StartsAt, EndsAt time.Time
		}
	}
	other := errors.New("this is not the answer of a ba-incident: check its address")
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return nil, errors.New("it refuses the name or the password: check basic_auth")
	case response.StatusCode == http.StatusNotFound:
		return nil, other
	case response.StatusCode != http.StatusOK:
		return nil, response.Error()
	case json.Unmarshal(response.Body, &answer) != nil || answer.Maintenances == nil:
		return nil, other
	}
	var all []maintenance
	for _, m := range *answer.Maintenances {
		if m.StartsAt.IsZero() || m.EndsAt.IsZero() || !m.EndsAt.After(m.StartsAt) {
			return nil, fmt.Errorf("the maintenance #%d has an invalid time interval", m.ID)
		}
		one := maintenance{id: m.ID, title: strings.TrimSpace(watch.OneLine(m.Title)), startsAt: m.StartsAt, endsAt: m.EndsAt}
		for _, text := range m.Matchers {
			matcher, err := text.Compile()
			if err != nil {
				return nil, fmt.Errorf("the maintenance #%d has an invalid label: %w", m.ID, err)
			}
			one.matchers = append(one.matchers, matcher)
		}
		all = append(all, one)
	}
	return all, nil
}
