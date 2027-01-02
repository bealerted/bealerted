package query

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template/parse"
	"time"
	"unicode/utf8"

	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"

	"github.com/bealerted/bealerted/internal/pattern"
)

// The parser of Loki is not used: it would bring hundreds of packages, some of them only in versions
// that this program cannot have. This one accepts what it accepts, and checks what makes a query
// certainly fail. TestIntegrationLogQL compares both.

// maxLogQL is the longest expression that Loki reads.
const maxLogQL = 131072

// logKind is what an expression gives.
type logKind int

const (
	logLines logKind = iota
	logNumber
	logSeries
)

// logNode is an expression that was read.
type logNode struct {
	kind logKind
	// value is that of a number.
	value     float64
	threshold *Threshold
	// start and end are its place in the text.
	start, end int
}

type logToken struct {
	// kind is ident, string, number, duration, bytes, range, flag or end. The others are their own kind:
	// an operator, a keyword or a function.
	kind, text string
	// start and end are its place in the text.
	start, end int
}

var (
	logNumbers   = regexp.MustCompile(`^(?:[0-9]+(?:_[0-9]+)*(?:\.(?:[0-9]+(?:_[0-9]+)*)?)?|\.[0-9]+(?:_[0-9]+)*)(?:[eE][+-]?[0-9]+(?:_[0-9]+)*)?`)
	logDurations = regexp.MustCompile(`^[0-9.numhdwyµs]+`)
	logBytes     = regexp.MustCompile(`^[0-9]+(?:\.[0-9]*)?(?:[kKMGTP]i?B?|B)`)
	logWords     = regexp.MustCompile(`^[\p{L}_][\p{L}\p{Nd}_]*`)
	logStrings   = regexp.MustCompile("^(?:\"(?:[^\"\\\\\n]|\\\\.)*\"|`[^`]*`)")
	logFlags     = regexp.MustCompile(`^--(?:strict|keep-empty)\b`)
	logGrouping  = regexp.MustCompile(`^\s*(?:\(|(?i:by|without)\s*\()`)
	logCaptures  = regexp.MustCompile(`<([a-zA-Z_][a-zA-Z0-9_]*)>`)

	logOperators = []string{"|=", "|~", "|>", "!~", "!=", "!>", "=~", "==", ">=", "<=", "|", "=", ">", "<", "{", "}", "(", ")", ",", "+", "-", "*", "/", "%", "^"}
	// logKeywords cannot name a label.
	logKeywords = []string{
		"by", "without", "bool", "offset", "on", "ignoring", "group_left", "group_right", "or", "and", "unless", "unwrap", "json",
		"regexp", "logfmt", "unpack", "pattern", "label_format", "line_format", "decolorize", "drop", "keep", "variants", "of",
	}
	// logUnwrapped are the functions of a range of logs, and whether they need, accept or refuse unwrap.
	logUnwrapped = map[string]string{
		"rate": "both", "absent_over_time": "both", "count_over_time": "no", "bytes_rate": "no", "bytes_over_time": "no",
		"rate_counter": "yes", "avg_over_time": "yes", "sum_over_time": "yes", "min_over_time": "yes", "max_over_time": "yes", "stdvar_over_time": "yes",
		"stddev_over_time": "yes", "quantile_over_time": "yes", "first_over_time": "yes", "last_over_time": "yes",
	}
	logGrouped     = []string{"avg_over_time", "stddev_over_time", "stdvar_over_time", "quantile_over_time", "max_over_time", "min_over_time", "first_over_time", "last_over_time"}
	logAggregated  = []string{"sum", "avg", "max", "min", "count", "stddev", "stdvar", "bottomk", "topk", "approx_topk", "sort", "sort_desc"}
	logOther       = []string{"vector", "label_replace", "bytes", "duration", "duration_seconds", "ip"}
	logPrecedences = map[string]int{
		"or": 1, "and": 2, "unless": 2, "==": 3, "!=": 3, "<": 3, "<=": 3, ">": 3, ">=": 3, "+": 4, "-": 4, "*": 5, "/": 5, "%": 5, "^": 6,
	}
	lineFilters = []string{"|=", "|~", "|>", "!~", "!=", "!>"}
)

