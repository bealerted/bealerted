package test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	amlabels "github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/inhibit"
	"github.com/bealerted/bealerted/internal/pattern"
	"github.com/bealerted/bealerted/internal/silence"
)

func parseMatchers(t *testing.T, texts ...string) amlabels.Matchers {
	t.Helper()
	var all amlabels.Matchers
	for _, text := range texts {
		m, err := alertmanager.ParseMatcher(text, new(pattern.Budget))
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, m)
	}
	return all
}

// silenceFor returns a silence that starts and ends after some time.
func silenceFor(t *testing.T, start, end time.Duration, matchers ...string) silence.Silence {
	return silence.Silence{Matchers: parseMatchers(t, matchers...), StartsAt: time.Now().Add(start), EndsAt: time.Now().Add(end)}
}

func setSilence(t *testing.T, s *silence.Store, one silence.Silence) *silence.Silence {
	t.Helper()
	stored, err := s.Set(one)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func TestSilenceStore(t *testing.T) {
	db := model.LabelSet{"team": "db"}
	for name, test := range map[string]func(t *testing.T, s *silence.Store){
		"life": func(t *testing.T, s *silence.Store) {
			one := setSilence(t, s, silenceFor(t, time.Minute, 3*time.Minute, "team=db"))
			for _, want := range []silence.State{silence.Pending, silence.Active, silence.Active, silence.Expired} {
				muted := s.MutedBy(db, time.Now())
				if state := one.State(time.Now()); state != want || (len(muted) == 1 && muted[0] == one.ID) != (want == silence.Active) || s.Count(time.Now())[want] != 1 {
					t.Errorf("state = %s, want %s, muted by %v", state, want, muted)
				}
				time.Sleep(time.Minute)
			}
		},
		"matchers": func(t *testing.T, s *silence.Store) {
			setSilence(t, s, silenceFor(t, 0, time.Hour, "team=db", "host=~a.*", "env!=test"))
			for text, want := range map[string]int{"team=db,host=a1": 1, "team=db,host=ba": 0, "team=db,host=a,env=test": 0, "host=a": 0} {
				set := model.LabelSet{}
				for pair := range strings.SplitSeq(text, ",") {
					label, value, _ := strings.Cut(pair, "=")
					set[model.LabelName(label)] = model.LabelValue(value)
				}
				if got := s.MutedBy(set, time.Now()); len(got) != want {
					t.Errorf("%s: muted by %v", text, got)
				}
			}
		},
		"past start": func(t *testing.T, s *silence.Store) {
			one := setSilence(t, s, silenceFor(t, -time.Hour, time.Hour, "team=db"))
			if !one.StartsAt.Equal(time.Now()) || !one.UpdatedAt.Equal(time.Now()) {
				t.Errorf("silence = %+v", one)
			}
			noStart := silenceFor(t, 0, time.Hour, "team=db")
			noStart.StartsAt = time.Time{}
			if one := setSilence(t, s, noStart); !one.StartsAt.Equal(time.Now()) {
				t.Errorf("silence = %+v", one)
			}
		},
		"matcher order": func(t *testing.T, s *silence.Store) {
			one := setSilence(t, s, silenceFor(t, 0, time.Hour, "team=db", "host=web"))
			changed := *one
			changed.Matchers = parseMatchers(t, "host=web", "team=db")
			if got := setSilence(t, s, changed); got.ID != one.ID || one.Matchers[0].Name != "team" {
				t.Errorf("reordered silence: %+v", got)
			}
		},
		"change": func(t *testing.T, s *silence.Store) {
			time.Sleep(300 * time.Millisecond) // The start has a fraction of a second.
			one := *setSilence(t, s, silenceFor(t, 0, time.Hour, "team=db"))
			time.Sleep(time.Minute)
			longer := one
			longer.EndsAt = longer.EndsAt.Add(time.Hour)
			longer.StartsAt = longer.StartsAt.Truncate(time.Second)
			longer.Comment = "longer"
			if got := setSilence(t, s, longer); got.ID != one.ID || !got.StartsAt.Equal(one.StartsAt) || got.Comment != "longer" || !got.EndsAt.Equal(longer.EndsAt) || !got.UpdatedAt.Equal(time.Now()) {
				t.Errorf("silence = %+v", got)
			}
			if one.Comment != "" {
				t.Error("the first silence is modified in place")
			}
			// Another start would rewrite the past, so would other matchers.
			moved := *setSilence(t, s, silenceFor(t, 0, time.Hour, "team=x"))
			time.Sleep(time.Minute)
			moved.StartsAt = moved.StartsAt.Add(-time.Minute)
			if got := setSilence(t, s, moved); got.ID == moved.ID || !got.StartsAt.Equal(time.Now()) {
				t.Errorf("silence = %+v", got)
			}
			other := longer
			other.Matchers = parseMatchers(t, "team=web")
			replacing := setSilence(t, s, other)
			old, err := s.Get(one.ID)
			if err != nil || replacing.ID == one.ID || !replacing.StartsAt.Equal(time.Now()) || !old.EndsAt.Equal(time.Now()) || len(s.MutedBy(db, time.Now())) != 0 {
				t.Errorf("old = %+v, new = %+v, %v", old, replacing, err)
			}
			// So would a change of an expired silence.
			again := *old
			again.EndsAt = time.Now().Add(time.Hour)
			if got := setSilence(t, s, again); got.ID == old.ID || len(s.MutedBy(db, time.Now())) != 1 {
				t.Errorf("silence = %+v", got)
			}
		},
		"change of a pending silence": func(t *testing.T, s *silence.Store) {
			one := *setSilence(t, s, silenceFor(t, time.Hour, 2*time.Hour, "team=db"))
			one.StartsAt = time.Now().Add(time.Minute)
			if got := setSilence(t, s, one); got.ID != one.ID || !got.StartsAt.Equal(one.StartsAt) {
				t.Errorf("silence = %+v", got)
			}
			now := one
			now.StartsAt = time.Now().Add(-time.Minute)
			if got := setSilence(t, s, now); got.ID == one.ID || !got.StartsAt.Equal(time.Now()) {
				t.Errorf("silence = %+v", got)
			}
		},
		"expire": func(t *testing.T, s *silence.Store) {
			active, pending := setSilence(t, s, silenceFor(t, 0, time.Hour, "team=db")), setSilence(t, s, silenceFor(t, time.Hour, 2*time.Hour, "team=db"))
			time.Sleep(time.Minute)
			end := time.Now()
			for range 2 {
				for _, id := range []string{active.ID, pending.ID} {
					if got, err := s.Expire(id); err != nil || !got.EndsAt.Equal(end) || got.StartsAt.After(end) || got.State(time.Now()) != silence.Expired {
						t.Errorf("silence = %+v, %v", got, err)
					}
				}
				time.Sleep(time.Minute)
			}
			if _, err := s.Expire("x"); !errors.Is(err, silence.ErrNotFound) {
				t.Errorf("error = %v", err)
			}
		},
		"list": func(t *testing.T, s *silence.Store) {
			for _, one := range []struct {
				name       string
				start, end time.Duration
			}{{"old", 0, time.Minute}, {"recent", 0, 2 * time.Minute}, {"long", 0, 3 * time.Hour}, {"short", 0, time.Hour}, {"later", 2 * time.Hour, 3 * time.Hour}, {"soon", time.Hour, 5 * time.Hour}} {
				created := silenceFor(t, one.start, one.end, "team=db", "name="+one.name)
				created.Comment = one.name
				setSilence(t, s, created)
			}
			time.Sleep(3 * time.Minute)
			names := func(filter ...string) string {
				var list []string
				for _, one := range s.List(time.Now(), parseMatchers(t, filter...)) {
					list = append(list, one.Comment)
				}
				return strings.Join(list, " ")
			}
			for filter, want := range map[string]string{"team=db": "short long soon later recent old", "name=long": "long", "name=~long": "", "name!=long": "", "team=web": ""} {
				if got := names(filter); got != want {
					t.Errorf("%s: %s, want %s", filter, got, want)
				}
			}
			if got := names("team=db", "name=old"); got != "old" {
				t.Errorf("silences = %s", got)
			}
		},
		"cleanup": func(t *testing.T, s *silence.Store) {
			setSilence(t, s, silenceFor(t, 0, time.Hour, "team=db"))
			setSilence(t, s, silenceFor(t, 0, 24*time.Hour, "team=db"))
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() { s.Run(ctx); close(done) }()
			for _, step := range []struct {
				wait time.Duration
				want int
			}{{5 * 24 * time.Hour, 2}, {2 * time.Hour, 1}, {24 * time.Hour, 0}} {
				time.Sleep(step.wait)
				list := s.List(time.Now(), nil)
				if len(list) != step.want {
					t.Errorf("%d silences, want %d", len(list), step.want)
				}
				for _, one := range list {
					if got, err := s.Get(one.ID); err != nil || got != one {
						t.Errorf("lookup after cleanup: %v, %v", got, err)
					}
				}
			}
			cancel()
			<-done
		},
		"invalid": func(t *testing.T, s *silence.Store) {
			unknown := silenceFor(t, 0, time.Hour, "a=b")
			unknown.ID = "x"
			badName := silenceFor(t, 0, time.Hour, "a=b")
			badName.Matchers = amlabels.Matchers{{Type: amlabels.MatchNotEqual, Name: "\xff", Value: "a"}}
			badValue := silenceFor(t, 0, time.Hour, "a=b")
			badValue.Matchers = amlabels.Matchers{{Type: amlabels.MatchEqual, Name: "a", Value: "\xff"}}
			for want, one := range map[string]silence.Silence{
				"silence not found":          unknown,
				"must start before its end":  silenceFor(t, time.Hour, time.Hour, "a=b"),
				"in the past":                silenceFor(t, -time.Hour, -time.Minute, "a=b"),
				"would mute too many alerts": silenceFor(t, 0, time.Hour, "a=~.*", `b=""`),
				"at least one matcher":       silenceFor(t, 0, time.Hour),
				`invalid label name "\xff"`:  badName,
				`invalid value "\xff"`:       badValue,
			} {
				if got, err := s.Set(one); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("silence = %+v, error = %v, want %q", got, err, want)
				}
			}
			if got := s.List(time.Now(), nil); len(got) != 0 {
				t.Errorf("silences = %v", got)
			}
			setSilence(t, s, silenceFor(t, 0, time.Hour, "a!=b"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, &silence.Store{}) })
		})
	}
}

