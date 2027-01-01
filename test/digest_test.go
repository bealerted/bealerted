package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/alertmanager"
	"github.com/bealerted/bealerted/internal/channels"
	"github.com/bealerted/bealerted/internal/config"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/history"
	"github.com/bealerted/bealerted/internal/service"
)

func TestDigestSchedule(t *testing.T) {
	const layout = "2006-01-02 15:04 MST"
	for _, tt := range []struct{ schedule, zone, after, want string }{
		{"0 8 * * *", "UTC", "2026-12-25 08:00 UTC", "2026-12-26 08:00 UTC, 2026-12-27 08:00 UTC"},
		{"0 8 * * *", "UTC", "2026-12-25 07:59 UTC", "2026-12-25 08:00 UTC"},
		{"30 8 * * 1-5", "Europe/Paris", "2026-12-25 12:00 UTC", "2026-12-28 08:30 CET"},
		{"30 8 * * MON,sun", "UTC", "2026-12-25 12:00 UTC", "2026-12-27 08:30 UTC, 2026-12-28 08:30 UTC"},
		{"0 8 * * 7", "UTC", "2026-12-25 12:00 UTC", "2026-12-27 08:00 UTC, 2027-01-03 08:00 UTC"},
		{"0 8 * * 5-7", "UTC", "2026-12-25 12:00 UTC", "2026-12-26 08:00 UTC, 2026-12-27 08:00 UTC, 2027-01-01 08:00 UTC"},
		{"*/20 9-10 * * *", "UTC", "2026-12-25 09:30 UTC", "2026-12-25 09:40 UTC, 2026-12-25 10:00 UTC"},
		{"5/25 9 * * *", "UTC", "2026-12-25 09:00 UTC", "2026-12-25 09:05 UTC, 2026-12-25 09:30 UTC, 2026-12-25 09:55 UTC, 2026-12-26 09:05 UTC"},
		{"0 0 1 jan *", "UTC", "2026-12-25 09:00 UTC", "2027-01-01 00:00 UTC, 2028-01-01 00:00 UTC"},
		{"0 0 29 2 *", "UTC", "2026-12-25 09:00 UTC", "2028-02-29 00:00 UTC"},
		{"0 0 31 * *", "UTC", "2026-12-31 09:00 UTC", "2027-01-31 00:00 UTC, 2027-03-31 00:00 UTC"},
		// Like cron, one of the days is enough if both are given, unless one starts with *.
		{"0 0 1 * 1", "UTC", "2026-12-25 09:00 UTC", "2026-12-28 00:00 UTC, 2027-01-01 00:00 UTC, 2027-01-04 00:00 UTC"},
		{"0 0 */2 * 1", "UTC", "2026-12-28 09:00 UTC", "2027-01-11 00:00 UTC"},
		{"@weekly", "UTC", "2026-12-25 09:00 UTC", "2026-12-27 00:00 UTC"},
		{"@hourly", "UTC", "2026-12-25 23:00 UTC", "2026-12-26 00:00 UTC"},
		{" 0  8 * * * ", "UTC", "2026-12-25 09:00 UTC", "2026-12-26 08:00 UTC"},
		// The clock goes from 2:00 to 3:00 on 28 March 2027, and from 3:00 to 2:00 on 31 October.
		{"30 2 * * *", "Europe/Paris", "2027-03-27 12:00 UTC", "2027-03-28 03:30 CEST, 2027-03-29 02:30 CEST"},
		{"30 2 * * *", "Europe/Paris", "2027-10-30 12:00 UTC", "2027-10-31 02:30 CEST, 2027-11-01 02:30 CET"},
		{"30 * * * *", "Europe/Paris", "2027-10-31 00:00 UTC", "2027-10-31 02:30 CEST, 2027-10-31 02:30 CET, 2027-10-31 03:30 CET"},
		{"30 * * * *", "Europe/Paris", "2027-03-28 00:00 UTC", "2027-03-28 01:30 CET, 2027-03-28 03:30 CEST"},
		{"0 8 * * *", "Europe/Paris", "2027-03-27 12:00 UTC", "2027-03-28 08:00 CEST"},
		{"30 1 * * *", "America/New_York", "2027-11-06 12:00 UTC", "2027-11-07 01:30 EDT, 2027-11-08 01:30 EST"},
		{"45 1 * * *", "Australia/Lord_Howe", "2027-04-03 12:00 UTC", "2027-04-04 01:45 +11, 2027-04-05 01:45 +1030"},
		{"10,30 2 * * *", "Australia/Lord_Howe", "2027-10-02 12:00 UTC", "2027-10-03 02:30 +11, 2027-10-03 02:40 +11"},
		{"0 0 * * *", "America/Havana", "2028-03-11 12:00 UTC", "2028-03-12 01:00 CDT, 2028-03-13 00:00 CDT"},
	} {
		zone, err := time.LoadLocation(tt.zone)
		if err != nil {
			t.Fatal(err)
		}
		s, err := digest.ParseSchedule(tt.schedule, zone)
		if err != nil {
			t.Errorf("%q: %v", tt.schedule, err)
			continue
		}
		at, err := time.Parse(layout, tt.after)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		start := at
		for range strings.Count(tt.want, ",") + 1 {
			at = s.Next(at)
			got = append(got, at.Format(layout))
		}
		if strings.Join(got, ", ") != tt.want {
			t.Errorf("%q after %s = %s, want %s", tt.schedule, tt.after, strings.Join(got, ", "), tt.want)
		}
		if last := s.Last(start, at); !last.Equal(at) {
			t.Errorf("%q: the last one until %s = %s", tt.schedule, at, last)
		}
		if last := s.Last(at, at.Add(time.Second)); !last.IsZero() {
			t.Errorf("%q: the last one after %s = %s", tt.schedule, at, last)
		}
	}
	for text, want := range map[string]string{
		"": "want 5 fields", "0 8 * *": "want 5 fields", "0 0 8 * * *": "want 5 fields", "@every 5m": "want 5 fields",
		"60 8 * * *": `minute: invalid value "60"`, "0 24 * * *": "hour: invalid", "0 0 0 * *": "day of the month: invalid",
		"0 0 * 13 *": "month: invalid", "0 0 * * 8": "day of the week: invalid", "0 0 * * foo": "day of the week: invalid",
		"*/0 * * * *": "invalid step", "*/x * * * *": "invalid step", "5-1 * * * *": "its end is before", "1, * * * *": "minute: invalid", "-1 * * * *": "minute: invalid",
		"0 0 30 2 *": "never happens", "TZ=UTC 0 0 * * *": "want 5 fields",
	} {
		if _, err := digest.ParseSchedule(text, time.UTC); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want %q", text, err, want)
		}
	}
}

