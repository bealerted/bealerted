// Package document decodes YAML files and reports every problem with its
// position.
package document

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/VictoriaMetrics/metricsql"
	"go.yaml.in/yaml/v3"
)

// Error is a problem found in a file.
type Error struct {
	File string
	// Line and Column start at 1. Zero means that the position is unknown.
	Line   int
	Column int
	// Context tells which element has the problem, such as: group "api". It may
	// be empty.
	Context string
	Err     error
}

// Error returns the position, the context and the description of the problem.
func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.File)
	if e.Line > 0 {
		fmt.Fprintf(&b, ":%d", e.Line)
		if e.Column > 0 {
			fmt.Fprintf(&b, ":%d", e.Column)
		}
	}
	b.WriteString(": ")
	if e.Context != "" {
		b.WriteString(e.Context + ": ")
	}
	b.WriteString(e.Err.Error())
	return b.String()
}

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error { return e.Err }

// UnknownField is a field that does not exist in a part of a file.
type UnknownField struct{ Name, In string }

func (e UnknownField) Error() string { return fmt.Sprintf("unknown field %q in %s", e.Name, e.In) }

// Problems returns the elements of the joined errors.
func Problems(err error) []error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var all []error
		for _, one := range joined.Unwrap() {
			all = append(all, Problems(one)...)
		}
		return all
	}
	if err == nil {
		return nil
	}
	return []error{err}
}

// Header is an HTTP header. Its value may be a secret: never print it.
type Header struct {
	Name  string
	Value string
}

// Parser decodes a file and collects the problems found.
type Parser struct {
	// Context is added to the errors reported from now on.
	Context string
	// Object is for a content that is not a file of this program, but an object that others can write.
	// It never reads the environment, which may have secrets, and errors have no position.
	Object bool

	file     string
	errs     []*Error
	warnings []error
}

// NewParser returns a parser for the named file. The name is only used in
// errors.
func NewParser(file string) *Parser { return &Parser{file: file} }

// Err returns the problems found, as *Error values sorted by position and
// joined in a single error, or nil.
func (p *Parser) Err() error {
	slices.SortStableFunc(p.errs, func(a, b *Error) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column))
	})
	errs := make([]error, len(p.errs))
	for i, err := range p.errs {
		errs[i] = err
	}
	return errors.Join(errs...)
}

// keepDates makes the dates without quotes ordinary texts, as in Prometheus and Alertmanager:
// 2026-01-31 in the content of a webhook must not become 2026-01-31T00:00:00Z.
func keepDates(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && n.ShortTag() == "!!timestamp" {
		n.Tag = "!!str"
	}
	for _, one := range n.Content {
		keepDates(one)
	}
}

// Count returns the number of problems found so far.
func (p *Parser) Count() int { return len(p.errs) }

// Read calls f with the root node of each YAML document that is not empty. It
// first replaces %{NAME} with the value of the environment variable NAME, if it
// exists, like VictoriaMetrics.
func (p *Parser) Read(data []byte, f func(root *yaml.Node)) {
	if !p.Object {
		data = expandEnv(data)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc yaml.Node
		err := decoder.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			p.yamlError(nil, err)
			return
		}
		// Let the library check the whole document first: it refuses duplicate
		// keys, and aliases that are recursive or expand too much.
		var content any
		if err := doc.Decode(&content); err != nil {
			p.yamlError(&doc, err)
			continue
		}
		if content != nil {
			keepDates(&doc)
			f(doc.Content[0])
		}
	}
}

var envPlaceholder = regexp.MustCompile(`%\{[^{}\s]+\}`)

func expandEnv(data []byte) []byte {
	return envPlaceholder.ReplaceAllFunc(data, func(placeholder []byte) []byte {
		if value, ok := os.LookupEnv(string(placeholder[2 : len(placeholder)-1])); ok {
			return []byte(value)
		}
		return placeholder
	})
}

// Errorf reports a problem at the position of n, which may be nil.
func (p *Parser) Errorf(n *yaml.Node, format string, args ...any) {
	e := &Error{File: p.file, Context: p.Context, Err: fmt.Errorf(format, args...)}
	if n != nil && !p.Object {
		e.Line, e.Column = n.Line, n.Column
	}
	p.errs = append(p.errs, e)
}

// Warnf reports what is probably not wanted, but changes nothing: the document remains valid.
func (p *Parser) Warnf(n *yaml.Node, format string, args ...any) {
	p.Errorf(n, format, args...)
	last := len(p.errs) - 1
	p.warnings, p.errs = append(p.warnings, p.errs[last]), p.errs[:last]
}

// Warnings returns what Warnf reported, or nil.
func (p *Parser) Warnings() error { return errors.Join(p.warnings...) }

var yamlLine = regexp.MustCompile(`^(?:yaml: )?line (\d+): `)

