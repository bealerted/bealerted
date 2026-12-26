package display

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/bealerted/bealerted/internal/watch"
)

// maxCards is more than what fits on a screen, even with pages that turn.
const maxCards = 500

// View is what a screen shows. It has nothing that the people who pass by must not see, such as
// the addresses of the servers.
type View struct {
	Version string `json:"version"`
	Name    string `json:"name"`
	Title   string `json:"title"`
	Theme   string `json:"theme"`
	// TurnPages is in seconds.
	TurnPages float64 `json:"turnPages"`
	// Servers are all those of the configuration.
	Servers []Server `json:"servers"`
	// Alerts and Levels count those that fire. An alert without a level is in "none".
	Alerts int            `json:"alerts"`
	Levels map[string]int `json:"levels"`
	Muted  int            `json:"muted"`
	// Cards have the most serious first, then the most recent. There may be more of them.
	Cards []*Card `json:"cards"`
	Total int     `json:"total"`
}

// Server tells whether a server answers. State is up, down or unknown.
type Server struct {
	Name  string    `json:"name"`
	State string    `json:"state"`
	Since time.Time `json:"since,omitzero"`
}

// Card has the alerts with the same values of some labels.
type Card struct {
	Name  string `json:"name"`
	Level string `json:"level"`
	// Alerts is how many there are, and StartsAt when the first one started.
	Alerts   int       `json:"alerts"`
	StartsAt time.Time `json:"startsAt"`
	// Text describes the first alert, and Labels are common to all of them.
	Text    string   `json:"text"`
	Labels  []Label  `json:"labels"`
	Servers []string `json:"servers"`
	// Outdated tells that one of the alerts comes from servers that no longer answer.
	Outdated bool `json:"outdated"`
}

// Label is a label of a card.
type Label struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// wants tells whether an alert is chosen, muted or not.
func (s *Selection) wants(a *watch.Alert) bool {
	if s.MinLevel != "" && (a.Level == "" || slices.Index(watch.Levels, a.Level) > slices.Index(watch.Levels, s.MinLevel)) {
		return false
	}
	return a.Matches(s.Matchers)
}

// view returns what the screen shows, without the version.
func (s *Screen) view(state watch.State) View {
	v := View{Name: s.Name, Title: s.Title, Theme: s.Theme, TurnPages: s.TurnPages.Seconds(), Levels: map[string]int{}, Cards: []*Card{}, Servers: []Server{}}
	for _, one := range state.Servers {
		v.Servers = append(v.Servers, Server{one.Name, one.State, one.FailedAt})
	}
	found := map[string]*Card{}
	common := map[*Card]map[string]string{}
	for _, a := range state.Alerts { // The most serious first.
		if !s.wants(a) {
			continue
		}
		if a.State != "firing" {
			v.Muted++
			continue
		}
		v.Alerts++
		v.Levels[cmp.Or(a.Level, "none")]++
		values := make([]string, len(s.GroupBy))
		for i, name := range s.GroupBy {
			values[i] = a.Labels[name]
		}
		key, _ := json.Marshal(values) // Texts have no error.
		c, exists := found[string(key)]
		if !exists {
			// The first alerts determine card order. Count hidden groups only once.
			if len(v.Cards) == maxCards {
				found[string(key)] = nil
				continue
			}
			c = &Card{Name: s.cardName(a.Labels), Level: a.Level, StartsAt: a.StartsAt, Text: text(a.Annotations), Servers: []string{}}
			found[string(key)] = c
			common[c] = map[string]string{}
			for name, value := range a.Labels {
				if value != "" && !slices.Contains(s.GroupBy, name) && name != "level" && name != "severity" {
					common[c][name] = value
				}
			}
			v.Cards = append(v.Cards, c)
		} else if c == nil {
			continue
		}
		c.Alerts++
		if a.StartsAt.Before(c.StartsAt) {
			c.StartsAt = a.StartsAt
		}
		c.Outdated = c.Outdated || a.Outdated
		for name, value := range common[c] {
			if a.Labels[name] != value {
				delete(common[c], name)
			}
		}
		for _, server := range a.Servers {
			if server.State == "firing" && !slices.Contains(c.Servers, server.Name) {
				c.Servers = append(c.Servers, server.Name)
			}
		}
	}
	v.Total = len(found)
	for _, c := range v.Cards {
		c.Labels = []Label{}
		for name, value := range common[c] {
			c.Labels = append(c.Labels, Label{name, value})
		}
		slices.SortFunc(c.Labels, func(a, b Label) int { return strings.Compare(a.Name, b.Name) })
	}
	return v
}

// cardName tells what the alerts of a card have in common.
func (s *Screen) cardName(labels map[string]string) string {
	var parts []string
	for _, name := range s.GroupBy {
		switch value := labels[name]; {
		case value == "":
		case name == "alertname":
			parts = append(parts, value)
		default:
			parts = append(parts, name+": "+value)
		}
	}
	switch {
	case len(s.GroupBy) == 0:
		return "All the alerts"
	case len(parts) == 0:
		return "Other alerts"
	}
	return strings.Join(parts, ", ")
}

func text(annotations map[string]string) string {
	return cmp.Or(annotations["summary"], annotations["description"], annotations["message"])
}
