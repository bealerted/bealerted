package test

import (
	"reflect"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"

	"github.com/bealerted/bealerted/internal/unstable"
)

// The clock was one year in advance when the alert became unstable, then is corrected without a restart. A simulated
// clock cannot go back: the times that the program noted move instead.
func TestUnstableClockBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := unstable.New(threeStarts)
		one := func(firing bool) *alert.Alert {
			end := time.Now()
			if firing {
				end = end.Add(5 * time.Minute)
			}
			return alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A"}, StartsAt: time.Now().Add(-time.Second), EndsAt: end}, time.Now(), false)
		}
		for range 4 {
			tracker.Add([]*alert.Alert{one(true)})
			time.Sleep(time.Minute)
			tracker.Add([]*alert.Alert{one(false)})
			time.Sleep(time.Minute)
		}
		tracker.Add([]*alert.Alert{one(true)})
		if tracker.Count() != 1 {
			t.Fatal("not unstable")
		}
		all := reflect.ValueOf(tracker).Elem().FieldByName("alerts")
		for _, key := range all.MapKeys() {
			e := all.MapIndex(key).Elem()
			for _, name := range []string{"changedAt", "endsAt", "since"} {
				at := (*time.Time)(unsafe.Pointer(e.FieldByName(name).UnsafeAddr()))
				*at = at.AddDate(1, 0, 0)
			}
			starts := *(*[]time.Time)(unsafe.Pointer(e.FieldByName("starts").UnsafeAddr()))
			for i := range starts {
				starts[i] = starts[i].AddDate(1, 0, 0)
			}
		}
		for range 40 {
			tracker.Add([]*alert.Alert{one(true)}) // It fires all the time.
			time.Sleep(time.Minute)
		}
		if tracker.Count() != 0 {
			list, _ := tracker.List()
			t.Errorf("still unstable after 40 minutes without a change, until %v (now %v)", list[0].CalmAt, time.Now())
		}
	})
}
