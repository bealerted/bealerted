package query

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/VictoriaMetrics/metricsql"
)

// maxExpanded is how many bytes the templates of a MetricsQL expression may write. It is far more than an
// expression that someone writes, and little for the library.
const maxExpanded = 100_000

// maxWork is how many words may be read to find the arguments of the templates. Calls inside calls read the
// same words again.
const maxWork = 10_000_000

var (
	// mayExpand finds what may be a template: a WITH, one that the library defines, or a name with
	// escaped letters.
	mayExpand = regexp.MustCompile(`(?i)\bwith\b|\b(?:ru|ttf|alias|range_median)\b|\\`)
	// ownTemplates are those of the library that use an argument several times.
	ownTemplates = scopeOf(`ru(freev, maxv) = clamp_min(maxv - clamp_min(freev, 0), 0) / clamp_min(maxv, 0) * 100,
		ttf(freev) = smooth_exponential(clamp_max(clamp_max(-freev, 0) / clamp_max(deriv_fast(freev), 0), 365*24*3600), clamp_max(step()/300, 1))`)
)

// parseMetricsQL reads an expression. Its library replaces the WITH templates, whose size may double with
// each of them: a short text could use all the memory. So this size is known before.
func parseMetricsQL(expr string) (metricsql.Expr, error) {
	if mayExpand.MatchString(expr) {
		// The mistakes are left to the library, which finds them before it replaces a template.
		e := &expansion{}
		e.walk(wordsOf(expr), ownTemplates, 0)
		if e.tooLong() {
			return nil, fmt.Errorf("the WITH templates make an expression that is too long, %d bytes at most", maxExpanded)
		}
	}
	return metricsql.Parse(expr)
}

// word is a part of an expression.
type word struct {
	// kind is the character of a comma, a parenthesis or a bracket, or one of those below.
	kind byte
	// text is as in the library: a name has no escaped letters, and a string has no quotes, as
	// {"name"} may use a template too.
	text string
	// size is the length of the word in the expression.
	size int
	// grouping tells that it is by or without, which a template does not change.
	grouping bool
}

const (
	wordName  = 'n'
	wordWith  = 'w'
	wordOther = 'o'
)

// wordsOf reads an expression as the library does, without its spaces and comments.
func wordsOf(expr string) (words []word) {
	for i := 0; i < len(expr); {
		start, kind, text := i, byte(wordOther), ""
		r, size := utf8.DecodeRuneInString(expr[i:])
		i += size
		switch {
		case strings.ContainsRune(" \t\n\v\f\r", r):
			continue
		case r == '#':
			for i < len(expr) && expr[i] != '\n' {
				i++
			}
			continue
		case strings.ContainsRune("()[]{},", r):
			kind = byte(r)
		case r == '"' || r == '\'' || r == '`':
			for i < len(expr) && rune(expr[i]) != r {
				if expr[i] == '\\' && i+1 < len(expr) {
					i++ // As in the library, even between `.
				}
				i++
			}
			kind, text = wordName, unescaped(expr[start+1:i])
			i = min(i+1, len(expr))
		case r >= '0' && r <= '9' || r == '.':
			for i < len(expr) && (expr[i] == '.' || expr[i] == '_' || expr[i] >= '0' && expr[i] <= '9' || expr[i]|0x20 >= 'a' && expr[i]|0x20 <= 'z') {
				i++
			}
		case isNameRune(r) || r == '\\':
			for escape := r == '\\'; i < len(expr); {
				r, size := utf8.DecodeRuneInString(expr[i:])
				if !escape && r != '\\' && !isNameRune(r) && r != '.' && (r < '0' || r > '9') {
					break
				}
				i, escape = i+size, !escape && r == '\\'
			}
			kind, text = wordName, unescaped(expr[start:i])
			if strings.EqualFold(expr[start:i], "with") {
				kind = wordWith
			}
		}
		grouping := kind == wordName && (strings.EqualFold(text, "by") || strings.EqualFold(text, "without"))
		words = append(words, word{kind: kind, text: text, size: i - start, grouping: grouping})
	}
	return words
}
func isNameRune(r rune) bool { return r == '_' || r == ':' || unicode.IsLetter(r) }

