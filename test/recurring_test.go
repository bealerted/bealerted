package test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	amlabels "github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/recurring"
	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/silence"
)

// In 2027, the clocks of Paris change on 28 March (2:00 is 3:00) and on 31 October (3:00 is 2:00).
func TestSchedulePeriod(t *testing.T) {
	const layout = "2006-01-02 15:04 -0700"
	for name, tt := range map[string]struct {
		schedule, zone string
		length         time.Duration
		after          string
		want           []string
	}{
		"shifted past the next slot": {"10,30 2 * * *", "Australia/Lord_Howe", 5 * time.Minute, "2027-10-03 00:00 +1030", []string{
			"2027-10-03 02:30 +1100 > 2027-10-03 02:35 +1100", "2027-10-03 02:40 +1100 > 2027-10-03 02:45 +1100",
		}},
		"weekly, spring": {"0 2 * * 0", "Europe/Paris", 2 * time.Hour, "2027-03-20 00:00 +0100", []string{
			"2027-03-21 02:00 +0100 > 2027-03-21 04:00 +0100", "2027-03-28 03:00 +0200 > 2027-03-28 04:00 +0200", "2027-04-04 02:00 +0200 > 2027-04-04 04:00 +0200",
		}},
		"weekly, autumn": {"0 2 * * 0", "Europe/Paris", 2 * time.Hour, "2027-10-30 00:00 +0200", []string{
			"2027-10-31 02:00 +0200 > 2027-10-31 04:00 +0100", "2027-11-07 02:00 +0100 > 2027-11-07 04:00 +0100",
		}},
		"over the change": {"0 18 * * 5", "Europe/Paris", 62 * time.Hour, "2027-03-27 00:00 +0100", []string{
			"2027-03-26 18:00 +0100 > 2027-03-29 08:00 +0200", "2027-04-02 18:00 +0200 > 2027-04-05 08:00 +0200",
		}},
		// A period that has no time at all on this day does not exist.
		"inside the hour that is skipped": {"0 2 * * 0", "Europe/Paris", 30 * time.Minute, "2027-03-22 00:00 +0100", []string{
			"2027-03-28 03:00 +0200 > 2027-03-28 03:30 +0200", "2027-04-04 02:00 +0200 > 2027-04-04 02:30 +0200",
		}},
		"now is inside":  {"0 2 * * 0", "Europe/Paris", 2 * time.Hour, "2027-03-21 03:59 +0100", []string{"2027-03-21 02:00 +0100 > 2027-03-21 04:00 +0100"}},
		"now is the end": {"0 2 * * 0", "Europe/Paris", 2 * time.Hour, "2027-04-04 04:00 +0200", []string{"2027-04-11 02:00 +0200 > 2027-04-11 04:00 +0200"}},
		"across midnight": {"30 23 * * 1-2", "UTC", time.Hour, "2027-01-05 00:10 +0000", []string{
			"2027-01-04 23:30 +0000 > 2027-01-05 00:30 +0000", "2027-01-05 23:30 +0000 > 2027-01-06 00:30 +0000", "2027-01-11 23:30 +0000 > 2027-01-12 00:30 +0000",
		}},
		"every hour, real time": {"50 * * * *", "Europe/Paris", 20 * time.Minute, "2027-10-31 02:55 +0200", []string{
			"2027-10-31 02:50 +0200 > 2027-10-31 02:10 +0100", "2027-10-31 02:50 +0100 > 2027-10-31 03:10 +0100",
		}},
		"last day of the long months": {"0 0 31 * *", "UTC", 24 * time.Hour, "2027-02-01 00:00 +0000", []string{"2027-03-31 00:00 +0000 > 2027-04-01 00:00 +0000", "2027-05-31 00:00 +0000 > 2027-06-01 00:00 +0000"}},
	} {
		t.Run(name, func(t *testing.T) {
			zone, err := time.LoadLocation(tt.zone)
			if err != nil {
				t.Fatal(err)
			}
			s, err := digest.ParseSchedule(tt.schedule, zone)
			if err != nil {
				t.Fatal(err)
			}
			after, err := time.Parse(layout, tt.after)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for range tt.want {
				start, end := s.Period(after, tt.length)
				got = append(got, start.Format(layout)+" > "+end.Format(layout))
				after = end
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tt.want, "\n"))
			}
		})
	}
}

