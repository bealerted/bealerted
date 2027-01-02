// Package dispatch groups the alerts of each route and decides when to notify, like
// Alertmanager.
package dispatch

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/timeinterval"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
)

// minTimeout is the minimum time given to send a notification. It is the group interval
// if this one is longer.
const minTimeout = 10 * time.Second

// cleanInterval is how often the old notifications are forgotten: this reads all of them.
const cleanInterval = time.Minute

// Notification is what a channel has to send about a group.
type Notification struct {
	Receiver string
	// FallbackFor is the receiver of the route if it failed, and Receiver is its fallback.
	FallbackFor string
	Channel     alertmanager.Channel
	// GroupKey identifies the group, even after a reload.
	GroupKey    string
	GroupLabels model.LabelSet
	RouteLabels model.LabelSet
	Reason      Reason
	// Unstable are the alerts that became unstable since the last notification of the channel, and
	// Calm those that no longer are. Their next starts and ends are not notified in the meantime.
	Unstable, Calm []*alert.Alert
	// Alerts has no resolved alert if the channel does not want them. The firing ones
	// have no end.
	Alerts []*alert.Alert
	// Memory is what the channel wants to find in the next notification about the group.
	// It is empty in the first one, and kept if the notification succeeds.
	Memory map[string]string
	// Summary is set if this replaces the notifications of several groups. Alerts then has those that
	// fire, and there is no group.
	Summary *Summary
}

// Sender sends a notification. If it fails, the notification is due again at the next
// group interval.
type Sender func(ctx context.Context, n Notification) error

// Muter tells whether an alert must not be notified now.
type Muter func(a *alert.Alert) bool

// Unstable tells why an alert is unstable, or returns nothing if it is not. An unstable alert is
// notified once, then it is firing for its receivers until it is stable.
type Unstable func(id model.Fingerprint) string

// unstableAnnotation has the explanation in the alerts that are notified.
const unstableAnnotation = "unstable"

// Cluster has the other instances that notify the same alerts.
type Cluster interface {
	// Turn waits until this instance may notify. It fails if the context is done.
	Turn(ctx context.Context) error
	// Changed is called after each notification to tell to the others.
	Changed()
}

// Dispatcher holds the groups of alerts.
type Dispatcher struct {
	mutes Muter
	log   *slog.Logger
	// unstable may be nil.
	unstable Unstable
	// cluster is nil if this instance is alone.
	cluster Cluster

	// mu protects the next fields and the alerts of the groups.
	mu      sync.Mutex
	current *generation
	sent    sentLog
	limits  map[limitID]*limitState
	// changes counts those of sent, and cleaned is when what expired was removed from it.
	changes uint64
	cleaned time.Time
	// waiting has the alerts of a previous run without news yet.
	waiting fingerprints
	// restored has the alerts that a previous run saw firing, without news yet. Over are those whose end
	// another instance of the cluster notified in the meantime: only news can make them fire again.
	restored map[model.Fingerprint]*alert.Alert
	over     fingerprints
	// again are those of waiting whose end is in the files, but that another instance saw firing since, with
	// the time until which they wait for news.
	again  map[model.Fingerprint]time.Time
	closed bool
}

// generation has the groups of a configuration.
type generation struct {
	config    *alertmanager.Config
	send      Sender
	intervals *timeinterval.Intervener
	// keys has the key of each route.
	keys   map[*alertmanager.Route]string
	groups map[groupID]*group
	// held has the channels that wait for a summary.
	held map[limitID]*heldChannel

	ctx     context.Context
	cancel  context.CancelFunc
	running sync.WaitGroup
	// ready is closed when the groups of the previous configurations are stopped, so
	// that a notification is not sent twice at the same time.
	ready chan struct{}
}

type groupID struct {
	route  *alertmanager.Route
	labels model.Fingerprint
}

type group struct {
	id     groupID
	key    string
	labels model.LabelSet
	// alerts are never changed, only replaced.
	alerts map[model.Fingerprint]*alert.Alert
}

