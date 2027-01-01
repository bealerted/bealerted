package template

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	texttemplate "text/template"
	"text/template/parse"

	"github.com/bealerted/bealerted/internal/files"
)

// textName is the name of the text of a label or annotation. It must not be the one of a
// template of a file.
const textName = "<text>"

// Set has the templates of files, that labels and annotations can call. A nil set has none.
type Set struct {
	// Files are the paths of the files, in the order of their reading.
	Files     []string
	templates *texttemplate.Template
}

// Load reads the template files that match the patterns, see files.Match. A template that
// is defined twice has the last definition, and the name of a file is a template too, as in
// vmalert. It reports every problem at once.
func Load(patterns ...string) (*Set, error) {
	if len(patterns) == 0 {
		return nil, nil //nolint:nilnil // A nil set has no template.
	}
	set := &Set{templates: newTemplate(&runner{})}
	seen := make(map[string]bool)
	var errs []error
	for _, pattern := range patterns {
		paths, err := files.Match(pattern)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, path := range paths {
			if seen[path] {
				continue
			}
			seen[path] = true
			set.Files = append(set.Files, path)
			if err := set.read(path); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return set, errors.Join(append(errs, set.count())...)
}

// parsePosition is the start of the errors of a file. Only its name is there.
var parsePosition = regexp.MustCompile(`(?s)^template: .*?:(\d+): (.*)$`)

func (s *Set) read(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if _, err = s.templates.New(filepath.Base(path)).Parse(string(data)); err != nil {
		if parts := parsePosition.FindStringSubmatch(err.Error()); parts != nil {
			return fmt.Errorf("%s:%s: %s", path, parts[1], parts[2])
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// count limits the templates once all the files are read, as one may replace another.
func (s *Set) count() error {
	for _, t := range s.templates.Templates() {
		if err := count(t.Tree, true); err != nil {
			return err
		}
	}
	return nil
}

func newTemplate(run *runner) *texttemplate.Template {
	return texttemplate.New(textName).Funcs(functions(run))
}

// parse returns the template of a text with those that it calls, and only them: they are
// loaded at each evaluation.
func (s *Set) parse(text string) (map[string]*parse.Tree, error) {
	all := newTemplate(&runner{})
	if s != nil {
		for _, t := range s.templates.Templates() {
			if _, err := all.AddParseTree(t.Name(), t.Tree); err != nil {
				return nil, &Error{err}
			}
		}
	}
	all, err := all.Parse(text)
	if err != nil {
		return nil, &Error{err}
	}
	used := map[string]*parse.Tree{}
	var add func(name string) error
	add = func(name string) error {
		t := all.Lookup(name)
		if t == nil || t.Tree == nil {
			return fmt.Errorf("template %q is not defined", name)
		}
		used[name] = t.Tree
		var known *texttemplate.Template
		if s != nil {
			known = s.templates.Lookup(name)
		}
		if known == nil || known.Tree != t.Tree { // Those of the files are ready.
			if err := count(t.Tree, name != textName); err != nil {
				return err
			}
		}
		for _, called := range calls(t.Root) {
			if used[called] != nil {
				continue
			}
			if err := add(called); err != nil {
				if name != textName {
					return fmt.Errorf("in template %q: %w", name, err)
				}
				return err
			}
		}
		return nil
	}
	if err := add(textName); err != nil {
		return nil, err
	}
	return used, nil
}

// calls returns the names of the templates that a template calls.
func calls(list *parse.ListNode) []string {
	if list == nil {
		return nil
	}
	var names []string
	for _, node := range list.Nodes {
		var branch *parse.BranchNode
		switch n := node.(type) {
		case *parse.TemplateNode:
			names = append(names, n.Name)
			continue
		case *parse.IfNode:
			branch = &n.BranchNode
		case *parse.RangeNode:
			branch = &n.BranchNode
		case *parse.WithNode:
			branch = &n.BranchNode
		default:
			continue
		}
		names = append(append(names, calls(branch.List)...), calls(branch.ElseList)...)
	}
	return names
}
