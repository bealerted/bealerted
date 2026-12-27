package service

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/noise"
)

const (
	// noisyDays is how many days the noisy alerts are computed for, unless a request tells.
	noisyDays = 30
	// maxNoisyAlerts is how many alerts that are over are read, the last ones.
	maxNoisyAlerts = 100_000
	// noisyShare is how rarely the history is read again: this many times the time it takes.
	noisyShare = 100
	maxNoisy   = time.Minute
)

// noisyReports keeps the last reports, as a long history takes time to read.
type noisyReports struct {
	mu     sync.Mutex
	byDays map[int]noisyReport
}

type noisyReport struct {
	noise.Report
	until time.Time
}

type noisyAnswer struct {
	noise.Report
	Days int `json:"days"`
	// Oldest is the beginning of the history, or absent if it is empty.
	Oldest time.Time `json:"oldest,omitzero"`
}

// noisyAlerts answers with the alerts to improve.
func (s *Service) noisyAlerts(w http.ResponseWriter, r *http.Request) {
	if s.history == nil {
		write(w, http.StatusNotFound, "the history is disabled")
		return
	}
	days := noisyDays
	if text := r.URL.Query().Get("days"); text != "" {
		var err error
		if days, err = strconv.Atoi(text); err != nil || days < 1 || days > maxHomeDays {
			write(w, http.StatusBadRequest, "invalid days, want a number from 1 to "+strconv.Itoa(maxHomeDays))
			return
		}
	}
	report, err := s.noisyReport(r.Context(), days)
	if err != nil {
		if r.Context().Err() == nil {
			s.log.Error("the history cannot be read", "error", err)
		}
		write(w, http.StatusInternalServerError, "the history cannot be read, see the logs")
		return
	}
	write(w, http.StatusOK, noisyAnswer{report, days, s.history.Oldest()})
}

func (s *Service) noisyReport(ctx context.Context, days int) (noise.Report, error) {
	s.noisy.mu.Lock() // The others wait for the same answer.
	defer s.noisy.mu.Unlock()
	now := time.Now().UTC()
	if last, ok := s.noisy.byDays[days]; ok && now.Before(last.until) {
		return last.Report, nil
	}
	from := now.AddDate(0, 0, -days)
	var reader noise.Reader
	reached, err := s.history.Recent(ctx, from, maxNoisyAlerts, func(a history.Alert) { reader.Add(a) })
	if err != nil {
		return noise.Report{}, err
	}
	partial := !reached.IsZero()
	if partial {
		from = reached.UTC()
	}
	report := reader.Report(from, now, s.alertingRules())
	report.Partial = partial
	// Few periods are asked for: the old ones are not worth their memory.
	for other, last := range s.noisy.byDays {
		if now.After(last.until) {
			delete(s.noisy.byDays, other)
		}
	}
	if s.noisy.byDays == nil {
		s.noisy.byDays = map[int]noisyReport{}
	}
	end := time.Now()
	s.noisy.byDays[days] = noisyReport{report, end.Add(min(noisyShare*end.Sub(now), maxNoisy))}
	return report, nil
}

// alertingRules gives the settings of the rules by the name of their alerts.
func (s *Service) alertingRules() map[string][]noise.Rule {
	all := map[string][]noise.Rule{}
	for _, group := range s.status().Groups {
		for _, rule := range group.Rules {
			if name := rule.Config.Alert; name != "" {
				all[name] = append(all[name], noise.Rule{For: rule.Config.For, KeepFiringFor: rule.Config.KeepFiringFor})
			}
		}
	}
	return all
}
