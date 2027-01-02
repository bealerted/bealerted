package service

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/recurring"
	"github.com/bealerted/bealerted/internal/silence"
	"github.com/bealerted/bealerted/internal/storage"
	"github.com/bealerted/bealerted/internal/unstable"
)

const (
	// saveInterval is how long what was notified may wait to be stored: a crash repeats
	// at most the notifications of this time.
	saveInterval = 5 * time.Second
	// alertsInterval is how often the alerts are stored if nothing is notified. Their
	// sources send them again anyway.
	alertsInterval = time.Minute
)

// persistence keeps the state of the service in a directory.
type persistence struct {
	service   *Service
	directory *storage.Directory
	// read is what the files had at the start.
	read struct {
		silences  []*silence.Silence
		recurring []*recurring.Silence
		alerts    storedAlerts
		notifiers []channels.Saved
		digests   []digest.Run
		at        time.Time
	}
	// silences, alerts and notifiers are nil without dispatcher, and history if there is none.
	silences, recurring, alerts, notifiers, digests, history, audit *savedFile
}

// savedFile is the state of a file.
type savedFile struct {
	name string
	// saving is held to write the file, so that the last state wins.
	saving sync.Mutex

	mu      sync.Mutex
	failed  bool
	savedAt time.Time
}

// storedAlerts has the alerts with what was notified about them: if one was older than
// the other, a restart could announce again an alert that is over.
type storedAlerts struct {
	Alerts []storedAlert `json:"alerts"`
	// Waiting has the alerts without news since a previous run.
	Waiting       []storedAlert   `json:"waiting,omitempty"`
	Notifications []dispatch.Sent `json:"notifications"`
	// Over has the fingerprints of those that ended for another instance, without news here yet.
	Over []string `json:"over,omitempty"`
	// Unstable has the alerts that start too often, or may soon.
	Unstable []unstable.Saved `json:"unstable,omitempty"`
	// Limits has what the receivers with a limit of messages sent.
	Limits []dispatch.SentLimit `json:"limits,omitempty"`
	// Missed has the alerts that their next summaries must count.
	Missed []dispatch.Missed `json:"missed,omitempty"`
}

type storedAlert struct {
	Labels       model.LabelSet `json:"labels"`
	Annotations  model.LabelSet `json:"annotations,omitempty"`
	StartsAt     time.Time      `json:"startsAt"`
	EndsAt       time.Time      `json:"endsAt"`
	GeneratorURL string         `json:"generatorURL,omitempty"`
	UpdatedAt    time.Time      `json:"updatedAt"`
	// Timeout tells that the end is not known, but estimated.
	Timeout bool `json:"timeout,omitempty"`
	// Receivers are those that the history knows.
	Receivers []string `json:"receivers,omitempty"`
}

func newStoredAlerts(alerts []*alert.Alert, receivers map[model.Fingerprint][]string) []storedAlert {
	list := make([]storedAlert, len(alerts))
	for i, a := range alerts {
		list[i] = storedAlert{
			Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, EndsAt: a.EndsAt, GeneratorURL: a.GeneratorURL,
			UpdatedAt: a.UpdatedAt, Timeout: a.Timeout, Receivers: receivers[a.Fingerprint()],
		}
	}
	return list
}

func restoreAlerts(list []storedAlert) []*alert.Alert {
	alerts := make([]*alert.Alert, len(list))
	for i, a := range list {
		alerts[i] = alert.New(model.Alert{
			Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, EndsAt: a.EndsAt, GeneratorURL: a.GeneratorURL,
		}, a.UpdatedAt, a.Timeout)
	}
	return alerts
}

