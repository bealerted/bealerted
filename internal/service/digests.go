package service

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/digest"
)

// newDigests prepares what sends the digests. There is none without history or receivers.
func (s *Service) newDigests() {
	if s.dispatcher == nil || s.history == nil {
		return
	}
	options := digest.Options{History: s.history, LogOnly: s.options.LogNotifications, Log: s.log, Changed: func() {
		s.persistence.saveDigests()
		s.cluster.Changed()
	}}
	if s.cluster != nil {
		options.Turn = s.cluster.Turn
	}
	s.digests = digest.NewRunner(options)
}

// updateDigests gives the digests of a configuration.
func (s *Service) updateDigests(files loaded, set *channels.Set) {
	if s.digests == nil {
		return
	}
	target := digest.Target{Routing: files.routing, ExternalURL: set.ExternalURL(), Send: set.SendDigest}
	if files.config != nil && files.config.Enabled(config.Digests) {
		target.Digests = files.config.Digests
	}
	s.digests.Update(target)
}

// startDigests gives the digests of the configuration to a new program. This is before the
// cluster, which only shares the digests that are known.
func (s *Service) startDigests() {
	s.reloading.Lock()
	defer s.reloading.Unlock()
	s.mu.Lock()
	files, set := loaded{config: s.config, routing: s.routing}, s.channels
	s.mu.Unlock()
	s.updateDigests(files, set)
	s.persistence.saveDigests()
}

type uiDigestChannel struct {
	Name   string    `json:"name"`
	SentAt time.Time `json:"sentAt,omitzero"`
	Error  string    `json:"error"`
}

func newUIDigestChannels(results map[string]digest.Result) []uiDigestChannel {
	list := []uiDigestChannel{}
	for _, name := range slices.Sorted(maps.Keys(results)) {
		list = append(list, uiDigestChannel{name, results[name].SentAt, results[name].Error})
	}
	return list
}

type uiDigestRun struct {
	At time.Time `json:"at"`
	// State is running, sent, skipped, logged or error.
	State    string            `json:"state"`
	Alerts   int               `json:"alerts"`
	Error    string            `json:"error"`
	Channels []uiDigestChannel `json:"channels"`
}

type uiDigest struct {
	Name     string `json:"name"`
	Schedule string `json:"schedule"`
	Timezone string `json:"timezone"`
	// Period is in seconds.
	Period    float64   `json:"period"`
	Receiver  string    `json:"receiver"`
	Channels  []string  `json:"channels"`
	Matchers  []string  `json:"matchers"`
	GroupBy   []string  `json:"groupBy"`
	SendEmpty bool      `json:"sendEmpty"`
	Next      time.Time `json:"next"`
	// Last is null before the first one.
	Last *uiDigestRun `json:"last"`
}

func digestState(run digest.Run, logOnly bool) string {
	switch {
	case !run.Finished:
		return "running"
	case run.Failed():
		return "error"
	case run.Skipped:
		return "skipped"
	case logOnly:
		return "logged"
	}
	return "sent"
}

// uiDigests gives the digests and their last results.
func (s *Service) uiDigests(w http.ResponseWriter, _ *http.Request) {
	list := []uiDigest{}
	if s.digests != nil {
		for _, r := range s.digests.Status() {
			one := uiDigest{
				Name: r.Name, Schedule: r.Schedule.String(), Timezone: r.Schedule.Location().String(), Period: r.Period.Seconds(),
				Receiver: r.Receiver, Channels: r.Channels, Matchers: r.Filters(), GroupBy: r.GroupBy, SendEmpty: r.SendEmpty, Next: r.Next,
			}
			if run := r.Run; !run.At.IsZero() {
				one.Last = &uiDigestRun{run.At, digestState(run, s.options.LogNotifications), run.Alerts, run.Error, newUIDigestChannels(run.Channels)}
			}
			list = append(list, one)
		}
	}
	write(w, http.StatusOK, list)
}

// digestError answers with an error of a digest.
func (s *Service) digestError(w http.ResponseWriter, name string, err error) {
	if errors.Is(err, digest.ErrUnknown) {
		write(w, http.StatusNotFound, err.Error())
		return
	}
	if errors.Is(err, digest.ErrUnknownChannel) {
		write(w, http.StatusBadRequest, err.Error())
		return
	}
	s.log.Error("the digest cannot be written", "digest", logText(name), "error", logText(err.Error()))
	write(w, http.StatusInternalServerError, err.Error())
}

// uiDigestPreview gives a digest as if it was due now.
func (s *Service) uiDigestPreview(w http.ResponseWriter, r *http.Request) {
	if s.digests == nil {
		write(w, http.StatusNotFound, digest.ErrUnknown.Error())
		return
	}
	name := r.URL.Query().Get("name")
	m, err := s.digests.Preview(r.Context(), name)
	if err != nil {
		s.digestError(w, name, err)
		return
	}
	write(w, http.StatusOK, map[string]any{"title": m.Title, "text": m.Text, "alerts": m.Data.Total})
}

// sendDigest sends a digest at once, and answers when it knows the result.
func (s *Service) sendDigest(w http.ResponseWriter, r *http.Request) {
	s.digestNow(w, r, "digest sent", func(name, _ string) (map[string]digest.Result, error) { return s.digests.SendNow(r.Context(), name) })
}

// testDigest is the same for a digest marked as a test, to one channel or all of them.
func (s *Service) testDigest(w http.ResponseWriter, r *http.Request) {
	s.digestNow(w, r, "digest tested", func(name, channel string) (map[string]digest.Result, error) {
		return s.digests.Test(r.Context(), name, channel)
	})
}

func (s *Service) digestNow(w http.ResponseWriter, r *http.Request, action string, send func(name, channel string) (map[string]digest.Result, error)) {
	if s.digests == nil || s.options.LogNotifications {
		write(w, http.StatusConflict, "this bealerted does not send notifications")
		return
	}
	var posted struct {
		Name    string `json:"name"`
		Channel string `json:"channel"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTestBody)).Decode(&posted); err != nil {
		write(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	results, err := send(posted.Name, posted.Channel)
	if err != nil {
		s.digestError(w, posted.Name, err)
		return
	}
	s.record(r, audit.Event{Action: action, Target: posted.Name, Details: map[string]string{"channel": posted.Channel}})
	write(w, http.StatusOK, newUIDigestChannels(results))
}
