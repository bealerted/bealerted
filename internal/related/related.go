// Package related groups the alerts that fire together with what they have in common: a server, a
// label, an inhibition rule or the past. It always says why, and only helps to read the alerts: it
// changes neither them nor their notifications.
package related

import (
	"cmp"
	"container/heap"
	"fmt"
	"maps"
	"math"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"
)

const (
	// Together is how long there is at most between the starts of two alerts that start together.
	Together = 15 * time.Minute

	// enoughPast is how many different alerts of the past tell whether a label is common.
	enoughPast = 20
	// leastServer and leastLabel are the numbers of alerts that make a group.
	leastServer, leastLabel = 2, 3
	// surprise is how unlikely it is that alerts share a label by chance: about 1 in 8000, as an
	// alert has many labels.
	surprise = 9
	// serverShare is the share of the alerts that a server has, if it is not known to be lower.
	serverShare = 0.2
	// everywhere is the share above which even a server says nothing.
	everywhere = 0.9
	// sameTime is the difference that the evaluation of the rules makes.
	sameTime = time.Minute
	// often is how many times two alerts started together to be related by it.
	often = 3
	// neighbours is how many alerts are compared to the past of another one.
	neighbours = 500
)

// servers are the labels that name a machine, whatever the exporter.
var servers = map[model.LabelName]bool{
	"instance": true, "exported_instance": true, "host": true, "hostname": true, "node": true, "nodename": true, "server": true, "machine": true, "vm": true,
}

// ignored are the labels that say what an alert is, and not what it is about.
var ignored = map[model.LabelName]bool{
	model.AlertNameLabel: true, "alertgroup": true, "severity": true, "level": true, "priority": true,
}

// Alert is an alert that fires.
type Alert struct {
	Labels      model.LabelSet `json:"labels"`
	Annotations model.LabelSet `json:"annotations"`
	StartsAt    time.Time      `json:"startsAt"`
	// Began is when its problem started: before StartsAt if its rule has a "for".
	Began time.Time `json:"-"`
	// InhibitedBy is an alert that mutes this one, if any.
	InhibitedBy model.LabelSet `json:"-"`
	// Why tells how this alert is related to its group.
	Why string `json:"why,omitempty"`
	// id identifies the labels. It takes time to compute.
	id model.Fingerprint
}

// Kind is what relates alerts.
type Kind string

// The kinds of groups.
const (
	// Server is a machine that all the alerts name, by one label or another.
	Server Kind = "server"
	// Label is a label that too many alerts of the same time have, compared to the past.
	Label Kind = "label"
	// Inhibition is an inhibition rule of the configuration.
	Inhibition Kind = "inhibition"
	// Past is what happened before.
	Past Kind = "past"
)

// Group is a set of alerts that are probably the same problem.
type Group struct {
	Kind Kind `json:"kind"`
	// Title is short, such as "db-1" or "datacenter: paris".
	Title string `json:"title"`
	// Reason is the sentence that explains it.
	Reason string `json:"reason"`
	// First is the place in Alerts of the one to look at first, with FirstReason. It is null if nothing
	// tells it.
	First       *int   `json:"first"`
	FirstReason string `json:"firstReason,omitempty"`
	// Alerts are in the order of their problems.
	Alerts []Alert `json:"alerts"`
}

// Report has all the alerts, each one once.
type Report struct {
	Groups []Group `json:"groups"`
	// Alone has those that nothing relates to another one.
	Alone []Alert `json:"alone"`
}

// key is what several alerts can have in common.
type key struct {
	name  model.LabelName // Empty for a server.
	value string
}

// serverName removes the port of an address.
func serverName(value model.LabelValue) string {
	text := strings.ToLower(string(value))
	if !strings.Contains(text, ":") {
		return text // Most values: an error of SplitHostPort takes time.
	}
	if host, port, err := net.SplitHostPort(text); err == nil && host != "" && strings.Trim(port, "0123456789") == "" {
		return host
	}
	return text
}

