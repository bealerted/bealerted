package digest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

const (
	// sendTimeout limits the attempts to send a digest, and tryTimeout one that someone waits for.
	sendTimeout = 5 * time.Minute
	tryTimeout  = 30 * time.Second
	// maxSleep limits the effect of a change of the clock.
	maxSleep = time.Minute
	// watchInterval is how often an instance checks that another one did not send the digest.
	watchInterval = 200 * time.Millisecond
)

// Sender sends a message to a channel, and tries again until the context is done.
type Sender func(ctx context.Context, receiver string, channel alertmanager.Channel, m Message) error

// Target is what a configuration gives to send the digests.
type Target struct {
	Digests     []Digest
	Routing     *alertmanager.Config
	ExternalURL *url.URL
	Send        Sender
}

// Result is what happened to a channel.
type Result struct {
	// SentAt is zero if the digest was not sent.
	SentAt time.Time `json:"sentAt,omitzero"`
	Error  string    `json:"error,omitempty"`
}

// Run is the last execution of a digest.
type Run struct {
	Name string `json:"name"`
	// Schedule is known since Since: the times before are not missed.
	Schedule string    `json:"schedule"`
	Since    time.Time `json:"since"`
	// At is when the digest was due. It is zero before the first one.
	At time.Time `json:"at,omitzero"`
	// Finished tells that there is nothing more to do, even if a channel failed.
	Finished bool `json:"finished,omitempty"`
	// Alerts is the number of alerts, and Skipped tells that there was none to send.
	Alerts  int  `json:"alerts"`
	Skipped bool `json:"skipped,omitempty"`
	// Error is a problem before the channels.
	Error    string            `json:"error,omitempty"`
	Channels map[string]Result `json:"channels,omitempty"`
}

// Failed tells whether someone did not receive the digest.
func (r Run) Failed() bool {
	return r.Error != "" || slices.ContainsFunc(slices.Collect(maps.Values(r.Channels)), func(c Result) bool { return c.SentAt.IsZero() })
}

// Options are what the digests need from bealerted.
type Options struct {
	History Lister
	// Turn waits until this instance may send, in a cluster. It is nil if there is only one.
	Turn func(ctx context.Context) error
	// Changed is called after each change of the runs.
	Changed func()
	// LogOnly logs the digests instead of sending them.
	LogOnly bool
	Log     *slog.Logger
}

// Runner sends the digests when they are due.
type Runner struct {
	options Options
	updated chan struct{}

	mu     sync.Mutex
	target Target
	next   map[string]time.Time
	runs   map[string]Run
	// versions has the change that made each run.
	versions map[string]uint64
	changes  uint64
	busy     map[string]bool
}

// NewRunner returns a runner that has no digest yet.
func NewRunner(options Options) *Runner {
	return &Runner{
		options: options, updated: make(chan struct{}, 1),
		next: map[string]time.Time{}, runs: map[string]Run{}, versions: map[string]uint64{}, busy: map[string]bool{},
	}
}

// Restore gives the runs of a previous program. It is called before Update.
func (r *Runner) Restore(runs []Run) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, run := range runs {
		// The clock may have been in advance: the next digest must not wait until it is right.
		if run.At.After(now) {
			run.At = now
		}
		if run.Since.After(now) {
			run.Since = now
		}
		r.set(run)
	}
}

func (r *Runner) set(run Run) {
	r.changes++
	r.runs[run.Name], r.versions[run.Name] = run, r.changes
}

// Update changes the digests. A digest that was due while bealerted was stopped is due now.
func (r *Runner) Update(target Target) {
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	old := r.next
	r.target, r.next = target, map[string]time.Time{}
	for _, one := range target.Digests {
		schedule := one.Schedule.text + " " + one.Schedule.location.String()
		run, known := r.runs[one.Name]
		next, planned := old[one.Name]
		switch {
		case !known || run.Schedule != schedule:
			run.Name, run.Schedule, run.Since = one.Name, schedule, now.Round(0)
			run.Finished = true // The previous schedule does not matter anymore.
			r.set(run)
			next = one.Schedule.Next(now)
		case !planned: // Since the start of the program.
			after := run.Since
			if run.At.After(after) {
				after = run.At
			}
			if next = one.Schedule.Last(after, now); next.IsZero() {
				if next = one.Schedule.Next(now); !run.At.IsZero() && !run.Finished {
					next = run.At // It was interrupted.
				}
			}
		}
		r.next[one.Name] = next
	}
	maps.DeleteFunc(r.runs, func(name string, _ Run) bool { _, exists := r.next[name]; return !exists })
	select {
	case r.updated <- struct{}{}:
	default:
	}
}

