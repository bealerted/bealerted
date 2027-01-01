package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/pattern"
	"github.com/bealerted/bealerted/internal/silence"
)

// maxSilenceBody is the maximum size of a request that creates a silence.
const maxSilenceBody = 1 << 20

// apiSilence is a silence in the format of Alertmanager. The pointers are required.
type apiSilence struct {
	ID          string            `json:"id"`
	Matchers    []apiMatcher      `json:"matchers"`
	StartsAt    *postedTime       `json:"startsAt"`
	EndsAt      *postedTime       `json:"endsAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	CreatedBy   *string           `json:"createdBy"`
	Comment     *string           `json:"comment"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Status      struct {
		State silence.State `json:"state"`
	} `json:"status"`
}

type apiMatcher struct {
	Name    *string `json:"name"`
	Value   *string `json:"value"`
	IsRegex *bool   `json:"isRegex"`
	// IsEqual is true by default.
	IsEqual *bool `json:"isEqual"`
}

func newAPISilence(s *silence.Silence, now time.Time) apiSilence {
	one := apiSilence{
		ID: s.ID, StartsAt: &postedTime{s.StartsAt}, EndsAt: &postedTime{s.EndsAt}, UpdatedAt: s.UpdatedAt,
		CreatedBy: &s.CreatedBy, Comment: &s.Comment, Annotations: s.Annotations, Matchers: newAPIMatchers(s.Matchers),
	}
	one.Status.State = s.State(now)
	return one
}

func newAPIMatchers(matchers labels.Matchers) []apiMatcher {
	var list []apiMatcher
	for _, m := range matchers {
		regex := m.Type == labels.MatchRegexp || m.Type == labels.MatchNotRegexp
		equal := m.Type == labels.MatchEqual || m.Type == labels.MatchRegexp
		list = append(list, apiMatcher{&m.Name, &m.Value, &regex, &equal})
	}
	return list
}

func readMatchers(list []apiMatcher) (labels.Matchers, error) {
	var matchers labels.Matchers
	budget := pattern.Budget{Filters: true}
	for i, m := range list {
		if m.Name == nil || m.Value == nil || m.IsRegex == nil {
			return nil, fmt.Errorf("matchers[%d]: name, value and isRegex are required", i)
		}
		if *m.IsRegex {
			if err := budget.Add("^(?:" + *m.Value + ")$"); err != nil {
				return nil, fmt.Errorf("matchers[%d]: %w", i, err)
			}
		}
		kinds := map[bool]labels.MatchType{false: labels.MatchEqual, true: labels.MatchRegexp}
		if m.IsEqual != nil && !*m.IsEqual {
			kinds = map[bool]labels.MatchType{false: labels.MatchNotEqual, true: labels.MatchNotRegexp}
		}
		matcher, err := labels.NewMatcher(kinds[*m.IsRegex], *m.Name, *m.Value)
		if err != nil {
			return nil, fmt.Errorf("matchers[%d]: %w", i, err)
		}
		matchers = append(matchers, matcher)
	}
	return matchers, nil
}

// silence checks what the client sent.
func (s apiSilence) silence() (silence.Silence, error) {
	for name, missing := range map[string]bool{
		"matchers": len(s.Matchers) == 0, "startsAt": s.StartsAt == nil, "endsAt": s.EndsAt == nil,
		"createdBy": s.CreatedBy == nil, "comment": s.Comment == nil,
	} {
		if missing {
			return silence.Silence{}, fmt.Errorf("%s is required", name)
		}
	}
	result := silence.Silence{
		ID: s.ID, StartsAt: s.StartsAt.UTC(), EndsAt: s.EndsAt.UTC(), CreatedBy: *s.CreatedBy, Comment: *s.Comment, Annotations: s.Annotations,
	}
	var err error
	if result.Matchers, err = readMatchers(s.Matchers); err != nil {
		return silence.Silence{}, err
	}
	return result, nil
}

func (s *Service) listSilences(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	filter, err := matchers(values["filter"])
	if err != nil {
		write(w, http.StatusBadRequest, "invalid filter: "+err.Error())
		return
	}
	states := map[silence.State]bool{}
	for _, state := range []silence.State{silence.Active, silence.Pending, silence.Expired} {
		states[state] = true
		if text := values.Get(string(state)); text != "" {
			if states[state], err = strconv.ParseBool(text); err != nil {
				write(w, http.StatusBadRequest, fmt.Sprintf("invalid %s, want true or false", state))
				return
			}
		}
	}
	now := time.Now()
	list := []apiSilence{}
	for _, one := range s.silences.List(now, filter) {
		if states[one.State(now)] {
			list = append(list, newAPISilence(one, now))
		}
	}
	write(w, http.StatusOK, list)
}

func (s *Service) getSilence(w http.ResponseWriter, r *http.Request) {
	one, err := s.silences.Get(r.PathValue("id"))
	if err != nil {
		write(w, http.StatusNotFound, err.Error())
		return
	}
	write(w, http.StatusOK, newAPISilence(one, time.Now()))
}

func (s *Service) setSilence(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, err error) {
		s.log.Warn("silence refused", "from", client(r), "error", logText(err.Error()))
		write(w, status, err.Error())
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSilenceBody))
	if err != nil {
		status := http.StatusBadRequest
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		refuse(status, err)
		return
	}
	var posted apiSilence
	if err := json.Unmarshal(body, &posted); err != nil {
		refuse(http.StatusBadRequest, fmt.Errorf("invalid silence: %w", err))
		return
	}
	wanted, err := posted.silence()
	if err != nil {
		refuse(http.StatusBadRequest, fmt.Errorf("invalid silence: %w", err))
		return
	}
	if who := accounts.From(r); who.Session {
		wanted.CreatedBy = who.Name // A program tells for whom it acts, not a page.
	}
	previous, _ := s.silences.Get(wanted.ID)
	stored, err := s.silences.Set(wanted)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, silence.ErrNotFound) {
			status = http.StatusNotFound
		}
		refuse(status, err)
		return
	}
	s.silencesChanged()
	log := s.by(r).With("id", logText(stored.ID), "matchers", logText(stored.Matchers.String()), "from", stored.StartsAt, "to", stored.EndsAt,
		"by", logText(stored.CreatedBy), "comment", logText(stored.Comment))
	action := "silence changed"
	switch wanted.ID {
	case "":
		action = "silence created"
	case stored.ID:
	default:
		action = "silence replaced"
		log = log.With("old_id", logText(wanted.ID))
	}
	log.Info(action)
	event := silenceEvent(action, stored)
	if previous != nil {
		event = event.ChangedFrom(silenceEvent("", previous))
	}
	s.record(r, event)
	write(w, http.StatusOK, map[string]string{"silenceID": stored.ID})
}

func (s *Service) expireSilence(w http.ResponseWriter, r *http.Request) {
	ended, err := s.silences.Expire(r.PathValue("id"))
	if err != nil {
		write(w, http.StatusNotFound, err.Error())
		return
	}
	s.silencesChanged()
	s.by(r).Info("silence ended", "id", logText(ended.ID), "matchers", logText(ended.Matchers.String()))
	s.record(r, audit.Event{Action: "silence ended", Target: ended.Matchers.String(), TargetID: ended.ID, Details: map[string]string{"comment": ended.Comment}})
	w.WriteHeader(http.StatusOK)
}