const digestRouting = `
route: {receiver: ops}
receivers:
  - name: ops
    webhook_configs: [{url: 'http://a'}, {url: 'http://b'}]
  - name: on-call
    pagerduty_configs: [{routing_key: a}]
  - name: nobody
`

// digestTest runs digests in a simulated time, and describes what is sent.
type digestTest struct {
	t       *testing.T
	history *historyTest
	mu      sync.Mutex
	sent    []string
	last    digest.Message
	// fail gives the error of a channel. It may be nil.
	fail func(ctx context.Context, channel string) error
}

func newDigestTest(t *testing.T) *digestTest {
	t.Helper()
	return &digestTest{t: t, history: openHistory(t, "")}
}

func (r *digestTest) target(text string) digest.Target {
	r.t.Helper()
	c, err := config.Parse("c.yml", []byte(digestRouting+text))
	if err != nil {
		r.t.Fatal(err)
	}
	routing, err := alertmanager.Merge(c.Sections, "")
	if err != nil {
		r.t.Fatal(err)
	}
	if err := c.CheckDigests(routing, 90*24*time.Hour); err != nil {
		r.t.Fatal(err)
	}
	return digest.Target{Digests: c.Digests, Routing: routing, ExternalURL: &url.URL{Scheme: "http", Host: "ba"}, Send: func(ctx context.Context, receiver string, channel alertmanager.Channel, m digest.Message) error {
		r.mu.Lock()
		fail := r.fail
		r.mu.Unlock()
		if fail != nil {
			if err := fail(ctx, channel.String()); err != nil {
				return err
			}
		}
		time.Sleep(time.Second) // As a real server.
		r.mu.Lock()
		defer r.mu.Unlock()
		r.last = m
		r.sent = append(r.sent, fmt.Sprintf("%s %s %s: %s", time.Now().UTC().Format("02T15:04"), receiver, channel, m.Title))
		return nil
	}}
}

func (r *digestTest) setFail(fail func(ctx context.Context, channel string) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fail = fail
}

func (r *digestTest) runner(changes ...func(o *digest.Options)) *digest.Runner {
	o := digest.Options{History: r.history, Changed: func() {}, Log: slog.New(slog.DiscardHandler)}
	for _, change := range changes {
		change(&o)
	}
	return digest.NewRunner(o)
}

// want checks what was sent since the last call, in any order.
func (r *digestTest) want(want ...string) {
	r.t.Helper()
	time.Sleep(2 * time.Second)
	synctest.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	slices.Sort(r.sent)
	if strings.Join(r.sent, "\n") != strings.Join(want, "\n") {
		r.t.Errorf("sent:\n%s\nwant:\n%s", strings.Join(r.sent, "\n"), strings.Join(want, "\n"))
	}
	r.sent = nil
}

// The simulated time starts on 1 January 2000 at midnight, UTC.
func TestDigestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDigestTest(t)
		runner := r.runner()
		runner.Update(r.target("digests: [{name: daily, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 24h}, {name: quiet, schedule: '0 9 * * *', timezone: UTC, receiver: ops, period: 24h, send_empty: false}]"))
		stop := runInBackground(runner.Run)
		time.Sleep(7*time.Hour + 59*time.Minute)
		r.want()
		time.Sleep(time.Minute)
		r.want("01T08:00 ops webhook[0]: daily: nothing to report", "01T08:00 ops webhook[1]: daily: nothing to report")
		time.Sleep(time.Hour)
		r.want()
		status := runner.Status()
		if s := status[1]; !s.Run.Skipped || !s.Run.Finished || s.Run.Failed() || s.Next.Format("02T15:04") != "02T09:00" {
			t.Errorf("quiet = %+v", s)
		}
		if s := status[0]; s.Run.Skipped || len(s.Run.Channels) != 2 || s.Run.Failed() || s.Run.At.Format("02T15:04") != "01T08:00" {
			t.Errorf("daily = %+v", s)
		}
		r.history.add("A", 10*time.Hour, 11*time.Hour)
		r.history.add("B", 10*time.Hour, 100*time.Hour)
		time.Sleep(24 * time.Hour)
		r.want("02T08:00 ops webhook[0]: daily: 2 alerts, 1 still firing", "02T08:00 ops webhook[1]: daily: 2 alerts, 1 still firing",
			"02T09:00 ops webhook[0]: quiet: 2 alerts, 1 still firing", "02T09:00 ops webhook[1]: quiet: 2 alerts, 1 still firing")

		// By hand: the schedule goes on.
		results, err := runner.SendNow(t.Context(), "quiet")
		if err != nil || len(results) != 2 {
			t.Errorf("results = %v, %v", results, err)
		}
		r.want("02T09:00 ops webhook[0]: quiet: 2 alerts, 1 still firing", "02T09:00 ops webhook[1]: quiet: 2 alerts, 1 still firing")
		if _, err := runner.SendNow(t.Context(), "absent"); !errors.Is(err, digest.ErrUnknown) {
			t.Errorf("error = %v", err)
		}

		// Another configuration, with the same time for one of them.
		runner.Update(r.target("digests: [{name: daily, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 1h}, {name: new, schedule: '0 10 * * *', timezone: UTC, receiver: ops, period: 1h}]"))
		time.Sleep(24 * time.Hour)
		r.want("02T10:00 ops webhook[0]: new: 1 alert, 1 still firing", "02T10:00 ops webhook[1]: new: 1 alert, 1 still firing",
			"03T08:00 ops webhook[0]: daily: 1 alert, 1 still firing", "03T08:00 ops webhook[1]: daily: 1 alert, 1 still firing")
		stop()
		time.Sleep(24 * time.Hour)
		r.want()
	})
}

func TestDigestRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDigestTest(t)
		const daily = "digests: [{name: daily, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 24h}]"
		var saved []digest.Run
		start := func(text string) func() {
			runner := r.runner()
			runner.Restore(saved)
			runner.Update(r.target(text))
			stop := runInBackground(runner.Run)
			return func() {
				stop()
				saved, _ = runner.Since(0)
			}
		}
		// It was never sent, but bealerted knew it before it stopped.
		stop := start(daily)
		time.Sleep(time.Hour)
		stop()
		time.Sleep(9 * time.Hour)
		stop = start(daily)
		r.want("01T10:00 ops webhook[0]: daily: nothing to report", "01T10:00 ops webhook[1]: daily: nothing to report")
		if !r.last.Data.To.Equal(time.Date(2000, 1, 1, 8, 0, 0, 0, time.UTC)) {
			t.Errorf("period until %s", r.last.Data.To)
		}
		stop()
		stop = start(daily) // Not twice.
		time.Sleep(time.Hour)
		r.want()
		stop()
		// After several days, only the last one.
		time.Sleep(72 * time.Hour)
		stop = start(daily)
		r.want("04T11:00 ops webhook[0]: daily: nothing to report", "04T11:00 ops webhook[1]: daily: nothing to report")
		stop()
		// Another schedule did not miss anything.
		time.Sleep(48 * time.Hour)
		stop = start(strings.Replace(daily, "0 8", "0 7", 1))
		r.want()
		// A stop during the attempts: only the channel that failed gets it later.
		r.setFail(func(ctx context.Context, channel string) error {
			if channel != "webhook[0]" {
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		})
		time.Sleep(20*time.Hour + time.Minute)
		r.want("07T07:00 ops webhook[1]: daily: nothing to report")
		stop()
		r.setFail(nil)
		stop = start(strings.Replace(daily, "0 8", "0 7", 1))
		r.want("07T07:01 ops webhook[0]: daily: nothing to report")
		stop()
		if run := saved[0]; !run.Finished || run.Failed() {
			t.Errorf("run = %+v", run)
		}

		// A channel that fails until the end is told, and is not tried again by a restart.
		r.setFail(func(ctx context.Context, channel string) error {
			if channel == "webhook[0]" {
				<-ctx.Done()
				return errors.New("refused")
			}
			return nil
		})
		stop = start(strings.Replace(daily, "0 8", "0 7", 1))
		time.Sleep(24*time.Hour + 5*time.Minute)
		r.want("08T07:00 ops webhook[1]: daily: nothing to report")
		stop()
		if run := saved[0]; !run.Finished || !run.Failed() || run.Channels["webhook[0]"].Error != "refused" {
			t.Errorf("run = %+v", run)
		}
		r.setFail(nil)
		stop = start(strings.Replace(daily, "0 8", "0 7", 1))
		time.Sleep(time.Hour)
		r.want()
		stop()
	})
}

// Two instances share what they sent, as in a cluster.
func TestDigestCluster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDigestTest(t)
		list := make([]*digest.Runner, 2)
		var connected atomic.Bool
		connected.Store(true)
		for i := range list {
			list[i] = r.runner(func(o *digest.Options) {
				o.Turn = func(ctx context.Context) error {
					select {
					case <-time.After(time.Duration(i) * 15 * time.Second):
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				o.Changed = func() {
					if connected.Load() {
						runs, _ := list[i].Since(0)
						list[1-i].Merge(runs)
					}
				}
			})
			list[i].Update(r.target("digests: [{name: daily, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 24h}, {name: quiet, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 24h, send_empty: false}]"))
		}
		stops := []func(){runInBackground(list[0].Run), runInBackground(list[1].Run)}
		time.Sleep(9 * time.Hour)
		r.want("01T08:00 ops webhook[0]: daily: nothing to report", "01T08:00 ops webhook[1]: daily: nothing to report")
		if s := list[1].Status(); s[0].Run.Failed() || !s[0].Run.Finished || !s[1].Run.Skipped {
			t.Errorf("second instance = %+v", s)
		}
		// One channel does not work for the first instance: the second one sends to it alone.
		first := true
		var tried atomic.Int64
		r.setFail(func(ctx context.Context, channel string) error {
			r.mu.Lock()
			fails := first && channel == "webhook[1]"
			if fails {
				first = false
			}
			r.mu.Unlock()
			if fails {
				start := time.Now()
				<-ctx.Done()
				tried.Store(int64(time.Since(start)))
				return ctx.Err()
			}
			return nil
		})
		time.Sleep(24 * time.Hour)
		r.want("02T08:00 ops webhook[0]: daily: nothing to report", "02T08:00 ops webhook[1]: daily: nothing to report")
		for i := range list {
			if s := list[i].Status()[0]; s.Run.Failed() || !s.Run.Finished {
				t.Errorf("instance %d = %+v", i, s.Run)
			}
		}
		if took := time.Duration(tried.Load()); took == 0 || took > time.Minute {
			t.Errorf("the first instance tried for %s, after the success of the other", took)
		}
		// The first one is stopped.
		stops[0]()
		time.Sleep(24 * time.Hour)
		r.want("03T08:00 ops webhook[0]: daily: nothing to report", "03T08:00 ops webhook[1]: daily: nothing to report")
		// Without connection, twice is better than never.
		connected.Store(false)
		stops[0] = runInBackground(list[0].Run)
		time.Sleep(24 * time.Hour)
		r.want("04T08:00 ops webhook[0]: daily: nothing to report", "04T08:00 ops webhook[0]: daily: nothing to report",
			"04T08:00 ops webhook[1]: daily: nothing to report", "04T08:00 ops webhook[1]: daily: nothing to report")
		stops[0]()
		stops[1]()
	})
}

func TestDigestMerge(t *testing.T) {
	r := newDigestTest(t)
	runner := r.runner()
	at := time.Now().Add(-25 * time.Hour).Truncate(time.Second)
	run := func(at time.Time, finished bool, channels map[string]digest.Result) digest.Run {
		return digest.Run{Name: "daily", Schedule: "0 8 * * * UTC", Since: at.Add(-24 * time.Hour), At: at, Finished: finished, Channels: channels}
	}
	failed, sent := digest.Result{Error: "refused"}, digest.Result{SentAt: at.Add(time.Second)}
	runner.Restore([]digest.Run{run(at, true, map[string]digest.Result{"webhook[0]": failed, "webhook[1]": sent})})
	for i, step := range []struct {
		run    digest.Run
		merged bool
		want   string
	}{
		{run(at.Add(-24*time.Hour), true, map[string]digest.Result{"webhook[0]": sent}), false, "[refused ] true"}, // Too old.
		{run(at, false, map[string]digest.Result{"webhook[1]": failed}), false, "[refused ] true"},
		{run(at, false, map[string]digest.Result{"webhook[0]": sent}), true, "[ ] true"},
		{run(at, false, map[string]digest.Result{"webhook[0]": sent}), false, "[ ] true"}, // Known.
		{digest.Run{Name: "other", At: at}, false, "[ ] true"},
		{run(at.Add(72*time.Hour), true, map[string]digest.Result{"webhook[0]": sent}), false, "[ ] true"}, // Its clock is wrong.
		{run(at.Add(24*time.Hour), false, map[string]digest.Result{"webhook[0]": failed}), true, "[refused] false"},
	} {
		_, before := runner.Since(0)
		merged := runner.Merge([]digest.Run{step.run})
		runs, after := runner.Since(0)
		var errs []string
		for _, name := range slices.Sorted(maps.Keys(runs[0].Channels)) {
			errs = append(errs, runs[0].Channels[name].Error)
		}
		if got := fmt.Sprintf("%v %t", errs, runs[0].Finished); merged != step.merged || got != step.want || (after != before) != merged || len(runs) != 1 {
			t.Errorf("step %d: merged %t, %s, want %t, %s", i, merged, got, step.merged, step.want)
		}
	}
}