type logParser struct {
	text  string
	token logToken
	// last is the end of the previous token.
	last int
	// patterns counts the regular expressions.
	patterns pattern.Budget
}

// logError stops the reading. It only goes to parseLogQL.
type logError struct{ error }

func (p *logParser) failAt(at int, format string, args ...any) {
	before := p.text[:at]
	line := strings.Count(before, "\n") + 1
	column := utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:]) + 1
	panic(logError{fmt.Errorf("%d:%d: parse error: %w", line, column, fmt.Errorf(format, args...))})
}

func (p *logParser) unexpected(want string) {
	got := p.token.text
	if p.token.kind == "end" {
		got = "end of the expression"
	} else {
		got = strconv.Quote(got)
	}
	if want != "" {
		want = ", want " + want
	}
	p.failAt(p.token.start, "unexpected %s%s", got, want)
}

func parseLogQL(text string) (logNode, error) {
	node, _, err := readLogQL(text)
	return node, err
}

// readLogQL also returns the cost of the regular expressions.
func readLogQL(text string) (node logNode, cost int, err error) {
	if len(text) >= maxLogQL {
		return node, 0, fmt.Errorf("the expression has %d bytes, and Loki accepts less than %d", len(text), maxLogQL)
	}
	p := &logParser{text: text}
	defer func() {
		cost = p.patterns.Cost()
		if failure := recover(); failure != nil {
			stop, ok := failure.(logError)
			if !ok {
				panic(failure)
			}
			err = stop.error
		}
	}()
	p.next()
	node = p.expr(0)
	if p.token.kind != "end" {
		p.unexpected("")
	}
	return node, 0, nil
}

// checkLogQL tells whether an expression can be used in a rule.
func checkLogQL(expr string) error {
	node, err := parseLogQL(expr)
	if err == nil && node.kind == logLines {
		err = errors.New("the result is log lines, want numbers, such as those of count_over_time")
	}
	return err
}

func (p *logParser) next() {
	p.last = p.token.end
	at := p.token.end
	for at < len(p.text) {
		if strings.IndexByte(" \t\r\n", p.text[at]) >= 0 {
			at++
		} else if p.text[at] == '#' {
			end := strings.IndexByte(p.text[at:], '\n')
			if end < 0 {
				end = len(p.text) - at
			}
			at += end
		} else {
			break
		}
	}
	rest := p.text[at:]
	set := func(kind string, size int) {
		p.token = logToken{kind: kind, text: rest[:size], start: at, end: at + size}
	}
	if rest == "" {
		set("end", 0)
		return
	}
	if number := logNumbers.FindString(strings.TrimPrefix(rest, "-")); number != "" {
		sign := len(rest) - len(strings.TrimPrefix(rest, "-"))
		if text := logDurations.FindString(rest[sign:]); isLogDuration(text) {
			set("duration", sign+len(text))
			return
		}
		if sign == 0 {
			if text := logBytes.FindString(rest); text != "" {
				set("bytes", len(text))
			} else {
				set("number", len(number))
			}
			return
		}
	}
	if text := logStrings.FindString(rest); text != "" {
		if !utf8.ValidString(text) {
			p.failAt(at, "invalid UTF-8 text")
		}
		if _, err := strconv.Unquote(text); err != nil {
			p.failAt(at, "invalid text %s", text)
		}
		set("string", len(text))
		return
	}
	if text := logFlags.FindString(rest); text != "" {
		set("flag", len(text))
		return
	}
	if rest[0] == '[' {
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			p.failAt(at, "missing ] after the range")
		}
		if _, err := model.ParseDuration(rest[1:end]); err != nil {
			p.failAt(at, "%w", err)
		}
		set("range", end+1)
		return
	}
	if word := logWords.FindString(rest); word != "" {
		kind, lower := "ident", strings.ToLower(word)
		switch {
		case logUnwrapped[lower] != "" || slices.Contains(logAggregated, lower) || slices.Contains(logOther, lower):
			// Without what follows a function, it is the name of a label.
			if logGrouping.MatchString(rest[len(word):]) {
				kind = lower
			}
		case slices.Contains(logKeywords, lower):
			kind = lower
		}
		set(kind, len(word))
		return
	}
	for _, operator := range logOperators {
		if strings.HasPrefix(rest, operator) {
			set(operator, len(operator))
			return
		}
	}
	_, size := utf8.DecodeRuneInString(rest)
	p.failAt(at, "unexpected character %q", rest[:size])
}

