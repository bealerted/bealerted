package watch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/bealerted/bealerted/internal/httpclient"
)

// maxResponse is far more than the alerts of a large server.
const maxResponse = 256 << 20

// The states of an alert, from the most important one.
const (
	firing    = "firing"
	silenced  = "silenced"
	inhibited = "inhibited"
	muted     = "muted"
)

var states = []string{firing, silenced, inhibited, muted}

// Source reads the alerts of a server, and changes its silences. The watcher protects its
// result.
type Source struct {
	server  Server
	clients []*httpclient.Client
	// used is the instance that answered last.
	used atomic.Int32
	// wake asks for a read now. The channel that it carries is closed once it is done.
	wake   chan chan struct{}
	result result
}

// answer is what a server tells.
type answer struct {
	version string
	alerts  []sourceAlert
	// silences are those that are not over. The server has none if it only evaluates rules.
	silences   []ServerSilence
	canSilence bool
	// unsure are the rules, by group and name, without a result now: the alerts that are missing may still fire.
	unsure map[ruleName]bool
	// Other servers can refresh while this answer stays the same. Keep its merge
	// keys until the answer is replaced.
	alertKeys   []alertKey
	silenceKeys []string
}

type ruleName struct{ group, name string }

// old tells whether the rule of an alert has no result now.
func (a *answer) old(one *sourceAlert) bool {
	// The label may have been changed by the rule: then only the name counts.
	rule := ruleName{one.labels["alertgroup"], one.labels["alertname"]}
	return a.unsure[rule] || rule.group == "" && a.unsure[ruleName{name: rule.name}]
}

// keep adds the alerts of the previous answer that this one cannot tell. A server that only evaluates rules has no
// alert after a restart, until the first evaluation of each group. It still has those of a rule that fails later, as
// they were before.
func (a *answer) keep(previous []sourceAlert) {
	if len(a.unsure) == 0 {
		return
	}
	known := map[string]bool{}
	for i := range a.alerts {
		known[a.alerts[i].mergeKey().labels] = true
		a.alerts[i].kept = a.old(&a.alerts[i])
	}
	for i := range previous {
		old := previous[i]
		if !a.old(&old) {
			continue
		}
		if key := old.mergeKey(); !known[key.labels] {
			old.kept = true
			a.alerts = append(a.alerts, old)
			if a.alertKeys != nil {
				a.alertKeys = append(a.alertKeys, key)
			}
		}
	}
}

// result is what is known of a server.
type result struct {
	answer
	// askedAt is when the read of the alerts started, and readAt when they were read. They are zero if they never
	// were.
	askedAt, readAt time.Time
	// err is the error of the last attempt, since failedAt.
	err      string
	failedAt time.Time
	failures uint64
}

type sourceAlert struct {
	labels, annotations map[string]string
	startsAt            time.Time
	link, state         string
	receivers           []string
	silences            []Silence
	// intervals are the time intervals that mute the alert, and inhibitors the alerts.
	intervals, inhibitors []string
	// kept tells that it comes from an older evaluation: its rule has no result now.
	kept bool
}

// Silence mutes an alert. Only its identifier is always known.
type Silence struct {
	ID        string    `json:"id"`
	CreatedBy string    `json:"createdBy"`
	Comment   string    `json:"comment"`
	EndsAt    time.Time `json:"endsAt,omitzero"`
}

// NewSource returns a server to send requests to. It fails if its certificates cannot be read.
func NewSource(server Server) (*Source, error) {
	s := &Source{server: server, wake: make(chan chan struct{})}
	for _, address := range server.Addresses {
		c := server.Connection
		c.URL = address
		if address.Scheme != "https" {
			c.TLS = httpclient.TLS{} // It is only for the others.
		}
		client, err := httpclient.New(c)
		if err != nil {
			return nil, fmt.Errorf("server %q: %w", server.Name, err)
		}
		s.clients = append(s.clients, client)
	}
	return s, nil
}

// Name is the one of the configuration.
func (s *Source) Name() string { return s.server.Name }

