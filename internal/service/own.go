package service

import (
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/simulate"
)

// ownAPI adds what neither Prometheus nor Alertmanager have, for ba-tool and the other
// programs. It does not depend on the web interface, which can be disabled.
func (s *Service) ownAPI(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/bealerted/v1/status", s.uiStatus)
	mux.HandleFunc("GET /api/bealerted/v1/datasources", s.uiSources)
	mux.Handle("GET /api/bealerted/v1/route", s.feature(config.RouteSimulator, http.StatusNotFound, http.HandlerFunc(s.simulateRoute)))
	mux.HandleFunc("GET /api/bealerted/v1/history", s.uiPastAlerts)
	s.recurringAPI(mux)
	mux.Handle("GET /api/bealerted/v1/audit", s.feature(config.AuditLog, http.StatusNotFound, http.HandlerFunc(s.auditLog)))
	mux.Handle("GET /api/bealerted/v1/receivers", s.feature(config.Messages, http.StatusNotFound, http.HandlerFunc(s.messageReceivers)))
	mux.Handle("POST /api/bealerted/v1/messages", s.feature(config.Messages, http.StatusNotFound, http.HandlerFunc(s.sendMessage)))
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
