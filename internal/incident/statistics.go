package incident

import (
	"cmp"
	"context"
	"database/sql"
	"net/http"
	"slices"
	"time"

	"github.com/bealerted/bealerted/internal/watch"
)

const (
	dayFormat = "2006-01-02"
	// statisticsDays is the period without a choice, and maxStatisticsDays the longest one.
	statisticsDays    = 30
	maxStatisticsDays = 3660
	// maxStatisticsAlerts, maxLongest and maxLast limit the lists.
	maxStatisticsAlerts = 20
	maxLongest          = 5
	maxLast             = 5
)

// Statistics are about the incidents that were opened during a period. They tell nothing about people: neither who
// opened an incident, nor who solved it.
type Statistics struct {
	// From and To are the first and the last day, in the time zone.
	From string `json:"from"`
	To   string `json:"to"`
	Zone string `json:"zone"`
	Days int    `json:"days"`
	Counts
	// Open counts the incidents that are not resolved yet.
	Open int `json:"open"`
	// Previous is the same time just before, or null if ba-incident had no incident yet at its start.
	Previous *Counts `json:"previous"`
	// Step is day, week or month: how long each part of Parts is. A week starts on Monday.
	Step  string `json:"step"`
	Parts []Part `json:"parts"`
	// Levels has all the levels, the most serious first, then the incidents without a level.
	Levels []LevelCounts `json:"levels"`
	// Alerts are in the most incidents, and AlertNames is how many names there are.
	Alerts     []Recurring `json:"alerts"`
	AlertNames int         `json:"alertNames"`
	// Longest are the resolved incidents that lasted the longest.
	Longest []Long `json:"longest"`
}

// Counts summarizes incidents.
type Counts struct {
	Incidents int `json:"incidents"`
	// Duration is from the opening to the end, and Identified from the opening until the cause is known.
	Duration   Measure `json:"duration"`
	Identified Measure `json:"identified"`
}

// Measure summarizes durations, in seconds. Half of them are shorter than the median, which a very long one does not
// change.
type Measure struct {
	// Count is how many incidents have this duration. The others are not over, or were written once all was done.
	Count   int     `json:"count"`
	Median  float64 `json:"median"`
	Longest float64 `json:"longest"`
}

// Part is a day, a week or a month. From is its first day in the period.
type Part struct {
	From      string `json:"from"`
	Incidents int    `json:"incidents"`
}

// LevelCounts is for the incidents of a level.
type LevelCounts struct {
	Level string `json:"level"`
	Counts
}

// Recurring is a name of alert.
type Recurring struct {
	Name string `json:"name"`
	// Incidents is how many incidents have it, and Alerts how many alerts they have with this name.
	Incidents int `json:"incidents"`
	Alerts    int `json:"alerts"`
	// Last are the numbers of the last incidents, the newest first.
	Last []int64 `json:"last"`
}

// Long is an incident with its duration in seconds.
type Long struct {
	ID       int64   `json:"id"`
	Title    string  `json:"title"`
	Level    string  `json:"level"`
	Duration float64 `json:"duration"`
}

// period is what a request asks for.
type period struct {
	// first and last are days, without a time zone: some days have no midnight. See start.
	first, last time.Time
	days        int
	location    *time.Location
}

// start returns the first moment of a day in the time zone of the period.
func (p period) start(day time.Time) time.Time {
	at := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, p.location)
	if at.Day() != day.Day() { // In Chile, the day of the summer time starts at 1:00, and Go gives 23:00.
		_, at = at.ZoneBounds()
		return at
	}
	// In Cuba, the winter time starts at 1:00, which is midnight again: the first one counts.
	if changed, _ := at.ZoneBounds(); !changed.IsZero() {
		if before := changed.Add(-time.Second); before.Day() == at.Day() && at.Sub(before) < 24*time.Hour {
			_, offset := before.Zone()
			return time.Unix(day.Unix()-int64(offset), 0).In(p.location)
		}
	}
	return at
}