// The clock was 30 days in advance when the last digest was sent.
func TestDigestClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDigestTest(t)
		runner := r.runner()
		sent := time.Now().Add(30 * 24 * time.Hour)
		runner.Restore([]digest.Run{{Name: "daily", Schedule: "0 8 * * * UTC", Since: sent.Add(-24 * time.Hour), At: sent, Finished: true}})
		runner.Update(r.target("digests: [{name: daily, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 24h}]"))
		stop := runInBackground(runner.Run)
		defer stop()
		time.Sleep(9 * time.Hour)
		r.want("01T08:00 ops webhook[0]: daily: nothing to report", "01T08:00 ops webhook[1]: daily: nothing to report")
	})
}

const pastDigest = `{"version": 1, "savedAt": "2020-06-01T00:00:00Z", "data": [{"name": "yearly", "schedule": "0 0 1 1 * UTC", "since": "2020-06-01T00:00:00Z", "alerts": 0}]}`

// Real instances, all of which missed a digest while they were stopped.
func TestDigestMembers(t *testing.T) {
	t.Parallel()
	m := newMembers(t, 3, func(_ int, o *service.Options) {
		o.HistoryRetention = 24 * time.Hour
		dir := filepath.Dir(o.Storage)
		if err := os.MkdirAll(o.Storage, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{
			filepath.Join(o.Storage, "digests.json"): pastDigest,
			filepath.Join(dir, "b.yml"):              "digests: [{name: yearly, schedule: '0 0 1 1 *', timezone: UTC, receiver: ops, period: 1h}]\n",
		} {
			if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		o.Config = filepath.Join(dir, "b.yml")
	})
	m.connected(3)
	for _, r := range m.list {
		waitForLong(t, "digest", func() bool { l := r.digests(); return l[0].Last != nil && l[0].Last.State == "sent" })
		waitFor(t, "digest in the file", func() bool {
			content, err := os.ReadFile(filepath.Join(r.dir, "state", "digests.json"))
			return err == nil && strings.Contains(string(content), `"sentAt"`)
		})
	}
	time.Sleep(3 * memberTurn) // The turns of all.
	if got := len(m.server.all()); got != 1 {
		t.Errorf("%d digests are sent, want 1", got)
		for i, r := range m.list {
			t.Logf("instance %d:\n%s", i, r.logs)
		}
	}

	// An instance of an older version does not ask for the digests: its request waits.
	var known struct {
		ID       string
		Position struct{ Silences, Notifications, Digests uint64 }
	}
	m.list[0].getJSON("/api/cluster/v1/changes", &known)
	if known.Position.Digests != 0 {
		t.Errorf("position = %+v", known.Position)
	}
	query := fmt.Sprintf("/api/cluster/v1/changes?known=%s&silences=%d&notifications=%d&wait=300ms", known.ID, known.Position.Silences, known.Position.Notifications)
	for more, waits := range map[string]bool{"": true, "&digests=0": false} {
		start := time.Now()
		status, body := m.list[0].request("GET", query+more)
		if took := time.Since(start); status != 200 || took >= 300*time.Millisecond != waits || strings.Contains(body, `"yearly"`) == waits {
			t.Errorf("%q: status %d after %s: %s", more, status, took, body)
		}
	}
	if status, _ := m.list[0].request("GET", query+"&digests=x"); status != 400 {
		t.Errorf("status %d", status)
	}
}

func TestDigestContent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDigestTest(t)
		for i, name := range []string{"Old", "Before", "During", "During", "During", "Long", "{{ evil }}<b>"} {
			start := []time.Duration{0, 22 * time.Hour, 24 * time.Hour, 26 * time.Hour, 28 * time.Hour, time.Hour, 25 * time.Hour}[i]
			end := []time.Duration{time.Hour, 24 * time.Hour, 25 * time.Hour, 27 * time.Hour, 29 * time.Hour, 1000 * time.Hour, 26 * time.Hour}[i]
			r.history.add(name, start, end)
		}
		time.Sleep(47 * time.Hour)
		preview := func(settings string) digest.Message {
			t.Helper()
			runner := r.runner()
			runner.Update(r.target("digests: [{name: d, schedule: '0 8 * * *', receiver: ops, period: 24h" + settings + "}]"))
			m, err := runner.Preview(t.Context(), "d")
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		m := preview(", timezone: Europe/Paris")
		const want = `From 2 Jan 2000 00:00 to 3 Jan 2000 00:00 CET

- During: 3
- Before: 1
- Long: 1 (1 still firing)
- {{ evil }}<b>: 1

http://ba/#/history?from=2000-01-01T23%3A00%3A00Z&period=custom&to=2000-01-02T23%3A00%3A00Z`
		if m.Title != "d: 6 alerts, 1 still firing" || m.Text != want {
			t.Errorf("%s\n%s\nwant:\n%s", m.Title, m.Text, want)
		}
		if !strings.Contains(m.HTML, "<li><b>During</b>: 3</li>") || !strings.Contains(m.HTML, "&lt;b&gt;</b>: 1") {
			t.Errorf("html = %s", m.HTML)
		}
		if a := m.Data.Alerts; len(a) != 6 || a[0].Labels["alertname"] != "During" || a[0].Status != "resolved" || a[5].Status != "firing" {
			t.Errorf("alerts = %+v", a)
		}
		m = preview(", timezone: UTC, matchers: ['alertname=~\"D.*|L.*\"', alertname!=Long]")
		if m.Data.Total != 3 || m.Data.Firing != 0 || !strings.Contains(m.Data.URL, "filter=") {
			t.Errorf("filtered = %+v", m.Data)
		}
		// A text without html, and other groups.
		m = preview(`, title: "{{ .Name }}\n{{ .Total }}", text: "{{ range .Groups }}<{{ .Name }}> {{ .Count }}\n{{ end }}{{ len .Alerts }}", group_by: [team]`)
		if m.Title != "d 6" || m.Text != "<(no name)> 6\n6" || m.HTML != "&lt;(no name)&gt; 6<br>\n6" {
			t.Errorf("own texts = %q %q %q", m.Title, m.Text, m.HTML)
		}
		m = preview(", matchers: [a=b]")
		if m.Title != "d: nothing to report" || !strings.Contains(m.Text, "No alert fired.") {
			t.Errorf("empty = %q %q", m.Title, m.Text)
		}

		// Many alerts: all are counted, the last ones are given.
		for i := range 2600 {
			start := r.history.start.Add(40*time.Hour + time.Duration(i)*time.Second)
			r.history.Add([]*alert.Alert{alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": model.LabelValue(fmt.Sprintf("Many%d", i%30)), "i": model.LabelValue(strconv.Itoa(i))},
				StartsAt: start, EndsAt: start.Add(time.Hour),
			}, time.Now(), false)})
		}
		m = preview(", matchers: ['alertname=~\"Many.*\"']")
		if m.Data.Total != 2600 || len(m.Data.Groups) != 30 || len(m.Data.Alerts) != 1000 || !strings.Contains(m.Text, "- and 10 more") {
			t.Errorf("total = %d, groups = %d, alerts = %d\n%s", m.Data.Total, len(m.Data.Groups), len(m.Data.Alerts), m.Text)
		}
		if got := m.Data.Alerts[0].StartsAt.Sub(r.history.start); got != 40*time.Hour+2599*time.Second {
			t.Errorf("last alert after %s", got)
		}
	})
}

