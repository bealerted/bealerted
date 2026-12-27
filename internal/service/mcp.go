package service

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/mcp"
)

const (
	// assistantPage is how many items an assistant gets, unless it asks for another number.
	assistantPage = 50
	maxAssistant  = 200
	// maxAssistantSilence is long enough for an incident: a longer one deserves a person.
	maxAssistantSilence = 24 * time.Hour
)

// assistants answers to the AI assistants. Their tools call next, which checks the rights.
func (s *Service) assistants(next http.Handler) http.Handler {
	return s.feature(config.MCP, http.StatusNotFound, mcp.Handler(mcp.Options{
		Program: program, Version: s.options.Version, API: next, Log: s.log,
		Instructions: "bealerted evaluates alerting rules, and notifies people of the alerts. A filter is a matcher such as severity=\"critical\", team!=\"db\" or host=~\"web.*\". Times are like 2026-01-31T08:00:00Z.",
		Allowed: func() []string {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.config == nil {
				return nil
			}
			return s.config.Settings.AssistantChanges
		},
		Tools: []mcp.Tool{
			mcp.Read("list_alerts", "The alerts that fire now, with their labels, since when, who is notified, and whether something mutes them.", listAlerts),
			mcp.Read("alert_history", "The alerts of the past and those that still fire, the most recent first: when they started and ended, and who was notified. To know whether a problem already happened, filter by alertname.", alertHistory),
			mcp.Read("list_silences", "The silences, which mute the alerts that match them, with who created them and why.", listSilences),
			mcp.Read("list_rules", "The alerting and recording rules, with their expression, their state and their last error.", listRules),
			mcp.Read("who_is_notified", "Who would be notified of an alert with some labels, now or at another time, and what would mute it. Nothing is sent.", whoIsNotified),
			mcp.Read("get_status", "Whether bealerted works: its version, its last reload, the health of the data sources, and the receivers in error.", getStatus),
			mcp.Read("noisy_alerts", "The alerts to improve, from the history: those that fire the most, those that end at once, and those that have been firing for 7 days or more. Each one has suggestions, such as a longer for, with how many alerts it would have avoided. Durations are in seconds.", noisyAlerts),
			mcp.Read("list_changes", "The audit log: which person changed what, and when, such as who created or ended a silence.", listChanges),
			mcp.Change(config.CreateSilence, "Mutes the alerts that match all the matchers, for 24 hours at most: nobody is notified of them. Only do it if the person asks for it, and tell them which alerts it mutes.", createSilence),
			mcp.Change(config.EndSilence, "Ends a silence now: its alerts notify people again. Only do it if the person asks for it.", endSilence),
		},
	}))
}

func pageOf(limit int) (int, error) {
	switch {
	case limit == 0:
		return assistantPage, nil
	case limit < 0 || limit > maxAssistant:
		return 0, fmt.Errorf("invalid limit, want a number from 1 to %d", maxAssistant)
	}
	return limit, nil
}

// part is the start of a list, which tells how long it is.
type part[T any] struct {
	Total int `json:"total"`
	Items []T `json:"items"`
}

func partOf[T any](list []T, limit int) (any, error) {
	limit, err := pageOf(limit)
	if err != nil {
		return nil, err
	}
	return part[T]{len(list), append([]T{}, list[:min(limit, len(list))]...)}, nil
}

type listAlertsInput struct {
	Filters  []string `json:"filters,omitempty" jsonschema:"matchers that the labels must all match, such as severity=\"critical\""`
	Receiver string   `json:"receiver,omitempty" jsonschema:"only the alerts of this receiver"`
	State    string   `json:"state,omitempty" jsonschema:"active or muted; both by default"`
	Limit    int      `json:"limit,omitempty" jsonschema:"number of alerts, 50 by default and 200 at most"`
}

type assistantAlert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	State       string            `json:"state"`
	StartsAt    time.Time         `json:"startsAt"`
	// Receivers are those that are notified, and MutedReceivers those that a time interval mutes.
	Receivers      []string `json:"receivers,omitempty"`
	MutedReceivers []string `json:"mutedReceivers,omitempty"`
	SilencedBy     []string `json:"silencedBy,omitempty"`
	InhibitedBy    []string `json:"inhibitedBy,omitempty"`
	Value          string   `json:"value,omitempty"`
}