// Run sends the digests until the context is done.
func (r *Runner) Run(ctx context.Context) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		wait := maxSleep
		now := time.Now()
		r.mu.Lock()
		for _, one := range r.target.Digests {
			next := r.next[one.Name]
			if run := r.runs[one.Name]; run.At.Sub(now) > maxAdvance { // The clock was in advance, and went back.
				run.At = now.Round(0)
				r.set(run)
			}
			if planned := one.Schedule.Next(now); next.After(planned) {
				next, r.next[one.Name] = planned, planned
			}
			if next.After(now) {
				wait = min(wait, next.Sub(now))
				continue
			}
			if r.busy[one.Name] {
				wait = min(wait, time.Second)
				continue
			}
			if last := one.Schedule.Last(next, now); !last.IsZero() {
				next = last // For example, the computer slept.
			}
			r.next[one.Name] = one.Schedule.Next(now)
			wait = min(wait, r.next[one.Name].Sub(now))
			r.busy[one.Name] = true
			target := r.target
			wg.Go(func() {
				r.execute(ctx, target, one, next)
				r.mu.Lock()
				delete(r.busy, one.Name)
				r.mu.Unlock()
			})
		}
		r.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-r.updated:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		timer.Stop()
	}
}

// change modifies the run of a digest, unless a later one replaced it.
func (r *Runner) change(name string, at time.Time, f func(run *Run)) {
	r.mu.Lock()
	run, exists := r.runs[name]
	if !exists || run.At.After(at) {
		r.mu.Unlock()
		return
	}
	if run.At.Before(at) {
		run = Run{Name: name, Schedule: run.Schedule, Since: run.Since, At: at}
	}
	run.Channels = maps.Clone(run.Channels) // Others may read the previous one.
	f(&run)
	r.set(run)
	r.mu.Unlock()
	r.options.Changed()
}

// done tells whether a channel already has the digest of a time. An instance without alerts
// does not decide for the others: each one has its own history.
func (r *Runner) done(name, channel string, at time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	run, exists := r.runs[name]
	return !exists || run.At.After(at) || run.At.Equal(at) && !run.Channels[channel].SentAt.IsZero()
}

func (r *Runner) execute(ctx context.Context, target Target, one Digest, at time.Time) {
	log := r.options.Log.With("digest", one.Name, "receiver", one.Receiver)
	if r.options.Turn != nil && r.options.Turn(ctx) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	channels := target.channels(one)
	if !slices.ContainsFunc(channels, func(c alertmanager.Channel) bool { return !r.done(one.Name, c.String(), at) }) {
		return // Another instance did it.
	}
	m, err := r.write(ctx, target, one, at)
	if errors.Is(ctx.Err(), context.Canceled) {
		return // The next start does it.
	}
	if err != nil {
		log.Error("the digest cannot be written", "error", err)
		r.change(one.Name, at, func(run *Run) { run.Error, run.Finished = err.Error(), true })
		return
	}
	empty := m.Data.Total == 0 && !one.SendEmpty
	r.change(one.Name, at, func(run *Run) { run.Alerts, run.Error, run.Skipped = m.Data.Total, "", empty })
	switch {
	case empty:
		log.Info("no alert: the digest is not sent")
	case r.options.LogOnly:
		log.Info("digest not sent, only logged", "title", m.Title, "text", m.Text)
	default:
		var wg sync.WaitGroup
		for _, channel := range channels {
			wg.Go(func() { r.send(ctx, target, one, channel, m, log.With("channel", channel.String())) })
		}
		wg.Wait()
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		r.change(one.Name, at, func(run *Run) { run.Finished = true })
	}
}

func (r *Runner) send(ctx context.Context, target Target, one Digest, channel alertmanager.Channel, m Message, log *slog.Logger) {
	name, at := channel.String(), m.Data.To
	if r.done(one.Name, name, at) {
		return
	}
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.options.Turn != nil { // Another instance may succeed during the attempts of this one.
		go func() {
			ticker := time.NewTicker(watchInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if r.done(one.Name, name, at) {
						cancel()
					}
				}
			}
		}()
	}
	err := target.Send(ctx, one.Receiver, channel, m)
	if err != nil && (errors.Is(parent.Err(), context.Canceled) || r.done(one.Name, name, at)) {
		return
	}
	result := Result{SentAt: time.Now().Round(0)}
	if err != nil {
		result = Result{Error: err.Error()}
		log.Error("digest not sent", "error", err)
	} else {
		log.Info("digest sent", "alerts", m.Data.Total)
	}
	r.change(one.Name, at, func(run *Run) {
		if run.Channels == nil {
			run.Channels = map[string]Result{}
		}
		if err == nil || run.Channels[name].SentAt.IsZero() {
			run.Channels[name] = result
		}
	})
}

func (t *Target) channels(one Digest) []alertmanager.Channel {
	for _, receiver := range t.Routing.Receivers {
		if receiver.Name == one.Receiver {
			return Channels(receiver)
		}
	}
	return nil
}

func (r *Runner) write(ctx context.Context, target Target, one Digest, at time.Time) (Message, error) {
	d, err := one.data(ctx, r.options.History, at, target.ExternalURL)
	if err != nil {
		return Message{}, err
	}
	t := *target.Routing.Template // A copy, with its own address.
	t.ExternalURL = target.ExternalURL
	return one.message(&t, d)
}

// ErrUnknown means that there is no digest with this name.
var ErrUnknown = errors.New("unknown digest")

