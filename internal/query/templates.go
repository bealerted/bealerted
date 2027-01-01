package query

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/prometheus/promql/parser"

	"github.com/bealerted/bealerted/internal/pattern"
)

// maxExpanded is how many bytes the templates of a MetricsQL expression may write. It is far more than an
// expression that someone writes, and little for the library.
const maxExpanded = 100_000

// maxWork is how many words may be read to find the arguments of the templates. Calls inside calls read the
// same words again.
const maxWork = 10_000_000

// maxWords is how many words an expression may have. The time to read some of them is the square of their
// number, and it is far more than an expression that someone writes.
const maxWords = 5000

// ownTemplates are those of the MetricsQL library that use an argument several times.
var ownTemplates = scopeOf(`ru(freev, maxv) = clamp_min(maxv - clamp_min(freev, 0), 0) / clamp_min(maxv, 0) * 100,
	ttf(freev) = smooth_exponential(clamp_max(clamp_max(-freev, 0) / clamp_max(deriv_fast(freev), 0), 365*24*3600), clamp_max(step()/300, 1))`)

// limited returns an error if reading an expression would use too much time or memory. The MetricsQL library
// replaces the WITH templates, whose size may double with each of them: a short text could use all the
// memory. Mistakes are left to the libraries, which find them before they replace a template.
func (l Language) limited(expr string) error {
	if l == LogsQL {
		_, err := limitedLogs(expr)
		return err
	} else if l != PromQL && l != MetricsQL { // LogQL has its own limits.
		return nil
	}
	words := wordsOf(expr, l == PromQL)
	if len(words) > maxWords {
		return errTooManyWords
	}
	e := &expansion{}
	if l == PromQL {
		e.walk(words, nil, 0)
	} else {
		e.walk(words, ownTemplates, 0)
	}
	if e.err == nil && e.tooLong() {
		return fmt.Errorf("the WITH templates make an expression that is too long, %d bytes at most", maxExpanded)
	}
	return e.err
}

// Work returns about how long an expression takes to read: the square of its number of words.
func (l Language) Work(expr string) int {
	count := 0
	switch l {
	case PromQL, MetricsQL:
		count = len(wordsOf(expr, l == PromQL))
	case LogsQL:
		count, _ = limitedLogs(expr)
	case LogQL:
	}
	count = min(count, maxWords)
	return count * count
}

var errTooManyWords = fmt.Errorf("the expression is too long, %d names, texts, numbers and signs at most", maxWords)

func parsePromQL(expr string) (parser.Expr, error) {
	if err := PromQL.limited(expr); err != nil {
		return nil, err
	}
	return promql.ParseExpr(expr)
}

func parseMetricsQL(expr string) (metricsql.Expr, error) {
	if err := MetricsQL.limited(expr); err != nil {
		return nil, err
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
	// quoted is a string with its quotes, as in the expression.
	quoted string
	// size is the length of the word in the expression.
	size int
	// extra tells that the word only counts the groups of filters that the library repeats.
	extra bool
	// grouping tells that it is by or without, which a template does not change.
	grouping bool
}

const (
	wordName  = 'n'
	wordWith  = 'w'
	wordOther = 'o'
)

// wordsOf reads an expression as the libraries do, without its spaces and comments. Raw tells that \ means
// nothing between `, as in PromQL.
func wordsOf(expr string, raw bool) (words []word) {
	for i := 0; i < len(expr) && len(words) <= maxWords; { // One more tells that there are too many.
		start, kind, text, quoted := i, byte(wordOther), "", ""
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
				if expr[i] == '\\' && i+1 < len(expr) && (r != '`' || !raw) {
					i++
				}
				i++
			}
			kind, text = wordName, unescaped(expr[start+1:i])
			i = min(i+1, len(expr))
			quoted = expr[start:i]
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
		default:
			text = expr[start:i]
		}
		grouping := quoted == "" && kind == wordName && (strings.EqualFold(text, "by") || strings.EqualFold(text, "without"))
		words = append(words, word{kind: kind, text: text, quoted: quoted, size: i - start, grouping: grouping})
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
	// used counts the templates.
	used     int
	patterns pattern.Budget
	// known are the regular expressions, as the library compiles each one once.
	known map[string]bool
	err   error
}

func (e *expansion) tooLong() bool { return e.err != nil || e.size > maxExpanded || e.work > maxWork }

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
	// The filters after the name of a metric are merged with those of its template.
	named, start, used := false, 0, 0
	for len(words) > 0 && !e.tooLong() {
		one := words[0]
		if !named {
			start, used = len(e.written), e.used
		}
		named = false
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
			if one.kind == '{' {
				words = e.filters(words, s, depth)
				e.repeat(start, used)
				continue
			}
			if strings.IndexByte("([", one.kind) >= 0 {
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
			e.used++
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
		named = true
		if t != nil && len(t.arguments) == 0 {
			e.used++
			e.walk(t.body, t.uses, depth+1)
			continue
		}
		// It is not replaced again if it is in an argument, unlike the name of a function.
		one.kind = wordOther
		e.write(one, depth)
	}
	return words
}