// parsePeriod reads the days from and to, both included, in a time zone.
func parsePeriod(from, to, zone string, now time.Time) (p period, err error) {
	location, err := time.LoadLocation(cmp.Or(zone, "UTC"))
	if err != nil || zone == "Local" {
		return p, invalid("invalid zone, want a name such as Europe/Paris")
	}
	p.location = location
	now = now.In(location)
	p.last = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if to != "" {
		if p.last, err = time.Parse(dayFormat, to); err != nil {
			return p, invalid("invalid to, want a day such as 2027-01-31")
		}
	}
	p.first = p.last.AddDate(0, 0, 1-statisticsDays)
	if from != "" {
		if p.first, err = time.Parse(dayFormat, from); err != nil {
			return p, invalid("invalid from, want a day such as 2027-01-01")
		}
	}
	p.days = int(p.last.Sub(p.first)/(24*time.Hour)) + 1 // In UTC, all the days last 24 hours.
	switch {
	case p.days < 1:
		return p, invalid("from must not be after to")
	case p.days > maxStatisticsDays:
		return p, invalid("the period must have %d days at most", maxStatisticsDays)
	}
	return p, nil
}

// parts cuts the period, so that a graph has neither too many nor too few of them. It returns their first days.
func (p period) parts() (step string, days []time.Time) {
	at := p.first
	next := func(t time.Time) time.Time { return t.AddDate(0, 0, 1) }
	step = "day"
	switch {
	case p.days > 184:
		step = "month"
		at = at.AddDate(0, 0, 1-at.Day())
		next = func(t time.Time) time.Time { return t.AddDate(0, 1, 0) }
	case p.days > 31:
		step = "week"
		at = at.AddDate(0, 0, -(int(at.Weekday())+6)%7)
		next = func(t time.Time) time.Time { return t.AddDate(0, 0, 7) }
	}
	for ; !at.After(p.last); at = next(at) {
		days = append(days, at)
	}
	days[0] = p.first
	return step, days
}

// counted is an incident for the statistics. Its durations are in milliseconds, or 0 if they are not known.
type counted struct {
	Long
	createdAt            int64
	open                 bool
	duration, identified int64
}

