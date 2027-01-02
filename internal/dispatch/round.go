package dispatch

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

// fallbackDelay is how long a channel may fail for reasons that may not last before the fallback
// receiver is used. The channel goes on trying: at worst, both receivers have the notification.
const fallbackDelay = time.Minute

// round is a look at a group, to notify the receiver of its route and, if it fails, the fallbacks.
type round struct {
	*Dispatcher
	gen   *generation
	group *group
	// alerts are those that are not muted, and firing those that are not over.
	alerts, firing []*alert.Alert
	state          sentState
	decided        *sentState
	seen           uint64
	// waited are the alerts that had no news yet when the others were read.
	waited fingerprints
	labels func() model.LabelSet
	// patience is how long to wait for a receiver before its fallback is used.
	patience time.Duration
}

// notify sends what is due to the first receiver, and to the next one if it fails. It tells
// whether nothing is left to do.
//
// A receiver that is not needed, as the previous one works, is only told about the end of the
// alerts that it knows: otherwise, an incident that it opened would stay open.
func (r *round) notify(ctx context.Context, chain []alertmanager.Receiver, needed bool) bool {
	channels := chain[0].Channels()
	var (
		wg     sync.WaitGroup
		errs   = make([]error, len(channels))
		failed = make(chan struct{}, len(channels))
		next   = true
	)
	for i, channel := range channels {
		wg.Go(func() {
			if errs[i] = r.send(ctx, chain[0], channel, needed); errs[i] != nil && errs[i] != errLater {
				failed <- struct{}{}
			}
		})
	}
	if len(chain) > 1 {
		done := make(chan struct{})
		go func() {
			wg.Wait()
			close(done)
		}()
		next = r.notify(ctx, chain[1:], needed && r.fails(chain, failed, done))
	}
	wg.Wait()
	return next && !slices.ContainsFunc(errs, func(err error) bool { return err != nil })
}

// fails waits for the first receiver, and tells whether its fallback is needed.
func (r *round) fails(chain []alertmanager.Receiver, failed, done <-chan struct{}) bool {
	timer := time.NewTimer(r.patience)
	defer timer.Stop()
	select {
	case <-failed:
	case <-timer.C:
	case <-done:
		if len(failed) == 0 {
			return false
		}
	}
	return r.gen.ctx.Err() == nil // Otherwise it is stopped by a reload.
}

// send sends the notification of a channel, if it is due.
//
// In a cluster, a notification is only due if the state before the turn of this instance is not
// notified yet. Otherwise it is for a change that came during the turn, which another instance may
// be notifying now. It is the same if another instance notified it after the alerts were read, or if an
// alert that fired then is over: what another channel was told counts for all of them.
func (r *round) send(ctx context.Context, to alertmanager.Receiver, channel alertmanager.Channel, needed bool) error {
	route, receiver := r.group.id.route, to.Name
	id := sentID{r.group.key, receiver, channel.Type, channel.Index}
	r.mu.Lock()
	state, known := r.sent.await(id, r.state, r.waited)
	if !known {
		r.mu.Unlock()
		return errLater
	}
	decided, alerts := r.decided, r.alerts
	if !needed {
		last := r.sent[id].firing
		state = state.only(last)
		if decided != nil {
			limited := decided.only(last)
			decided = &limited
		}
		alerts = slices.DeleteFunc(slices.Clone(alerts), func(a *alert.Alert) bool {
			_, exists := last[a.Fingerprint()]
			return !exists
		})
	}
	reason := r.sent.reason(id, state, channel.SendResolved, route.RepeatInterval)
	if !needed && reason != AllResolved {
		r.gen.release(id)
		kept := r.keep(id, route)
		r.mu.Unlock()
		if kept {
			r.changed()
		}
		return nil
	}
	waits := reason != "" && decided != nil &&
		(r.sent[id].version > r.seen || r.endedElsewhere(r.state) || r.sent.reason(id, *decided, channel.SendResolved, route.RepeatInterval) == "")
	memory := map[string]string{}
	var before fingerprints
	if reason != FirstNotification {
		before = r.sent[id].unstable
		maps.Copy(memory, r.sent[id].memory)
	}
	// A channel that does not want the end of the alerts still forgets them.
	silent := reason == AllResolved && !channel.SendResolved
	if reason == "" || silent {
		r.settle(r.gen, id, state)
	}
	limit := to.LimitOf(channel)
	limited := limit != nil && !silent
	var later error
	if reason != "" && !waits && limited {
		later = r.reserve(id, *limit, state, channel, needed)
	}
	r.mu.Unlock()
	switch {
	case waits:
		return errLater
	case reason == "":
		return nil
	case later != nil:
		return later
	}
	n := Notification{
		Receiver: receiver, Channel: channel, GroupKey: r.group.key, GroupLabels: r.group.labels,
		RouteLabels: r.labels(), Reason: reason, Alerts: alerts, Memory: memory,
	}
	if receiver != route.Receiver {
		n.FallbackFor = route.Receiver
	}
	if !channel.SendResolved {
		n.Alerts = r.firing
	}
	for _, a := range n.Alerts {
		_, was := before[a.Fingerprint()]
		switch _, is := state.unstable[a.Fingerprint()]; {
		case is && !was:
			n.Unstable = append(n.Unstable, a)
		case was && !is:
			n.Calm = append(n.Calm, a)
		}
	}
	if len(n.Alerts) > 0 {
		if err := r.gen.send(ctx, n); err != nil {
			if limited {
				r.mu.Lock()
				r.limited(id.limit()).sending--
				r.mu.Unlock()
			}
			level := slog.LevelError
			if r.gen.ctx.Err() != nil {
				level = slog.LevelDebug // It is stopped by a reload.
			}
			r.log.Log(ctx, level, "notification failed", "receiver", receiver, "channel", channel.String(), "group", r.group.key, "error", err)
			return err
		}
	}
	r.mu.Lock()
	r.record(id, state, memory)
	if limited {
		l := r.limited(id.limit())
		l.sending--
		l.add(time.Now())
		l.failed = nil
		r.limitChanged(l, *limit)
	}
	r.mu.Unlock()
	r.changed()
	return nil
}

// record remembers a notification. The lock must be held.
func (d *Dispatcher) record(id sentID, state sentState, memory map[string]string) {
	d.changes++
	if now := time.Now(); now.Sub(d.cleaned).Abs() >= cleanInterval {
		d.sent.clean(now)
		d.cleaned = now
	}
	d.sent.record(id, state, memory, d.changes)
}

func (d *Dispatcher) changed() {
	if d.cluster != nil {
		d.cluster.Changed()
	}
}

// keep remembers for longer what a fallback that is no longer needed was notified of, to tell it
// the end of the alerts. The lock must be held.
func (r *round) keep(id sentID, route *alertmanager.Route) bool {
	last, exists := r.sent[id]
	if !exists || len(last.firing) == 0 || !r.state.at.Before(last.expires) || last.expires.Sub(r.state.at) > lifetime(route)/2 {
		return false
	}
	last.expires = r.state.at.Add(lifetime(route))
	r.record(id, last, last.memory)
	return true
}
