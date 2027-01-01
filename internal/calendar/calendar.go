// Package calendar finds the moments of a day in a time zone.
package calendar

import "time"

// Start returns the first moment of a day in a time zone. As with time.Date, the day may be out of its
// month: the day 0 is the last one of the month before.
func Start(year int, month time.Month, day int, zone *time.Location) time.Time {
	date := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	at := time.Date(year, month, day, 0, 0, 0, 0, zone)
	if at.Day() != date.Day() { // In Chile, the day of the summer time starts at 1:00, and Go gives 23:00.
		_, at = at.ZoneBounds()
		return at
	}
	// In Cuba, the winter time starts at 1:00, which is midnight again: the first one counts.
	if changed, _ := at.ZoneBounds(); !changed.IsZero() {
		if before := changed.Add(-time.Second); before.Day() == at.Day() && at.Sub(before) < 24*time.Hour {
			_, offset := before.Zone()
			return time.Unix(date.Unix()-int64(offset), 0).In(zone)
		}
	}
	return at
}
