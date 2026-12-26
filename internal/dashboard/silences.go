package dashboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/watch"
)

// maxBody is far more than a silence needs.
const maxBody = 1 << 20

// Change is what the page sends: a silence, except to end one, and where.
type Change struct {
	Targets     []watch.Target    `json:"targets"`
	Matchers    []watch.Matcher   `json:"matchers"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
	CreatedBy   string            `json:"createdBy"`
	Comment     string            `json:"comment"`
	Annotations map[string]string `json:"annotations"`
}

// ChangeResult is the result on one server. The error is empty if it did the change.
type ChangeResult struct {
	watch.Target
	Error string `json:"error"`
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // The client may be gone.
}

// session tells who opens the page, as the rest is the same for everyone.
func (d *dashboard) session(w http.ResponseWriter, r *http.Request) {
	reply(w, http.StatusOK, struct {
		accounts.Session
		Audit bool `json:"audit"`
	}{accounts.SessionOf(r), d.journal.Enabled()})
}

// change reads and checks a change, and does it on all its servers at the same time.
func (d *dashboard) change(end bool, one func(ctx context.Context, s *watch.Source, c *Change, id string) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.config().ReadOnly {
			reply(w, http.StatusForbidden, "this ba-dashboard is read-only")
			return
		}
		who := accounts.From(r)
		if !who.Editor {
			reply(w, http.StatusForbidden, "your account can only read")
			return
		}
		var c Change
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err == nil {
			err = json.Unmarshal(data, &c)
		}
		var sources []*watch.Source
		if err == nil {
			sources, err = d.targets(c.Targets)
		}
		if err != nil {
			reply(w, http.StatusBadRequest, "invalid request: "+watch.OneLine(err.Error()))
			return
		}
		if who.Name != "" {
			c.CreatedBy = who.Name
		}
		// Once it is started, it does not depend on the browser.
		ctx := context.WithoutCancel(r.Context())
		results, lost := make([]ChangeResult, len(sources)), make([]bool, len(sources))
		before, known := d.shown(c.Targets)
		var wg sync.WaitGroup
		for i, s := range sources {
			wg.Go(func() {
				results[i].Target = c.Targets[i]
				id, err := one(ctx, s, &c, c.Targets[i].ID)
				if err != nil {
					results[i].Error, lost[i] = watch.OneLine(err.Error()), watch.Lost(err)
					d.Log.Warn("silence not changed", "server", s.Name(), "id", watch.OneLine(c.Targets[i].ID), "by", watch.OneLine(c.CreatedBy), "error", results[i].Error)
					return
				}
				results[i].ID = id
				s.Refresh(ctx)
			})
		}
		wg.Wait()
		d.recordSilence(r, &c, results, lost, end, before, known)
		reply(w, http.StatusOK, results)
	}
}

// targets returns the servers of a change.
func (d *dashboard) targets(targets []watch.Target) ([]*watch.Source, error) {
	if len(targets) == 0 {
		return nil, errors.New("choose at least one server")
	}
	sources := make([]*watch.Source, len(targets))
	for i, target := range targets {
		if sources[i] = d.watcher.Source(target.Server); sources[i] == nil {
			return nil, fmt.Errorf("unknown server %q", target.Server)
		}
		if slices.Index(targets, target) != i {
			return nil, fmt.Errorf("the server %q is given twice", target.Server)
		}
	}
	return sources, nil
}

// setSilence creates a silence, or changes the one that has this identifier.
func (d *dashboard) setSilence(ctx context.Context, s *watch.Source, c *Change, id string) (string, error) {
	switch {
	case len(c.Matchers) == 0:
		return "", errors.New("a silence needs at least one label")
	case strings.TrimSpace(c.CreatedBy) == "" || strings.TrimSpace(c.Comment) == "":
		return "", errors.New("a silence needs an author and a comment")
	}
	body, err := json.Marshal(watch.ServerSilence{
		ID: id, Matchers: c.Matchers, StartsAt: c.StartsAt, EndsAt: c.EndsAt, CreatedBy: c.CreatedBy, Comment: c.Comment, Annotations: c.Annotations,
	})
	if err != nil {
		return "", err
	}
	var answer struct{ SilenceID string }
	err = s.Send(ctx, httpclient.Request{Method: http.MethodPost, Path: "/api/v2/silences", ContentType: "application/json", Body: body, Once: true}, &answer)
	if err != nil {
		if id == "" {
			return "", known(err, "this server has no silences: it only evaluates rules")
		}
		return "", known(err, noSilence)
	}
	d.Log.Info("silence set", "server", s.Name(), "id", watch.OneLine(answer.SilenceID), "to", c.EndsAt, "by", watch.OneLine(c.CreatedBy), "comment", watch.OneLine(c.Comment))
	return answer.SilenceID, nil
}

func (d *dashboard) endSilence(ctx context.Context, s *watch.Source, c *Change, id string) (string, error) {
	if id == "" {
		return "", errors.New("the identifier of the silence is required")
	}
	if err := s.Send(ctx, httpclient.Request{Method: http.MethodDelete, Path: "/api/v2/silence/" + url.PathEscape(id)}, nil); err != nil {
		return "", known(err, noSilence)
	}
	d.Log.Info("silence ended", "server", s.Name(), "id", watch.OneLine(id), "by", watch.OneLine(c.CreatedBy))
	return id, nil
}

const noSilence = "this silence no longer exists"

// known explains that a server does not know what is asked.
func known(err error, text string) error {
	if errors.Is(err, watch.ErrNotFound) {
		return errors.New(text)
	}
	return err
}
