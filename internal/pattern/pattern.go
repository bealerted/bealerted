// Package pattern limits the regular expressions of people who are not trusted with the memory and the time
// of the program: x{1000} has 7 characters, and uses more than 100 KB once compiled.
package pattern

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxText is the length of the expressions together, such as a list of thousands of servers, and
	// maxFilterText the one of those that a program keeps or uses for a request.
	maxText       = 128 << 10
	maxFilterText = 64 << 10
	// maxLarger is how many instructions they may have besides one for each character of their text.
	maxLarger = 5000
	// maxMoving is how many parts of the filters may be tried for each character that they read: .{0,100}
	// has 100, and a list of names has none, unless something variable is before.
	maxMoving = 1000
	// maxWidth is how many parts of the filters may be tried once: a list of names has one for each of them.
	maxWidth = 10_000
	// maxClasses is how many classes of Unicode there may be, as each one has hundreds of ranges.
	maxClasses = 200
	// maxFolded is how many characters the ranges may have if (?i) is there: the package regexp looks for
	// the other case of each one of them, already when it reads the expression.
	maxFolded = 200_000
	// lastFolded is the last character with another case.
	lastFolded = 0x1e943
)

// Budget is what remains for the regular expressions that are used together: those of a request, or of an
// expression. Its zero value is ready to use.
type Budget struct {
	// Filters is for those that this program compares with labels, such as those of all the alerts.
	Filters bool

	text, classes, folded int
	all                   size
}

// Add returns an error if the expressions are too large together. It must be called before the
// expression is compiled. One that is not valid is only read, never compiled.
func (b *Budget) Add(expr string) error {
	limit := maxText
	if b.Filters {
		limit = maxFilterText
	}
	if b.text += len(expr); b.text > limit {
		return fmt.Errorf("the regular expressions are too long, %d characters at most", limit)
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
	b.all.cost += one.cost
	b.all.width += one.width
	b.all.moving += one.moving
	b.all.groups += one.groups
	if b.all.cost > b.text+maxLarger || b.Filters && (b.all.moving > maxMoving || b.all.width > maxWidth) {
		return errTooLarge
	}
	return nil
}

var errTooLarge = errors.New("the regular expressions are too large: x{100} counts as 100 characters")

// Size returns about how many instructions the expressions have once compiled, each one about 140 bytes.
func (b *Budget) Size() int { return b.all.cost }

// Groups returns how many groups they have. Each part that is tried remembers where they are.
func (b *Budget) Groups() int { return b.all.groups }

// Cost returns how long it takes to read and compile the expressions, in units of about 0.5 µs.
func (b *Budget) Cost() int { return b.all.cost + b.text/8 + b.folded/10 + b.classes*250 }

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
	// cost is how many instructions it has, width how many of them may be tried at the same time, and
	// moving how many for each character of a text: the others are tried once, such as those of a list of names.
	cost, width, moving int
	groups              int
	// variable tells that what follows may start at several places of a text.
	variable bool
}

const highest = 10 * maxText

func measure(r *syntax.Regexp) size {
	switch r.Op {
	case syntax.OpConcat:
		return measureConcat(r.Sub)
	case syntax.OpLiteral, syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return measureConcat([]*syntax.Regexp{r})
	case syntax.OpAlternate:
		all := size{variable: true}
		for _, sub := range r.Sub {
			all = all.plus(measure(sub))
			all.cost++
		}
		return all
	case syntax.OpCapture, syntax.OpQuest, syntax.OpStar, syntax.OpPlus, syntax.OpRepeat:
		all := measure(r.Sub[0])
		switch r.Op {
		case syntax.OpCapture:
			all.groups++
			all.cost += 2
			return all
		case syntax.OpRepeat:
			count := max(r.Min, r.Max, 1)
			all.cost, all.width, all.moving = min(all.cost*count, highest), min(all.width*count, highest), min(all.moving*count, highest)
			all.variable = all.variable || r.Min != r.Max
			if all.variable {
				all.moving = all.width
			}
			if r.Min == r.Max {
				return all
			}
		}
		all.cost++
		all.width++
		if all.variable = true; r.Op != syntax.OpQuest {
			all.moving = all.width
		}
		return all
	}
	return size{cost: 1, width: 1}
}

func (s size) plus(other size) size {
	return size{min(s.cost+other.cost, highest), min(s.width+other.width, highest), min(s.moving+other.moving, highest), s.groups + other.groups, s.variable || other.variable}
}

// measureConcat reads parts that follow each other. Those that are always one character are read together.
func measureConcat(list []*syntax.Regexp) (all size) {
	var word []rune
	add := func(one size) {
		if all.variable {
			one.moving = one.width
		}
		all = all.plus(one)
	}
	flush := func() {
		if len(word) > 0 {
			add(size{cost: len(word), width: together(word)})
			word = nil
		}
	}
	for _, r := range list {
		switch r.Op {
		case syntax.OpLiteral:
			for _, char := range r.Rune {
				word = append(word, lowest(char))
			}
		case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
			word = append(word, anyChar)
		case syntax.OpCharClass: // One instruction, with the limits of its ranges.
			all.cost += len(r.Rune) / 16
			word = append(word, anyChar)
		default:
			flush()
			add(measure(r))
		}
	}
	flush()
	return all
}

const anyChar = -1

// lowest returns the same character for both cases.
func lowest(char rune) rune {
	first := char
	for other := unicode.SimpleFold(char); other != char; other = unicode.SimpleFold(other) {
		first = min(first, other)
	}
	return first
}

// together returns how many places of a word may be reached at the same time, if it may start at each
// character of a text: 1 or 2 for a name, and all of them for aaaa.
func together(word []rune) int {
	// The place m is reached with the place m-shift if the word is the same once it is moved.
	starts, ends := make([]int, len(word)+2), make([]int, len(word)+2)
	for shift, work := 1, 0; shift < len(word); shift++ {
		same := 0
		for shift+same < len(word) && (word[same] == word[shift+same] || word[same] == anyChar || word[shift+same] == anyChar) {
			same++
		}
		if same > 0 {
			starts[shift+1]++
			ends[shift+same+1]++
		}
		if work += same; work > 50*len(word)+1000 {
			return len(word) + 1
		}
	}
	most, now := 0, 0
	for i := range starts {
		now += starts[i] - ends[i]
		most = max(most, now)
	}
	return most + 2 // The place itself, and the start of the word.
}