// isName tells whether a value is precise enough to be the name of a server in any label: "db-1" is,
// "paris" or "3" are not.
func isName(value string) bool {
	return len(value) >= 3 && strings.ContainsAny(value, "abcdefghijklmnopqrstuvwxyz") && strings.ContainsAny(value, "0123456789.-_")
}

// names knows the servers.
type names struct {
	servers map[string]bool
	// full gives the only long name, such as db-1.example.com, of a short one.
	full map[string]string
}

func (n *names) add(set model.LabelSet) {
	for name, value := range set {
		if servers[name] && value != "" {
			if n.servers == nil {
				n.servers = map[string]bool{}
			}
			n.servers[serverName(value)] = true
		}
	}
}

func (n *names) link() {
	n.full = map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(n.servers)) {
		short, _, long := strings.Cut(name, ".")
		if !long || net.ParseIP(name) != nil {
			continue
		}
		if _, known := n.full[short]; known {
			n.full[short] = "" // Two servers: nothing tells which one.
			continue
		}
		n.full[short] = name
	}
}

// keys calls a function with what a label can have in common with others.
func (n *names) keys(set model.LabelSet, use func(key, model.LabelName)) {
	for name, value := range set {
		if ignored[name] || value == "" {
			continue
		}
		server := serverName(value)
		if servers[name] || isName(server) && (n.servers[server] || n.full[server] != "") {
			if full := n.full[server]; full != "" {
				server = full
			}
			use(key{value: server}, name)
			continue
		}
		use(key{name, string(value)}, name)
	}
}

// candidate is a set of alerts that share a key and started one after another.
type candidate struct {
	key    key
	alerts []int // In the order of their starts.
	// started is how many alerts started during the same time.
	started int
	score   float64
}

type queue []candidate

func (q queue) Len() int      { return len(q) }
func (q queue) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q queue) Less(i, j int) bool {
	a, b := q[i], q[j]
	if a.score != b.score {
		return a.score > b.score
	}
	// A server is more precise than a label. Then, the answer must always be the same.
	return cmp.Or(cmp.Compare(a.key.name, b.key.name), cmp.Compare(a.key.value, b.key.value), cmp.Compare(a.alerts[0], b.alerts[0])) < 0
}
func (q *queue) Push(x any) { *q = append(*q, x.(candidate)) }
func (q *queue) Pop() any {
	old := *q
	last := old[len(old)-1]
	*q = old[:len(old)-1]
	return last
}

type finder struct {
	alerts []Alert // In the order of their starts.
	names  names
	past   *History
	// group has the number of the group of each alert, or -1.
	group  []int
	groups []*group
}

type group struct {
	kind  Kind
	title string
	// key is what the alerts of a server or of a label share.
	key key
}

// Find groups alerts. The past may be nil.
func Find(alerts []Alert, past *History) Report {
	f := &finder{alerts: slices.Clone(alerts), past: past, group: make([]int, len(alerts))}
	for i := range f.alerts {
		f.alerts[i].id = f.alerts[i].Labels.Fingerprint()
	}
	slices.SortFunc(f.alerts, func(a, b Alert) int {
		return cmp.Or(a.Began.Compare(b.Began), cmp.Compare(a.Labels[model.AlertNameLabel], b.Labels[model.AlertNameLabel]), cmp.Compare(a.id, b.id))
	})
	for i, a := range f.alerts {
		f.group[i] = -1
		f.names.add(a.Labels)
	}
	f.names.link()
	f.byLabels()
	f.byInhibition()
	f.byPast()
	return f.report()
}

