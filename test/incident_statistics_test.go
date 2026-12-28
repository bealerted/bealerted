package test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3/driver"

	"github.com/bealerted/bealerted/internal/incident"
)

func (b *board) statistics(query string) (s incident.Statistics) {
	b.t.Helper()
	response, body := b.ask("GET", "/api/ba-incident/v1/statistics"+query)
	if err := json.Unmarshal([]byte(body), &s); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("status %d, %v: %s", response.StatusCode, err, body)
	}
	return s
}

func describeCounts(c *incident.Counts) string {
	if c == nil {
		return "nothing"
	}
	text := fmt.Sprint(c.Incidents)
	for _, m := range []incident.Measure{c.Duration, c.Identified} {
		text += fmt.Sprintf(" (%d, %v, %v)", m.Count, m.Median, m.Longest)
	}
	return text
}

func describeParts(s incident.Statistics) string {
	text := s.Step
	for _, p := range s.Parts {
		if p.Incidents > 0 {
			text += fmt.Sprintf(" %s:%d", p.From, p.Incidents)
		}
	}
	return text
}

func TestIncidentStatistics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	testIncidentStatistics(t, `{path: "`+path+`"}`, func(statement string) {
		db, err := driver.Open("file:" + path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.ExecContext(t.Context(), statement); err != nil {
			t.Fatal(err)
		}
	})
}

