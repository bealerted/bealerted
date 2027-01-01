package channels

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
)

// trialTimeout limits a trial, which someone waits for.
const trialTimeout = 30 * time.Second

// Trial is a test of the channels of a receiver, with an alert that is not real.
type Trial struct {
	Receiver alertmanager.Receiver
	// Channel is a name such as slack[0], or empty for all the channels.
	Channel string
	// Labels and Annotations are added to those of the alert, or replace them. An empty
	// value removes one.
	Labels, Annotations map[string]string
}

// TrialResult is what happened to a channel.
type TrialResult struct {
	Channel string
	// Firing and Resolved tell which notifications the server accepted. The second one is
	// not sent if the channel does not want it.
	Firing, Resolved bool
	SendResolved     bool
	Err              error
}

// ErrTrial means that the trial is invalid: nothing was sent.
var ErrTrial = errors.New("invalid test")

// FindReceiver returns a receiver of the configuration, to test it.
func FindReceiver(c *alertmanager.Config, name string) (alertmanager.Receiver, error) {
	names := make([]string, len(c.Receivers))
	for i, r := range c.Receivers {
		if names[i] = r.Name; r.Name == name {
			return r, nil
		}
	}
	return alertmanager.Receiver{}, fmt.Errorf("%w: unknown receiver %q, the configuration has: %s", ErrTrial, name, strings.Join(names, ", "))
}

func (t *Trial) channels() ([]alertmanager.Channel, error) {
	all := t.Receiver.Channels()
	if len(all) == 0 {
		return nil, fmt.Errorf("%w: the receiver %q has no channel, its alerts are not notified", ErrTrial, t.Receiver.Name)
	}
	if t.Channel == "" {
		return all, nil
	}
	names := make([]string, len(all))
	for i, c := range all {
		if names[i] = c.String(); names[i] == t.Channel {
			return all[i : i+1], nil
		}
	}
	return nil, fmt.Errorf("%w: the receiver %q has no channel %q, it has: %s", ErrTrial, t.Receiver.Name, t.Channel, strings.Join(names, ", "))
}

func (t *Trial) alert(external *url.URL, now time.Time) (model.Alert, error) {
	merge := func(what string, set model.LabelSet, changes map[string]string) (model.LabelSet, error) {
		for name, value := range changes {
			set[model.LabelName(name)] = model.LabelValue(value)
		}
		maps.DeleteFunc(set, func(_ model.LabelName, value model.LabelValue) bool { return value == "" })
		if err := set.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %s: %w", ErrTrial, what, err)
		}
		return set, nil
	}
	labels, err := merge("labels", model.LabelSet{model.AlertNameLabel: "BealertedTest", "severity": "info", "instance": "bealerted"}, t.Labels)
	if err != nil {
		return model.Alert{}, err
	}
	if len(labels) == 0 {
		return model.Alert{}, fmt.Errorf("%w: the alert must have a label", ErrTrial)
	}
	annotations, err := merge("annotations", model.LabelSet{
		"summary":     "Test of the notifications",
		"description": model.LabelValue(fmt.Sprintf("Someone tests the receiver %q of bealerted. There is no problem to solve.", t.Receiver.Name)),
	}, t.Annotations)
	return model.Alert{Labels: labels, Annotations: annotations, StartsAt: now, GeneratorURL: external.String()}, err
}

// Try sends a test alert to the channels of a receiver, then its end to those that want it:
// this closes the incident that some of them open. Each notification is only tried once, and
// is not in the counters. The error is only for an invalid trial.
func (s *Set) Try(ctx context.Context, t Trial) ([]TrialResult, error) {
	list, err := t.channels()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	content, err := t.alert(s.template.ExternalURL, now)
	if err != nil {
		return nil, err
	}
	// Each trial has its own group, as an incident of a real alert must not change.
	group := model.LabelSet{}
	if name, ok := content.Labels[model.AlertNameLabel]; ok {
		group[model.AlertNameLabel] = name
	}
	key := fmt.Sprintf("{}/test-%d:%s", now.UnixNano(), group)
	ctx, cancel := context.WithTimeout(ctx, trialTimeout)
	defer cancel()
	results := make([]TrialResult, len(list))
	var wg sync.WaitGroup
	for i, channel := range list {
		results[i] = TrialResult{Channel: channel.String(), SendResolved: channel.SendResolved}
		wg.Go(func() {
			results[i].Firing, results[i].Resolved, results[i].Err = s.try(ctx, channel, dispatch.Notification{
				Receiver: t.Receiver.Name, Channel: channel, GroupKey: key, GroupLabels: group, RouteLabels: model.LabelSet{}, Memory: map[string]string{},
			}, content)
		})
	}
	wg.Wait()
	return results, nil
}

func (s *Set) try(ctx context.Context, channel alertmanager.Channel, n dispatch.Notification, content model.Alert) (firing, resolved bool, err error) {
	entry := s.channels[id{n.Receiver, channel.String()}]
	if entry == nil {
		return false, false, errors.New("unknown channel")
	}
	log := s.log.With("receiver", n.Receiver, "channel", channel.String(), "test", true)
	// missed is the error of a recipient that does not get the messages, even if others do.
	var missed error
	send := func(reason dispatch.Reason, end time.Time) error {
		one := content
		one.Labels, one.Annotations, one.EndsAt = maps.Clone(content.Labels), maps.Clone(content.Annotations), end
		n.Reason, n.Alerts = reason, []*alert.Alert{alert.New(one, time.Now(), false)}
		m := newMessage(s.template, n, log)
		attempt, err := entry.prepare(m)
		if m.err != nil {
			err = m.err // The first problem.
		}
		if err != nil {
			return err
		}
		err = attempt(ctx)
		missed = cmp.Or(missed, m.refused)
		return err
	}
	if err := send(dispatch.FirstNotification, time.Time{}); err != nil {
		log.Warn("test notification not sent", "error", err)
		return false, false, err
	}
	if channel.SendResolved {
		if err := send(dispatch.AllResolved, time.Now()); err != nil {
			log.Warn("the end of the test alert is not sent", "error", err)
			return true, false, fmt.Errorf("the alert is sent, but not its end: %w", err)
		}
	}
	if missed != nil {
		log.Warn("some recipients do not have the test notification", "error", missed)
		return true, channel.SendResolved, fmt.Errorf("sent, but not to all the recipients: %w", missed)
	}
	log.Info("test notification sent")
	return true, channel.SendResolved, nil
}