func isLogDuration(text string) bool {
	if _, err := model.ParseDuration(text); err == nil {
		return strings.Trim(text, "0") != "" // 0 is a number.
	}
	_, err := time.ParseDuration(text)
	return err == nil && strings.Trim(text, "0.") != ""
}

func (p *logParser) is(kinds ...string) bool { return slices.Contains(kinds, p.token.kind) }

func (p *logParser) accept(kinds ...string) bool {
	if !p.is(kinds...) {
		return false
	}
	p.next()
	return true
}

// expect reads a token and returns its text.
func (p *logParser) expect(kind string) string {
	if !p.is(kind) {
		want := map[string]string{"ident": "a name", "string": "a text in quotes", "number": "a number", "range": "a range such as [5m]", "duration": "a duration"}[kind]
		if want == "" {
			want = kind
		}
		p.unexpected(want)
	}
	text := p.token.text
	p.next()
	return text
}

// quoted reads a text, without its quotes.
func (p *logParser) quoted() string {
	text, _ := strconv.Unquote(p.expect("string"))
	return text
}

func (p *logParser) number() float64 {
	at := p.token.start
	value, err := strconv.ParseFloat(strings.ReplaceAll(p.expect("number"), "_", ""), 64)
	if err != nil {
		p.failAt(at, "%w", err)
	}
	return value
}

// expr reads operations whose operators are above a precedence.
func (p *logParser) expr(above int) logNode {
	left := p.operand()
	for {
		op := p.token.kind
		precedence := logPrecedences[op]
		if precedence <= above {
			return left
		}
		at := p.token.start
		if left.kind == logLines {
			p.failAt(at, "%s needs numbers on its left, not log lines", op)
		}
		p.next()
		returnBool := p.modifiers()
		below := precedence
		if op == "^" {
			below-- // 2^3^2 is 2^(3^2).
		}
		start := p.token.start
		right := p.expr(below)
		if right.kind == logLines {
			p.failAt(start, "%s needs numbers on its right, not log lines", op)
		}
		if precedence <= 2 && (left.kind == logNumber || right.kind == logNumber) {
			p.failAt(at, "%s needs series on both sides, not a number", op)
		}
		left = p.operation(op, returnBool, left, right)
	}
}

func (p *logParser) operation(op string, returnBool bool, left, right logNode) logNode {
	result := logNode{kind: logSeries, start: left.start, end: right.end}
	compares := logPrecedences[op] == 3
	switch {
	case left.kind == logNumber && right.kind == logNumber:
		result.kind, result.value = logNumber, calculate(op, left.value, right.value)
	case op == "and" || op == "unless":
		if left.threshold != nil {
			t := *left.threshold
			t.Others = true
			result.threshold = &t
		}
	case compares && !returnBool && right.kind == logNumber && finite(right.value):
		result.threshold = &Threshold{Expr: p.text[left.start:left.end], Op: op, Value: right.value}
	case compares && !returnBool && left.kind == logNumber && finite(left.value):
		result.threshold = &Threshold{Expr: p.text[right.start:right.end], Op: turned[op], Value: left.value}
	}
	return result
}

// calculate gives NaN for what is not a useful threshold.
func calculate(op string, left, right float64) float64 {
	switch op {
	case "+":
		return left + right
	case "-":
		return left - right
	case "*":
		return left * right
	case "/":
		return left / right
	case "%":
		return math.Mod(left, right)
	case "^":
		return math.Pow(left, right)
	}
	return math.NaN()
}

