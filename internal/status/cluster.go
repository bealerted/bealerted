package status

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/watch"
)

// position is the number of the last known change of an instance.
type position struct {
	Seq   uint64 `json:"seq"`
	Audit uint64 `json:"audit"`
	// noAudit is for an instance before 0.16.0, that does not know the audit log: it is not a change for
	// it.
	noAudit bool
}

// changes are what the instances share. The state of the products is not in it: each instance reads
// the servers, and finds the same one.
type changes struct {
	Corrections map[string]decision   `json:"corrections,omitempty"`
	Key         identity              `json:"key,omitzero"`
	Waiting     map[string]subscriber `json:"waiting,omitempty"`
	Removed     map[string]removal    `json:"removed,omitempty"`
	Audit       []audit.Event         `json:"audit,omitempty"`
	History     history               `json:"history,omitzero"`
}

func parseCluster(p *document.Parser, directory string, n *yaml.Node) cluster.Config {
	c := cluster.Parse(p, n, func(file string) string {
		if file == "" || filepath.IsAbs(file) {
			return file
		}
		return filepath.Join(directory, file)
	}, "http://ba-status-2:8884")
	if len(c.Peers) > 0 && c.TokenFile == "" {
		p.Errorf(n, "token_file is required in cluster: the instances share the addresses of the subscribers, and the page may be on the internet")
	}
	return c
}

// clusterOptions reads the files of the section cluster.
func (c *Config) clusterOptions() (cluster.Options, error) {
	o := cluster.Options{Program: "ba-status", Peers: c.Cluster.Peers, PeerTimeout: c.Cluster.PeerTimeout}
	if len(o.Peers) == 0 {
		return o, nil
	}
	if o.PeerTimeout == 0 {
		o.PeerTimeout = cluster.DefaultPeerTimeout
	}
	var tokenErr, tlsErr error
	o.Token, tokenErr = c.Cluster.PeerToken()
	o.TLS, tlsErr = c.Cluster.TLS.Load()
	if err := errors.Join(tokenErr, tlsErr); err != nil {
		return o, fmt.Errorf("cluster: %w", err)
	}
	return o, nil
}

// join prepares the cluster, at the start only.
func (s *status) join(c *Config) error {
	s.mu.Lock()
	current := s.current
	s.mu.Unlock()
	if current != nil {
		if !reflect.DeepEqual(current.Cluster, c.Cluster) {
			return errors.New("a restart is needed to change cluster")
		}
		return nil
	}
	options, err := c.clusterOptions()
	if err != nil || len(options.Peers) == 0 {
		return err
	}
	options.Log = s.Log
	s.cluster, err = cluster.New[position, changes](options, shared{s})
	return err
}

// share reads the other instances until the end of the context, once.
func (s *status) share(ctx context.Context) {
	if s.cluster == nil || s.joined {
		return
	}
	s.joined = true
	s.sharing.Go(func() { s.cluster.Run(ctx) })
	s.sharing.Go(func() {
		ticker := time.NewTicker(saveInterval)
		defer ticker.Stop()
		ready := s.cluster.Ready()
		for {
			select {
			case <-ready:
				// The other instances have no key, or do not answer: this one creates it.
				ready = nil
				s.createKey()
			case <-ticker.C:
				if ready == nil { // A reload may be the first to need one.
					s.createKey()
				}
				s.saveAgain()
			case <-ctx.Done():
				s.saveAgain()
				return
			}
		}
	})
}

// createKey does nothing if there is a key, or if nothing needs it.
func (s *status) createKey() {
	s.mu.Lock()
	c := s.current
	s.mu.Unlock()
	if err := s.prepareKey(c); err != nil {
		s.Log.Error("the key for the browsers is not saved", "error", err)
	}
}

// saveAgain writes the subscriptions of the other instances to the disk. They have them too, so
// this does not need to be immediate.
func (s *status) saveAgain() {
	s.mu.Lock()
	unsaved := s.unsaved
	s.mu.Unlock()
	if !unsaved {
		return
	}
	err := s.changeSubscriptions(func(*subscriptions) bool { return true })
	s.mu.Lock()
	before := s.refused
	s.refused = err != nil
	s.mu.Unlock()
	switch { // Not at each attempt: there is one each second.
	case err != nil && !before:
		s.Log.Error("the subscriptions are still not saved, it is tried again each second", "error", err)
	case err == nil && before:
		s.Log.Info("the subscriptions are saved again")
	}
}

// turn tells whether this instance may tell the subscribers of a product that works: the ones
// before it had the time to do it, and are not doing it. The lock must be held.
func (s *status) turn(p *Product, rank int, c *Config, now time.Time) bool {
	if rank == 0 {
		return true
	}
	start := s.worksSince[p.Name].Add(p.Delay)
	if s.toldElsewhere.After(start) {
		start = s.toldElsewhere
	}
	timeout := c.Cluster.PeerTimeout
	if timeout == 0 {
		timeout = cluster.DefaultPeerTimeout
	}
	// One message may take sendTimeout.
	return now.Sub(start) >= sendTimeout+time.Duration(rank)*timeout
}

// number gives a number to what the disk had. The lock must be held.
func (s *status) number() {
	s.seq = 1
	for name, d := range s.corrections {
		d.seq = s.seq
		s.corrections[name] = d
	}
	all := &s.subscriptions
	all.Key.seq = s.seq
	for id, one := range all.Waiting {
		one.seq = s.seq
		all.Waiting[id] = one
	}
	for id, r := range all.Removed {
		r.seq = s.seq
		all.Removed[id] = r
	}
}

