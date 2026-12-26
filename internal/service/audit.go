package service

import (
	"context"
	"maps"
	"net/http"
	"time"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/recurring"
	"github.com/bealerted/bealerted/internal/silence"
)

// auditInterval is how often the old events are removed, and what the disk refused is written again.
const auditInterval = time.Minute

func (s *Service) openAudit() (err error) {
	options := audit.Options{Retention: s.options.AuditRetention, Log: s.log}
	if p := s.persistence; p != nil {
		p.audit = &savedFile{name: "audit"}
		options.Path = p.directory.Path("audit.jsonl")
		options.Saved = func(err error) { p.audit.done(time.Now().Round(0).UTC(), err, s.log) }
	}
	s.audit, err = audit.Open(options)
	return err
}

func (s *Service) runAudit(ctx context.Context) {
	ticker := time.NewTicker(auditInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.audit.Clean()
		}
	}
}

// record adds to the audit log what a request changed.
func (s *Service) record(r *http.Request, e audit.Event) {
	if s.audit == nil || !s.enabled(config.AuditLog) {
		return
	}
	if e.User = accounts.From(r).Name; e.User == "" && s.options.Web.Users() > 0 { // Otherwise anyone can send a name.
		e.User, _, _ = r.BasicAuth()
	}
	s.audit.Add(e)
	s.cluster.Changed()
}

// changedFrom adds to an event what was different before the change.
func changedFrom(e, before audit.Event) audit.Event {
	e.Details = maps.Clone(e.Details)
	for name, value := range before.Details {
		if value != e.Details[name] {
			e.Details["previous "+name] = value
		}
	}
	if before.Target != e.Target {
		e.Details["previous matchers"] = before.Target
	}
	if before.TargetID != e.TargetID {
		e.Details["previous id"] = before.TargetID
	}
	return e
}

func silenceEvent(action string, one *silence.Silence) audit.Event {
	return audit.Event{Action: action, Target: one.Matchers.String(), TargetID: one.ID, Author: one.CreatedBy, Details: map[string]string{
		"start": one.StartsAt.Format(time.RFC3339), "end": one.EndsAt.Format(time.RFC3339), "comment": one.Comment,
	}}
}

func recurringEvent(action string, one *recurring.Silence) audit.Event {
	return audit.Event{Action: action, Target: one.Matchers.String(), TargetID: one.ID, Author: one.CreatedBy, Details: map[string]string{
		"schedule": one.Schedule, "time zone": one.TimeZone, "duration": one.Duration.String(), "comment": one.Comment,
	}}
}

func (s *Service) auditLog(w http.ResponseWriter, r *http.Request) {
	if s.audit == nil {
		write(w, http.StatusNotFound, "the audit log is disabled")
		return
	}
	s.audit.ServeHTTP(w, r)
}
