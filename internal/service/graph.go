package service

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/simulate"
)

const (
	// maxGraphs protects the data sources, which the rules need more than the graphs.
	maxGraphs    = 2
	graphTimeout = 30 * time.Second
)

// alertGraph answers with the values that the rule of an alert sees around it. Only the
// expressions of the rules are evaluated: the request has none.
func (s *Service) alertGraph(w http.ResponseWriter, r *http.Request) {
	request, err := graphRequest(r, time.Now())
	if err != nil {
		write(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.engine == nil {
		write(w, http.StatusNotFound, "this bealerted does not evaluate rules, it only receives alerts")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), graphTimeout)
	defer cancel()
	select {
	case s.graphs <- struct{}{}:
		defer func() { <-s.graphs }()
	case <-ctx.Done():
		write(w, http.StatusServiceUnavailable, "too many graphs are being read, try again later")
		return
	}
	graph, err := s.engine.Graph(ctx, request)
	switch {
	case errors.Is(err, evaluation.ErrNoRule):
		write(w, http.StatusNotFound, err.Error())
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		write(w, http.StatusGatewayTimeout, "the data source did not give the graph in "+model.Duration(graphTimeout).String())
	case err != nil:
		write(w, http.StatusBadGateway, err.Error())
	default:
		write(w, http.StatusOK, graph)
	}
}

func graphRequest(r *http.Request, now time.Time) (evaluation.GraphRequest, error) {
	request := evaluation.GraphRequest{Labels: map[string]string{}}
	values := r.URL.Query()
	given, err := matchers(values["label"])
	if err != nil {
		return request, errors.New("invalid label: " + err.Error())
	}
	set, err := simulate.Labels(given)
	if err != nil {
		return request, errors.New("invalid label: " + err.Error())
	}
	for name, value := range set {
		request.Labels[string(name)] = string(value)
	}
	if request.Start, err = time.Parse(time.RFC3339, values.Get("start")); err != nil {
		return request, errors.New("invalid start, want when the alert fired, such as 2026-01-31T08:00:00Z")
	}
	if request.Start.After(now) {
		return request, errors.New("invalid start, it is in the future")
	}
	if text := values.Get("end"); text != "" {
		if request.End, err = time.Parse(time.RFC3339, text); err != nil || request.End.Before(request.Start) {
			return request, errors.New("invalid end, want a time after the start, such as 2026-01-31T08:00:00Z")
		}
	}
	if text := values.Get("range"); text != "" {
		length, err := model.ParseDuration(text)
		if request.Range = time.Duration(length); err != nil || request.Range < time.Minute || request.Range > evaluation.MaxGraphRange {
			return request, errors.New("invalid range, want a duration from 1m to 31d")
		}
	}
	return request, nil
}
