package display

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	programTimeout = 10 * time.Second
	maxAnswer      = 32 << 20
)

// feed reads another program again and again. Its last content remains during an outage: nothing
// tells that it is over.
type feed[T any] struct {
	program string
	log     *slog.Logger
	ask     func(context.Context, *httpclient.Client) (*T, error)
	// changed is called after each read, without the lock.
	changed func()

	loop sync.WaitGroup
	stop context.CancelFunc

	mu     sync.Mutex
	config *httpclient.Config
	// content is nil until the first answer, and failedAt is zero while the program answers.
	content  *T
	failedAt time.Time
}

// newClient returns nil without a program.
func newClient(program string, c *httpclient.Config) (*httpclient.Client, error) {
	if c == nil {
		return nil, nil
	}
	client, err := httpclient.New(*c)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", program, err)
	}
	return client, nil
}

// update follows another program, or none.
func (f *feed[T]) update(ctx context.Context, c *httpclient.Config, interval time.Duration) error {
	client, err := newClient(f.program, c)
	if err != nil {
		return err
	}
	if f.stop != nil {
		f.stop()
		f.loop.Wait()
	}
	f.mu.Lock()
	if !reflect.DeepEqual(f.config, c) {
		f.content, f.failedAt = nil, time.Time{}
	}
	f.config = c
	f.mu.Unlock()
	f.changed()
	ctx, f.stop = context.WithCancel(ctx)
	if client == nil {
		return nil
	}
	f.loop.Go(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			content, err := f.ask(ctx, client)
			if ctx.Err() != nil {
				return
			}
			f.store(content, err)
			f.changed()
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	})
	return nil
}

func (f *feed[T]) store(content *T, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case err == nil:
		if !f.failedAt.IsZero() {
			f.log.Info(f.program + " answers again")
		}
		f.content, f.failedAt = content, time.Time{}
	case f.failedAt.IsZero():
		f.failedAt = time.Now()
		f.log.Error(f.program+" does not answer, the screens show what it told before", "error", watch.OneLine(err.Error()))
	}
}

// current returns the last content, which is empty if there is none, and the state of the program.
func (f *feed[T]) current() (T, Program) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := Program{Name: f.program, State: "up", Since: f.failedAt, Known: f.content != nil}
	switch {
	case !f.failedAt.IsZero():
		p.State = "down"
	case !p.Known:
		p.State = "unknown"
	}
	if !p.Known {
		var none T
		return none, p
	}
	return *f.content, p
}

// tickets is what ba-incident tells.
type tickets struct {
	open         []openIncident
	maintenances []plannedWork
	// public has the incidents that were announced, by identifier.
	public map[int64]publicIncident
}

type openIncident struct {
	ID        int64
	Title     string
	Level     string
	Status    string
	CreatedAt time.Time
	// Alerts are their identifiers, the same in all the programs.
	Alerts []string
}

type publicIncident struct {
	ID     int64
	Title  string
	Status string
}

type plannedWork struct {
	ID                 int64
	Title, PublicTitle string
	StartsAt, EndsAt   time.Time
}

func readIncidents(ctx context.Context, client *httpclient.Client) (*tickets, error) {
	// Another program would not have these fields.
	var open struct{ Incidents *[]openIncident }
	var planned struct{ Maintenances *[]plannedWork }
	var public struct{ Incidents *[]publicIncident }
	for _, one := range []struct {
		path   string
		answer any
	}{{"incidents/open", &open}, {"maintenances", &planned}, {"public", &public}} {
		if err := get(ctx, client, "/api/ba-incident/v1/"+one.path, one.answer); err != nil {
			return nil, err
		}
	}
	if open.Incidents == nil || planned.Maintenances == nil || public.Incidents == nil {
		return nil, errOther
	}
	t := &tickets{*open.Incidents, *planned.Maintenances, map[int64]publicIncident{}}
	for _, one := range *public.Incidents {
		t.public[one.ID] = one
	}
	return t, nil
}

func readProducts(ctx context.Context, client *httpclient.Client) (*[]Product, error) {
	var answer struct{ Products *[]Product }
	if err := get(ctx, client, "/api/ba-status/v1/status", &answer); err != nil {
		return nil, err
	}
	if answer.Products == nil {
		return nil, errOther
	}
	return answer.Products, nil
}

var errOther = errors.New("this is not its answer: check its address and its version")

func get(ctx context.Context, client *httpclient.Client, path string, answer any) error {
	response, err := client.Do(ctx, httpclient.Request{Method: http.MethodGet, Path: path, MaxResponse: maxAnswer})
	switch {
	case err != nil:
		return err
	case response.StatusCode == http.StatusUnauthorized:
		return errors.New("it refuses the name or the password: check basic_auth")
	case response.StatusCode == http.StatusNotFound:
		return errOther
	case response.StatusCode != http.StatusOK:
		return response.Error()
	case json.Unmarshal(response.Body, answer) != nil:
		return errOther
	}
	return nil
}

// Program tells whether another program answers, as for a server.
type Program struct {
	Name  string    `json:"name"`
	State string    `json:"state"`
	Since time.Time `json:"since,omitzero"`
	// Known is false if it never answered.
	Known bool `json:"known"`
}

// Incident is an open incident of ba-incident. Without internal_details, its title and its status
// are those that the customers can read, or are empty.
type Incident struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Level     string    `json:"level"`
	CreatedAt time.Time `json:"createdAt,omitzero"`
}

// Maintenance is in progress, or starts soon. Its title is empty as for an incident.
type Maintenance struct {
	ID       int64     `json:"id"`
	Title    string    `json:"title"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	Active   bool      `json:"active"`
}

// Product is a product of ba-status, as its customers see it.
type Product struct {
	Title string `json:"title"`
	// State is operational, degraded, unavailable or unknown.
	State string    `json:"state"`
	Since time.Time `json:"since,omitzero"`
}

// soon is how long before its start a maintenance is on the screens.
const soon = 24 * time.Hour

// incidents returns what a screen shows of the open ones.
func (t tickets) incidents(internal bool) []Incident {
	list := []Incident{}
	for _, one := range t.open {
		i := Incident{ID: one.ID, CreatedAt: one.CreatedAt}
		if internal {
			i.Title, i.Status, i.Level = one.Title, one.Status, one.Level
		} else if public, exists := t.public[one.ID]; exists {
			i.Title, i.Status = public.Title, public.Status
		}
		list = append(list, i)
	}
	return list
}

// planned returns the maintenances in progress, then the next ones. The time decides, as
// ba-incident may no longer answer.
func (t tickets) planned(internal bool, now time.Time) []Maintenance {
	active, next := []Maintenance{}, []Maintenance{}
	for _, one := range t.maintenances { // The first to start first.
		m := Maintenance{ID: one.ID, Title: strings.TrimSpace(one.PublicTitle), StartsAt: one.StartsAt, EndsAt: one.EndsAt, Active: !one.StartsAt.After(now)}
		if internal {
			m.Title = cmp.Or(one.Title, m.Title)
		}
		switch {
		case !m.EndsAt.After(now) || m.StartsAt.After(now.Add(soon)):
		case m.Active:
			active = append(active, m)
		default:
			next = append(next, m)
		}
	}
	return append(active, next...)
}