// modifiers reads what may follow an operator, and tells whether it has bool.
func (p *logParser) modifiers() bool {
	returnBool := p.accept("bool")
	if p.accept("on", "ignoring") {
		p.names()
		if p.accept("group_left", "group_right") && p.is("(") {
			p.names()
		}
	}
	return returnBool
}

// names reads names between parentheses, and tells whether there are some.
func (p *logParser) names() bool {
	p.expect("(")
	if p.accept(")") {
		return false
	}
	p.expect("ident")
	for p.accept(",") {
		p.expect("ident")
	}
	p.expect(")")
	return true
}

func (p *logParser) operand() (node logNode) {
	start := p.token.start
	defer func() { node.start, node.end = start, p.last }()
	name := p.token.kind
	switch {
	case name == "number" || name == "+" || name == "-":
		negative := name == "-"
		if name != "number" {
			p.next()
		}
		value := p.number()
		if negative {
			value = -value
		}
		return logNode{kind: logNumber, value: value}
	case name == "(":
		p.next()
		inside := p.expr(0)
		p.expect(")")
		return inside
	case name == "{":
		p.selector()
		if p.stages() {
			p.failAt(start, "unwrap needs a range such as [5m]")
		}
		return logNode{kind: logLines}
	case name == "vector":
		p.next()
		p.expect("(")
		p.number()
		p.expect(")")
	case name == "label_replace":
		p.next()
		p.expect("(")
		p.metrics()
		for range 4 {
			p.expect(",")
			at := p.token.start
			if text := p.quoted(); p.is(")") {
				p.regexp(at, "^(?:"+text+")$")
			}
		}
		p.expect(")")
	case logUnwrapped[name] != "":
		p.overTime(name)
	case slices.Contains(logAggregated, name):
		p.aggregation(name)
	case name == "variants":
		p.failAt(start, "variants is experimental in Loki, and cannot be used in a rule")
	case name == "ident" && p.followed("("):
		p.failAt(start, "unknown function %q", p.token.text)
	default:
		p.unexpected("a selector such as {app=\"shop\"}, a function or a number")
	}
	return logNode{kind: logSeries}
}

// followed tells whether a text follows the current token.
func (p *logParser) followed(text string) bool {
	return strings.HasPrefix(strings.TrimLeft(p.text[p.token.end:], " \t\r\n"), text)
}

// metrics reads an expression that gives numbers.
func (p *logParser) metrics() {
	at := p.token.start
	if p.expr(0).kind == logLines {
		p.failAt(at, "this function needs numbers, not log lines: use count_over_time(... [5m]) for example")
	}
}

// allow stops if the regular expressions are too large together.
func (p *logParser) allow(at int, text string) {
	if err := p.patterns.Add(text); err != nil {
		p.failAt(at, "%w", err)
	}
}

func (p *logParser) regexp(at int, text string) *regexp.Regexp {
	p.allow(at, text)
	compiled, err := regexp.Compile(text)
	if err != nil {
		p.failAt(at, "%w", err)
	}
	return compiled
}

// grouping reads by (...) or without (...), and tells whether there is one, and whether it has names.
func (p *logParser) grouping() (found, named bool) {
	if p.accept("by", "without") {
		return true, p.names()
	}
	return false, false
}

func (p *logParser) aggregation(name string) {
	start := p.token.start
	p.next()
	found, named := p.grouping()
	p.expect("(")
	if strings.HasSuffix(name, "topk") || name == "bottomk" {
		at := p.token.start
		if count, err := strconv.Atoi(p.expect("number")); err != nil || count <= 0 {
			p.failAt(at, "the first parameter of %s must be a whole number above 0", name)
		}
		p.expect(",")
	}
	p.metrics()
	p.expect(")")
	if !found {
		found, named = p.grouping()
	}
	if found && name == "approx_topk" || named && strings.HasPrefix(name, "sort") {
		p.failAt(start, "%s does not accept by or without", name)
	}
}