func TestInhibit(t *testing.T) {
	rules := func(t *testing.T, texts ...string) []alertmanager.InhibitRule {
		return parseRouting(t, "route: {receiver: a}\nreceivers: [{name: a}]\ninhibit_rules: ["+strings.Join(texts, ", ")+"]").InhibitRules
	}
	const down = `{source_matchers: [alertname=Down], target_matchers: ['severity=~"low|page"'], equal: [host, zone]}`
	newAlert := func(name string, end time.Duration, pairs ...string) *alert.Alert {
		set := model.LabelSet{"alertname": model.LabelValue(name)}
		for _, pair := range pairs {
			label, value, _ := strings.Cut(pair, "=")
			set[model.LabelName(label)] = model.LabelValue(value)
		}
		return alert.New(model.Alert{Labels: set, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(end)}, time.Now(), false)
	}
	synctest.Test(t, func(t *testing.T) {
		i := inhibit.New(rules(t, down))
		muted := func(want *alert.Alert, a *alert.Alert) {
			t.Helper()
			got := i.MutedBy(a.Labels, time.Now())
			if want == nil && got != nil || want != nil && (len(got) != 1 || got[0] != want.Fingerprint().String()) {
				t.Errorf("%v is muted by %v, want %v", a.Labels, got, want)
			}
		}
		source := newAlert("Down", time.Minute, "host=a", "severity=critical")
		target := newAlert("Slow", time.Hour, "host=a", "severity=low")
		muted(nil, target)
		i.Add([]*alert.Alert{target, source})
		muted(source, target)
		muted(nil, source)
		muted(nil, newAlert("Slow", time.Hour, "host=b", "severity=low"))
		muted(nil, newAlert("Slow", time.Hour, "host=a", "severity=info"))
		muted(nil, newAlert("Slow", time.Hour, "host=a", "severity=low", "zone=x"))
		time.Sleep(time.Minute)
		muted(nil, target) // The source is resolved.

		source = newAlert("Down", time.Hour, "host=a", "severity=critical")
		i.Add([]*alert.Alert{source})
		muted(source, target)
		// New rules know the current alerts.
		i.Update(rules(t, "{source_matchers: [severity=low], target_matchers: [severity=critical]}"))
		muted(target, source)
		muted(nil, target)
		i.Update(nil)
		muted(nil, target)

		// Alerts that match both sides do not mute each other.
		i.Update(rules(t, "{source_matchers: ['severity=~\"critical|page\"'], target_matchers: ['severity=~\"page|low\"'], equal: [host]}"))
		page := newAlert("Page", time.Hour, "host=c", "severity=page")
		other := newAlert("Other", time.Hour, "host=c", "severity=page")
		i.Add([]*alert.Alert{page, other})
		muted(nil, page)
		muted(nil, other)
		critical := newAlert("Down", time.Hour, "host=c", "severity=critical")
		i.Add([]*alert.Alert{critical})
		muted(critical, page)

		// Forgotten alerts do not come back, and the others remain.
		time.Sleep(50 * time.Minute)
		late := newAlert("Down", time.Hour, "host=d", "severity=critical")
		i.Add([]*alert.Alert{late})
		time.Sleep(20 * time.Minute)
		i.Add([]*alert.Alert{newAlert("Any", time.Hour)})
		muted(nil, page)
		muted(late, newAlert("Page", time.Hour, "host=d", "severity=low"))
	})
}

