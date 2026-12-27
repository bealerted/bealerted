package query

import (
	"math"

	"github.com/VictoriaMetrics/metricsql"
	"github.com/prometheus/prometheus/promql/parser"
)

// Threshold is a comparison of an expression with a number, such as the one of most of the rules.
type Threshold struct {
	// Expr is the expression that is compared.
	Expr string
	// Op is the comparison, with the expression on its left: ">", ">=", "<", "<=", "==" or "!=".
	Op    string
	Value float64
	// Others tells that the rule also has other conditions, after "and" or "unless".
	Others bool
}

// turned has the operators once their sides are exchanged.
var turned = map[string]string{">": "<", ">=": "<=", "<": ">", "<=": ">=", "==": "==", "!=": "!="}

// Threshold finds the comparison that decides which values an expression keeps. There is none if
// it compares two series, or if it does something with the result. LogsQL has none.
func (l Language) Threshold(expr string) (Threshold, bool) {
	switch l {
	case PromQL:
		if parsed, err := promql.ParseExpr(expr); err == nil {
			return promThreshold(parsed)
		}
	case MetricsQL:
		if parsed, err := metricsql.Parse(expr); err == nil {
			return metricsThreshold(parsed)
		}
	case LogQL:
		if parsed, err := parseLogQL(expr); err == nil && parsed.threshold != nil {
			return *parsed.threshold, true
		}
	}
	return Threshold{}, false
}

func promThreshold(e parser.Expr) (Threshold, bool) {
	for {
		inside, ok := e.(*parser.ParenExpr)
		if !ok {
			break
		}
		e = inside.Expr
	}
	b, ok := e.(*parser.BinaryExpr)
	switch {
	case !ok:
		return Threshold{}, false
	case b.Op == parser.LAND || b.Op == parser.LUNLESS:
		// The values are those of the left side.
		t, ok := promThreshold(b.LHS)
		t.Others = true
		return t, ok
	case !b.Op.IsComparisonOperator() || b.ReturnBool:
		return Threshold{}, false
	}
	compared, op := b.LHS, b.Op.String()
	value, ok := constant(b.RHS)
	if !ok {
		compared, op = b.RHS, turned[op]
		value, ok = constant(b.LHS)
	}
	if !ok || compared.Type() != parser.ValueTypeVector {
		return Threshold{}, false
	}
	return Threshold{Expr: compared.String(), Op: op, Value: value}, true
}

// constant computes an expression without series, such as 5 * 60.
func constant(e parser.Expr) (float64, bool) {
	switch e := e.(type) {
	case *parser.NumberLiteral:
		return e.Val, finite(e.Val)
	case *parser.ParenExpr:
		return constant(e.Expr)
	case *parser.UnaryExpr:
		v, ok := constant(e.Expr)
		if e.Op == parser.SUB {
			v = -v
		}
		return v, ok
	case *parser.BinaryExpr:
		left, ok := constant(e.LHS)
		right, also := constant(e.RHS)
		if !ok || !also {
			return 0, false
		}
		var v float64
		switch e.Op {
		case parser.ADD:
			v = left + right
		case parser.SUB:
			v = left - right
		case parser.MUL:
			v = left * right
		case parser.DIV:
			v = left / right
		case parser.POW:
			v = math.Pow(left, right)
		default:
			return 0, false
		}
		return v, finite(v)
	}
	return 0, false
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// The parser of MetricsQL already computes the numbers and removes the useless parentheses.
func metricsThreshold(e metricsql.Expr) (Threshold, bool) {
	b, ok := e.(*metricsql.BinaryOpExpr)
	switch {
	case !ok:
		return Threshold{}, false
	case b.Op == "and" || b.Op == "unless":
		t, ok := metricsThreshold(b.Left)
		t.Others = true
		return t, ok
	case !metricsql.IsBinaryOpCmp(b.Op) || b.Bool:
		return Threshold{}, false
	}
	compared, op := b.Left, b.Op
	number, ok := b.Right.(*metricsql.NumberExpr)
	if !ok {
		compared, op = b.Right, turned[op]
		number, ok = b.Left.(*metricsql.NumberExpr)
	}
	if !ok || !finite(number.N) {
		return Threshold{}, false
	}
	return Threshold{Expr: string(compared.AppendString(nil)), Op: op, Value: number.N}, true
}
