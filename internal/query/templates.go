package query

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/VictoriaMetrics/metricsql"
)

// maxExpanded is how many bytes the templates of a MetricsQL expression may write. It is far more than an
// expression that someone writes, and little for the library.
const maxExpanded = 100_000

var (
	// mayExpand finds what may be a template: a WITH, one that the library defines, or a name with
	// escaped letters.
	mayExpand  = regexp.MustCompile(`(?i)\bwith\b|\b(?:ru|ttf|alias|range_median)\b|\\`)
	queryToken = regexp.MustCompile("\"(?:[^\"\\\\]|\\\\.)*\"|'(?:[^'\\\\]|\\\\.)*'|`[^`]*`|(?:[\\w:.\\x{80}-\\x{10ffff}]|\\\\.)+|\\S")
	// ownTemplates are those of the library that use an argument several times.
	ownTemplates = scopeOf(`ru(freev, maxv) = clamp_min(maxv - clamp_min(freev, 0), 0) / clamp_min(maxv, 0) * 100,
		ttf(freev) = smooth_exponential(clamp_max(clamp_max(-freev, 0) / clamp_max(deriv_fast(freev), 0), 365*24*3600), clamp_max(step()/300, 1))`)
)

// parseMetricsQL reads an expression. Its library replaces the WITH templates, whose size may double with
// each of them: a short text could use all the memory. So this size is known before.
func parseMetricsQL(expr string) (metricsql.Expr, error) {
	if mayExpand.MatchString(expr) {
		// The same text, in a form that is easy to read. It does not replace the templates.
		plain, err := metricsql.Prettify(expr)
		if err != nil {
			return nil, err
		}
		e := &expansion{}
		e.walk(queryToken.FindAllString(plain, -1), ownTemplates, 0)
		if e.size > maxExpanded {
			return nil, fmt.Errorf("the WITH templates make an expression that is too long, %d bytes at most", maxExpanded)
		}
	}
	return metricsql.Parse(expr)
}

// scope has the templates that an expression can use: the last one, and those before it.
type scope struct {
	name      string
	arguments []string
	body      []string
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

// expansion follows what the library would write, until it is too long.
type expansion struct{ size int }

// walk reads an expression until its end, or until the comma or the parenthesis that ends it, and returns
// what remains. Depth is how many templates are around it.
func (e *expansion) walk(tokens []string, s *scope, depth int) []string {
	for len(tokens) > 0 && e.size <= maxExpanded {
		token := tokens[0]
		switch {
		case token == ")" || token == "]" || token == "}" || token == ",":
			return tokens
		case strings.EqualFold(token, "with") && len(tokens) > 1 && tokens[1] == "(":
			s, tokens = define(tokens[2:], s)
			continue
		}
		tokens = tokens[1:]
		if depth > 0 {
			e.size += len(token)
		}
		t, opens := s.find(token), len(tokens) > 0 && tokens[0] == "("
		switch {
		case t != nil && opens:
			list, rest := split(tokens[1:])
			inside := t.uses
			for i, body := range list {
				if i < len(t.arguments) {
					inside = &scope{name: t.arguments[i], body: body, uses: s, before: inside}
				}
				e.walk(body, s, depth) // The library replaces the templates of the arguments first.
			}
			e.walk(t.body, inside, depth+1)
			tokens = rest
		case t != nil && len(t.arguments) == 0:
			e.walk(t.body, t.uses, depth+1)
		case token == "(" || token == "[" || token == "{":
			for {
				if tokens = e.walk(tokens, s, depth); len(tokens) == 0 {
					return nil
				}
				end := tokens[0] != ","
				if tokens = tokens[1:]; end {
					break
				}
			}
		}
	}
	return tokens
}

// define reads the templates after WITH and its parenthesis. Each one can use those before it.
func define(tokens []string, s *scope) (*scope, []string) {
	list, rest := split(tokens)
	for _, one := range list {
		if len(one) == 0 {
			continue
		}
		t := &scope{name: one[0], uses: s, before: s}
		if one = one[1:]; len(one) > 0 && one[0] == "(" {
			names, body := split(one[1:])
			for _, name := range names {
				if len(name) > 0 {
					t.arguments = append(t.arguments, name[0])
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
func split(tokens []string) (list [][]string, rest []string) {
	depth, start := 0, 0
	for i, token := range tokens {
		switch token {
		case "(", "[", "{":
			depth++
		case ",":
			if depth == 0 {
				list, start = append(list, tokens[start:i]), i+1
			}
		case ")", "]", "}":
			if depth--; depth < 0 {
				return append(list, tokens[start:i]), tokens[i+1:]
			}
		}
	}
	return append(list, tokens[start:]), nil
}

func scopeOf(templates string) *scope {
	s, _ := define(queryToken.FindAllString(templates, -1), nil)
	return s
}