// read asks the instance that answered last, then the others if it fails: they have the same
// alerts.
func (s *Source) read(ctx context.Context) (answer, error) {
	var errs []error
	used := int(s.used.Load())
	for i := range s.clients {
		n := (used + i) % len(s.clients)
		a, err := readAlerts(ctx, s.clients[n])
		if err == nil {
			s.used.Store(int32(n)) //nolint:gosec // There are a few of them.
			return a, nil
		}
		if len(s.clients) > 1 {
			err = fmt.Errorf("address %d: %w", n+1, err)
		}
		errs = append(errs, err)
		if ctx.Err() != nil {
			break
		}
	}
	texts := make([]string, len(errs))
	for i, err := range errs {
		texts[i] = err.Error()
	}
	return answer{}, errors.New(OneLine(strings.Join(texts, "; ")))
}

// OneLine replaces what is not a visible character, for the texts of a server in the log or on a
// page.
func OneLine(text string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, strings.ReplaceAll(text, "\n", " ")) // Not needed, but CodeQL does not understand the function above.
}

// ErrNotFound tells that a server does not have an address of the API.
var ErrNotFound = errors.New("not found")

func get(ctx context.Context, client *httpclient.Client, path string, query url.Values, answer any) error {
	return do(ctx, client, httpclient.Request{Method: http.MethodGet, Path: path, Query: query}, answer)
}

// do sends a request. The answer may be nil.
func do(ctx context.Context, client *httpclient.Client, request httpclient.Request, answer any) error {
	request.MaxResponse = maxResponse
	response, err := client.Do(ctx, request)
	switch {
	case err != nil:
		if dial := (*net.OpError)(nil); errors.As(err, &dial) && dial.Op == "dial" {
			return err
		}
		return &lost{err}
	case response.StatusCode == http.StatusBadGateway || response.StatusCode == http.StatusGatewayTimeout: // A proxy waited for it.
		return &lost{response.Error()}
	case response.StatusCode == http.StatusServiceUnavailable && cutByProxy(response.Body):
		return &lost{response.Error()}
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusNotImplemented: // Alertmanager uses both.
		return ErrNotFound
	case response.StatusCode == http.StatusUnauthorized:
		return errors.New("it refuses the password or the token: check basic_auth or bearer_token")
	case response.StatusCode/100 == 3:
		return errors.New("it redirects to another address: use the final one")
	case response.StatusCode != http.StatusOK:
		return response.Error()
	case answer != nil && json.Unmarshal(response.Body, answer) != nil:
		return errOther
	}
	return nil
}

// cutByProxy recognises the 503 of Envoy, and of Istio, when the server closed the connection: it may have
// received the request, unless the connection itself failed. With another 503, no server was asked.
func cutByProxy(body []byte) bool {
	text := string(body)
	return strings.Contains(text, "disconnect/reset before headers") && !strings.Contains(text, "connection failure")
}

var errOther = errors.New("it does not answer like bealerted or an Alertmanager: check its address")

// readAlerts reads the alerts that fire on a bealerted, whether it notifies or only evaluates
// rules, or on an Alertmanager.
func readAlerts(ctx context.Context, client *httpclient.Client) (a answer, err error) {
	var own struct {
		Version string `json:"version"`
		// Another program would not have this field.
		Notifications *bool `json:"notifications"`
	}
	switch err := get(ctx, client, "/api/bealerted/v1/status", nil, &own); {
	case err == nil && own.Notifications == nil:
		return a, errOther
	case err == nil:
		a.version = "bealerted " + own.Version
		if !*own.Notifications {
			a.alerts, a.unsure, err = readRuleAlerts(ctx, client)
			return a, err
		}
	case errors.Is(err, ErrNotFound):
		var other struct {
			VersionInfo struct{ Version, Revision string }
		}
		if err := get(ctx, client, "/api/v2/status", nil, &other); errors.Is(err, ErrNotFound) {
			return a, errOther
		} else if err != nil {
			return a, err
		}
		a.version = "Alertmanager " + cmp.Or(other.VersionInfo.Version, "of an unknown version")
		if other.VersionInfo.Revision == "" { // Before 0.7.0, only this differs.
			a.version = "bealerted " + other.VersionInfo.Version
		}
	default:
		return a, err
	}
	a.canSilence = true
	if err = get(ctx, client, "/api/v2/silences", url.Values{"expired": {"false"}}, &a.silences); err == nil {
		// Some servers do not know this parameter.
		a.silences = slices.DeleteFunc(a.silences, func(s ServerSilence) bool { return s.Status.State == "expired" })
		a.alerts, err = readReceivedAlerts(ctx, client, a.silences)
	}
	if errors.Is(err, ErrNotFound) {
		err = errOther
	}
	return a, err
}

