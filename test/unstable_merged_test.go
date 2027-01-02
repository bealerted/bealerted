package test

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/unstable"
	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/common/model"
)

// An instance without the alert in its files learns from the cluster that it is unstable. When the source sends the
// alert again, this is not a start: otherwise all the instances wait for the calm from the beginning.
func TestUnstableMergedResend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		settings := unstable.Settings{Starts: 3, Within: time.Hour, Calm: 30 * time.Minute}
		labels := model.LabelSet{"alertname": "A"}
		id := labels.Fingerprint()
		start := time.Now()
		news := func(fires bool) []*alert.Alert {
			end := time.Now()
			if fires {
				end = end.Add(4 * time.Minute)
			}
			return []*alert.Alert{alert.New(model.Alert{Labels: labels, StartsAt: start, EndsAt: end}, time.Now(), false)}
		}
		first := unstable.New(settings)
		for range 2 {
			first.Add(news(true))
			time.Sleep(time.Second)
			first.Add(news(false))
			time.Sleep(time.Second)
		}
		first.Add(news(true)) // It fires all the time from now on.
		last := time.Now()
		if first.Explain(id) == "" {
			t.Fatal("it is not unstable")
		}
		second := unstable.New(settings)
		for time.Since(last) < 29*time.Minute {
			time.Sleep(time.Minute)
			first.Add(news(true))
			if time.Since(last) < 25*time.Minute {
				continue
			}
			// The second instance starts, without this alert in its files.
			known, _ := first.Since(0)
			second.Merge(known)
			second.Add(news(true))
			told, _ := second.Since(0)
			first.Merge(told)
		}
		for range 2 {
			time.Sleep(time.Minute)
			first.Add(news(true))
			second.Add(news(true))
		}
		if first.Explain(id) != "" || second.Explain(id) != "" {
			list, _ := first.List()
			t.Errorf("%s after its last start, the alert is still unstable, until %s", time.Since(last), list[0].CalmAt.Sub(last))
		}
	})
}
