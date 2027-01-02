package incident

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/watch"
)

const (
	// backupTimeout is how long a backup may last, with its copies.
	backupTimeout = 30 * time.Minute
	// backupRetry is the time between two attempts, until one succeeds.
	backupRetry = 5 * time.Minute
	// keptBackups are the most recent ones, which are never removed.
	keptBackups = 3
	// alertRepeat is how often a failure is sent, and alertLife how long it lasts without news.
	alertRepeat = time.Minute
	alertLife   = 5 * time.Minute
)

// Backups tells when to copy the database, and where.
type Backups struct {
	Schedule digest.Schedule
	// Retention is how long they are kept, or 0 to keep them all.
	Retention time.Duration
	// Directory is empty and S3 nil if they are not used.
	Directory string
	S3        *S3
	// Labels are added to those of the alert of a failure.
	Labels map[string]string
}

// places returns the destinations by their names.
func (c *Backups) places() map[string]place {
	list := map[string]place{}
	if c == nil {
		return list
	}
	if c.Directory != "" {
		list["directory"] = directory(c.Directory)
	}
	if c.S3 != nil {
		list["s3"] = c.S3
	}
	return list
}

// BackupPlace is what is known of a destination.
type BackupPlace struct {
	Name string `json:"name"`
	// LastSuccess is zero if there is no backup.
	LastSuccess time.Time `json:"lastSuccess,omitzero"`
	// Error is why the last attempt failed, or empty. FailedAt is the first failure since the last
	// success.
	Error    string    `json:"error"`
	FailedAt time.Time `json:"failedAt,omitzero"`
	// Warning is why the old ones are not listed, or not removed.
	Warning string       `json:"warning"`
	Backups []BackupFile `json:"backups"`

	failures int
	triedAt  time.Time
}

// BackupState is the answer about the backups.
type BackupState struct {
	Running bool          `json:"running"`
	Next    time.Time     `json:"next,omitzero"`
	Places  []BackupPlace `json:"places"`
}

// Due is when a destination needs its next backup.
func (p *BackupPlace) Due(schedule digest.Schedule, now time.Time) time.Time {
	switch {
	case p.Error != "":
		return p.triedAt.Add(backupRetry)
	case p.LastSuccess.After(now.Add(time.Minute)):
		return now // The clock was in advance, and is corrected: nobody knows when the last one was done.
	case p.LastSuccess.IsZero() || !schedule.Last(p.LastSuccess, now).IsZero():
		return now // The first one, or one that was missed during a stop.
	}
	return schedule.Next(now)
}

// backupLoop does the backups, one at a time. Only it changes the state.
func (s *service) backupLoop(ctx context.Context) {
	var config *Backups
	places := map[string]*BackupPlace{}
	alerts := map[string]sentAlert{} // The alerts that were sent, by destination.
	repeatAt := time.Time{}
	for {
		s.mu.Lock()
		current, asked := s.config.Backups, s.backupAsked
		s.backupAsked = false
		s.mu.Unlock()
		if current != config {
			repeatAt = time.Time{} // The alerts may change, or end.
			before, known := config.places(), places
			config, places = current, map[string]*BackupPlace{}
			for name, where := range config.places() {
				// A reload does not repair a destination: its failure remains until a backup works.
				if places[name] = known[name]; places[name] == nil || !reflect.DeepEqual(before[name], where) {
					places[name] = &BackupPlace{Name: name}
				}
				s.listBackups(ctx, places[name], where)
			}
		}
		now := time.Now()
		var due []string
		for _, name := range slices.Sorted(maps.Keys(places)) {
			if asked || !places[name].Due(config.Schedule, now).After(now) {
				due = append(due, name)
			}
		}
		s.showBackups(config, places, len(due) > 0)
		if len(due) > 0 {
			if len(alerts) > 0 { // They must not end during the backup, which may be long.
				s.alertBackups(ctx, config, places, alerts, now, backupTimeout+alertLife)
			}
			s.backup(ctx, config, places, due)
			s.showBackups(config, places, false)
			repeatAt = time.Time{}
		}
		if ctx.Err() != nil {
			return
		}
		if now = time.Now(); !now.Before(repeatAt) {
			s.alertBackups(ctx, config, places, alerts, now, alertLife)
			repeatAt = now.Add(alertRepeat)
		}
		next := now.Add(time.Hour) // The clock of the machine may change.
		if len(alerts) > 0 {
			next = repeatAt
		}
		for _, p := range places {
			if at := p.Due(config.Schedule, now); at.Before(next) {
				next = at
			}
		}
		timer := time.NewTimer(max(time.Until(next), 10*time.Millisecond))
		select {
		case <-timer.C:
		case <-s.backups:
		case <-ctx.Done():
		}
		timer.Stop()
		if ctx.Err() != nil {
			return
		}
	}
}

