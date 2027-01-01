package service

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/cluster"
	"github.com/bealerted/bealerted/internal/notify"
	"github.com/bealerted/bealerted/internal/pattern"
)

// maxAlertsBody is the maximum size of a request that sends alerts.
const maxAlertsBody = 32 << 20

// maxLogText is the maximum size of an error of a request in the logs.
const maxLogText = 1000

// alertmanagerAPI adds the API of Alertmanager, version 2.
func (s *Service) alertmanagerAPI(mux *http.ServeMux) {
	if s.dispatcher == nil {
		mux.HandleFunc("/api/v2/", func(w http.ResponseWriter, _ *http.Request) {
			write(w, http.StatusNotFound, "this bealerted only evaluates rules: to receive alerts, its configuration needs route and receivers, or --alertmanager-config a file that has them")
		})
		return
	}
	mux.HandleFunc("GET /api/v2/status", s.alertmanagerStatus)
	if s.cluster != nil {
		mux.Handle("GET "+cluster.Path, s.cluster)
	}
	mux.HandleFunc("GET /api/v2/receivers", s.receivers)
	mux.HandleFunc("GET /api/v2/alerts", s.receivedAlerts)
	mux.HandleFunc("POST /api/v2/alerts", s.receiveAlerts)
	mux.HandleFunc("GET /api/v2/alerts/groups", s.alertGroups)
	mux.HandleFunc("GET /api/v2/silences", s.listSilences)
	mux.HandleFunc("POST /api/v2/silences", s.setSilence)
	mux.HandleFunc("GET /api/v2/silence/{id}", s.getSilence)
	mux.HandleFunc("DELETE /api/v2/silence/{id}", s.expireSilence)
}

// receiveRules stores the alerts of the rules.
func (s *Service) receiveRules(alerts []notify.Alert) {
	for _, err := range s.store.Receive(modelAlerts(alerts), 0) {
		s.log.Error("invalid alert from a rule", "error", err)
	}
}

func modelAlerts(alerts []notify.Alert) []model.Alert {
	list := make([]model.Alert, len(alerts))
	for i, a := range alerts {
		list[i] = model.Alert{
			Labels: labelSet(a.Labels), Annotations: labelSet(a.Annotations),
			StartsAt: a.StartsAt, EndsAt: a.EndsAt, GeneratorURL: a.GeneratorURL,
		}
	}
	return list
}

func labelSet(texts map[string]string) model.LabelSet {
	set := make(model.LabelSet, len(texts))
	for name, value := range texts {
		set[model.LabelName(name)] = model.LabelValue(value)
	}
	return set
}

