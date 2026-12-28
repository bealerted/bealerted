package tool

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/action"
	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/display"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/incident"
	"github.com/bealerted/bealerted/internal/inventory"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/rules"
	statuspage "github.com/bealerted/bealerted/internal/status"
)

// Kinds of files, besides the configurations of the companion programs, which have their names.
const (
	kindBealerted    = "bealerted"
	kindAlertmanager = "alertmanager"
	kindRules        = "rules"
	kindTests        = "tests"
	kindWeb          = "web"
)

// companion is a program with a configuration file of its own.
type companion struct {
	// load only returns the problems.
	load  func(path string) error
	check func(path string) (string, []error, error)
}

func companionOf[C program.Config](load func(path string) (C, error)) companion {
	return companion{
		func(path string) error { _, err := load(path); return err },
		func(path string) (string, []error, error) { return program.Check(load, path) },
	}
}

var companions = map[string]companion{
	"ba-action":    companionOf(action.Load),
	"ba-dashboard": companionOf(dashboard.Load),
	"ba-display":   companionOf(display.Load),
	"ba-incident":  companionOf(incident.Load),
	"ba-inventory": companionOf(inventory.Load),
	"ba-status":    companionOf(statuspage.Load),
}

// target is a file to check.
type target struct{ path, kind string }

// finder looks for the files of the programs.
type finder struct {
	targets []target
	seen    map[string]bool
	// others is how many YAML files are for something else.
	others int
	// problem and warn receive what prevents a file from being checked.
	problem, warn func(path string, err error)
}

// add finds the files of an argument of the command line.
func (f *finder) add(argument string) {
	if kind, path, ok := strings.Cut(argument, "="); ok && isKind(kind) {
		f.keep(filepath.Clean(path), kind)
		return
	}
	argument = filepath.Clean(argument)
	info, err := os.Stat(argument)
	if err != nil {
		f.problem(argument, err)
		return
	}
	if !info.IsDir() {
		f.file(argument, true)
		return
	}
	err = filepath.WalkDir(argument, func(path string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			f.problem(path, err)
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
		case entry.IsDir():
			if path != argument && ignored(path, entry.Name()) {
				return fs.SkipDir
			}
		case isYAML(path):
			// In Kubernetes, the files of a directory are links.
			if info, err := os.Stat(path); err != nil {
				f.problem(path, err)
			} else if info.Mode().IsRegular() {
				f.file(path, false)
			}
		}
		return nil
	})
	if err != nil {
		f.problem(argument, err)
	}
}

// ignored tells whether a directory never has a file to check. The templates of a Helm chart are not
// YAML yet.
func ignored(path, name string) bool {
	if name == "templates" {
		_, err := os.Stat(filepath.Join(filepath.Dir(path), "Chart.yaml"))
		return err == nil
	}
	return strings.HasPrefix(name, ".") || name == "node_modules"
}

func isYAML(path string) bool {
	extension := filepath.Ext(path)
	return extension == ".yml" || extension == ".yaml"
}

func isKind(name string) bool {
	return companions[name].load != nil || slices.Contains([]string{kindBealerted, kindAlertmanager, kindRules, kindTests, kindWeb}, name)
}

func (f *finder) keep(path, kind string) {
	if !f.seen[path] {
		f.seen[path] = true
		f.targets = append(f.targets, target{path, kind})
	}
}

// file finds what a file is for. Named tells that the command line has its name: then it must be known.
func (f *finder) file(path string, named bool) {
	if f.seen[path] {
		return
	}
	kind, doubt := recognize(path)
	switch {
	case kind != "":
		f.keep(path, kind)
		return
	case named && doubt == nil:
		f.problem(path, errors.New("nothing tells which program this file is for: use <program>="+path))
	case named:
		f.problem(path, doubt)
	case doubt != nil:
		f.warn(path, doubt)
	default:
		f.others++
	}
	f.seen[path] = true
}

