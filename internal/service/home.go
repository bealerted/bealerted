package service

import (
	"cmp"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/evaluation"
)

// levelLabel is the label that has the level of an alert, one of the levels.
const levelLabel = "level"

var levels = []string{"critical", "high", "medium", "low"}

// homeDays and maxHomeDays are how many days the home page may show.
const (
	homeDays    = 90
	maxHomeDays = 366
)

type uiCount struct {
	Name   string `json:"name"`
	Alerts int    `json:"alerts"`
}

type uiHomeSource struct {
	uiCount
	Rules int `json:"rules"`
}

type uiHomeRules struct {
	Firing int `json:"firing"`
	Total  int `json:"total"`
	// MissingData counts those that no longer find their data.
	MissingData int `json:"missingData"`
}

type uiActivity struct {
	// Days has all the days of the period, the oldest first. Their names are dates.
	Days []uiCount `json:"days"`
	// Receivers has the alerts that each one was notified of, the most first.
	Receivers []uiCount `json:"receivers"`
	Oldest    time.Time `json:"oldest,omitzero"`
}

type uiNotifications struct {
	Name string `json:"name"`
	Sent int    `json:"sent"`
	Lost int    `json:"lost"`
}

type uiNotifiers struct {
	// Days may be less than what is asked.
	Days int `json:"days"`
	// Receivers has the notifications of all their channels, the most first.
	Receivers []uiNotifications `json:"receivers"`
}

type uiHome struct {
	Firing int `json:"firing"`
	// Unsilenced is null if this bealerted has no silences.
	Unsilenced *int `json:"unsilenced"`
	// Levels is null if no alert and no rule has a level.
	Levels []uiCount `json:"levels"`
	// Rules is null without rules.
	Rules *uiHomeRules `json:"rules"`
	// Sources has the alerts that fire and the rules of each data source.
	Sources []uiHomeSource `json:"sources"`
	// Notifiers is null if the results of the notifications are not kept.
	Notifiers *uiNotifiers `json:"notifiers"`
	// Activity is null without history.
	Activity *uiActivity `json:"activity"`
}

// uiHome gives the numbers of the home page.
func (s *Service) uiHome(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	days := homeDays
	if text := values.Get("days"); text != "" {
		var err error
		if days, err = strconv.Atoi(text); err != nil || days < 1 || days > maxHomeDays {
			write(w, http.StatusBadRequest, "invalid days, want a number from 1 to "+strconv.Itoa(maxHomeDays))
			return
		}
	}
	zone, err := time.LoadLocation(values.Get("zone"))
	if err != nil {
		write(w, http.StatusBadRequest, "unknown time zone")
		return
	}
	status := s.status()
	answer := uiHome{Sources: []uiHomeSource{}}
	counts := map[string]int{}
	hasLevel := false
	addLevel := func(level string, count int) {
		hasLevel = true
		counts[strings.ToLower(level)] += count
	}
	s.homeRules(&answer, status, addLevel)
	if s.dispatcher != nil {
		// These include the alerts of the rules.
		answer.Firing = 0
		clear(counts)
		unsilenced, now := 0, time.Now()
		for _, a := range s.store.Active() {
			answer.Firing++
			if len(s.silences.MutedBy(a.Labels, now)) == 0 {
				unsilenced++
			}
			if level, ok := a.Labels[levelLabel]; ok {
				addLevel(string(level), 1)
			}
		}
		answer.Unsilenced = &unsilenced
	}
	if hasLevel {
		for _, level := range levels {
			answer.Levels = append(answer.Levels, uiCount{level, counts[level]})
		}
	}
	answer.Notifiers = s.homeNotifiers(days, zone)
	if s.history != nil {
		if answer.Activity, err = s.homeActivity(r, days, zone); err != nil {
			if r.Context().Err() == nil {
				s.log.Error("the history cannot be read", "error", err)
			}
			write(w, http.StatusInternalServerError, "the history cannot be read, see the logs")
			return
		}
	}
	write(w, http.StatusOK, answer)
}