func listAlerts(api *mcp.API, in listAlertsInput) (any, error) {
	if in.State != "" && in.State != "active" && in.State != "muted" {
		return nil, errors.New("invalid state, want active or muted")
	}
	query := url.Values{"filter": in.Filters}
	if in.Receiver != "" {
		query.Set("receiver", regexp.QuoteMeta(in.Receiver))
	}
	// Only the groups tell which alerts a time interval mutes.
	var groups []struct {
		Receiver struct{ Name string }
		Alerts   []struct {
			Labels, Annotations map[string]string
			StartsAt            time.Time
			Fingerprint         string
			Status              struct{ SilencedBy, InhibitedBy, MutedBy []string }
		}
	}
	err := api.Get("/api/v2/alerts/groups", query, &groups)
	if refused := (*mcp.Error)(nil); errors.As(err, &refused) && refused.Status == http.StatusNotFound {
		return listRuleAlerts(api, in)
	}
	if err != nil {
		return nil, err
	}
	found := map[string]*assistantAlert{}
	for _, group := range groups {
		for _, a := range group.Alerts {
			one := found[a.Fingerprint]
			if one == nil {
				one = &assistantAlert{Labels: a.Labels, Annotations: a.Annotations, State: "muted", StartsAt: a.StartsAt, SilencedBy: a.Status.SilencedBy, InhibitedBy: a.Status.InhibitedBy}
				found[a.Fingerprint] = one
			}
			switch {
			case len(a.Status.MutedBy) > 0:
				one.MutedReceivers = append(one.MutedReceivers, group.Receiver.Name)
			case len(a.Status.SilencedBy)+len(a.Status.InhibitedBy) == 0:
				one.State = "active" // One receiver is enough.
				one.Receivers = append(one.Receivers, group.Receiver.Name)
			}
		}
	}
	var list []assistantAlert
	for _, a := range found {
		if in.State == "" || in.State == a.State {
			slices.Sort(a.Receivers)
			slices.Sort(a.MutedReceivers)
			a.Receivers, a.MutedReceivers = slices.Compact(a.Receivers), slices.Compact(a.MutedReceivers)
			list = append(list, *a)
		}
	}
	slices.SortFunc(list, func(a, b assistantAlert) int {
		return cmp.Or(b.StartsAt.Compare(a.StartsAt), strings.Compare(fmt.Sprint(a.Labels), fmt.Sprint(b.Labels)))
	})
	return partOf(list, in.Limit)
}

// listRuleAlerts is for a bealerted that only evaluates rules: something else notifies people.
func listRuleAlerts(api *mcp.API, in listAlertsInput) (any, error) {
	if in.Receiver != "" || in.State != "" {
		return nil, errors.New("this bealerted only evaluates rules: it knows neither the receivers nor what is muted")
	}
	filter, err := matchers(in.Filters)
	if err != nil {
		return nil, fmt.Errorf("invalid filter: %w", err)
	}
	var answer struct{ Data struct{ Alerts []apiAlert } }
	if err := api.Get("/api/v1/alerts", nil, &answer); err != nil {
		return nil, err
	}
	var list []assistantAlert
	for _, a := range answer.Data.Alerts {
		if a.State == "firing" && matchesAll(filter, a.Labels) {
			list = append(list, assistantAlert{Labels: a.Labels, Annotations: a.Annotations, State: "active", StartsAt: a.ActiveAt, Value: a.Value})
		}
	}
	return partOf(list, in.Limit)
}

func matchesAll(filter []*labels.Matcher, set map[string]string) bool {
	for _, m := range filter {
		if !m.Matches(set[m.Name]) {
			return false
		}
	}
	return true
}