// New returns a dispatcher without alerts. Close must be called to stop it.
func New(c *alertmanager.Config, send Sender, mutes Muter, log *slog.Logger) *Dispatcher {
	d := &Dispatcher{mutes: mutes, log: log, sent: sentLog{}, limits: map[limitID]*limitState{}}
	d.warnLimits(c)
	d.current = newGeneration(c, send)
	close(d.current.ready)
	return d
}

// Join shares the notifications with other instances. It must be called before Add.
func (d *Dispatcher) Join(c Cluster) { d.cluster = c }

// Hold sets which alerts are unstable. It must be called before Add.
func (d *Dispatcher) Hold(unstable Unstable) { d.unstable = unstable }

func newGeneration(c *alertmanager.Config, send Sender) *generation {
	g := &generation{
		config:    c,
		send:      send,
		intervals: timeinterval.NewIntervener(c.TimeIntervals),
		keys:      map[*alertmanager.Route]string{},
		groups:    map[groupID]*group{},
		held:      map[limitID]*heldChannel{},
		ready:     make(chan struct{}),
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	var name func(r *alertmanager.Route, prefix string)
	name = func(r *alertmanager.Route, prefix string) {
		g.keys[r] = prefix + r.Matchers.String()
		for _, child := range r.Routes {
			name(child, g.keys[r]+"/")
		}
	}
	name(c.Route, "")
	return g
}

// Add puts alerts, new or changed, in the groups of their routes. The alerts must not be
// changed afterwards.
func (d *Dispatcher) Add(alerts []*alert.Alert) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	for _, a := range alerts {
		delete(d.waiting, a.Fingerprint())
		delete(d.restored, a.Fingerprint())
		delete(d.over, a.Fingerprint())
		delete(d.again, a.Fingerprint())
		d.add(a)
	}
}

// Resume adds the alerts that a previous run saw firing. In a cluster, they may have ended since: the
// notifications of the others tell it, and over is what Over returned to this previous run.
func (d *Dispatcher) Resume(alerts []*alert.Alert, over []string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.restored, d.over = make(map[model.Fingerprint]*alert.Alert, len(alerts)), fingerprints{}
	for _, a := range alerts {
		delete(d.waiting, a.Fingerprint())
		d.restored[a.Fingerprint()] = a
		d.add(a) // Its group may be read as soon as the lock is free.
	}
	for fingerprint := range importFingerprints(over) {
		if d.restored[fingerprint] != nil {
			d.over[fingerprint] = struct{}{}
		}
	}
}

// Over returns the alerts that Snapshot still has, but whose end another instance notified.
func (d *Dispatcher) Over() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.over.export()
}

// Await tells which alerts of a previous run have no news yet. Until Add receives them, they
// are not notified, but the end of their group is not either. It must be called before Add.
func (d *Dispatcher) Await(alerts []*alert.Alert) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.waiting = fingerprints{}
	for _, a := range alerts {
		d.waiting[a.Fingerprint()] = struct{}{}
	}
}

func (d *Dispatcher) add(a *alert.Alert) {
	gen := d.current
	for _, route := range gen.config.Route.Match(a.Labels) {
		labels := route.GroupLabels(a.Labels)
		id := groupID{route, labels.Fingerprint()}
		if g := gen.groups[id]; g != nil {
			g.alerts[a.Fingerprint()] = a
			continue
		}
		g := &group{
			id: id, key: gen.keys[route] + ":" + labels.String(), labels: labels,
			alerts: map[model.Fingerprint]*alert.Alert{a.Fingerprint(): a},
		}
		gen.groups[id] = g
		wait := route.GroupWait
		if a.StartsAt.Add(wait).Before(time.Now()) {
			wait = 0 // The alert is not new, for example after a restart.
		}
		gen.running.Go(func() { d.run(gen, g, wait) })
	}
}

