package lint

import (
	"errors"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// all turns every check off.
const all = "all"

var (
	ignoreComment = regexp.MustCompile(`#\s*ba-tool:\s*(.*)$`)
	// ignoreNames are the checks, then a reason that starts with a sign.
	ignoreNames = regexp.MustCompile(`^ignore\s+([\w-]+(?:\s*,\s*[\w-]+)*)\s*(?:[-:(#].*)?$`)
	separator   = regexp.MustCompile(`\s*,\s*`)
)

// comments reads those that turn checks off, such as "# ba-tool: ignore for, level". Prometheus and
// vmalert do not see them. On a line of a rule or of a group, or just before it, a comment is for this
// rule or this group. Before the groups, it is for the whole file.
func (p places) comments(path string, data []byte) (ignored func(at place, check string) bool, err error) {
	parser := document.NewParser(path)
	type rule struct {
		place
		check string
	}
	found := map[rule]bool{}
	whole := place{-1, -1}
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		m := ignoreComment.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		at := &yaml.Node{Line: i + 1, Column: strings.Index(line, "#") + 1}
		names := ignoreNames.FindStringSubmatch(m[1])
		if names == nil {
			parser.Errorf(at, `invalid comment, want "# ba-tool: ignore <check>, <check>"`)
			continue
		}
		targets := p.at(lines, i)
		if len(targets) == 0 {
			targets = []place{whole}
		}
		for _, check := range separator.Split(names[1], -1) {
			if check != all && !slices.Contains(Checks, check) {
				parser.Errorf(at, "%w", Unknown(check))
			}
			for _, target := range targets {
				found[rule{target, check}] = true
			}
		}
	}
	return func(at place, check string) bool {
		for _, target := range []place{at, {at.group, -1}, whole} {
			if found[rule{target, check}] || found[rule{target, all}] {
				return true
			}
		}
		return false
	}, parser.Err()
}

// Unknown is the error for a check that does not exist.
func Unknown(check string) error {
	return errors.New("unknown check \"" + check + "\", want " + strings.Join(Checks, ", ") + " or " + all)
}

// at returns what a line belongs to: nothing before the first group.
func (p places) at(lines []string, i int) []place {
	number := i + 1
	if strings.HasPrefix(strings.TrimSpace(lines[i]), "#") {
		// Alone, it is for what starts just after it, if something does.
		next := i + 1
		for next < len(lines) {
			if text := strings.TrimSpace(lines[next]); text != "" && text != "-" && !strings.HasPrefix(text, "#") {
				break
			}
			next++
		}
		if slices.ContainsFunc(p, func(one position) bool { return one.line == next+1 }) {
			number = next + 1
		}
	}
	last := 0
	for _, one := range p {
		if one.line <= number {
			last = max(last, one.line)
		}
	}
	var found []place
	for _, one := range p {
		if one.line == last {
			found = append(found, one.place)
		}
	}
	return found
}
