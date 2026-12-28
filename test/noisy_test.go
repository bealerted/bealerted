package test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/evaluation"
	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/noise"
	"github.com/bealerted/bealerted/internal/rules"
	"github.com/bealerted/bealerted/internal/service"
)

var noisyNow = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// noisyReader has alerts whose times are before noisyNow. An alert of length 0 still fires.
type noisyReader struct{ noise.Reader }

func (r *noisyReader) add(labels string, ago, length time.Duration, receivers ...string) {
	set := model.LabelSet{}
	for part := range strings.SplitSeq(labels, ",") {
		name, value, _ := strings.Cut(part, "=")
		set[model.LabelName(name)] = model.LabelValue(value)
	}
	a := history.Alert{Labels: set, StartsAt: noisyNow.Add(-ago), Receivers: receivers}
	if length > 0 {
		a.EndsAt = a.StartsAt.Add(length)
	}
	r.Add(a)
}

func (r *noisyReader) report(rules map[string][]noise.Rule) noise.Report {
	return r.Report(noisyNow.Add(-30*24*time.Hour), noisyNow, rules)
}

func noisyNames(list []noise.Alert) string {
	var names []string
	for _, a := range list {
		names = append(names, a.Name)
	}
	return strings.Join(names, " ")
}

func TestNoisyLists(t *testing.T) {
	var r noisyReader
	const day = 24 * time.Hour
	for i := range 6 {
		ago := time.Duration(i+1) * day
		r.add("alertname=Often,host=a", ago, time.Hour, "team")
		r.add("alertname=Often,host=b", ago, 3*time.Hour)
		if i < 4 {
			r.add("alertname=Rare", ago, time.Hour)
		}
		if i < 3 {
			r.add("alertname=Blip", ago, 5*time.Minute)
			r.add("alertname=Half", ago, time.Minute)
			r.add("alertname=Mostly", ago, time.Minute)
		}
		if i < 2 {
			r.add("alertname=Twice", ago, time.Second)
		} else {
			r.add("alertname=Mostly", ago, time.Hour)
		}
		r.add("alertname=Before", 30*day+ago, time.Minute) // Before the period.
	}
	r.add("alertname=Half,host=x", 7*day, 0)
	r.add("alertname=Old,host=a", 90*day, 0)
	r.add("alertname=Old,host=b", 40*day, 0)
	r.add("alertname=Old,host=c", day, 0)
	r.add("alertname=New", 7*day-time.Second, 0)
	r.add("host=noname", 8*day, 0)
	got := r.report(nil)
	if names := noisyNames(got.Frequent); names != "Often Mostly" {
		t.Errorf("frequent: %s", names)
	}
	// Mostly has 3 short alerts of 7.
	if names := noisyNames(got.Short); names != "Blip Half" {
		t.Errorf("short: %s", names)
	}
	if names := noisyNames(got.Old); names != "Old  Half" {
		t.Errorf("old: %q", names)
	}
	if got.Total != 12+4+3+4+7+2+1+1+1 {
		t.Errorf("total = %d", got.Total)
	}
	often := got.Frequent[0]
	if often.Count != 12 || often.Notified != 6 || often.Short != 0 || often.Median != 3600 || often.Series != 2 || often.Worst.Count != 6 || often.Worst.Labels["host"] != "a" || often.Rule {
		t.Errorf("often = %+v", often)
	}
	if old := got.Old[0]; old.Firing != 2 || old.Labels["host"] != "a" || !old.Since.Equal(noisyNow.Add(-90*day)) || !strings.HasPrefix(old.Suggestions[0].Text, "2 alerts have been firing") {
		t.Errorf("old = %+v", old)
	}

	empty := (&noise.Reader{}).Report(noisyNow, noisyNow, nil)
	if text, _ := json.Marshal(empty); !strings.Contains(string(text), `"total":0,"frequent":[],"short":[],"old":[]`) {
		t.Errorf("empty = %s", text)
	}
}