// byLabels takes the most surprising set of alerts, then the next one without the alerts of the first.
func (f *finder) byLabels() {
	byKey := map[key][]int{}
	for i, a := range f.alerts {
		f.names.keys(a.Labels, func(k key, _ model.LabelName) {
			if list := byKey[k]; len(list) == 0 || list[len(list)-1] != i {
				byKey[k] = append(list, i)
			}
		})
	}
	var q queue
	for k, list := range byKey {
		q = append(q, f.candidates(k, list)...)
	}
	heap.Init(&q)
	for q.Len() > 0 {
		c := heap.Pop(&q).(candidate)
		if free := slices.DeleteFunc(slices.Clone(c.alerts), func(i int) bool { return f.group[i] >= 0 }); len(free) < len(c.alerts) {
			for _, rest := range f.candidates(c.key, free) {
				heap.Push(&q, rest)
			}
			continue
		}
		g := &group{kind: Server, title: c.key.value, key: c.key}
		if c.key.name != "" {
			g.kind, g.title = Label, string(c.key.name)+": "+c.key.value
		}
		for _, i := range c.alerts {
			f.group[i] = len(f.groups)
			f.alerts[i].Why = strings.Join(f.matching(c.key, i), " and ")
		}
		f.groups = append(f.groups, g)
	}
}

// candidates splits the alerts of a key by time, and keeps the sets that are not a chance.
func (f *finder) candidates(k key, list []int) (all []candidate) {
	least := leastServer
	if k.name != "" {
		least = leastLabel
	}
	for len(list) > 0 {
		n := 1
		for n < len(list) && f.alerts[list[n]].Began.Sub(f.alerts[list[n-1]].Began) <= Together {
			n++
		}
		if n >= least {
			c := candidate{key: k, alerts: list[:n:n]}
			first, last := f.alerts[list[0]].Began, f.alerts[list[n-1]].Began
			c.started = f.startedBefore(last.Add(1)) - f.startedBefore(first)
			if share, ok := f.share(k); ok {
				c.score = unlikely(n, c.started, share)
				if k.name == "" || c.score >= surprise {
					all = append(all, c)
				}
			}
		}
		list = list[n:]
	}
	return all
}

func (f *finder) startedBefore(t time.Time) int {
	n, _ := slices.BinarySearchFunc(f.alerts, t, func(a Alert, t time.Time) int {
		if a.Began.Before(t) {
			return -1
		}
		return 1
	})
	return n
}

// share returns how common a key usually is, from 0 to 1. It returns false if it can explain nothing.
func (f *finder) share(k key) (float64, bool) {
	count, total := f.past.count(k), f.past.total()
	share := float64(count+1) / float64(total+2)
	if k.name == "" {
		return min(share, serverShare), total < enoughPast || float64(count) <= everywhere*float64(total)
	}
	return share, total >= enoughPast
}

// unlikely measures how far n alerts of a total are from their usual share. It is the logarithm of how
// rarely this happens by chance (the Chernoff bound).
func unlikely(n, total int, share float64) float64 {
	now := float64(n) / float64(total)
	if now <= share {
		return 0
	}
	score := now * math.Log(now/share)
	if now < 1 {
		score += (1 - now) * math.Log((1-now)/(1-share))
	}
	return float64(total) * score
}

// matching returns the labels of an alert that have a key, such as host="db-1".
func (f *finder) matching(k key, i int) (list []string) {
	f.names.keys(f.alerts[i].Labels, func(other key, name model.LabelName) {
		if other == k {
			list = append(list, fmt.Sprintf("%s=%q", name, string(f.alerts[i].Labels[name])))
		}
	})
	slices.Sort(list)
	return list
}

