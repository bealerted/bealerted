package action

import (
	"fmt"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// Effects of a run on the problem: whether the conditions are still met a while after it.
const (
	// Pending is not known yet.
	Pending  = "pending"
	Solved   = "solved"
	Unsolved = "unsolved"
	// Unclear could not be known in time. It has the text of an unknown condition.
	Unclear = Unsure
)

// Check looks at the conditions again after a run.
type Check struct {
	After time.Duration
	// Otherwise is the action that runs if they are still met after the last run, or is empty.
	Otherwise string
}

func (p *parser) check(n *yaml.Node, reset time.Duration) *Check {
	if n == nil {
		return nil
	}
	c, after := &Check{}, document.Duration(defaultCheck)
	found := p.Fields(n, "check", map[string]any{"after": &after, "otherwise": &c.Otherwise})
	at := n
	if found["after"] != nil {
		at = found["after"]
	}
	switch c.After = time.Duration(after); {
	case c.After < time.Second:
		p.Errorf(at, "after must be at least 1s")
	case c.After > reset: // The run would be forgotten before.
		p.Errorf(at, "after must not be longer than reset_after")
	}
	return c
}

// link gives to the actions that follow another one the conditions of the first one. Items are their nodes.
func (p *parser) link(items []*yaml.Node) {
	defer func() { p.Context = "" }()
	actions := p.config.Actions
	index := func(name string) int {
		return slices.IndexFunc(actions, func(a Action) bool { return a.Name == name })
	}
	for i := range actions {
		a := &actions[i]
		if a.Check == nil || a.Check.Otherwise == "" {
			continue
		}
		p.Context = fmt.Sprintf("action %q", a.Name)
		next := index(a.Check.Otherwise)
		switch {
		case next < 0:
			p.Errorf(items[i], "unknown action %q in otherwise", a.Check.Otherwise)
		case actions[next].Follows != "":
			p.Errorf(items[i], "the action %q already runs after %q", a.Check.Otherwise, actions[next].Follows)
		default:
			actions[next].Follows = a.Name
		}
	}
	for i := range actions {
		a := &actions[i]
		p.Context = fmt.Sprintf("action %q", a.Name)
		fields := document.Children(document.Resolve(items[i]))
		if a.Follows == "" {
			if len(a.When) > 0 || fields["when"] != nil {
				continue
			}
			if !a.ByHand {
				p.Errorf(items[i], "when must have at least one condition, unless another action names this one in otherwise, or with by_hand")
			}
			for _, name := range []string{"for", "check", "during_maintenance"} {
				if n := fields[name]; n != nil {
					p.Errorf(n, "%s needs when: without conditions, nobody knows what the problem is", name)
				}
			}
			continue
		}
		for _, name := range []string{"when", "for"} {
			if n := fields[name]; n != nil {
				p.Errorf(n, "%s is not for an action that runs after another one: it has the conditions of %q", name, a.Follows)
			}
		}
		first := a
		for steps := 0; first.Follows != ""; steps++ {
			if steps == len(actions) {
				p.Errorf(items[i], "it runs after itself")
				return
			}
			first = &actions[index(first.Follows)]
		}
		a.first, a.firstFor, a.When = first.Name, first.For, first.When
	}
}

// entry returns an action of now, or nil. The lock must be held.
func (a *actions) entry(name string) *entry {
	if i := slices.IndexFunc(a.entries, func(e *entry) bool { return name != "" && e.action.Name == name }); i >= 0 {
		return a.entries[i]
	}
	return nil
}

// next returns the action that runs if this one was not enough, or nil. The lock must be held.
func (a *actions) next(e *entry) *entry {
	if e.action.Check == nil {
		return nil
	}
	return a.entry(e.action.Check.Otherwise)
}

// spent tells whether the action has no run left. An effect that nobody knows also ends them.
func (e *entry) spent() bool {
	return e.progress.Runs >= e.action.Runs || e.progress.Effect == Unclear
}

// useless tells that all the runs were not enough: it is the turn of the next action.
func (e *entry) useless() bool {
	return e.progress.Effect == Unsolved && e.progress.Runs >= e.action.Runs
}

// another tells that the conditions are only met by alerts that started after the last run: the action
// has done nothing for them.
func (e *entry) another(in *input) bool {
	return len(in.Alerts) > 0 && len(in.Queries) == 0 &&
		!slices.ContainsFunc(in.Alerts, func(one inputAlert) bool { return !one.StartsAt.After(e.progress.LastEnd) })
}

// checkAt is when the effect of the last run is looked at.
func (e *entry) checkAt() time.Time { return e.progress.LastEnd.Add(e.action.Check.After) }

// verify looks at the effect of the last run, if it is time. In doubt, it tries again for a while, then
// nothing more runs: what is met later may be another problem. The lock must be held.
func (a *actions) verify(e *entry, now time.Time) {
	p := e.progress
	if p.Effect != Pending || now.Before(e.checkAt()) {
		return
	}
	// The alerts that prove it are asked for after a first interval, then seen after another one.
	limit := e.checkAt().Add(max(e.action.Check.After, 3*a.config.Refresh))
	effect := ""
	switch {
	case e.state == Unmet && !e.askedAt.Before(e.checkAt()):
		effect = Solved
	case now.After(limit):
		effect = Unclear
	case e.state == Met && !e.askedAt.Before(e.checkAt()):
		effect = Unsolved
	default:
		return
	}
	p.Effect, p.History[0].Effect = effect, effect
	a.checks[[2]string{e.action.Name, effect}]++
	if effect == Solved {
		a.Log.Info("the conditions are no longer met after the action", "action", e.action.Name)
	} else {
		a.Log.Warn("the action was not enough, or nobody knows", "action", e.action.Name, "effect", effect, "next", e.action.Check.Otherwise)
	}
	a.keep()
}

// keep saves what is not worth stopping for. The lock must be held.
func (a *actions) keep() {
	if err := a.save(); err != nil {
		a.Log.Error("the state is not saved", "error", err)
	}
}

// turn tells what an action that follows another one waits for. Someone can start it before its turn. The lock
// must be held.
func (a *actions) turn(e *entry, byHand bool) hold {
	before := a.entry(e.action.Follows)
	if before != nil && (!before.useless() || before.another(&e.input)) && !byHand {
		return hold{reason: fmt.Sprintf("it only runs if %s is not enough", before.action.Title), withdraw: true, standby: true}
	}
	for _, other := range a.entries {
		if other != e && other.progress.running() && other.action.root() == e.action.root() {
			return hold{reason: other.action.Title + " still runs"}
		}
	}
	return hold{}
}

// root returns the name of the first of the actions that follow each other.
func (a *Action) root() string {
	if a.first != "" {
		return a.first
	}
	return a.Name
}

// reasons tells why the action runs.
func (a *actions) reasons(e *entry) []string {
	all := reasons(e.conditions)
	if before := a.entry(e.action.Follows); before != nil {
		all = append(all, before.action.Title+" was not enough")
	}
	return all
}
