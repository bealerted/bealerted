package service

import (
	"context"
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

// openAudit reads the journal, even without retention: what it has must then go.
func (s *Service) openAudit() error {
	options := audit.Options{Retention: s.options.AuditRetention, Log: s.log}
	if p := s.persistence; p != nil {
		p.audit = &savedFile{name: "audit"}
		options.Path = p.directory.Path("audit.jsonl")
		options.Saved = func(err error) { p.audit.done(time.Now().Round(0).UTC(), err, s.log) }
	}
	journal, err := audit.Open(options)
	if journal.Enabled() {
		s.audit = journal
	}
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