func TestDispatchMuted(t *testing.T) {
	mute := func(g *grouping, names ...string) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.muted = map[string]bool{}
		for _, name := range names {
			g.muted[name] = true
		}
	}
	for name, test := range map[string]func(g *grouping){
		"before the first notification": func(g *grouping) {
			mute(g, "A")
			g.fire("A", "B")
			g.want(time.Minute, "30s ops B: first notification")
			mute(g)
			g.want(5*time.Minute, "5m30s ops A,B: new alerts added")
		},
		"whole group": func(g *grouping) {
			g.fire("A")
			g.want(time.Minute, "30s ops A: first notification")
			mute(g, "A")
			g.want(90 * time.Minute)
			// It was notified long ago: it is only repeated.
			mute(g)
			g.want(5*time.Minute, "1h35m30s ops A: repeat interval elapsed")
		},
		"end while muted": func(g *grouping) {
			g.fire("A")
			g.want(time.Minute, "30s ops A: first notification")
			mute(g, "A")
			g.fire("A!")
			g.want(10 * time.Minute)
			mute(g)
			g.want(10 * time.Minute)
		},
		"the others end": func(g *grouping) {
			g.fire("A", "B")
			g.want(time.Minute, "30s ops A,B: first notification")
			mute(g, "A")
			g.want(10 * time.Minute)
			g.fire("B!")
			g.want(5*time.Minute, "15m30s ops B!: all alerts resolved")
			mute(g)
			g.want(5*time.Minute, "20m30s ops A: first notification")
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(newGrouping(t, routing(""))) })
		})
	}
	// The labels of the route still describe the whole group.
	synctest.Test(t, func(t *testing.T) {
		g := newGrouping(t, routing("  labels: {n: '{{ len .Alerts }}'}"))
		g.extra = func(n dispatch.Notification) string { return fmt.Sprint(n.RouteLabels, " ", len(n.Alerts)) }
		mute(g, "A")
		g.fire("A", "B")
		g.want(time.Minute, `30s ops B: first notification {n="2"} 1`)
	})
}

