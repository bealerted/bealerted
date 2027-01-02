package test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/datasource"
	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/template"
)

// No alert waits for the search of someone, and a search ends.
func TestLimitsHistory(t *testing.T) {
	store, err := history.Open(history.Options{Retention: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	one := func(i int) *alert.Alert {
		return alert.New(model.Alert{
			Labels:   model.LabelSet{"alertname": "DiskFull", "instance": model.LabelValue(fmt.Sprintf("server-%05d.production.eu-west-1.compute.example.com:9100", i))},
			StartsAt: now.Add(-time.Minute), EndsAt: now.Add(time.Hour),
		}, now, false)
	}
	var all []*alert.Alert
	for i := range 20_000 {
		all = append(all, one(i))
	}
	store.Add(all)
	filter, err := alertmanager.ReadFilter([]string{`instance=~"(?:.?){320}!"`})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		_, err := store.List(context.Background(), history.Query{Matchers: filter.Matchers, Firing: true, Resolved: true, Limit: 100})
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	store.Add([]*alert.Alert{one(99_999)})
	if err := store.Flush(); err != nil {
		t.Error(err)
	}
	if waited := time.Since(start); waited > time.Second {
		t.Errorf("a new alert waits %s for the search", waited)
	}
	if err := <-done; !errors.Is(err, history.ErrSlow) {
		t.Errorf("the search: %v", err)
	}
	if spent := time.Since(start); spent > 10*time.Second {
		t.Errorf("the search took %s", spent)
	}

	b := startBealerted(t, freeAddress(t), localAccounts(t))
	bob := b.loginAt(ownAPI, "bob", "two")
	for count, want := range map[int]int{20: 200, 21: 400} {
		if response, body := b.logged(bob, "GET", "/api/bealerted/v1/history?state=firing"+strings.Repeat("&word=x", count), ""); response.StatusCode != want {
			t.Errorf("%d words: %d %.200s", count, response.StatusCode, body)
		}
	}
}

// A namespace cannot keep more than its part with the labels of its series.
func TestLimitsSeries(t *testing.T) {
	account := template.NewAccount()
	rule := func(account *template.Account) *evaluation.AlertingRule {
		g, err := evaluation.NewGroup("f", rules.Group{Name: "g", Rules: []rules.Rule{{Alert: "A", Expr: "1"}}}, evaluation.Options{Interval: time.Minute, Account: account}, nil, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return g.Rules()[0]
	}
	series := func(count, size int) (result datasource.Result) {
		for i := range count {
			result.Samples = append(result.Samples, sample(1, labels{"n": strconv.Itoa(i), "x": strings.Repeat("x", size)}))
		}
		return result
	}
	// Many evaluations count once.
	first := rule(account)
	for range 20 {
		if _, err := first.Eval(t.Context(), time.Now(), series(20_000, 100), nil); err != nil {
			t.Fatal(err)
		}
	}
	second := rule(account)
	for name, result := range map[string]datasource.Result{"long labels": series(10, 5<<20), "many series": series(200_000, 1)} {
		if _, err := second.Eval(t.Context(), time.Now(), result, nil); err == nil || !strings.Contains(err.Error(), "of this namespace") || len(second.Alerts()) != 0 {
			t.Errorf("%s: %d alerts, %v", name, len(second.Alerts()), err)
		}
	}
	// What was refused is not counted, and the others have their own.
	if _, err := second.Eval(t.Context(), time.Now(), series(20_000, 100), nil); err != nil {
		t.Error(err)
	}
	// Without room for the texts, the alerts still start.
	account = template.NewAccount()
	_ = account.Keep(200 << 20)
	if out, err := rule(account).Eval(t.Context(), time.Now(), series(10, 100), nil); err != nil || len(out.Changes) != 10 {
		t.Errorf("without texts: %d alerts, %v", len(out.Changes), err)
	}
	for name, account := range map[string]*template.Account{"another namespace": template.NewAccount(), "a file": nil} {
		if _, err := rule(account).Eval(t.Context(), time.Now(), series(10, 2<<20), nil); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The answers to the queries of one short text are limited together, and count for the namespace.
func TestLimitsTemplateQueries(t *testing.T) {
	big := strings.Repeat("x", 5<<20)
	for name, tt := range map[string]struct {
		account *template.Account
		used    int
		queries int
		want    string
	}{
		"a file":         {nil, 0, 10, "the queries of the templates of this rule give too much"},
		"a namespace":    {template.NewAccount(), 0, 10, "the queries of the templates of this rule give too much"},
		"what they left": {template.NewAccount(), 80 << 20, 4, "too many texts"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_ = tt.account.Keep(tt.used)
				querier := &fakeQuerier{answer: func(_ context.Context, q datasource.Query) (datasource.Result, error) {
					value := "b"
					if strings.HasPrefix(q.Expr, "big") {
						value = big
					}
					if owned := tt.account != nil; owned != (q.MaxResponse > 0) {
						t.Errorf("the answers have %d bytes at most", q.MaxResponse)
					}
					return datasource.Result{Samples: []datasource.Sample{sample(7, labels{"a": value})}}, nil
				}}
				group := rules.Group{Name: "g", Rules: []rules.Rule{{Alert: "A", Expr: "up", Annotations: map[string]string{"a": `{{range $i := 9000}}{{$x := query (printf "big + %d" $i)}}{{end}}`}}}}
				g, logs := runGroup(t, group, evaluation.Options{Interval: time.Minute, Account: tt.account}, querier, 119*time.Second)
				alerts := g.Rules()[0].Alerts()
				if len(alerts) != 1 || !strings.Contains(alerts[0].Annotations["a"], tt.want) {
					t.Errorf("alerts: %v, logs: %.1000s", alerts, logs)
				}
				count := 0
				for _, q := range querier.queries {
					if q.Expr == fmt.Sprintf("big + %d", tt.queries) {
						t.Errorf("more than %d answers", tt.queries)
					}
					if q.Expr == "big + 1" {
						count++
					}
				}
				if count == 0 {
					t.Error("no query")
				}
			})
			// Nothing stays counted after the evaluations, but the alert.
			tt.account.Release(tt.used)
			if err := tt.account.Keep(99 << 20); err != nil {
				t.Error(err)
			}
		})
	}
}