// Update replaces the configuration. The alerts are grouped again, and what was already
// notified is remembered.
func (d *Dispatcher) Update(c *alertmanager.Config, send Sender) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	old := d.current
	old.cancel()
	d.warnLimits(c)
	next := newGeneration(c, send)
	go func() {
		<-old.ready
		old.running.Wait()
		close(next.ready)
	}()
	d.current = next

	// The next summary tells how many alerts started and ended while they waited for it.
	for id, held := range old.held {
		for sent, one := range held.groups {
			for _, fingerprint := range d.ended(sent, one) {
				d.limited(id).missed[fingerprint] = time.Now()
			}
		}
	}
	for _, a := range old.alerts() {
		d.add(a)
	}
	for _, l := range d.limits {
		l.failed = nil // The receiver may be repaired: the next summary tells.
	}
	d.holdMissed()
}

// holdMissed waits for the summaries that still have to count alerts that nobody will know
// otherwise. The lock must be held.
func (d *Dispatcher) holdMissed() {
	for _, receiver := range d.current.config.Receivers {
		for _, channel := range receiver.Channels() {
			id := limitID{receiver.Name, channel.Type, channel.Index}
			if l, limit := d.limits[id], receiver.LimitOf(channel); limit != nil && l != nil && len(l.missed) > 0 && d.current.held[id] == nil {
				d.hold(d.current, id, *limit, channel)
			}
		}
	}
}

// alerts returns the alerts of all the groups, including the resolved ones that are not
// notified yet. The oldest are first: they decide whether their group has to wait.
func (g *generation) alerts() []*alert.Alert {
	all := map[model.Fingerprint]*alert.Alert{}
	for _, group := range g.groups {
		maps.Copy(all, group.alerts) // An alert is the same in all its groups.
	}
	return slices.SortedFunc(maps.Values(all), func(a, b *alert.Alert) int {
		return cmp.Or(a.StartsAt.Compare(b.StartsAt), cmp.Compare(a.Fingerprint(), b.Fingerprint()))
	})
}

// Snapshot returns what a restart must not lose: the alerts, for Add, and what was
// notified about them, for Restore. They are consistent with each other.
func (d *Dispatcher) Snapshot() ([]*alert.Alert, []Sent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.current.alerts(), d.sent.export(time.Now(), 0)
}

// Restore remembers what a previous run notified. It must be called before Add.
func (d *Dispatcher) Restore(sent []Sent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sent = nil
	d.changes++
	d.mergeSent(sent, time.Now(), d.changes)
}

// Since returns the notifications after a number of changes, and the current number.
func (d *Dispatcher) Since(changes uint64) ([]Sent, uint64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if changes == d.changes {
		return []Sent{}, changes
	}
	return d.sent.export(time.Now(), changes), d.changes
}

// Merge remembers what another instance notified. It tells whether something is new.
func (d *Dispatcher) Merge(sent []Sent) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.mergeSent(sent, time.Now(), d.changes+1) {
		return false
	}
	d.changes++
	return true
}

// Changes returns a number that increases with each notification to remember.
func (d *Dispatcher) Changes() uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.changes
}

// Close cancels the notifications that are being sent, and waits for them.
func (d *Dispatcher) Close() {
	d.mu.Lock()
	d.closed = true
	last := d.current
	d.mu.Unlock()
	last.cancel()
	<-last.ready
	last.running.Wait()
}

// run notifies about a group until it is empty, or the configuration changes.
func (d *Dispatcher) run(gen *generation, g *group, wait time.Duration) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-gen.ready:
	case <-gen.ctx.Done():
		return
	}
	for {
		select {
		case <-gen.ctx.Done():
			return
		case <-timer.C:
		}
		if gen.ctx.Err() != nil {
			return
		}
		timer.Reset(g.id.route.GroupInterval)
		if d.flush(gen, g, time.Now()) {
			return
		}
	}
}

