package dashboard

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	incidentsPath    = "/api/ba-incident/v1/incidents"
	incidentsTimeout = 10 * time.Second
	maxIncidents     = 32 << 20
)

// Incidents is the ba-incident where the page creates incidents.
type Incidents struct {
	Connection httpclient.Config
	// External is its address for the people. It may be empty: the page then has no link.
	External string
}

func parseIncidents(p *document.Parser, directory string, n *yaml.Node) *Incidents {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &Incidents{}
	found := httpclient.Read(p, directory, n, "incidents", &c.Connection, incidentsTimeout, "", map[string]any{"external_url": &c.External})
	if document.Resolve(n).Kind != yaml.MappingNode {
		return c
	}
	if found["url"] == nil {
		p.Errorf(n, "url is required")
	}
	if c.External != "" {
		u, err := httpclient.BaseAddress(c.External)
		if err != nil {
			p.Errorf(found["external_url"], "invalid external_url, want http://host:port or https://host:port, without credentials nor parameters")
			return c
		}
		c.External = u.String()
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

// IncidentsView is what the page shows of ba-incident.
type IncidentsView struct {
	ExternalURL string `json:"externalURL"`
	// Error tells why ba-incident does not answer. The incidents are then the last known ones.
	Error string `json:"error"`
	// Open are the incidents that are not resolved and have alerts, the newest first.
	Open []OpenIncident `json:"open"`
}

// OpenIncident is an incident that is not resolved.
type OpenIncident struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
	// Alerts are the identifiers of its alerts, the same as on the page.
	Alerts []string `json:"alerts"`
}

// NewIncident is what the page sends to create an incident.
type NewIncident struct {
	Title string `json:"title"`
	Level string `json:"level"`
	// Text is the first message, for the team. It may be empty.
	Text   string   `json:"text"`
	Alerts []string `json:"alerts"`
	// CreatedBy is ignored if the person is logged in.
	CreatedBy string `json:"createdBy"`
}

// incidents reads the open incidents again and again, and creates others.
type incidents struct {
	log *slog.Logger
	// changed is called after each read, without the lock.
	changed func()

	loop sync.WaitGroup
	stop context.CancelFunc

	mu     sync.Mutex
	client *httpclient.Client
	config *Incidents
	view   *IncidentsView
	// turn orders the reads: the answer of an older one must not replace a newer one.
	turn, shown uint64
}

// update follows another ba-incident, or none.
func (f *incidents) update(ctx context.Context, c *Incidents, interval time.Duration) error {
	client, err := c.client()
	if err != nil {
		return err
	}
	if f.stop != nil {
		f.stop()
		f.loop.Wait()
	}
	f.mu.Lock()
	// A reload during an outage says nothing about the open incidents.
	if !reflect.DeepEqual(f.config, c) {
		f.view = nil
		if c != nil {
			f.view = &IncidentsView{ExternalURL: c.External, Open: []OpenIncident{}}
		}
	}
	f.config, f.client = c, client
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
			f.read(ctx, client)
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
	})
	return nil
}

// current returns a copy for the page, or nil without a ba-incident.
func (f *incidents) current() *IncidentsView {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.view == nil {
		return nil
	}
	view := *f.view
	return &view
}

func (f *incidents) read(ctx context.Context, client *httpclient.Client) {
	f.mu.Lock()
	f.turn++
	turn := f.turn
	f.mu.Unlock()
	open, err := readOpen(ctx, client)
	if ctx.Err() != nil {
		return
	}
	f.mu.Lock()
	if turn < f.shown || f.client != client { // After a reload, it may be another ba-incident.
		f.mu.Unlock()
		return
	}
	f.shown = turn
	before := f.view.Error
	f.view.Error = ""
	if err != nil { // Nothing tells that the incidents are over.
		f.view.Error = watch.OneLine(err.Error())
	} else {
		f.view.Open = open
	}
	after := f.view.Error
	f.mu.Unlock()
	switch {
	case after != "" && before == "":
		f.log.Error("ba-incident does not answer, its last incidents remain", "error", after)
	case after == "" && before != "":
		f.log.Info("ba-incident answers again")
	}
	f.changed()
}

var (
	errIncidentAccount = errors.New("it refuses the name or the password: check basic_auth")
	errNoIncident      = errors.New("it does not answer like ba-incident 0.14.0 or later: check its address and its version")
	// errLost tells that the incident may exist or not.
	errLost = errors.New("nobody knows whether the incident is created, look at ba-incident before you try again")
)

