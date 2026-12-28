package display

import (
	"cmp"
	"encoding/json"
	"maps"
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
	// Looks has a logo and colors for each theme, or nothing.
	Looks map[string]Look `json:"looks,omitempty"`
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
	// Map is nil if the screen has none.
	Map *MapView `json:"map,omitempty"`
	// Programs are those that the screen needs, besides the servers.
	Programs []Program `json:"programs"`
	// Incidents are not resolved, the newest first.
	Incidents    []Incident    `json:"incidents"`
	Maintenances []Maintenance `json:"maintenances"`
	// Products have the worst state first.
	Products []Product `json:"products"`
	// Values are numbers from the metrics.
	Values []ValueView `json:"values"`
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
	// Incidents are the numbers of the open incidents that have one of the alerts.
	Incidents []int64 `json:"incidents"`
	// Places are those of the map, in its order.
	Places []string `json:"places,omitempty"`
}

// Label is a label of a card.
type Label struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// around is what the other programs tell.
type around struct {
	tickets          tickets
	products         []Product
	incident, status Program
	values           map[string]ValueView
}

// worst has the states of the products, the worst one first. One that is not here is before them.
var worst = []string{"unavailable", "degraded", "unknown", "operational"}

// add adds the parts that the screen shows, and the incidents of its cards.
func (s *Screen) add(v *View, a around, now time.Time) {
	v.Programs, v.Incidents, v.Maintenances, v.Products, v.Values = []Program{}, []Incident{}, []Maintenance{}, []Product{}, []ValueView{}
	for _, name := range s.Values {
		if one, exists := a.values[name]; exists { // After a reload, it may only come a little later.
			v.Values = append(v.Values, one)
		}
	}
	if s.shows(showIncidents) {
		v.Incidents = a.tickets.incidents(s.InternalDetails)
	}
	if s.shows(showMaintenances) {
		v.Maintenances = a.tickets.planned(s.InternalDetails, now)
	}
	if s.shows(showIncidents) || s.shows(showMaintenances) {
		v.Programs = append(v.Programs, a.incident)
	}
	if s.shows(showProducts) {
		v.Programs = append(v.Programs, a.status)
		v.Products = append(v.Products, a.products...)
		slices.SortStableFunc(v.Products, func(a, b Product) int {
			return cmp.Compare(slices.Index(worst, a.State), slices.Index(worst, b.State))
		})
	}
}

// view returns what the screen shows, without the version.
func (s *Screen) view(state watch.State, other around, now time.Time) View {
	incidentOf := map[string]int64{}
	if s.shows(showIncidents) {
		for _, i := range other.tickets.open {
			for _, id := range i.Alerts {
				incidentOf[id] = i.ID
			}
		}
	}
	v := View{Name: s.Name, Title: s.Title, Theme: s.Theme, Looks: s.Brand.all(), TurnPages: s.TurnPages.Seconds(), Levels: map[string]int{}, Cards: []*Card{}, Servers: []Server{}, Map: s.Map.view()}
	for _, one := range state.Servers {
		v.Servers = append(v.Servers, Server{one.Name, one.State, one.FailedAt})
	}
	found := map[string]*Card{}
	common := map[*Card]map[string]string{}
	placed := map[*Card]map[int]bool{}
	for _, a := range state.Alerts { // The most serious first.
		if !s.Has(a) {
			continue
		}
		if a.State != "firing" {
			v.Muted++
			continue
		}
		v.Alerts++
		v.Levels[cmp.Or(a.Level, "none")]++
		places := s.Map.add(v.Map, a) // Even without room for its card.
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
			c = &Card{Name: s.cardName(a.Labels), Level: a.Level, StartsAt: a.StartsAt, Text: text(a.Annotations), Servers: []string{}, Incidents: []int64{}}
			found[string(key)] = c
			common[c], placed[c] = map[string]string{}, map[int]bool{}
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
		for _, i := range places {
			placed[c][i] = true
		}
		if a.StartsAt.Before(c.StartsAt) {
			c.StartsAt = a.StartsAt
		}
		c.Outdated = c.Outdated || a.Outdated
		if id, exists := incidentOf[a.ID]; exists && !slices.Contains(c.Incidents, id) {
			c.Incidents = append(c.Incidents, id)
		}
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
		for _, i := range slices.Sorted(maps.Keys(placed[c])) {
			c.Places = append(c.Places, s.Map.Places[i].Name)
		}
		for name, value := range common[c] {
			c.Labels = append(c.Labels, Label{name, value})
		}
		slices.SortFunc(c.Labels, func(a, b Label) int { return strings.Compare(a.Name, b.Name) })
	}
	s.add(&v, other, now)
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