// openStorage reads the files. Nothing is notified before restore.
func (s *Service) openStorage(path string) (*persistence, error) {
	directory, err := storage.Open(path)
	if err != nil {
		return nil, err
	}
	p := &persistence{service: s, directory: directory}
	if s.dispatcher != nil {
		p.silences, p.recurring = &savedFile{name: "silences"}, &savedFile{name: "recurring_silences"}
		if _, err = directory.Read(p.silences.name, &p.read.silences); err == nil {
			_, err = directory.Read(p.recurring.name, &p.read.recurring)
		}
		if err == nil && !s.options.LogNotifications {
			p.alerts = &savedFile{name: "alerts"}
			p.read.at, err = directory.Read(p.alerts.name, &p.read.alerts)
			if err == nil && s.options.NotifierRetention > 0 {
				p.notifiers = &savedFile{name: "notifiers"}
				_, err = directory.Read(p.notifiers.name, &p.read.notifiers)
			}
			if err == nil && s.options.HistoryRetention > 0 {
				p.digests = &savedFile{name: "digests"}
				_, err = directory.Read(p.digests.name, &p.read.digests)
			}
		}
	}
	if err != nil {
		_ = directory.Close()
		return nil, err
	}
	return p, nil
}

// restore gives the state of the previous run to the service.
func (p *persistence) restore() {
	s := p.service
	if s.dispatcher == nil {
		return
	}
	s.silences.Restore(p.read.silences)
	if known := s.recurring.Merge(p.read.recurring); len(known) < len(p.read.recurring) {
		s.log.Warn("some recurring silences are old or invalid, they are forgotten", "count", len(p.read.recurring)-len(known))
	}
	s.planSilences() // Before the first notification.
	s.channelSet().Restore(p.read.notifiers)
	if s.digests != nil {
		s.digests.Restore(p.read.digests)
	}
	known, waiting := s.store.Restore(restoreAlerts(p.read.alerts.Alerts), restoreAlerts(p.read.alerts.Waiting), p.read.at)
	s.inhibitor.Add(slices.Concat(known, waiting)) // First, as these alerts may mute each other.
	if s.history != nil {
		s.history.Restore(slices.Concat(known, waiting), p.read.at)
		for _, a := range slices.Concat(p.read.alerts.Alerts, p.read.alerts.Waiting) {
			for _, receiver := range a.Receivers {
				s.history.Notified(receiver, []model.Fingerprint{a.Labels.Fingerprint()})
			}
		}
	}
	s.dispatcher.Restore(p.read.alerts.Notifications)
	s.dispatcher.MergeLimits(p.read.alerts.Limits)
	s.dispatcher.RestoreMissed(p.read.alerts.Missed)
	s.recordSent(p.read.alerts.Notifications)
	s.unstable.Restore(p.read.alerts.Unstable, slices.Concat(known, waiting))
	s.dispatcher.Await(waiting)
	s.dispatcher.Resume(known)
	s.dispatcher.ResumeOver(p.read.alerts.Over)
	if s.engine != nil {
		s.engine.KeepFiring(func(labels map[string]string) (time.Time, bool) { return s.store.StartedAt(labelSet(labels)) })
	}
	s.log.Info("state restored", "silences", len(p.read.silences), "alerts", len(known)+len(waiting), "notifications", len(p.read.alerts.Notifications))
	p.read.silences, p.read.recurring, p.read.alerts, p.read.notifiers, p.read.digests = nil, nil, storedAlerts{}, nil, nil
}

// run stores the state regularly until the context is done.
func (p *persistence) run(ctx context.Context) {
	if p.silences == nil {
		return
	}
	ticker := time.NewTicker(saveInterval)
	defer ticker.Stop()
	var saved, savedFailures, savedNotifications uint64
	last := time.Now()
	lastNotifiers := last
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if p.silences.hasFailed() {
				p.saveSilences()
			}
			if p.recurring.hasFailed() {
				p.saveRecurring()
			}
			if p.digests != nil && p.digests.hasFailed() {
				p.saveDigests()
			}
			changes := p.service.dispatcher.Changes()
			if changes != saved || now.Sub(last) >= alertsInterval || p.alerts != nil && p.alerts.hasFailed() {
				p.saveAlerts()
				saved, last = changes, now
			}
			// The successes can wait: a crash only loses their number.
			set := p.service.channelSet()
			failures, notifications := set.Changes(), set.Notifications()
			if failures != savedFailures || notifications != savedNotifications && now.Sub(lastNotifiers) >= alertsInterval || p.notifiers != nil && p.notifiers.hasFailed() {
				p.saveNotifiers()
				savedFailures, savedNotifications, lastNotifiers = failures, notifications, now
			}
		}
	}
}

