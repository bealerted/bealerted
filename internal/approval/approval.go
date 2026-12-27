// Package approval shows the runs of ba-action that wait for someone in other programs, and gives it
// their answers.
package approval

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	apiPath        = "/api/ba-action/v1/"
	defaultTimeout = 10 * time.Second
	maxResponse    = 32 << 20
)

// Server is a ba-action.
type Server struct {
	// Name is unique.
	Name       string
	Connection httpclient.Config
}

// Parse reads a list of ba-action, which may be empty. Relative paths start from the directory.
func Parse(p *document.Parser, directory string, n *yaml.Node) []Server {
	var all []Server
	names := map[string]bool{}
	for _, item := range p.Items(n, "actions") {
		var s Server
		found := httpclient.Read(p, directory, item, "ba-action", &s.Connection, defaultTimeout, "", map[string]any{"name": &s.Name})
		if m := document.Resolve(item); m == nil || m.Kind != yaml.MappingNode {
			continue
		}
		if p.Required(item, found, "name", s.Name) && names[s.Name] {
			p.Errorf(item, "ba-action %q is defined twice", s.Name)
		}
		if found["url"] == nil {
			p.Errorf(item, "url is required")
		}
		names[s.Name] = true
		all = append(all, s)
	}
	return all
}

// Check finds what cannot work, such as a missing certificate.
func Check(servers []Server) error {
	_, err := clients(servers)
	return err
}

func clients(servers []Server) ([]*httpclient.Client, error) {
	all := make([]*httpclient.Client, len(servers))
	var errs []error
	for i, s := range servers {
		var err error
		if all[i], err = httpclient.New(s.Connection); err != nil {
			errs = append(errs, fmt.Errorf("ba-action %q: %w", s.Name, err))
		}
	}
	return all, errors.Join(errs...)
}

// Waiting is a run that waits for an answer.
type Waiting struct {
	// Server is the ba-action, and ID the run.
	Server string `json:"server"`
	ID     string `json:"id"`
	Title  string `json:"title"`
	// Does tells what would run.
	Does  string    `json:"does"`
	Since time.Time `json:"since"`
	// Reasons are what the conditions found, and Alerts the labels of the alerts among them.
	Reasons []string            `json:"reasons"`
	Alerts  []map[string]string `json:"alerts"`
	// Needed is how many people must agree, and Agreed those who did.
	Needed int         `json:"needed"`
	Agreed []Agreement `json:"agreed"`
}

// Agreement is one of the approvals that a run needs.
type Agreement struct {
	Name string `json:"name"`
	// Through is the account of the program that gave the answer of this person, or is empty.
	Through string    `json:"through,omitempty"`
	At      time.Time `json:"at"`
}

// Progress tells which approval was given, such as "1 of 2", or nothing if the run needs a single one.
func (w *Waiting) Progress(missing int) string {
	if w.Needed < 2 {
		return ""
	}
	return fmt.Sprintf("%d of %d", w.Needed-missing, w.Needed)
}

// Status tells whether a ba-action answers. What waits there is unknown otherwise.
type Status struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
}

// View is what a page shows.
type View struct {
	Servers []Status  `json:"servers"`
	Waiting []Waiting `json:"waiting"`
}

// source is a ba-action, with its last answer.
type source struct {
	name    string
	client  *httpclient.Client
	status  Status
	waiting []Waiting
	// turn orders the reads: the answer of an older one must not replace a newer one.
	turn, shown uint64
}

// Follower reads the runs that wait, again and again.
type Follower struct {
	log *slog.Logger
	// changed is called after each read. It can use the lock of the program.
	changed func()

	loops sync.WaitGroup
	stop  context.CancelFunc

	mu      sync.Mutex
	sources []*source
}

// New returns a follower without any ba-action.
func New(log *slog.Logger, changed func()) *Follower { return &Follower{log: log, changed: changed} }

// Wait returns once the reads have stopped, after the end of the context of Update.
func (f *Follower) Wait() { f.loops.Wait() }

// Update follows other servers, instead of the previous ones.
func (f *Follower) Update(ctx context.Context, servers []Server, interval time.Duration) error {
	clients, err := clients(servers)
	if err != nil {
		return err
	}
	if f.stop != nil {
		f.stop()
		f.loops.Wait()
	}
	sources := make([]*source, len(servers))
	f.mu.Lock()
	for i, s := range servers {
		sources[i] = &source{name: s.Name, client: clients[i], status: Status{Name: s.Name}}
		for _, old := range f.sources { // Until the first read.
			if old.name == s.Name {
				sources[i].status, sources[i].waiting = old.status, old.waiting
			}
		}
	}
	f.sources = sources
	f.mu.Unlock()
	f.changed()
	ctx, f.stop = context.WithCancel(ctx)
	for _, s := range sources {
		f.loops.Go(func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				f.read(ctx, s)
				select {
				case <-ticker.C:
				case <-ctx.Done():
					return
				}
			}
		})
	}
	return nil
}

