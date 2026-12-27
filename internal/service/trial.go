package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/evaluation"
)

const (
	maxTrialBody = 64 << 10
	// trialWait is how long a trial waits for the end of another one, and trialTimeout how long it takes at most.
	trialWait    = 20 * time.Second
	trialTimeout = time.Minute
)

// ruleTrial tells when a rule would have fired. The expression comes from the request: this is a
// POST, so that those who can only read, and the pages of other sites, cannot send any query.
func (s *Service) ruleTrial(w http.ResponseWriter, r *http.Request) {
	trial, err := trialRequest(w, r)
	if err != nil {
		write(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.engine == nil {
		write(w, http.StatusNotFound, "this bealerted does not evaluate rules, it only receives alerts")
		return
	}
	wait := time.NewTimer(trialWait)
	defer wait.Stop()
	select {
	case s.trials <- struct{}{}:
		defer func() { <-s.trials }()
	case <-r.Context().Done():
		return
	case <-wait.C:
		write(w, http.StatusServiceUnavailable, "another rule is being tried, try again later")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), trialTimeout)
	defer cancel()
	start := time.Now()
	result, err := s.engine.Try(ctx, trial)
	source := "" // Nothing of the request is in the logs.
	if result != nil {
		source = result.Datasource
	}
	s.log.Info("a rule was tried in the past", "by", accounts.From(r).Name, "datasource", source, "range", trial.Range, "duration", time.Since(start).Round(time.Millisecond), "failed", err != nil)
	var refused *evaluation.TrialError
	switch {
	case errors.As(err, &refused):
		write(w, http.StatusUnprocessableEntity, err.Error())
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		write(w, http.StatusGatewayTimeout, fmt.Sprintf("the data source did not answer all the queries in %s: choose a shorter period, or a simpler expression", model.Duration(trialTimeout)))
	case err != nil:
		write(w, http.StatusBadGateway, err.Error())
	default:
		write(w, http.StatusOK, result)
	}
}

func trialRequest(w http.ResponseWriter, r *http.Request) (evaluation.Trial, error) {
	var posted struct {
		Expr, For, KeepFiringFor, Datasource, File, Group, Range string
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTrialBody)).Decode(&posted); err != nil {
		return evaluation.Trial{}, errors.New("invalid request: " + err.Error())
	}
	trial := evaluation.Trial{Expr: posted.Expr, Datasource: posted.Datasource, File: posted.File, Group: posted.Group}
	if (posted.Group == "") == (posted.Datasource == "") {
		return trial, errors.New("either datasource or group is required")
	}
	for _, one := range []struct {
		name, text string
		target     *time.Duration
		low, high  time.Duration
	}{
		{"for", posted.For, &trial.For, 0, evaluation.MaxTrialFor},
		{"keepFiringFor", posted.KeepFiringFor, &trial.KeepFiringFor, 0, evaluation.MaxTrialFor},
		{"range", posted.Range, &trial.Range, time.Hour, evaluation.MaxTrialRange},
	} {
		if one.text == "" && one.low == 0 {
			continue
		}
		length, err := model.ParseDuration(one.text)
		if *one.target = time.Duration(length); err != nil || *one.target < one.low || *one.target > one.high {
			return trial, fmt.Errorf("invalid %s %q, want a duration from %s to %s, such as 2h", one.name, one.text, model.Duration(one.low), model.Duration(one.high))
		}
	}
	return trial, nil
}
