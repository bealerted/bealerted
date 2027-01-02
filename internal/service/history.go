package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/notify"
)

const (
	// historyInterval is how long an alert that is over may wait to be stored.
	historyInterval = time.Second
	// historyPage and maxHistoryPage are the number of alerts of an answer.
	historyPage    = 50
	maxHistoryPage = 500
	// maxWords is how many texts a search may have.
	maxWords = 20
)

// openHistory reads the state of the history, in the storage if there is one.
func (s *Service) openHistory() error {
	options := history.Options{Retention: s.options.HistoryRetention}
	if s.persistence != nil {
		s.persistence.history = &savedFile{name: "history"}
		options.Directory = s.persistence.directory.Path("history")
	}
	var err error
	if s.history, err = history.Open(options); err != nil && s.persistence != nil {
		_ = s.persistence.directory.Close()
	}
	return err
}

// recordRules gives the alerts of the rules to the history. With a dispatcher, they come from
// the store instead.
func (s *Service) recordRules(alerts []notify.Alert) {
	now := time.Now()
	list := make([]*alert.Alert, len(alerts))
	for i, a := range modelAlerts(alerts) {
		list[i] = alert.New(a, now, false)
	}
	s.history.Add(list)
}

// recordSent tells the history what a previous run or another instance notified.
func (s *Service) recordSent(list []dispatch.Sent) {
	if s.history == nil {
		return
	}
	for _, sent := range list {
		firing := make([]model.Fingerprint, 0, len(sent.Firing))
		for _, text := range sent.Firing {
			if id, err := model.ParseFingerprint(text); err == nil {
				firing = append(firing, id)
			}
		}
		s.history.Notified(sent.Receiver, firing)
	}
}

func (s *Service) runHistory(ctx context.Context) {
	ticker := time.NewTicker(historyInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.flushHistory()
		}
	}
}

func (s *Service) flushHistory() {
	if s.history == nil {
		return
	}
	err := s.history.Flush()
	if s.persistence != nil { // In memory, it does not fail.
		s.persistence.history.done(time.Now().Round(0).UTC(), err, s.log)
	}
}

type uiHistory struct {
	// Stored tells whether the history remains after a restart.
	Stored bool `json:"stored"`
	// Retention is in seconds.
	Retention float64 `json:"retention"`
}

type uiPastAlert struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	State        string            `json:"state"`
	StartsAt     time.Time         `json:"startsAt"`
	EndsAt       time.Time         `json:"endsAt,omitzero"`
	GeneratorURL string            `json:"generatorURL"`
	// Receivers are those that were notified.
	Receivers []string `json:"receivers,omitempty"`
}

// uiPastAlerts gives a page of the history of the alerts.
func (s *Service) uiPastAlerts(w http.ResponseWriter, r *http.Request) {
	if s.history == nil {
		write(w, http.StatusNotFound, "the history is disabled")
		return
	}
	q, err := historyQuery(r.URL.Query())
	if err != nil {
		write(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := s.history.List(r.Context(), q)
	switch {
	case errors.Is(err, history.ErrCursor), errors.Is(err, history.ErrSlow):
		write(w, http.StatusBadRequest, err.Error())
		return
	case err != nil && r.Context().Err() == nil:
		s.log.Error("the history cannot be read", "error", err)
		write(w, http.StatusInternalServerError, "the history cannot be read, see the logs")
		return
	}
	answer := struct {
		Alerts []uiPastAlert `json:"alerts"`
		// Next is the cursor of the next page. It is empty after the last one.
		Next string `json:"next"`
		// Reached is there if the page is not full because the search takes long: it is how far
		// it went.
		Reached time.Time `json:"reached,omitzero"`
		Oldest  time.Time `json:"oldest,omitzero"`
	}{Alerts: make([]uiPastAlert, len(page.Alerts)), Next: page.Next, Reached: page.Reached, Oldest: page.Oldest}
	for i, a := range page.Alerts {
		state := "resolved"
		if a.EndsAt.IsZero() {
			state = "firing"
		}
		answer.Alerts[i] = uiPastAlert{texts(a.Labels), texts(a.Annotations), state, a.StartsAt, a.EndsAt, a.GeneratorURL, a.Receivers}
	}
	write(w, http.StatusOK, answer)
}

func texts(set model.LabelSet) map[string]string {
	all := make(map[string]string, len(set))
	for name, value := range set {
		all[string(name)] = string(value)
	}
	return all
}

func historyQuery(values url.Values) (history.Query, error) {
	if n := len(values["word"]); n > maxWords {
		return history.Query{}, fmt.Errorf("there are %d words, %d at most", n, maxWords)
	}
	q := history.Query{Words: values["word"], Cursor: values.Get("cursor"), Limit: historyPage}
	var err error
	if q.Matchers, err = matchers(values["filter"]); err != nil {
		return q, errors.New("invalid filter: " + err.Error())
	}
	state := values.Get("state")
	q.Firing, q.Resolved = state != "resolved", state != "firing"
	if state != "" && state != "firing" && state != "resolved" {
		return q, errors.New("invalid state, want firing or resolved")
	}
	for name, at := range map[string]*time.Time{"from": &q.From, "to": &q.To} {
		if text := values.Get(name); text != "" {
			if *at, err = time.Parse(time.RFC3339, text); err != nil {
				return q, errors.New("invalid " + name + ", want a date such as 2026-01-31T08:00:00Z")
			}
		}
	}
	if text := values.Get("limit"); text != "" {
		if q.Limit, err = strconv.Atoi(text); err != nil || q.Limit < 1 || q.Limit > maxHistoryPage {
			return q, errors.New("invalid limit, want a number from 1 to " + strconv.Itoa(maxHistoryPage))
		}
	}
	return q, nil
}
