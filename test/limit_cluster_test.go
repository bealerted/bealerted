package test

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/dispatch"
)

// limitTurns shares the limits too, in the order of the real service.
type limitTurns struct {
	turns
	// reload changes the configuration of the others at once after the first summary.
	reload bool
	done   *bool
}

func (c limitTurns) Changed() {
	limits, _ := c.self.dispatcher.LimitsSince(0)
	sent, _ := c.self.dispatcher.Since(0)
	for _, other := range c.others {
		other.dispatcher.MergeLimits(limits)
		other.dispatcher.Merge(sent)
		if c.reload && !*c.done && slices.ContainsFunc(limits, func(l dispatch.SentLimit) bool { return !l.SummarizedAt.IsZero() }) {
			*c.done = true
			other.dispatcher.Update(parseRouting(other.t, limitRouting("")), other.record)
		}
	}
}

// An alert that started and ended while it waited is in the summary of one instance only.
func TestLimitClusterMissed(t *testing.T) {
	for name, tt := range map[string]struct {
		route  string
		first  []string
		second []string
		end    string
		reload bool
	}{
		"its group":           {"", []string{"A", "B", "C"}, []string{"X"}, "X!", false},
		"its group, a reload": {"", []string{"A", "B", "C"}, []string{"X"}, "X!", true},
		"another group":       {", routes: [{receiver: ops, group_by: [team]}]", []string{"A:team=a", "B:team=b", "C:team=c"}, []string{"X:team=x", "Y:team=x"}, "X!:team=x", false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := newLimitGrouping(t, tt.route), newLimitGrouping(t, tt.route)
				done := new(bool)
				a.dispatcher.Join(limitTurns{turns{0, a, []*grouping{b}, new(bool)}, tt.reload, done})
				b.dispatcher.Join(limitTurns{turns{1, b, []*grouping{a}, new(bool)}, tt.reload, done})
				fire := func(alerts ...string) {
					a.fire(alerts...)
					time.Sleep(5 * time.Millisecond)
					b.fire(alerts...)
				}
				fire(tt.first...)
				time.Sleep(20 * time.Second)
				a.sent, b.sent = nil, nil
				fire(tt.second...)
				time.Sleep(25 * time.Second)
				fire(tt.end)
				time.Sleep(2 * time.Hour)
				synctest.Wait()
				if *done != tt.reload {
					t.Error("no reload")
				}
				if len(a.sent)+len(b.sent) != 1 {
					t.Errorf("messages: %v and %v, want one summary", a.sent, b.sent)
				}
				a.dispatcher.Close()
				b.dispatcher.Close()
			})
		})
	}
}
