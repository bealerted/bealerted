package query

import (
	"slices"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/prometheus/promql/parser"
)

// Shape is what the form of an expression says about how easily it changes.
type Shape struct {
	// Reads tells whether it reads series at all.
	Reads bool
	// Shortest is the shortest time that it looks at, for the series with the least. It is zero if one
	// of them only counts with its last value.
	Shortest time.Duration
	// Range is the shortest range that it writes, or zero without any.
	Range time.Duration
	// LastTwo is the first function that only uses the last two values, such as irate.
	LastTwo string
	// OneEvent tells that a counter which moves once is enough: rate(x[5m]) > 0.
	OneEvent bool
	// Ratio tells that it compares a part of the events with all of them, and nothing else: a single
	// one may be 100%.
	Ratio bool
}

var (
	lastTwo  = []string{"irate", "idelta", "ideriv"}
	counters = []string{"rate", "increase", "irate", "increase_pure", "increase_prometheus", "rate_prometheus"}
	// totals are the aggregations that keep a value above zero if one of the series has it.
	totals = []string{"sum", "max", "avg", "topk"}
)

// Shape reads an expression. LogsQL and LogQL have none, as their queries always look at a period.
func (l Language) Shape(expr string) (Shape, bool) {
	root, ok := l.node(expr)
	if !ok {
		return Shape{}, false
	}
	s := Shape{}
	s.read(root, 0, false)
	if t, ok := l.Threshold(expr); ok && !t.Others {
		compared, _ := l.node(t.Expr)
		s.OneEvent = (t.Op == ">" || t.Op == "!=") && t.Value == 0 && compared.isCount()
		s.Ratio = compared.isRatio()
	}
	return s, true
}

func (l Language) node(expr string) (node, bool) {
	switch l {
	case PromQL:
		if parsed, err := promql.ParseExpr(expr); err == nil {
			return promNode(parsed), true
		}
	case MetricsQL:
		if parsed, err := metricsql.Parse(expr); err == nil {
			return metricsNode(parsed), true
		}
	}
	return node{}, false
}

// kind is what a node of an expression is, in both languages.
type kind int

const (
	other kind = iota
	series
	number
	function
	aggregation
	operator
)

// node is what matters here of an expression, in both languages.
type node struct {
	kind kind
	// name is the function, the aggregation or the operator, in lower case.
	name string
	// window is the range of what is inside, or zero.
	window time.Duration
	// enough tells that a comparison only keeps the values above a number, which is above zero. With
	// bool, it keeps them all, as 0 or 1.
	enough bool
	inside []node
}

// read finds the ranges. Window is how far the parents look, and smooth tells that one of them looks at
// several values of the function.
func (s *Shape) read(n node, window time.Duration, smooth bool) {
	if n.window > 0 {
		window += n.window
		if s.Range == 0 || window < s.Range {
			s.Range = window
		}
	}
	if n.kind == series {
		if !s.Reads || window < s.Shortest {
			s.Shortest = window
		}
		s.Reads = true
	}
	if n.kind == function && slices.Contains(lastTwo, n.name) && !smooth && s.LastTwo == "" {
		s.LastTwo = n.name
	}
	for _, one := range n.inside {
		s.read(one, window, smooth || n.window > 0)
	}
}

// isCount tells whether the value is above zero as soon as one counter moves.
func (n node) isCount() bool {
	switch n.kind {
	case function:
		return slices.Contains(counters, n.name)
	case aggregation:
		return slices.Contains(totals, n.name) && len(n.inside) > 0 && n.inside[len(n.inside)-1].isCount()
	}
	return false
}

// counts tells whether there is a count of events somewhere.
func (n node) counts() bool {
	return n.kind == function && slices.Contains(counters, n.name) || slices.ContainsFunc(n.inside, node.counts)
}

// isEnough tells whether an operator compares in a direction with a number above zero. With zero, it
// only avoids a division by zero.
func isEnough(operator, direction string, number float64) bool {
	return number > 0 && strings.TrimSuffix(operator, "=") == direction
}

// isRatio also accepts 100 * a / b, or 1 - a / b.
func (n node) isRatio() bool {
	if n.kind != operator || len(n.inside) != 2 {
		return false
	}
	left, right := n.inside[0], n.inside[1]
	switch {
	case left.kind == number:
		return right.isRatio()
	case right.kind == number:
		return left.isRatio()
	case n.name == "*" || n.name == "/":
		if left.isRatio() || right.isRatio() {
			return true
		}
	}
	// With sum(rate(a[5m])) > 10 on the right, there are always enough events.
	return n.name == "/" && left.counts() && right.counts() && !right.enough
}

func promNode(e parser.Expr) node {
	all := func(list ...parser.Expr) (nodes []node) {
		for _, one := range list {
			if one != nil {
				nodes = append(nodes, promNode(one))
			}
		}
		return nodes
	}
	switch e := e.(type) {
	case *parser.VectorSelector:
		return node{kind: series}
	case *parser.MatrixSelector:
		return node{window: e.Range, inside: all(e.VectorSelector)}
	case *parser.SubqueryExpr:
		return node{window: e.Range, inside: all(e.Expr)}
	case *parser.ParenExpr:
		return promNode(e.Expr)
	case *parser.StepInvariantExpr:
		return promNode(e.Expr)
	case *parser.UnaryExpr:
		return node{inside: all(e.Expr)}
	case *parser.NumberLiteral:
		return node{kind: number}
	case *parser.AggregateExpr:
		return node{kind: aggregation, name: e.Op.String(), inside: all(e.Param, e.Expr)}
	case *parser.BinaryExpr:
		if _, ok := constant(e); ok {
			return node{kind: number}
		}
		left, before := constant(e.LHS)
		right, after := constant(e.RHS)
		n := node{kind: operator, name: e.Op.String(), inside: all(e.LHS, e.RHS)}
		n.enough = !e.ReturnBool && (after && !before && isEnough(n.name, ">", right) || before && !after && isEnough(n.name, "<", left))
		return n
	case *parser.Call:
		return node{kind: function, name: e.Func.Name, inside: all(e.Args...)}
	}
	return node{}
}

func metricsNode(e metricsql.Expr) node {
	all := func(list ...metricsql.Expr) (nodes []node) {
		for _, one := range list {
			nodes = append(nodes, metricsNode(one))
		}
		return nodes
	}
	switch e := e.(type) {
	case *metricsql.MetricExpr:
		if len(e.LabelFilterss) == 0 {
			return node{}
		}
		return node{kind: series}
	case *metricsql.RollupExpr:
		n := node{inside: all(e.Expr)}
		if e.Window != nil {
			n.window = time.Duration(e.Window.Duration(time.Minute.Milliseconds())) * time.Millisecond
		}
		return n
	case *metricsql.NumberExpr:
		return node{kind: number}
	case *metricsql.AggrFuncExpr:
		return node{kind: aggregation, name: strings.ToLower(e.Name), inside: all(e.Args...)}
	case *metricsql.BinaryOpExpr:
		left, before := e.Left.(*metricsql.NumberExpr)
		right, after := e.Right.(*metricsql.NumberExpr)
		n := node{kind: operator, name: strings.ToLower(e.Op), inside: all(e.Left, e.Right)}
		n.enough = !e.Bool && (after && isEnough(n.name, ">", right.N) || before && isEnough(n.name, "<", left.N))
		return n
	case *metricsql.FuncExpr:
		name := strings.ToLower(e.Name)
		if name == "" && len(e.Args) == 1 {
			return metricsNode(e.Args[0])
		}
		return node{kind: function, name: name, inside: all(e.Args...)}
	}
	return node{}
}
