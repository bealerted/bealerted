package template

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	texttemplate "text/template"
	"text/template/parse"

	"github.com/bealerted/bealerted/internal/pattern"
)

// Whoever writes a rule, such as a team with a PrometheusRule, is not trusted with the time and the memory
// of the program. But text/template has no limit, and nothing stops it: functions that count are added to
// its trees, and those that write a text look at its length.

const (
	// maxText is the longest text that a template or one of its functions may write.
	maxText = 256 << 10
	// maxWork is about the number of characters that one text may read and write, 1 s at most.
	maxWork = 100_000_000
	// nodeWork is the work of each part of a loop, and queryWork the one of a query.
	nodeWork  = 400
	queryWork = 10_000
	// maxCalls is how many templates a text may call. It limits those that call themselves too.
	maxCalls = 20_000
	// quickWork is done even if the evaluation stops meanwhile.
	quickWork = 1_000_000
)

var (
	errLong = &limitError{fmt.Sprintf("the text is too long, %d KB at most", maxText>>10)}
	errWork = &limitError{"the text has too much to do: are its loops too long?"}
)

type limitError struct{ text string }

func (e *limitError) Error() string { return e.text }

// spend counts the work, and returns an error if there is too much.
func (run *runner) spend(work int) error {
	run.work += work
	if run.work > maxWork || work < 0 {
		return errWork
	}
	if run.work > quickWork && run.ctx != nil && run.ctx.Err() != nil {
		// Another evaluation may have the time.
		run.stopped = &QueryError{fmt.Errorf("the text takes too long: %w", run.ctx.Err())}
		return run.stopped
	}
	return nil
}

// written checks a text that a function wrote.
func (run *runner) written(text string) (string, error) {
	if len(text) > maxText {
		return "", errLong
	}
	return text, run.spend(len(text))
}

// limited is what a template writes.
type limited struct{ strings.Builder }

func (l *limited) Write(p []byte) (int, error) {
	if l.Len()+len(p) > maxText {
		return 0, errLong
	}
	return l.Builder.Write(p)
}

// text limits a function that changes a text.
func (run *runner) text(change func(string) string) func(string) (string, error) {
	return func(text string) (string, error) {
		if err := run.spend(len(text)); err != nil {
			return "", err
		}
		return run.written(change(text))
	}
}

// join limits a function that writes its arguments.
func (run *runner) join(write func(...any) string) func(...any) (string, error) {
	return func(args ...any) (string, error) {
		if sizeOf(args) > maxText {
			return "", errLong
		}
		return run.written(write(args...))
	}
}

var numbers = regexp.MustCompile(`[0-9]+`)

// printf may write an argument several times, and as many spaces as its format tells.
func (run *runner) printf(format string, args ...any) (string, error) {
	longest := 400 // A number such as 1e308.
	for _, arg := range args {
		if v := reflect.ValueOf(arg); v.IsValid() && v.CanInt() && strings.Contains(format, "*") {
			longest = max(longest, int(min(max(v.Int(), -v.Int()), maxText))) // The width may be an argument.
		}
		longest = max(longest, sizeOf(arg))
	}
	for _, number := range numbers.FindAllString(format, -1) {
		if len(number) > 6 {
			return "", errLong
		}
		width := 0
		for _, digit := range number {
			width = 10*width + int(digit-'0')
		}
		longest = max(longest, width)
	}
	if verbs := strings.Count(format, "%"); len(format)+sizeOf(args) > maxText || verbs*longest > 16*maxText {
		return "", errLong
	}
	return run.written(fmt.Sprintf(format, args...))
}

