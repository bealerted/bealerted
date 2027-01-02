package dispatch

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

// firstSummary is how long the first summary gathers alerts: in an outage, they come together. It
// is also the time before another attempt.
const firstSummary = time.Minute

// Summary replaces the notifications of several groups, once a channel reached its limit.
type Summary struct {
	Limit alertmanager.Limit
	// Messages is how many notifications it replaces.
	Messages int
	// Resolved counts the alerts that the channel knows and that are over, and Missed those that
	// started and ended without being notified. Those that fire are in the notification.
	Resolved, Missed int
}

// limitID identifies a channel.
type limitID struct {
	receiver, channel string
	index             int
}

func (id sentID) limit() limitID { return limitID{id.receiver, id.channel, id.index} }

// limitState is what a channel with a limit sent.
type limitState struct {
	// sent has the times of the notifications in the period of the limit, the oldest first.
	sent         []time.Time
	summarizedAt time.Time
	within       time.Duration
	expires      time.Time
	version      uint64

	// The next fields are not shared.

	// sending counts the notifications whose result is not known yet.
	sending int
	// busy tells that a summary is being sent, and failed why the last one was not.
	busy   bool
	failed error
	// missed has the alerts that started and ended since the last summary, with the time when this
	// was seen.
	missed map[model.Fingerprint]time.Time
}

// add counts a notification. Each one has its own time, which identifies it in a cluster.
func (l *limitState) add(at time.Time) {
	if n := len(l.sent); n > 0 && !at.After(l.sent[n-1]) {
		at = l.sent[n-1].Add(time.Nanosecond)
	}
	l.sent = append(l.sent, at)
}

// forget removes the notifications that no longer count.
func (l *limitState) forget(now time.Time) {
	l.sent = slices.DeleteFunc(l.sent, func(at time.Time) bool { return now.Sub(at) >= l.within })
}

// heldChannel has the groups of a channel that wait for a summary. A goroutine sends it.
type heldChannel struct {
	groups map[sentID]*heldGroup
	// from is the earliest time of the next summary, if the previous one allows it.
	from time.Time
}

type heldGroup struct {
	group  *group
	needed bool
	// seen has the alerts that fired, and that the channel does not know.
	seen fingerprints
}

func (h *heldChannel) next(l *limitState, limit alertmanager.Limit) time.Time {
	if after := l.summarizedAt.Add(limit.Summary); after.After(h.from) {
		return after
	}
	return h.from
}

// limited returns the state of a channel. The lock must be held.
func (d *Dispatcher) limited(id limitID) *limitState {
	l := d.limits[id]
	if l == nil {
		l = &limitState{missed: map[model.Fingerprint]time.Time{}}
		d.limits[id] = l
	}
	return l
}

// reserve counts a notification that is due, or keeps its group for a summary if the limit is
// reached. This returns errLater, or the error of the last summary, for the fallback receiver. The
// lock must be held.
func (r *round) reserve(id sentID, limit alertmanager.Limit, state sentState, channel alertmanager.Channel, needed bool) error {
	now, l := time.Now(), r.limited(id.limit())
	l.within = limit.Within
	l.forget(now)
	if l.busy { // The summary may already tell it. If the last one failed, the fallback must not wait.
		return cmp.Or(l.failed, errLater)
	}
	if len(l.sent)+l.sending < limit.Messages {
		l.sending++
		r.gen.release(id)
		return nil
	}
	h := r.gen.held[id.limit()]
	if h == nil {
		h = r.hold(r.gen, id.limit(), limit, channel)
		r.log.Warn("the limit of messages is reached: a summary replaces the next ones", "receiver", id.receiver, "channel", channel.String(),
			"messages", limit.Messages, "within", limit.Within, "summary_at", h.next(l, limit))
	}
	g := h.groups[id]
	if g == nil {
		g = &heldGroup{seen: fingerprints{}}
		h.groups[id] = g
	}
	g.group, g.needed = r.group, needed
	for fingerprint := range state.firing {
		if _, known := r.sent[id].firing[fingerprint]; !known {
			g.seen[fingerprint] = struct{}{}
		}
	}
	if l.failed != nil {
		return l.failed
	}
	return errLater
}