func (r *Runner) find(name string) (Target, Digest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, one := range r.target.Digests {
		if one.Name == name {
			return r.target, one, nil
		}
	}
	return Target{}, Digest{}, fmt.Errorf("%w %q", ErrUnknown, name)
}

// Preview writes a digest as if it was due now.
func (r *Runner) Preview(ctx context.Context, name string) (Message, error) {
	target, one, err := r.find(name)
	if err != nil {
		return Message{}, err
	}
	return r.write(ctx, target, one, time.Now())
}

// SendNow sends a digest at once, even if it is empty. The next one is still sent.
func (r *Runner) SendNow(ctx context.Context, name string) (map[string]Result, error) {
	target, one, err := r.find(name)
	if err != nil {
		return nil, err
	}
	m, err := r.write(ctx, target, one, time.Now())
	if err != nil {
		return nil, err
	}
	results := sendAll(ctx, target, one, target.channels(one), m)
	r.options.Log.Info("digest sent by hand", "digest", one.Name, "receiver", one.Receiver)
	return results, nil
}

// ErrUnknownChannel means that the receiver of a digest has no such channel.
var ErrUnknownChannel = errors.New("unknown channel")

// Test sends a digest at once, with a title that tells that it is a test. An empty channel means
// all those of the receiver.
func (r *Runner) Test(ctx context.Context, name, channel string) (map[string]Result, error) {
	target, one, err := r.find(name)
	if err != nil {
		return nil, err
	}
	list := target.channels(one)
	if channel != "" {
		if list = slices.DeleteFunc(list, func(c alertmanager.Channel) bool { return c.String() != channel }); len(list) == 0 {
			return nil, fmt.Errorf("%w: the receiver %q has no channel %q for a digest", ErrUnknownChannel, one.Receiver, channel)
		}
	}
	m, err := r.write(ctx, target, one, time.Now())
	if err != nil {
		return nil, err
	}
	m.Title = "[TEST] " + m.Title
	results := sendAll(ctx, target, one, list, m)
	r.options.Log.Info("test of a digest sent", "digest", one.Name, "receiver", one.Receiver)
	return results, nil
}

// sendAll waits for the result of each channel.
func sendAll(ctx context.Context, target Target, one Digest, channels []alertmanager.Channel, m Message) map[string]Result {
	ctx, cancel := context.WithTimeout(ctx, tryTimeout)
	defer cancel()
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		results = map[string]Result{}
	)
	for _, channel := range channels {
		wg.Go(func() {
			var result Result
			if err := target.Send(ctx, one.Receiver, channel, m); err != nil {
				result.Error = err.Error()
			} else {
				result.SentAt = time.Now().Round(0)
			}
			mu.Lock()
			results[channel.String()] = result
			mu.Unlock()
		})
	}
	wg.Wait()
	return results
}

// Status is the state of a digest.
type Status struct {
	Digest
	// Channels are those that receive the digest.
	Channels []string
	Next     time.Time
	Run      Run
}

// Status returns the state of the digests, in the order of the configuration.
func (r *Runner) Status() []Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := make([]Status, len(r.target.Digests))
	for i, one := range r.target.Digests {
		list[i] = Status{Digest: one, Next: r.next[one.Name], Run: r.runs[one.Name]}
		for _, channel := range r.target.channels(one) {
			list[i].Channels = append(list[i].Channels, channel.String())
		}
	}
	return list
}

// Since returns the runs that changed after a position, and the position to give next time.
func (r *Runner) Since(changes uint64) ([]Run, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if changes == r.changes {
		return nil, changes
	}
	var list []Run
	for _, name := range slices.Sorted(maps.Keys(r.runs)) {
		if r.versions[name] > changes {
			list = append(list, r.runs[name])
		}
	}
	return list, r.changes
}

// maxAdvance is how far in the future a run of another instance may be.
const maxAdvance = time.Hour

// Merge takes the runs of another instance, if they tell something new.
func (r *Runner) Merge(runs []Run) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	merged := false
	for _, other := range runs {
		own, exists := r.runs[other.Name]
		switch {
		case !exists || other.At.IsZero() || other.At.Before(own.At):
			continue
		case time.Until(other.At) > maxAdvance: // Its clock is wrong.
			continue
		case other.At.After(own.At):
			other.Schedule, other.Since = own.Schedule, own.Since
			other.Finished = other.Finished && !other.Skipped // It remains to look at our own history.
			r.set(other)
			merged = true
			continue
		}
		// Both worked on the same one: what is sent wins.
		next := own
		next.Channels = maps.Clone(own.Channels)
		changed := false
		for name, result := range other.Channels {
			if known, exists := own.Channels[name]; !exists || known.SentAt.IsZero() && !result.SentAt.IsZero() {
				if next.Channels == nil {
					next.Channels = map[string]Result{}
				}
				next.Channels[name], changed = result, true
			}
		}
		if len(next.Channels) > 0 && next.Skipped { // The other instance has alerts.
			next.Skipped, next.Alerts, changed = false, other.Alerts, true
		}
		if other.Finished && !other.Skipped && !own.Finished {
			next.Finished, changed = true, true
		}
		if changed {
			r.set(next)
			merged = true
		}
	}
	return merged
}
