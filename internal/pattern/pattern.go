// Package pattern limits the regular expressions of people who are not trusted with the memory and the time
// of the program: x{1000} has 7 characters, and uses more than 100 KB once compiled.
package pattern

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode/utf8"
)

const (
	// maxText is the length of the expressions together, such as a list of thousands of servers.
	maxText = 128 << 10
	// maxMoving is how many parts of the expressions may be tried for each character that they read:
	// .{0,100} has 100, and a list of names has none. It is also how much larger than their text they may
	// be once compiled.
	maxMoving = 5000
	// maxFilters is the same for the filters of a request, which read the labels of all the alerts.
	maxFilters = 500
	// maxClasses is how many classes of Unicode there may be, as each one has thousands of bytes.
	maxClasses = 1000
	// maxFolded is how many characters the ranges may have if (?i) is there: the package regexp looks for
	// the other case of each one of them, already when it reads the expression.
	maxFolded = 1_000_000
	// lastFolded is the last character with another case.
	lastFolded = 0x1e943
)

// Budget is what remains for the regular expressions that are used together: those of a request, or of an
// expression. Its zero value is ready to use.
type Budget struct {
	// Filters is for those that read the labels of all the alerts.
	Filters bool

	cost, moving, text, classes, folded int
}

// Add returns an error if the expressions are too large together. It must be called before the
// expression is compiled. One that is not valid has no cost, as it is never compiled.
func (b *Budget) Add(expr string) error {
	if b.text += len(expr); b.text > maxText {
		return fmt.Errorf("the regular expressions are too long, %d characters at most", maxText)
	}
	b.classes += strings.Count(expr, `\p`) + strings.Count(expr, `\P`)
	b.folded += folded(expr)
	if b.classes > maxClasses || b.folded > maxFolded {
		return errTooLarge
	}
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil //nolint:nilerr // The caller finds it, with a better message.
	}
	one := measure(parsed)
	b.cost += one.cost
	b.moving += one.moving
	if b.cost > b.text+maxMoving || b.moving > maxMoving || b.Filters && b.moving > maxFilters {
		return errTooLarge
	}
	return nil
}

var errTooLarge = errors.New("the regular expressions are too large: x{100} counts as 100 characters")

// Cost returns about how many instructions the expressions have once compiled, each one about 140 bytes.
func (b *Budget) Cost() int { return b.cost }

var foldFlag = regexp.MustCompile(`\(\?[a-zA-Z]*i`)

// folded returns how many characters are in what looks like a range, if (?i) is there.
func folded(expr string) int {
	if !foldFlag.MatchString(expr) {
		return 0
	}
	all := 0
	for i := 0; i < len(expr); i++ {
		if expr[i] != '-' {
			continue
		}
		low, size := utf8.DecodeLastRuneInString(expr[:i])
		high, _ := utf8.DecodeRuneInString(expr[i+1:])
		switch {
		case high == '\\' || low == '}' || size < i && strings.ContainsRune(`\x01234567`, rune(expr[i-size-1])) || low >= '0' && low <= '7' && strings.Contains(expr[max(0, i-4):i], `\`):
			low, high = 0, lastFolded // Written with a code.
		case i+1 == len(expr):
			continue
		}
		all += max(0, int(min(high, lastFolded)-low))
	}
	return all
}

// size is what an expression takes. Its numbers stop above the limits, so they cannot overflow.
type size struct {
	// cost is how many instructions it has, and moving how many of them may be tried for each character.
	// The others are tried once, such as those of a list of names.
	cost, moving int
	// variable tells that what follows may start at several places of a text.
	variable bool
}

func measure(r *syntax.Regexp) size {
	switch r.Op {
	case syntax.OpLiteral:
		return size{cost: max(len(r.Rune), 1)}
	case syntax.OpCharClass: // One instruction, with the limits of its ranges.
		return size{cost: 1 + len(r.Rune)/16}
	}
	all := size{cost: 1}
	for _, sub := range r.Sub {
		one := measure(sub)
		if all.variable && r.Op == syntax.OpConcat {
			one.moving = one.cost
		}
		all = size{min(all.cost+one.cost, 10*maxText), min(all.moving+one.moving, maxMoving+1), all.variable || one.variable}
	}
	switch r.Op {
	case syntax.OpAlternate, syntax.OpQuest:
		all.variable = true
	case syntax.OpStar, syntax.OpPlus:
		all.moving, all.variable = min(all.cost-1, maxMoving+1), true
	case syntax.OpRepeat:
		all.cost = min(max((all.cost-1)*max(r.Min, r.Max), 1), 10*maxText)
		if all.variable = all.variable || r.Min != r.Max; all.variable {
			all.moving = min(all.cost, maxMoving+1)
		}
	}
	return all
}