func TestSchedulePeriodMilliseconds(t *testing.T) {
	s, err := digest.ParseSchedule("@daily", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	length := time.Minute + 500*time.Millisecond
	start, end := s.Period(at.Add(time.Minute), length)
	if !start.Equal(at) || !end.Equal(at.Add(length)) {
		t.Errorf("period = %s to %s", start, end)
	}
}

// repeated is a store of recurring silences in simulated time, which starts on Saturday 1 January
// 2000 at midnight.
type repeated struct {
	t        *testing.T
	silences *silence.Store
	*recurring.Store
}

func newRepeated(t *testing.T) *repeated {
	silences := &silence.Store{}
	return &repeated{t, silences, recurring.NewStore(silences)}
}

func (r *repeated) set(one recurring.Silence) *recurring.Silence {
	r.t.Helper()
	if one.Matchers == nil {
		one.Matchers = amlabels.Matchers{{Type: amlabels.MatchEqual, Name: "team", Value: "db"}}
	}
	stored, err := r.Set(one)
	if err != nil {
		r.t.Fatal(err)
	}
	r.Plan(time.Now())
	return stored
}

// want checks the silences that exist, with their state.
func (r *repeated) want(want ...string) {
	r.t.Helper()
	var got []string
	for _, one := range r.silences.All() {
		got = append(got, fmt.Sprintf("%s %s-%s", one.State(time.Now()), one.StartsAt.Format("2 15:04"), one.EndsAt.Format("2 15:04")))
	}
	if !slices.Equal(got, want) {
		r.t.Errorf("at %s, got %q, want %q", time.Now().UTC().Format("2 15:04"), got, want)
	}
}

func (r *repeated) wait(d time.Duration) {
	for end := time.Now().Add(d); time.Now().Before(end); {
		time.Sleep(min(time.Minute, time.Until(end)))
		r.Plan(time.Now())
	}
}

const (
	hour = time.Hour
	day  = 24 * time.Hour
)

func TestRecurringPlan(t *testing.T) {
	sunday := recurring.Silence{Schedule: "0 2 * * 0", Duration: model.Duration(2 * hour), CreatedBy: "alex", Comment: "backup"}
	for name, run := range map[string]func(r *repeated){
		"weekly": func(r *repeated) {
			r.set(sunday)
			r.want("pending 2 02:00-2 04:00")
			one := r.silences.All()[0]
			if one.CreatedBy != "alex" || one.Comment != "backup" || one.Matchers.String() != `{team="db"}` {
				r.t.Errorf("silence: %+v", one)
			}
			r.wait(day + 2*hour)
			// The next one is visible as soon as it starts.
			r.want("active 2 02:00-2 04:00", "pending 9 02:00-9 04:00")
			r.wait(2 * hour)
			r.want("expired 2 02:00-2 04:00", "pending 9 02:00-9 04:00")
			if r.Plan(time.Now()) {
				r.t.Error("something changed without reason")
			}
		},
		"far away": func(r *repeated) {
			far := sunday
			far.Schedule = "0 0 20 * *"
			r.set(far)
			r.want()
			r.wait(11 * day)
			r.want()
			r.wait(day)
			r.want("pending 20 00:00-20 02:00")
		},
		"created during a period": func(r *repeated) {
			now := sunday
			now.Schedule, now.Duration = "0 18 * * 5", model.Duration(62*hour)
			r.set(now)
			r.want("active 1 00:00-3 08:00", "pending 7 18:00-10 08:00")
		},
		// Someone ends the silence of a period: it must not come back before the next one.
		"skipped": func(r *repeated) {
			long := sunday
			long.Schedule, long.Duration = "0 0 7 * *", model.Duration(6*day)
			r.set(long)
			r.want("pending 7 00:00-13 00:00")
			if _, err := r.silences.Expire(r.silences.All()[0].ID); err != nil {
				r.t.Fatal(err)
			}
			go r.silences.Run(r.t.Context())
			r.wait(12*day - time.Minute)
			r.want("expired 1 00:00-1 00:00")
		},
		"end of the current one only": func(r *repeated) {
			r.set(sunday)
			r.wait(day + 3*hour)
			if _, err := r.silences.Expire(r.silences.All()[0].ID); err != nil {
				r.t.Fatal(err)
			}
			r.wait(10 * time.Minute)
			r.want("expired 2 02:00-2 03:00", "pending 9 02:00-9 04:00")
		},
		"changed": func(r *repeated) {
			created := r.set(sunday)
			r.wait(hour)
			changed := sunday
			changed.ID, changed.Duration = created.ID, model.Duration(3*hour)
			r.set(changed)
			r.want("expired 1 01:00-1 01:00", "pending 2 02:00-2 05:00")
			if list := r.List(); len(list) != 1 || list[0].ID != created.ID {
				r.t.Errorf("list: %+v", list)
			}
			// And as before: the first silence, which is over, must not count.
			changed.Duration = sunday.Duration
			r.wait(hour)
			r.set(changed)
			r.want("expired 1 01:00-1 01:00", "expired 1 02:00-1 02:00", "pending 2 02:00-2 04:00")
		},
		// The silence that someone ended stays so if only the comment changes.
		"new comment": func(r *repeated) {
			created := r.set(sunday)
			_, _ = r.silences.Expire(r.silences.All()[0].ID)
			changed := sunday
			changed.ID, changed.Comment = created.ID, "other"
			r.wait(hour)
			r.set(changed)
			r.want("expired 1 00:00-1 00:00")
			r.wait(2 * day)
			if last := r.silences.All()[1]; last.Comment != "other" {
				r.t.Errorf("comment %q", last.Comment)
			}
		},
		"reordered matchers": func(r *repeated) {
			one := sunday
			one.Matchers = parseMatchers(r.t, "team=db", "host=web")
			created := r.set(one)
			if _, err := r.silences.Expire(r.silences.All()[0].ID); err != nil {
				r.t.Fatal(err)
			}
			r.wait(hour)
			one.ID = created.ID
			one.Matchers = parseMatchers(r.t, "host=web", "team=db")
			r.set(one)
			r.want("expired 1 00:00-1 00:00")
		},
		"longer by hand": func(r *repeated) {
			r.set(sunday)
			r.wait(day + 3*hour)
			one := *r.silences.All()[0]
			one.EndsAt, one.Period = one.EndsAt.Add(4*hour), nil // What the API knows.
			if _, err := r.silences.Set(one); err != nil {
				r.t.Fatal(err)
			}
			r.wait(hour)
			r.want("active 2 02:00-2 08:00", "pending 9 02:00-9 04:00")
			if _, err := r.Delete(r.List()[0].ID); err != nil {
				r.t.Fatal(err)
			}
			r.Plan(time.Now())
			r.want("expired 2 02:00-2 04:00", "expired 2 04:00-2 04:00")
		},
		"deleted": func(r *repeated) {
			created := r.set(sunday)
			ordinary, _ := r.silences.Set(silence.Silence{Matchers: created.Matchers, EndsAt: time.Now().Add(30 * day)})
			if _, err := r.Delete(created.ID); err != nil {
				r.t.Fatal(err)
			}
			r.wait(10 * day)
			if len(r.List()) != 0 || ordinary.State(time.Now()) != silence.Active {
				r.t.Error("still there, or too much is ended")
			}
			if _, err := r.Delete(created.ID); err != recurring.ErrNotFound {
				r.t.Errorf("deleted twice: %v", err)
			}
			if _, err := r.Set(*created); err != recurring.ErrNotFound {
				r.t.Errorf("changed after the end: %v", err)
			}
			if len(r.All()) != 1 {
				r.t.Error("the other instances cannot know that it is deleted")
			}
			r.wait(21 * day)
			if len(r.All()) != 0 {
				r.t.Error("never forgotten")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { run(newRepeated(t)) })
		})
	}
}

