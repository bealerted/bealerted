package query

import (
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/strutil"

	"github.com/bealerted/bealerted/internal/expansion"
	"github.com/bealerted/bealerted/internal/pattern"
)

// The expressions may come from people who are not trusted with the memory and the time of the program, such
// as a team that writes a PrometheusRule. The libraries have no limit, so each text is measured before.

// Measure returns an error if an expression is too large to be read, and about how long it takes, in units
// of a few nanoseconds. It does not report the mistakes.
func (l Language) Measure(expr string) (int, error) {
	var work expansion.Work
	var patterns pattern.Budget
	var err error
	switch l {
	case PromQL:
		work.Words, err = limitedPromQL(expr, &patterns)
	case MetricsQL:
		work, err = expansion.Measure(expr)
	case LogsQL:
		work.Words, err = limitedLogs(expr, &patterns)
	case LogQL: // It has its own limits.
		_, cost, _ := readLogQL(expr)
		return 40*len(expr) + 100*cost, nil
	}
	return work.Words*work.Words + 80*work.Size + 100*(work.Patterns+patterns.Cost()) + 2*work.Looks, err
}

// limitedPromQL reads the words with the library itself, and returns their number.
func limitedPromQL(expr string, patterns *pattern.Budget) (count int, err error) {
	lexer, isPattern := parser.Lex(expr), false
	for {
		var item parser.Item
		lexer.NextItem(&item)
		switch item.Typ {
		case parser.EOF, parser.ERROR:
			return count, nil
		case parser.COMMENT:
			continue
		case parser.STRING:
			if !isPattern {
				break
			}
			if text, err := strutil.Unquote(item.Val); err == nil {
				if err := patterns.Add("^(?s:" + text + ")$"); err != nil {
					return count, err
				}
			}
		}
		isPattern = item.Typ == parser.EQL_REGEX || item.Typ == parser.NEQ_REGEX
		if count++; count > expansion.MaxWords {
			return count, expansion.ErrTooManyWords
		}
	}
}

func parsePromQL(expr string) (parser.Expr, error) {
	if _, err := PromQL.Measure(expr); err != nil {
		return nil, err
	}
	return promql.ParseExpr(expr)
}

func parseMetricsQL(expr string) (metricsql.Expr, error) {
	work, err := expansion.Measure(expr)
	if err != nil {
		return nil, err
	}
	kept.add(work.Instructions)
	return metricsql.Parse(expr)
}

// cache is about the compiled expressions that the MetricsQL library keeps: it counts their characters, up
// to a million, not their memory, which may be thousands of times larger.
type cache struct {
	mu          sync.Mutex
	cost, count int
}

var kept cache

const (
	// maxKept is how many instructions may be kept, about 140 MB. The rules of most configurations have
	// far less.
	maxKept = 1_000_000
	// unusable is an expression that costs nothing, as it has a mistake at its start.
	unusable = "[b-a]"
)

// add empties the cache of the library when it may have too much: it removes expressions at random for
// those that come, so long ones that cost nothing take their place.
func (c *cache) add(cost int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cost += cost; c.cost <= maxKept {
		return
	}
	c.cost = 0
	long := strings.Repeat(" ", 100_000)
	for range 50 {
		c.count++
		_, _ = metricsql.CompileRegexp(unusable + strconv.Itoa(c.count) + long)
	}
}

// limitedLogs is for LogsQL, and returns the number of its words too. Subqueries inside subqueries use the square of their number.
func limitedLogs(expr string, patterns *pattern.Budget) (count int, err error) {
	for i := 0; i < len(expr); {
		r, size := utf8.DecodeRuneInString(expr[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		if count++; count > expansion.MaxWords {
			return count, expansion.ErrTooManyWords
		}
		switch {
		case r == '#':
			_, after, _ := strings.Cut(expr[i:], "\n")
			i = len(expr) - len(after)
		case r == '"' || r == '`' || r == '\'':
			text, length := logText(expr[i:])
			if i += length; length == 1 {
				continue // It is not the start of a text.
			}
			// Any text may be a regular expression.
			if err := patterns.Add(text); err != nil {
				return count, err
			}
		case isLogRune(r):
			for i < len(expr) && isLogRune(r) {
				i += size
				r, size = utf8.DecodeRuneInString(expr[i:])
			}
		default:
			i += size
		}
	}
	return count, nil
}

func isLogRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// logText reads a text with quotes at the start of an expression, as the library of VictoriaLogs does, and
// its length there. The length is 1 if it is only a quote.
func logText(expr string) (text string, length int) {
	if expr[0] != '\'' {
		quoted, err := strconv.QuotedPrefix(expr)
		if err != nil {
			return "", 1
		}
		if text, err = strconv.Unquote(quoted); err != nil {
			return "", 1
		}
		return text, len(quoted)
	}
	var b strings.Builder
	rest := expr[1:]
	for !strings.HasPrefix(rest, "'") {
		r, _, next, err := strconv.UnquoteChar(rest, '\'')
		if err != nil {
			return "", 1
		}
		b.WriteRune(r)
		rest = next
	}
	return b.String(), len(expr) - len(rest) + 1
}
