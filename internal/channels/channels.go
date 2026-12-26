// Package channels sends the notifications to people, with the channels of an
// Alertmanager configuration.
package channels

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"sync/atomic"
	"time"

	amtemplate "github.com/prometheus/alertmanager/template"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
)

const (
	// After a failure, the wait grows from the first to the last value.
	firstRetry = 500 * time.Millisecond
	lastRetry  = time.Minute
	// attemptTimeout limits an attempt, if the channel has no timeout.
	attemptTimeout = 30 * time.Second
)

// Options are the settings that are not in the Alertmanager configuration.
type Options struct {
	// ExternalURL is the address of bealerted in the messages.
	ExternalURL *url.URL
	Version     string
	Log         *slog.Logger
	// Retention is how long the results of the notifications are kept. Zero means that they are
	// not.
	Retention time.Duration
}

// Set has the channels of all the receivers of a configuration.
type Set struct {
	template *amtemplate.Template
	log      *slog.Logger
	agent    string
	order    []id
	channels map[id]*entry
	// changes counts those of the failures, and notifications all of them, even across the
	// sets.
	changes, notifications *atomic.Uint64
	retention              time.Duration
}

type id struct{ receiver, channel string }

type entry struct {
	sender
	settings any
	counters *counters
	last     *last
	events   *events
}

type counters struct{ sent, failed, failedRequests atomic.Uint64 }

// attempt tries to send a notification once. It may be called again if it fails.
type attempt func(ctx context.Context) error

// sender prepares the content of a notification.
type sender interface {
	prepare(m *message) (attempt, error)
}

// New prepares the channels. It fails if the TLS settings cannot be read. The counters
// of the previous set, if any, go on.
func New(c *alertmanager.Config, options Options, previous *Set) (*Set, error) {
	template := *c.Template
	template.ExternalURL = options.ExternalURL
	s := &Set{template: &template, log: options.Log, agent: "bealerted/" + options.Version, channels: map[id]*entry{}, changes: &atomic.Uint64{}, notifications: &atomic.Uint64{}, retention: options.Retention}
	if previous != nil {
		s.changes, s.notifications = previous.changes, previous.notifications
	}
	var errs []error
	for _, receiver := range c.Receivers {
		for _, channel := range receiver.Channels() {
			key := id{receiver.Name, channel.String()}
			sender, err := newSender(channel, s.agent)
			if err != nil {
				errs = append(errs, fmt.Errorf("receiver %q: %s: %w", key.receiver, key.channel, err))
				continue
			}
			e := &entry{sender, channel.Config, &counters{}, &last{changes: s.changes}, &events{}}
			if previous != nil && previous.channels[key] != nil {
				old := previous.channels[key]
				e.counters, e.events = old.counters, old.events
				if reflect.DeepEqual(e.settings, old.settings) { // Otherwise an error may be solved.
					e.last = old.last
				}
			}
			s.order = append(s.order, key)
			s.channels[key] = e
		}
	}
	return s, errors.Join(errs...)
}