func TestRecurringErrors(t *testing.T) {
	good := amlabels.Matchers{{Type: amlabels.MatchEqual, Name: "a", Value: "b"}}
	hours := model.Duration(2 * hour)
	for want, one := range map[string]recurring.Silence{
		"matchers is required":          {Schedule: "0 2 * * 0", Duration: hours},
		"must not match an empty":       {Schedule: "0 2 * * 0", Duration: hours, Matchers: amlabels.Matchers{{Type: amlabels.MatchEqual, Name: "a"}}},
		"want 5 fields":                 {Schedule: "0 2", Duration: hours, Matchers: good},
		"never happens":                 {Schedule: "0 2 31 2 *", Duration: hours, Matchers: good},
		`unknown time zone "Mars"`:      {Schedule: "0 2 * * 0", TimeZone: "Mars", Duration: hours, Matchers: good},
		`unknown time zone "Local"`:     {Schedule: "0 2 * * 0", TimeZone: "Local", Duration: hours, Matchers: good},
		"invalid duration 0s":           {Schedule: "0 2 * * 0", Matchers: good},
		"invalid duration 5w":           {Schedule: "0 2 * * 0", Duration: model.Duration(35 * day), Matchers: good},
		"the duration 1d1h is too long": {Schedule: "0 2 * * *", Duration: model.Duration(25 * hour), Matchers: good},
		"the duration 2h is too long":   {Schedule: "0 * * * *", Duration: hours, Matchers: good},
		"recurring silence not found":   {ID: "x", Schedule: "0 2 * * 0", Duration: hours, Matchers: good},
	} {
		if _, err := newRepeated(t).Set(one); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("got %v, want %q", err, want)
		}
	}
	// All day long is not too long, also when the clocks change.
	r := newRepeated(t)
	r.set(recurring.Silence{Schedule: "30 2 * * *", TimeZone: "Europe/Paris", Duration: model.Duration(day)})
}

