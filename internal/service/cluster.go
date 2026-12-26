package service

import (
	"errors"
	"net/url"
	"strconv"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/recurring"
	"github.com/bealerted/bealerted/internal/silence"
	"github.com/bealerted/bealerted/internal/unstable"
)

// joinCluster shares the silences and the notifications with the other instances.
func (s *Service) joinCluster() error {
	switch {
	case s.dispatcher == nil:
		return errors.New("a cluster requires route and receivers in the configuration")
	case s.options.LogNotifications:
		return errors.New("an instance that only logs its notifications cannot be in a cluster: the others would believe that they are sent")
	}
	if (s.options.Web.Users() > 0 || s.accounts != nil) && s.options.PeerToken == "" {
		return errors.New("a cluster with passwords needs a token, which the instances use instead of a password")
	}
	timeout := s.options.PeerTimeout
	if timeout == 0 {
		timeout = cluster.DefaultPeerTimeout
	}
	c, err := cluster.New(cluster.Options{Peers: s.options.Peers, Token: s.options.PeerToken, TLS: s.options.PeerTLS, PeerTimeout: timeout, Log: s.log}, cluster.State[Position, Changes](sharedState{s}))
	if err != nil {
		return err
	}
	s.cluster = c
	s.dispatcher.Join(c)
	return nil
}

// sharedState is what the instances of a cluster share.
type sharedState struct{ service *Service }

// Position tells which changes are already known.
type Position struct {
	Silences      uint64 `json:"silences"`
	Notifications uint64 `json:"notifications"`
	Digests       uint64 `json:"digests"`
	Recurring     uint64 `json:"recurring"`
	Audit         uint64 `json:"audit"`
	Unstable      uint64 `json:"unstable"`
	Limits        uint64 `json:"limits"`
	// The next ones are for an old instance, that does not know some changes: they are not a change
	// for it.
	noDigests, noRecurring, noAudit, noUnstable, noLimits bool
}

// Changes are the last versions of what changed.
type Changes struct {
	Silences      []*silence.Silence   `json:"silences,omitempty"`
	Notifications []dispatch.Sent      `json:"notifications,omitempty"`
	Digests       []digest.Run         `json:"digests,omitempty"`
	Recurring     []*recurring.Silence `json:"recurring,omitempty"`
	Audit         []audit.Event        `json:"audit,omitempty"`
	Unstable      []unstable.Saved     `json:"unstable,omitempty"`
	Limits        []dispatch.SentLimit `json:"limits,omitempty"`
}

// Query implements cluster.State.
func (s sharedState) Query(p Position) url.Values {
	return url.Values{
		"silences":      {strconv.FormatUint(p.Silences, 10)},
		"notifications": {strconv.FormatUint(p.Notifications, 10)},
		"digests":       {strconv.FormatUint(p.Digests, 10)},
		"recurring":     {strconv.FormatUint(p.Recurring, 10)},
		"audit":         {strconv.FormatUint(p.Audit, 10)},
		"unstable":      {strconv.FormatUint(p.Unstable, 10)},
		"limits":        {strconv.FormatUint(p.Limits, 10)},
	}
}

// Parse implements cluster.State.
func (s sharedState) Parse(query url.Values, known bool) (Position, error) {
	p := Position{noDigests: !query.Has("digests"), noRecurring: !query.Has("recurring"), noAudit: !query.Has("audit"), noUnstable: !query.Has("unstable"), noLimits: !query.Has("limits")}
	if !known {
		return p, nil
	}
	var errs [7]error
	p.Silences, errs[0] = strconv.ParseUint(query.Get("silences"), 10, 64)
	p.Notifications, errs[1] = strconv.ParseUint(query.Get("notifications"), 10, 64)
	if !p.noDigests {
		p.Digests, errs[2] = strconv.ParseUint(query.Get("digests"), 10, 64)
	}
	if !p.noRecurring {
		p.Recurring, errs[3] = strconv.ParseUint(query.Get("recurring"), 10, 64)
	}
	if !p.noAudit {
		p.Audit, errs[4] = strconv.ParseUint(query.Get("audit"), 10, 64)
	}
	if !p.noUnstable {
		p.Unstable, errs[5] = strconv.ParseUint(query.Get("unstable"), 10, 64)
	}
	if !p.noLimits {
		p.Limits, errs[6] = strconv.ParseUint(query.Get("limits"), 10, 64)
	}
	return p, errors.Join(errs[:]...)
}

