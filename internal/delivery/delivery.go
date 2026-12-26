// Package delivery sends what waits in a queue, and tries again when the server is
// not available.
package delivery

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

const (
	// After a failure, the wait doubles from the first to the last value.
	firstRetry = time.Second
	lastRetry  = 30 * time.Second
	// stopTimeout limits how long the last items delay the end of the program.
	stopTimeout = 5 * time.Second
)

// Loop sends the content of a queue.
type Loop struct {
	// What names the items in the logs, such as alerts.
	What string
	Log  *slog.Logger
	// Send sends a part of the queue. It returns false if the queue is empty, and
	// an error if the same items must be sent again.
	Send func(ctx context.Context) (bool, error)

	// Counters are updated by the loop and by the sender.
	Counters Counters

	wake chan struct{}
}

// Counters count items since the start of the program, except failures.
type Counters struct {
	Sent    atomic.Uint64
	Refused atomic.Uint64
	Dropped atomic.Uint64
	// Failures counts the requests that failed and are tried again.
	Failures atomic.Uint64
	// Failing tells that the last request failed, and that its items still wait.
	Failing atomic.Bool
}

// Adopt adds the values of the counters of a previous loop.
func (c *Counters) Adopt(old *Counters) {
	c.Sent.Add(old.Sent.Load())
	c.Refused.Add(old.Refused.Load())
	c.Dropped.Add(old.Dropped.Load())
	c.Failures.Add(old.Failures.Load())
	c.Failing.Store(old.Failing.Load())
}

// Status describes the deliveries to a server.
type Status struct {
	Name                             string
	Sent, Refused, Dropped, Failures uint64
	// Pending is the number of items that wait.
	Pending int
	// Failing tells that the last request failed.
	Failing bool
}

// Status returns the values of the counters.
func (c *Counters) Status(name string, pending int) Status {
	return Status{
		Name: name, Pending: pending, Failing: c.Failing.Load(),
		Sent: c.Sent.Load(), Refused: c.Refused.Load(), Dropped: c.Dropped.Load(), Failures: c.Failures.Load(),
	}
}

// New returns a loop that is not started.
func New(what string, log *slog.Logger, send func(ctx context.Context) (bool, error)) *Loop {
	return &Loop{What: what, Log: log, Send: send, wake: make(chan struct{}, 1)}
}

// Wake tells that the queue is not empty. It never waits.
func (l *Loop) Wake() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Run sends the items until the context is done. Those that remain stay in the
// queue.
func (l *Loop) Run(ctx context.Context) {
	wait := firstRetry
	for ctx.Err() == nil {
		sent, err := l.Send(ctx)
		switch {
		case sent:
			if l.Counters.Failing.Swap(false) {
				l.Log.Info(l.What + " are sent again")
			}
			wait = firstRetry
		case ctx.Err() != nil:
			return
		case err != nil:
			l.Log.Error(l.What+" not sent, they will be sent again", "error", err, "retry_in", wait)
			l.Counters.Failing.Store(true)
			l.Counters.Failures.Add(1)
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
			}
			wait = min(2*wait, lastRetry)
		default:
			l.Counters.Failing.Store(false) // Nothing waits.
			select {
			case <-l.wake:
			case <-ctx.Done():
			}
		}
	}
}

// Flush tries once to send the items that remain, for a limited time. The loop
// must be stopped.
func (l *Loop) Flush() {
	ctx, cancel := context.WithTimeout(context.Background(), stopTimeout)
	defer cancel()
	for ctx.Err() == nil {
		sent, err := l.Send(ctx)
		if err != nil {
			l.Log.Error("the last "+l.What+" are not sent", "error", err)
			return
		}
		if !sent {
			return
		}
	}
}

// Temporary tells whether a request that got this HTTP status may succeed later.
func Temporary(status int) bool {
	return status >= 500 || status == http.StatusTooManyRequests || status == http.StatusRequestTimeout
}
