package template

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	texttemplate "text/template"
	"text/template/parse"
	"time"

	"github.com/bealerted/bealerted/internal/pattern"
)

// Whoever writes a rule, such as a team with a PrometheusRule, is not trusted with the time and the memory
// of the program. But text/template has no limit, and nothing stops it: functions that count are added to
// its trees, and those that write a text look at its length.

const (
	// maxText is the longest text that a function may write, and maxResult the one of a label or an
	// annotation: each alert keeps its own.
	maxText   = 256 << 10
	maxResult = 64 << 10
	// shortText is the length of the texts that are not counted together, and maxLong the one of the
	// others for a rule and all its alerts.
	shortText = 4 << 10
	maxLong   = 16 << 20
	// maxWork is about the number of characters that one text may read and write, 1 s at most.
	maxWork = 100_000_000
	// nodeWork is the work of each part of a text, and queryWork the one of a query.
	nodeWork  = 400
	queryWork = 10_000
	// maxArgs is for args: a loop sorts them each time.
	maxArgs = 100
	// maxCalls is how many templates a text may call. It limits those that call themselves too.
	maxCalls = 20_000
	// quickWork and quickTime are for a text that does not wait for the others. Most of them need less than
	// 1000 times this.
	quickWork = 1_000_000
	quickTime = 50 * time.Millisecond
	// maxTime is for a text, without its queries, and maxSlow for the texts of a rule that are not quick.
	maxTime = 3 * time.Second
	maxSlow = 5 * time.Second
	// maxGroups is how many groups a regular expression may have.
	maxGroups = 200
)

// Total is what the texts of a rule use together during an evaluation. Its zero value is ready to use.
type Total struct {
	long int
	slow time.Duration
}

// long is for the texts that are not quick, one at a time: whoever writes the rules of a namespace cannot use
// all the processors, and those of the others go on.
var long = make(chan struct{}, 1)

var (
	errLong   = &limitError{fmt.Sprintf("the text is too long, %d KB at most", maxText>>10)}
	errResult = &limitError{fmt.Sprintf("the text is too long, %d KB at most", maxResult>>10)}
	errTotal  = &limitError{"the texts of this rule are too long together"}
	errWork   = &limitError{"the text has too much to do: are its loops too long?"}
)

type limitError struct{ text string }

func (e *limitError) Error() string { return e.text }

// step counts parts of a text before they are executed. They may compare or convert the longest text.
func (run *runner) step(parts int) (string, error) {
	return "", run.spend(parts * (nodeWork + run.longest/8))
}

// spend counts the work, and returns an error if there is too much.
func (run *runner) spend(work int) error {
	run.work += work
	if run.work > maxWork || work < 0 {
		return errWork
	}
	spent := time.Since(run.started) - run.queries
	if !run.slow {
		share := 1
		if run.ctx != nil && run.ctx.Err() != nil {
			share = 10 // There may be many other texts.
		}
		if run.work <= quickWork/share && spent <= quickTime/time.Duration(share) {
			return nil
		}
		if run.env.Total != nil && run.env.Total.slow > maxSlow {
			return errWork
		}
		if err := run.wait(); err != nil {
			return err
		}
		spent = time.Since(run.started) - run.queries
	}
	if spent > maxTime {
		return errWork
	}
	return run.ended()
}

// wait waits for the other texts that are not quick.
func (run *runner) wait() error {
	if err := run.ended(); err != nil {
		return err
	}
	var done <-chan struct{}
	if run.ctx != nil {
		done = run.ctx.Done()
	}
	start := time.Now()
	select {
	case long <- struct{}{}:
	case <-done:
		return run.ended()
	}
	run.slow, run.since = true, time.Now()
	run.queries += run.since.Sub(start)
	return nil
}

// ended returns an error if the evaluation stopped. Another one may have the time.
func (run *runner) ended() error {
	if run.ctx == nil || run.ctx.Err() == nil {
		return nil
	}
	run.stopped = &QueryError{fmt.Errorf("the text takes too long: %w", run.ctx.Err())}
	return run.stopped
}

// finish lets the next text that is not quick go on.
func (run *runner) finish() {
	if !run.slow {
		return
	}
	<-long
	if run.env.Total != nil {
		run.env.Total.slow += time.Since(run.since)
	}
}

// add counts a text that an alert keeps.
func (t *Total) add(text string) error {
	if t == nil || len(text) <= shortText {
		return nil
	}
	if t.long += len(text); t.long > maxLong {
		return errTotal
	}
	return nil
}

// written checks a text that a function wrote.
func (run *runner) written(text string) (string, error) {
	if len(text) > maxText {
		return "", errLong
	}
	run.longest = max(run.longest, len(text))
	return text, run.spend(len(text))
}

// limited is what a template writes.
type limited struct{ strings.Builder }