// shared implements cluster.State.
type shared struct{ *status }

func (s shared) Query(p position) url.Values {
	return url.Values{"seq": {strconv.FormatUint(p.Seq, 10)}, "audit": {strconv.FormatUint(p.Audit, 10)}}
}

func (s shared) Parse(query url.Values, known bool) (p position, err error) {
	p.noAudit = !query.Has("audit")
	if !known {
		return p, nil
	}
	var auditErr error
	p.Seq, err = strconv.ParseUint(query.Get("seq"), 10, 64)
	if !p.noAudit {
		p.Audit, auditErr = strconv.ParseUint(query.Get("audit"), 10, 64)
	}
	return p, errors.Join(err, auditErr)
}

func (s shared) Since(p position) (changes, position) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := changes{Corrections: map[string]decision{}, Waiting: map[string]subscriber{}, Removed: map[string]removal{}}
	for name, d := range s.corrections {
		if d.seq > p.Seq {
			c.Corrections[name] = d
		}
	}
	if key := s.subscriptions.Key; key.seq > p.Seq && !key.Key.IsZero() {
		c.Key = key
	}
	for id, one := range s.subscriptions.Waiting {
		if one.seq > p.Seq {
			// The failures are those of this instance: the others may do better.
			one.Failures, one.FailingSince = 0, time.Time{}
			c.Waiting[id] = one
		}
	}
	for id, r := range s.subscriptions.Removed {
		if r.seq > p.Seq {
			c.Removed[id] = r
		}
	}
	c.History = s.past.since(p.Seq)
	now := position{Seq: s.seq, noAudit: p.noAudit}
	if !p.noAudit {
		c.Audit, now.Audit = s.journal.Since(p.Audit)
	}
	return c, now
}

func (s shared) Merge(c changes) {
	if s.audited().Merge(c.Audit) {
		s.cluster.Changed()
	}
	s.changing.Lock()
	defer s.changing.Unlock()
	s.mergeCorrections(c.Corrections)
	s.mu.Lock()
	if s.current.Page.HistoryDays > 0 {
		now, before := time.Now(), s.seq
		s.past.merge(c.History, now)
		if s.addFixes(validFixes(c.History.Fixes, now, false)...); s.seq != before {
			s.write()
		}
	}
	s.mu.Unlock()
	if s.mergeSubscriptions(c) {
		s.cluster.Changed()
	}
}

// mergeCorrections takes the decisions that are newer. The lock changing must be held.
func (s *status) mergeCorrections(received map[string]decision) {
	s.mu.Lock()
	next := maps.Clone(s.corrections)
	s.mu.Unlock()
	if next == nil {
		next = map[string]decision{}
	}
	now := time.Now()
	var names []string
	for name, d := range received {
		if old, exists := next[name]; exists && !d.after(old) || d.over(now) && now.Sub(d.ChangedAt) > memory {
			continue
		}
		next[name] = d
		names = append(names, name)
		state, by := "", ""
		if d.Correction != nil {
			state, by = d.Correction.State, d.Correction.By
		}
		s.Log.Info("correction received from the cluster", "product", watch.OneLine(name), "state", watch.OneLine(state), "by", watch.OneLine(by))
	}
	if len(names) == 0 {
		return
	}
	if err := s.useCorrections(next, now, names...); err != nil {
		s.Log.Error("the corrections of the cluster are not saved, nothing changes: a restart will try again", "error", err)
	}
}

// mergeSubscriptions tells whether something changed.
func (s *status) mergeSubscriptions(c changes) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.seq
	all := &s.subscriptions
	if older(c.Key, all.Key) {
		s.seq++
		c.Key.seq = s.seq
		all.Key = c.Key
		s.write() // The page has the key.
	}
	now := time.Now()
	for id, r := range c.Removed {
		if _, known := all.Removed[id]; known || now.Sub(r.At) > memory {
			continue
		}
		if _, waited := all.Waiting[id]; waited {
			delete(all.Waiting, id)
			s.toldElsewhere = now
		}
		s.seq++
		r.seq = s.seq
		all.Removed[id] = r
	}
	people := map[string]string{}
	for id, one := range all.Waiting {
		people[one.who()] = id
	}
	for id, one := range c.Waiting {
		// An instance that does not have the new configuration yet still has those that this one forgot.
		if _, removed := all.Removed[id]; removed || !s.current.canTell(one) {
			continue
		}
		same, exists := people[one.who()]
		if exists && same == id {
			// They asked again: a message that this instance is sending is not for the next problem.
			if known := all.Waiting[id]; one.AskedAt.After(known.AskedAt) {
				s.seq++
				known.AskedAt, known.seq = one.AskedAt, s.seq
				all.Waiting[id] = known
			}
			continue
		}
		// The same person asked two instances: all of them keep the same one.
		if exists && same < id {
			s.remove(id)
			continue
		}
		if exists {
			s.remove(same)
		}
		s.seq++
		one.seq = s.seq
		all.Waiting[id], people[one.who()] = one, id
	}
	if s.seq == before {
		return false
	}
	s.unsaved = true
	return true
}

// older tells whether a key replaces another one.
func older(key, than identity) bool {
	switch {
	case key.Key.IsZero():
		return false
	case than.Key.IsZero():
		return true
	case !key.CreatedAt.Equal(than.CreatedAt):
		return key.CreatedAt.Before(than.CreatedAt)
	}
	ours, _ := key.Key.MarshalText()
	theirs, _ := than.Key.MarshalText()
	return string(ours) < string(theirs)
}