func TestNoisyWorstSeries(t *testing.T) {
	var r noisyReader
	for i := range 6 {
		r.add("alertname=Busy,host=b", time.Duration(i+1)*time.Hour, time.Minute)
	}
	r.add("alertname=Busy,host=a", 31*24*time.Hour, time.Minute)
	if a := r.report(nil).Frequent[0]; a.Series != 1 || a.Worst != nil {
		t.Fatalf("single series: %+v", a)
	}
	r.add("alertname=Busy,host=a", time.Hour, time.Minute)
	if a := r.report(nil).Frequent[0]; a.Series != 2 || a.Worst == nil || a.Worst.Count != 6 || a.Worst.Labels["host"] != "b" {
		t.Errorf("two series: %+v", a)
	}
}

func TestNoisySuggestions(t *testing.T) {
	type alerts func(r *noisyReader)
	// each adds an alert every 5 hours.
	each := func(labels string, lengths ...time.Duration) alerts {
		return func(r *noisyReader) {
			for i, length := range lengths {
				r.add(labels, time.Duration(len(lengths)-i)*5*time.Hour, length)
			}
		}
	}
	repeat := func(length time.Duration, count int) []time.Duration {
		return slices.Repeat([]time.Duration{length}, count)
	}
	const m = time.Minute
	for name, tt := range map[string]struct {
		alerts alerts
		rules  []noise.Rule
		want   string // The kinds of the first list that has the alert, with their numbers.
		text   string
	}{
		"short": {each("alertname=A", repeat(3*m, 6)...), nil, "longer_for 5m 6", "Make “for” 5m longer: none of the 6 alerts would have fired. A real problem would be known 5m later."},
		// The limit is included: the alert is over when it would fire.
		"exact":        {each("alertname=A", repeat(2*m, 6)...), []noise.Rule{{For: 10 * m}}, "longer_for 2m 6", "2m longer (now 10m)"},
		"no for":       {each("alertname=A", repeat(m, 6)...), []noise.Rule{{}}, "longer_for 1m 6", "1m longer (it has none)"},
		"two rules":    {each("alertname=A", repeat(m, 6)...), []noise.Rule{{For: m}, {For: 2 * m}}, "longer_for 1m 6", "1m longer: none"},
		"most":         {each("alertname=A", m, m, m, m, 14*m, time.Hour), nil, "longer_for 15m 5", "5 of the 6 alerts would not have fired"},
		"half":         {each("alertname=A", m, m, m, time.Hour, time.Hour, time.Hour), nil, "longer_for 1m 3", ""},
		"long":         {each("alertname=A", m, m, time.Hour, time.Hour, time.Hour, time.Hour), nil, "expression", "Change the threshold"},
		"already kept": {each("alertname=A", repeat(3*m, 6)...), []noise.Rule{{KeepFiringFor: 2 * m}}, "expression", ""},
		"comes back": {func(r *noisyReader) {
			for i := range 6 {
				r.add("alertname=A", time.Duration(6-i)*70*m, time.Hour)
			}
		}, []noise.Rule{{KeepFiringFor: m}}, "longer_keep_firing_for 10m 5", "10m longer (now 1m): 5 of the 6 alerts started soon"},
		"one series": {func(r *noisyReader) {
			each("alertname=A,host=a", repeat(time.Hour, 6)...)(r)
			each("alertname=A,host=b", repeat(time.Hour, 2)...)(r)
		}, nil, "one_series", "6 of the 8 come from the same labels"},
		"two alike": {func(r *noisyReader) {
			each("alertname=A,host=a", repeat(time.Hour, 5)...)(r)
			each("alertname=A,host=b", repeat(time.Hour, 3)...)(r)
		}, nil, "expression", ""},
		"one short series": {func(r *noisyReader) {
			each("alertname=A,host=a", repeat(m, 6)...)(r)
			each("alertname=A,host=b", time.Hour)(r)
		}, nil, "longer_for 1m 6, one_series", ""},
		"many series": {func(r *noisyReader) {
			for i := range 10 {
				r.add(fmt.Sprintf("alertname=A,host=%d", i), time.Hour, 20*m)
			}
		}, nil, "many_series", "10 different alerts"},
	} {
		var r noisyReader
		tt.alerts(&r)
		report := r.report(map[string][]noise.Rule{"A": tt.rules})
		if len(report.Frequent) != 1 {
			t.Errorf("%s: %+v", name, report)
			continue
		}
		var got []string
		for _, one := range report.Frequent[0].Suggestions {
			text := string(one.Kind)
			if one.Longer > 0 {
				text += fmt.Sprintf(" %.0fm %d", one.Longer/60, one.Avoided)
			}
			got = append(got, text)
		}
		if strings.Join(got, ", ") != tt.want || !strings.Contains(report.Frequent[0].Suggestions[0].Text, tt.text) || report.Frequent[0].Rule != (tt.rules != nil) {
			t.Errorf("%s: %q, want %q: %+v", name, got, tt.want, report.Frequent[0])
		}
	}
}

