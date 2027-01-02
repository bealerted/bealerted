package test

import (
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/incident"
)

// The clock was 30 days in advance during a backup, then it is corrected without a restart.
func TestIncidentBackupClock(t *testing.T) {
	schedule, err := digest.ParseSchedule("0 3 * * *", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		last time.Time
		want int
	}{"right": {now, 20}, "a little in advance": {now.Add(10 * time.Second), 20}, "in advance": {now.AddDate(0, 0, 30), 21}} {
		p, done := &incident.BackupPlace{LastSuccess: tt.last}, 0
		for at := now; at.Before(now.AddDate(0, 0, 20)); at = at.Add(time.Minute) {
			if !p.Due(schedule, at).After(at) {
				p.LastSuccess = at
				done++
			}
		}
		if done != tt.want {
			t.Errorf("%s: %d backups in 20 days, want %d", name, done, tt.want)
		}
	}
}