// View returns what is known, the oldest runs first.
func (f *Follower) View() View {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := View{Servers: []Status{}, Waiting: []Waiting{}}
	for _, s := range f.sources {
		v.Servers = append(v.Servers, s.status)
		v.Waiting = append(v.Waiting, s.waiting...)
	}
	slices.SortStableFunc(v.Waiting, func(a, b Waiting) int { return a.Since.Compare(b.Since) })
	return v
}

func (f *Follower) read(ctx context.Context, s *source) {
	f.mu.Lock()
	s.turn++
	turn := s.turn
	f.mu.Unlock()
	waiting, err := s.ask(ctx)
	if ctx.Err() != nil {
		return
	}
	f.mu.Lock()
	if turn < s.shown {
		f.mu.Unlock()
		return
	}
	s.shown = turn
	before := s.status.Error
	s.waiting, s.status.Error = waiting, ""
	if err != nil { // Nothing can be approved there.
		s.status.Error = watch.OneLine(err.Error())
	}
	after := s.status.Error
	f.mu.Unlock()
	switch {
	case after != "" && before == "":
		f.log.Error("ba-action does not answer, what waits there is unknown", "name", s.name, "error", after)
	case after == "" && before != "":
		f.log.Info("ba-action answers again", "name", s.name)
	}
	f.changed()
}

func (s *source) ask(ctx context.Context) ([]Waiting, error) {
	response, err := s.client.Do(ctx, httpclient.Request{Method: http.MethodGet, Path: apiPath + "actions", MaxResponse: maxResponse})
	if err != nil {
		return nil, err
	}
	var answer struct {
		// Another program would not have this field.
		Actions *[]struct {
			Title, Does string
			Approval    *struct {
				ID      string
				Since   time.Time
				Reasons []string
				Alerts  []map[string]string
				Needed  int
				Agreed  []Agreement
			}
		}
	}
	switch {
	case response.StatusCode == http.StatusUnauthorized:
		return nil, errAccount
	case response.StatusCode == http.StatusNotFound:
		return nil, errOther
	case response.StatusCode != http.StatusOK:
		return nil, response.Error()
	case json.Unmarshal(response.Body, &answer) != nil || answer.Actions == nil:
		return nil, errOther
	}
	var all []Waiting
	for _, a := range *answer.Actions {
		if r := a.Approval; r != nil {
			all = append(all, Waiting{s.name, r.ID, a.Title, a.Does, r.Since, append([]string{}, r.Reasons...), append([]map[string]string{}, r.Alerts...), max(r.Needed, 1), append([]Agreement{}, r.Agreed...)}) // Before 0.18.0, one was always enough.
		}
	}
	return all, nil
}

var (
	errAccount = errors.New("it refuses the name or the password: check basic_auth")
	errOther   = errors.New("it does not answer like ba-action: check its address")
	// ErrLost tells that the answer may have been received or not.
	ErrLost = errors.New("nobody knows whether ba-action received the answer, look at its page")
	// ErrUnknown tells that the ba-action is not in the configuration.
	ErrUnknown = errors.New("unknown ba-action")
)

// Answer gives what a person decided, and returns how many other people must still agree before the run.
// It returns once what waits is read again.
func (f *Follower) Answer(ctx context.Context, server, id string, approve bool, person string) (missing int, err error) {
	f.mu.Lock()
	i := slices.IndexFunc(f.sources, func(s *source) bool { return s.name == server })
	if i < 0 {
		f.mu.Unlock()
		return 0, ErrUnknown
	}
	s := f.sources[i]
	f.mu.Unlock()
	body, err := json.Marshal(map[string]any{"id": id, "approve": approve, "onBehalfOf": person})
	if err != nil {
		return 0, err
	}
	// Once there is a connection, nobody knows what ba-action received.
	var connected atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	response, err := s.client.Do(traced, httpclient.Request{Method: http.MethodPost, Path: apiPath + "approvals", ContentType: "application/json", Body: body, MaxResponse: maxResponse, Once: true})
	f.read(ctx, s)
	switch {
	case err != nil && connected.Load():
		return 0, fmt.Errorf("%w: %s", ErrLost, watch.OneLine(err.Error()))
	case err != nil:
		return 0, errors.New(watch.OneLine(err.Error()))
	case response.StatusCode == http.StatusOK:
		var done struct{ Missing int }
		_ = json.Unmarshal(response.Body, &done) // Before 0.18.0, it said nothing: one was always enough.
		return done.Missing, nil
	case response.StatusCode == http.StatusUnauthorized:
		return 0, errAccount
	case response.StatusCode == http.StatusForbidden:
		return 0, errors.New("ba-action refuses the account of this program: it needs the role editor")
	case response.StatusCode == http.StatusNotFound:
		return 0, errOther
	}
	var text string
	if json.Unmarshal(response.Body, &text) != nil {
		if response.StatusCode >= http.StatusInternalServerError { // A proxy, not ba-action.
			return 0, fmt.Errorf("%w: %w", ErrLost, response.Error())
		}
		return 0, response.Error()
	}
	return 0, errors.New(watch.OneLine(cmp.Or(strings.TrimSpace(text), response.Status)))
}