type postedAlert struct {
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     postedTime        `json:"startsAt"`
	EndsAt       postedTime        `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
}

// postedTime accepts the formats of Alertmanager. An empty text is no time.
type postedTime struct{ time.Time }

// UnmarshalJSON implements json.Unmarshaler.
func (t *postedTime) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil || text == "" {
		return err
	}
	for _, format := range []string{time.RFC3339, "2006-01-02T15:04:05Z0700", "2006-01-02T15:04:05", "2006-01-02 15:04:05", time.DateOnly} {
		if parsed, err := time.Parse(format, text); err == nil {
			t.Time = parsed
			return nil
		}
	}
	return fmt.Errorf("invalid time %q", text)
}

// logText returns the text of a client on a single line, without what exceeds a reasonable
// size: the request may be large.
func logText(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r", ""), "\n", "; ")
	if len(text) > maxLogText {
		text = strings.ToValidUTF8(text[:maxLogText], "") + "..."
	}
	return text
}

func (s *Service) receiveAlerts(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, err error) {
		s.log.Warn("alerts refused", "from", client(r), "error", logText(err.Error()))
		write(w, status, err.Error())
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAlertsBody))
	if err != nil {
		status := http.StatusBadRequest
		if tooLarge := (*http.MaxBytesError)(nil); errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		refuse(status, err)
		return
	}
	var posted []postedAlert
	if err := json.Unmarshal(body, &posted); err != nil {
		refuse(http.StatusBadRequest, fmt.Errorf("invalid alerts: %w", err))
		return
	}
	now := time.Now()
	list := make([]model.Alert, len(posted))
	for i, a := range posted {
		list[i] = model.Alert{
			Labels: labelSet(a.Labels), Annotations: labelSet(a.Annotations),
			StartsAt: a.StartsAt.Time, EndsAt: a.EndsAt.Time, GeneratorURL: a.GeneratorURL,
		}
		if a.EndsAt.IsZero() || a.EndsAt.After(now) {
			s.received.firing.Add(1)
		} else {
			s.received.resolved.Add(1)
		}
	}
	errs := s.store.Receive(list, s.alertmanager().ResolveTimeout)
	s.received.invalid.Add(uint64(len(errs)))
	if len(errs) > 0 {
		refuse(http.StatusBadRequest, errors.Join(errs...))
		return
	}
	w.WriteHeader(http.StatusOK)
}

type name struct {
	Name string `json:"name"`
}

type receivedAlert struct {
	Labels       model.LabelSet `json:"labels"`
	Annotations  model.LabelSet `json:"annotations"`
	StartsAt     time.Time      `json:"startsAt"`
	EndsAt       time.Time      `json:"endsAt"`
	UpdatedAt    time.Time      `json:"updatedAt"`
	Fingerprint  string         `json:"fingerprint"`
	GeneratorURL string         `json:"generatorURL,omitempty"`
	Receivers    []name         `json:"receivers"`
	Status       alertStatus    `json:"status"`
}

type alertStatus struct {
	State       string   `json:"state"`
	SilencedBy  []string `json:"silencedBy"`
	InhibitedBy []string `json:"inhibitedBy"`
	MutedBy     []string `json:"mutedBy"`
}

// mutedBy tells what mutes an alert, except time intervals, which depend on the route.
func (s *Service) mutedBy(a *alert.Alert) alertStatus {
	now := time.Now()
	status := alertStatus{State: "active", SilencedBy: s.silences.MutedBy(a.Labels, now), InhibitedBy: s.inhibitor.MutedBy(a.Labels, now), MutedBy: []string{}}
	if len(status.SilencedBy) > 0 || len(status.InhibitedBy) > 0 {
		status.State = "suppressed"
	}
	// They are lists for the clients, even empty.
	status.SilencedBy, status.InhibitedBy = append([]string{}, status.SilencedBy...), append([]string{}, status.InhibitedBy...)
	return status
}

// newReceivedAlert describes an alert. The time intervals that mute it are added to its
// status.
func newReceivedAlert(a *alert.Alert, status alertStatus, receivers, mutedBy []string) receivedAlert {
	r := receivedAlert{
		Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, EndsAt: a.EndsAt, UpdatedAt: a.UpdatedAt,
		Fingerprint: a.Fingerprint().String(), GeneratorURL: a.GeneratorURL, Receivers: []name{},
		Status: status,
	}
	if r.Annotations == nil {
		r.Annotations = model.LabelSet{}
	}
	for _, receiver := range receivers {
		r.Receivers = append(r.Receivers, name{receiver})
	}
	if len(mutedBy) > 0 {
		r.Status.State, r.Status.MutedBy = "suppressed", mutedBy
	}
	return r
}

// alertQuery is the filter of a request.
type alertQuery struct {
	active, silenced, inhibited, muted bool
	filter                             *timedFilter
	receiver                           func(name string) bool
}

// timedFilter stops after a while: each label of thousands of alerts is compared with the expressions of
// a request.
type timedFilter struct {
	labels.Matchers
	spent time.Duration
}

const maxFilterTime = 2 * time.Second

var errSlowFilter = errors.New("invalid filter: it takes too long, are its regular expressions too large?")

func (f *timedFilter) matches(set model.LabelSet) bool {
	if len(f.Matchers) == 0 {
		return true
	}
	if f.late() {
		return false
	}
	start := time.Now()
	matches := f.Matches(set)
	f.spent += time.Since(start)
	return matches
}

func (f *timedFilter) late() bool { return f.spent > maxFilterTime }

// selector returns a function that tells whether an alert is selected, and keeps its
// status.
func (s *Service) selector(q alertQuery, statuses map[model.Fingerprint]alertStatus) func(a *alert.Alert) bool {
	return func(a *alert.Alert) bool {
		if !q.filter.matches(a.Labels) {
			return false
		}
		status, known := statuses[a.Fingerprint()]
		if !known {
			status = s.mutedBy(a)
			statuses[a.Fingerprint()] = status
		}
		return (q.active || status.State != "active") && (q.silenced || len(status.SilencedBy) == 0) && (q.inhibited || len(status.InhibitedBy) == 0)
	}
}

func newAlertQuery(c *alertmanager.Config, values url.Values) (alertQuery, error) {
	q := alertQuery{active: true, silenced: true, inhibited: true, muted: true}
	var ignored bool
	for param, value := range map[string]*bool{
		"active": &q.active, "muted": &q.muted, "silenced": &q.silenced, "inhibited": &q.inhibited, "unprocessed": &ignored,
	} {
		text := values.Get(param)
		if text == "" {
			continue
		}
		var err error
		if *value, err = strconv.ParseBool(text); err != nil {
			return q, fmt.Errorf("invalid %s, want true or false", param)
		}
	}
	filter, err := matchers(values["filter"])
	if err != nil {
		return q, fmt.Errorf("invalid filter: %w", err)
	}
	q.filter = &timedFilter{Matchers: filter}
	selected, err := selectReceivers(c, values["receiver_matchers"])
	if err != nil {
		return q, fmt.Errorf("invalid receiver_matchers: %w", err)
	}
	name := values.Get("receiver")
	if err := (&pattern.Budget{Filters: true}).Add("^(?:" + name + ")$"); err != nil {
		return q, fmt.Errorf("invalid receiver: %w", err)
	}
	expression, err := regexp.Compile("^(?:" + name + ")$")
	if err != nil {
		return q, fmt.Errorf("invalid receiver: %w", err)
	}
	q.receiver = func(receiver string) bool {
		_, exists := selected[receiver]
		return exists && (name == "" || expression.MatchString(receiver))
	}
	return q, nil
}

func (s *Service) receivedAlerts(w http.ResponseWriter, r *http.Request) {
	c := s.alertmanager()
	query, err := newAlertQuery(c, r.URL.Query())
	if err != nil {
		write(w, http.StatusBadRequest, err.Error())
		return
	}
	list := []receivedAlert{}
	statuses := map[model.Fingerprint]alertStatus{}
	accept := s.selector(query, statuses)
	for _, a := range s.store.Active() {
		if !accept(a) {
			continue
		}
		var receivers []string
		for _, route := range c.Route.Match(a.Labels) {
			receivers = append(receivers, route.Receiver)
		}
		if slices.ContainsFunc(receivers, query.receiver) {
			list = append(list, newReceivedAlert(a, statuses[a.Fingerprint()], receivers, nil))
		}
	}
	if query.filter.late() {
		write(w, http.StatusBadRequest, errSlowFilter.Error())
		return
	}
	write(w, http.StatusOK, list)
}

func (s *Service) alertGroups(w http.ResponseWriter, r *http.Request) {
	query, err := newAlertQuery(s.alertmanager(), r.URL.Query())
	if err != nil {
		write(w, http.StatusBadRequest, err.Error())
		return
	}
	type item struct {
		Alerts      []receivedAlert `json:"alerts"`
		Labels      model.LabelSet  `json:"labels"`
		Receiver    name            `json:"receiver"`
		RouteLabels model.LabelSet  `json:"routeLabels"`
	}
	statuses := map[model.Fingerprint]alertStatus{}
	groups := s.dispatcher.Groups(query.receiver, s.selector(query, statuses))
	if query.filter.late() {
		write(w, http.StatusBadRequest, errSlowFilter.Error())
		return
	}
	receivers := map[model.Fingerprint][]string{}
	for _, g := range groups {
		for _, a := range g.Alerts {
			receivers[a.Fingerprint()] = append(receivers[a.Fingerprint()], g.Receiver)
		}
	}
	for _, names := range receivers {
		slices.Sort(names)
	}
	list := []item{}
	for _, g := range groups {
		if !query.muted && len(g.MutedBy) > 0 {
			continue
		}
		one := item{Labels: g.Labels, Receiver: name{g.Receiver}, RouteLabels: g.RouteLabels}
		for _, a := range g.Alerts {
			one.Alerts = append(one.Alerts, newReceivedAlert(a, statuses[a.Fingerprint()], receivers[a.Fingerprint()], g.MutedBy))
		}
		list = append(list, one)
	}
	write(w, http.StatusOK, list)
}

func matchers(texts []string) (labels.Matchers, error) {
	var all labels.Matchers
	budget := pattern.Budget{Filters: true}
	for _, text := range texts {
		matcher, err := alertmanager.ParseMatcher(text, &budget)
		if err != nil {
			return nil, err
		}
		all = append(all, matcher)
	}
	return all, nil
}

// selectReceivers returns the labels of the receivers that match, by name. The name is
// one of the labels.
func selectReceivers(c *alertmanager.Config, texts []string) (map[string]map[string]string, error) {
	filter, err := matchers(texts)
	if err != nil {
		return nil, err
	}
	selected := map[string]map[string]string{}
	for _, receiver := range c.Receivers {
		all := map[string]string{"name": receiver.Name}
		maps.Copy(all, receiver.Labels)
		if filter.Matches(labelSet(all)) {
			selected[receiver.Name] = all
		}
	}
	return selected, nil
}

func (s *Service) receivers(w http.ResponseWriter, r *http.Request) {
	c := s.alertmanager()
	selected, err := selectReceivers(c, r.URL.Query()["receiver_matchers"])
	if err != nil {
		write(w, http.StatusBadRequest, "invalid receiver_matchers: "+err.Error())
		return
	}
	type item struct {
		name
		Labels map[string]string `json:"labels"`
	}
	list := []item{}
	for _, receiver := range c.Receivers {
		if all, ok := selected[receiver.Name]; ok {
			list = append(list, item{name{receiver.Name}, all})
		}
	}
	write(w, http.StatusOK, list)
}

func (s *Service) alertmanagerStatus(w http.ResponseWriter, _ *http.Request) {
	write(w, http.StatusOK, map[string]any{
		"cluster": s.clusterStatus(),
		"versionInfo": map[string]string{
			"version": s.options.Version, "goVersion": runtime.Version(), "revision": "", "branch": "", "buildUser": "", "buildDate": "",
		},
		// The clients expect this field.
		"config": map[string]string{"original": "# bealerted does not show its configuration, which may hold secrets.\n"},
		"uptime": s.startedAt,
	})
}

// client returns the address of a client for the logs. A Unix socket gives none.
func client(r *http.Request) string {
	if r.RemoteAddr == "" || r.RemoteAddr == "@" {
		return "socket"
	}
	return r.RemoteAddr
}
