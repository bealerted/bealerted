package evaluation

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"time"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/rules"
)

// Update replaces the configuration and the rules of an engine that runs. If it
// returns an error, nothing is changed.
//
// The alerts keep their state, and the groups their schedule. The alerts of the
// rules that do not exist anymore are resolved.
func (e *Engine) Update(ctx context.Context, c *config.Config, files []rules.File) error {
	next, err := build(c, files, e.log, e.local...)
	if err != nil {
		return err
	}
	e.mu.RLock()
	same := c == e.config
	e.mu.RUnlock()
	if !same { // Otherwise only the rules change, maybe often.
		next.warn()
	}
	select {
	case e.updates <- next:
		<-next.applied
		return nil
	case <-e.stopped:
		return errors.New("the program is stopping")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// apply moves the state to the next engine, then takes its content. Nothing runs
// meanwhile.
func (e *Engine) apply(next *Engine) {
	next.notifier.Adopt(e.notifier)
	next.writer.Adopt(e.writer)

	sources := match(e.sources, next.sources, func(a, b *source) bool { return a.config.Name == b.config.Name })
	for i, s := range next.sources {
		if sources[i] != nil {
			s.adopt(sources[i])
		}
	}

	for owner, old := range e.accounts {
		now := next.accounts[owner]
		if now == nil && old.Unused() {
			continue
		}
		next.accounts[owner] = old // Its rules may come back.
		for _, group := range next.groups {
			for _, rule := range group.rules {
				if now != nil && rule.account == now {
					rule.account = old
				}
			}
		}
	}

	previous := match(e.groups, next.groups,
		func(a, b *Group) bool { return a.file == b.file && a.config.Name == b.config.Name },
		func(a, b *Group) bool { return a.config.Name == b.config.Name },
	)
	kept := map[*Group]bool{}
	for i, group := range next.groups {
		if old := previous[i]; old != nil {
			kept[old] = true
			group.adopt(old, next)
		} else {
			group.keepFiring(e.fired, next.notifier)
		}
	}
	for _, old := range e.groups {
		if !kept[old] {
			for _, rule := range old.entries {
				old.retire(rule, next)
			}
		}
	}
	if !reflect.DeepEqual(e.config.Alertmanagers, next.config.Alertmanagers) || !reflect.DeepEqual(e.config.AlertRelabel, next.config.AlertRelabel) {
		// A new server must receive all the alerts, and all of them the new labels.
		for _, group := range next.groups {
			for _, rule := range group.rules {
				rule.sent = map[string]sending{}
			}
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.config, e.groups, e.sources, e.notifier, e.writer = next.config, next.groups, next.sources, next.notifier, next.writer
	e.accounts = next.accounts
}

// match finds the previous version of each item. It tries each criterion in turn,
// and uses each previous item only once.
func match[T comparable](old, items []T, criteria ...func(a, b T) bool) []T {
	var none T
	found := make([]T, len(items))
	used := map[T]bool{}
	for _, same := range criteria {
		for i, item := range items {
			if found[i] != none {
				continue
			}
			for _, candidate := range old {
				if !used[candidate] && same(candidate, item) {
					found[i], used[candidate] = candidate, true
					break
				}
			}
		}
	}
	return found
}

// adopt takes the state of the previous version of the group.
func (g *Group) adopt(old *Group, next *Engine) {
	if g.interval == old.interval && reflect.DeepEqual(g.config.EvalOffset, old.config.EvalOffset) {
		g.at = old.at
	}
	g.status = old.status
	g.adoptData(old)

	sameName := func(a, b *entry) bool { return a.config.Alert == b.config.Alert && a.config.Record == b.config.Record }
	previous := match(old.entries, g.entries,
		func(a, b *entry) bool {
			return sameName(a, b) && a.config.Expr == b.config.Expr && maps.Equal(a.config.Labels, b.config.Labels)
		},
		func(a, b *entry) bool { return sameName(a, b) && a.config.Expr == b.config.Expr },
		func(a, b *entry) bool { return sameName(a, b) && maps.Equal(a.config.Labels, b.config.Labels) },
		sameName,
	)
	kept := map[*entry]bool{}
	for i, rule := range g.entries {
		p := previous[i]
		if p == nil {
			continue
		}
		kept[p] = true
		rule.status, rule.evaluated = p.status, p.evaluated
		if len(rule.needs) > 0 && rule.config.Expr == p.config.Expr && g.config.Datasource == old.config.Datasource {
			rule.missing = p.missing
		}
		if rule.recording != nil {
			rule.recording.last, rule.recording.lastAt = p.recording.last, p.recording.lastAt
			continue
		}
		a, b := rule.alerting, p.alerting
		a.alerts, a.sent, a.written, a.writtenAt = b.alerts, b.sent, b.written, b.writtenAt
		b.release()
		if a.account != nil {
			a.count(a.alerts)
		}
		a.fired = b.fired
		// The state is only read again if it was not yet.
		if a.toRestore = a.toRestore && b.toRestore; a.toRestore {
			a.restored, a.continued = b.restored, b.continued
		}
		now, before := a.family.member(a), b.family.member(b)
		now.evaluated, now.previous = before.evaluated, before.previous
	}
	for _, p := range old.entries {
		if !kept[p] {
			old.retire(p, next)
		}
	}
}

// retire ends the alerts and the series of a rule that does not exist anymore.
func (g *Group) retire(rule *entry, next *Engine) {
	if rule.recording != nil {
		next.writer.Write(rule.recording.end()...)
		return
	}
	for _, alert := range rule.alerting.retire(time.Now().Round(0)) {
		g.log.Info("alert resolved, its rule is removed", "rule", rule.config.Name(), "labels", alert.Labels)
	}
	if g.notifier != nil {
		g.notifier = next.notifier
		g.send(rule.alerting)
	}
	if g.writer != nil {
		next.writer.Write(rule.alerting.Series(rule.alerting.writtenAt.Add(time.Millisecond))...)
	}
}

// retire resolves the firing alerts and returns them.
func (r *AlertingRule) retire(at time.Time) []Alert {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.release()
	var resolved []Alert
	alerts := map[string]Alert{}
	for key, alert := range r.alerts {
		if alert.State == Firing {
			alert.State, alert.ResolvedAt, alert.KeepFiringSince = Resolved, at, time.Time{}
			resolved = append(resolved, alert)
		}
		if alert.State == Resolved {
			// The others keep it for a while, but the rule does not.
			if r.account.Owe(alert.size, at.Add(resolvedRetention)) != nil {
				alert.Annotations = map[string]string{}
			}
			_ = r.account.Labels().Owe(alert.labelsSize, at.Add(resolvedRetention)) // Its end must be sent anyway.
			alerts[key] = alert
		}
	}
	r.alerts = alerts
	return resolved
}