type historyInput struct {
	Filters []string `json:"filters,omitempty" jsonschema:"matchers that the labels must all match, such as alertname=\"DiskFull\""`
	Words   []string `json:"words,omitempty" jsonschema:"texts that must all be in the labels or the annotations"`
	State   string   `json:"state,omitempty" jsonschema:"firing or resolved; both by default"`
	From    string   `json:"from,omitempty" jsonschema:"only the alerts that still fired at this time, or later"`
	To      string   `json:"to,omitempty" jsonschema:"only the alerts that started before this time"`
	Limit   int      `json:"limit,omitempty" jsonschema:"number of alerts, 50 by default and 200 at most"`
	Cursor  string   `json:"cursor,omitempty" jsonschema:"the next of the previous answer, to continue it with the same arguments"`
}

func alertHistory(api *mcp.API, in historyInput) (any, error) {
	limit, err := pageOf(in.Limit)
	if err != nil {
		return nil, err
	}
	var answer any
	err = api.Get("/api/bealerted/v1/history", queryOf(map[string]string{"state": in.State, "from": in.From, "to": in.To, "cursor": in.Cursor, "limit": strconv.Itoa(limit)},
		map[string][]string{"filter": in.Filters, "word": in.Words}), &answer)
	return answer, err
}

// queryOf leaves out what is not given.
func queryOf(texts map[string]string, lists map[string][]string) url.Values {
	query := url.Values{}
	for name, text := range texts {
		if text != "" {
			query.Set(name, text)
		}
	}
	for name, list := range lists {
		query[name] = list
	}
	return query
}

type listSilencesInput struct {
	Filters []string `json:"filters,omitempty" jsonschema:"only the silences that have these matchers"`
	Expired bool     `json:"expired,omitempty" jsonschema:"also those that ended in the last days"`
	Limit   int      `json:"limit,omitempty" jsonschema:"number of silences, 50 by default and 200 at most"`
}

func listSilences(api *mcp.API, in listSilencesInput) (any, error) {
	query := url.Values{"filter": in.Filters, "expired": {strconv.FormatBool(in.Expired)}}
	var list []apiSilence
	if err := api.Get("/api/v2/silences", query, &list); err != nil {
		return nil, err
	}
	return partOf(list, in.Limit)
}

type listRulesInput struct {
	Name    string `json:"name,omitempty" jsonschema:"only the rules whose name contains this text"`
	Problem bool   `json:"problem,omitempty" jsonschema:"only the rules whose last evaluation failed, or that no longer find their data"`
	Limit   int    `json:"limit,omitempty" jsonschema:"number of rules, 50 by default and 200 at most"`
}