// send does a request with a JSON body.
func (r *running) send(method, path, body string) (int, string) {
	r.t.Helper()
	request, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	return r.do(request)
}

func silenceJSON(id string, start, end time.Duration, matchers string) string {
	return fmt.Sprintf(`{"id": %q, "matchers": [%s], "startsAt": %q, "endsAt": %q, "createdBy": "me", "comment": "why"}`, id, matchers,
		time.Now().Add(start).Format(time.RFC3339Nano), time.Now().Add(end).Format(time.RFC3339Nano))
}

func (r *running) silence(body string) string {
	r.t.Helper()
	status, answer := r.send("POST", "/api/v2/silences", body)
	var created struct{ SilenceID string }
	if err := json.Unmarshal([]byte(answer), &created); err != nil || status != 200 || created.SilenceID == "" {
		r.t.Fatalf("status %d, %v: %s", status, err, answer)
	}
	return created.SilenceID
}

func TestSilenceAPI(t *testing.T) {
	r := startReceiver(t)
	const team, notPage, regex = `{"name": "team", "value": "db", "isRegex": false}`, `{"name": "severity", "value": "page", "isRegex": false, "isEqual": false}`, `{"name": "alertname", "value": "A|B", "isRegex": true, "isEqual": true}`
	if status, body := r.post(`[{"labels": {"alertname": "A", "team": "db"}}, {"labels": {"alertname": "B", "team": "db", "severity": "page"}}, {"labels": {"alertname": "C"}}]`); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	id := r.silence(silenceJSON("", 0, time.Hour, team+","+notPage+","+regex))
	var one map[string]any
	r.getJSON("/api/v2/silence/"+id, &one)
	for _, name := range []string{"startsAt", "endsAt", "updatedAt"} {
		if at, err := time.Parse(time.RFC3339, one[name].(string)); err != nil || time.Until(at) > time.Hour || time.Since(at) > time.Minute {
			t.Errorf("%s = %v, %v", name, one[name], err)
		}
		delete(one, name)
	}
	matcher := func(name, value string, regex, equal bool) any {
		return map[string]any{"name": name, "value": value, "isRegex": regex, "isEqual": equal}
	}
	if want := map[string]any{
		"id": id, "createdBy": "me", "comment": "why", "status": map[string]any{"state": "active"},
		"matchers": []any{matcher("team", "db", false, true), matcher("severity", "page", false, false), matcher("alertname", "A|B", true, true)},
	}; !reflect.DeepEqual(one, want) {
		t.Errorf("silence = %v\nwant %v", one, want)
	}
	for query, want := range map[string]string{
		"": "A>db B>db,pager C>all", "?active=false": "A>db", "?silenced=false": "B>db,pager C>all", "?inhibited=false": "A>db B>db,pager C>all", "?active=false&silenced=false": "",
	} {
		if got := r.received(query); got != want {
			t.Errorf("%s: %s, want %s", query, got, want)
		}
	}
	for _, path := range []string{"/api/v2/alerts", "/api/v2/alerts/groups"} {
		if _, body := r.request("GET", path+"?active=false"); !strings.Contains(body, `"status":{"state":"suppressed","silencedBy":["`+id+`"],"inhibitedBy":[],"mutedBy":[]}`) || strings.Contains(body, `"B"`) {
			t.Errorf("%s: %s", path, body)
		}
	}

	later := r.silence(silenceJSON("", time.Hour, 2*time.Hour, team))
	list := func(query string) string {
		var silences []struct {
			ID     string
			Status struct{ State string }
		}
		r.getJSON("/api/v2/silences"+query, &silences)
		var texts []string
		for _, s := range silences {
			texts = append(texts, map[string]string{id: "first", later: "later"}[s.ID]+" "+s.Status.State)
		}
		return strings.Join(texts, ", ")
	}
	for query, want := range map[string]string{
		"": "first active, later pending", "?active=false": "later pending", "?pending=false": "first active", "?filter=severity!=page": "first active", "?filter=team=db&filter=severity=page": "",
	} {
		if got := list(query); got != want {
			t.Errorf("%s: %s, want %s", query, got, want)
		}
	}
	if got := r.silence(silenceJSON(later, time.Hour, 3*time.Hour, team)); got != later {
		t.Errorf("the silence is replaced: %s", got)
	}
	if status, body := r.send("DELETE", "/api/v2/silence/"+id, ""); status != 200 || body != "" {
		t.Errorf("status %d: %s", status, body)
	}
	if got := list("?expired=true"); got != "later pending, first expired" {
		t.Errorf("silences = %s", got)
	}
	if got := list("?expired=false"); got != "later pending" {
		t.Errorf("silences = %s", got)
	}
	if got := r.received("?active=false"); got != "" {
		t.Errorf("silenced alerts = %s", got)
	}
	// Silences survive a reload.
	r.reload()
	if got := list(""); got != "later pending, first expired" {
		t.Errorf("silences = %s", got)
	}
	for _, line := range []string{`bealerted_silences{state="active"} 0`, `bealerted_silences{state="pending"} 1`, `bealerted_silences{state="expired"} 1`} {
		if !r.metric(line) {
			t.Errorf("no metric %s", line)
		}
	}
	for _, text := range []string{"silence created", "silence changed", "silence ended", "by=me comment=why"} {
		if !strings.Contains(r.logs.String(), text) {
			t.Errorf("%q is not logged", text)
		}
	}
	if got := r.silence(silenceJSON(later, 0, time.Hour, team+","+regex)); got == later || !strings.Contains(r.logs.String(), "old_id="+later) {
		t.Errorf("the silence is not replaced")
	}
}

