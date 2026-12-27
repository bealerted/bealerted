package webconfig

import (
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// A bar with more or longer links would hide the page.
const (
	maxLinks = 20
	maxTitle = 40
)

// Link is a link of the bar at the top of the pages for the team, to go from one program to another.
type Link struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// Navigation is what a program answers to its page.
type Navigation struct {
	Links []Link `json:"links"`
}

// Bar returns the links, never nil.
func (s Section) Bar() Navigation { return Navigation{append([]Link{}, s.Navigation...)} }

func parseNavigation(p *document.Parser, n *yaml.Node) []Link {
	var links []Link
	items := p.Items(n, "navigation")
	if len(items) > maxLinks {
		p.Errorf(n, "navigation has more than %d links", maxLinks)
	}
	for _, item := range items {
		var l Link
		found := p.Fields(item, "navigation", map[string]any{"title": &l.Title, "url": &l.URL})
		if document.Resolve(item).Kind != yaml.MappingNode {
			continue
		}
		title := l.Title
		l.Title = strings.TrimSpace(title)
		switch {
		case !p.Required(item, found, "title", title):
		case l.Title == "" || utf8.RuneCountInString(l.Title) > maxTitle || strings.ContainsFunc(l.Title, func(r rune) bool { return !unicode.IsPrint(r) }):
			p.Errorf(found["title"], "invalid title, want from 1 to %d visible characters", maxTitle)
		case slices.ContainsFunc(links, func(other Link) bool { return other.Title == l.Title }):
			p.Errorf(found["title"], "navigation has the title %q twice", l.Title)
		}
		if p.Required(item, found, "url", l.URL) {
			// The address is not in the error: it may have a password.
			if u, err := url.Parse(l.URL); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
				p.Errorf(found["url"], "invalid url in navigation, want an address such as https://alerts.example.com/ba-ui/, without password")
			}
		}
		links = append(links, l)
	}
	return links
}
