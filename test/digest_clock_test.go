package test

import (
	"reflect"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"
)

// The program starts with a clock one year in advance, which is corrected without a restart. A simulated clock cannot
// go back: the times that the program computed move instead.
func TestDigestClockBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newDigestTest(t)
		runner := r.runner()
		runner.Update(r.target("digests: [{name: daily, schedule: '0 8 * * *', timezone: UTC, receiver: ops, period: 24h}]"))
		next := *(*map[string]time.Time)(unsafe.Pointer(reflect.ValueOf(runner).Elem().FieldByName("next").UnsafeAddr()))
		for name, at := range next {
			next[name] = at.AddDate(1, 0, 0)
		}
		defer runInBackground(runner.Run)()
		time.Sleep(33 * time.Hour)
		r.want("01T08:00 ops webhook[0]: daily: nothing to report", "01T08:00 ops webhook[1]: daily: nothing to report",
			"02T08:00 ops webhook[0]: daily: nothing to report", "02T08:00 ops webhook[1]: daily: nothing to report")
	})
}