// flush sends the notifications due about a group. It tells whether the group is
// removed, as it has no more alerts.
func (d *Dispatcher) flush(gen *generation, g *group, now time.Time) bool {
	seen := d.Changes()
	alerts, resolved, unstable, waiting := d.read(g, now)
	var decided *sentState
	if d.cluster != nil {
		state := sentState{}
		if unmuted := slices.DeleteFunc(slices.Clone(alerts), d.mutes); len(unmuted) > 0 && len(g.id.route.MutedBy(gen.intervals, now)) == 0 {
			state = newSentState(unmuted, unstable, now, 0)
		}
		decided = &state
		if d.due(gen, g, state) {
			if d.cluster.Turn(gen.ctx) != nil {
				return false
			}
			// The alerts may have changed while the other instances were notifying.
			now, seen = time.Now(), d.Changes()
			alerts, resolved, unstable, waiting = d.read(g, now)
		}
	}

	// Like in Alertmanager, alerts resolved while they are muted are forgotten.
	if len(g.id.route.MutedBy(gen.intervals, now)) == 0 && !d.notify(gen, g, alerts, unstable, waiting, now, decided, seen) {
		return false
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	for fingerprint, a := range resolved {
		if g.alerts[fingerprint] == a { // Otherwise it fires again.
			delete(g.alerts, fingerprint)
		}
	}
	if len(g.alerts) > 0 {
		return false
	}
	delete(gen.groups, g.id)
	return true
}

// due tells whether a channel has something to notify.
func (d *Dispatcher) due(gen *generation, g *group, state sentState) bool {
	route := g.id.route
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, receiver := range gen.config.Fallbacks(route.Receiver) {
		if slices.ContainsFunc(receiver.Channels(), func(channel alertmanager.Channel) bool {
			reason := d.sent.reason(sentID{g.key, receiver.Name, channel.Type, channel.Index}, state, channel.SendResolved, route.RepeatInterval)
			return reason == AllResolved || i == 0 && reason != ""
		}) {
			return true
		}
	}
	return false
}

// read returns the alerts of a group as they are now, those that are resolved, and those that are
// unstable: they are firing, whatever their real state is. The last ones are those that waited for news at the same
// time: some may come just after.
func (d *Dispatcher) read(g *group, now time.Time) ([]*alert.Alert, map[model.Fingerprint]*alert.Alert, fingerprints, fingerprints) {
	resolved, unstable := map[model.Fingerprint]*alert.Alert{}, fingerprints{}
	d.mu.Lock()
	known := maps.Clone(g.alerts)
	for fingerprint := range d.over {
		if a := known[fingerprint]; a != nil && a.ResolvedAt(now) {
			resolved[fingerprint] = a
		}
		delete(known, fingerprint)
	}
	for fingerprint, until := range d.again {
		if now.Before(until) {
			delete(known, fingerprint)
			continue
		}
		delete(d.again, fingerprint)
		delete(d.waiting, fingerprint)
	}
	waiting := maps.Clone(d.waiting)
	d.mu.Unlock()

	var alerts []*alert.Alert
	for fingerprint, a := range known {
		// The state must not change while the notification is sent.
		fixed := *a
		why := ""
		if d.unstable != nil {
			why = d.unstable(fingerprint)
		}
		switch {
		case why != "":
			unstable[fingerprint] = struct{}{}
			fixed.EndsAt = time.Time{}
			fixed.Annotations = model.LabelSet{unstableAnnotation: model.LabelValue(why)}.Merge(a.Annotations)
		case a.ResolvedAt(now):
			resolved[fingerprint] = a
		default:
			fixed.EndsAt = time.Time{}
		}
		alerts = append(alerts, &fixed)
	}
	sort.Sort(alert.AlertSlice(alerts))
	return alerts, resolved, unstable, waiting
}

// errLater means that a notification is left to the next group interval.
var errLater = errors.New("not decided yet")

// notify sends the notification of each channel, if it is due. It tells whether all of
// them succeed.
//
// In a cluster, decided is the state before the turn of this instance. A notification is
// only due if this state is not notified yet. Otherwise it is for a change that came
// during the turn, which another instance may be notifying now. Seen is the number of changes when
// the alerts were read.
func (d *Dispatcher) notify(gen *generation, g *group, all []*alert.Alert, unstable, waiting fingerprints, now time.Time, decided *sentState, seen uint64) bool {
	alerts := slices.DeleteFunc(slices.Clone(all), d.mutes)
	if len(alerts) == 0 {
		return true // What was notified is remembered, for the end of the silence.
	}
	route := g.id.route
	ctx, cancel := context.WithTimeout(gen.ctx, max(route.GroupInterval, minTimeout))
	defer cancel()
	chain := gen.config.Fallbacks(route.Receiver)
	deadline, _ := ctx.Deadline()
	r := &round{
		Dispatcher: d, gen: gen, group: g, alerts: alerts, decided: decided, seen: seen, waited: waiting,
		firing: slices.DeleteFunc(slices.Clone(alerts), func(a *alert.Alert) bool { return !a.EndsAt.IsZero() }),
		// The next look at the group must find it, even after a failure.
		state:    newSentState(alerts, unstable, now, lifetime(route)),
		labels:   sync.OnceValue(func() model.LabelSet { return d.routeLabels(gen, g, all) }),
		patience: min(fallbackDelay, time.Until(deadline)/time.Duration(len(chain))),
	}
	return r.notify(ctx, chain, true)
}

// lifetime is how long a notification is remembered.
func lifetime(r *alertmanager.Route) time.Duration { return 2 * (r.RepeatInterval + r.GroupInterval) }

// routeLabels expands the templates of the labels of the route. Those that fail are left
// out.
func (d *Dispatcher) routeLabels(gen *generation, g *group, alerts []*alert.Alert) model.LabelSet {
	set := model.LabelSet{}
	route := g.id.route
	if len(route.Labels) == 0 {
		return set
	}
	texts := make(model.LabelSet, len(route.Labels))
	for name, text := range route.Labels {
		texts[model.LabelName(name)] = model.LabelValue(text)
	}
	template := gen.config.Template
	render := template.RouteLabelRenderer(template.Data(route.Receiver, g.labels, texts, "unknown", alerts...))
	for name := range texts {
		value, err := render(string(name))
		if err != nil {
			d.log.Error("invalid label of a route", "label", name, "group", g.key, "error", err)
			continue
		}
		set[name] = model.LabelValue(value)
	}
	return set
}

// Group is the state of a group of alerts.
type Group struct {
	Receiver    string
	Labels      model.LabelSet
	RouteLabels model.LabelSet
	// MutedBy has the time intervals that mute the group.
	MutedBy []string
	// Alerts are those that are not resolved. They must not be changed.
	Alerts []*alert.Alert
}

// Groups returns the groups whose receiver and alerts are accepted, in the order of
// Alertmanager.
func (d *Dispatcher) Groups(receiver func(name string) bool, accept func(a *alert.Alert) bool) []Group {
	now := time.Now()
	type item struct {
		group  *group
		alerts []*alert.Alert
	}
	var items []item
	d.mu.Lock()
	gen := d.current
	for _, g := range gen.groups {
		if receiver(g.id.route.Receiver) {
			alerts := make([]*alert.Alert, 0, len(g.alerts))
			for _, a := range g.alerts {
				alerts = append(alerts, a)
			}
			items = append(items, item{g, alerts})
		}
	}
	d.mu.Unlock()

	var groups []Group
	for _, item := range items {
		route := item.group.id.route
		all, selected := item.alerts, item.alerts
		// Only route label templates need the unfiltered group.
		if len(route.Labels) != 0 {
			selected = slices.Clone(all)
		}
		selected = slices.DeleteFunc(selected, func(a *alert.Alert) bool { return a.ResolvedAt(now) || !accept(a) })
		if len(selected) == 0 {
			continue
		}
		sort.Sort(alert.AlertSlice(selected))
		if len(selected) == len(all) {
			all = selected
		} else if len(route.Labels) != 0 {
			sort.Sort(alert.AlertSlice(all))
		}
		groups = append(groups, Group{
			Receiver: route.Receiver, Labels: item.group.labels, RouteLabels: d.routeLabels(gen, item.group, all),
			MutedBy: route.MutedBy(gen.intervals, now), Alerts: selected,
		})
	}
	slices.SortFunc(groups, func(a, b Group) int {
		switch {
		case a.Labels.Equal(b.Labels):
			return cmp.Compare(a.Receiver, b.Receiver)
		case a.Labels.Before(b.Labels):
			return -1
		}
		return 1
	})
	return groups
}

// Count returns the number of groups.
func (d *Dispatcher) Count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.current.groups)
}
