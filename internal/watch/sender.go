package watch

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
)

const (
	// noticeRepeat is how often the alerts are sent, and noticeLife how long they last without news:
	// a restart or an outage of the program does not end them.
	noticeRepeat = time.Minute
	noticeLife   = time.Hour
	// endRepeat is how long an end is sent, for a server that did not have it.
	endRepeat = 15 * time.Minute
	// settle is how long the changes are gathered.
	settle      = time.Second
	sendTimeout = 30 * time.Second
)

// Notice is an alert that a program sends, in the format of the API of Alertmanager. The program
// gives the labels, the annotations and the link: the sender knows the times.
type Notice struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
	Link        string            `json:"generatorURL,omitempty"`
}

func (n *Notice) key() string {
	text, _ := json.Marshal(n.Labels) // The names are sorted.
	return string(text)
}

// Finding is what a program knows about one of its possible alerts.
type Finding struct {
	// Notice is nil if there is no alert.
	Notice *Notice
	// Known is false if nobody can tell whether there is one: it then remains as it is.
	Known bool
}

// Receiver is a server that receives the alerts of a program.
type Receiver struct {
	Name string `json:"name"`
	// SentAt is the last success.
	SentAt time.Time `json:"-"`
	Error  string    `json:"error,omitempty"`
}

// Sender gives the alerts of a program to servers, again and again. An alert that has other labels
// is another one: the previous one ends.
type Sender struct {
	log *slog.Logger
	// find returns the possible alerts, by names of the program. One that is missing is over.
	find func() map[string]Finding
	// failed is called when the errors of the receivers change.
	failed func()
	wake   chan struct{}
	// Quiet sends nothing without any alert, not even to check that the servers accept them.
	Quiet bool

	mu        sync.Mutex
	receivers []Receiver
	// off tells that the program must not have any alert: only the ends of the previous ones are sent.
	off bool
	// active has the names of find as keys, and ended the labels.
	active, ended map[string]Notice
}

// NewSender returns a sender without any server. Its functions can use the lock of the program.
func NewSender(log *slog.Logger, find func() map[string]Finding, failed func()) *Sender {
	return &Sender{log: log, find: find, failed: failed, wake: make(chan struct{}, 1), active: map[string]Notice{}, ended: map[string]Notice{}}
}

// Wake tells that the alerts may be other ones. It never waits.
func (s *Sender) Wake() {
	select {
	case s.wake <- struct{}{}:
	default: // It is already known.
	}
}

// Use replaces the servers, once Run has stopped, and tells whether the program has alerts. If it does
// not have any more, Run sends the ends of those that are active.
func (s *Sender) Use(servers []Server, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.off = !on
	receivers := make([]Receiver, len(servers))
	for i, server := range servers {
		receivers[i].Name = server.Name
		for _, old := range s.receivers {
			if old.Name == server.Name {
				receivers[i] = old
			}
		}
	}
	s.receivers = receivers
}

// Receivers returns the servers, with their errors. There is none for a program without alerts.
func (s *Sender) Receivers() []Receiver {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.off {
		return []Receiver{}
	}
	return append([]Receiver{}, s.receivers...)
}

// done tells that there is nothing to send, now and later.
func (s *Sender) done() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.off && len(s.active) == 0 && len(s.ended) == 0
}

// refresh finds the alerts that start and those that end, and returns what to send, with a text that
// is the same while nothing changes.
func (s *Sender) refresh(now time.Time) (list []Notice, text string) {
	s.mu.Lock()
	off := s.off
	s.mu.Unlock()
	var found map[string]Finding
	if !off {
		found = s.find()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	end := func(name string) {
		one := s.active[name]
		one.EndsAt = now
		s.ended[one.key()] = one
		delete(s.active, name)
	}
	for name, one := range found {
		if !one.Known {
			continue
		}
		next := one.Notice
		before, active := s.active[name]
		if active && (next == nil || next.key() != before.key()) {
			end(name)
		}
		if next == nil {
			continue
		}
		if next.StartsAt = now; active {
			next.StartsAt = before.StartsAt
		}
		s.active[name] = *next
		delete(s.ended, next.key())
	}
	for name := range s.active {
		if _, possible := found[name]; !possible {
			end(name)
		}
	}
	maps.DeleteFunc(s.ended, func(_ string, one Notice) bool { return now.Sub(one.EndsAt) > endRepeat })
	list = append([]Notice{}, slices.Collect(maps.Values(s.ended))...)
	for _, one := range s.active {
		one.EndsAt = now.Add(noticeLife)
		list = append(list, one)
	}
	state, _ := json.Marshal([]any{s.active, s.ended}) // Texts and times have no error.
	return list, string(state)
}

// Run sends the alerts until the end of the context.
func (s *Sender) Run(ctx context.Context, servers []*Source) {
	ticker := time.NewTicker(noticeRepeat)
	defer ticker.Stop()
	var last string
	for !s.done() {
		repeat := false
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			repeat = true
		case <-s.wake:
			select {
			case <-time.After(settle):
			case <-ctx.Done():
				return
			}
		}
		list, text := s.refresh(time.Now())
		if !repeat && text == last {
			continue
		}
		if last = text; s.Quiet && len(list) == 0 {
			continue
		}
		// Without any alert, this only checks that the servers accept them.
		body, err := json.Marshal(list)
		if err != nil {
			s.log.Error("the alerts cannot be written", "error", err)
			continue
		}
		s.send(ctx, servers, body)
	}
}

func (s *Sender) send(ctx context.Context, servers []*Source, body []byte) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Go(func() { errs[i] = server.SendAlerts(ctx, body) })
	}
	wg.Wait()
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	if s.note(errs) {
		s.failed()
	}
}

// note keeps the results, and tells whether the errors are other ones.
func (s *Sender) note(errs []error) (changed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, err := range errs {
		r := &s.receivers[i]
		before := r.Error
		if err == nil {
			if r.Error, r.SentAt = "", time.Now(); before != "" {
				s.log.Info("the server receives the alerts again", "server", r.Name)
			}
		} else {
			if r.Error = err.Error(); errors.Is(err, ErrNotFound) {
				r.Error = "it accepts no alerts: its configuration needs a route"
			}
			if before == "" {
				s.log.Error("the alerts are not sent", "server", r.Name, "error", r.Error)
			}
		}
		changed = changed || before != r.Error
	}
	return changed
}
