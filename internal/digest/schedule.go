package digest

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Schedule is a cron expression: minute, hour, day of the month, month, day of the week.
type Schedule struct {
	text     string
	location *time.Location
	// Each field has the values that match, sorted.
	minutes, hours, days, months, weekdays []int
	// eitherDay tells that one of the days is enough, as cron does if both are given.
	eitherDay bool
}

var shortcuts = map[string]string{
	"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@weekly": "0 0 * * 0",
	"@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *",
}

var (
	monthNames   = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
	weekdayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
)

// ParseSchedule reads an expression, whose times are those of a location.
func ParseSchedule(text string, location *time.Location) (Schedule, error) {
	s := Schedule{text: text, location: location}
	expression := strings.TrimSpace(text)
	if long, ok := shortcuts[strings.ToLower(expression)]; ok {
		expression = long
	}
	fields := strings.Fields(expression)
	if len(fields) != 5 {
		return s, errors.New(`want 5 fields, such as "0 8 * * 1-5": minute, hour, day of the month, month, day of the week`)
	}
	for i, f := range []struct {
		target   *[]int
		what     string
		min, max int
		names    []string
	}{
		{&s.minutes, "minute", 0, 59, nil}, {&s.hours, "hour", 0, 23, nil}, {&s.days, "day of the month", 1, 31, nil},
		{&s.months, "month", 1, 12, monthNames}, {&s.weekdays, "day of the week", 0, 7, weekdayNames},
	} {
		values, err := parseField(fields[i], f.min, f.max, f.names)
		if err != nil {
			return s, fmt.Errorf("%s: %w", f.what, err)
		}
		*f.target = values
	}
	if slices.Contains(s.weekdays, 7) { // Normalize both spellings of Sunday to 0.
		s.weekdays = s.weekdays[:len(s.weekdays)-1]
		if !slices.Contains(s.weekdays, 0) {
			s.weekdays = append([]int{0}, s.weekdays...)
		}
	}
	s.eitherDay = !strings.HasPrefix(fields[2], "*") && !strings.HasPrefix(fields[4], "*")
	if s.Next(time.Now()).IsZero() {
		return s, errors.New("this date never happens")
	}
	return s, nil
}

func parseField(text string, first, last int, names []string) ([]int, error) {
	number := func(text string) (int, error) {
		if i := slices.Index(names, strings.ToLower(text)); i >= 0 {
			return first + i, nil
		}
		n, err := strconv.ParseUint(text, 10, 16)
		if err != nil || int(n) < first || int(n) > last {
			return 0, fmt.Errorf("invalid value %q, want %d to %d", text, first, last)
		}
		return int(n), nil
	}
	found := map[int]bool{}
	for part := range strings.SplitSeq(text, ",") {
		interval, stepText, hasStep := strings.Cut(part, "/")
		from, to, step := first, last, 1
		var err error
		if interval != "*" {
			start, end, isInterval := strings.Cut(interval, "-")
			if from, err = number(start); err != nil {
				return nil, err
			}
			switch {
			case isInterval:
				if to, err = number(end); err != nil {
					return nil, err
				}
				if to < from {
					return nil, fmt.Errorf("invalid interval %q: its end is before its start", interval)
				}
			case !hasStep:
				to = from
			}
		}
		if hasStep {
			if step, err = strconv.Atoi(stepText); err != nil || step < 1 {
				return nil, fmt.Errorf("invalid step in %q", part)
			}
		}
		for n := from; n <= to; n += step {
			found[n] = true
		}
	}
	var values []int
	for n := first; n <= last; n++ {
		if found[n] {
			values = append(values, n)
		}
	}
	return values, nil
}

func (s Schedule) String() string { return s.text }

// SameFields compares the parsed cron fields and the rule for combining the two
// day fields. The caller compares time zones separately.
func (s Schedule) SameFields(other Schedule) bool {
	return s.eitherDay == other.eitherDay && slices.Equal(s.minutes, other.minutes) &&
		slices.Equal(s.hours, other.hours) && slices.Equal(s.days, other.days) &&
		slices.Equal(s.months, other.months) && slices.Equal(s.weekdays, other.weekdays)
}

// Location returns the time zone of the schedule.
func (s Schedule) Location() *time.Location { return s.location }

// maxDays is how far a date is looked for: a 29 February may be 8 years away, and then fall
// on the day of the week that is asked.
const maxDays = 41 * 366

// Next returns the first time after another one. It is zero if there is none.
//
// When the clocks change, a time that does not exist is moved by the size of the gap, and one that exists
// twice is only used once. If the schedule has all the hours, it follows the real time.
func (s Schedule) Next(after time.Time) time.Time {
	after = after.In(s.location)
	year, month, day := after.Date()
	for i := range maxDays {
		// Noon always exists, and is on this day.
		date := time.Date(year, month, day+i, 12, 0, 0, 0, s.location)
		if !s.matchesDay(date) {
			continue
		}
		if len(s.hours) == 24 {
			if t := s.nextMinute(date, after); !t.IsZero() {
				return t
			}
			continue
		}
		var shifted time.Time
		for _, hour := range s.hours {
			for _, minute := range s.minutes {
				t := onDay(date, hour, minute)
				if !t.After(after) {
					continue
				}
				// A time moved across a gap may fall after the next real slot.
				// On Lord Howe Island, 02:10 moves to 02:40, past 02:30.
				if t.Hour() != hour || t.Minute() != minute {
					if shifted.IsZero() || t.Before(shifted) {
						shifted = t
					}
					continue
				}
				if !shifted.IsZero() && shifted.Before(t) {
					return shifted
				}
				return t
			}
		}
		if !shifted.IsZero() {
			return shifted
		}
	}
	return time.Time{}
}