// sizeOf returns about the length of a value once written. It stops soon above the longest text.
func sizeOf(value any) int {
	switch v := value.(type) {
	case string:
		return len(v)
	case float64, int, bool, nil:
		return 8
	}
	size := 0
	var add func(v reflect.Value, depth int)
	add = func(v reflect.Value, depth int) {
		if size++; size > maxText || depth > 100 {
			size = maxText + 1
			return
		}
		switch v.Kind() {
		case reflect.String:
			size += v.Len()
		case reflect.Interface, reflect.Pointer:
			if !v.IsNil() {
				add(v.Elem(), depth+1)
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len() && size <= maxText; i++ {
				add(v.Index(i), depth+1)
			}
		case reflect.Map:
			for pairs := v.MapRange(); size <= maxText && pairs.Next(); {
				add(pairs.Key(), depth+1)
				add(pairs.Value(), depth+1)
			}
		case reflect.Struct:
			for i := 0; i < v.NumField() && v.Type().PkgPath() != "time"; i++ {
				add(v.Field(i), depth+1)
			}
		default:
			size += 8
		}
	}
	add(reflect.ValueOf(value), 0)
	return size
}

// expression compiles a regular expression that reads a text.
func (run *runner) expression(expr, text string) (*regexp.Regexp, error) {
	if err := new(pattern.Budget).Add(expr); err != nil {
		return nil, err
	}
	// Each character may be compared with all the expression. To compile it takes longer.
	if err := run.spend((len(text) + 50) * (pattern.Cost(expr) + 10)); err != nil {
		return nil, err
	}
	return regexp.Compile(expr)
}

func (run *runner) replace(expr, replacement, text string) (string, error) {
	re, err := run.expression(expr, text)
	if err != nil {
		return "", err
	}
	matches := 0
	if len(replacement) > 0 {
		re.ReplaceAllStringFunc(text, func(string) string { matches++; return "" })
	}
	if err := run.spend(matches * nodeWork); err != nil {
		return "", err
	}
	// Each $ writes at most the match, and all the matches are not longer than the text.
	if matches*len(replacement)+(strings.Count(replacement, "$")+1)*len(text) > 16*maxText {
		return "", errLong
	}
	return run.written(re.ReplaceAllString(text, replacement))
}

// The functions that count are not known when a text is parsed, so nobody can call them.
const (
	stepName = "bealerted_step"
	callName = "bealerted_call"
	keepName = "bealerted_keep"
)

func (run *runner) counters() texttemplate.FuncMap {
	return texttemplate.FuncMap{
		stepName: func(nodes int) (string, error) { return "", run.spend(nodes * nodeWork) },
		callName: func(nodes int) (string, error) {
			if run.calls++; run.calls > maxCalls {
				return "", errWork
			}
			return "", run.spend(nodes * nodeWork)
		},
		keepName: func(value any) (any, error) { // The result of a method.
			if size := sizeOf(value); size > maxText {
				return nil, errLong
			} else if err := run.spend(size); err != nil {
				return nil, err
			}
			return value, nil
		},
	}
}

// count adds the functions that count to a tree, once.
func count(tree *parse.Tree, called bool) error {
	if tree == nil {
		return nil
	}
	nodes, err := countList(tree.Root)
	if err != nil || !called {
		return err
	}
	return prepend(tree.Root, callName, nodes)
}

// countList returns how many parts a list has, without those of its loops, which have their own count.
func countList(list *parse.ListNode) (nodes int, err error) {
	if list == nil {
		return 0, nil
	}
	for _, node := range list.Nodes {
		nodes++
		var branch *parse.BranchNode
		switch n := node.(type) {
		case *parse.ActionNode:
			countPipe(n.Pipe)
			continue
		case *parse.TemplateNode:
			countPipe(n.Pipe)
			continue
		case *parse.IfNode:
			branch = &n.BranchNode
		case *parse.WithNode:
			branch = &n.BranchNode
		case *parse.RangeNode:
			branch = &n.BranchNode
		default:
			continue
		}
		countPipe(branch.Pipe)
		inside, err := countList(branch.List)
		if err != nil {
			return 0, err
		}
		if node.Type() == parse.NodeRange {
			if err := prepend(branch.List, stepName, inside+1); err != nil {
				return 0, err
			}
			inside = 0
		}
		other, err := countList(branch.ElseList)
		if err != nil {
			return 0, err
		}
		nodes += inside + other
	}
	return nodes, nil
}

func prepend(list *parse.ListNode, name string, nodes int) error {
	counter, err := parse.Parse(textName, fmt.Sprintf("{{%s %d}}", name, nodes), "", "", map[string]any{name: fmt.Sprint})
	if err != nil {
		return err
	}
	if list == nil {
		return errors.New("a loop has no content")
	}
	list.Nodes = append([]parse.Node{counter[textName].Root.Nodes[0]}, list.Nodes...)
	return nil
}

// growing are the methods of times whose result may be longer than their argument.
var growing = map[string]bool{"Format": true, "AppendFormat": true, "AppendText": true, "AppendBinary": true}

var keep = func() *parse.CommandNode {
	tree, err := parse.Parse(textName, "{{"+keepName+"}}", "", "", map[string]any{keepName: fmt.Sprint})
	if err != nil {
		panic(err)
	}
	return tree[textName].Root.Nodes[0].(*parse.ActionNode).Pipe.Cmds[0]
}()

// countPipe limits the result of the methods, which are not functions of this package.
func countPipe(pipe *parse.PipeNode) {
	if pipe == nil {
		return
	}
	var commands []*parse.CommandNode
	for _, command := range pipe.Cmds {
		commands = append(commands, command)
		for _, arg := range command.Args {
			countArgument(arg)
		}
		var names []string
		switch first := command.Args[0].(type) {
		case *parse.FieldNode:
			names = first.Ident
		case *parse.VariableNode:
			names = first.Ident
		case *parse.ChainNode:
			names = first.Field
		}
		if len(names) > 0 && growing[names[len(names)-1]] {
			commands = append(commands, keep)
		}
	}
	pipe.Cmds = commands
}

func countArgument(node parse.Node) {
	switch n := node.(type) {
	case *parse.PipeNode:
		countPipe(n)
	case *parse.ChainNode:
		countArgument(n.Node)
	}
}
