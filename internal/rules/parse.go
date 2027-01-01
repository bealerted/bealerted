package rules

import (
	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/template"
)

// Parse reads the rule groups of a file. The name is only used in errors.
//
// Expressions are checked in the language given by the resolver. Without a
// resolver, it depends on the type of the group: LogsQL for vlogs, LogQL for loki,
// MetricsQL otherwise, as it accepts nearly all of PromQL.
//
// Like vmalert, it accepts several YAML documents and replaces %{NAME} with the
// value of the environment variable NAME, if it exists.
//
// A document can also have objectives in the format of Sloth: their rules are made here.
//
// It reports every problem at once, as *Error values joined in a single error.
//
// The templates are those that labels and annotations can call. They may be nil.
func Parse(name string, data []byte, resolve Resolver, templates *template.Set) ([]Group, error) {
	return parse(document.NewParser(name), data, resolve, templates)
}

// ParseObject reads the rule groups of an object that is not a file, such as a PrometheusRule of
// Kubernetes. Unlike Parse, it does not replace %{NAME}: who writes the object may not have the right
// to read the environment of this program.
func ParseObject(name string, data []byte, resolve Resolver, templates *template.Set) ([]Group, error) {
	p := document.NewParser(name)
	p.Object = true
	return parse(p, data, resolve, templates)
}

func parse(at *document.Parser, data []byte, resolve Resolver, templates *template.Set) ([]Group, error) {
	if resolve == nil {
		resolve = resolveByType
	}
	p := &parser{Parser: at, resolve: resolve, templates: templates, seen: map[string]bool{}}
	p.Read(data, p.document)
	if err := p.Err(); err != nil {
		return nil, err
	}
	return p.groups, nil
}

type parser struct {
	*document.Parser
	resolve   Resolver
	templates *template.Set
	groups    []Group
	seen      map[string]bool
	// work is what the expressions of an object take to read.
	work int
}

// maxObjectWork is for an object, as a program reads many of them before it starts: 200 expressions of 1000
// words, or 8 of the longest ones, less than 1 s.
const maxObjectWork = 200_000_000

func (p *parser) document(root *yaml.Node) {
	if !p.Object && hasObjectives(root) {
		p.objectives(root)
		return
	}
	var groups *yaml.Node
	p.Fields(root, "rule file", map[string]any{"groups": &groups})
	for _, n := range p.Items(groups, "groups") {
		group := p.parseGroup(n)
		if group.Name != "" && p.seen[group.Name] {
			p.Errorf(n, "group %q is defined twice in the file", group.Name)
		}
		p.seen[group.Name] = true
		p.groups = append(p.groups, group)
	}
}