func (l *limited) Write(p []byte) (int, error) {
	if l.Len()+len(p) > maxResult {
		return 0, errResult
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

// read counts the arguments of a function.
func (run *runner) read(args []any) error {
	size := sizeOf(args)
	if size > maxText {
		return errLong
	}
	return run.spend(4 * size) // Maps are sorted.
}

// join limits a function that writes its arguments.
func (run *runner) join(write func(...any) string) func(...any) (string, error) {
	return func(args ...any) (string, error) {
		if err := run.read(args); err != nil {
			return "", err
		}
		return run.written(write(args...))
	}
}

// verbs are those of a format, with the width and the precision that they give.
var verbs = regexp.MustCompile(`(?s)%[-+# 0]*(?:\[[^\]]*\])?(\*|[0-9]+)?(?:\.(?:\[[^\]]*\])?(\*|[0-9]+)?)?(?:\[[^\]]*\])?.`)

// printf may write an argument several times, and as many spaces as its format tells.
func (run *runner) printf(format string, args ...any) (string, error) {
	if err := run.read(args); err != nil {
		return "", err
	}
	if err := run.spend(10 * len(format)); err != nil {
		return "", err
	}
	longest, widest := 400, 0 // A number such as 1e308, and a width that is an argument.
	for _, arg := range args {
		if v := reflect.ValueOf(arg); v.IsValid() && v.CanInt() {
			widest = max(widest, int(min(max(v.Int(), -v.Int()), maxText)))
		}
		longest = max(longest, sizeOf(arg))
	}
	size := len(format)
	for _, verb := range verbs.FindAllStringSubmatch(format, -1) {
		size += longest
		for _, width := range verb[1:] {
			if width == "*" {
				size += widest
			} else if width != "" {
				number, err := strconv.Atoi(width)
				if err != nil || number > maxText {
					return "", errLong
				}
				size += number
			}
		}
		if size > 16*maxText {
			return "", errLong
		}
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
	var budget pattern.Budget
	if err := budget.Add(expr); err != nil {
		return nil, err
	}
	if budget.Groups() > maxGroups {
		return nil, &limitError{fmt.Sprintf("the regular expression has too many groups, %d at most", maxGroups)}
	}
	// It may start at each character, which is then compared with all its parts, and they copy the groups.
	if err := run.spend(50*(budget.Cost()+10) + len(text)*(budget.Size()+2)*(1+budget.Groups()/8)); err != nil {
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
		stepName: run.step,
		callName: func(parts int) (string, error) {
			if run.calls++; run.calls > maxCalls {
				return "", errWork
			}
			return run.step(parts)
		},
		keepName: func(value any) (any, error) { // The result of a method.
			if size := sizeOf(value); size > maxText {
				return nil, errLong
			} else if err := run.spend(size); err != nil {
				return nil, err
			} else {
				run.longest = max(run.longest, size)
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
	if err := countList(tree.Root); err != nil || !called {
		return err
	}
	return prepend(tree.Root, callName, 1)
}

// maxStep is how many parts are counted together: what they do depends on the texts of that moment.
const maxStep = 20

// countList adds a counter before the parts of a list, and in the lists that are inside.
func countList(list *parse.ListNode) error {
	if list == nil {
		return nil
	}
	var nodes, waiting []parse.Node
	weight := 1 // A loop may be empty.
	flush := func() error {
		step, err := counter(stepName, weight)
		nodes, waiting, weight = append(append(nodes, step), waiting...), nil, 0
		return err
	}
	for _, node := range list.Nodes {
		size := 1
		var branch *parse.BranchNode
		switch n := node.(type) {
		case *parse.ActionNode:
			size += countPipe(n.Pipe)
		case *parse.TemplateNode:
			size += countPipe(n.Pipe)
		case *parse.IfNode:
			branch = &n.BranchNode
		case *parse.WithNode:
			branch = &n.BranchNode
		case *parse.RangeNode:
			branch = &n.BranchNode
		}
		if branch != nil {
			size += countPipe(branch.Pipe)
			if err := errors.Join(countList(branch.List), countList(branch.ElseList)); err != nil {
				return err
			}
		}
		if len(waiting) > 0 && weight+size > maxStep {
			if err := flush(); err != nil {
				return err
			}
		}
		waiting, weight = append(waiting, node), weight+size
	}
	if err := flush(); err != nil {
		return err
	}
	list.Nodes = nodes
	return nil
}

func counter(name string, weight int) (parse.Node, error) {
	trees, err := parse.Parse(textName, fmt.Sprintf("{{%s %d}}", name, weight), "", "", map[string]any{name: fmt.Sprint})
	if err != nil {
		return nil, err
	}
	return trees[textName].Root.Nodes[0], nil
}

func prepend(list *parse.ListNode, name string, weight int) error {
	node, err := counter(name, weight)
	if err != nil {
		return err
	}
	list.Nodes = append([]parse.Node{node}, list.Nodes...)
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

// countPipe returns how many parts a pipeline has, and limits the result of the methods, which are not
// functions of this package.
func countPipe(pipe *parse.PipeNode) (size int) {
	if pipe == nil {
		return 0
	}
	var commands []*parse.CommandNode
	for _, command := range pipe.Cmds {
		commands = append(commands, command)
		for _, arg := range command.Args {
			size += 1 + countArgument(arg)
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
	return size
}

func countArgument(node parse.Node) int {
	switch n := node.(type) {
	case *parse.PipeNode:
		return countPipe(n)
	case *parse.ChainNode:
		return countArgument(n.Node)
	}
	return 0
}

// Simple reads a template that only has the functions of text/template, with the same limits. The result
// executes it. An unknown key is an error.
func Simple(name, text string) (func(data any) (string, error), error) {
	run := &runner{}
	all, own := functions(run), texttemplate.FuncMap{}
	for _, one := range []string{"print", "println", "printf", "html", "js", "urlquery"} {
		own[one] = all[one]
	}
	parsed, err := texttemplate.New(name).Funcs(own).Option("missingkey=error").Parse(text)
	if err != nil {
		return nil, err
	}
	for _, t := range parsed.Templates() {
		if err := count(t.Tree, true); err != nil {
			return nil, err
		}
	}
	parsed.Funcs(run.counters())
	return func(data any) (string, error) {
		run.start(nil, Env{}, text) //nolint:staticcheck // There is no query to stop.
		defer run.finish()
		return run.write(parsed, data)
	}, nil
}
