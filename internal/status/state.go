package status

import (
	"math"
	"slices"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/bealerted/bealerted/internal/watch"
)

// The states of a product.
const (
	Operational = "operational"
	Degraded    = "degraded"
	Unavailable = "unavailable"
	// Unknown is when a server does not answer and no alert tells more. The page never says that
	// all is well during an outage of bealerted.
	Unknown = "unknown"
)

// worst has the states, the worst one first.
var worst = []string{Unavailable, Degraded, Unknown, Operational}

// result is the state of a product, and why.
type result struct {
	state string
	// since is when the first alert that explains the state started, or when the server stopped
	// to answer. It may be zero.
	since time.Time
	// cause is for the logs only, never for the customers.
	cause string
}

// atOnce is a delay that shows all that points to a problem, even a recent alert or a short outage
// of a server.
const atOnce = time.Duration(math.MinInt64)

// evaluate only depends on what the servers tell and on the time: a restart changes nothing, and
// several instances agree. The delay is the one of the product, or atOnce.
//
// Muted alerts count: a silence, an inhibition or a time interval stops the notifications, not the
// problem of the customers.
func (p *Product) evaluate(state watch.State, now time.Time, delay time.Duration) (o outlook) {
	if len(p.Unavailable)+len(p.Degraded) == 0 {
		return o // It only follows other products, which know their own servers.
	}
	// seen is when the alerts of each server were true for the last time.
	seen := map[string]time.Time{}
	for _, s := range state.Servers {
		if len(p.Servers) > 0 && !slices.Contains(p.Servers, s.Name) {
			continue
		}
		if s.State == "up" {
			seen[s.Name] = now
			continue
		}
		if !s.ReadAt.IsZero() {
			seen[s.Name] = s.ReadAt
			if now.Sub(s.FailedAt) < delay {
				continue // As for an alert, a short outage changes nothing.
			}
		}
		if o.doubt.state == "" || s.FailedAt.Before(o.doubt.since) {
			o.doubt = result{Unknown, s.FailedAt, "server " + s.Name}
		}
	}
	for _, level := range []struct {
		state      string
		conditions []labels.Matchers
	}{{Unavailable, p.Unavailable}, {Degraded, p.Degraded}} {
		found := result{state: level.state}
		for _, a := range state.Alerts {
			started, ok := since(a, seen, delay)
			if !ok || !slices.ContainsFunc(level.conditions, a.Matches) {
				continue
			}
			if found.cause == "" || started.Before(found.since) {
				found.since, found.cause = started, "alert "+watch.OneLine(a.Labels["alertname"])
			}
		}
		if found.cause != "" {
			o.problem = found
			break
		}
	}
	return o
}

// since returns the earliest start on a server that saw the alert for long enough.
// Time after a server stopped answering does not count towards the delay.
func since(a *watch.Alert, seen map[string]time.Time, delay time.Duration) (time.Time, bool) {
	var first time.Time
	found := false
	for _, s := range a.Servers {
		at, exists := seen[s.Name]
		if exists && at.Sub(s.StartsAt) >= delay && (!found || s.StartsAt.Before(first)) {
			first, found = s.StartsAt, true
		}
	}
	return first, found
}
