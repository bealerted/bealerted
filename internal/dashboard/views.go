package dashboard

import (
	"slices"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/watch"
)

// View is a choice of alerts that people open with its address. It protects nothing: the page always
// has all the alerts.
type View struct {
	watch.Selection
	Title string
	// Servers are those that must have the alert. If there is none, all of them can.
	Servers []string
	// GroupBy has the labels that make a card.
	GroupBy []string
}

// ViewStatus is a view with its alerts.
type ViewStatus struct {
	Name     string   `json:"name"`
	Title    string   `json:"title"`
	GroupBy  []string `json:"groupBy"`
	Matchers string   `json:"matchers"`
	MinLevel string   `json:"minLevel"`
	Servers  []string `json:"servers"`
	// Alerts are places in the list of the page.
	Alerts []int `json:"alerts"`
}

func parseViews(p *document.Parser, n *yaml.Node, c *Config) []View {
	return watch.ParseList(p, n, "view", func(p *document.Parser, n *yaml.Node) View {
		v := View{GroupBy: c.GroupBy}
		var servers, groupBy *yaml.Node
		found := v.Parse(p, n, "view", map[string]any{"title": &v.Title, "servers": &servers, "group_by": &groupBy})
		if v.Title == "" {
			v.Title = v.Name
		}
		if !document.IsNull(document.Resolve(found["group_by"])) {
			v.GroupBy = watch.GroupBy(p, groupBy)
		}
		for _, item := range p.Items(servers, "servers") {
			var name string
			if err := item.Decode(&name); err != nil {
				p.FieldError(item, "servers", err)
				continue
			}
			// Otherwise the view would look like a quiet day.
			if !slices.ContainsFunc(c.Servers, func(s watch.Server) bool { return s.Name == name }) {
				p.Errorf(item, "unknown server %q", name)
				continue
			}
			v.Servers = append(v.Servers, name)
		}
		return v
	})
}

func (v View) has(a *watch.Alert) bool {
	return v.Has(a) && (len(v.Servers) == 0 || slices.ContainsFunc(a.Servers, func(s watch.AlertServer) bool { return slices.Contains(v.Servers, s.Name) }))
}

// status finds the alerts here and not in the page, whose regular expressions are not those of Go.
func (v View) status(alerts []*watch.Alert) ViewStatus {
	s := ViewStatus{Name: v.Name, Title: v.Title, GroupBy: v.GroupBy, MinLevel: v.MinLevel, Servers: v.Servers, Alerts: []int{}}
	if len(v.Matchers) > 0 {
		s.Matchers = v.Matchers.String()
	}
	for i, a := range alerts {
		if v.has(a) {
			s.Alerts = append(s.Alerts, i)
		}
	}
	return s
}
