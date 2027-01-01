// Package expansion measures what the WITH templates of a MetricsQL expression become, before its library
// replaces them: their size may double with each of them, so a short text could use all the memory.
//
// Anything that reads these templates in another way than the library can be deceived. So this is the code
// of the library itself, with counters that stop it. See the command gen.
package expansion

import (
	"errors"
	"fmt"
	"sync"

	"github.com/bealerted/bealerted/internal/pattern"
)

const (
	// MaxWords is how many words an expression may have. The time to read some of them is the square of
	// their number, and it is far more than an expression that someone writes.
	MaxWords = 5000
	// maxSize is about how many bytes the templates may write, besides those of the expression. It is far
	// more than an expression that someone writes, and little for the library.
	maxSize = 100_000
	// maxLooks is how many templates may be read to find those that are used.
	maxLooks = 20_000_000
)

// ErrTooManyWords is about the expression itself, without its templates.
var ErrTooManyWords = fmt.Errorf("the expression is too long, %d names, texts, numbers and signs at most", MaxWords)

var (
	errTooLong  = fmt.Errorf("the WITH templates make an expression that is too long, %d bytes at most", maxSize)
	errTooDeep  = errors.New("the WITH templates use each other too much")
	defaultOnce sync.Once
)

// counter is nil for the templates of the library itself.
type counter struct {
	words, size, limit, looks int
	patterns                  pattern.Budget
	known                     map[string]bool
	err                       error
}

func (c *counter) fail(err error) error {
	if c.err == nil {
		c.err = err
	}
	return c.err
}

func (c *counter) word() error {
	if c == nil {
		return nil
	}
	if c.words++; c.words > MaxWords {
		return c.fail(ErrTooManyWords)
	}
	return nil
}

func (c *counter) add(size int) error {
	if c.size += size; c.size > c.limit {
		return c.fail(errTooLong)
	}
	return c.err
}

func (c *counter) look(count int) {
	if c.looks += count; c.looks > maxLooks {
		_ = c.fail(errTooDeep)
	}
}

// visit counts a part of the expression each time that the library copies it.
func (c *counter) visit(e Expr) error {
	size := 4
	switch t := e.(type) {
	case *StringExpr:
		size += len(t.S)
	case *MetricExpr:
		for _, filters := range t.LabelFilterss {
			if err := c.filters(filters); err != nil {
				return err
			}
		}
	case *FuncExpr:
		size += len(t.Name)
	}
	return c.add(size)
}

func (c *counter) filters(lists ...[]LabelFilter) error {
	size := 0
	for _, list := range lists {
		for i := range list {
			size += len(list[i].Label) + len(list[i].Value) + 4
		}
	}
	return c.add(size)
}

func (c *counter) pattern(expr string) error {
	if c.known[expr] { // The library compiles it once.
		return nil
	}
	if c.known == nil {
		c.known = map[string]bool{}
	}
	c.known[expr] = true
	if err := c.patterns.Add("^(?:" + expr + ")$"); err != nil {
		return c.fail(err)
	}
	return nil
}

// Work is what an expression takes to read.
type Work struct {
	// Words are those of the expression, and Size is about its length with its templates.
	Words, Size int
	// Patterns is the time of its regular expressions, and Instructions their size once compiled.
	Patterns, Instructions int
	// Looks is how many templates were read.
	Looks int
}

// Measure returns an error if the expression is too large for the library. Its other mistakes are not
// reported: the library finds them, before it does more.
func Measure(expr string) (Work, error) {
	defaultOnce.Do(func() { getDefaultWithArgExprs() })
	c := &counter{limit: maxSize + 8*len(expr)}
	if e, err := parseInternal(c, expr); err == nil {
		_, _ = expandWithExpr(c, getDefaultWithArgExprs(), e)
	}
	return Work{min(c.words, MaxWords), c.size, c.patterns.Cost(), c.patterns.Size(), c.looks}, c.err
}