// explain tells why the alerts of a group that have its key are together. The others came by an
// inhibition or by the past, and have their own reason.
func (f *finder) explain(k key, alerts []int, others bool) string {
	counts := map[string]int{}
	for _, i := range alerts {
		for _, text := range f.matching(k, i) {
			counts[text]++
		}
	}
	forms := slices.SortedFunc(maps.Keys(counts), func(a, b string) int { return cmp.Or(cmp.Compare(counts[b], counts[a]), cmp.Compare(a, b)) })
	if len(forms) > 3 {
		forms = append(forms[:3], "another label with this name")
	}
	n := len(alerts)
	first, last := f.alerts[alerts[0]].Began, f.alerts[alerts[n-1]].Began
	these := fmt.Sprintf("These %d alerts", n)
	if others {
		these = fmt.Sprintf("%d of these alerts", n)
	}
	text := fmt.Sprintf("%s started within %s and have %s", these, atMost(last.Sub(first)), strings.Join(forms, " or "))
	if started := f.startedBefore(last.Add(1)) - f.startedBefore(first); started > n {
		text += fmt.Sprintf(", of the %d that started then", started)
	}
	text += "."
	if others {
		text += " The others have their own reason."
	}
	if k.name == "" {
		return text
	}
	if count := f.past.count(k); count == 0 {
		return text + " No other alert of the last days had it."
	} else if in := int(math.Round(float64(f.past.total()) / float64(count))); in > 1 {
		return text + fmt.Sprintf(" Usually, 1 alert in %d has it.", in)
	}
	return text + fmt.Sprintf(" Usually, %d%% of the alerts have it.", 100*f.past.count(k)/f.past.total())
}

// atMost rounds a duration up, to a minute.
func atMost(d time.Duration) string {
	return model.Duration(max(time.Minute, (d + time.Minute - 1).Truncate(time.Minute))).String()
}

// byInhibition follows what the configuration says, which wins over a common label.
func (f *finder) byInhibition() {
	place := map[model.Fingerprint]int{}
	for i, a := range f.alerts {
		place[a.id] = i
	}
	done := make([]bool, len(f.alerts))
	var follow func(i int)
	follow = func(i int) {
		a := f.alerts[i]
		if done[i] || a.InhibitedBy == nil {
			return
		}
		done[i] = true // Two alerts can inhibit each other.
		source, known := place[a.InhibitedBy.Fingerprint()]
		if !known || source == i {
			return
		}
		follow(source) // It may have its own source, whose group is then the one of all of them.
		if f.group[source] < 0 {
			f.group[source] = len(f.groups)
			f.groups = append(f.groups, &group{kind: Inhibition, title: nameOf(f.alerts[source])})
		}
		if f.group[i] != f.group[source] {
			f.group[i], f.alerts[i].Why = f.group[source], ""
		}
		text := "inhibited by " + nameOf(f.alerts[source])
		if f.alerts[i].Why != "" {
			text = f.alerts[i].Why + ", and " + text
		}
		f.alerts[i].Why = text
	}
	for i := range f.alerts {
		follow(i)
	}
}

// byPast is for the alerts that share no label, such as a shop that is slow when its database stops.
func (f *finder) byPast() {
	if f.past == nil {
		return
	}
	starts := make([][]time.Time, len(f.alerts))
	for i, a := range f.alerts {
		// What just happened is not the past.
		starts[i] = f.past.before(a.id, a.Began.Add(-2*Together))
	}
	alone := make([]bool, len(f.alerts))
	for i := range f.alerts {
		alone[i] = f.group[i] < 0
	}
	for i := range f.alerts {
		if !alone[i] || len(starts[i]) < often {
			continue
		}
		best, times, rate := -1, 0, 0.0
		try := func(j int) bool {
			if gap := f.alerts[j].Began.Sub(f.alerts[i].Began).Abs(); gap > Together {
				return false
			}
			n := together(starts[i], starts[j])
			// Otherwise an alert that always starts would be related to all of them.
			if n < often || 2*n < len(starts[i]) || 2*n < len(starts[j]) {
				return true
			}
			if r := float64(n) / float64(max(len(starts[i]), len(starts[j]))); r > rate || r == rate && f.group[best] < 0 && f.group[j] >= 0 {
				best, times, rate = j, n, r
			}
			return true
		}
		for j := i - 1; j >= max(0, i-neighbours) && try(j); j-- {
		}
		for j := i + 1; j < min(len(f.alerts), i+neighbours) && try(j); j++ {
		}
		if best < 0 {
			continue
		}
		why := fmt.Sprintf("started with %s %d times before", nameOf(f.alerts[best]), times)
		switch {
		case f.group[i] >= 0: // Another one was related to this one.
		case f.group[best] < 0:
			f.group[i], f.group[best] = len(f.groups), len(f.groups)
			f.groups = append(f.groups, &group{kind: Past, title: nameOf(f.alerts[min(i, best)])})
			f.alerts[i].Why = why
		default:
			f.group[i], f.alerts[i].Why = f.group[best], why
		}
	}
}

