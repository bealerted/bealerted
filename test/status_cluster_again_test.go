package test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The same as TestStatusSubscriptionsAgain, in a cluster: the customer asks again on either instance.
func TestStatusClusterAgain(t *testing.T) {
	for which := range 2 {
		t.Run(fmt.Sprint(which), func(t *testing.T) {
			server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
			mail.slow = make(chan struct{})
			answer := sync.OnceFunc(func() { close(mail.slow) })
			t.Cleanup(answer)
			slow := fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free)
			server.fire(slow)
			c := newStatusCluster(t, 2, func(int) string {
				return `servers: [{name: main, url: "` + server.URL + `/prefix"}]` + "\n" + twoProducts + "subscriptions:" + emailSettings(mail, ", require_tls: false")
			})
			c.connected()
			broken := func() {
				for _, b := range c.boards {
					b.waitStates("degraded: shop=degraded blog=operational")
				}
			}
			broken()
			if got := c.boards[0].subscribed("shop", "alice@example.com"); got != 202 {
				t.Fatal(got)
			}
			for _, b := range c.boards {
				b.waitMetric(`ba_status_subscriptions{product="shop"} 1`)
			}
			server.fire()
			waitForLong(t, "the first message", func() bool { return len(second(mail.all())) == 1 })
			server.fire(slow)
			broken()
			if got := c.boards[which].subscribed("shop", "alice@example.com"); got != 202 {
				t.Fatal(got)
			}
			time.Sleep(300 * time.Millisecond) // Both instances know it.
			answer()
			time.Sleep(3 * time.Second)
			for i, b := range c.boards {
				if !strings.Contains(b.metrics(), `ba_status_subscriptions{product="shop"} 1`) {
					t.Errorf("instance %d forgot the customer, who was told 202 for the new problem", i)
				}
			}
			server.fire()
			time.Sleep(6 * time.Second)
			if n := len(second(mail.all())); n != 2 {
				t.Errorf("%d messages, want 2", n)
			}
		})
	}
}