// Two instances make the same silences, and learn what happened while they were apart.
func TestRecurringMerge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := newRepeated(t), newRepeated(t)
		share := func(from, to *repeated) {
			to.Merge(copied(t, from.All()))
			to.silences.Merge(copied(t, from.silences.All()))
		}
		created := a.set(recurring.Silence{Schedule: "0 2 * * 0", Duration: model.Duration(2 * hour)})
		b.Merge(copied(t, a.All()))
		time.Sleep(hour)
		b.Plan(time.Now())
		if x, y := a.silences.All()[0], b.silences.All()[0]; x.ID != y.ID || !x.UpdatedAt.Equal(y.UpdatedAt) {
			t.Errorf("different silences: %+v, %+v", x, y)
		}

		// One of them ends the silence before the other one creates it.
		c := newRepeated(t)
		c.Merge(copied(t, a.All()))
		_, _ = a.silences.Expire(a.silences.All()[0].ID)
		time.Sleep(hour)
		c.Plan(time.Now())
		share(c, a)
		share(a, c)
		a.want("expired 1 01:00-1 01:00")
		c.want("expired 1 01:00-1 01:00")

		// The last change wins, whatever the order.
		time.Sleep(hour)
		_, _ = b.Delete(created.ID)
		share(a, b)
		share(b, a)
		if len(a.List())+len(b.List()) != 0 {
			t.Error("the deleted silence is back")
		}
		b.Plan(time.Now())
		b.want("expired 1 01:00-1 01:00")
	})
}