// The incidents are created now, then moved to 2001: nothing else is there.
func testIncidentStatistics(t *testing.T, database string, change func(statement string)) {
	const at = "2026-01-01T10:00:00Z"
	server := newFakeServer(t, "["+fakeGroup("ops",
		fakeAlert(`{"job":"statistics","alertname":"Disk","host":"1"}`, at, free), fakeAlert(`{"job":"statistics","alertname":"Disk","host":"2"}`, at, free), fakeAlert(`{"job":"statistics","alertname":"disk"}`, at, free),
		fakeAlert(`{"job":"statistics","alertname":"Éa"}`, at, free), fakeAlert(`{"job":"statistics","alertname":"Slow"}`, at, free),
	)+"]")
	configuration := `servers: [{name: a, url: "` + server.URL + `/prefix"}]` + "\ndatabase: " + database + "\n"
	day := func(text string) time.Time {
		one, err := time.Parse("2006-01-02 15:04", text)
		if err != nil {
			t.Fatal(err)
		}
		return one
	}
	type one struct {
		level, opened        string
		identified, resolved time.Duration // From its opening. Zero if it is not.
		alerts               []string
	}
	all := []one{
		{"high", "2001-02-20 08:00", 0, time.Hour, []string{"Slow"}},                              // The period before March.
		{"critical", "2001-03-01 00:00", 10 * time.Minute, time.Hour, []string{"Disk1", "Disk2"}}, // At its first moment.
		{"critical", "2001-03-05 10:00", 30 * time.Minute, 4 * time.Hour, []string{"Disk1", "disk"}},
		{"low", "2001-03-05 11:00", 0, 90 * time.Second, []string{"Éa"}},
		{"", "2001-03-24 23:30", 0, 0, []string{"Disk2"}}, // Still open. This is the 25th in Paris.
		{"low", "2001-03-31 23:59", 0, 100 * time.Hour, nil},
		{"critical", "2001-04-01 00:00", 0, time.Hour, []string{"Slow"}}, // After March.
	}
	var ids []int64
	t.Run("create", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		waitFor(t, "the alerts", func() bool { return len(b.incidentAlerts().Alerts) == 5 })
		keys := map[string]string{}
		for _, a := range b.incidentAlerts().Alerts {
			keys[a.Labels["alertname"]+a.Labels["host"]] = a.ID
		}
		for n, i := range all {
			var alerts []string
			for _, name := range i.alerts {
				alerts = append(alerts, keys[name])
			}
			made := b.must("POST", "incidents", incident.Change{Title: fmt.Sprintf("number %d", n), Level: i.level, Alerts: alerts})
			ids = append(ids, made.ID)
			path := fmt.Sprintf("incidents/%d/messages", made.ID)
			if i.identified > 0 {
				b.must("POST", path, incident.Change{Status: "identified"})
				b.must("POST", path, incident.Change{Status: "investigating"})
				b.must("POST", path, incident.Change{Status: "identified"}) // Only the first time counts.
			}
			if i.resolved > 0 {
				b.must("POST", path, incident.Change{Status: "resolved"})
			}
		}
		// The last one was over when someone wrote it.
		ids = append(ids, b.must("POST", "incidents", incident.Change{Title: "written later", Status: "resolved"}).ID)
	})
	for n, i := range append(all, one{opened: "2001-03-10 10:00", resolved: 1}) {
		opened, resolved := day(i.opened).UnixMilli(), int64(0)
		if i.resolved > 0 {
			resolved = opened + i.resolved.Milliseconds()
		}
		change(fmt.Sprintf("UPDATE incidents SET created_at = %d, resolved_at = %d WHERE id = %d", opened, resolved, ids[n]))
		change(fmt.Sprintf("UPDATE entries SET at = %d + (at - (SELECT first FROM (SELECT MIN(at) AS first FROM entries WHERE incident_id = %d AND status = 'identified') AS e)) WHERE incident_id = %d AND status = 'identified'",
			opened+i.identified.Milliseconds(), ids[n], ids[n]))
	}
	t.Run("read", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		s := b.statistics("?from=2001-03-01&to=2001-03-31")
		// 90 s, 1 h, 4 h and 100 h: the median is between the two in the middle.
		if got := describeCounts(&s.Counts); got != "6 (4, 9000, 360000) (2, 1200, 1800)" || s.Open != 1 || s.Days != 31 || s.Zone != "UTC" {
			t.Errorf("March: %s, %d open, %d days, %s", got, s.Open, s.Days, s.Zone)
		}
		if s.Previous != nil {
			t.Errorf("before the first incident: %+v", s.Previous)
		}
		if got := describeParts(s); got != "day 2001-03-01:1 2001-03-05:2 2001-03-10:1 2001-03-24:1 2001-03-31:1" || len(s.Parts) != 31 {
			t.Errorf("parts: %s", got)
		}
		var levels []string
		for _, l := range s.Levels {
			levels = append(levels, l.Level+" "+describeCounts(&l.Counts))
		}
		if got := strings.Join(levels, ", "); got != "critical 2 (2, 9000, 14400) (2, 1200, 1800), high 0 (0, 0, 0) (0, 0, 0), medium 0 (0, 0, 0) (0, 0, 0), low 2 (2, 180045, 360000) (0, 0, 0),  2 (0, 0, 0) (0, 0, 0)" {
			t.Errorf("levels: %s", got)
		}
		// Two names that only differ by a capital are two alerts.
		want := []incident.Recurring{{Name: "Disk", Incidents: 3, Alerts: 4, Last: []int64{ids[4], ids[2], ids[1]}}, {Name: "disk", Incidents: 1, Alerts: 1, Last: []int64{ids[2]}}, {Name: "Éa", Incidents: 1, Alerts: 1, Last: []int64{ids[3]}}}
		if !equalJSON(t, s.Alerts, want) || s.AlertNames != 3 {
			t.Errorf("alerts: %+v", s.Alerts)
		}
		if l := s.Longest; len(l) != 4 || l[0].ID != ids[5] || l[0].Title != "number 5" || l[0].Duration != 360000 || l[3].Duration != 90 {
			t.Errorf("longest: %+v", l)
		}
		_, body := b.ask("GET", "/api/ba-incident/v1/statistics?from=2001-03-01&to=2001-03-31")
		if strings.Contains(body, "alex") {
			t.Errorf("a person is there: %s", body)
		}
		for query, want := range map[string]string{
			// The clocks change on the 25th in Paris.
			"?from=2001-03-25&to=2001-03-25&zone=Europe/Paris": "1 (0, 0, 0) (0, 0, 0), before 0 (0, 0, 0) (0, 0, 0), day 2001-03-25:1",
			"?from=2001-04-01&to=2001-04-01&zone=Europe/Paris": "2 (2, 181800, 360000) (0, 0, 0), before 0 (0, 0, 0) (0, 0, 0), day 2001-04-01:2",
			"?from=2001-03-03&to=2001-03-09":                   "2 (2, 7245, 14400) (1, 1800, 1800), before 1 (1, 3600, 3600) (1, 600, 600), day 2001-03-05:2",
			// The weeks start on a Monday, but the first one with the period.
			"?from=2001-03-01&to=2001-04-15": "7 (5, 3600, 360000) (2, 1200, 1800), before nothing, week 2001-03-01:1 2001-03-05:3 2001-03-19:1 2001-03-26:2",
			"?from=2001-01-15&to=2001-12-31": "8 (6, 3600, 360000) (2, 1200, 1800), before nothing, month 2001-02-01:1 2001-03-01:6 2001-04-01:1",
			"?from=2001-06-01&to=2001-06-30": "0 (0, 0, 0) (0, 0, 0), before 0 (0, 0, 0) (0, 0, 0), day",
		} {
			s := b.statistics(query)
			if got := describeCounts(&s.Counts) + ", before " + describeCounts(s.Previous) + ", " + describeParts(s); got != want {
				t.Errorf("%s:\n%s, want\n%s", query, got, want)
			}
		}
		if s := b.statistics("?from=2001-01-15&to=2001-12-31"); s.Parts[0].From != "2001-01-15" || len(s.Parts) != 12 {
			t.Errorf("months: %+v", s.Parts)
		}
		if s := b.statistics("?from=2001-06-01&to=2001-06-30"); s.Alerts == nil || s.Longest == nil || len(s.Levels) != 5 {
			t.Errorf("empty: %+v", s)
		}
		if s := b.statistics(""); s.Days != 30 || s.To != time.Now().UTC().Format("2006-01-02") || s.Previous == nil {
			t.Errorf("by default: %+v", s)
		}
		for query, want := range map[string]string{
			"?from=2001-03-02&to=2001-03-01": "from must not be after to", "?from=1": "invalid from", "?to=2001-02-30": "invalid to",
			"?zone=Nowhere": "invalid zone", "?zone=Local": "invalid zone", "?zone=../../etc/passwd": "invalid zone", "?from=2001-01-01&to=2011-02-01": "the period must have 3660 days at most",
		} {
			if response, body := b.ask("GET", "/api/ba-incident/v1/statistics"+query); response.StatusCode != 400 || !strings.Contains(body, want) {
				t.Errorf("%s: status %d, %s", query, response.StatusCode, body)
			}
		}
	})
}