// readRuleAlerts reads the alerts of a bealerted that only evaluates rules, and which rules have no result now.
func readRuleAlerts(ctx context.Context, client *httpclient.Client) ([]sourceAlert, map[ruleName]bool, error) {
	var rules struct {
		Data struct {
			Groups []struct {
				Name  string
				Rules []struct{ Name, Health string }
			}
		}
	}
	// Before the alerts: a rule that has its first result in the meantime is only unsure for one more read.
	if err := get(ctx, client, "/api/v1/rules", url.Values{"type": {"alert"}, "exclude_alerts": {"true"}}, &rules); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, nil, err
	}
	unsure := map[ruleName]bool{}
	for _, group := range rules.Data.Groups {
		for _, rule := range group.Rules {
			if rule.Health != "ok" {
				unsure[ruleName{group.Name, rule.Name}], unsure[ruleName{name: rule.Name}] = true, true
			}
		}
	}
	var answer struct {
		Data struct {
			Alerts []struct {
				Labels, Annotations map[string]string
				State               string
				ActiveAt            time.Time
			}
		}
	}
	if err := get(ctx, client, "/api/v1/alerts", nil, &answer); err != nil {
		return nil, nil, err
	}
	if answer.Data.Alerts == nil {
		return nil, nil, errOther
	}
	var list []sourceAlert
	for _, a := range answer.Data.Alerts {
		if a.State == firing {
			list = append(list, sourceAlert{labels: a.Labels, annotations: a.Annotations, startsAt: a.ActiveAt, state: firing})
		}
	}
	return list, unsure, nil
}

// readReceivedAlerts reads the alerts of an Alertmanager, or of a bealerted that notifies.
func readReceivedAlerts(ctx context.Context, client *httpclient.Client, silences []ServerSilence) ([]sourceAlert, error) {
	type name struct{ Name string }
	// Only the groups tell which alerts a time interval mutes.
	var groups []struct {
		Receiver name
		Alerts   []struct {
			Labels, Annotations       map[string]string
			StartsAt                  time.Time
			GeneratorURL, Fingerprint string
			Receivers                 []name
			Status                    struct{ SilencedBy, InhibitedBy, MutedBy []string }
		}
	}
	if err := get(ctx, client, "/api/v2/alerts/groups", nil, &groups); err != nil {
		return nil, err
	}
	if groups == nil {
		return nil, errOther
	}
	known := make(map[string]Silence, len(silences))
	for _, s := range silences {
		known[s.ID] = Silence{s.ID, s.CreatedBy, s.Comment, s.EndsAt}
	}
	// Reserve one slot per fingerprint in first-seen order, even across groups.
	found := map[string]int{}
	for _, group := range groups {
		for i := range group.Alerts {
			id := group.Alerts[i].Fingerprint
			if _, ok := found[id]; !ok {
				found[id] = len(found)
			}
		}
	}
	list := make([]sourceAlert, len(found))
	for _, group := range groups {
		for _, a := range group.Alerts {
			one := &list[found[a.Fingerprint]]
			if one.state == "" {
				*one = sourceAlert{labels: a.Labels, annotations: a.Annotations, startsAt: a.StartsAt, link: a.GeneratorURL, state: muted, inhibitors: a.Status.InhibitedBy}
				for _, r := range a.Receivers {
					one.receivers = append(one.receivers, r.Name)
				}
				slices.Sort(one.receivers)
				one.receivers = slices.Compact(one.receivers)
				for _, id := range a.Status.SilencedBy {
					s := known[id]
					s.ID = id // It may be newer than the list, which was read before.
					one.silences = append(one.silences, s)
				}
			}
			switch {
			case len(a.Status.SilencedBy) > 0:
				one.state = silenced
			case len(a.Status.InhibitedBy) > 0:
				one.state = inhibited
			case len(a.Status.MutedBy) == 0:
				one.state = firing // A receiver gets it, even if a time interval stops others.
			}
			one.intervals = append(one.intervals, a.Status.MutedBy...)
		}
	}
	// A source may appear after the alert it inhibits.
	for i := range list {
		a := &list[i]
		for j, id := range a.inhibitors {
			if source, ok := found[id]; ok {
				a.inhibitors[j] = cmp.Or(list[source].labels["alertname"], id)
			}
		}
		for _, texts := range []*[]string{&a.intervals, &a.inhibitors} {
			slices.Sort(*texts)
			*texts = slices.Compact(*texts)
		}
	}
	return list, nil
}
