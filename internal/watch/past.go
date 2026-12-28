package watch

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
)

const (
	pastPath = "/api/bealerted/v1/history"
	// pastPage is how many alerts are asked for together, and maxPast how many are read on an instance.
	pastPage = 500
	maxPast  = 5000
	// maxPastPages limits the requests, as a page may have few alerts.
	maxPastPages = 20
	pastTimeout  = 30 * time.Second
)

// The states of the history of a server.
const (
	// PastComplete has all the period. PastPartial only has what is after Since, and PastEmpty never saw
	// the end of an alert: it may be new.
	PastComplete = "complete"
	PastPartial  = "partial"
	PastEmpty    = "empty"
	// PastNone is for an Alertmanager, and PastDisabled for a bealerted without history.
	PastNone     = "none"
	PastDisabled = "disabled"
	PastUnknown  = "unknown" // It does not answer.
)

// PastServer tells what the history of a server has.
type PastServer struct {
	Name  string `json:"name"`
	State string `json:"state"`
	// Since is there if the history is partial: some alerts that ended before may be missing.
	Since time.Time `json:"since,omitzero"`
	// Silent is how many instances of a cluster do not answer, although another one does. Something may
	// have happened while only they were there.
	Silent int    `json:"silent"`
	Error  string `json:"error"`
}

// Problem tells what is missing from the history of the server, or nothing.
func (s PastServer) Problem() string {
	name, problem := strconv.Quote(s.Name), s.problem()
	if s.Silent > 0 {
		if problem != "" {
			problem += "; "
		}
		problem += fmt.Sprintf("%d of the instances of the server %s do not answer: what only they saw is missing", s.Silent, name)
	}
	return problem
}

func (s PastServer) problem() string {
	name := strconv.Quote(s.Name)
	switch s.State {
	case PastPartial:
		return "the history of the server " + name + " is only complete since " + s.Since.UTC().Format(time.RFC3339)
	case PastEmpty:
		return "the history of the server " + name + " has no end of an alert yet: it may have started recently"
	case PastNone:
		return "the server " + name + " is an Alertmanager, which has no history"
	case PastDisabled:
		return "the server " + name + " has no history: it is disabled, or its version is older than 0.15.0"
	case PastUnknown:
		return "the server " + name + " does not answer: its history is missing"
	}
	return ""
}

// PastAlert is a time when an alert fired on one or several servers.
type PastAlert struct {
	// ID is the one of the alert that fires now, if any.
	ID          string            `json:"id"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	Level       string            `json:"level"`
	StartsAt    time.Time         `json:"startsAt"`
	// EndsAt is when it was over on all the servers. It is absent if it fires on one of them.
	EndsAt time.Time `json:"endsAt,omitzero"`
	Link   string    `json:"link"`
	// Servers may have the same one several times.
	Servers []PastOnServer `json:"servers"`
}

// PastOnServer is what a server tells of it.
type PastOnServer struct {
	Name     string    `json:"name"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt,omitzero"`
	// Receivers are those that were notified.
	Receivers []string `json:"receivers"`
}

// Past gives the alerts that fired after a time, the last start first, and what each server has.
func (w *Watcher) Past(ctx context.Context, from time.Time) ([]*PastAlert, []PastServer) {
	ctx, cancel := context.WithTimeout(ctx, pastTimeout)
	defer cancel()
	w.mu.Lock()
	sources := slices.Clone(w.sources)
	servers := make([]PastServer, len(sources))
	for i, s := range sources {
		servers[i].Name = s.server.Name
		if strings.HasPrefix(s.result.version, "Alertmanager ") {
			servers[i].State = PastNone
		}
	}
	w.mu.Unlock()
	found := make([][]*PastAlert, len(sources))
	var all sync.WaitGroup
	for i, s := range sources {
		if servers[i].State == "" {
			all.Go(func() { found[i] = s.past(ctx, from, &servers[i]) })
		}
	}
	all.Wait()
	return mergePast(slices.Concat(found...)), servers
}

// instancePast is the history of one instance.
type instancePast struct {
	alerts []*PastAlert
	// since is when the history starts to be complete. It is zero if no alert ever ended.
	since time.Time
	err   error
}