// statistics counts here, and not in the database: the databases do not sort, compare and divide in the same way.
func (s *store) statistics(ctx context.Context, p period, now time.Time) (*Statistics, error) {
	start, end, reached := p.start(p.first), p.start(p.last.AddDate(0, 0, 1)), p.start(p.first)
	if now.Before(end) && now.After(start) { // The day is not over: the period before is as long as what has passed.
		reached = now.In(p.location).AddDate(0, 0, -p.days)
	}
	first, before, beforeEnd := start.UnixMilli(), p.start(p.first.AddDate(0, 0, -p.days)).UnixMilli(), reached.UnixMilli()
	var all, old []*counted
	byID := map[int64]*counted{}
	names := map[string]*Recurring{}
	var oldest sql.NullInt64
	// Everything is read at the same time, so that the numbers agree with each other.
	err := s.db.transaction(ctx, func(q querier) error {
		if err := q.QueryRowContext(ctx, "SELECT MIN(created_at) FROM incidents").Scan(&oldest); err != nil {
			return err
		}
		if err := s.each(ctx, q, func(scan func(...any) error) error {
			var resolvedAt int64
			var status string
			one := &counted{}
			if err := scan(&one.ID, &one.Title, &one.Level, &status, &one.createdAt, &resolvedAt); err != nil {
				return err
			}
			if one.open = status != resolved; !one.open {
				one.duration = max(resolvedAt-one.createdAt, 0)
			}
			switch {
			case one.createdAt >= first:
				all = append(all, one)
			case one.createdAt < beforeEnd:
				old = append(old, one)
			}
			byID[one.ID] = one
			return nil
		}, "SELECT id, title, level, status, created_at, resolved_at FROM incidents WHERE created_at >= ? AND created_at < ? ORDER BY id", before, end.UnixMilli()); err != nil {
			return err
		}
		if err := s.each(ctx, q, func(scan func(...any) error) error {
			var id, at int64
			if err := scan(&id, &at); err != nil {
				return err
			}
			if one := byID[id]; one != nil {
				one.identified = max(at-one.createdAt, 0)
			}
			return nil
		}, "SELECT e.incident_id, MIN(e.at) FROM entries e JOIN incidents i ON i.id = e.incident_id WHERE e.status = ? AND i.created_at >= ? AND i.created_at < ? GROUP BY e.incident_id",
			identified, before, end.UnixMilli()); err != nil {
			return err
		}
		return s.each(ctx, q, func(scan func(...any) error) error {
			var id int64
			var name string
			if err := scan(&id, &name); err != nil {
				return err
			}
			one := names[name]
			if one == nil {
				one = &Recurring{Name: name}
				names[name] = one
			}
			one.Alerts++
			if len(one.Last) == 0 || one.Last[0] != id { // The alerts of an incident follow each other.
				one.Incidents++
				one.Last = append([]int64{id}, one.Last[:min(len(one.Last), maxLast-1)]...)
			}
			return nil
		}, "SELECT a.incident_id, a.name FROM alerts a JOIN incidents i ON i.id = a.incident_id WHERE i.created_at >= ? AND i.created_at < ? ORDER BY a.incident_id", first, end.UnixMilli())
	})
	if err != nil {
		return nil, err
	}
	stats := &Statistics{
		From: p.first.Format(dayFormat), To: p.last.Format(dayFormat), Zone: p.location.String(), Days: p.days,
		Counts: summarize(all), Parts: []Part{}, Alerts: []Recurring{}, AlertNames: len(names), Longest: []Long{},
	}
	if oldest.Valid && oldest.Int64 <= before {
		previous := summarize(old)
		stats.Previous = &previous
	}
	step, days := p.parts()
	stats.Step = step
	var starts []int64
	for _, day := range days {
		starts = append(starts, p.start(day).UnixMilli())
		stats.Parts = append(stats.Parts, Part{From: day.Format(dayFormat)})
	}
	byLevel := map[string][]*counted{}
	for _, one := range all {
		if one.open {
			stats.Open++
		}
		byLevel[one.Level] = append(byLevel[one.Level], one)
		// The part that starts after it, less one.
		next, _ := slices.BinarySearch(starts, one.createdAt+1)
		stats.Parts[next-1].Incidents++
	}
	for _, level := range append(slices.Clone(watch.Levels), "") {
		stats.Levels = append(stats.Levels, LevelCounts{level, summarize(byLevel[level])})
	}
	for _, one := range names {
		stats.Alerts = append(stats.Alerts, *one)
	}
	slices.SortFunc(stats.Alerts, func(a, b Recurring) int {
		return cmp.Or(cmp.Compare(b.Incidents, a.Incidents), cmp.Compare(b.Alerts, a.Alerts), cmp.Compare(a.Name, b.Name))
	})
	stats.Alerts = stats.Alerts[:min(len(stats.Alerts), maxStatisticsAlerts)]
	slices.SortStableFunc(all, func(a, b *counted) int { return cmp.Compare(b.duration, a.duration) })
	for _, one := range all[:min(len(all), maxLongest)] {
		if one.duration > 0 {
			one.Duration = seconds(one.duration)
			stats.Longest = append(stats.Longest, one.Long)
		}
	}
	return stats, nil
}

func summarize(all []*counted) Counts {
	var durations, causes []int64
	for _, one := range all {
		// One that is resolved, or whose cause is known, at the moment when it is opened was written later.
		if one.duration > 0 {
			durations = append(durations, one.duration)
		}
		if one.identified > 0 {
			causes = append(causes, one.identified)
		}
	}
	return Counts{Incidents: len(all), Duration: measure(durations), Identified: measure(causes)}
}

func measure(ms []int64) Measure {
	n := len(ms)
	if n == 0 {
		return Measure{}
	}
	slices.Sort(ms)
	return Measure{Count: n, Median: seconds(ms[(n-1)/2]+ms[n/2]) / 2, Longest: seconds(ms[n-1])}
}

func seconds(ms int64) float64 { return float64(ms) / 1000 }

func (s *service) statistics(ctx context.Context, r *http.Request) (any, error) {
	query, now := r.URL.Query(), time.Now()
	p, err := parsePeriod(query.Get("from"), query.Get("to"), query.Get("zone"), now)
	if err != nil {
		return nil, err
	}
	return s.store.statistics(ctx, p, now)
}
