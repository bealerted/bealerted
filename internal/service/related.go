package service

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/related"
)

const (
	// relatedDays is how far the past that relates alerts goes.
	relatedDays = 30
	// maxRelatedAlerts is how many alerts that are over are read, the last ones.
	maxRelatedAlerts = 100_000
	// relatedLife is how long the past is kept in memory: a day more or less changes little.
	relatedLife = 10 * time.Minute
)

// relatedPast keeps what the history says, which takes time to read.
type relatedPast struct {
	mu    sync.Mutex
	last  *related.History
	until time.Time
}

type relatedAnswer struct {
	related.Report
	// History tells whether the past was used.
	History bool `json:"history"`
}

// relatedAlerts answers with the alerts that fire, grouped by what they have in common.
func (s *Service) relatedAlerts(w http.ResponseWriter, r *http.Request) {
	waits := s.ruleWaits()
	past, err := s.pastOf(r.Context(), waits)
	if err != nil {
		if r.Context().Err() == nil {
			s.log.Error("the history cannot be read", "error", err)
		}
		write(w, http.StatusInternalServerError, "the history cannot be read, see the logs")
		return
	}
	write(w, http.StatusOK, relatedAnswer{related.Find(s.firing(waits), past), past != nil})
}

// firing returns the alerts that fire, muted or not.
func (s *Service) firing(waits map[string]time.Duration) []related.Alert {
	var list []related.Alert
	if s.dispatcher == nil {
		for _, group := range s.status().Groups {
			for _, rule := range group.Rules {
				for _, a := range rule.Alerts {
					if a.State == evaluation.Firing {
						list = append(list, related.Alert{Labels: setOf(a.Labels), Annotations: setOf(a.Annotations), StartsAt: a.FiredAt, Began: a.ActiveAt})
					}
				}
			}
		}
		return list
	}
	now := time.Now()
	for _, a := range s.store.Active() {
		one := related.Alert{Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, Began: began(waits, a.Labels, a.StartsAt)}
		if source := s.inhibitor.Source(a.Labels, now); source != nil {
			one.InhibitedBy = source.Labels
		}
		if one.Annotations == nil {
			one.Annotations = model.LabelSet{}
		}
		list = append(list, one)
	}
	return list
}

func setOf(texts map[string]string) model.LabelSet {
	set := make(model.LabelSet, len(texts))
	for name, value := range texts {
		set[model.LabelName(name)] = model.LabelValue(value)
	}
	return set
}

// ruleWaits gives the "for" of the rules by the name of their alerts, if all of them have the same.
func (s *Service) ruleWaits() map[string]time.Duration {
	waits := map[string]time.Duration{}
	for name, rules := range s.alertingRules() {
		wait := rules[0].For
		for _, rule := range rules {
			if rule.For != wait {
				wait = 0
			}
		}
		waits[name] = wait
	}
	return waits
}

// began returns when the problem of an alert started: two rules can wait for different times.
func began(waits map[string]time.Duration, labels model.LabelSet, start time.Time) time.Time {
	return start.Add(-waits[string(labels[model.AlertNameLabel])])
}

// pastOf returns nil without history.
func (s *Service) pastOf(ctx context.Context, waits map[string]time.Duration) (*related.History, error) {
	if s.history == nil {
		return nil, nil //nolint:nilnil // The past is a help.
	}
	s.related.mu.Lock() // The others wait for the same answer.
	defer s.related.mu.Unlock()
	now := time.Now()
	if s.related.last != nil && now.Before(s.related.until) {
		return s.related.last, nil
	}
	var reader related.Reader
	_, err := s.history.Recent(ctx, now.AddDate(0, 0, -relatedDays), maxRelatedAlerts, func(a history.Alert) {
		if !a.EndsAt.IsZero() {
			reader.Add(a.Labels, began(waits, a.Labels, a.StartsAt))
		}
	})
	if err != nil {
		return nil, err
	}
	s.related.last, s.related.until = reader.History(), now.Add(relatedLife)
	return s.related.last, nil
}