// Since implements cluster.State.
func (s sharedState) Since(p Position) (changes Changes, now Position) {
	now.noDigests, now.noRecurring, now.noAudit, now.noUnstable, now.noLimits = p.noDigests, p.noRecurring, p.noAudit, p.noUnstable, p.noLimits
	changes.Silences, now.Silences = s.service.silences.Since(p.Silences)
	changes.Notifications, now.Notifications = s.service.dispatcher.Since(p.Notifications)
	if s.service.digests != nil && !p.noDigests {
		changes.Digests, now.Digests = s.service.digests.Since(p.Digests)
	}
	if !p.noRecurring {
		changes.Recurring, now.Recurring = s.service.recurring.Since(p.Recurring)
	}
	if !p.noAudit {
		changes.Audit, now.Audit = s.service.audit.Since(p.Audit)
	}
	if !p.noUnstable {
		changes.Unstable, now.Unstable = s.service.unstable.Since(p.Unstable)
	}
	if !p.noLimits {
		changes.Limits, now.Limits = s.service.dispatcher.LimitsSince(p.Limits)
	}
	return changes, now
}

// Merge implements cluster.State.
func (s sharedState) Merge(c Changes) {
	if merged := s.service.silences.Merge(c.Silences); len(merged) > 0 {
		for _, one := range merged {
			s.service.log.Info("silence received from the cluster", "id", logText(one.ID), "matchers", logText(one.Matchers.String()),
				"from", one.StartsAt, "to", one.EndsAt, "by", logText(one.CreatedBy), "comment", logText(one.Comment))
		}
		s.service.silencesChanged()
	}
	// After the silences: those of the other instance are the same as the ones planned here.
	if merged := s.service.recurring.Merge(c.Recurring); len(merged) > 0 {
		for _, one := range merged {
			s.service.log.Info("recurring silence received from the cluster", "id", logText(one.ID), "matchers", logText(one.Matchers.String()), "schedule", logText(one.Schedule), "deleted", one.Deleted)
		}
		s.service.recurringChanged()
	}
	// Before the notifications, which may be about them.
	if s.service.unstable.Merge(c.Unstable) {
		s.service.cluster.Changed()
	}
	if s.service.dispatcher.MergeLimits(c.Limits) {
		s.service.cluster.Changed()
	}
	if s.service.dispatcher.Merge(c.Notifications) {
		s.service.recordSent(c.Notifications)
		s.service.cluster.Changed()
	}
	if s.service.digests != nil && s.service.digests.Merge(c.Digests) {
		s.service.persistence.saveDigests()
		s.service.cluster.Changed()
	}
	if s.service.enabled(config.AuditLog) && s.service.audit.Merge(c.Audit) {
		s.service.cluster.Changed()
	}
}

// silencesChanged stores the silences and gives them to the other instances.
func (s *Service) silencesChanged() {
	s.persistence.saveSilences()
	s.cluster.Changed()
}

// clusterStatus has the format of Alertmanager.
func (s *Service) clusterStatus() map[string]any {
	peers := []map[string]string{}
	if s.cluster == nil {
		return map[string]any{"status": "disabled", "peers": peers}
	}
	status := s.cluster.Status()
	for _, m := range status.Members {
		peers = append(peers, map[string]string{"name": m.ID, "address": m.Address})
	}
	state := "settling"
	if status.Ready {
		state = "ready"
	}
	return map[string]any{"name": status.ID, "status": state, "peers": peers}
}
