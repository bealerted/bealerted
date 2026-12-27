package status

import (
	"net/http"
	"slices"
	"time"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
)

// Audit implements program.Audited.
func (s *status) Audit() *audit.Journal { return s.audited() }

// audited returns the journal, which a reload may be the first to need.
func (s *status) audited() *audit.Journal {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.journal
}

func correctionEvent(action string, c *Correction) audit.Event {
	until := "until someone removes it"
	if !c.Until.IsZero() {
		until = c.Until.UTC().Format(time.RFC3339)
	}
	details := map[string]string{"state": c.State, "end": until, "comment": c.Comment}
	if !c.From.IsZero() {
		details["start"] = c.From.UTC().Format(time.RFC3339)
	}
	return audit.Event{Action: action, Details: details}
}

// record adds a correction to the audit log, or its removal if c is nil.
func (s *status) record(r *http.Request, before, c *Correction, past bool) {
	var e audit.Event
	switch {
	case past:
		e = correctionEvent("past corrected", c)
	case c != nil && before != nil:
		e = correctionEvent("correction changed", c).ChangedFrom(correctionEvent("", before))
	case c != nil:
		e = correctionEvent("correction set", c)
	case before != nil:
		e = correctionEvent("correction removed", before)
	default:
		return // There was nothing to remove.
	}
	e.User, e.TargetID = accounts.From(r).Name, r.PathValue("product")
	s.mu.Lock()
	if i := slices.IndexFunc(s.current.Products, func(p Product) bool { return p.Name == e.TargetID }); i >= 0 {
		e.Target = s.current.Products[i].Title
	}
	s.mu.Unlock()
	s.audited().Add(e)
	s.cluster.Changed()
}