func (s *service) wakeBackups() {
	select {
	case s.backups <- struct{}{}:
	default:
	}
}

// showBackups copies the state for the pages and the metrics.
func (s *service) showBackups(config *Backups, places map[string]*BackupPlace, running bool) {
	var state *BackupState
	if config != nil {
		now := time.Now()
		state = &BackupState{Running: running, Places: []BackupPlace{}}
		for _, name := range slices.Sorted(maps.Keys(places)) {
			p := *places[name]
			state.Places = append(state.Places, p)
			if at := p.Due(config.Schedule, now); state.Next.IsZero() || at.Before(state.Next) {
				state.Next = at
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.backupState = state
}

// listBackups reads what a destination has. A failure is not one of the backups: some storages only
// let write, which protects the old ones.
func (s *service) listBackups(ctx context.Context, p *BackupPlace, where place) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	list, err := where.list(ctx)
	if err != nil {
		p.Warning = "the backups cannot be listed: " + watch.OneLine(err.Error())
		s.Log.Warn("the backups cannot be listed", "destination", p.Name, "error", watch.OneLine(err.Error()))
		return
	}
	newestFirst(list)
	p.Warning, p.Backups = "", append([]BackupFile{}, list...)
	// A backup of a clock that was in advance must not stop those that follow.
	now := time.Now()
	for _, one := range list {
		if !one.At.After(now) && one.At.After(p.LastSuccess) {
			p.LastSuccess = one.At
		}
	}
}

// backup copies the database once, and keeps the copy in the destinations.
func (s *service) backup(ctx context.Context, config *Backups, places map[string]*BackupPlace, names []string) {
	ctx, cancel := context.WithTimeout(ctx, backupTimeout)
	defer cancel()
	at := time.Now().UTC().Truncate(time.Second)
	file, err := os.CreateTemp("", temporaryPrefix) // Only for this user.
	if err == nil {
		defer func() {
			_ = file.Close()
			_ = os.Remove(file.Name())
		}()
		_ = os.Remove(file.Name()) // At once where the system allows it: a crash leaves nothing.
		if err = s.store.db.dump(ctx, file, s.Version, at); err != nil {
			err = fmt.Errorf("the database cannot be copied: %w", withoutPath(err))
		}
	} else {
		err = fmt.Errorf("no temporary file: %w", withoutPath(err))
	}
	for _, name := range names {
		p, where := places[name], config.places()[name]
		problem := err
		if problem == nil {
			if _, problem = file.Seek(0, io.SeekStart); problem == nil {
				problem = where.put(ctx, backupName(at), file)
			}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return // A stop is not a failure.
		}
		p.triedAt = time.Now()
		if problem != nil {
			p.Error = watch.OneLine(problem.Error())
			if p.failures++; p.failures == 1 {
				p.FailedAt = p.triedAt
			}
			s.Log.Error("the backup failed", "destination", name, "error", p.Error, "next", p.triedAt.Add(backupRetry).Format(time.RFC3339))
			continue
		}
		p.LastSuccess, p.Error, p.FailedAt, p.failures = at, "", time.Time{}, 0
		s.Log.Info("backup done", "destination", name, "file", backupName(at))
		s.listBackups(ctx, p, where)
		s.removeOld(ctx, p, where, config.Retention)
	}
}

// removeOld removes the backups that are older than the retention, except the most recent ones: if
// the backups stop, the last ones remain.
func (s *service) removeOld(ctx context.Context, p *BackupPlace, where place, retention time.Duration) {
	if retention == 0 {
		return
	}
	for i := len(p.Backups) - 1; i >= keptBackups && time.Since(p.Backups[i].At) > retention; i-- {
		if err := where.remove(ctx, p.Backups[i].Name); err != nil {
			p.Warning = "the old backups cannot be removed: " + watch.OneLine(err.Error())
			s.Log.Warn("the old backups cannot be removed", "destination", p.Name, "error", watch.OneLine(err.Error()))
			return
		}
		s.Log.Info("old backup removed", "destination", p.Name, "file", p.Backups[i].Name)
		p.Backups = p.Backups[:i]
	}
}

// sentAlert is what identifies an alert about the backups.
type sentAlert struct {
	labels map[string]string
	start  time.Time
}

// alertBackups sends an alert to the servers while the backups fail, from the second attempt.
func (s *service) alertBackups(ctx context.Context, config *Backups, places map[string]*BackupPlace, active map[string]sentAlert, now time.Time, life time.Duration) {
	type alert struct {
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    time.Time         `json:"startsAt"`
		EndsAt      time.Time         `json:"endsAt"`
	}
	var list []alert
	add := func(one sentAlert, description string, ends time.Time) {
		list = append(list, alert{one.labels, map[string]string{"summary": "The backups of ba-incident fail", "description": description}, one.start, ends})
	}
	for name, p := range places {
		if p.failures < 2 {
			continue
		}
		one := sentAlert{map[string]string{"alertname": "BaIncidentBackupFailed", "level": "high"}, p.FailedAt}
		maps.Copy(one.labels, config.Labels)
		one.labels["destination"] = name
		// The end of an alert only works with the labels that it had.
		if old, known := active[name]; known && !maps.Equal(old.labels, one.labels) {
			add(old, "The labels of this alert changed.", now)
		}
		active[name] = one
		last := "There is no older backup."
		if !p.LastSuccess.IsZero() {
			last = "The last one that succeeded is from " + p.LastSuccess.Format(time.RFC3339) + "."
		}
		add(one, p.Error+". "+last, now.Add(life))
	}
	for name, old := range active {
		if p := places[name]; p == nil || p.failures == 0 {
			add(old, "The backups work again.", now)
			delete(active, name)
		}
	}
	if len(list) == 0 {
		return
	}
	body, err := json.Marshal(list)
	if err != nil {
		return
	}
	s.mu.Lock()
	servers := slices.Clone(s.config.Servers)
	s.mu.Unlock()
	reached := false
	for _, server := range servers {
		source := s.watcher.Source(server.Name)
		if source == nil {
			continue
		}
		err := source.SendAlerts(ctx, body)
		if reached = reached || err == nil; err != nil && !errors.Is(err, watch.ErrNotFound) { // It only evaluates rules.
			s.Log.Error("the alert about the backups is not sent", "server", server.Name, "error", err)
		}
	}
	if !reached {
		s.Log.Error("no server has the alert about the backups")
	}
}

// failingBackups tells what fails, for all the pages, or nothing. It is nil without backups.
func (s *service) failingBackups() *string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.config.Backups == nil {
		return nil
	}
	var list []string
	if s.backupState != nil {
		for _, p := range s.backupState.Places {
			if p.Error != "" {
				list = append(list, p.Name+": "+p.Error)
			}
		}
	}
	text := strings.Join(list, "; ")
	return &text
}

var errNoBackups = refusal{http.StatusConflict, "the configuration has no backups"}

func (s *service) readBackups(context.Context, *http.Request) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.config.Backups == nil {
		return nil, errNoBackups
	}
	if s.backupState == nil {
		return BackupState{Running: true, Places: []BackupPlace{}}, nil
	}
	return s.backupState, nil
}