// copied is what goes through the network.
func copied[T any](t *testing.T, v T) T {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var result T
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

type listedRecurring struct {
	ID, Schedule, TimeZone, Duration, CreatedBy, Comment string
	Next                                                 *struct{ StartsAt, EndsAt time.Time }
	Silences                                             []string
}

func (r *running) recurring() []listedRecurring {
	r.t.Helper()
	status, body := r.request("GET", "/api/bealerted/v1/recurring-silences")
	var list []listedRecurring
	if err := json.Unmarshal([]byte(body), &list); err != nil || status != 200 {
		r.t.Fatalf("status %d, %v: %s", status, err, body)
	}
	return list
}

// always is a recurring silence that is active now.
const always = `{"matchers": [{"name": "team", "value": "db", "isRegex": false}], "schedule": "0 0 * * *", "timeZone": "Europe/Paris", "duration": "1d", "createdBy": "alex", "comment": "why"%s}`

func TestRecurringService(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	startStored(t, r)
	const path = "/api/bealerted/v1/recurring-silences"
	status, body := r.send("POST", path, fmt.Sprintf(always, ""))
	if status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	list := r.recurring()
	if len(list) != 1 || len(list[0].Silences) != 2 || list[0].Next == nil || list[0].Duration != "1d" || list[0].TimeZone != "Europe/Paris" {
		t.Fatalf("list: %+v", list)
	}
	muted := func() bool {
		_, body := r.request("GET", "/api/v2/silences?expired=false")
		return strings.Contains(body, `"state":"active"`) && !strings.Contains(body, "period")
	}
	if !muted() {
		t.Error("the API of Alertmanager has no ordinary silence")
	}
	if text := r.tool("route", "A", "team=db"); !strings.Contains(text, "Notified: nobody") || !strings.Contains(text, "why") {
		t.Errorf("route: %s", text)
	}

	// After a restart, the silence that someone ended does not come back.
	if status, body := r.request("DELETE", "/api/v2/silence/"+list[0].Silences[0]); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	r.stop()
	startStored(t, r)
	if again := r.recurring(); len(again) != 1 || again[0].ID != list[0].ID || len(again[0].Silences) != 1 || muted() {
		t.Errorf("after a restart: %+v", again)
	}
	if _, body := r.uiStatus(); !strings.Contains(body, `"name":"recurring_silences"`) {
		t.Errorf("status: %s", body)
	}
	if status, body := r.send("POST", path, fmt.Sprintf(always, `, "id": "`+list[0].ID+`"`)); status != 200 || !strings.Contains(body, list[0].ID) {
		t.Errorf("change: status %d: %s", status, body)
	}
	for content, want := range map[string]string{
		`{`: "invalid recurring silence",
		`{"matchers": [{"name": "a"}], "duration": "1h"}`:                   "name, value and isRegex are required",
		strings.Replace(fmt.Sprintf(always, ""), `"1d"`, `"x"`, 1):          "not a valid duration",
		strings.Replace(fmt.Sprintf(always, ""), "Europe/Paris", "Mars", 1): "unknown time zone",
	} {
		if status, body := r.send("POST", path, content); status != 400 || !strings.Contains(body, want) {
			t.Errorf("%s: status %d: %s", content, status, body)
		}
	}
	if status, _ := r.send("POST", path, fmt.Sprintf(always, `, "id": "x"`)); status != 404 {
		t.Errorf("unknown: status %d", status)
	}
	if status, _ := r.request("DELETE", path+"/"+list[0].ID); status != 200 {
		t.Errorf("deletion: status %d", status)
	}
	if status, _ := r.request("DELETE", path+"/"+list[0].ID); status != 404 {
		t.Errorf("second deletion: status %d", status)
	}
	if muted() || len(r.recurring()) != 0 {
		t.Error("still there after the deletion")
	}
}

func TestRecurringCluster(t *testing.T) {
	m := newMembers(t, 2, func(int, *service.Options) {})
	a, b := m.list[0], m.list[1]
	const path = "/api/bealerted/v1/recurring-silences"
	if status, body := a.send("POST", path, fmt.Sprintf(always, "")); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	waitFor(t, "the other instance", func() bool { return len(b.recurring()) == 1 && len(b.recurring()[0].Silences) == 2 })
	if x, y := a.recurring()[0], b.recurring()[0]; x.ID != y.ID || !slices.Equal(x.Silences, y.Silences) {
		t.Errorf("different: %+v, %+v", x, y)
	}
	if status, _ := b.request("DELETE", path+"/"+b.recurring()[0].ID); status != 200 {
		t.Errorf("deletion: status %d", status)
	}
	waitFor(t, "the end", func() bool {
		_, body := a.request("GET", "/api/v2/silences?expired=false")
		return len(a.recurring()) == 0 && strings.TrimSpace(body) == "[]"
	})
}

func BenchmarkRecurringMerge(b *testing.B) {
	store := recurring.NewStore(&silence.Store{})
	var list []*recurring.Silence
	now := time.Now()
	for i := range 1000 {
		list = append(list, &recurring.Silence{ID: fmt.Sprint(i), Schedule: "@daily", Duration: model.Duration(hour), Matchers: amlabels.Matchers{{Type: amlabels.MatchEqual, Name: "team", Value: "db"}}, UpdatedAt: now, RevisedAt: now})
	}
	if got := store.Merge(list); len(got) != len(list) {
		b.Fatal(len(got))
	}
	b.ReportAllocs()
	for b.Loop() {
		if got := store.Merge(list); len(got) != 0 {
			b.Fatal(len(got))
		}
	}
}

func TestRecurringCompaction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRepeated(t)
		daily := recurring.Silence{Schedule: "@daily", Duration: model.Duration(hour)}
		first, second := r.set(daily), r.set(daily)
		if _, err := r.Delete(first.ID); err != nil {
			t.Fatal(err)
		}
		_, changes := r.Since(0)
		time.Sleep(31 * day)
		r.Plan(time.Now())
		if _, err := r.Delete(second.ID); err != nil {
			t.Fatal(err)
		}
		if got, _ := r.Since(changes); len(got) != 1 || got[0].ID != second.ID || !got[0].Deleted {
			t.Errorf("changes: %+v", got)
		}
	})
}

func TestRecurringEquivalentSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRepeated(t)
		one := recurring.Silence{Schedule: "@weekly", Duration: model.Duration(hour)}
		created := r.set(one)
		one.ID = created.ID
		if _, err := r.silences.Expire(r.silences.All()[0].ID); err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{"0 0 * * 7", "0  0 * * SUN", "0 0 * * 0,7"} {
			one.Schedule = text
			r.wait(time.Minute)
			if changed := r.set(one); !changed.RevisedAt.Equal(created.RevisedAt) {
				t.Errorf("revised for %q", text)
			}
			r.want("expired 1 00:00-1 00:00")
		}
		one.Schedule = "0 0 * * MON"
		r.set(one)
		r.want("expired 1 00:00-1 00:00", "pending 3 00:00-3 01:00")
	})
}