// filters reads what is in { and }, with its end.
func (e *expansion) filters(words []word, s *scope, depth int) []word {
	for len(words) > 0 && !e.tooLong() {
		end, nested := 0, 0
		for ; end < len(words); end++ {
			one := words[end]
			if nested == 0 && (one.kind == ',' || one.kind == '}' || end > 0 && one.isOr()) {
				break
			}
			switch one.kind {
			case '{':
				nested++
			case '}':
				nested--
			}
		}
		e.filter(words[:end], s, depth)
		if end == len(words) {
			return nil
		}
		last := words[end]
		if words = words[end+1:]; last.isOr() {
			last.kind = wordOther
		}
		e.write(last, depth)
		if last.kind == '}' {
			break
		}
	}
	return words
}

func (w word) isOr() bool { return w.quoted == "" && strings.EqualFold(w.text, "or") }

// filter reads one filter, or the template of several.
func (e *expansion) filter(words []word, s *scope, depth int) {
	signs := 1
	for signs < len(words) && words[signs].kind == wordOther && words[signs].quoted == "" && strings.Contains("=!~", words[signs].text) {
		signs++
	}
	if len(words) < 2 || signs == 1 {
		e.walk(words, s, depth)
		return
	}
	isName, isPattern := words[0].text == "__name__", words[signs-1].text == "~"
	for i, one := range words[:signs] {
		one.kind = wordOther
		if isName && i == 0 {
			one.text = "" // As it is replaced now, and not again if it is in an argument.
		}
		e.write(one, depth)
	}
	if !isName && !isPattern {
		e.walk(words[signs:], s, depth)
		return
	}
	value, ok := e.value(words[signs:], s, depth)
	if !ok || e.tooLong() {
		return
	}
	quoted := strconv.Quote(value)
	e.write(word{kind: wordOther, text: value, quoted: quoted, size: len(quoted)}, depth)
	if isPattern && !e.known[value] {
		if e.known == nil {
			e.known = map[string]bool{}
		}
		e.known[value] = true
		e.err = e.patterns.Add("^(?:" + value + ")$")
	}
	// The library looks for a template with the name that a metric has in the end.
	if t := s.find(value); isName && t != nil && len(t.arguments) == 0 {
		e.used++
		e.write(word{kind: ','}, depth)
		e.walk(t.body, t.uses, depth+1)
	}
}

// value returns the text of a filter, which may join several ones and use templates. It is not ok if the
// library certainly refuses it. What is more complex is refused here.
func (e *expansion) value(words []word, s *scope, depth int) (value string, ok bool) {
	var b strings.Builder
	for i, one := range words {
		if i%2 == 1 {
			if one.text != "+" || one.quoted != "" || i+1 == len(words) {
				return "", e.refuse(depth)
			}
			continue
		}
		if one.quoted != "" {
			text, err := unquoted(one.quoted)
			if err != nil {
				return "", false
			}
			if depth > 0 {
				e.size += len(text) // Before it is joined, as it may double too.
			}
			b.WriteString(text)
			continue
		}
		t := s.find(one.text)
		if t == nil || one.kind != wordName || len(t.arguments) > 0 {
			return "", e.refuse(depth)
		}
		e.used++
		text, ok := e.value(t.body, t.uses, depth+1)
		if !ok || e.tooLong() {
			return "", false
		}
		b.WriteString(text)
	}
	return b.String(), len(words) > 0
}

// refuse is for a template whose text is not known here, but may be by the library. Outside of a template,
// it is a mistake.
func (e *expansion) refuse(depth int) bool {
	if depth > 0 && e.err == nil {
		e.err = errors.New("the name of a metric or a regular expression uses a WITH template that is not a text, such as \"a\", or a sum of texts")
	}
	return false
}

// unquoted returns the text of a string, as the libraries do.
func unquoted(quoted string) (string, error) {
	if quoted[0] == '\'' && len(quoted) > 1 {
		quoted = `"` + strings.ReplaceAll(strings.ReplaceAll(quoted[1:len(quoted)-1], `\'`, `'`), `"`, `\"`) + `"`
	}
	return strconv.Unquote(quoted)
}

// repeat counts the filters of a metric again for each of their groups: with a template, the library writes
// all of them in each group.
func (e *expansion) repeat(start, used int) {
	if e.used == used || e.tooLong() {
		return
	}
	groups, size := 0, 0
	for _, one := range e.written[start:] {
		if one.isOr() {
			groups++
		}
		if !one.extra {
			size += one.size
		}
	}
	if groups > 0 {
		e.write(word{kind: wordOther, size: groups * size, extra: true}, 1)
	}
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
	s, _ := (&expansion{}).define(wordsOf(templates, false), nil)
	return s
}

// limitedLogs is for LogsQL, and returns the number of its words too. Subqueries inside subqueries use the square of their number.
func limitedLogs(expr string) (count int, err error) {
	var patterns pattern.Budget
	for i := 0; i < len(expr); {
		r, size := utf8.DecodeRuneInString(expr[i:])
		if unicode.IsSpace(r) {
			i += size
			continue
		}
		if count++; count > maxWords {
			return count, errTooManyWords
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
