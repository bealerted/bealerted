package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/recurring"
)

// planInterval is how often the silences of the next periods are created. They exist some days
// before their start: it does not need to be precise.
const planInterval = 15 * time.Second

// apiRecurring is a silence that comes back.
type apiRecurring struct {
	ID       string       `json:"id"`
	Matchers []apiMatcher `json:"matchers"`
	// Schedule is a cron expression, in the time zone.
	Schedule  string    `json:"schedule"`
	TimeZone  string    `json:"timeZone"`
	Duration  string    `json:"duration"`
	CreatedBy string    `json:"createdBy"`
	Comment   string    `json:"comment"`
	UpdatedAt time.Time `json:"updatedAt"`
	// Next is the current period, or the next one. It is null if there is none.
	Next *apiPeriod `json:"next"`
	// Silences are the identifiers of its silences that are not over.
	Silences []string `json:"silences"`
}

type apiPeriod struct {
	StartsAt time.Time `json:"startsAt"`
	EndsAt   time.Time `json:"endsAt"`
}

func newAPIRecurring(one *recurring.Silence, silences []string, now time.Time) apiRecurring {
	answer := apiRecurring{
		ID: one.ID, Matchers: newAPIMatchers(one.Matchers), Schedule: one.Schedule, TimeZone: one.TimeZone, Duration: one.Duration.String(),
		CreatedBy: one.CreatedBy, Comment: one.Comment, UpdatedAt: one.UpdatedAt, Silences: append([]string{}, silences...),
	}
	if start, end := one.Next(now); !start.IsZero() {
		answer.Next = &apiPeriod{start, end}
	}
	return answer
}

func (s *Service) recurringAPI(mux *http.ServeMux) {
	for path, handler := range map[string]http.HandlerFunc{
		"GET /api/bealerted/v1/recurring-silences":         s.listRecurring,
		"POST /api/bealerted/v1/recurring-silences":        s.setRecurring,
		"DELETE /api/bealerted/v1/recurring-silences/{id}": s.deleteRecurring,
	} {
		mux.Handle(path, s.feature(config.RecurringSilences, http.StatusNotFound, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.recurring == nil {
				write(w, http.StatusNotFound, "this bealerted only evaluates rules: it has no route")
				return
			}
			handler(w, r)
		})))
	}
}

func (s *Service) listRecurring(w http.ResponseWriter, _ *http.Request) {
	now := time.Now()
	silences := map[string][]string{}
	for _, one := range s.silences.All() {
		if one.Period != nil && now.Before(one.EndsAt) {
			silences[one.Period.Recurring] = append(silences[one.Period.Recurring], one.ID)
		}
	}
	list := []apiRecurring{}
	for _, one := range s.recurring.List() {
		list = append(list, newAPIRecurring(one, silences[one.ID], now))
	}
	write(w, http.StatusOK, list)
}

func (s *Service) setRecurring(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, err error) {
		s.log.Warn("recurring silence refused", "from", client(r), "error", logText(err.Error()))
		write(w, status, err.Error())
	}
	var posted apiRecurring
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSilenceBody)).Decode(&posted); err != nil {
		refuse(http.StatusBadRequest, fmt.Errorf("invalid recurring silence: %w", err))
		return
	}
	wanted := recurring.Silence{ID: posted.ID, Schedule: posted.Schedule, TimeZone: posted.TimeZone, CreatedBy: posted.CreatedBy, Comment: posted.Comment}
	var err error
	if wanted.Matchers, err = readMatchers(posted.Matchers); err == nil {
		wanted.Duration, err = model.ParseDuration(posted.Duration)
	}
	if err != nil {
		refuse(http.StatusBadRequest, fmt.Errorf("invalid recurring silence: %w", err))
		return
	}
	if who := accounts.From(r); who.Session {
		wanted.CreatedBy = who.Name // As for a silence.
	}
	before := s.recurring.List()
	previous := slices.IndexFunc(before, func(one *recurring.Silence) bool { return one.ID == wanted.ID })
	stored, err := s.recurring.Set(wanted)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, recurring.ErrNotFound) {
			status = http.StatusNotFound
		}
		refuse(status, err)
		return
	}
	s.recurringChanged()
	message := "recurring silence created"
	if wanted.ID != "" {
		message = "recurring silence changed"
	}
	s.by(r).Info(message, "id", logText(stored.ID), "matchers", logText(stored.Matchers.String()), "schedule", logText(stored.Schedule), "time_zone", logText(stored.TimeZone),
		"duration", stored.Duration.String(), "by", logText(stored.CreatedBy), "comment", logText(stored.Comment))
	event := recurringEvent(message, stored)
	if previous >= 0 {
		event = changedFrom(event, recurringEvent("", before[previous]))
	}
	s.record(r, event)
	write(w, http.StatusOK, map[string]string{"id": stored.ID})
}

func (s *Service) deleteRecurring(w http.ResponseWriter, r *http.Request) {
	one, err := s.recurring.Delete(r.PathValue("id"))
	if err != nil {
		write(w, http.StatusNotFound, err.Error())
		return
	}
	s.recurringChanged()
	s.by(r).Info("recurring silence deleted", "id", logText(one.ID), "matchers", logText(one.Matchers.String()))
	s.record(r, audit.Event{Action: "recurring silence deleted", Target: one.Matchers.String(), TargetID: one.ID, Details: map[string]string{"schedule": one.Schedule, "comment": one.Comment}})
	w.WriteHeader(http.StatusOK)
}

// recurringChanged stores the recurring silences, applies them, and gives them to the other
// instances.
func (s *Service) recurringChanged() {
	s.persistence.saveRecurring()
	if !s.planSilences() {
		s.cluster.Changed()
	}
}

// planSilences creates the silences of the next periods. It tells whether something changed.
func (s *Service) planSilences() bool {
	if !s.enabled(config.RecurringSilences) || !s.recurring.Plan(time.Now()) {
		return false
	}
	s.silencesChanged()
	return true
}

func (s *Service) runRecurring(ctx context.Context) {
	ticker := time.NewTicker(planInterval)
	defer ticker.Stop()
	for {
		s.planSilences()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