func TestHistoryRecent(t *testing.T) {
	for _, directory := range []string{"", t.TempDir()} {
		h := openHistory(t, directory)
		for i := range 5 {
			ago := -time.Duration(10-i) * time.Hour
			h.add(fmt.Sprint("a", i), ago, ago+30*time.Minute)
			h.flush()
		}
		h.add("firing", -20*time.Hour, 0)
		h.Add([]*alert.Alert{alert.New(model.Alert{Labels: model.LabelSet{"alertname": "now"}, StartsAt: h.start.Add(-time.Hour)}, time.Now(), false)})
		read := func(ctx context.Context, since time.Duration, most int) (string, time.Duration, error) {
			var names []string
			reached, err := h.Recent(ctx, h.start.Add(since), most, func(a history.Alert) { names = append(names, string(a.Labels["alertname"])) })
			if reached.IsZero() {
				return strings.Join(names, " "), 0, err
			}
			return strings.Join(names, " "), reached.Sub(h.start), err
		}
		if names, reached, err := read(t.Context(), -100*time.Hour, 6); names != "now firing a4 a3 a2 a1 a0" || reached != 0 || err != nil {
			t.Errorf("all: %q, %v, %v", names, reached, err)
		}
		if names, reached, err := read(t.Context(), -8*time.Hour, 100); names != "now firing a4 a3 a2" || reached != 0 || err != nil {
			t.Errorf("since: %q, %v, %v", names, reached, err)
		}
		if names, reached, err := read(t.Context(), -100*time.Hour, 3); names != "now firing a4 a3" || reached != -6*time.Hour-30*time.Minute || err != nil {
			t.Errorf("limit: %q, %v, %v", names, reached, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, _, err := read(ctx, -100*time.Hour, 3); err == nil {
			t.Error("a canceled request has no error")
		}
	}
	h, count := openHistory(t, t.TempDir()), 0
	if reached, err := h.Recent(t.Context(), h.start, 10, func(history.Alert) { count++ }); count != 0 || !reached.IsZero() || err != nil {
		t.Errorf("empty: %d, %v, %v", count, reached, err)
	}
}

// The numbers of a suggestion are what the engine does with the longer time.
func TestNoisySuggestionIsTrue(t *testing.T) {
	const minutes = 3 * 24 * 60
	start := noisyNow.Add(-minutes * time.Minute)
	seen := map[noise.Kind]int{}
	for seed := range uint64(60) {
		random := rand.New(rand.NewPCG(seed, 1))
		// The problem comes and goes: the averages change from one test to the next.
		var problem [minutes]bool
		during, between := 1+random.IntN(12), 1+random.IntN(40)
		for i, on := 0, false; i < minutes; on = !on {
			for n := 1 + random.IntN(2*map[bool]int{true: during, false: between}[on]); n > 0 && i < minutes; n-- {
				problem[i] = on
				i++
			}
		}
		problem[minutes-1] = false // An alert that still fires may not have been long enough yet.
		fired := func(rule rules.Rule) (alerts []history.Alert) {
			rule.Alert = "A"
			engine := newRule(t, &rules.Group{Name: "g"}, rule)
			for i, on := range problem {
				given := none
				if on {
					given = up
				}
				changes, err := evalRule(engine, start.Add(time.Duration(i)*time.Minute), given)
				if err != nil {
					t.Fatal(err)
				}
				for _, c := range changes {
					switch c.To {
					case evaluation.Firing:
						alerts = append(alerts, history.Alert{Labels: model.LabelSet{"alertname": "A"}, StartsAt: c.Alert.FiredAt})
					case evaluation.Resolved:
						alerts[len(alerts)-1].EndsAt = c.Alert.ResolvedAt
					}
				}
			}
			return alerts
		}
		rule := rules.Rule{For: time.Duration(random.IntN(4)) * time.Minute}
		if seed%3 == 0 {
			rule.KeepFiringFor = time.Duration(random.IntN(4)) * time.Minute
		}
		alerts := fired(rule)
		var r noisyReader
		for _, a := range alerts {
			r.Add(a)
		}
		report := r.report(map[string][]noise.Rule{"A": {{For: rule.For, KeepFiringFor: rule.KeepFiringFor}}})
		if len(report.Frequent) == 0 {
			continue
		}
		for _, one := range report.Frequent[0].Suggestions {
			longer, changed := time.Duration(one.Longer)*time.Second, rule
			switch one.Kind {
			case noise.LongerFor:
				changed.For += longer
			case noise.LongerKeep:
				changed.KeepFiringFor += longer
			default:
				continue
			}
			seen[one.Kind]++
			got, want := len(alerts)-len(fired(changed)), one.Avoided
			// With a for, more alerts may be joined than what their times say.
			if got != want && (one.Kind == noise.LongerFor || rule.For == 0 || got < want) {
				t.Errorf("seed %d, %+v: %s by %v avoids %d alerts of %d, want %d", seed, rule, one.Kind, longer, got, len(alerts), want)
			}
		}
	}
	if seen[noise.LongerFor] < 10 || seen[noise.LongerKeep] < 10 {
		t.Errorf("too few suggestions were checked: %v", seen)
	}
}

func TestNoisyHTTP(t *testing.T) {
	r := storedRunning(t, newChatServer(t).URL)
	startStored(t, r, withHistory, func(o *service.Options) { o.HistoryRetention = 100 * 24 * time.Hour })
	get := func(query string) (int, string) { return r.request("GET", "/api/bealerted/v1/noisy-alerts"+query) }
	if status, body := get(""); status != 200 || !strings.Contains(body, `"partial":false,"total":0,"frequent":[],"short":[],"old":[],"days":30}`) {
		t.Errorf("empty: status %d: %s", status, body)
	}
	for _, query := range []string{"?days=0", "?days=367", "?days=x", "?days=-1"} {
		if status, body := get(query); status != 400 || !strings.Contains(body, "want a number from 1 to 366") {
			t.Errorf("%s: status %d: %s", query, status, body)
		}
	}

	at := func(ago time.Duration) string { return time.Now().Add(-ago).UTC().Format(time.RFC3339) }
	var list []string
	for i := range 6 {
		ago := time.Duration(i+1) * time.Hour
		list = append(list, fmt.Sprintf(`{"labels":{"alertname":"Blip"},"startsAt":%q,"endsAt":%q}`, at(ago), at(ago-2*time.Minute)))
	}
	slices.Reverse(list) // An older occurrence is not a new alert.
	list = append(list, fmt.Sprintf(`{"labels":{"alertname":"Old"},"startsAt":%q}`, at(20*24*time.Hour)))
	for _, one := range list {
		if status, body := r.post("[" + one + "]"); status != 200 {
			t.Fatalf("status %d: %s", status, body)
		}
	}
	type answer struct {
		noise.Report
		Oldest time.Time
	}
	var got answer
	ask := func(query string) {
		t.Helper()
		got = answer{}
		if status, body := get(query); status != 200 || json.Unmarshal([]byte(body), &got) != nil {
			t.Fatalf("%s: status %d: %s", query, status, body)
		}
	}
	waitFor(t, "report", func() bool { ask("?days=30"); return got.Total == 7 && len(got.Old) == 1 })
	if len(got.Frequent) != 1 || got.Frequent[0].Count != 6 || got.Frequent[0].Median != 120 || noisyNames(got.Short) != "Blip" || got.Old[0].Name != "Old" || got.Oldest.IsZero() {
		t.Errorf("report = %+v", got)
	}
	// What has been firing for long is there whatever the period.
	if ask("?days=1"); got.Total != 6 || noisyNames(got.Old) != "Old" {
		t.Errorf("one day: %+v", got)
	}
	r.stop()
	startStored(t, r)
	if status, body := get(""); status != 404 || !strings.Contains(body, "the history is disabled") {
		t.Errorf("without history: status %d: %s", status, body)
	}
}

func BenchmarkNoisyReport(b *testing.B) {
	var r noisyReader
	for i := range 2000 {
		name := fmt.Sprintf("alertname=Rule%04d", i)
		for j := range 5 {
			r.add(name, time.Duration(j+1)*time.Hour, time.Minute)
		}
	}
	for b.Loop() {
		report := r.report(nil)
		if report.Total != 10000 || len(report.Frequent) != 20 || len(report.Short) != 20 || report.Short[19].Name != "Rule0019" || len(report.Frequent[0].Suggestions) == 0 {
			b.Fatal("unexpected report")
		}
	}
}

// More than 20 names qualify for each list. The last places are tied
// and each list has a different winner.
func TestNoisyRanking(t *testing.T) {
	var r noisyReader
	for i := 24; i >= 0; i-- {
		name := fmt.Sprintf("alertname=Rule%02d", i)
		for j := range 5 {
			r.add(name, time.Duration(j+1)*time.Hour, time.Minute)
		}
		r.add(name, 8*24*time.Hour, 0)
	}
	r.add("alertname=Rule24", 6*time.Hour, time.Hour)
	r.add("alertname=Rule24", 7*time.Hour, time.Hour)
	r.add("alertname=Rule23", 6*time.Hour, time.Minute)
	r.add("alertname=Rule22,host=other", 40*24*time.Hour, 0)
	got := r.report(nil)
	if got.Total != 25*6+3 {
		t.Errorf("total = %d", got.Total)
	}
	check := func(list []noise.Alert, first ...string) {
		t.Helper()
		for i := 0; len(first) < 20; i++ {
			first = append(first, fmt.Sprintf("Rule%02d", i))
		}
		if names, want := noisyNames(list), strings.Join(first, " "); names != want {
			t.Errorf("got %s, want %s", names, want)
		}
	}
	check(got.Frequent, "Rule24", "Rule23")
	check(got.Short, "Rule23")
	check(got.Old, "Rule22")
}

// Exercise all three rankings below, at and above the display limit.
func BenchmarkNoisyReportSizes(b *testing.B) {
	for _, n := range []int{8, 20, 2000} {
		b.Run(fmt.Sprintf("names=%d", n), func(b *testing.B) {
			var r noisyReader
			for i := range n {
				name := fmt.Sprintf("alertname=Rule%04d", i)
				for j := range 5 + i%8 {
					r.add(name, time.Duration(j+1)*time.Hour, time.Minute)
				}
				r.add(name, time.Duration(8+i%17)*24*time.Hour, 0)
			}
			for b.Loop() {
				got := r.report(nil)
				if want := min(n, 20); len(got.Frequent) != want || len(got.Short) != want || len(got.Old) != want {
					b.Fatal("unexpected report size")
				}
			}
		})
	}
}