// yamlError reports an error of the YAML library, which gives the line in its
// message. The position of n is used otherwise.
func (p *Parser) yamlError(n *yaml.Node, err error) {
	messages := []string{err.Error()}
	var typeError *yaml.TypeError
	if errors.As(err, &typeError) {
		messages = typeError.Errors
	}
	for _, message := range messages {
		at := n
		if m := yamlLine.FindStringSubmatch(message); m != nil {
			message = message[len(m[0]):]
			if line, err := strconv.Atoi(m[1]); err == nil && (n == nil || n.Line != line) {
				at = &yaml.Node{Line: line}
			}
		}
		p.Errorf(at, "%s", strings.TrimPrefix(message, "yaml: "))
	}
}

// Items returns the elements of a list.
func (p *Parser) Items(n *yaml.Node, what string) []*yaml.Node {
	n = Resolve(n)
	switch {
	case IsNull(n):
		return nil
	case n.Kind != yaml.SequenceNode:
		p.Errorf(n, "%s must be a list", what)
		return nil
	}
	return n.Content
}

// Fields decodes a mapping: each known field into its target, a pointer. A
// target of type **yaml.Node receives the node itself. It returns the nodes of
// the fields found.
func (p *Parser) Fields(n *yaml.Node, what string, targets map[string]any) map[string]*yaml.Node {
	found := map[string]*yaml.Node{}
	n = Resolve(n)
	if IsNull(n) || n.Kind != yaml.MappingNode {
		p.Errorf(n, "%s must be a mapping", what)
		return found
	}
	collect(n, found)
	for i := 0; i < len(n.Content); i += 2 {
		if key := n.Content[i]; !isMerge(key) && targets[key.Value] == nil {
			p.Errorf(key, "%w", UnknownField{key.Value, what})
		}
	}
	for name, target := range targets {
		value := found[name]
		if value == nil {
			continue
		}
		if node, ok := target.(**yaml.Node); ok {
			*node = value
			continue
		}
		if err := value.Decode(target); err != nil {
			p.FieldError(value, name, err)
		}
	}
	return found
}

// FieldError reports a value that cannot be decoded, without showing it.
func (p *Parser) FieldError(n *yaml.Node, name string, err error) {
	var typeError *yaml.TypeError
	if errors.As(err, &typeError) {
		p.Errorf(n, "invalid value for %q", name)
		return
	}
	p.Errorf(n, "invalid %q: %w", name, err)
}

// collect gathers the fields of a mapping, merge keys (<<) included. The fields
// of the mapping itself have priority, then those of the first merged one.
func collect(n *yaml.Node, found map[string]*yaml.Node) {
	var merged []*yaml.Node
	for i := 0; i < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		if isMerge(key) {
			value = Resolve(value)
			if value.Kind == yaml.SequenceNode {
				merged = append(merged, value.Content...)
			} else {
				merged = append(merged, value)
			}
			continue
		}
		if found[key.Value] == nil {
			found[key.Value] = value
		}
	}
	for _, m := range merged {
		collect(Resolve(m), found)
	}
}

// Resolve follows YAML aliases.
func Resolve(n *yaml.Node) *yaml.Node {
	for n != nil && n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// IsNull tells whether a value is missing or null.
func IsNull(n *yaml.Node) bool { return n == nil || n.ShortTag() == "!!null" }

func isMerge(n *yaml.Node) bool { return n.ShortTag() == "!!merge" }

// Duration is a duration in the format of Prometheus and vmalert: 5m, 1h30m,
// 1.5h, or a number of seconds.
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return errors.New("a duration such as 30s or 5m is expected")
	}
	parsed, err := ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

// ParseDuration reads a duration in the format of Duration.
func ParseDuration(text string) (time.Duration, error) {
	// The "i" unit is relative to the step of a query, which rules do not have.
	if strings.ContainsAny(text, "iI") {
		return 0, fmt.Errorf("invalid duration %q", text)
	}
	ms, err := metricsql.DurationValue(text, 0)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", text)
	}
	const limit = math.MaxInt64 / int64(time.Millisecond)
	if ms > limit || ms < -limit {
		return 0, fmt.Errorf("duration %q is too long", text)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// Peek returns a text field of a mapping, or an empty string.
func (p *Parser) Peek(n *yaml.Node, name string) string {
	n = Resolve(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return ""
	}
	found := map[string]*yaml.Node{}
	collect(n, found)
	if value := Resolve(found[name]); !IsNull(value) && value.Kind == yaml.ScalarNode {
		return value.Value
	}
	return ""
}

// NotNegative reports a value that must not be negative but is.
func (p *Parser) NotNegative(n *yaml.Node, name string, negative bool) {
	if negative {
		p.Errorf(n, "%s must not be negative", name)
	}
}

// Headers decodes HTTP headers written as "Name: value". Errors do not show
// them, as they may hold a secret.
func (p *Parser) Headers(n *yaml.Node, what string) []Header {
	var headers []Header
	for _, item := range p.Items(n, what) {
		var text string
		if err := item.Decode(&text); err != nil {
			p.FieldError(item, what, err)
			continue
		}
		name, value, ok := strings.Cut(text, ":")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			p.Errorf(item, "invalid header in %s, \"Name: value\" is expected", what)
			continue
		}
		headers = append(headers, Header{Name: name, Value: strings.TrimSpace(value)})
	}
	return headers
}