// hold starts to wait for a summary. The lock must be held.
func (d *Dispatcher) hold(gen *generation, id limitID, limit alertmanager.Limit, channel alertmanager.Channel) *heldChannel {
	h := &heldChannel{groups: map[sentID]*heldGroup{}, from: time.Now().Add(min(firstSummary, limit.Summary))}
	gen.held[id] = h
	gen.running.Go(func() { d.summarize(gen, id, h, limit, channel) })
	return h
}

// release forgets that a group waits for a summary. The lock must be held.
func (g *generation) release(id sentID) *heldGroup {
	h := g.held[id.limit()]
	if h == nil {
		return nil
	}
	held := h.groups[id]
	delete(h.groups, id)
	return held
}

// told tells whether the last summary, maybe of another instance, already counted an alert that is over.
func (l *limitState) told(a *alert.Alert) bool { return a != nil && !a.EndsAt.After(l.summarizedAt) }

// settle releases a group without anything to notify any more. The next summary counts its alerts
// that the channel will never know. The lock must be held.
func (d *Dispatcher) settle(gen *generation, id sentID, state sentState) {
	g := gen.release(id)
	if g == nil {
		return
	}
	l := d.limited(id.limit())
	for fingerprint := range g.seen {
		_, over := state.resolved[fingerprint]
		if _, known := d.sent[id].firing[fingerprint]; over && !known && !l.told(g.group.alerts[fingerprint]) {
			l.missed[fingerprint] = time.Now()
		}
	}
}

// ended returns the alerts of a waiting group that started and ended without being notified, nor
// counted in a summary. The lock must be held.
func (d *Dispatcher) ended(id sentID, held *heldGroup) []model.Fingerprint {
	var list []model.Fingerprint
	l := d.limited(id.limit())
	for fingerprint := range held.seen {
		a := held.group.alerts[fingerprint]
		if _, known := d.sent[id].firing[fingerprint]; a != nil && a.Resolved() && !known && !l.told(a) {
			list = append(list, fingerprint)
		}
	}
	return list
}

// Missed is an alert that started and ended without being notified: the next summary of a channel
// counts it. The other instances of a cluster have their own, and do not need it.
type Missed struct {
	Receiver string    `json:"receiver"`
	Channel  string    `json:"channel"`
	Index    int       `json:"index"`
	Alert    string    `json:"alert"`
	At       time.Time `json:"at"`
}

// Missed returns the alerts that the next summaries will count, for a restart.
func (d *Dispatcher) Missed() []Missed {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now().Round(0)
	var list []Missed
	for id, l := range d.limits {
		all := maps.Clone(l.missed)
		if h := d.current.held[id]; h != nil {
			for sent, held := range h.groups {
				for _, fingerprint := range d.ended(sent, held) {
					all[fingerprint] = now
				}
			}
		}
		for fingerprint, at := range all {
			list = append(list, Missed{id.receiver, id.channel, id.index, fingerprint.String(), at.Round(0)})
		}
	}
	return list
}

// RestoreMissed gives back what Missed returned to a previous run. It must be called after MergeLimits.
func (d *Dispatcher) RestoreMissed(list []Missed) {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	for _, one := range list {
		l := d.limits[limitID{one.Receiver, one.Channel, one.Index}]
		fingerprint, err := model.ParseFingerprint(one.Alert)
		if l == nil || err != nil || !one.At.After(l.summarizedAt) {
			continue // Its summary would come too late, or was sent.
		}
		if one.At.After(now) { // The clock was in advance.
			one.At = now
		}
		l.missed[fingerprint] = one.At
	}
	d.holdMissed()
}