// homeRules counts the rules and their alerts.
func (s *Service) homeRules(answer *uiHome, status evaluation.Status, addLevel func(level string, count int)) {
	if s.engine == nil {
		return
	}
	answer.Rules = &uiHomeRules{}
	bySource := map[string]*uiHomeSource{}
	for _, source := range status.Sources {
		answer.Sources = append(answer.Sources, uiHomeSource{uiCount: uiCount{Name: source.Name}})
	}
	for i := range answer.Sources {
		bySource[answer.Sources[i].Name] = &answer.Sources[i]
	}
	for _, group := range status.Groups {
		for _, rule := range group.Rules {
			firing := 0
			if level, ok := rule.Labels[levelLabel]; ok && rule.Config.Alert != "" {
				addLevel(level, 0)
			}
			for _, a := range rule.Alerts {
				if a.State != evaluation.Firing {
					continue
				}
				firing++
				if level, ok := a.Labels[levelLabel]; ok {
					addLevel(level, 1)
				}
			}
			answer.Rules.Total++
			if len(rule.MissingData) > 0 {
				answer.Rules.MissingData++
			}
			if firing > 0 {
				answer.Rules.Firing++
			}
			answer.Firing += firing
			if source := bySource[group.Config.Datasource]; source != nil {
				source.Rules++
				source.Alerts += firing
			}
		}
	}
}

// firstHomeDay returns the start of the first local day, including today in days.
func firstHomeDay(today time.Time, days int) time.Time {
	zone := today.Location()
	noon := time.Date(today.Year(), today.Month(), today.Day()-days+1, 12, 0, 0, 0, zone)
	first := time.Date(noon.Year(), noon.Month(), noon.Day(), 0, 0, 0, 0, zone)
	// When the clock skips midnight, time.Date may return the previous evening.
	if first.Day() != noon.Day() {
		_, first = first.ZoneBounds()
	}
	return first
}

// homeNotifiers counts the notifications of the last days, today included.
func (s *Service) homeNotifiers(days int, zone *time.Location) *uiNotifiers {
	if s.dispatcher == nil || s.options.LogNotifications || s.options.NotifierRetention == 0 {
		return nil
	}
	s.mu.Lock()
	routing, set := s.routing, s.channels
	s.mu.Unlock()
	const day = 24 * time.Hour
	answer := &uiNotifiers{Days: min(days, int((s.options.NotifierRetention+day-1)/day)), Receivers: []uiNotifications{}}
	today := time.Now().In(zone)
	first := firstHomeDay(today, answer.Days)
	byName := map[string]*uiNotifications{}
	for _, status := range set.Status() {
		one := byName[status.Receiver]
		if one == nil {
			one = &uiNotifications{Name: status.Receiver}
			byName[status.Receiver] = one
		}
		sent, lost := status.Recent(first)
		one.Sent += sent
		one.Lost += lost
	}
	for _, receiver := range routing.Receivers {
		if one := byName[receiver.Name]; one != nil { // Those without channel send nothing.
			answer.Receivers = append(answer.Receivers, *one)
		}
	}
	slices.SortStableFunc(answer.Receivers, func(a, b uiNotifications) int {
		return cmp.Or(cmp.Compare(b.Sent, a.Sent), cmp.Compare(b.Lost, a.Lost), cmp.Compare(a.Name, b.Name))
	})
	return answer
}

// homeActivity counts the alerts of the last days, today included, in a time zone.
func (s *Service) homeActivity(r *http.Request, days int, zone *time.Location) (*uiActivity, error) {
	today := time.Now().In(zone)
	first := firstHomeDay(today, days)
	found, err := s.history.Activity(r.Context(), first)
	if err != nil {
		return nil, err
	}
	byDay := map[string]int{}
	for at, count := range found.Slots {
		byDay[time.Unix(at, 0).In(zone).Format(time.DateOnly)] += count
	}
	activity := &uiActivity{Days: []uiCount{}, Receivers: []uiCount{}, Oldest: found.Oldest}
	for i := range days {
		// Noon exists every day, whatever the changes of the clocks.
		day := time.Date(first.Year(), first.Month(), first.Day()+i, 12, 0, 0, 0, zone).Format(time.DateOnly)
		activity.Days = append(activity.Days, uiCount{day, byDay[day]})
	}
	if routing := s.alertmanager(); routing != nil {
		for _, receiver := range routing.Receivers {
			if _, known := found.Receivers[receiver.Name]; !known {
				found.Receivers[receiver.Name] = 0
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(found.Receivers)) {
		activity.Receivers = append(activity.Receivers, uiCount{name, found.Receivers[name]})
	}
	slices.SortStableFunc(activity.Receivers, func(a, b uiCount) int { return cmp.Compare(b.Alerts, a.Alerts) })
	return activity, nil
}