func newSender(channel alertmanager.Channel, agent string) (sender, error) {
	switch c := channel.Config.(type) {
	case alertmanager.Discord:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return discord{c, p} })
	case alertmanager.Email:
		return email{c}, nil
	case alertmanager.Incidentio:
		return withClient(c.HTTP, agent, c.Timeout, func(p poster) sender { return incidentio{c, p} })
	case alertmanager.Jira:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return jira{c, p} })
	case alertmanager.Mattermost:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return mattermost{c, p} })
	case alertmanager.MSTeams:
		return withClient(c.HTTP, agent, 0, func(p poster) sender {
			if channel.Type == "msteamsv2" {
				return teamsWorkflow{c, p}
			}
			return teamsConnector{c, p}
		})
	case alertmanager.Opsgenie:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return opsgenie{c, p} })
	case alertmanager.PagerDuty:
		return withClient(c.HTTP, agent, c.Timeout, func(p poster) sender { return pagerDuty{c, p} })
	case alertmanager.Pushover:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return pushover{c, p} })
	case alertmanager.RocketChat:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return rocketChat{c, p} })
	case alertmanager.Slack:
		return withClient(c.HTTP, agent, c.Timeout, func(p poster) sender { return slack{c, p} })
	case alertmanager.SNS:
		return newSNS(c)
	case alertmanager.Telegram:
		return withClient(c.HTTP, agent, c.Timeout, func(p poster) sender { return telegram{c, p} })
	case alertmanager.VictorOps:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return victorOps{c, p} })
	case alertmanager.Webex:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return webex{c, p} })
	case alertmanager.Webhook:
		return withClient(c.HTTP, agent, c.Timeout, func(p poster) sender {
			if c.HTTP.FollowRedirects {
				// Some programs, such as Google Apps Script, answer so once they have the message.
				p.client.CheckRedirect = checkRedirect(http.StatusFound, http.StatusSeeOther)
			}
			return webhook{c, p}
		})
	case alertmanager.WeChat:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return &weChat{WeChat: c, poster: p} })
	case alertmanager.Apprise:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return apprise{c, p} })
	case alertmanager.DingTalk:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return dingTalk{c, p} })
	case alertmanager.Feishu:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return feishu{c, p} })
	case alertmanager.GoogleChat:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return googleChat{c, p} })
	case alertmanager.Gotify:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return gotify{c, p} })
	case alertmanager.Line:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return line{c, p} })
	case alertmanager.Matrix:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return matrix{c, p} })
	case alertmanager.NextcloudTalk:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return nextcloudTalk{c, p} })
	case alertmanager.Ntfy:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return ntfy{c, p} })
	case alertmanager.Signal:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return signal{c, p} })
	case alertmanager.SMS:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return sms{c, p} })
	case alertmanager.Zulip:
		return withClient(c.HTTP, agent, 0, func(p poster) sender { return zulip{c, p} })
	}
	return nil, fmt.Errorf("the channel %s is not supported", channel.Type)
}

// ExternalURL returns the address of bealerted in the messages.
func (s *Set) ExternalURL() *url.URL { return s.template.ExternalURL }

// Send sends a notification, and tries again until the context is done or the server
// refuses it.
func (s *Set) Send(ctx context.Context, n dispatch.Notification) error {
	key := id{n.Receiver, n.Channel.String()}
	channel := s.channels[key]
	if channel == nil {
		return errors.New("unknown channel")
	}
	log := s.log.With("receiver", key.receiver, "channel", key.channel, "group", n.GroupKey)
	if n.FallbackFor != "" {
		log = log.With("fallback_for", n.FallbackFor)
	}
	var (
		m   *message
		err error
	)
	if n.Summary != nil {
		channel, m, err = s.summary(channel, n, log)
	} else if channel, n, err = s.marked(channel, n); err == nil {
		m = newMessage(s.template, n, log)
	}
	if err != nil {
		return err
	}
	attempts, problem, err := channel.deliver(ctx, m)
	switch {
	case err == nil:
		channel.counters.sent.Add(1)
		channel.last.success()
		log.Info("notification sent", "reason", string(n.Reason), "alerts", len(n.Alerts), "attempts", attempts)
	case !errors.Is(ctx.Err(), context.Canceled): // It is not a reload.
		channel.counters.failed.Add(1)
		channel.last.failure(err)
		problem = err
	default:
		return err
	}
	if s.retention > 0 {
		var one *Failure
		if problem != nil {
			one = &Failure{At: time.Now().Round(0), Error: problem.Error(), Lost: err != nil, Attempts: attempts, Labels: n.GroupLabels, Alerts: len(n.Alerts)}
		}
		channel.events.add(err == nil, one, s.retention)
		s.notifications.Add(1)
		if one != nil {
			s.changes.Add(1)
		}
	}
	return err
}