// summarize sends summaries until no group waits for one, or the configuration changes.
func (d *Dispatcher) summarize(gen *generation, id limitID, h *heldChannel, limit alertmanager.Limit, channel alertmanager.Channel) {
	select {
	case <-gen.ready:
	case <-gen.ctx.Done():
		return
	}
	for {
		d.mu.Lock()
		l := d.limited(id)
		if len(h.groups) == 0 && len(l.missed) == 0 {
			delete(gen.held, id)
			l.failed = nil
			d.mu.Unlock()
			return
		}
		next := h.next(l, limit)
		d.mu.Unlock()

		timer := time.NewTimer(time.Until(next))
		select {
		case <-gen.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if d.cluster != nil && d.hasSummary(gen, id, h, channel) {
			if d.cluster.Turn(gen.ctx) != nil {
				return
			}
			d.mu.Lock()
			told := h.next(l, limit).After(time.Now())
			d.mu.Unlock()
			if told {
				continue // By another instance.
			}
		}
		d.sendSummary(gen, id, h, limit, channel)
		if gen.ctx.Err() != nil {
			return
		}
	}
}

// dueGroup is a group whose notification is replaced by a summary.
type dueGroup struct {
	id     sentID
	route  *alertmanager.Route
	state  sentState
	memory map[string]string
	firing []*alert.Alert
	// resolved counts the alerts that the channel knows, and missed has those that it does not.
	resolved int
	missed   []model.Fingerprint
}

func (d *Dispatcher) hasSummary(gen *generation, id limitID, h *heldChannel, channel alertmanager.Channel) bool {
	due := d.gather(gen, h, channel)
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(due) > 0 || len(d.limited(id).missed) > 0
}

// gather returns the groups that still have something to notify, as they are now. The others no
// longer wait.
func (d *Dispatcher) gather(gen *generation, h *heldChannel, channel alertmanager.Channel) []dueGroup {
	for {
		seen := d.Changes()
		list := d.gatherOnce(gen, h, channel)
		if !d.stale(list, seen) {
			return list
		}
	}
}

// stale tells whether the cluster told something about these groups after they were read: some alerts may be
// over.
func (d *Dispatcher) stale(list []dueGroup, seen uint64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.ContainsFunc(list, func(due dueGroup) bool {
		return d.sent[due.id].version > seen || d.endedElsewhere(due.state)
	})
}

func (d *Dispatcher) gatherOnce(gen *generation, h *heldChannel, channel alertmanager.Channel) []dueGroup {
	// They may change while the alerts are read: seen is only used with the lock.
	held := map[sentID]heldGroup{}
	d.mu.Lock()
	for id, one := range h.groups {
		held[id] = *one
	}
	d.mu.Unlock()
	now := time.Now()
	var list []dueGroup
	for _, id := range slices.SortedFunc(maps.Keys(held), func(a, b sentID) int { return cmp.Compare(a.group, b.group) }) {
		one := held[id]
		route := one.group.id.route
		alerts, _, unstable, waiting := d.read(one.group, now)
		alerts = slices.DeleteFunc(alerts, d.mutes)
		muted := len(alerts) == 0 || len(route.MutedBy(gen.intervals, now)) > 0

		d.mu.Lock()
		if h.groups[id] == nil {
			d.mu.Unlock()
			continue
		}
		if muted {
			gen.release(id) // It is looked at again later, as usual.
			d.mu.Unlock()
			continue
		}
		state, known := d.sent.await(id, newSentState(alerts, unstable, now, lifetime(route)), waiting)
		all := state
		if !one.needed {
			state = state.only(d.sent[id].firing)
			alerts = slices.DeleteFunc(alerts, func(a *alert.Alert) bool {
				_, exists := d.sent[id].firing[a.Fingerprint()]
				return !exists
			})
		}
		reason := d.sent.reason(id, state, channel.SendResolved, route.RepeatInterval)
		switch {
		case !known:
		case reason == "", !one.needed && reason != AllResolved, reason == AllResolved && !channel.SendResolved:
			d.settle(gen, id, all)
		default:
			due := dueGroup{id: id, route: route, state: state, memory: map[string]string{}}
			for _, a := range alerts {
				if a.EndsAt.IsZero() {
					due.firing = append(due.firing, a)
				}
			}
			last := d.sent[id]
			for fingerprint := range state.resolved {
				_, was := last.firing[fingerprint]
				if _, seen := one.seen[fingerprint]; seen && !was && !d.limited(id.limit()).told(one.group.alerts[fingerprint]) {
					due.missed = append(due.missed, fingerprint)
				} else if was && channel.SendResolved {
					due.resolved++
				}
			}
			if reason != FirstNotification {
				maps.Copy(due.memory, last.memory)
			}
			list = append(list, due)
		}
		d.mu.Unlock()
	}
	return list
}

// sendSummary sends a summary, if there is something to tell.
func (d *Dispatcher) sendSummary(gen *generation, id limitID, h *heldChannel, limit alertmanager.Limit, channel alertmanager.Channel) {
	now := time.Now()
	list := d.gather(gen, h, channel)
	firing, missed, fallbackFor := map[model.Fingerprint]*alert.Alert{}, fingerprints{}, map[string]bool{}
	summary := &Summary{Limit: limit, Messages: len(list)}
	for _, due := range list {
		for _, a := range due.firing {
			firing[a.Fingerprint()] = a
		}
		for _, fingerprint := range due.missed {
			missed[fingerprint] = struct{}{}
		}
		summary.Resolved += due.resolved
		if receiver := due.route.Receiver; receiver != id.receiver {
			fallbackFor[receiver] = true
		}
	}

	d.mu.Lock()
	l := d.limited(id)
	h.from = now.Add(min(firstSummary, limit.Summary)) // For another attempt.
	for fingerprint := range l.missed {
		if firing[fingerprint] == nil {
			missed[fingerprint] = struct{}{}
		}
	}
	summary.Missed = len(missed)
	if len(list) == 0 && len(missed) == 0 {
		clear(l.missed)
		d.mu.Unlock()
		return
	}
	l.busy = true
	d.mu.Unlock()

	alerts := slices.Collect(maps.Values(firing))
	sort.Sort(alert.AlertSlice(alerts))
	ctx, cancel := context.WithTimeout(gen.ctx, firstSummary)
	defer cancel()
	err := gen.send(ctx, Notification{
		Receiver: id.receiver, Channel: channel, FallbackFor: strings.Join(slices.Sorted(maps.Keys(fallbackFor)), ", "),
		GroupKey: "limit/" + id.receiver + "/" + channel.String(), GroupLabels: model.LabelSet{}, RouteLabels: model.LabelSet{},
		Reason: LimitReached, Alerts: alerts, Memory: map[string]string{}, Summary: summary,
	})

	d.mu.Lock()
	l.busy = false
	if err != nil {
		if gen.ctx.Err() == nil {
			l.failed = err
			d.log.Error("the summary failed: the messages that it replaces still wait", "receiver", id.receiver, "channel", channel.String(), "messages", len(list), "error", err)
		}
		d.mu.Unlock()
		return
	}
	for _, due := range list {
		gen.release(due.id)
		d.record(due.id, due.state, due.memory)
	}
	for fingerprint, at := range l.missed {
		if !at.After(now) {
			delete(l.missed, fingerprint)
		}
	}
	l.failed, l.summarizedAt = nil, now
	d.limitChanged(l, limit)
	d.mu.Unlock()
	d.changed()
}

// limitChanged numbers a change of what a channel sent. The lock must be held.
func (d *Dispatcher) limitChanged(l *limitState, limit alertmanager.Limit) {
	d.changes++
	l.version, l.within, l.expires = d.changes, limit.Within, time.Now().Add(max(limit.Within, limit.Summary))
}

// SentLimit is what a channel with a limit sent, in a form that can be stored.
type SentLimit struct {
	Receiver string `json:"receiver"`
	Channel  string `json:"channel"`
	Index    int    `json:"index"`
	// Sent has the times of the notifications in the period of the limit.
	Sent         []time.Time   `json:"sent"`
	SummarizedAt time.Time     `json:"summarizedAt,omitzero"`
	Within       time.Duration `json:"within"`
	ExpiresAt    time.Time     `json:"expiresAt"`
}

// LimitsSince returns what changed after a number of changes, and the current number.
func (d *Dispatcher) LimitsSince(changes uint64) ([]SentLimit, uint64) {
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if changes == d.changes {
		return nil, changes
	}
	var list []SentLimit
	for id, l := range d.limits {
		if l.version <= changes || !now.Before(l.expires) {
			continue
		}
		l.forget(now)
		one := SentLimit{id.receiver, id.channel, id.index, []time.Time{}, l.summarizedAt.Round(0), l.within, l.expires.Round(0)}
		for _, at := range l.sent {
			one.Sent = append(one.Sent, at.Round(0))
		}
		list = append(list, one)
	}
	return list, d.changes
}

// MergeLimits adds what another instance or a previous run sent. It tells whether something is new.
func (d *Dispatcher) MergeLimits(list []SentLimit) bool {
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	merged := false
	for _, one := range list {
		if !now.Before(one.ExpiresAt) {
			continue
		}
		l, changed := d.limited(limitID{one.Receiver, one.Channel, one.Index}), false
		l.within = max(l.within, one.Within)
		l.forget(now)
		// A clock may be a little in advance. A date that is far in the future, of a clock that was
		// wrong, would hold all the notifications until then.
		for _, at := range one.Sent {
			if now.Sub(at) < l.within && at.Sub(now) < firstSummary && !slices.ContainsFunc(l.sent, at.Equal) {
				l.sent, changed = append(l.sent, at), true
			}
		}
		slices.SortFunc(l.sent, time.Time.Compare)
		if one.SummarizedAt.After(l.summarizedAt) && one.SummarizedAt.Sub(now) < firstSummary {
			l.summarizedAt, changed = one.SummarizedAt, true
			maps.DeleteFunc(l.missed, func(_ model.Fingerprint, at time.Time) bool { return !at.After(one.SummarizedAt) })
		}
		if changed {
			if !merged {
				d.changes++
			}
			merged, l.version = true, d.changes
			if one.ExpiresAt.After(l.expires) {
				l.expires = one.ExpiresAt
			}
		}
	}
	return merged
}

// LimitStatus is the state of a channel with a limit.
type LimitStatus struct {
	Receiver, Channel string
	Limit             alertmanager.Limit
	// Sent counts the notifications in the period of the limit.
	Sent int
	// Waiting counts those that a summary will replace, at SummaryAt or later.
	Waiting   int
	SummaryAt time.Time
}

// Reached tells whether the next notification would wait.
func (s LimitStatus) Reached() bool { return s.Sent >= s.Limit.Messages || s.Waiting > 0 }

// warnLimits tells which channels ignore the limit of their receiver.
func (d *Dispatcher) warnLimits(c *alertmanager.Config) {
	for _, receiver := range c.Receivers {
		for _, channel := range receiver.Channels() {
			if receiver.Limit != nil && receiver.LimitOf(channel) == nil {
				d.log.Warn("this channel has no limit of messages: its destination is a template, so a summary could not reach the right people. Use one receiver for each destination", "receiver", receiver.Name, "channel", channel.String())
			}
		}
	}
}

// Limits returns the state of the channels that have a limit.
func (d *Dispatcher) Limits() []LimitStatus {
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	var list []LimitStatus
	for _, receiver := range d.current.config.Receivers {
		for _, channel := range receiver.Channels() {
			if receiver.LimitOf(channel) == nil {
				continue
			}
			one := LimitStatus{Receiver: receiver.Name, Channel: channel.String(), Limit: *receiver.Limit}
			id := limitID{receiver.Name, channel.Type, channel.Index}
			if l := d.limits[id]; l != nil {
				for _, at := range l.sent {
					if now.Sub(at) < receiver.Limit.Within {
						one.Sent++
					}
				}
				if h := d.current.held[id]; h != nil {
					one.Waiting, one.SummaryAt = len(h.groups), h.next(l, *receiver.Limit)
				}
			}
			list = append(list, one)
		}
	}
	return list
}