func TestSilenceAPIErrors(t *testing.T) {
	r := startReceiver(t)
	const a = `{"name": "a", "value": "b", "isRegex": false}`
	valid := silenceJSON("", 0, time.Hour, a)
	ending := func(at string) string {
		return `{"matchers": [` + a + `], "startsAt": "2026-01-01T00:00:00Z", "endsAt": "` + at + `", "createdBy": "me", "comment": "why"}`
	}
	for _, tt := range []struct {
		method, path, body string
		status             int
		want               string
	}{
		{"POST", "/api/v2/silences", "", 400, "invalid silence"},
		{"POST", "/api/v2/silences", "[]", 400, "invalid silence"},
		{"POST", "/api/v2/silences", strings.Replace(valid, "endsAt", "x", 1), 400, "endsAt is required"},
		{"POST", "/api/v2/silences", strings.Replace(valid, "startsAt", "x", 1), 400, "startsAt is required"},
		{"POST", "/api/v2/silences", strings.Replace(valid, "createdBy", "x", 1), 400, "createdBy is required"},
		{"POST", "/api/v2/silences", strings.Replace(valid, "comment", "x", 1), 400, "comment is required"},
		{"POST", "/api/v2/silences", silenceJSON("", 0, time.Hour, ""), 400, "matchers is required"},
		{"POST", "/api/v2/silences", silenceJSON("", 0, time.Hour, `{"name": "a", "value": "b"}`), 400, "matchers[0]: name, value and isRegex are required"},
		{"POST", "/api/v2/silences", silenceJSON("", 0, time.Hour, a+`, {"name": "a", "value": "(", "isRegex": true}`), 400, "matchers[1]: "},
		{"POST", "/api/v2/silences", silenceJSON("", 0, -time.Hour, a), 400, "start before its end"},
		{"POST", "/api/v2/silences", ending("9999-12-31T23:59:59-05:00"), 400, "before the year 10000"}, // In UTC.
		{"GET", "/api/v2/silences", "", 200, "["},
		{"POST", "/api/v2/silences", silenceJSON("unknown", 0, time.Hour, a), 404, "silence not found"},
		{"POST", "/api/v2/silences", strings.Repeat(" ", 2<<20), 413, "too large"},
		{"GET", "/api/v2/silence/unknown", "", 404, "silence not found"},
		{"DELETE", "/api/v2/silence/unknown", "", 404, "silence not found"},
		{"GET", "/api/v2/silences?filter=x", "", 400, "invalid filter"},
		{"GET", "/api/v2/silences?expired=x", "", 400, "invalid expired"},
		{"GET", "/api/v2/alerts?silenced=x", "", 400, "invalid silenced"},
		{"GET", "/api/v2/silences", "", 200, "[]"},
	} {
		if status, body := r.send(tt.method, tt.path, tt.body); status != tt.status || !strings.Contains(body, tt.want) {
			t.Errorf("%s %s %.150s: status %d: %s", tt.method, tt.path, tt.body, status, body)
		}
	}
	// A large comment does not fill the logs.
	before := len(r.logs.String())
	r.silence(strings.Replace(valid, "why", strings.Repeat("x", 100_000), 1))
	if n := len(r.logs.String()) - before; n > 5000 {
		t.Errorf("%d bytes are logged", n)
	}
	r.silence(strings.Replace(valid, "why", `first\r\nlevel=ERROR`, 1))
	if !strings.Contains(r.logs.String(), `comment="first; level=ERROR"`) {
		t.Error("a comment is not on a single line")
	}
	// Other sites cannot create silences with the browser of someone.
	request, err := http.NewRequest("POST", r.url+"/api/v2/silences", strings.NewReader(valid))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "https://evil.example")
	if status, body := r.do(request); status != 403 {
		t.Errorf("status %d: %s", status, body)
	}
}