// overTime reads a function of a range of logs.
func (p *logParser) overTime(name string) {
	start := p.token.start
	p.next()
	p.expect("(")
	if name == "quantile_over_time" {
		p.number()
		p.expect(",")
	}
	unwrapped := p.logRange()
	p.expect(")")
	if found, _ := p.grouping(); found && !slices.Contains(logGrouped, name) {
		p.failAt(start, "%s does not accept by or without: use sum by (...) (%s(...)) for example", name, name)
	}
	switch use := logUnwrapped[name]; {
	case use == "no" && unwrapped:
		p.failAt(start, "%s does not accept unwrap", name)
	case use == "yes" && !unwrapped:
		p.failAt(start, "%s needs unwrap, which tells the label that has the number", name)
	}
}

// logRange reads the logs of a period, and tells whether they have unwrap.
func (p *logParser) logRange() bool {
	if !p.accept("(") {
		p.selector()
		return p.afterSelector()
	}
	if p.is("(") {
		unwrapped := p.logRange()
		p.expect(")")
		return unwrapped
	}
	p.selector()
	start := p.token.start
	unwrapped := p.stages()
	piped := p.token.start != start
	if p.is("range") {
		if unwrapped = p.period(!piped) || unwrapped; !p.is(")") {
			p.unexpected(")")
		}
		p.next()
		return unwrapped
	}
	p.expect(")")
	p.expect("range")
	p.offset()
	if !piped && p.is("|") {
		at := p.token.start
		if p.next(); !p.is("unwrap") {
			p.failAt(at, "the filters must be before the parenthesis")
		}
		p.unwrap()
		return true
	}
	return unwrapped
}

// afterSelector reads the filters and the range, in either order.
func (p *logParser) afterSelector() bool {
	start := p.token.start
	unwrapped := p.stages()
	return p.period(p.token.start == start) || unwrapped
}

// period reads a range, its offset, and what may follow.
func (p *logParser) period(stages bool) bool {
	p.expect("range")
	p.offset()
	return stages && p.stages()
}

func (p *logParser) offset() {
	if p.accept("offset") {
		p.expect("duration")
	}
}

func (p *logParser) selector() {
	start := p.token.start
	p.expect("{")
	selects := false
	for !p.is("}") {
		if m := p.matcher(p.expect("ident")); !m.Matches("") {
			selects = true
		}
		if !p.is("}") {
			p.expect(",")
			if p.is("}") {
				p.unexpected("a name")
			}
		}
	}
	p.next()
	if !selects {
		p.failAt(start, "the selector needs at least one label that cannot be empty: app=~\".+\" does, app=~\".*\" does not")
	}
}

var logMatchers = map[string]labels.MatchType{"=": labels.MatchEqual, "!=": labels.MatchNotEqual, "=~": labels.MatchRegexp, "!~": labels.MatchNotRegexp}

// matcher reads what follows the name of a label.
func (p *logParser) matcher(name string) *labels.Matcher {
	kind, ok := logMatchers[p.token.kind]
	if !ok {
		p.unexpected("=, !=, =~ or !~")
	}
	p.next()
	at := p.token.start
	value := p.quoted()
	if kind == labels.MatchRegexp || kind == labels.MatchNotRegexp {
		p.allow(at, value)
	}
	m, err := labels.NewMatcher(kind, name, value)
	if err != nil {
		p.failAt(at, "%w", err)
	}
	return m
}

// stages reads the filters and the parsers of the lines, and tells whether they end with unwrap.
func (p *logParser) stages() bool {
	for {
		if p.is(lineFilters...) {
			p.lineFilter()
			continue
		}
		if !p.accept("|") {
			return false
		}
		if p.is("unwrap") {
			p.unwrap()
			return true
		}
		p.stage()
	}
}

// unwrap reads the label that has the number, and the filters that follow.
func (p *logParser) unwrap() {
	p.next()
	if p.accept("bytes", "duration", "duration_seconds") {
		p.expect("(")
		p.expect("ident")
		p.expect(")")
	} else {
		p.expect("ident")
	}
	for p.accept("|") {
		p.labelFilter()
	}
}