// deliver returns the number of attempts and the error of the last one that failed, even if the
// next one succeeded.
func (e *entry) deliver(ctx context.Context, m *message) (attempts int, problem, err error) {
	try, err := e.prepare(m)
	if m.err != nil {
		return 0, nil, m.err
	}
	if err != nil {
		return 0, nil, err
	}
	// abandon ends the attempts. If some recipients have the message, it is not a failure: the
	// others would receive it again.
	abandon := func(err error) (int, error, error) {
		if errors.As(err, new(*partial)) && !errors.Is(ctx.Err(), context.Canceled) {
			m.log.Error("some recipients did not receive the notification", "error", err)
			return attempts, err, nil
		}
		return attempts, nil, err
	}
	var last error
	wait := firstRetry
	for attempts = 1; ; attempts++ {
		err := try(ctx)
		if err == nil {
			return attempts, last, nil
		}
		e.counters.failedRequests.Add(1)
		if ctx.Err() == nil { // The attempts may last: do not wait for the last one to show it.
			e.last.failure(err)
		}
		if m.once && uncertain(err) {
			return abandon(fmt.Errorf("%w (attempts: %d)", err, attempts))
		}
		if ctx.Err() != nil && last != nil {
			err = last // It tells more than the end of the time.
		}
		failed := fmt.Errorf("%w (attempts: %d)", err, attempts)
		var f *failure
		known := errors.As(err, &f)
		if known && f.permanent || ctx.Err() != nil {
			return abandon(failed)
		}
		delay := wait
		if known {
			delay = max(delay, f.after)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			return abandon(failed)
		}
		if last == nil || last.Error() != err.Error() {
			m.log.Warn("notification not sent, trying again", "error", err, "retry_in", delay)
		}
		last = err
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return abandon(failed)
		}
		wait = min(wait*3/2, lastRetry)
	}
}

// failure is an error of a server. Other errors are temporary.
type failure struct {
	error
	// permanent means that the same request will fail again.
	permanent bool
	// uncertain means that the message may be sent despite the error.
	uncertain bool
	// after is the minimum wait before the next attempt.
	after time.Duration
}

func (f *failure) Unwrap() error { return f.error }

// partial is a failure for some recipients only.
type partial struct{ error }

func (p *partial) Unwrap() error { return p.error }

// unsent is an error before the message left: nobody has it.
type unsent struct{ error }

func (u *unsent) Unwrap() error { return u.error }

// uncertain tells whether the message may be sent despite an error. This is the case unless the
// server said the opposite, or was never reached.
func uncertain(err error) bool {
	var f *failure
	switch {
	case err == nil || errors.As(err, new(*unsent)):
		return false
	case errors.As(err, &f):
		return f.uncertain
	}
	return true
}

func permanent(err error) error { return &failure{error: err, permanent: true} }

// Status describes the notifications of a channel since the start of the program.
type Status struct {
	Receiver, Channel string
	// Sent and Failed count notifications, FailedRequests the attempts that failed.
	Sent, Failed, FailedRequests uint64
	// LastSent is zero if nothing was sent since the start or a change of the settings.
	LastSent time.Time
	// LastError is empty if the last attempt succeeded. It may name a server, without
	// the rest of its address, which may be a secret.
	LastError   string
	LastErrorAt time.Time
	// Failures are the recent ones, the oldest first.
	Failures []Failure
	// Hours has the recent numbers of notifications, the oldest first.
	Hours []Hour
}

// Recent adds up the notifications since a time.
func (s Status) Recent(since time.Time) (sent, lost int) {
	for _, h := range s.Hours {
		if h.At.Add(time.Hour).After(since) {
			sent += h.Sent
			lost += h.Lost
		}
	}
	return sent, lost
}

// Status returns the state of the channels.
func (s *Set) Status() []Status {
	list := make([]Status, len(s.order))
	for i, key := range s.order {
		c, l := s.channels[key].counters, s.channels[key].last
		l.mu.Lock()
		list[i] = Status{key.receiver, key.channel, c.sent.Load(), c.failed.Load(), c.failedRequests.Load(), l.sentAt, l.err, l.failedAt, nil, nil}
		l.mu.Unlock()
		if s.retention > 0 {
			list[i].Failures, list[i].Hours = s.channels[key].events.recent(s.retention)
		}
	}
	return list
}
