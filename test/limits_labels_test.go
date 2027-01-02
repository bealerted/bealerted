package test

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// Without room for its texts, an alert still starts, whether its rule adds labels or not.
func TestLimitsLabelWithoutRoom(t *testing.T) {
	for _, l := range []map[string]string{nil, {"severity": "critical"}} {
		account := template.NewAccount()
		rule := func(name, text string) *evaluation.AlertingRule {
			g, err := evaluation.NewGroup("f", rules.Group{Name: "g", Rules: []rules.Rule{{Alert: name, Expr: "1", Labels: l, Annotations: map[string]string{"a": text}}}}, evaluation.Options{Interval: time.Minute, Account: account}, nil, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			return g.Rules()[0]
		}
		var many datasource.Result
		for i := range 2500 {
			many.Samples = append(many.Samples, sample(1, labels{"n": strconv.Itoa(i)}))
		}
		big := rule("Big", `{{$labels.n}}`+strings.Repeat("x", 60000))
		out, err := big.Eval(t.Context(), time.Now(), many, nil)
		if err != nil || len(out.Changes) != 2500 {
			t.Errorf("labels %v: %d alerts leave, %v", l, len(out.Changes), err)
		}
		// Fill what the namespace has, as another rule does, then a small alert.
		_ = account.Keep(100 << 20)
		out, err = rule("Small", "down").Eval(t.Context(), time.Now(), up, nil)
		if err != nil || len(out.Changes) != 1 {
			t.Errorf("labels %v: another alert of the namespace: %d changes, %v", l, len(out.Changes), err)
		}
	}
}
