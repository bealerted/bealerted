package test

import (
	"testing"

	"github.com/bealerted/bealerted/internal/query"
)

func TestQueryCheck(t *testing.T) {
	tests := []struct {
		language query.Language
		expr     string
		valid    bool
	}{
		{query.PromQL, "rate(errors_total[5m]) > 0", true},
		{query.PromQL, "1", true},
		{query.PromQL, `{"métrique.été"}`, true},
		{query.PromQL, "sort_by_label(up, \"job\")", true}, // experimental
		{query.PromQL, "rate(errors_total)", false},        // MetricsQL only
		{query.PromQL, "up default 0", false},              // MetricsQL only
		{query.PromQL, "up[5m]", false},
		{query.PromQL, `"text"`, false},
		{query.PromQL, "sum(", false},
		{query.MetricsQL, "rate(errors_total) default 0", true},
		{query.MetricsQL, "sum(", false},
		{query.LogsQL, "error | stats by (host) count() errors", true},
		{query.LogsQL, "_time:5m error | stats count() errors | filter errors:>10", true},
		{query.LogsQL, "error", false},
		{query.LogsQL, "* | stats by (_time:1m) count() n", false},
		{query.LogsQL, "* | stats by (", false},
		{query.LogQL, `sum(rate({app="shop"} |= "error" [5m])) > 1`, true},
		{query.LogQL, `{app="shop"}`, false},
		{"SQL", "SELECT 1", false},
	}
	for _, tt := range tests {
		if err := tt.language.Check(tt.expr); (err == nil) != tt.valid {
			t.Errorf("%s: %s: error = %v, want valid = %t", tt.language, tt.expr, err, tt.valid)
		}
	}
}

func TestQueryHasTimeFilter(t *testing.T) {
	for expr, want := range map[string]bool{
		"error | stats count() n":                    false,
		"_time:5m error | stats count() n":           true,
		"error _time:5m offset 1h | stats count() n": true,
	} {
		got, err := query.HasTimeFilter(expr)
		if err != nil || got != want {
			t.Errorf("%s: got %t, %v, want %t", expr, got, err, want)
		}
	}
	if _, err := query.HasTimeFilter("error"); err == nil {
		t.Error("no error for a query without stats")
	}
}
