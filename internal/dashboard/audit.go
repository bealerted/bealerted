package dashboard

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/storage"
	"github.com/bealerted/bealerted/internal/watch"
)

// unknownResult is for a change whose answer was lost.
const unknownResult = "unknown, the answer was lost"

// Audit implements program.Audited.
func (d *dashboard) Audit() *audit.Journal { return d.journal }

// openAudit opens the audit log, at the start only.
func (d *dashboard) openAudit(c *Config) error {
	if d.journal != nil {
		if d.storagePath != c.StoragePath {
			return errors.New("a restart is needed to change storage_path")
		}
		return nil
	}
	options := audit.Options{Retention: c.AuditRetention, Log: d.Log}
	if c.StoragePath != "" {
		directory, err := storage.Open(c.StoragePath)
		switch {
		case err == nil:
			d.storage, options.Path = directory, directory.Path("audit.jsonl")
		case !c.serviceStorage:
			return err
		case c.AuditRetention > 0:
			// The program stored nothing before 0.16.0: its container may have no place for it.
			d.Log.Warn("the audit log is in memory only, a restart clears it: storage_path gives it a directory", "error", err)
		}
	}
	journal, err := audit.Open(options)
	if err != nil {
		if d.storage != nil {
			err = errors.Join(err, d.storage.Close())
			d.storage = nil
		}
		return err
	}
	d.journal, d.storagePath = journal, c.StoragePath
	return nil
}

func (d *dashboard) record(r *http.Request, e audit.Event) {
	e.User = accounts.From(r).Name
	d.journal.Add(e)
}

// silenceEvent describes a silence, without what was done. It has no start if the server chooses it.
func silenceEvent(matchers []watch.Matcher, start, end time.Time, comment string) audit.Event {
	texts := make([]string, len(matchers))
	for i, m := range matchers {
		if one, err := m.Compile(); err == nil {
			texts[i] = one.String()
		} else {
			texts[i] = m.Name + " " + m.Value
		}
	}
	from := ""
	if !start.IsZero() {
		from = start.UTC().Format(time.RFC3339)
	}
	return audit.Event{Target: "{" + strings.Join(texts, ", ") + "}", Details: map[string]string{
		"start": from, "end": end.UTC().Format(time.RFC3339), "comment": comment,
	}}
}

// shown returns the event of the silence that the page shows for one of the targets, before a change.
func (d *dashboard) shown(targets []watch.Target) (audit.Event, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, one := range d.state.Silences {
		if slices.ContainsFunc(targets, func(t watch.Target) bool { return t.ID != "" && slices.Contains(one.Targets, t) }) {
			return silenceEvent(one.Matchers, one.StartsAt, one.EndsAt, one.Comment), true
		}
	}
	return audit.Event{}, false
}

// recordSilence adds one event for all the servers of a change. What certainly failed everywhere is
// not a change.
func (d *dashboard) recordSilence(r *http.Request, c *Change, results []ChangeResult, lost []bool, end bool, before audit.Event, known bool) {
	var done, failed, unsure, ids []string
	changed := false
	for i, result := range results {
		switch {
		case lost[i]:
			unsure = append(unsure, result.Server)
		case result.Error != "":
			failed = append(failed, result.Server)
			continue
		default:
			done, ids = append(done, result.Server), append(ids, result.ID)
		}
		changed = changed || c.Targets[i].ID != ""
	}
	if len(done)+len(unsure) == 0 {
		return
	}
	var e audit.Event
	switch {
	case !end:
		e = silenceEvent(c.Matchers, c.StartsAt, c.EndsAt, c.Comment)
		e.Action = "silence created"
		if changed {
			e.Action = "silence changed"
			if known {
				e = e.ChangedFrom(before)
			}
		}
	default:
		e = audit.Event{Action: "silence ended", Target: before.Target, Details: map[string]string{"comment": before.Details["comment"]}}
	}
	e.TargetID, e.Author = strings.Join(ids, ", "), c.CreatedBy
	e.Details["servers"], e.Details["failed on"], e.Details["unknown on"] = strings.Join(done, ", "), strings.Join(failed, ", "), strings.Join(unsure, ", ")
	d.record(r, e)
}

// waiting describes a run that waits, before its answer.
func (d *dashboard) waiting(answer Answer) audit.Event {
	e := audit.Event{TargetID: answer.ID, Details: map[string]string{"ba-action": answer.Server}}
	for _, one := range d.actions.View().Waiting {
		if one.Server == answer.Server && one.ID == answer.ID {
			e.Target, e.Details["runs"], e.Details["reasons"] = one.Title, one.Does, strings.Join(one.Reasons, "; ")
		}
	}
	return e
}

func (d *dashboard) recordAnswer(r *http.Request, e audit.Event, approve bool, err error) {
	e.Action = "run refused"
	if approve {
		e.Action = "run approved"
	}
	if err != nil {
		if !errors.Is(err, approval.ErrLost) {
			return
		}
		e.Details["result"] = unknownResult
	}
	d.record(r, e)
}

func (d *dashboard) recordIncident(r *http.Request, one NewIncident, person string, id int64, err error) {
	e := audit.Event{Action: "incident created", Target: one.Title, Author: person, Details: map[string]string{"level": one.Level, "alerts": fmt.Sprint(len(one.Alerts))}}
	switch {
	case err == nil:
		e.TargetID = fmt.Sprint(id)
	case errors.Is(err, errLost):
		e.Details["result"] = unknownResult
	default:
		return
	}
	d.record(r, e)
}
