package watch

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/prometheus/alertmanager/pkg/labels"
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// Selection chooses alerts. Names are unique in a list.
type Selection struct {
	// Name is a part of the address.
	Name string
	// Matchers must all match.
	Matchers labels.Matchers
	// MinLevel hides the less serious alerts, and those without a level. It may be empty.
	MinLevel string
}

// Has tells whether the alert is one of the selection.
func (s Selection) Has(a *Alert) bool {
	if s.MinLevel != "" && (a.Level == "" || slices.Index(Levels, a.Level) > slices.Index(Levels, s.MinLevel)) {
		return false
	}
	return a.Matches(s.Matchers)
}

// validName has no dot, unlike the files of the pages.
var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

type named interface{ name() string }

func (s Selection) name() string { return s.Name }

// ParseList reads a list of what has a Selection, whose names are all different.
func ParseList[T named](p *document.Parser, list *yaml.Node, what string, parse func(*document.Parser, *yaml.Node) T) []T {
	var all []T
	names := map[string]bool{}
	for _, item := range p.Items(list, what+"s") {
		if name := p.Peek(item, "name"); name != "" {
			p.Context = fmt.Sprintf("%s %q", what, name)
		}
		one := parse(p, item)
		p.Context = ""
		if one.name() != "" && names[one.name()] {
			p.Errorf(item, "%s %q is defined twice", what, one.name())
		}
		names[one.name()] = true
		all = append(all, one)
	}
	return all
}

// CheckName refuses a name that cannot be in an address.
func CheckName(p *document.Parser, n *yaml.Node, found map[string]*yaml.Node, name string) {
	if p.Required(n, found, "name", name) && !validName.MatchString(name) {
		p.Errorf(found["name"], "invalid name, want lowercase letters, digits, - and _: it is in the address")
	}
}

// Parse reads the fields of a selection, and the others.
func (s *Selection) Parse(p *document.Parser, n *yaml.Node, what string, others map[string]any) map[string]*yaml.Node {
	var matchers *yaml.Node
	fields := map[string]any{"name": &s.Name, "matchers": &matchers, "min_level": &s.MinLevel}
	maps.Copy(fields, others)
	found := p.Fields(n, what, fields)
	if m := document.Resolve(n); m == nil || m.Kind != yaml.MappingNode {
		return found
	}
	CheckName(p, n, found, s.Name)
	s.Matchers = Matchers(p, matchers)
	if s.MinLevel != "" && !slices.Contains(Levels, s.MinLevel) {
		p.Errorf(found["min_level"], "invalid min_level, want %s", strings.Join(Levels, ", "))
	}
	return found
}
