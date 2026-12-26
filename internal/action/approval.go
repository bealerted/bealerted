package action

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// maxAnswer is far more than an answer needs, and maxName than the name of a person.
	maxAnswer = 4 << 10
	maxName   = 100
)

// Approval is a run that waits for the agreement of someone.
type Approval struct {
	// ID is another one each time that the conditions start to be met, or find something more: an old
	// page cannot approve what it did not show.
	ID    string    `json:"id"`
	Since time.Time `json:"since"`
	// Reasons are what the conditions find now, and Alerts the labels of the alerts among them.
	Reasons []string            `json:"reasons"`
	Alerts  []map[string]string `json:"alerts"`
	// covers has the alerts and the series that the conditions found.
	covers map[string]bool
}

// Answer is what someone decides.
type Answer struct {
	ID      string `json:"id"`
	Approve bool   `json:"approve"`
	// OnBehalfOf is the person, when another program sends the answer with its own account.
	OnBehalfOf string `json:"onBehalfOf"`
}

// refusal is an answer that changes nothing, with its HTTP status.
type refusal struct {
	status int
	text   string
}

// member tells whether someone may answer. Without accounts nor passwords, nobody knows who it is.
func member(r *http.Request) bool {
	who := accounts.From(r)
	return who.Editor && who.Name != ""
}

func (a *actions) approve(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body) // The client may be gone.
	}
	if !member(r) {
		reply(http.StatusForbidden, "your account can only read")
		return
	}
	var answer Answer
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAnswer))
	if err == nil {
		err = json.Unmarshal(data, &answer)
	}
	if err == nil && (answer.ID == "" || utf8.RuneCountInString(answer.OnBehalfOf) > maxName) {
		err = fmt.Errorf("id is required, and onBehalfOf is a name of %d characters at most", maxName)
	}
	if err != nil {
		reply(http.StatusBadRequest, "invalid request: "+watch.OneLine(err.Error()))
		return
	}
	account := accounts.From(r).Name
	by, event := account, audit.Event{User: account}
	if person := strings.TrimSpace(watch.OneLine(answer.OnBehalfOf)); person != "" {
		by, event.Author = person+", through "+account, person
	}
	if refused := a.answer(answer, by, &event); refused != nil {
		a.Log.Warn("the answer changes nothing", "by", watch.OneLine(by), "reason", refused.text)
		reply(refused.status, refused.text)
		return
	}
	a.journal.Add(event)
	reply(http.StatusOK, struct{}{})
}

// answer runs what someone approved, or remembers that they refused it. It completes the event for the
// audit log.
func (a *actions) answer(answer Answer, by string, event *audit.Event) *refusal {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.render()
	for _, e := range a.entries {
		if e.request == nil || e.request.ID != answer.ID {
			continue
		}
		now := time.Now()
		event.Action, event.Target, event.TargetID = "run approved", e.action.Title, e.action.Name
		event.Details = map[string]string{"runs": e.action.does(), "reasons": strings.Join(reasons(e.conditions), "; ")}
		if !answer.Approve {
			event.Action = "run refused"
			return a.refuse(e, by, now)
		}
		if e.answers != nil { // The alerts may have changed since the last look at the conditions.
			a.decide(e)
		} else if e.hold = a.holds(e, now); e.hold.withdraw {
			e.request = nil
		}
		if e.hold.reason != "" {
			return &refusal{http.StatusConflict, "it does not run now: " + e.hold.reason}
		}
		if e.request == nil || e.request.ID != answer.ID {
			break
		}
		if !e.ready(now) {
			return &refusal{http.StatusConflict, "nobody knows whether its conditions are still met: try again later"}
		}
		event.Details["reasons"] = strings.Join(reasons(e.conditions), "; ")
		if e.action.DryRun {
			event.Details["dry run"] = "nothing really runs"
		}
		if a.start(e, now, by); e.blocked != "" {
			return &refusal{http.StatusServiceUnavailable, e.blocked}
		}
		e.request = nil
		return nil
	}
	return &refusal{http.StatusConflict, "this run no longer waits: someone answered, or its conditions are no longer met, or they found something else"}
}

// refuse does not ask again until the conditions have not been met for a while. The lock must be held.
func (a *actions) refuse(e *entry, by string, now time.Time) *refusal {
	before := *e.progress
	e.progress.add(Record{StartedAt: now, EndedAt: now, Result: Refused, By: by, Reasons: reasons(e.conditions)})
	e.progress.Refused = true
	if err := a.save(); err != nil {
		*e.progress = before
		return &refusal{http.StatusServiceUnavailable, "the state cannot be saved: " + err.Error()}
	}
	e.request, e.blocked = nil, ""
	a.Log.Info("the run is refused", "action", e.action.Name, "by", watch.OneLine(by))
	return nil
}

// ask waits for someone, instead of a run. The lock must be held.
func (a *actions) ask(e *entry, now time.Time) {
	covers := e.input.found()
	if e.request == nil || !includes(e.request.covers, covers) {
		since := now
		if e.request != nil {
			since = e.request.Since
		}
		e.request = &Approval{ID: rand.Text(), Since: since}
		a.Log.Info("the action waits for an approval", "action", e.action.Name, "reasons", strings.Join(reasons(e.conditions), "; "))
	}
	e.request.covers = covers // Something that goes away, then comes back, is new.
}

// found returns the alerts and the series, without their values, which always change.
func (in *input) found() map[string]bool {
	all := map[string]bool{}
	add := func(kind string, labels map[string]string) {
		key, _ := json.Marshal([]any{kind, labels}) // It cannot fail, and sorts the labels.
		all[string(key)] = true
	}
	for _, alert := range in.Alerts {
		add("", alert.Labels)
	}
	for _, query := range in.Queries {
		for _, series := range query.Series {
			add(query.Query, series.Labels)
		}
	}
	return all
}

func includes(all, some map[string]bool) bool {
	for key := range some {
		if !all[key] {
			return false
		}
	}
	return true
}

// approvalNotice is the alert about a run that waits, or nil. It is not known during an outage.
func (e *entry) approvalNotice(c *Config) watch.Finding {
	if e.request == nil {
		return watch.Finding{Known: true}
	}
	if e.state == Unsure || e.hold.reason != "" {
		return watch.Finding{}
	}
	return watch.Finding{Known: true, Notice: c.notice(approvalName, e, e.action.Title+" waits for an approval",
		"It would run "+e.action.does()+". "+strings.Join(reasons(e.conditions), "; "))}
}

// waiting returns the run that waits, with what the conditions find now. The lock must be held.
func (e *entry) waiting() *Approval {
	one := *e.request
	one.Reasons, one.Alerts = reasons(e.conditions), []map[string]string{}
	for _, alert := range e.input.Alerts {
		one.Alerts = append(one.Alerts, alert.Labels)
	}
	return &one
}

// notice writes an alert about an action.
func (c *Config) notice(name string, e *entry, summary, description string) *watch.Notice {
	labels := map[string]string{}
	for label, value := range c.Labels {
		labels[label] = value
	}
	labels["alertname"], labels["action"], labels["level"] = name, e.action.Name, c.Level
	return &watch.Notice{Labels: labels, Link: c.Link, Annotations: map[string]string{"summary": summary, "description": description}}
}

func reasons(conditions []ConditionStatus) []string {
	texts := make([]string, len(conditions))
	for i, c := range conditions {
		texts[i] = c.Text + ": " + cmp.Or(c.Detail, c.State)
	}
	return texts
}