func (p *logParser) lineFilter() {
	regular := p.is("|~", "!~")
	p.next()
	for {
		at := p.token.start
		if p.accept("ip") {
			p.expect("(")
			p.expect("string")
			p.expect(")")
		} else if text := p.quoted(); regular {
			p.regexp(at, text)
		}
		if !p.accept("or") {
			return
		}
	}
}

func (p *logParser) stage() {
	start := p.token.start
	switch name := p.token.kind; name {
	case "json", "logfmt":
		p.next()
		for name == "logfmt" && p.accept("flag") {
		}
		if p.is("ident") {
			p.list(func() {
				p.expect("ident")
				if p.accept("=") {
					p.expect("string")
				}
			})
		}
	case "unpack", "decolorize":
		p.next()
	case "regexp":
		p.next()
		at := p.token.start
		p.captures(at, slices.DeleteFunc(p.regexp(at, p.quoted()).SubexpNames(), func(name string) bool { return name == "" }))
	case "pattern":
		p.next()
		at := p.token.start
		text := p.quoted()
		var found []string
		end := -1
		for _, place := range logCaptures.FindAllStringSubmatchIndex(text, -1) {
			if place[0] == end {
				p.failAt(at, "the pattern has two captures without any text between them")
			}
			end = place[1]
			if name := text[place[2]:place[3]]; name != "_" {
				found = append(found, name)
			}
		}
		p.captures(at, found)
	case "line_format":
		p.next()
		at := p.token.start
		p.template(at, p.quoted())
	case "label_format":
		p.next()
		var formatted []string
		p.list(func() {
			at := p.token.start
			name := p.expect("ident")
			if name == "__error__" || slices.Contains(formatted, name) {
				p.failAt(at, "label_format cannot change %s, or changes it twice", name)
			}
			formatted = append(formatted, name)
			p.expect("=")
			if at := p.token.start; !p.accept("ident") {
				p.template(at, p.quoted())
			}
		})
	case "drop", "keep":
		p.next()
		p.list(func() {
			if name := p.expect("ident"); logMatchers[p.token.kind] != 0 || p.is("=") {
				p.matcher(name)
			}
		})
	case "ident", "(":
		p.labelFilter()
	default:
		p.failAt(start, "unknown step %q after |", p.token.text)
	}
}

func (p *logParser) list(item func()) {
	item()
	for p.accept(",") {
		item()
	}
}

func (p *logParser) captures(at int, names []string) {
	slices.Sort(names)
	if len(names) == 0 {
		p.failAt(at, "it needs at least one named capture")
	}
	if len(slices.Compact(slices.Clone(names))) != len(names) {
		p.failAt(at, "two captures have the same name")
	}
}

// template only checks the form: another version of Loki may have other functions.
func (p *logParser) template(at int, text string) {
	tree := parse.New("template")
	tree.Mode = parse.SkipFuncCheck
	if _, err := tree.Parse(text, "", "", map[string]*parse.Tree{}); err != nil {
		p.failAt(at, "%w", err)
	}
}

// labelFilter reads conditions about labels, with or without "and", "or" or a comma between them.
func (p *logParser) labelFilter() {
	for {
		if p.accept("(") {
			p.labelFilter()
			p.expect(")")
		} else {
			p.condition(p.expect("ident"))
		}
		if !p.accept("and", "or", ",") && !p.is("ident", "(") {
			return
		}
	}
}

func (p *logParser) condition(name string) {
	if !p.is("=", "==", "!=", ">", ">=", "<", "<=", "=~", "!~") {
		p.unexpected("a comparison")
	}
	rest := strings.TrimLeft(p.text[p.token.end:], " \t\r\n")
	if logMatchers[p.token.kind] != 0 || p.is("=") {
		if p.is("=~", "!~") || strings.HasPrefix(rest, "\"") || strings.HasPrefix(rest, "`") {
			p.matcher(name)
			return
		}
	}
	equality := p.is("=", "!=")
	p.next()
	switch {
	case equality && p.accept("ip"):
		p.expect("(")
		p.expect("string")
		p.expect(")")
	case p.accept("duration", "bytes"):
	default:
		p.accept("+", "-")
		p.number()
	}
}