func TestDigestConfig(t *testing.T) {
	const valid = "name: a, schedule: '0 8 * * *', receiver: ops, period: 24h"
	for content, want := range map[string]string{
		"{" + valid + "}": "",
		"{" + valid + ", timezone: Europe/Paris, matchers: [a=b, 'c=~\"d|e\"'], group_by: [x, y], send_empty: false, title: a, text: b, html: c}": "",
		"{schedule: '0 8 * * *', receiver: ops, period: 24h}":                    "name is required",
		"{name: a, schedule: '0 8 * * *', period: 24h}":                          "receiver is required",
		"{name: a, receiver: ops, period: 24h}":                                  "schedule is required",
		"{name: a, schedule: '0 8 * * *', receiver: ops}":                        "period is required",
		"{name: a, schedule: '0 8', receiver: ops, period: 1d}":                  `digest "a": invalid schedule: want 5 fields`,
		"{" + valid + ", timezone: Mars}":                                        `unknown timezone "Mars"`,
		"{" + valid + ", matchers: ['=b']}":                                      "invalid matcher",
		"{" + valid + ", group_by: []}":                                          "group_by must have",
		"{" + valid + ", color: red}":                                            `unknown field "color"`,
		"{" + valid + "}, {" + valid + "}":                                       "the name is used twice",
		"{name: a, schedule: '0 8 * * *', receiver: ops, period: 1s}":            "period must be at least 1m",
		"{name: a, schedule: '0 8 * * *', receiver: ops, period: 100d}":          `c.yml:8:11: digest "a": the period is longer than the history, which keeps the alerts for 90d`,
		"{name: a, schedule: '0 8 * * *', receiver: x, period: 1d}":              `unknown receiver "x"`,
		"{name: a, schedule: '0 8 * * *', receiver: on-call, period: 1d}":        "has no channel for a digest",
		"{name: a, schedule: '0 8 * * *', receiver: nobody, period: 1d}":         "has no channel for a digest",
		"{" + valid + ", text: '{{ .Alert }}'}":                                  "invalid template in text",
		"{" + valid + ", title: '{{ if .Total }}{{ template \"x\" }}{{ end }}'}": "invalid template in title",
		"{" + valid + ", html: '{{ range .Alerts }}{{ .Nope }}{{ end }}'}":       "invalid template in html",
	} {
		c, err := config.Parse("c.yml", []byte(strings.TrimPrefix(digestRouting, "\n")+"digests: ["+content+"]\n"))
		if err == nil {
			routing, mergeErr := alertmanager.Merge(c.Sections, "")
			if mergeErr != nil {
				t.Fatal(mergeErr)
			}
			err = c.CheckDigests(routing, 90*24*time.Hour)
		}
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: error %v, want %q", content, err, want)
		}
	}
	// What the other settings must have.
	for content, want := range map[string]string{
		"digests: [{" + valid + "}]\n":                                                             "a digest needs route and receivers",
		digestRouting + "features: {history: false}\ndigests: [{" + valid + "}]\n":                 "a digest needs the history",
		digestRouting + "storage: {history_retention: 1h}\ndigests: [{" + valid + "}]":             "longer than the history",
		digestRouting + "features: {history: false, digests: false}\ndigests: [{" + valid + "}]\n": "",
		digestRouting + "digests: [{" + valid + "}]\n":                                             "",
	} {
		dir := t.TempDir()
		var out safeBuffer
		code := runCLI(t.Context(), &out, "check", "--config", writeRules(t, dir, "b.yml", content))
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(out.String(), want)) {
			t.Errorf("%s: exit code %d: %s, want %q", content, code, out.String(), want)
		}
	}
}