// askBackup starts a backup now, in all the destinations.
func (s *service) askBackup(ctx context.Context, r *http.Request, c *Change) (any, int64, error) {
	s.mu.Lock()
	enabled := s.config.Backups != nil
	s.mu.Unlock()
	if enabled { // Before the backup, which can keep the database busy for a while.
		if err := s.store.write(ctx, func(q querier) error { return s.store.record(ctx, q, c, audit.Event{Action: "backup asked"}) }); err != nil {
			return nil, 0, err
		}
	}
	s.mu.Lock()
	if s.config.Backups != nil {
		s.backupAsked = true
		if s.backupState != nil {
			state := *s.backupState
			state.Running = true
			s.backupState = &state
		}
	}
	s.mu.Unlock()
	s.wakeBackups()
	state, err := s.readBackups(ctx, r)
	return state, 0, err
}

// listCommand writes the backups of the destinations.
func listCommand(ctx context.Context, c *Config, _ []string, stdout io.Writer) error {
	if c.Backups == nil {
		return errNoBackups
	}
	var errs []error
	places := c.Backups.places()
	for _, name := range slices.Sorted(maps.Keys(places)) {
		list, err := places[name].list(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		newestFirst(list)
		for _, one := range list {
			if _, err := fmt.Fprintf(stdout, "%-9s  %s  %d bytes\n", name, one.Name, one.Size); err != nil {
				return err
			}
		}
		if len(list) == 0 {
			_, _ = fmt.Fprintf(stdout, "%-9s  no backup\n", name)
		}
	}
	return errors.Join(errs...)
}

// restoreCommand reads a file, or a backup of one of the destinations by its name.
func restoreCommand(ctx context.Context, c *Config, args []string, stdout io.Writer) error {
	var from io.ReadCloser
	from, err := os.Open(args[0])
	if _, ok := newBackupFile(args[0], 0); ok && errors.Is(err, os.ErrNotExist) {
		places := c.Backups.places()
		for _, name := range slices.Sorted(maps.Keys(places)) {
			file, problem := places[name].open(ctx, args[0])
			if problem == nil {
				from, err = file, nil
				break
			}
			err = errors.Join(err, fmt.Errorf("%s: %w", name, problem))
		}
	}
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	header, rows, err := restore(ctx, c.Database, from)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "restored: %d lines, from ba-incident %s, %s\n", rows, cmp.Or(watch.OneLine(header.Program), "of an unknown version"), header.At.Format(time.RFC3339))
	return err
}