// past reads all the instances of a server: they do not share their history, and one that was stopped
// misses a part of it.
func (s *Source) past(ctx context.Context, from time.Time, server *PastServer) []*PastAlert {
	answers := make([]instancePast, len(s.clients))
	var all sync.WaitGroup
	for i, client := range s.clients {
		all.Go(func() { answers[i] = readPast(ctx, client, s.server.Name, from) })
	}
	all.Wait()
	var (
		alerts   []*PastAlert
		failure  error
		answered bool
	)
	for _, a := range answers {
		if a.err != nil {
			if !errors.Is(a.err, ErrNotFound) && !errors.Is(a.err, errNoPast) {
				server.Silent++
			}
			if failure == nil || errors.Is(failure, ErrNotFound) || errors.Is(failure, errNoPast) { // Another instance may tell more.
				failure = a.err
			}
			continue
		}
		answered = true
		alerts = append(alerts, a.alerts...)
		if !a.since.IsZero() && (server.Since.IsZero() || a.since.Before(server.Since)) {
			server.Since = a.since
		}
	}
	if !answered {
		server.Silent = 0 // The state tells it.
	} else if server.Silent > 0 {
		server.Error = OneLine(failure.Error())
	}
	switch {
	case !answered && errors.Is(failure, errNoPast):
		server.State = PastNone
	case !answered && errors.Is(failure, ErrNotFound):
		server.State = PastDisabled
	case !answered:
		server.State, server.Error = PastUnknown, OneLine(failure.Error())
	case server.Since.IsZero():
		server.State = PastEmpty
	case server.Since.After(from):
		server.State = PastPartial
	default:
		server.State, server.Since = PastComplete, time.Time{}
	}
	if len(s.clients) == 1 {
		return alerts
	}
	// The instances see the same alert a little sooner or later. For the page, they are one server.
	alerts = mergePast(alerts)
	for _, a := range alerts {
		one := PastOnServer{Name: s.server.Name, StartsAt: a.StartsAt, EndsAt: a.EndsAt, Receivers: []string{}}
		for _, instance := range a.Servers {
			one.Receivers = append(one.Receivers, instance.Receivers...)
		}
		slices.Sort(one.Receivers)
		one.Receivers = slices.Compact(one.Receivers)
		a.Servers = []PastOnServer{one}
	}
	return alerts
}

// errNoPast is for an Alertmanager that had not told its version yet.
var errNoPast = errors.New("no history")

func readPast(ctx context.Context, client *httpclient.Client, server string, from time.Time) (all instancePast) {
	type occurrence struct {
		id    string
		start int64
	}
	// An alert that ends while the pages are read is there twice.
	known := map[occurrence]*PastAlert{}
	query := url.Values{"from": {from.UTC().Format(time.RFC3339Nano)}, "limit": {strconv.Itoa(pastPage)}}
	reached := time.Now() // The ends are read from the last one.
	for range maxPastPages {
		var page struct {
			Alerts []struct {
				Labels, Annotations map[string]string
				StartsAt, EndsAt    time.Time
				GeneratorURL        string
				Receivers           []string
			}
			Next            string
			Reached, Oldest time.Time
		}
		if all.err = get(ctx, client, pastPath, query, &page); all.err != nil {
			if errors.Is(all.err, ErrNotFound) && errors.Is(get(ctx, client, "/api/bealerted/v1/status", nil, nil), ErrNotFound) {
				all.err = errNoPast
			}
			return all
		}
		if page.Alerts == nil {
			all.err = errOther
			return all
		}
		all.since = page.Oldest
		for _, a := range page.Alerts {
			key := (&sourceAlert{labels: a.Labels}).mergeKey()
			id := occurrence{key.labels, a.StartsAt.UnixNano()}
			if !a.EndsAt.IsZero() {
				reached = a.EndsAt
			}
			if old := known[id]; old != nil {
				if old.EndsAt.IsZero() {
					old.EndsAt, old.Servers[0].EndsAt = a.EndsAt, a.EndsAt
				}
				continue
			}
			one := &PastAlert{
				ID: key.id, Labels: a.Labels, Annotations: a.Annotations, Level: levelOf(a.Labels), StartsAt: a.StartsAt, EndsAt: a.EndsAt, Link: a.GeneratorURL,
				Servers: []PastOnServer{{server, a.StartsAt, a.EndsAt, append([]string{}, a.Receivers...)}},
			}
			if one.Labels == nil {
				one.Labels = map[string]string{}
			}
			if one.Annotations == nil {
				one.Annotations = map[string]string{}
			}
			known[id] = one
			all.alerts = append(all.alerts, one)
		}
		if !page.Reached.IsZero() {
			reached = page.Reached
		}
		if page.Next == "" {
			return all
		}
		if len(all.alerts) >= maxPast {
			break
		}
		query.Set("cursor", page.Next)
	}
	if reached.After(all.since) {
		all.since = reached
	}
	return all
}

// mergePast gathers what several servers tell of the same alert: the times that overlap are only one, from
// the first start to the last end.
func mergePast(alerts []*PastAlert) []*PastAlert {
	slices.SortStableFunc(alerts, func(a, b *PastAlert) int { return a.StartsAt.Compare(b.StartsAt) })
	last := map[string]*PastAlert{} // By identifier: its last time.
	merged := []*PastAlert{}
	for _, a := range alerts {
		old := last[a.ID]
		if old == nil || !old.EndsAt.IsZero() && !a.StartsAt.Before(old.EndsAt) {
			last[a.ID] = a
			merged = append(merged, a)
			continue
		}
		if a.EndsAt.IsZero() || !old.EndsAt.IsZero() && a.EndsAt.After(old.EndsAt) {
			old.EndsAt = a.EndsAt
		}
		if old.Link == "" {
			old.Link = a.Link
		}
		old.Servers = append(old.Servers, a.Servers...)
	}
	slices.Reverse(merged)
	return merged
}