// Every channel that can have a digest sends its texts, whatever the alerts have, and nothing
// that is only for the alerts.
func TestDigestChannels(t *testing.T) {
	const title, text = "daily: {{ evil }}", "line {{ .Nope }} & <i>\n- second"
	server := newChatServer(t, chatAnswer(200, `{"ok": true, "errcode": 0, "code": 0, "StatusCode": 0, "status": 1, "success": true, "access_token": "a"}`, "Content-Type", "application/json"))
	proxy := server.viaProxy(t)
	for _, one := range []struct{ name, settings string }{
		{"discord", "webhook_url: SERVER"}, {"mattermost", "webhook_url: SERVER, attachments: [{text: 0ld}]"}, {"msteams", "webhook_url: SERVER"}, {"msteamsv2", "webhook_url: SERVER"},
		{"pushover", "user_key: u, token: t, html: true, PROXY"}, {"rocketchat", "api_url: SERVER, token_id: a, token: b, channel: c, fields: [{title: 0ld, value: 0ld}]"},
		{"slack", "api_url: SERVER, channel: c, pretext: 0ld, message_text: 0ld, update_message: false, fields: [{title: 0ld, value: 0ld}], actions: [{type: button, text: 0ld, url: 'http://0ld'}]"},
		{"telegram", "api_url: SERVER, bot_token: a, chat_id: 1"}, {"webex", "api_url: SERVER, room_id: a, http_config: {authorization: {credentials: s}}"},
		{"webhook", "url: SERVER, payload: {a: 0ld}"}, {"webhook", "url: SERVER, max_alerts: 1"},
		{"wechat", "api_url: SERVER, api_secret: a, corp_id: b, to_user: c"}, {"apprise", "url: SERVER, key: a"}, {"apprise", "url: SERVER, key: a, format: html"},
		{"dingtalk", "webhook_url: SERVER"}, {"feishu", "webhook_url: SERVER"}, {"googlechat", "webhook_url: SERVER, thread_key: 0ld"}, {"gotify", "url: SERVER, token: a"},
		{"line", "access_token: a, to: b, PROXY"}, {"matrix", "url: SERVER, access_token: a, room: '!a'"}, {"matrix", "url: SERVER, access_token: a, room: '!a', html: ''"},
		{"nextcloudtalk", "url: SERVER, bot_secret: a, conversation: b"}, {"ntfy", "url: SERVER, topic: a"}, {"signal", "url: SERVER, number: a, to: b, styled: true"},
		{"sms", "twilio: {account_sid: a, auth_token: b, from: c}, to: '+1', PROXY"}, {"zulip", "url: SERVER, bot_email: a, api_key: b, channel: c, topic: 0ld"},
		{"sns", "api_url: SERVER, topic_arn: 'arn:aws:sns:eu-west-1:1:a', sigv4: {region: eu-west-1, access_key: a, secret_key: b}"},
		{"sns", "api_url: SERVER, phone_number: '+1', sigv4: {region: eu-west-1, access_key: a, secret_key: b}"},
	} {
		settings := strings.NewReplacer("SERVER", "'"+server.URL+"'", "PROXY", proxy).Replace(one.settings)
		c, err := alertmanager.Parse("am.yml", []byte("route: {receiver: a}\nreceivers: [{name: a, "+one.name+"_configs: [{"+settings+"}]}]\n"))
		if err != nil {
			t.Errorf("%s: %v", one.name, err)
			continue
		}
		set, err := channels.New(c, channels.Options{ExternalURL: &url.URL{Scheme: "http", Host: "ba"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"digest", "message"} {
			before := len(server.all())
			m := digest.Message{Title: title, Text: text, HTML: "<p>rich</p>", Data: digest.Data{Name: "daily", To: time.Now(), URL: "http://ba/#/history"}}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			rich := "<p>rich</p>"
			if kind == "digest" {
				err = set.SendDigest(ctx, "a", c.Receivers[0].Channels()[0], m)
			} else {
				rich = "line {{ .Nope }} &amp; &lt;i&gt;<br>\n- second"
				_, err = set.SendText(ctx, "a", c.Receivers[0].Channels()[0], channels.Text{Title: title, Text: text, URL: "http://ba/"})
			}
			cancel()
			requests := server.all()[before:]
			if len(requests) == 0 {
				t.Errorf("%s, "+kind+": nothing is sent: %v", one.name, err)
				continue
			}
			if err != nil && one.name != "sns" { // Its answer is in XML.
				t.Errorf("%s, "+kind+": %v", one.name, err)
			}
			var all strings.Builder
			var walk func(v any)
			walk = func(v any) {
				switch v := v.(type) {
				case map[string]any:
					for _, value := range v {
						walk(value)
					}
				case []any:
					for _, value := range v {
						walk(value)
					}
				default:
					fmt.Fprintln(&all, v)
				}
			}
			walk(requests[len(requests)-1].body)
			got := strings.ReplaceAll(all.String(), "  \n", "\n") // The line ends of DingTalk.
			html := strings.Contains(settings, "format: html")
			if !strings.Contains(got, title) || !strings.Contains(got, text) && !html {
				t.Errorf("%s, "+kind+": %s", one.name, got)
			}
			if (html || one.name == "matrix" && !strings.Contains(settings, "html")) != strings.Contains(got, rich) {
				t.Errorf("%s, "+kind+": html in %s", one.name, got)
			}
			for _, bad := range []string{"0ld", "RESOLVED", "FIRING", "no value"} {
				if strings.Contains(got, bad) {
					t.Errorf("%s, "+kind+": %q in %s", one.name, bad, got)
				}
			}
		}
	}
}

func TestDigestEmail(t *testing.T) {
	server := newMailServer(t, false)
	c, err := alertmanager.Parse("am.yml", []byte("route: {receiver: a}\nreceivers: [{name: a, email_configs: [{to: a@a, from: b@b, smarthost: '"+server.address+"', require_tls: false, headers: {Subject: old, X-Team: ops}, html: old, text: old}]}]\n"))
	if err != nil {
		t.Fatal(err)
	}
	set, err := channels.New(c, channels.Options{ExternalURL: &url.URL{}, Log: slog.New(slog.DiscardHandler)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := set.SendDigest(t.Context(), "a", c.Receivers[0].Channels()[0], digest.Message{Title: "daily: é", Text: "text", HTML: "<p>html</p>"}); err != nil {
		t.Fatal(err)
	}
	_, messages := server.all()
	header, parts := readMail(t, messages[0])
	if header.Get("Subject") != "=?utf-8?q?daily:_=C3=A9?=" || header.Get("X-Team") != "ops" || strings.TrimSpace(parts["text/plain; charset=UTF-8"]) != "text" || strings.TrimSpace(parts["text/html; charset=UTF-8"]) != "<p>html</p>" {
		t.Errorf("mail = %v %v", header, parts)
	}
}

func (r *running) digests() (list []struct {
	Name, Schedule, Receiver string
	Next                     time.Time
	Last                     *struct {
		State  string
		Alerts int
		Error  string
	}
}) {
	r.t.Helper()
	r.getJSON("/api/ui/v1/digests", &list)
	return list
}

func TestDigestService(t *testing.T) {
	server := newChatServer(t)
	r := storedRunning(t, server.URL)
	const routing = "digests: [{name: soon, schedule: '* * * * *', receiver: ops, period: 1h, matchers: [alertname=A]}]\n"
	r.write("b.yml", routing)
	r.signals = make(chan os.Signal)
	withConfig := func(o *service.Options) { o.Config = filepath.Join(r.dir, "b.yml") }
	startStored(t, r, withHistory, withConfig)
	if list := r.digests(); len(list) != 1 || list[0].Name != "soon" || list[0].Receiver != "ops" || time.Until(list[0].Next) > time.Minute {
		t.Errorf("digests = %+v", list)
	}
	if status, body := r.post(`[{"labels": {"alertname": "A"}}, {"labels": {"alertname": "B"}}]`); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	if status, body := r.request("GET", "/api/ui/v1/digests/preview?name=soon"); status != 200 || !strings.Contains(body, `"alerts":1`) || !strings.Contains(body, "- A: 1 (1 still firing)") {
		t.Errorf("preview: status %d: %s", status, body)
	}
	// The link of a digest has the alerts of its last second.
	_, body := r.request("GET", "/api/ui/v1/digests/preview?name=soon")
	link, err := url.ParseQuery(regexp.MustCompile(`#/history\?([^"]+)`).FindStringSubmatch(strings.ReplaceAll(body, `\u0026`, "&"))[1])
	if err != nil {
		t.Fatal(err)
	}
	if page := r.history(link.Encode()); len(page.Alerts) != 1 {
		t.Errorf("alerts of the link %v: %+v", link, page)
	}
	if status, _ := r.request("GET", "/api/ui/v1/digests/preview?name=other"); status != 404 {
		t.Errorf("preview of an unknown digest: status %d", status)
	}
	isDigest := func(c chatRequest) bool { return c.body["type"] == "digest" }
	if status, body := r.send("POST", "/api/ui/v1/digests/send", `{"name": "soon"}`); status != 200 || !strings.Contains(body, `"name":"webhook[0]","sentAt":"`) {
		t.Errorf("send: status %d: %s", status, body)
	}
	i := slices.IndexFunc(server.all(), isDigest)
	if i < 0 {
		t.Fatal("no digest is received")
	}
	if got := server.all()[i].body; got["total"] != 1.0 || got["name"] != "soon" || got["title"] != "soon: 1 alert, 1 still firing" {
		t.Errorf("digest = %v", got)
	}
	if status, body := r.send("POST", "/api/ui/v1/digests/test", `{"name": "soon", "channel": "webhook[0]"}`); status != 200 || !strings.Contains(body, `"name":"webhook[0]","sentAt":"`) {
		t.Errorf("test: status %d: %s", status, body)
	}
	if all := server.all(); !slices.ContainsFunc(all, func(c chatRequest) bool { return c.body["title"] == "[TEST] soon: 1 alert, 1 still firing" }) {
		t.Errorf("no test among %v", all)
	}
	for body, want := range map[string]int{`{"name": "x"}`: 404, `{`: 400, `{"name": "soon", "channel": "slack[0]"}`: 400} {
		if status, _ := r.send("POST", "/api/ui/v1/digests/test", body); status != want {
			t.Errorf("test %s: status %d, want %d", body, status, want)
		}
	}
	for body, want := range map[string]int{`{"name": "x"}`: 404, `{`: 400} {
		if status, _ := r.send("POST", "/api/ui/v1/digests/send", body); status != want {
			t.Errorf("%s: status %d, want %d", body, status, want)
		}
	}
	if _, body := r.request("GET", "/metrics"); !strings.Contains(body, `bealerted_digest_last_run_timestamp_seconds{digest="soon"}`) {
		t.Error("no metric")
	}
	// A digest is saved as soon as a reload adds it, to know that it is missed after a crash.
	r.write("b.yml", strings.Replace(routing, "[{", "[{name: added, schedule: '0 0 1 1 *', receiver: ops, period: 1h}, {", 1))
	r.reload()
	if content, err := os.ReadFile(filepath.Join(r.dir, "state", "digests.json")); err != nil || !strings.Contains(string(content), `"added"`) {
		t.Errorf("stored = %s, %v", content, err)
	}
	r.write("b.yml", strings.Replace(routing, "digests:", "features: {receiver_tests: false}\ndigests:", 1))
	r.reload()
	if status, _ := r.send("POST", "/api/ui/v1/digests/test", `{"name": "soon"}`); status != 404 {
		t.Errorf("disabled test: status %d", status)
	}
	r.write("b.yml", routing)
	r.reload()
	r.stop()

	// A digest that was due during a stop is sent at the start, once.
	stored := filepath.Join(r.dir, "state", "digests.json")
	content, err := os.ReadFile(stored)
	if err != nil {
		t.Fatal(err)
	}
	r.write("b.yml", strings.Replace(routing, "* * * * *", "0 0 1 1 *", 1))
	past := `{"name":"soon","schedule":"0 0 1 1 * Local","since":"2020-06-01T00:00:00Z","alerts":0}`
	start, end := strings.Index(string(content), `[{`), strings.LastIndex(string(content), `}]`)
	if err := os.WriteFile(stored, []byte(string(content)[:start+1]+past+string(content)[end+1:]), 0o600); err != nil {
		t.Fatal(err)
	}
	count := func() (n int) {
		for _, c := range server.all() {
			if isDigest(c) {
				n++
			}
		}
		return n
	}
	before := count()
	startStored(t, r, withHistory, withConfig)
	waitFor(t, "digest", func() bool { l := r.digests(); return l[0].Last != nil && l[0].Last.State == "sent" })
	r.stop()
	startStored(t, r, withHistory, withConfig)
	if got := count(); got != before+1 {
		t.Errorf("%d digests are sent, want 1", got-before)
	}
	if l := r.digests(); l[0].Last == nil || l[0].Last.State != "sent" {
		t.Errorf("after a restart: %+v", l)
	}
	if !r.metric(`bealerted_digest_last_run_successful{digest="soon"} 1`) {
		t.Error("no metric of the success")
	}

	// A reload changes the digests, or refuses all of the configuration.
	r.write("b.yml", "digests: [{name: next, schedule: '0 0 1 1 *', receiver: absent, period: 1h}]\n")
	if status, body := r.request("POST", "/-/reload"); status != 500 || !strings.Contains(body, `unknown receiver "absent"`) {
		t.Errorf("reload: status %d: %s", status, body)
	}
	r.write("b.yml", "digests: [{name: next, schedule: '0 0 1 1 *', receiver: ops, period: 1h}]\n")
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Errorf("reload: status %d: %s", status, body)
	}
	if l := r.digests(); len(l) != 1 || l[0].Name != "next" || l[0].Last != nil {
		t.Errorf("after a reload: %+v", l)
	}

	// Without the feature, a digest that is due is not sent.
	before = count()
	r.write("b.yml", "features: {digests: false}\ndigests: [{name: next, schedule: '* * * * *', receiver: ops, period: 1h}]\n")
	if status, body := r.request("POST", "/-/reload"); status != 200 {
		t.Errorf("reload: status %d: %s", status, body)
	}
	if _, body := r.request("GET", "/metrics"); strings.Contains(body, "bealerted_digest_") || count() != before {
		t.Error("the digests are not disabled")
	}
}

// Each instance has its own history: one without alerts does not cancel the digest.
func TestDigestIncompleteHistory(t *testing.T) {
	for first, name := range []string{"empty first", "empty last"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newDigestTest(t)
				full := openHistory(t, "")
				full.add("A", time.Hour, 2*time.Hour)
				list := make([]*digest.Runner, 2)
				for i := range list {
					list[i] = r.runner(func(o *digest.Options) {
						if i != first {
							o.History = full
						}
						o.Turn = func(context.Context) error { time.Sleep(time.Duration(i) * 15 * time.Second); return nil }
						o.Changed = func() { runs, _ := list[i].Since(0); list[1-i].Merge(runs) }
					})
					list[i].Update(r.target("digests: [{name: daily, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 24h, send_empty: false}]"))
					defer runInBackground(list[i].Run)()
				}
				time.Sleep(9 * time.Hour)
				r.want("01T08:00 ops webhook[0]: daily: 1 alert", "01T08:00 ops webhook[1]: daily: 1 alert")
				for i, runner := range list {
					if run := runner.Status()[0].Run; run.Skipped || run.Alerts != 1 || !run.Finished || run.Failed() || len(run.Channels) != 2 {
						t.Errorf("instance %d: %+v", i, run)
					}
				}
			})
		})
	}
}

