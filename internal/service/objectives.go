package service

import (
	"context"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/mcp"
)

// lastBudgets keeps the last answer, as counting the values of a month takes time.
type lastBudgets struct {
	mu sync.Mutex
	// config is the one that the answer is for: a reload replaces it.
	config *config.Config
	until  time.Time
	answer objectivesAnswer
}

type objectivesAnswer struct {
	Objectives []apiObjective `json:"objectives"`
	// ReadAt is when the budgets were read.
	ReadAt time.Time `json:"readAt"`
}

type apiObjective struct {
	ID          string `json:"id"`
	Service     string `json:"service"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Objective is a percentage, and Period is in seconds.
	Objective  float64             `json:"objective"`
	Period     float64             `json:"period"`
	Labels     map[string]string   `json:"labels,omitempty"`
	File       string              `json:"file"`
	Datasource string              `json:"datasource"`
	Alerts     []apiObjectiveAlert `json:"alerts"`
	// Budgets is empty if nothing is known: then Unknown tells why.
	Budgets []apiBudget `json:"budgets"`
	Unknown string      `json:"unknown,omitempty"`
}

type apiObjectiveAlert struct {
	Name     string `json:"name"`
	Severity string `json:"severity"`
	State    string `json:"state"`
}

type apiBudget struct {
	Labels    map[string]string `json:"labels,omitempty"`
	Remaining float64           `json:"remaining"`
	// BurnRate is null if it is not known.
	BurnRate *float64 `json:"burnRate"`
	Measured float64  `json:"measured"`
}

// objectives answers with the error budgets that are left.
func (s *Service) objectives(w http.ResponseWriter, r *http.Request) {
	if s.engine == nil {
		write(w, http.StatusOK, objectivesAnswer{Objectives: []apiObjective{}, ReadAt: time.Now().UTC()})
		return
	}
	if answer, err := s.readBudgets(r.Context()); err == nil {
		write(w, http.StatusOK, answer)
	} // Otherwise nobody waits for the answer.
}

func (s *Service) readBudgets(ctx context.Context) (objectivesAnswer, error) {
	s.budgets.mu.Lock() // The others wait for the same answer.
	defer s.budgets.mu.Unlock()
	s.mu.Lock()
	current := s.config
	s.mu.Unlock()
	now := time.Now()
	if s.budgets.config == current && now.Before(s.budgets.until) {
		return s.budgets.answer, nil
	}
	answer := objectivesAnswer{Objectives: []apiObjective{}, ReadAt: now.UTC()}
	list := s.engine.Objectives(ctx, now, func(source string, err error) {
		if ctx.Err() == nil {
			s.log.Error("the error budgets cannot be read", "datasource", source, "error", err)
		}
	})
	if ctx.Err() != nil {
		return answer, ctx.Err()
	}
	for _, o := range list {
		answer.Objectives = append(answer.Objectives, newAPIObjective(o))
	}
	end := time.Now()
	s.budgets.config, s.budgets.answer, s.budgets.until = current, answer, end.Add(min(noisyShare*end.Sub(now), maxNoisy))
	return answer, nil
}

func newAPIObjective(o evaluation.ObjectiveStatus) apiObjective {
	one := apiObjective{
		ID: o.ID, Service: o.Service, Name: o.Name, Description: o.Description, Objective: o.Target, Period: o.Period.Seconds(),
		Labels: o.Labels, File: o.File, Datasource: o.Datasource, Alerts: []apiObjectiveAlert{}, Budgets: []apiBudget{}, Unknown: o.Unknown,
	}
	for _, alert := range o.Alerts {
		one.Alerts = append(one.Alerts, apiObjectiveAlert(alert))
	}
	for _, b := range o.Budgets {
		budget := apiBudget{Labels: b.Labels, Remaining: b.Remaining, Measured: b.Measured}
		if !math.IsNaN(b.BurnRate) && !math.IsInf(b.BurnRate, 0) {
			budget.BurnRate = &b.BurnRate
		}
		one.Budgets = append(one.Budgets, budget)
	}
	return one
}

type listObjectivesInput struct {
	Service string `json:"service,omitempty" jsonschema:"only the objectives of this service"`
	Limit   int    `json:"limit,omitempty" jsonschema:"number of objectives, 50 by default and 200 at most"`
}

func listObjectives(api *mcp.API, in listObjectivesInput) (any, error) {
	var answer objectivesAnswer
	if err := api.Get("/api/bealerted/v1/objectives", nil, &answer); err != nil {
		return nil, err
	}
	var list []apiObjective
	for _, one := range answer.Objectives {
		if in.Service == "" || one.Service == in.Service {
			list = append(list, one)
		}
	}
	return mcp.NewList(list, in.Limit)
}
