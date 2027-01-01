package test

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metricsql"

	"github.com/bealerted/bealerted/internal/query"
)

// The size of the WITH templates of MetricsQL may double with each of them: a short expression must not use
// all the memory.
func TestTemplatesTooLong(t *testing.T) {
	// chain defines many templates, where each one uses the one before.
	chain := func(format, end string) string {
		list := []string{"x0 = a"}
		for i := 1; i <= 60; i++ {
			list = append(list, strings.NewReplacer("NEW", fmt.Sprint("x", i), "OLD", fmt.Sprint("x", i-1)).Replace(format))
		}
		return "WITH (" + strings.Join(list, ", ") + ") " + end
	}
	nested := func(call string, end string) string { return strings.Repeat(call, 60) + "a" + strings.Repeat(end, 60) }
	for name, expr := range map[string]string{
		"sum":            chain("NEW = OLD + OLD", "x60 > 5"),
		"small letters":  strings.Replace(chain("NEW = OLD + OLD", "x60 > 5"), "WITH", "with", 1),
		"comment":        strings.Replace(chain("NEW = OLD + OLD", "x60 > 5"), "WITH", "WITH # a\n", 1),
		"escaped":        strings.ReplaceAll(chain("NEW = OLD + OLD", "x60 > 5"), "x", `\x78`),
		"functions":      strings.Replace(chain("NEW(q) = OLD(q) + OLD(q)", "x60(up)"), "x0 = a", "x0(q) = q", 1),
		"text":           strings.Replace(chain("NEW = OLD + OLD", "{a=x60}"), "x0 = a", `x0 = "aaaa"`, 1),
		"filters":        strings.Replace(chain("NEW = {OLD, OLD}", "up{x60}"), "x0 = a", `x0 = {a="b"}`, 1),
		"quoted":         strings.Replace(chain("NEW = {OLD, OLD}", `{"x60"}`), "x0 = a", `x0 = {a="b"}`, 1),
		"argument":       "WITH (f(q) = q + q) " + nested("f(", ")"),
		"in an argument": "WITH (rate(z) = rate(z) + rate(z) + rate(z), f(q) = q) " + strings.Replace(nested("f(", ")"), "a", "rate(a)", 1),
		"grouping":       "WITH (sum(q) = sum by (job) (q) + q + q) " + nested("sum by (job) (", ")"),
		"inside":         "sum(rate(a[5m])) / (" + chain("NEW = OLD + OLD", "x60") + ")",
		"in a template":  "WITH (y = " + chain("NEW = OLD + OLD", "x60") + ") y",
		"time to fill":   nested("ttf(", ")"),
		"resource usage": nested("ru(1, ", ")"),
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			err := query.MetricsQL.Check(expr)
			if err == nil || !strings.Contains(err.Error(), "too long") || time.Since(start) > time.Second {
				t.Errorf("after %s: %v", time.Since(start), err)
			}
			if _, ok := query.MetricsQL.Threshold(expr); ok {
				t.Error("there is a threshold")
			}
			if _, ok := query.MetricsQL.Shape(expr); ok {
				t.Error("there is a shape")
			}
			_, _ = query.MetricsQL.Needs(expr)
		})
	}
	for _, expr := range []string{
		`WITH (f = {job="a"}, rps(q) = sum(rate(q{f}[5m])) by (host)) rps(errors) / rps(requests) > 0.05`,
		`WITH (x = 5m) rate(a[x]) > 1`, `ru(free, total) > 90`, `ttf(free) < 3600`, `alias(up, "with") == 0`, `{a="\\", b='"with (x'} > 1`,
		chainOf(9),
		strings.Repeat("a + ", 2000) + `label_set(b, "with", "x")`,
		"WITH (f(q) = q) " + nested("f(", ")"), `WITH (x = a # with (
			) x > 1`, `\x77ith + {"with"} > 1`,
	} {
		if err := query.MetricsQL.Check(expr); err != nil {
			t.Errorf("%.80s: %v", expr, err)
		}
		if _, err := metricsql.Parse(expr); err != nil {
			t.Errorf("%.80s: %v", expr, err)
		}
	}
}

func chainOf(levels int) string {
	e := "WITH (x0 = a"
	for i := 1; i <= levels; i++ {
		e += fmt.Sprintf(", x%d = x%d + x%[2]d", i, i-1)
	}
	return e + fmt.Sprintf(") x%d > 5", levels)
}

// What an expression costs follows its length, also without any template.
func TestTemplatesCost(t *testing.T) {
	expr := strings.Repeat("a + ", 2000) + `label_set(b, "with", "x")`
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := query.MetricsQL.Check(expr); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if used := (after.TotalAlloc - before.TotalAlloc) >> 20; used > 50 {
		t.Errorf("%d MB for %d bytes", used, len(expr))
	} else {
		t.Logf("%d MB", used)
	}
	// The arguments of a call inside calls are read again for each of them.
	start := time.Now()
	if err := query.MetricsQL.Check("WITH (f(q) = 1) " + strings.Repeat("f(", 20000) + "a" + strings.Repeat(")", 20000)); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Error(err)
	}
	if spent := time.Since(start); spent > 5*time.Second {
		t.Errorf("after %s", spent)
	}
}