// nextMinute looks for a time on a day, whatever the changes of its clock.
func (s Schedule) nextMinute(date, after time.Time) time.Time {
	t := onDay(date, 0, 0)
	if !after.Before(t) {
		t = after.Truncate(time.Minute).Add(time.Minute)
	}
	for ; t.Day() == date.Day() && t.Month() == date.Month(); t = t.Add(time.Minute) {
		if slices.Contains(s.minutes, t.Minute()) {
			return t
		}
	}
	return time.Time{}
}

func onDay(date time.Time, hour, minute int) time.Time {
	year, month, day := date.Date()
	t := time.Date(year, month, day, hour, minute, 0, 0, date.Location())
	// Go moves a time that does not exist before or after the change: always choose after.
	wanted := time.Date(year, month, day, hour, minute, 0, 0, time.UTC)
	_, offset := t.Zone()
	if missing := wanted.Sub(t.Add(time.Duration(offset) * time.Second)); missing > 0 {
		return t.Add(missing)
	}
	// It gives either of the times that exist twice: always choose the first one.
	if change, _ := t.ZoneBounds(); !change.IsZero() {
		_, before := change.Add(-time.Second).Zone()
		if first := t.Add(time.Duration(offset-before) * time.Second); before > offset && first.Before(change) {
			return first
		}
	}
	return t
}

func (s Schedule) matchesDay(date time.Time) bool {
	if !slices.Contains(s.months, int(date.Month())) {
		return false
	}
	day, weekday := slices.Contains(s.days, date.Day()), slices.Contains(s.weekdays, int(date.Weekday()))
	if s.eitherDay {
		return day || weekday
	}
	return day && weekday
}

// Last returns the last time after one and not after another. It is zero if there is none.
func (s Schedule) Last(after, until time.Time) time.Time {
	// Start with a short window for frequent schedules. A leap day can be
	// more than a year back, so use the same final horizon as Next.
	for _, back := range []time.Duration{time.Hour, 25 * time.Hour, 32 * 24 * time.Hour, 367 * 24 * time.Hour, maxDays * 24 * time.Hour} {
		from := until.Add(-back)
		if from.Before(after) {
			from = after
		}
		var last time.Time
		for t := s.Next(from); !t.IsZero() && !t.After(until); t = s.Next(t) {
			last = t
		}
		if !last.IsZero() || !from.After(after) {
			return last
		}
	}
	return time.Time{}
}

// Period returns the first period that ends after a time. It starts at a time of the schedule, and
// lasts for a duration on the clock: from 2:00 to 4:00, whatever the changes of the clock between
// them. It is zero if there is none.
func (s Schedule) Period(after time.Time, length time.Duration) (start, end time.Time) {
	if len(s.hours) == 24 { // It follows the real time.
		for start = s.Next(after.Add(-length)); !start.IsZero(); start = s.Next(start) {
			if end = start.Add(length); end.After(after) {
				return start, end
			}
		}
		return time.Time{}, time.Time{}
	}
	// One day more is for the changes of the clock.
	year, month, day := after.Add(-length).In(s.location).AddDate(0, 0, -1).Date()
	for i := range maxDays {
		date := time.Date(year, month, day+i, 12, 0, 0, 0, s.location)
		if !s.matchesDay(date) {
			continue
		}
		var shiftedStart, shiftedEnd time.Time
		for _, hour := range s.hours {
			for _, minute := range s.minutes {
				// The hours of UTC never change: they are those of the clock.
				last := time.Date(date.Year(), date.Month(), date.Day(), hour, minute, 0, 0, time.UTC).Add(length)
				start = onDay(date, hour, minute)
				end = onDay(time.Date(last.Year(), last.Month(), last.Day(), 12, 0, 0, 0, s.location), last.Hour(), last.Minute()).Add(last.Sub(last.Truncate(time.Minute)))
				if !end.After(after) || !end.After(start) {
					continue
				}
				// As in Next, a time shifted across a gap may come after a later clock slot.
				if start.Hour() != hour || start.Minute() != minute {
					if shiftedStart.IsZero() || start.Before(shiftedStart) {
						shiftedStart, shiftedEnd = start, end
					}
					continue
				}
				if !shiftedStart.IsZero() && shiftedStart.Before(start) {
					return shiftedStart, shiftedEnd
				}
				return start, end
			}
		}
		if !shiftedStart.IsZero() {
			return shiftedStart, shiftedEnd
		}
	}
	return time.Time{}, time.Time{}
}