// Choices decodes a list whose elements are among known ones.
func (p *Parser) Choices(n *yaml.Node, what string, known ...string) []string {
	var list []string
	for _, item := range p.Items(n, what) {
		if text := Resolve(item).Value; slices.Contains(known, text) {
			list = append(list, text)
		} else {
			p.Errorf(item, "unknown value %q in %s, want %s", text, what, strings.Join(known, " or "))
		}
	}
	return list
}

// Names decodes a mapping of names to texts: labels or annotations. Like
// Prometheus 3, it accepts any UTF-8 name. Check, which may be nil, returns the
// problem of a text.
func (p *Parser) Names(n *yaml.Node, what string, check func(text string) error) map[string]string {
	if IsNull(n) {
		return nil
	}
	var values map[string]string
	if err := n.Decode(&values); err != nil {
		p.FieldError(n, what+"s", err)
		return nil
	}
	found := map[string]*yaml.Node{}
	collect(Resolve(n), found)
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if name == "" || !utf8.ValidString(name) || what == "label" && name == "__name__" {
			p.Errorf(n, "invalid %s name %q", what, name)
			continue
		}
		if check != nil {
			if err := check(values[name]); err != nil {
				p.Errorf(found[name], "invalid template in %s %q: %w", what, name, err)
			}
		}
	}
	return values
}

// Struct decodes a mapping into a struct that already holds the default values. Its
// fields have yaml tags, those without a tag are left alone. More has other targets,
// as in Fields. A null value replaces the default one.
func (p *Parser) Struct(n *yaml.Node, what string, target any, more map[string]any) map[string]*yaml.Node {
	targets := maps.Clone(more)
	if targets == nil {
		targets = map[string]any{}
	}
	fields := map[string]reflect.Value{}
	taggedFields(reflect.ValueOf(target).Elem(), fields)
	for name, field := range fields {
		targets[name] = field.Addr().Interface()
	}
	found := p.Fields(n, what, targets)
	for name, value := range found {
		if field, ok := fields[name]; ok && IsNull(Resolve(value)) {
			field.SetZero()
		}
	}
	return found
}

// taggedFields gathers the fields with a name, and those of the inline structs.
func taggedFields(v reflect.Value, fields map[string]reflect.Value) {
	for i := range v.NumField() {
		name, options, _ := strings.Cut(v.Type().Field(i).Tag.Get("yaml"), ",")
		switch {
		case options == "inline":
			taggedFields(v.Field(i), fields)
		case name != "" && name != "-":
			fields[name] = v.Field(i)
		}
	}
}

// Known reports the unknown fields of a mapping that a type of another library
// decodes by itself, and those of the mappings inside.
func (p *Parser) Known(n *yaml.Node, what string, t reflect.Type) {
	n = Resolve(n)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if IsNull(n) || n.Kind != yaml.MappingNode || t.Kind() != reflect.Struct {
		return
	}
	types := map[string]reflect.Type{}
	others := structFields(t, types)
	for i := 0; i < len(n.Content); i += 2 {
		if key := n.Content[i]; !isMerge(key) && types[key.Value] == nil && others == nil {
			p.Errorf(key, "%w", UnknownField{key.Value, what})
		}
	}
	for name, value := range Children(n) {
		if known := cmp.Or(types[name], others); known != nil {
			p.Known(value, name, known)
		}
	}
}

// structFields gathers the types of the fields. It returns the type of those that can
// have any name, or nil.
func structFields(t reflect.Type, types map[string]reflect.Type) reflect.Type {
	var others reflect.Type
	for i := range t.NumField() {
		field := t.Field(i)
		name, options, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		switch {
		case strings.Contains(options, "inline") && field.Type.Kind() == reflect.Map:
			others = field.Type.Elem()
		case strings.Contains(options, "inline"):
			others = cmp.Or(structFields(field.Type, types), others)
		case name != "" && name != "-":
			types[name] = field.Type
		}
	}
	return others
}

// Children returns the values of a mapping, or nothing if it is something else.
func Children(n *yaml.Node) map[string]*yaml.Node {
	found := map[string]*yaml.Node{}
	if n = Resolve(n); n != nil && n.Kind == yaml.MappingNode {
		collect(n, found)
	}
	return found
}

// Required reports a field that is missing or empty. It returns false if the
// value cannot be used, an invalid one being already reported.
func (p *Parser) Required(parent *yaml.Node, found map[string]*yaml.Node, name, value string) bool {
	n := Resolve(found[name])
	switch {
	case IsNull(n):
		p.Errorf(Resolve(parent), "%s is required", name)
	case n.Kind == yaml.ScalarNode && n.Value == "":
		p.Errorf(n, "%s must not be empty", name)
	}
	return value != ""
}

// Exclusive reports two fields that are both set.
func (p *Parser) Exclusive(found map[string]*yaml.Node, a, b string) {
	if !IsNull(found[a]) && !IsNull(found[b]) {
		p.Errorf(found[b], "%s cannot be used with %s", b, a)
	}
}
