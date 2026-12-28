package service

import (
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/simulate"
	"github.com/bealerted/bealerted/internal/unstable"
)

// ownAPI adds what neither Prometheus nor Alertmanager have, for ba-tool and the other
// programs. It does not depend on the web interface, which can be disabled.
func (s *Service) ownAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/bealerted/v1/status", s.uiStatus)
	mux.HandleFunc("GET /api/bealerted/v1/datasources", s.uiSources)
	mux.Handle("GET /api/bealerted/v1/route", s.feature(config.RouteSimulator, http.StatusNotFound, http.HandlerFunc(s.simulateRoute)))
	mux.HandleFunc("GET /api/bealerted/v1/history", s.uiPastAlerts)
	s.recurringAPI(mux)
	mux.Handle("GET /api/bealerted/v1/audit", s.feature(config.AuditLog, http.StatusNotFound, s.audit))
	mux.Handle("GET /api/bealerted/v1/unstable-alerts", s.feature(config.UnstableAlerts, http.StatusNotFound, http.HandlerFunc(s.unstableAlerts)))
	mux.Handle("GET /api/bealerted/v1/noisy-alerts", s.feature(config.NoisyAlerts, http.StatusNotFound, http.HandlerFunc(s.noisyAlerts)))
	mux.Handle("GET /api/bealerted/v1/related-alerts", s.feature(config.RelatedAlerts, http.StatusNotFound, http.HandlerFunc(s.relatedAlerts)))
	mux.Handle("GET /api/bealerted/v1/alert-graph", s.feature(config.AlertGraphs, http.StatusNotFound, http.HandlerFunc(s.alertGraph)))
	mux.Handle("GET /api/bealerted/v1/objectives", s.feature(config.Objectives, http.StatusNotFound, http.HandlerFunc(s.objectives)))
	mux.Handle("POST /api/bealerted/v1/rule-trial", s.feature(config.RuleTrials, http.StatusNotFound, http.HandlerFunc(s.ruleTrial)))
	mux.Handle("GET /api/bealerted/v1/receivers", s.feature(config.Messages, http.StatusNotFound, http.HandlerFunc(s.messageReceivers)))
	mux.Handle("POST /api/bealerted/v1/messages", s.feature(config.Messages, http.StatusNotFound, http.HandlerFunc(s.sendMessage)))
}

// unstableAlerts answers with the alerts that start too often, and what this means.
func (s *Service) unstableAlerts(w http.ResponseWriter, _ *http.Request) {
	if s.unstable == nil {
		write(w, http.StatusNotFound, "this bealerted only evaluates rules: it has no route")
		return
	}
	list, settings := s.unstable.List()
	write(w, http.StatusOK, struct {
		Alerts []unstable.Alert `json:"alerts"`
		// The settings are in seconds.
		Starts int     `json:"starts"`
		Within float64 `json:"within"`
		Calm   float64 `json:"calm"`
	}{list, settings.Starts, settings.Within.Seconds(), settings.Calm.Seconds()})
}

// simulateRoute tells who would be notified of an alert with some labels. Nothing is sent, and
// the alert is not kept.
func (s *Service) simulateRoute(w http.ResponseWriter, r *http.Request) {
	routing := s.alertmanager()
	if routing == nil {
		write(w, http.StatusNotFound, "this bealerted only evaluates rules: it has no route")
		return
	}
	values := r.URL.Query()
	given, err := matchers(values["label"])
	var set model.LabelSet
	if err == nil {
		set, err = simulate.Labels(given)
	}
	if err != nil {
		write(w, http.StatusBadRequest, "invalid label: "+err.Error())
		return
	}
	now := time.Now()
	at := now
	if text := values.Get("at"); text != "" {
		if at, err = time.Parse(time.RFC3339, text); err != nil {
			write(w, http.StatusBadRequest, fmt.Sprintf("invalid at %q, want a time such as 2026-01-31T08:00:00Z", text))
			return
		}
	}
	result := simulate.Run(routing, set, at)
	var silences []simulate.Silence
	for _, id := range s.silences.MutedBy(set, at) {
		if one, err := s.silences.Get(id); err == nil {
			silences = append(silences, simulate.Silence{ID: one.ID, CreatedBy: one.CreatedBy, Comment: one.Comment, EndsAt: one.EndsAt})
		}
	}
	// Nobody knows which alerts fire at another time: those of now count.
	var inhibitors []model.LabelSet
	if source := s.inhibitor.Source(set, now); source != nil {
		inhibitors = append(inhibitors, source.Labels)
	}
	result.Mute(silences, inhibitors)
	write(w, http.StatusOK, result)
}
