package action

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/watch"
)

// ByHand is how someone can start an action, whatever its conditions.
type ByHand struct {
	// ID is another one after each run and each change of the action: an old page, or a second click, starts
	// nothing.
	ID string `json:"id"`
	// Refused tells why nobody can start it now, or is empty.
	Refused string `json:"refused,omitempty"`
}

// person tells whether the answers of someone are their own: some accounts are those of programs.
func (c *Config) person(who accounts.Identity) bool { return !slices.Contains(c.OnBehalfOf, who.Name) }

// startNow is the request that starts an action.
func (a *actions) startNow(w http.ResponseWriter, r *http.Request) {
	if !member(r) {
		reply(w, http.StatusForbidden, "your account can only read")
		return
	}
	var wanted struct{ ID string }
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAnswer))
	if err == nil {
		err = json.Unmarshal(data, &wanted)
	}
	if err == nil && wanted.ID == "" {
		err = errors.New("id is required")
	}
	if err != nil {
		reply(w, http.StatusBadRequest, "invalid request: "+watch.OneLine(err.Error()))
		return
	}
	who := accounts.From(r)
	event, refused := a.begin(wanted.ID, who)
	if refused != nil {
		a.Log.Warn("the action is not started by hand", "by", watch.OneLine(who.Name), "reason", refused.text)
		reply(w, refused.status, refused.text)
		return
	}
	a.journal.Add(event)
	reply(w, http.StatusOK, struct{}{})
}

// begin starts the action that has this identifier.
func (a *actions) begin(id string, who accounts.Identity) (audit.Event, *refusal) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.render()
	if !a.config.person(who) {
		return audit.Event{}, &refusal{http.StatusForbidden, "this account is the one of a program: only a person can start an action"}
	}
	i := slices.IndexFunc(a.entries, func(e *entry) bool { return e.action.ByHand && e.byHand == id })
	if i < 0 {
		return audit.Event{}, &refusal{http.StatusConflict, "this action ran or changed since: look at the page again"}
	}
	e := a.entries[i]
	if e.answers == nil {
		return audit.Event{}, &refusal{http.StatusConflict, "ba-action has just started, and still reads its conditions: try again later"}
	}
	a.decide(e) // The alerts may have changed since the last look at the conditions.
	if e.byHand != id {
		return audit.Event{}, &refusal{http.StatusConflict, "its conditions are met: it has just started alone"}
	}
	now := time.Now()
	if why := a.refusesHand(e, now); why != "" {
		return audit.Event{}, &refusal{http.StatusConflict, "it cannot be started now: " + why}
	}
	event := audit.Event{User: who.Name, Action: "run started", Target: e.action.Title, TargetID: e.action.Name, Details: map[string]string{"runs": e.action.does()}}
	if e.state == Met {
		event.Details["reasons"] = strings.Join(a.reasons(e), "; ")
	}
	if e.action.DryRun {
		event.Details["dry run"] = "nothing really runs"
	}
	if a.start(e, now, who.Name, true); e.blocked != "" {
		return audit.Event{}, &refusal{http.StatusServiceUnavailable, e.blocked}
	}
	e.request = nil // The person who starts it also agrees.
	return event, nil
}

// refusesHand tells why nobody can start the action now: all its limits apply, but not its conditions. The lock
// must be held.
func (a *actions) refusesHand(e *entry, now time.Time) string {
	p := e.progress
	reset := "its conditions have not been met for " + model.Duration(e.action.ResetAfter).String()
	if len(e.action.When) == 0 {
		reset = model.Duration(e.action.ResetAfter).String() + " after its last run"
	}
	switch {
	case p.running():
		return "it runs"
	case p.Refused:
		return "someone refused it, until " + reset
	case e.spent():
		return "it has no run left, until " + reset
	case p.Effect == Pending:
		return "the effect of its last run is not known yet"
	case !p.LastEnd.IsZero() && now.Before(p.LastEnd.Add(e.action.Wait)):
		return fmt.Sprintf("it waits %s between two runs", model.Duration(e.action.Wait))
	}
	return a.holds(e, now, true).reason
}

// proves tells whether the effect of a run that starts now tells something: without the problem, any run
// would seem to solve it.
func (e *entry) proves(now time.Time) bool {
	return e.state == Met && !now.Before(e.metSince.Add(e.action.For))
}