// recognize returns the kind of a file, or why it is not certain. It tells nothing about a file that has
// nothing to do with these programs.
func recognize(path string) (kind string, doubt error) {
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	own := ownerOf(name)
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var root *yaml.Node
	p := document.NewParser(path)
	p.Read(data, func(n *yaml.Node) {
		if root == nil {
			root = document.Resolve(n)
		}
	})
	switch {
	case root == nil && own == name && own != "":
		return own, nil // Its check tells the problem.
	case root == nil && p.Count() > 0:
		problem := document.Problems(p.Err())[0]
		if e := (*document.Error)(nil); errors.As(problem, &e) {
			e.Err = fmt.Errorf("not checked, it is not valid YAML: %w", e.Err)
		}
		return "", problem
	case root == nil || root.Kind != yaml.MappingNode:
		return "", nil
	}
	fields := document.Children(root)
	has := func(name string, kind yaml.Kind) bool {
		n := document.Resolve(fields[name])
		return n != nil && n.Kind == kind
	}
	if fields["apiVersion"] != nil || has("services", yaml.MappingNode) {
		return "", nil // Kubernetes, Helm, Grafana or Docker Compose.
	}
	switch {
	case has("groups", yaml.SequenceNode) && len(fields) == 1:
		return kindRules, nil
	case has("slos", yaml.SequenceNode) && fields["version"] != nil:
		if _, err := rules.Parse(path, data, nil, nil); errors.Is(err, rules.ErrObjectivePlugin) {
			return "", errors.New("not checked, these objectives have plugins: only Sloth can read them")
		}
		return kindRules, nil
	case has("tests", yaml.SequenceNode) && fields["rule_files"] != nil:
		return kindTests, nil
	case fields["tls_server_config"] != nil || fields["basic_auth_users"] != nil:
		return kindWeb, nil
	}
	if own == name && own != "" {
		if share, _ := knows(own, path, root); share > -len(root.Content)/2 || len(root.Content) == 0 {
			return own, nil
		}
		return "", nil // Not one field in common: it only has the same name, such as in the files of a package.
	}
	// The directory can also have the name of the program.
	full, err := filepath.Abs(path)
	if err != nil {
		full = path
	}
	for _, one := range []string{own, ownerOf(filepath.Base(filepath.Dir(full)))} {
		if one == "" {
			continue
		}
		if share, _ := knows(one, path, root); share > 0 {
			return one, nil
		}
	}
	return byContent(path, root, has)
}

// ownerOf returns the program whose name starts another one, such as ba-status for ba-status-prod.
func ownerOf(name string) string {
	for _, one := range append([]string{kindBealerted, kindAlertmanager}, companionNames()...) {
		if rest, ok := strings.CutPrefix(name, one); ok && (rest == "" || strings.ContainsAny(rest[:1], "-_.")) {
			return one
		}
	}
	return ""
}

func companionNames() []string { return slices.Sorted(maps.Keys(companions)) }

// byContent finds the program that knows the most fields of a file.
func byContent(path string, root *yaml.Node, has func(string, yaml.Kind) bool) (kind string, doubt error) {
	var candidates []string
	switch {
	case has("route", yaml.MappingNode) && has("receivers", yaml.SequenceNode):
		candidates = []string{kindAlertmanager, kindBealerted} // The first one wins: both have the same meaning.
	case has("datasources", yaml.SequenceNode) || has("servers", yaml.SequenceNode) || has("services", yaml.SequenceNode):
		candidates = append(companionNames(), kindBealerted)
	}
	best := 0
	var same, valid []string
	for _, one := range candidates {
		share, err := knows(one, path, root)
		if share <= 0 || share < best {
			continue
		}
		if share > best {
			best, same, valid = share, nil, nil
		}
		same = append(same, one)
		if err == nil {
			valid = append(valid, one)
		}
	}
	switch {
	case len(same) == 0:
		return "", nil
	case len(same) == 1 || same[0] == kindAlertmanager:
		return same[0], nil
	case len(valid) == 1:
		return valid[0], nil
	}
	return "", fmt.Errorf("not checked, it can be for %s: start its name with the one of the program, or use <program>=%s", strings.Join(same, ", "), path)
}

// knows returns how many more fields of the first level a program knows than it does not, and the
// problems of the file for it. The program itself tells it, so that there is no list of fields here.
func knows(kind, path string, root *yaml.Node) (share int, err error) {
	switch kind {
	case kindBealerted:
		_, err = config.Load(path)
	case kindAlertmanager:
		_, err = alertmanager.Merge(nil, path)
	default:
		err = companions[kind].load(path)
	}
	share = len(root.Content) / 2
	for _, one := range document.Problems(err) {
		if unknown := (document.UnknownField{}); errors.As(one, &unknown) && unknown.In == "configuration" {
			share -= 2
		}
	}
	return share, err
}