func TestMutedNotifications(t *testing.T) {
	r := startReceiver(t)
	const config = "route: {receiver: ops, group_by: [alertname], group_wait: 100ms, group_interval: 300ms}\nreceivers: [{name: ops, webhook_configs: [{url: 'http://a'}]}]\n"
	r.write("am.yml", config+"inhibit_rules: [{source_matchers: [alertname=Down], target_matchers: [alertname=Slow], equal: [host]}]")
	r.reload()
	r.silence(silenceJSON("", 0, time.Hour, `{"name": "alertname", "value": "Quiet", "isRegex": false}`))
	if status, body := r.post(`[{"labels": {"alertname": "Slow", "host": "a"}}, {"labels": {"alertname": "Down", "host": "a"}}, {"labels": {"alertname": "Quiet"}}]`); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	notified := func(name string) bool {
		return strings.Contains(r.logs.String(), `group="{}:{alertname=\"`+name+`\"}" reason="first notification"`)
	}
	waitFor(t, "notification", func() bool { return notified("Down") })
	time.Sleep(500 * time.Millisecond)
	if notified("Slow") || notified("Quiet") {
		t.Errorf("muted alerts are notified: %s", r.logs)
	}
	down := model.LabelSet{"alertname": "Down", "host": "a"}.Fingerprint().String()
	if _, body := r.request("GET", "/api/v2/alerts?filter=alertname=Slow"); !strings.Contains(body, `"state":"suppressed","silencedBy":[],"inhibitedBy":["`+down+`"]`) {
		t.Errorf("alerts = %s", body)
	}
	if got := r.received("?inhibited=false"); got != "Down>ops Quiet>ops" {
		t.Errorf("alerts = %s", got)
	}
	// Without the rule, the alert is notified.
	r.write("am.yml", config)
	r.reload()
	waitFor(t, "notification", func() bool { return notified("Slow") })
	if notified("Quiet") {
		t.Error("the silence is lost")
	}
}

