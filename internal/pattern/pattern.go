// Package pattern limits the regular expressions of people who are not trusted with the memory of the
// program: x{1000} has 7 characters, and uses more than 100 KB once compiled.
package pattern

import (
	"fmt"
	"regexp/syntax"
	"strings"
)

const (
	// maxCost is how many instructions the expressions may have together, about 10 MB. A text of this
	// length costs as much.
	maxCost = 70_000
	maxText = 65_536
	// maxClasses is how many classes of Unicode there may be, as each one has thousands of bytes.
	maxClasses = 1000
)

// Budget is what remains for the regular expressions that are used together: those of a request, or of an
// expression. Its zero value is ready to use.
type Budget struct {
	cost, text, classes int
}

// Add returns an error if the expressions are too large together. It must be called before the
// expression is compiled. One that is not valid has no cost, as it is never compiled.
func (b *Budget) Add(expr string) error {
	b.text += len(expr)
	b.classes += strings.Count(expr, `\p`) + strings.Count(expr, `\P`)
	if b.text > maxText || b.classes > maxClasses {
		return b.tooLarge()
	}
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil //nolint:nilerr // The caller finds it, with a better message.
	}
	if b.cost += cost(parsed); b.cost > maxCost {
		return b.tooLarge()
	}
	return nil
}

func (b *Budget) tooLarge() error {
	return fmt.Errorf("the regular expressions are too large: %d characters at most, and x{100} counts as 100", maxText)
}

// Cost returns about how many instructions an expression has once compiled, and 0 if it is not valid.
func Cost(expr string) int {
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return 0
	}
	return cost(parsed)
}

// cost stops above the limit, so the numbers cannot overflow.
func cost(r *syntax.Regexp) int {
	all := 1
	switch r.Op {
	case syntax.OpLiteral:
		all = max(len(r.Rune), 1)
	case syntax.OpRepeat:
		all = 0
	case syntax.OpCharClass: // One instruction, with the limits of its ranges.
		all += len(r.Rune) / 16
	}
	for _, sub := range r.Sub {
		all = min(all+cost(sub), maxCost+1)
	}
	if r.Op == syntax.OpRepeat {
		all = max(all*max(r.Min, r.Max), 1)
	}
	return min(all, maxCost+1)
}