func readOpen(ctx context.Context, client *httpclient.Client) ([]OpenIncident, error) {
	response, err := client.Do(ctx, httpclient.Request{Method: http.MethodGet, Path: incidentsPath + "/open", MaxResponse: maxIncidents})
	if err != nil {
		return nil, err
	}
	// Another program would not have this field.
	var answer struct{ Incidents *[]OpenIncident }
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return nil, errIncidentAccount
	case response.StatusCode == http.StatusNotFound:
		return nil, errNoIncident
	case response.StatusCode != http.StatusOK:
		return nil, refused(response)
	case json.Unmarshal(response.Body, &answer) != nil || answer.Incidents == nil:
		return nil, errNoIncident
	}
	for _, one := range *answer.Incidents {
		if one.ID <= 0 {
			return nil, errNoIncident
		}
	}
	return slices.DeleteFunc(*answer.Incidents, func(i OpenIncident) bool { return len(i.Alerts) == 0 }), nil
}

// refused returns the reason that ba-incident gives.
func refused(response *httpclient.Response) error {
	var answer struct{ Error string }
	if json.Unmarshal(response.Body, &answer) != nil || strings.TrimSpace(answer.Error) == "" {
		return response.Error()
	}
	return errors.New(watch.OneLine(strings.TrimSpace(answer.Error)))
}

// create returns the identifier of the new incident, once the page has it. The request is sent only
// once.
func (f *incidents) create(ctx context.Context, one NewIncident, person string) (int64, error) {
	f.mu.Lock()
	client := f.client
	f.mu.Unlock()
	if client == nil {
		return 0, errors.New("the configuration has no incidents")
	}
	body, err := json.Marshal(map[string]any{"title": one.Title, "level": one.Level, "text": one.Text, "alerts": one.Alerts, "onBehalfOf": person})
	if err != nil {
		return 0, err
	}
	// Once there is a connection, nobody knows what ba-incident received.
	var connected atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	response, err := client.Do(traced, httpclient.Request{Method: http.MethodPost, Path: incidentsPath, ContentType: "application/json", Body: body, MaxResponse: maxIncidents, Once: true})
	f.read(ctx, client)
	switch {
	case err != nil && connected.Load():
		return 0, fmt.Errorf("%w: %s", errLost, watch.OneLine(err.Error()))
	case err != nil:
		return 0, errors.New(watch.OneLine(err.Error()))
	case response.StatusCode == http.StatusUnauthorized:
		return 0, errIncidentAccount
	case response.StatusCode == http.StatusForbidden:
		return 0, errors.New("ba-incident refuses the account of ba-dashboard: it needs the role editor")
	case response.StatusCode == http.StatusNotFound:
		return 0, errNoIncident
	}
	var made struct {
		ID    int64
		Error string
	}
	if json.Unmarshal(response.Body, &made) != nil || response.StatusCode == http.StatusOK && made.ID <= 0 || response.StatusCode >= http.StatusInternalServerError && made.Error == "" {
		return 0, fmt.Errorf("%w: %s", errLost, response.Status) // A proxy, not ba-incident.
	}
	if response.StatusCode != http.StatusOK {
		return 0, refused(response)
	}
	return made.ID, nil
}

func (d *dashboard) createIncident(w http.ResponseWriter, r *http.Request) {
	who := accounts.From(r)
	switch {
	case d.config().ReadOnly:
		reply(w, http.StatusForbidden, "this ba-dashboard is read-only")
		return
	case !who.Editor:
		reply(w, http.StatusForbidden, "your account can only read")
		return
	}
	var one NewIncident
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		err = json.Unmarshal(data, &one)
	}
	person := cmp.Or(who.Name, strings.TrimSpace(one.CreatedBy))
	switch {
	case err != nil:
	case person == "":
		err = errors.New("createdBy is required")
	case len(one.Alerts) == 0:
		err = errors.New("choose at least one alert")
	}
	if err != nil {
		reply(w, http.StatusBadRequest, "invalid request: "+watch.OneLine(err.Error()))
		return
	}
	// Once it is started, it does not depend on the browser.
	id, err := d.incidents.create(context.WithoutCancel(r.Context()), one, person)
	d.recordIncident(r, one, person, id, err)
	if err != nil {
		d.Log.Warn("the incident is not created", "by", watch.OneLine(person), "error", watch.OneLine(err.Error()))
		reply(w, http.StatusBadGateway, err.Error())
		return
	}
	d.Log.Info("incident created", "id", strconv.FormatInt(id, 10), "alerts", len(one.Alerts), "by", watch.OneLine(person))
	reply(w, http.StatusOK, map[string]int64{"id": id})
}