// Another instance may have a defect: what it sends must not stop this one.
func TestSilenceIncomplete(t *testing.T) {
	broken := func() *silence.Silence {
		return &silence.Silence{ID: "a", Matchers: amlabels.Matchers{nil}, StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour)}
	}
	s := &silence.Store{}
	if merged := s.Merge([]*silence.Silence{broken(), nil}); len(merged) != 0 {
		t.Errorf("merged = %v", merged)
	}
	s.Restore([]*silence.Silence{broken(), nil})
	if all := s.All(); len(all) != 0 {
		t.Errorf("silences = %v", all)
	}
	s.MutedBy(model.LabelSet{"a": "b"}, time.Now())
}

func BenchmarkSilenceMerge(b *testing.B) {
	m, err := alertmanager.ParseMatcher("team=db", new(pattern.Budget))
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now()
	list := make([]*silence.Silence, 5000)
	for i := range list {
		list[i] = &silence.Silence{ID: fmt.Sprint(i), Matchers: amlabels.Matchers{m}, StartsAt: now, EndsAt: now.Add(time.Hour), UpdatedAt: now}
	}
	b.ReportAllocs()
	for b.Loop() {
		var s silence.Store
		if n := len(s.Merge(list)); n != len(list) {
			b.Fatalf("merged %d silences", n)
		}
	}
}

