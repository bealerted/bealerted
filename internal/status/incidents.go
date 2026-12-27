package status

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	defaultHistory = 7 * 24 * time.Hour
	maxHistory     = 365 * 24 * time.Hour
	defaultTimeout = 10 * time.Second
	// incidentsDelay is how long ba-incident can be silent before the page tells it.
	incidentsDelay = 5 * time.Minute
	maxIncidents   = 32 << 20
)

// Incidents is where the public messages come from: a ba-incident.
type Incidents struct {
	Connection httpclient.Config
	// History is how long the resolved incidents stay on the page.
	History time.Duration
}

func parseIncidents(p *document.Parser, directory string, n *yaml.Node) *Incidents {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &Incidents{}
	var address string
	history := document.Duration(defaultHistory)
	settings := httpclient.NewSettings(&c.Connection, defaultTimeout)
	fields := settings.Fields()
	fields["url"], fields["history"] = &address, &history
	found := p.Fields(n, "incidents", fields)
	if m := document.Resolve(n); m.Kind != yaml.MappingNode {
		return c
	}
	c.Connection.URL = httpclient.ParseAddress(p, n, found, "url", address)
	settings.Check(p, found, false)
	if c.History = time.Duration(history); c.History < 0 || c.History > maxHistory {
		p.Errorf(found["history"], "history must be from 0 to 365d")
	}
	for _, file := range []*string{
		&c.Connection.PasswordFile, &c.Connection.BearerTokenFile, &c.Connection.TLS.CAFile, &c.Connection.TLS.CertFile, &c.Connection.TLS.KeyFile,
	} {
		if *file != "" && !filepath.IsAbs(*file) {
			*file = filepath.Join(directory, *file)
		}
	}
	return c
}

// client returns nil without a ba-incident.
func (c *Incidents) client() (*httpclient.Client, error) {
	if c == nil {
		return nil, nil
	}
	client, err := httpclient.New(c.Connection)
	if err != nil {
		return nil, fmt.Errorf("incidents: %w", err)
	}
	return client, nil
}

// published is what ba-incident gives.
type published struct {
	Incidents    []IncidentView    `json:"incidents"`
	Maintenances []MaintenanceView `json:"maintenances"`
}

// IncidentView is an incident for the customers.
type IncidentView struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	// Status is investigating, identified, monitoring or resolved.
	Status     string    `json:"status"`
	ResolvedAt time.Time `json:"resolvedAt,omitzero"`
	// Messages have the newest first.
	Messages []MessageView `json:"messages"`
}

// MessageView is a public message, with the status that the incident had.
type MessageView struct {
	At     time.Time `json:"at"`
	Status string    `json:"status"`
	Text   string    `json:"text"`
}

// MaintenanceView is a planned work.
type MaintenanceView struct {
	ID       int64     `json:"id"`
	Title    string    `json:"title"`
	Text     string    `json:"text"`
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
	Active   bool      `json:"active"`
}

func (c *Incidents) read(ctx context.Context, client *httpclient.Client) (*published, error) {
	since := time.Now().Add(-c.History).UTC().Format(time.RFC3339)
	response, err := client.Do(ctx, httpclient.Request{Method: http.MethodGet, Path: "/api/ba-incident/v1/public", Query: url.Values{"since": {since}}, MaxResponse: maxIncidents})
	if err != nil {
		return nil, err
	}
	// Each of them is a pointer: another program would not have these fields.
	var answer struct {
		Incidents    *[]IncidentView
		Maintenances *[]MaintenanceView
	}
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return nil, errors.New("it refuses the password or the token: check basic_auth or bearer_token")
	case response.StatusCode == http.StatusNotFound:
		return nil, errors.New("it has no public content: is it a ba-incident, 0.11.0 or later?")
	case response.StatusCode != http.StatusOK:
		return nil, response.Error()
	case json.Unmarshal(response.Body, &answer) != nil || answer.Incidents == nil || answer.Maintenances == nil:
		return nil, errors.New("it does not answer like ba-incident: check its address")
	}
	p := &published{*answer.Incidents, *answer.Maintenances}
	for i := range p.Incidents {
		slices.Reverse(p.Incidents[i].Messages)
	}
	return p, nil
}

// follow reads the public content again and again, until the end of the context.
func (s *status) follow(ctx context.Context, c *Incidents, client *httpclient.Client, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		p, err := c.read(ctx, client)
		if ctx.Err() != nil {
			return
		}
		s.publish(p, err)
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// publish keeps the last content if ba-incident does not answer: nothing tells that it is over.
func (s *status) publish(p *published, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case err == nil:
		if !s.silentSince.IsZero() {
			s.Log.Info("ba-incident answers again")
		}
		s.published, s.silentSince = p, time.Time{}
	case s.silentSince.IsZero():
		s.silentSince = time.Now()
		s.Log.Error("ba-incident does not answer, its last messages remain", "error", watch.OneLine(err.Error()))
	}
	s.write()
}

// addIncidents adds what ba-incident told to the view. The times decide what is over, as it may no
// longer answer. Nothing tells whose customers a message is for: the page must ask for them.
func (s *status) addIncidents(v *View, p *Page, now time.Time) {
	v.Incidents, v.Maintenances = []IncidentView{}, []MaintenanceView{}
	c := s.current.Incidents
	if c == nil || !p.Messages {
		return
	}
	v.IncidentsUnknown = s.published == nil || !s.silentSince.IsZero() && now.Sub(s.silentSince) >= incidentsDelay
	if s.published == nil {
		return
	}
	for _, i := range s.published.Incidents {
		if i.ResolvedAt.IsZero() || i.ResolvedAt.After(now.Add(-c.History)) {
			v.Incidents = append(v.Incidents, i)
		}
	}
	for _, m := range s.published.Maintenances {
		if m.EndsAt.After(now) {
			m.Active = !m.StartsAt.After(now)
			v.Maintenances = append(v.Maintenances, m)
		}
	}
}

// Open returns the incidents that are not resolved, and Resolved the others, for the page.
func (v *View) Open() []IncidentView { return v.incidents(false) }

// Resolved returns the incidents that are resolved.
func (v *View) Resolved() []IncidentView { return v.incidents(true) }

func (v *View) incidents(resolved bool) []IncidentView {
	return slices.DeleteFunc(slices.Clone(v.Incidents), func(i IncidentView) bool { return i.ResolvedAt.IsZero() == resolved })
}

// Active returns the maintenances in progress, and Planned the next ones, for the page.
func (v *View) Active() []MaintenanceView { return v.maintenances(true) }

// Planned returns the maintenances that did not start.
func (v *View) Planned() []MaintenanceView { return v.maintenances(false) }

func (v *View) maintenances(active bool) []MaintenanceView {
	return slices.DeleteFunc(slices.Clone(v.Maintenances), func(m MaintenanceView) bool { return m.Active != active })
}
