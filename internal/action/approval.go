package action

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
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
	// Needed is how many people must agree, and Agreed those who did.
	Needed int         `json:"needed"`
	Agreed []Agreement `json:"agreed"`
	// covers has the alerts and the series that the conditions found.
	covers map[string]bool
}

// Agreement is one of the approvals that a run needs.
type Agreement struct {
	Name string `json:"name"`
	// Through is the account of the program that gave the answer of this person, or is empty.
	Through string    `json:"through,omitempty"`
	At      time.Time `json:"at"`
}

func (a Agreement) String() string {
	if a.Through != "" {
		return a.Name + ", through " + a.Through
	}
	return a.Name
}

// samePerson compares names: a person can log in to several programs.
func samePerson(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// Answered tells what an answer did.
type Answered struct {
	// Missing is how many other people must still agree before the run.
	Missing int `json:"missing"`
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

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body) // The client may be gone.
}

func (a *actions) approve(w http.ResponseWriter, r *http.Request) {
	if !member(r) {
		reply(w, http.StatusForbidden, "your account can only read")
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
		reply(w, http.StatusBadRequest, "invalid request: "+watch.OneLine(err.Error()))
		return
	}
	account := accounts.From(r).Name
	by, event := Agreement{Name: account, At: time.Now()}, audit.Event{User: account}
	if person := strings.TrimSpace(watch.OneLine(answer.OnBehalfOf)); person != "" {
		by.Name, by.Through, event.Author = person, account, person
	}
	done, refused := a.answer(answer, by, &event)
	if refused != nil {
		a.Log.Warn("the answer changes nothing", "by", watch.OneLine(by.String()), "reason", refused.text)
		reply(w, refused.status, refused.text)
		return
	}
	a.journal.Add(event)
	reply(w, http.StatusOK, done)
}

// answer runs what enough people approved, or remembers that they refused it. It completes the event for the
// audit log.
func (a *actions) answer(answer Answer, by Agreement, event *audit.Event) (Answered, *refusal) {
	a.mu.Lock()
	defer a.mu.Unlock()
	defer a.render()
	for _, e := range a.entries {
		if e.request == nil || e.request.ID != answer.ID {
			continue
		}
		now := time.Now()
		event.Action, event.Target, event.TargetID = "run approved", e.action.Title, e.action.Name
		event.Details = map[string]string{"runs": e.action.does(), "reasons": strings.Join(a.reasons(e), "; ")}
		if !answer.Approve {
			event.Action = "run refused"
			return Answered{}, a.refuse(e, by.String(), now)
		}
		if refused := a.trusts(e, by); refused != nil {
			return Answered{}, refused
		}
		if e.answers != nil { // The alerts may have changed since the last look at the conditions.
			a.decide(e)
		} else if e.hold = a.holds(e, now, false); e.hold.withdraw {
			e.request = nil
		}
		if e.hold.reason != "" {
			return Answered{}, &refusal{http.StatusConflict, "it does not run now: " + e.hold.reason}
		}
		if e.request == nil || e.request.ID != answer.ID {
			break
		}
		if !e.ready(now) {
			return Answered{}, &refusal{http.StatusConflict, "nobody knows whether its conditions are still met: try again later"}
		}
		if slices.ContainsFunc(e.request.Agreed, func(other Agreement) bool { return samePerson(other.Name) == samePerson(by.Name) }) {
			return Answered{}, &refusal{http.StatusConflict, "you already approved it: someone else must agree too"}
		}
		event.Details["reasons"] = strings.Join(a.reasons(e), "; ")
		agreed := append(slices.Clone(e.request.Agreed), by) // It only counts once nothing else can fail.
		if e.action.Approvals > 1 {
			event.Details["approvals"] = fmt.Sprintf("%d of %d", len(agreed), e.action.Approvals)
		}
		if missing := e.action.Approvals - len(agreed); missing > 0 {
			event.Action, e.request.Agreed = "approval given", agreed
			a.Log.Info("someone approves the run, others must agree too", "action", e.action.Name, "by", watch.OneLine(by.String()), "missing", missing)
			return Answered{missing}, nil
		}
		if e.action.DryRun {
			event.Details["dry run"] = "nothing really runs"
		}
		names := make([]string, len(agreed))
		for i, one := range agreed {
			names[i] = one.String()
		}
		if a.start(e, now, strings.Join(names, "; "), false); e.blocked != "" {
			return Answered{}, &refusal{http.StatusServiceUnavailable, e.blocked}
		}
		e.request = nil
		return Answered{}, nil
	}
	return Answered{}, &refusal{http.StatusConflict, "this run no longer waits: someone answered, or its conditions are no longer met, or they found something else"}
}

// trusts tells who can approve for someone else. Otherwise, a single person could give all the
// approvals, with several names. The lock must be held.
func (a *actions) trusts(e *entry, by Agreement) *refusal {
	program := slices.Contains(a.config.OnBehalfOf, cmp.Or(by.Through, by.Name))
	switch {
	case by.Through != "" && !program && (e.action.Approvals > 1 || len(a.config.OnBehalfOf) > 0):
		return &refusal{http.StatusConflict, fmt.Sprintf("ba-action does not know that %q answers for other people: add it to on_behalf_of in its configuration", by.Through)}
	case by.Through == "" && program:
		return &refusal{http.StatusConflict, "this account answers for other people, and does not tell for whom: onBehalfOf is required"}
	}
	return nil
}

// refuse does not ask again until the conditions have not been met for a while. The lock must be held.
func (a *actions) refuse(e *entry, by string, now time.Time) *refusal {
	before := *e.progress
	e.progress.add(Record{StartedAt: now, EndedAt: now, Result: Refused, By: by, Reasons: a.reasons(e)})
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
		if e.request != nil && len(e.request.Agreed) > 0 {
			a.Log.Info("the approvals no longer count: the conditions found something else", "action", e.action.Name)
		}
		e.request = &Approval{ID: rand.Text(), Since: since}
		a.Log.Info("the action waits for an approval", "action", e.action.Name, "reasons", strings.Join(a.reasons(e), "; "))
	}
	e.request.covers = covers // Something that goes away, then comes back, is new.
}

// alertKey starts what found returns for an alert.
const alertKey = `["",`

// found returns the alerts and the series, without their values, which always change.
func (in *input) found() map[string]bool {
	all := map[string]bool{}
	add := func(kind string, of ...any) {
		key, _ := json.Marshal(append([]any{kind}, of...)) // It cannot fail, and sorts the labels.
		all[string(key)] = true
	}
	for _, alert := range in.Alerts {
		add("", alert.Labels, alert.StartsAt.UnixNano()) // One that ended and started again is another problem.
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
func (a *actions) approvalNotice(e *entry) watch.Finding {
	if e.request == nil {
		return watch.Finding{Known: true}
	}
	if e.state == Unsure || e.hold.reason != "" {
		return watch.Finding{}
	}
	what := "an approval"
	if n := e.action.Approvals; n > 1 {
		what = fmt.Sprintf("the approval of %d people", n)
	}
	return watch.Finding{Known: true, Notice: a.config.notice(approvalName, e, e.action.Title+" waits for "+what,
		"It would run "+e.action.does()+". "+strings.Join(a.reasons(e), "; "))}
}

// waiting returns the run that waits, with what the conditions find now. The lock must be held.
func (a *actions) waiting(e *entry) *Approval {
	one := *e.request
	one.Reasons, one.Alerts = a.reasons(e), []map[string]string{}
	one.Needed, one.Agreed = e.action.Approvals, append([]Agreement{}, one.Agreed...)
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
