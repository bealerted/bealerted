package test

import (
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/calendar"
)

// Some days have no midnight, and others have two of them. In the past: the rules of the next years change.
func TestCalendarStart(t *testing.T) {
	for _, tt := range []struct {
		zone  string
		month time.Month
		day   int
		want  string
	}{
		{"UTC", 3, 1, "2025-03-01T00:00:00Z"},
		{"UTC", 3, 0, "2025-02-28T00:00:00Z"},
		{"Europe/Paris", 3, 30, "2025-03-29T23:00:00Z"},
		{"Europe/Paris", 3, 31, "2025-03-30T22:00:00Z"},
		{"America/Santiago", 9, 6, "2025-09-06T04:00:00Z"},
		{"America/Santiago", 9, 7, "2025-09-07T04:00:00Z"}, // At 1:00.
		{"America/Santiago", 10, -23, "2025-09-07T04:00:00Z"},
		{"America/Santiago", 9, 8, "2025-09-08T03:00:00Z"},
		{"America/Havana", 11, 2, "2025-11-02T04:00:00Z"}, // The first of the two.
		{"America/Havana", 11, 3, "2025-11-03T05:00:00Z"},
	} {
		zone, err := time.LoadLocation(tt.zone)
		if err != nil {
			t.Fatal(err)
		}
		if got := calendar.Start(2025, tt.month, tt.day, zone).UTC().Format(time.RFC3339); got != tt.want {
			t.Errorf("%s, %d-%d: %s, want %s", tt.zone, tt.month, tt.day, got, tt.want)
		}
	}
}