// unescaped replaces \x2b, \u002b and \+ with their character.
func unescaped(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		digits := map[byte]int{'x': 2, 'u': 4}[s[i]|0x20]
		if code, err := strconv.ParseUint(s[i+1:min(i+1+digits, len(s))], 16, 16); digits > 0 && err == nil {
			b.WriteRune(rune(code))
			i += digits
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// scope has the templates that an expression can use: the last one, and those before it.
type scope struct {
	name      string
	arguments []string
	body      []word
	// uses is the scope of the body.
	uses, before *scope
}

func (s *scope) find(name string) *scope {
	for ; s != nil; s = s.before {
		if s.name == name {
			return s
		}
	}
	return nil
}

// expansion writes what the library would write, until it is too long.
type expansion struct {
	written    []word
	size, work int
}

func (e *expansion) tooLong() bool { return e.size > maxExpanded || e.work > maxWork }

// write adds a word. Depth is how many templates are around it: what is outside is as long as in the
// expression itself.
func (e *expansion) write(w word, depth int) {
	e.written = append(e.written, w)
	if depth > 0 {
		e.size += w.size
	}
}

// walk reads an expression until its end, or until the comma or the parenthesis that ends it, and returns
// what remains.
func (e *expansion) walk(words []word, s *scope, depth int) []word {
	for len(words) > 0 && !e.tooLong() {
		one := words[0]
		switch {
		case strings.IndexByte(")]},", one.kind) >= 0:
			return words
		case one.kind == wordWith && len(words) > 1 && words[1].kind == '(':
			s, words = e.define(words[2:], s)
			continue
		}
		words = words[1:]
		if one.kind != wordName {
			e.write(one, depth)
			if strings.IndexByte("([{", one.kind) >= 0 {
				words = e.inside(words, s, depth)
			}
			continue
		}
		t := s.find(one.text)
		if call := e.called(words); call != nil {
			if t == nil {
				e.write(one, depth)
				continue
			}
			list, rest := e.split(call[1:])
			words = rest
			// The library replaces the templates of the arguments first.
			inside := t.uses
			for i, body := range list {
				start := len(e.written)
				e.walk(body, s, depth)
				if i < len(t.arguments) {
					inside = &scope{name: t.arguments[i], body: slices.Clone(e.written[start:]), uses: inside, before: inside}
				}
				e.written = e.written[:start]
			}
			e.walk(t.body, inside, depth+1)
			continue
		}
		if t != nil && len(t.arguments) == 0 {
			e.walk(t.body, t.uses, depth+1)
			continue
		}
		// It is not replaced again if it is in an argument, unlike the name of a function.
		one.kind = wordOther
		e.write(one, depth)
	}
	return words
}

// inside reads what is in a parenthesis or a bracket, with its end.
func (e *expansion) inside(words []word, s *scope, depth int) []word {
	for len(words) > 0 && !e.tooLong() {
		if words = e.walk(words, s, depth); len(words) == 0 {
			break
		}
		end := words[0]
		words = words[1:]
		e.write(end, depth)
		if end.kind != ',' {
			break
		}
	}
	return words
}

// called returns the arguments of a function from their parenthesis, which may be after the labels of an
// aggregation: sum by (job) (x). It returns nil if the name before these words is not one of a function.
func (e *expansion) called(words []word) []word {
	if len(words) > 1 && words[0].grouping && words[1].kind == '(' {
		_, words = e.split(words[2:])
	}
	if len(words) > 0 && words[0].kind == '(' {
		return words
	}
	return nil
}

// define reads the templates after WITH and its parenthesis. Each one can use those before it.
func (e *expansion) define(words []word, s *scope) (*scope, []word) {
	list, rest := e.split(words)
	for _, one := range list {
		if len(one) == 0 {
			continue
		}
		t := &scope{name: one[0].text, uses: s, before: s}
		if one = one[1:]; len(one) > 0 && one[0].kind == '(' {
			names, body := e.split(one[1:])
			for _, argument := range names {
				if len(argument) > 0 {
					t.arguments = append(t.arguments, argument[0].text)
				}
			}
			one = body
		}
		if len(one) > 0 { // After the sign =.
			t.body = one[1:]
		}
		s = t
	}
	return s, rest
}

// split returns what the commas separate until the end of a parenthesis, and what is after it.
func (e *expansion) split(words []word) (list [][]word, rest []word) {
	depth, start := 0, 0
	for i, one := range words {
		e.work++
		switch one.kind {
		case '(', '[', '{':
			depth++
		case ',':
			if depth == 0 {
				list, start = append(list, words[start:i]), i+1
			}
		case ')', ']', '}':
			if depth--; depth < 0 {
				return append(list, words[start:i]), words[i+1:]
			}
		}
	}
	return append(list, words[start:]), nil
}

func scopeOf(templates string) *scope {
	s, _ := (&expansion{}).define(wordsOf(templates), nil)
	return s
}