func nameOf(a Alert) string {
	return cmp.Or(string(a.Labels[model.AlertNameLabel]), "an alert without a name")
}

func (f *finder) report() Report {
	r := Report{Groups: []Group{}, Alone: []Alert{}}
	members := make([][]int, len(f.groups))
	for i, g := range f.group {
		if g >= 0 {
			members[g] = append(members[g], i)
		}
	}
	for g, list := range members {
		// An inhibition can take the others away.
		if len(list) < 2 {
			for _, i := range list {
				f.group[i], f.alerts[i].Why = -1, ""
			}
			continue
		}
		r.Groups = append(r.Groups, f.write(f.groups[g], list))
	}
	for i, a := range f.alerts {
		if f.group[i] < 0 {
			r.Alone = append(r.Alone, a)
		}
	}
	slices.SortStableFunc(r.Groups, func(a, b Group) int {
		return cmp.Or(cmp.Compare(len(b.Alerts), len(a.Alerts)), b.Alerts[0].Began.Compare(a.Alerts[0].Began), cmp.Compare(a.Title, b.Title))
	})
	return r
}

func (f *finder) write(g *group, list []int) Group {
	one := Group{Kind: g.kind, Title: g.title}
	mutes := map[model.Fingerprint]int{}
	for _, i := range list {
		one.Alerts = append(one.Alerts, f.alerts[i])
		if by := f.alerts[i].InhibitedBy; by != nil {
			mutes[by.Fingerprint()]++
		}
	}
	first, most := -1, 0
	for n, a := range one.Alerts {
		count := mutes[a.id]
		if count == 0 {
			continue
		}
		// One that is itself muted is rather a consequence.
		muted := a.InhibitedBy != nil
		if first < 0 || muted != (one.Alerts[first].InhibitedBy != nil) && !muted || muted == (one.Alerts[first].InhibitedBy != nil) && count > most {
			first, most = n, count
		}
	}
	switch {
	case most > 0:
		one.FirstReason = fmt.Sprintf("It mutes %d of the others, by an inhibition rule.", most)
		if most == 1 {
			one.FirstReason = "It mutes another one, by an inhibition rule."
		}
	case one.Alerts[1].Began.Sub(one.Alerts[0].Began) >= sameTime:
		first = 0
		one.FirstReason = fmt.Sprintf("It started %s before the others.", model.Duration(one.Alerts[1].Began.Sub(one.Alerts[0].Began).Truncate(time.Minute)))
	}
	if first >= 0 {
		one.First = &first
	}
	if one.Kind == Server || one.Kind == Label {
		sharing := slices.DeleteFunc(slices.Clone(list), func(i int) bool { return len(f.matching(g.key, i)) == 0 })
		if len(sharing) > 1 {
			one.Reason = f.explain(g.key, sharing, len(sharing) < len(list))
		} else { // An inhibition took the others away.
			one.Kind, one.Title = Past, nameOf(one.Alerts[max(first, 0)])
			if most > 0 {
				one.Kind = Inhibition
			}
		}
	}
	switch one.Kind {
	case Inhibition:
		one.Reason = "An inhibition rule of the configuration relates these alerts."
	case Past:
		one.Reason = "These alerts often started together before."
	}
	return one
}