func TestMergeSilenceBatch(t *testing.T) {
	var s silence.Store
	one := silenceFor(t, 0, time.Hour, "team=db")
	one.ID, one.UpdatedAt = "one", time.Now()
	two, newer := one, one
	two.ID = "two"
	newer.UpdatedAt = one.UpdatedAt.Add(time.Minute)
	s.Merge([]*silence.Silence{&one, &two, &newer, &one})
	if got := s.All(); len(got) != 2 || got[0] != &newer || got[1] != &two {
		t.Errorf("merged silences = %v", got)
	}
}

func BenchmarkInhibitSource(b *testing.B) {
	now := time.Now()
	labels := model.LabelSet{"alertname": "Down", "host": "web01", "zone": "eu", "team": "infra"}
	source := alert.New(model.Alert{Labels: labels, EndsAt: now.Add(time.Hour)}, now, false)
	for _, equal := range [][]string{{"host"}, {"host", "zone", "team"}} {
		b.Run(strings.Join(equal, "-"), func(b *testing.B) {
			m, err := alertmanager.ParseMatcher("alertname=Down", new(pattern.Budget))
			if err != nil {
				b.Fatal(err)
			}
			tracker := inhibit.New([]alertmanager.InhibitRule{{Source: amlabels.Matchers{m}, Equal: equal}})
			tracker.Add([]*alert.Alert{source})
			target := model.LabelSet{"host": "web01", "zone": "eu", "team": "infra"}
			for b.Loop() {
				if tracker.Source(target, now) != source {
					b.Fatal("source missing")
				}
			}
		})
	}
}

func TestInhibitEqualLabels(t *testing.T) {
	now := time.Now()
	equal := []string{"zone", "host", "a", "b", "c", "d", "e", "f", "g"}
	tracker := inhibit.New([]alertmanager.InhibitRule{{Source: parseMatchers(t, "alertname=Down"), Equal: equal}})
	source := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "Down", "host": "db"}, EndsAt: now.Add(time.Hour)}, now, false)
	tracker.Add([]*alert.Alert{source})
	target := model.LabelSet{"host": "db", "zone": ""}
	if tracker.Source(target, now) != source {
		t.Fatal("missing and empty labels should match")
	}
	target["g"] = "other"
	if tracker.Source(target, now) != nil {
		t.Fatal("ignored last equal label")
	}
	if strings.Join(equal, ",") != "zone,host,a,b,c,d,e,f,g" {
		t.Fatal("changed the configured order")
	}
}
