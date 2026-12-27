package incident

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/watch"
)

// Actions are the runs of ba-action that wait for someone, and are about alerts like those of an
// incident.
type Actions struct {
	Servers []approval.Status `json:"servers"`
	Waiting []Action          `json:"waiting"`
}

// Action is a run that waits, with what its alerts have in common with those of the incident.
type Action struct {
	approval.Waiting
	Common []Reason `json:"common"`
}

// ActionAnswer is what someone decides about a run.
type ActionAnswer struct {
	// Server is the name of the ba-action.
	Server  string `json:"server"`
	ID      string `json:"id"`
	Approve bool   `json:"approve"`
}

// inCommon compares alerts as for the similar incidents, and returns the best match for each name.
func inCommon(waiting []map[string]string, alerts []Alert) []Reason {
	known := numbers{}
	byName := map[string][]past{}
	for _, a := range alerts {
		byName[a.Name] = append(byName[a.Name], past{labels: a.Labels, pairs: known.of(a.Labels)})
	}
	best := map[string]Reason{}
	for _, labels := range waiting {
		name, pairs := alertName(labels), known.of(labels)
		for _, one := range byName[name] {
			if score := compare(pairs, one.pairs); score > best[name].score {
				best[name] = reason(name, score, labels, one.labels)
			}
		}
	}
	list := []Reason{}
	for _, one := range best {
		list = append(list, one)
	}
	slices.SortFunc(list, func(a, b Reason) int { return strings.Compare(a.Name, b.Name) })
	return list
}

// actionsOf returns what waits for an incident: nothing once it is resolved.
func (s *service) actionsOf(i *Incident) Actions {
	view := s.actions.View()
	found := Actions{view.Servers, []Action{}}
	if i.Status == resolved {
		return found
	}
	for _, one := range view.Waiting {
		if common := inCommon(one.Alerts, i.Alerts); len(common) > 0 {
			found.Waiting = append(found.Waiting, Action{one, common})
		}
	}
	return found
}

func (s *service) readActions(w http.ResponseWriter, r *http.Request) {
	if len(s.actions.View().Waiting) == 0 { // Almost always: the database is not needed, and says nothing of its state.
		reply(w, http.StatusOK, s.actionsOf(&Incident{}))
		return
	}
	s.read(func(ctx context.Context, r *http.Request) (any, error) {
		i, err := s.store.get(ctx, number(r, "id"))
		if err != nil {
			return nil, err
		}
		return s.actionsOf(&i), nil
	})(w, r)
}

// answerAction gives an answer to ba-action, then writes it in the log of the incident.
func (s *service) answerAction(w http.ResponseWriter, r *http.Request) {
	s.loop.Add(1) // A stop waits for the log to have the answer.
	defer s.loop.Done()
	who := accounts.From(r)
	if !who.Editor || who.Name == "" { // ba-action must know who it is.
		fail(w, refusal{http.StatusForbidden, "your account can only read"})
		return
	}
	var answer ActionAnswer
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		err = json.Unmarshal(data, &answer)
	}
	if err != nil {
		fail(w, invalid("invalid request: %s", watch.OneLine(err.Error())))
		return
	}
	id, ctx := number(r, "id"), context.WithoutCancel(r.Context()) // Once it is started, it does not depend on the browser.
	var i Incident
	if err := s.use(ctx, func(ctx context.Context) (err error) { i, err = s.store.get(ctx, id); return err }); err != nil {
		fail(w, err) // The log could not have it.
		return
	}
	waiting := s.actionsOf(&i).Waiting
	n := slices.IndexFunc(waiting, func(a Action) bool { return a.Server == answer.Server && a.ID == answer.ID })
	if n < 0 {
		fail(w, refusal{http.StatusConflict, "this action no longer waits for this incident"})
		return
	}
	kind := actionRefused
	if answer.Approve {
		kind = actionApproved
	}
	missing, problem := s.actions.Answer(ctx, answer.Server, answer.ID, answer.Approve, who.Name)
	if problem != nil {
		s.Log.Warn("the answer is not given", "incident", id, "ba-action", watch.OneLine(answer.Server), "decision", kind, "by", watch.OneLine(who.Name), "error", watch.OneLine(problem.Error()))
		if !errors.Is(problem, approval.ErrLost) {
			fail(w, refusal{http.StatusBadGateway, problem.Error()})
			return
		}
		kind = actionUnknown
	} else {
		s.Log.Info("the answer is given", "incident", id, "ba-action", watch.OneLine(answer.Server), "decision", kind, "missing", missing, "by", watch.OneLine(who.Name))
	}
	progress := ""
	if answer.Approve && problem == nil {
		progress = waiting[n].Progress(missing)
	}
	err = s.use(ctx, func(ctx context.Context) error {
		if err := s.store.change(ctx, id, func(q querier, i Incident, now int64) error {
			e := i.event("run refused")
			if answer.Approve {
				e.Action = "run approved"
			}
			if missing > 0 {
				e.Action = "approval given"
			}
			if progress != "" {
				e.Details["approvals"] = progress
			}
			e.Details["run"], e.Details["runs"], e.Details["ba-action"] = waiting[n].Title, waiting[n].Does, answer.Server
			if problem != nil {
				e.Details["result"] = audit.Lost
			}
			if err := s.store.record(ctx, q, &Change{user: who.Name}, e); err != nil {
				return err
			}
			text := watch.OneLine(waiting[n].Title)
			if progress != "" {
				text += " (approval " + progress + ")"
			}
			return s.store.addEntry(ctx, q, id, now, Entry{Author: watch.OneLine(who.Name), Kind: kind, Text: text})
		}); err != nil {
			return err
		}
		i, err = s.store.get(ctx, id)
		return err
	})
	switch {
	case problem != nil && err != nil:
		fail(w, refusal{http.StatusBadGateway, problem.Error() + ". The database no longer answers either: the log of the incident may not have it"})
	case problem != nil:
		fail(w, refusal{http.StatusBadGateway, problem.Error()})
	case err != nil:
		fail(w, refusal{http.StatusServiceUnavailable, "ba-action has your answer, but the database no longer answers: the log of the incident may not have it"})
	default:
		reply(w, http.StatusOK, i)
	}
}