// close stores the final state, once nothing changes it anymore.
func (p *persistence) close() {
	if p.silences != nil {
		p.saveSilences()
		p.saveRecurring()
		p.saveAlerts()
		p.saveNotifiers()
		p.saveDigests()
	}
	if err := p.directory.Close(); err != nil {
		p.service.log.Error("the storage is not closed properly", "error", err)
	}
}

// saveSilences stores the silences at once: nobody else knows them. It does nothing
// without storage.
func (p *persistence) saveSilences() {
	if p == nil {
		return
	}
	p.save(p.silences, func() any { return p.service.silences.All() })
}

func (p *persistence) saveRecurring() {
	if p == nil {
		return
	}
	p.save(p.recurring, func() any { return p.service.recurring.All() })
}

func (p *persistence) saveAlerts() {
	if p.alerts == nil {
		return // Nobody received the notifications: a later run must send them.
	}
	p.save(p.alerts, func() any {
		// First the waiting ones: they may move to the dispatcher in the meantime.
		waiting := p.service.store.Waiting()
		over := p.service.dispatcher.Over()
		alerts, sent := p.service.dispatcher.Snapshot()
		limits, _ := p.service.dispatcher.LimitsSince(0)
		moved := make(map[model.Fingerprint]bool, len(alerts))
		for _, a := range alerts {
			moved[a.Fingerprint()] = true
		}
		waiting = slices.DeleteFunc(waiting, func(a *alert.Alert) bool { return moved[a.Fingerprint()] })
		var receivers map[model.Fingerprint][]string
		if p.service.history != nil {
			receivers = p.service.history.Receivers()
		}
		return storedAlerts{Alerts: newStoredAlerts(alerts, receivers), Waiting: newStoredAlerts(waiting, receivers), Notifications: sent, Over: over, Unstable: p.service.unstable.Save(), Limits: limits, Missed: p.service.dispatcher.Missed()}
	})
}

func (p *persistence) saveNotifiers() {
	if p.notifiers != nil {
		p.save(p.notifiers, func() any { return p.service.channelSet().Save() })
	}
}

// saveDigests stores the results of the digests at once: they are rare, and a restart must not
// send one again.
func (p *persistence) saveDigests() {
	if p == nil || p.digests == nil {
		return
	}
	p.save(p.digests, func() any {
		runs, _ := p.service.digests.Since(0)
		return runs
	})
}

func (p *persistence) save(f *savedFile, data func() any) {
	f.saving.Lock()
	defer f.saving.Unlock()
	now := time.Now().Round(0).UTC()
	err := p.directory.Write(f.name, now, data())
	f.done(now, err, p.service.log)
}

// done records the result. A failure is logged once, as it is likely to last.
func (f *savedFile) done(now time.Time, err error, log *slog.Logger) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case err != nil && !f.failed:
		log.Error("the state is not saved, a restart would lose it", "file", f.name, "error", err)
	case err == nil && f.failed:
		log.Info("the state is saved again", "file", f.name)
	}
	f.failed = err != nil
	if err == nil {
		f.savedAt = now
	}
}

func (f *savedFile) hasFailed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed
}

type savedStatus struct {
	name    string
	failed  bool
	savedAt time.Time
}

// status returns the state of the files. There is none without storage.
func (p *persistence) status() []savedStatus {
	if p == nil {
		return nil
	}
	var list []savedStatus
	for _, f := range []*savedFile{p.silences, p.recurring, p.alerts, p.notifiers, p.digests, p.history, p.audit} {
		if f == nil {
			continue
		}
		f.mu.Lock()
		list = append(list, savedStatus{f.name, f.failed, f.savedAt})
		f.mu.Unlock()
	}
	return list
}