func TestDigestLastLeapDay(t *testing.T) {
	s, err := digest.ParseSchedule("0 0 29 2 *", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	// The year 2100 is not a leap year.
	want := time.Date(2096, time.February, 29, 0, 0, 0, 0, time.UTC)
	until := time.Date(2103, time.March, 1, 0, 0, 0, 0, time.UTC)
	if got := s.Last(want.Add(-time.Minute), until); !got.Equal(want) {
		t.Errorf("last leap day = %s, want %s", got, want)
	}
	if got := s.Last(want, until); !got.IsZero() {
		t.Errorf("unexpected leap day after %s: %s", want, got)
	}
}

func TestDigestGroupOrder(t *testing.T) {
	r := newDigestTest(t)
	now := time.Now()
	for _, label := range []model.LabelName{"team", "zone", "host"} {
		r.history.Add([]*alert.Alert{alert.New(model.Alert{Labels: model.LabelSet{"alertname": "Down", label: "x"}, StartsAt: now.Add(-time.Minute), EndsAt: now.Add(time.Hour)}, now, false)})
	}
	runner := r.runner()
	runner.Update(r.target("digests: [{name: d, schedule: '@daily', receiver: ops, period: 24h, group_by: [host, team, zone]}]"))
	for range 10 {
		m, err := runner.Preview(t.Context(), "d")
		if err != nil {
			t.Fatal(err)
		}
		groups := m.Data.Groups
		if len(groups) != 3 || groups[0].Labels["zone"] != "x" || groups[1].Labels["team"] != "x" || groups[2].Labels["host"] != "x" {
			t.Fatalf("groups with the same name and count: %+v", groups)
		}
	}
}

type digestHistoryPage struct{ page history.Page }

func (p digestHistoryPage) List(context.Context, history.Query) (history.Page, error) {
	return p.page, nil
}

func BenchmarkDigestPreview(b *testing.B) {
	benchmarkDigestPreview(b, false)
}

func BenchmarkDigestPreviewOldestFirst(b *testing.B) {
	benchmarkDigestPreview(b, true)
}

func benchmarkDigestPreview(b *testing.B, oldestFirst bool) {
	c, err := config.Parse("c.yml", []byte(digestRouting+"digests: [{name: d, schedule: '@daily', receiver: ops, period: 24h, group_by: [team]}]"))
	if err != nil {
		b.Fatal(err)
	}
	routing, err := alertmanager.Merge(c.Sections, "")
	if err != nil {
		b.Fatal(err)
	}
	var data digestHistoryPage
	now := time.Now()
	for i := range 10000 {
		data.page.Alerts = append(data.page.Alerts, history.Alert{
			StartsAt:    now.Add(-time.Duration(i) * time.Second),
			Labels:      model.LabelSet{"team": model.LabelValue(strconv.Itoa(i % 20)), "instance": model.LabelValue(strconv.Itoa(i))},
			Annotations: model.LabelSet{"summary": "no data"},
		})
	}
	if oldestFirst {
		slices.Reverse(data.page.Alerts)
	}
	runner := digest.NewRunner(digest.Options{History: data, Changed: func() {}, Log: slog.New(slog.DiscardHandler)})
	runner.Update(digest.Target{Digests: c.Digests, Routing: routing, ExternalURL: &url.URL{Scheme: "http", Host: "ba"}})
	for b.Loop() {
		m, err := runner.Preview(b.Context(), "d")
		if err != nil || m.Data.Total != 10000 || m.Data.Firing != 10000 || len(m.Data.Alerts) != 1000 || len(m.Data.Groups) != 20 || m.Data.Alerts[999].Labels["instance"] != "999" {
			b.Fatal("unexpected preview", err)
		}
	}
}

func TestDigestLateNewerAlert(t *testing.T) {
	r := newDigestTest(t)
	at := time.Now().Add(-time.Hour)
	var data digestHistoryPage
	for i := range 2001 {
		data.page.Alerts = append(data.page.Alerts, history.Alert{StartsAt: at, Labels: model.LabelSet{"instance": model.LabelValue(strconv.Itoa(i))}})
	}
	recent := history.Alert{
		StartsAt: at.Add(time.Minute), EndsAt: at.Add(2 * time.Minute),
		Labels: model.LabelSet{"instance": "recent"}, Annotations: model.LabelSet{"summary": "new"},
		Receivers: []string{"ops"},
	}
	data.page.Alerts = append(data.page.Alerts, recent)
	runner := r.runner(func(o *digest.Options) { o.History = data })
	runner.Update(r.target("digests: [{name: d, schedule: '@daily', receiver: ops, period: 24h}]"))
	m, err := runner.Preview(t.Context(), "d")
	if err != nil {
		t.Fatal(err)
	}
	d := m.Data
	if d.Total != 2002 || d.Firing != 2001 || len(d.Groups) != 1 || d.Groups[0].Count != 2002 || d.Groups[0].Firing != 2001 {
		t.Fatalf("total %d firing %d groups %v", d.Total, d.Firing, d.Groups)
	}
	if len(d.Alerts) != 1000 || d.Alerts[0].Labels["instance"] != "recent" || d.Alerts[999].Labels["instance"] != "998" {
		t.Fatal("lost newer alert or changed the order of tied alerts")
	}
	first := d.Alerts[0]
	if first.Status != "resolved" || !first.EndsAt.Equal(recent.EndsAt) || first.Annotations["summary"] != "new" || !slices.Equal(first.Receivers, recent.Receivers) {
		t.Fatalf("newest alert: %+v", first)
	}
	first.Annotations["summary"], first.Receivers[0] = "changed", "other"
	if recent.Annotations["summary"] != "new" || recent.Receivers[0] != "ops" {
		t.Error("the preview shares annotations or receivers with the history")
	}
}