// The day is not over: the period before is not longer than what has passed.
// Some days have no midnight, and others have two of them.
func TestIncidentStatisticsMidnight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	configuration := `servers: [{name: a, url: "` + newFakeServer(t, "[]").URL + `/prefix"}]` + "\ndatabase: {path: \"" + path + "\"}\n"
	opened := []string{
		"2026-09-06T03:59:59Z", "2026-09-06T04:00:00Z", "2026-09-07T02:30:00Z", "2026-09-08T15:00:00Z", // In Chile: the 5th, the 6th twice, the 8th.
		"2026-11-01T04:30:00Z", "2026-11-01T05:30:00Z", // In Cuba, 0:30 twice.
		"2026-04-23T22:00:00Z", // In Egypt, the first moment of the 24th, 1:00.
	}
	t.Run("create", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		for range opened {
			b.must("POST", "incidents", incident.Change{Title: "a"})
		}
	})
	db, err := driver.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	for i, text := range opened {
		at, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), "UPDATE incidents SET created_at = ? WHERE id = ?", at.UnixMilli(), i+1); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Run("read", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		for query, want := range map[string]string{
			"?from=2026-09-01&to=2026-09-10&zone=America/Santiago": "2026-09-01 2026-09-10 10 day 2026-09-05:1 2026-09-06:2 2026-09-08:1",
			"?from=2026-09-06&to=2026-09-06&zone=America/Santiago": "2026-09-06 2026-09-06 1 day 2026-09-06:2",
			"?from=2026-09-05&to=2026-09-05&zone=America/Santiago": "2026-09-05 2026-09-05 1 day 2026-09-05:1",
			"?from=2026-10-31&to=2026-11-02&zone=America/Havana":   "2026-10-31 2026-11-02 3 day 2026-11-01:2",
			"?from=2026-04-23&to=2026-04-26&zone=Africa/Cairo":     "2026-04-23 2026-04-26 4 day 2026-04-24:1",
		} {
			s := b.statistics(query)
			if got := fmt.Sprint(s.From, " ", s.To, " ", len(s.Parts), " ", describeParts(s)); got != want {
				t.Errorf("%s:\n%s, want\n%s", query, got, want)
			}
		}
	})
}

func TestIncidentStatisticsToday(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	configuration := `servers: [{name: a, url: "` + newFakeServer(t, "[]").URL + `/prefix"}]` + "\ndatabase: {path: \"" + path + "\"}\n"
	t.Run("create", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		for range 4 {
			b.must("POST", "incidents", incident.Change{Title: "a"})
		}
	})
	db, err := driver.Open("file:" + path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if now.Add(3*time.Minute).Day() != now.Day() {
		t.Skip("the day ends now")
	}
	for id, at := range map[int]time.Time{1: now.AddDate(0, 0, -50), 2: now.AddDate(0, 0, -30).Add(-time.Minute), 3: now.AddDate(0, 0, -21).Add(time.Minute)} {
		if _, err := db.ExecContext(t.Context(), "UPDATE incidents SET created_at = ? WHERE id = ?", at.UnixMilli(), id); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Run("read", func(t *testing.T) {
		b := startProgram(t, incident.Run, configuration)
		if s := b.statistics(""); s.Incidents != 2 || s.Previous != nil {
			t.Errorf("30 days: %d, %+v", s.Incidents, s.Previous)
		}
		from := now.AddDate(0, 0, -20).Format("2006-01-02")
		if s := b.statistics("?from=" + from); s.Incidents != 1 || s.Previous == nil || s.Previous.Incidents != 1 { // The third one is too late for the period before.
			t.Errorf("21 days: %d, %+v", s.Incidents, s.Previous)
		}
	})
}
