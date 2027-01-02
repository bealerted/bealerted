package inventory

import (
	"cmp"
	"regexp"
	"strconv"
	"strings"
)

// number is a version that can be compared. Projects write them in many ways: v1.2.3, 1.2,
// 17.4-1.pgdg13, go1.27rc1, RELEASE.2026-01-31T10-00-00Z...
type number struct {
	// parts have the digits, without zeros at the start: they may be too long for an integer.
	parts []string
	// before has the parts of what comes before the final version, such as rc and 1. It is empty
	// for a final version.
	before []string
	// build has the name and the number of a suffix that the project itself releases again with, such as
	// k3s and 2 in 1.33.1+k3s2. It is empty without one.
	build [2]string
}

var (
	date = regexp.MustCompile(`^[a-zA-Z._/ -]*([0-9]{4})-([0-9]{2})-([0-9]{2})(?:[T_-]([0-9]{2})[-:]([0-9]{2})(?:[-:]([0-9]{2}))?)?`)
	// The prefix is a letter v, or a name. Another text that has a number is not a version. Some
	// projects write 8_24_0 in their tags.
	digits = regexp.MustCompile(`^([a-zA-Z._/ -]*)([0-9]+(?:(?:\.[0-9]+)+|(?:_[0-9]+)+)?)(.*)$`)
	// patch is for the projects that write 9.9p2 or 8u392, and letter for 1.1.1w.
	patch  = regexp.MustCompile(`^[pu]([0-9]+)`)
	letter = regexp.MustCompile(`^([a-z])(?:[^a-zA-Z0-9]|$)`)
	// epoch is what a Debian package has before its version.
	epoch  = regexp.MustCompile(`^[0-9]+:([0-9])`)
	glued  = regexp.MustCompile(`^[a-zA-Z]`)
	commit = regexp.MustCompile(`^[0-9a-f]*[a-f][0-9a-f]*$`)
	// again is a new release of the same version: 12.4.3+security-01, 1.33.1+k3s2. Docker refuses + in a tag, and
	// people write - instead.
	again = regexp.MustCompile(`^(?:\+([a-zA-Z][a-zA-Z0-9]*?)[-.]?([0-9]{1,6})|-(security|k3s|rke2r)-?([0-9]{1,6})(?:-.*)?)$`)
	// The other suffixes are those of a build or of a package, not of an earlier version.
	early = regexp.MustCompile(`(?i)^[.~_-]?(alpha|beta|rc|pre|preview|dev|snapshot|nightly|canary|milestone|ea|a|b|m)(?:[.~_-]?([0-9]+(?:\.[0-9]+)*))?(?:[^a-z0-9]|$)`)
)

// parse returns false if the text has no version.
func parse(text string) (number, bool) {
	text = epoch.ReplaceAllString(strings.TrimSpace(text), "$1")
	if len(text) >= 7 && commit.MatchString(text) {
		return number{}, false
	}
	if found := date.FindStringSubmatch(text); found != nil {
		n := number{}
		for _, part := range found[1:] {
			n.parts = append(n.parts, plain(part))
		}
		return n, true
	}
	found := digits.FindStringSubmatch(text)
	if found == nil {
		return number{}, false
	}
	prefix, rest := found[1], found[3]
	n := number{}
	for part := range strings.FieldsFuncSeq(found[2], func(r rune) bool { return r == '.' || r == '_' }) {
		n.parts = append(n.parts, plain(part))
	}
	// A single number may be anything, such as the one of an error.
	alone := len(n.parts) == 1
	if alone && (strings.Contains(prefix, " ") || strings.HasPrefix(rest, " ")) {
		return number{}, false
	}
	if suffix := patch.FindStringSubmatch(rest); suffix != nil {
		n.parts = append(n.parts, plain(suffix[1]))
	} else if suffix := letter.FindStringSubmatch(rest); suffix != nil && !alone {
		n.parts = append(n.parts, strconv.Itoa(int(suffix[1][0]-'a')+1))
	} else if suffix := early.FindStringSubmatch(rest); suffix != nil {
		n.before = []string{stage(suffix[1])}
		if suffix[2] != "" {
			for part := range strings.SplitSeq(suffix[2], ".") {
				n.before = append(n.before, plain(part))
			}
		}
	} else if suffix := again.FindStringSubmatch(rest); suffix != nil {
		n.build = [2]string{suffix[1] + suffix[3], plain(suffix[2] + suffix[4])}
	} else if alone && glued.MatchString(rest) {
		return number{}, false
	}
	return n, true
}

func plain(digits string) string { return strings.TrimLeft(digits, "0") }

// stage gives an order to the words: the development, then alpha, beta and the candidates.
func stage(word string) string {
	switch word = strings.ToLower(word); word {
	case "alpha", "a":
		return "1"
	case "beta", "b", "milestone", "m", "ea":
		return "2"
	case "rc", "pre", "preview":
		return "3"
	}
	return ""
}

// compare is negative if n is older than other.
func (n number) compare(other number) int {
	if order := compareParts(n.parts, other.parts); order != 0 {
		return order
	}
	switch {
	case len(n.before) == 0 && len(other.before) == 0:
		// Without the suffix, nobody knows which release it is, except that the first one has no security fix.
		if n.build[0] == other.build[0] || n.build[0]+other.build[0] == "security" {
			return compareParts(n.build[1:], other.build[1:])
		}
		return 0
	case len(n.before) == 0 || len(other.before) == 0:
		return cmp.Compare(len(other.before), len(n.before))
	}
	return compareParts(n.before, other.before)
}

// compareParts compares numbers. The missing ones are zero: 1.2 is 1.2.0.
func compareParts(a, b []string) int {
	for i := range max(len(a), len(b)) {
		x, y := part(a, i), part(b, i)
		if order := cmp.Or(cmp.Compare(len(x), len(y)), cmp.Compare(x, y)); order != 0 {
			return order
		}
	}
	return 0
}

func part(parts []string, i int) string {
	if i < len(parts) {
		return parts[i]
	}
	return ""
}

// size tells how far a newer version is: major, minor or patch.
func (n number) size(newer number) string {
	switch {
	case part(n.parts, 0) != part(newer.parts, 0):
		return "major"
	case part(n.parts, 1) != part(newer.parts, 1):
		return "minor"
	}
	return "patch"
}