type assistantRule struct {
	Group       string            `json:"group"`
	Name        string            `json:"name"`
	Type        string            `json:"type"`
	Query       string            `json:"query"`
	Duration    float64           `json:"forSeconds,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	State       string            `json:"state,omitempty"`
	Health      string            `json:"health"`
	LastError   string            `json:"lastError,omitempty"`
	MissingData []string          `json:"missingData,omitempty"`
}

func listRules(api *mcp.API, in listRulesInput) (any, error) {
	var answer struct {
		Data struct {
			Groups []struct {
				Name  string
				Rules []assistantRule
			}
		}
	}
	if err := api.Get("/api/v1/rules", nil, &answer); err != nil {
		return nil, err
	}
	var list []assistantRule
	for _, group := range answer.Data.Groups {
		for _, rule := range group.Rules {
			rule.Group = group.Name
			problem := rule.LastError != "" || len(rule.MissingData) > 0
			if strings.Contains(strings.ToLower(rule.Name), strings.ToLower(in.Name)) && (problem || !in.Problem) {
				list = append(list, rule)
			}
		}
	}
	return partOf(list, in.Limit)
}

type whoIsNotifiedInput struct {
	Labels map[string]string `json:"labels" jsonschema:"labels of the alert, with its alertname"`
	At     string            `json:"at,omitempty" jsonschema:"time of the alert; now by default"`
}

func whoIsNotified(api *mcp.API, in whoIsNotifiedInput) (any, error) {
	var list []string
	for name, value := range in.Labels {
		list = append(list, (&labels.Matcher{Type: labels.MatchEqual, Name: name, Value: value}).String())
	}
	var answer any
	err := api.Get("/api/bealerted/v1/route", queryOf(map[string]string{"at": in.At}, map[string][]string{"label": list}), &answer)
	return answer, err
}

func getStatus(api *mcp.API, _ struct{}) (any, error) {
	var status, sources any
	if err := api.Get("/api/bealerted/v1/status", nil, &status); err != nil {
		return nil, err
	}
	if err := api.Get("/api/bealerted/v1/datasources", nil, &sources); err != nil {
		return nil, err
	}
	return map[string]any{"status": status, "datasources": sources}, nil
}

type listChangesInput struct {
	User   string   `json:"user,omitempty" jsonschema:"only what this person did"`
	Words  []string `json:"words,omitempty" jsonschema:"texts that must all be in the change, such as a label or a comment"`
	From   string   `json:"from,omitempty" jsonschema:"only the changes at this time, or later"`
	To     string   `json:"to,omitempty" jsonschema:"only the changes before this time"`
	Limit  int      `json:"limit,omitempty" jsonschema:"number of changes, 50 by default and 200 at most"`
	Cursor string   `json:"cursor,omitempty" jsonschema:"the next of the previous answer, to continue it with the same arguments"`
}

func listChanges(api *mcp.API, in listChangesInput) (any, error) {
	limit, err := pageOf(in.Limit)
	if err != nil {
		return nil, err
	}
	var answer any
	err = api.Get("/api/bealerted/v1/audit", queryOf(map[string]string{"user": in.User, "from": in.From, "to": in.To, "cursor": in.Cursor, "limit": strconv.Itoa(limit)},
		map[string][]string{"word": in.Words}), &answer)
	return answer, err
}

type createSilenceInput struct {
	Matchers []string `json:"matchers" jsonschema:"what the alerts must all match, such as alertname=\"DiskFull\" and host=\"db1\""`
	Minutes  int      `json:"minutes" jsonschema:"how long, from 1 to 1440"`
	Comment  string   `json:"comment" jsonschema:"why, for the team"`
}

func createSilence(api *mcp.API, in createSilenceInput) (any, error) {
	list, err := matchers(in.Matchers)
	if err != nil {
		return nil, fmt.Errorf("invalid matcher: %w", err)
	}
	// A mistake, or a text that fools the assistant, must not mute everything.
	exact := false
	for _, m := range list {
		exact = exact || m.Type == labels.MatchEqual && m.Value != ""
	}
	switch {
	case !exact:
		return nil, errors.New("at least one matcher must be an exact value, such as alertname=\"DiskFull\"")
	case in.Minutes < 1 || in.Minutes > int(maxAssistantSilence/time.Minute):
		return nil, errors.New("invalid minutes, want a number from 1 to 1440")
	case strings.TrimSpace(in.Comment) == "":
		return nil, errors.New("the comment is empty: tell why")
	}
	start := time.Now().UTC()
	end, author := start.Add(time.Duration(in.Minutes)*time.Minute), api.Author()
	posted := apiSilence{Matchers: newAPIMatchers(list), StartsAt: &postedTime{start}, EndsAt: &postedTime{end}, CreatedBy: &author, Comment: &in.Comment}
	var answer struct{ SilenceID string }
	if err := api.Send(http.MethodPost, "/api/v2/silences", posted, &answer); err != nil {
		return nil, err
	}
	return map[string]any{"id": answer.SilenceID, "endsAt": end}, nil
}

type endSilenceInput struct {
	ID string `json:"id" jsonschema:"identifier of the silence, from list_silences"`
}

func endSilence(api *mcp.API, in endSilenceInput) (any, error) {
	if in.ID == "" {
		return nil, errors.New("the id is empty")
	}
	if err := api.Send(http.MethodDelete, "/api/v2/silence/"+url.PathEscape(in.ID), nil, nil); err != nil {
		return nil, err
	}
	return map[string]string{"ended": in.ID}, nil
}

type noisyAlertsInput struct {
	Days int `json:"days,omitempty" jsonschema:"length of the period in days, 30 by default and 366 at most"`
}

func noisyAlerts(api *mcp.API, in noisyAlertsInput) (any, error) {
	query := url.Values{}
	if in.Days != 0 {
		query.Set("days", strconv.Itoa(in.Days))
	}
	var answer noisyAnswer
	return &answer, api.Get("/api/bealerted/v1/noisy-alerts", query, &answer)
}
