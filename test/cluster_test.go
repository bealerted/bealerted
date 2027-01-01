package test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bealerted/bealerted/internal/dispatch"
	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/silence"
)

// turns is a cluster in simulated time: each instance waits for its turn, then shares
// what it notified with the others.
type turns struct {
	position int
	self     *grouping
	others   []*grouping
	// apart is set while the instances cannot talk to each other.
	apart *bool
}

func (c turns) Turn(ctx context.Context) error {
	select {
	case <-time.After(time.Duration(c.position) * 15 * time.Second):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c turns) Changed() {
	sent, _ := c.self.dispatcher.Since(0)
	if !*c.apart {
		for _, other := range c.others {
			other.dispatcher.Merge(sent)
		}
	}
}

func newPair(t *testing.T, route string) (first, second *grouping, apart *bool) {
	first, second, apart = newGrouping(t, routing(route)), newGrouping(t, routing(route)), new(bool)
	first.dispatcher.Join(turns{0, first, []*grouping{second}, apart})
	second.dispatcher.Join(turns{1, second, []*grouping{first}, apart})
	return first, second, apart
}

func TestClusterDispatch(t *testing.T) {
	type pair struct {
		first, second *grouping
		apart         *bool
	}
	for name, test := range map[string]func(p pair, fire func(alerts ...string)){
		"only the first notifies": func(p pair, fire func(alerts ...string)) {
			fire("A")
			p.first.want(time.Minute, "30s ops A: first notification")
			fire("B")
			p.first.want(5*time.Minute, "5m30s ops A,B: new alerts added")
			p.first.want(time.Hour, "1h5m30s ops A,B: repeat interval elapsed")
			fire("A!")
			p.first.want(5*time.Minute, "1h10m30s ops A!,B: some alerts resolved")
			fire("B!")
			p.first.want(5*time.Minute, "1h15m30s ops B!: all alerts resolved")
			fire("B")
			p.first.want(5*time.Minute, "1h16m30s ops B: first notification")
			p.second.want(0)
		},
		"the second replaces the first": func(p pair, fire func(alerts ...string)) {
			p.first.send = func(context.Context, dispatch.Notification) error { return errors.New("no network") }
			fire("A")
			p.first.want(time.Minute, "30s ops A: first notification")
			p.second.want(0, "45s ops A: first notification")
			fire("A!")
			p.first.want(5*time.Minute, "5m30s ops A!: all alerts resolved")
			p.second.want(0, "5m45s ops A!: all alerts resolved")
			p.first.want(time.Hour) // It does not try again.
		},
		// The second one has the alerts of its turn, not those of its timer: otherwise it
		// would announce again an alert whose end is notified.
		"an alert ends during the turn": func(p pair, fire func(alerts ...string)) {
			fire("A")
			p.first.want(5*time.Minute+29*time.Second, "30s ops A: first notification")
			fire("A!")
			p.first.want(time.Minute, "5m30s ops A!: all alerts resolved")
			p.second.want(time.Hour)
		},
		"each notifies when they are apart": func(p pair, fire func(alerts ...string)) {
			*p.apart = true
			fire("A")
			p.first.want(time.Minute, "30s ops A: first notification")
			p.second.want(0, "45s ops A: first notification")
			*p.apart = false
			fire("B")
			p.first.want(5*time.Minute, "5m30s ops A,B: new alerts added")
			p.second.want(0)
			fire("A!", "B!")
			p.first.want(5*time.Minute, "10m30s ops A!,B!: all alerts resolved")
			p.second.want(time.Hour)
		},
		// The end of a silence comes just after the timer of the first one, and just before
		// that of the second one, which notifies alone.
		"a change between the timers": func(p pair, fire func(alerts ...string)) {
			mute := func(g *grouping, muted bool) {
				g.mu.Lock()
				defer g.mu.Unlock()
				g.muted = map[string]bool{"M": muted}
			}
			mute(p.first, true)
			mute(p.second, true)
			fire("M")
			time.Sleep(5*time.Minute + 29*time.Second)
			mute(p.second, false)
			time.Sleep(2 * time.Second)
			mute(p.first, false)
			p.first.want(time.Hour)
			p.second.want(0, "5m45s ops M: first notification")
		},
		// The turn of the second one is when the timer of the first one ends again.
		"group interval equal to the turn": func(p pair, fire func(alerts ...string)) {
			for i := range 20 {
				fire(fmt.Sprintf("A%d:team=fast", i), "M")
				time.Sleep(15 * time.Second)
			}
			synctest.Wait()
			if len(p.first.sent) != 21 || len(p.second.sent) != 0 {
				t.Errorf("notifications of the first: %d, want 21, of the second: %q, want none", len(p.first.sent), p.second.sent)
			}
			for _, g := range []*grouping{p.first, p.second} {
				g.mu.Lock()
				g.sent, g.muted = nil, map[string]bool{"M": true}
				g.mu.Unlock()
			}
			fire("M:team=fast")
			time.Sleep(time.Minute)
			for _, g := range []*grouping{p.first, p.second} {
				g.mu.Lock()
				g.muted = nil
				g.mu.Unlock()
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if len(p.first.sent) != 1 || len(p.second.sent) != 0 {
				t.Errorf("after the silence, notifications: %q and %q", p.first.sent, p.second.sent)
			}
		},
		// It was not notified by the first one, which must still tell its end.
		"the end comes during the turn": func(p pair, fire func(alerts ...string)) {
			p.first.send = func(context.Context, dispatch.Notification) error { return errors.New("no network") }
			fire("A")
			p.second.want(time.Minute, "45s ops A: first notification")
			fire("B")
			p.second.want(4*time.Minute + 35*time.Second) // The turn starts at 5m30s.
			fire("A!")
			p.second.want(5*time.Minute, "5m45s ops A!,B: new alerts added")
			fire("B!")
			p.second.want(6*time.Minute, "15m45s ops B!: all alerts resolved")
		},
		"late alerts of the second": func(p pair, _ func(alerts ...string)) {
			p.first.fire("A")
			p.first.want(2*time.Minute, "30s ops A: first notification")
			p.second.fire("A")
			p.second.want(time.Hour - 2*time.Minute)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := pair{}
				p.first, p.second, p.apart = newPair(t, "  routes: [{matchers: [team=fast], group_wait: 1s, group_interval: 15s}]")
				test(p, func(alerts ...string) {
					p.first.fire(alerts...)
					p.second.fire(alerts...)
				})
			})
		})
	}
}

func TestClusterMergeNotifications(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second, _ := newPair(t, "")
		entry := func(at time.Duration, firing ...string) dispatch.Sent {
			return dispatch.Sent{Group: "g", Receiver: "r", Channel: "webhook", At: time.Now().Add(at), ExpiresAt: time.Now().Add(at + 2*time.Hour), Firing: firing}
		}
		const a, b = "00000000000000aa", "00000000000000bb"
		for i, tt := range []struct {
			sent   dispatch.Sent
			merged bool
			want   string
		}{
			{entry(0, a), true, a},
			{entry(0, a), false, a}, // The same one comes back from another instance.
			{entry(-time.Minute, b), false, a},
			{entry(time.Minute, b), true, b},
			{entry(2 * time.Minute), true, ""},
			{entry(time.Minute, b), false, ""}, // The end is remembered.
			{entry(-3*time.Hour, a), false, ""},
		} {
			before := first.dispatcher.Changes()
			if merged := first.dispatcher.Merge([]dispatch.Sent{tt.sent}); merged != tt.merged || (first.dispatcher.Changes() != before) != tt.merged {
				t.Errorf("%d: merged = %v, changes %d to %d", i, merged, before, first.dispatcher.Changes())
			}
			all, changes := first.dispatcher.Since(0)
			if len(all) != 1 || strings.Join(all[0].Firing, " ") != tt.want {
				t.Errorf("%d: %v, want %q", i, all, tt.want)
			}
			if last, _ := first.dispatcher.Since(before); (len(last) == 1) != tt.merged {
				t.Errorf("%d: last changes = %v", i, last)
			}
			if last, _ := first.dispatcher.Since(changes); len(last) != 0 {
				t.Errorf("%d: %v changed after the last change", i, last)
			}
		}

		// The clock of the first one is in advance: the second one still wins.
		second.fire("A")
		second.want(time.Minute, "45s ops A: first notification")
		ahead, _ := second.dispatcher.Since(0)
		ahead[0].At = ahead[0].At.Add(5*time.Minute + time.Second)
		second.dispatcher.Merge(ahead)
		second.fire("A!")
		second.want(5*time.Minute, "5m45s ops A!: all alerts resolved")
		if last, _ := second.dispatcher.Since(0); len(last) != 1 || len(last[0].Firing) != 0 || !last[0].At.After(ahead[0].At) {
			t.Errorf("last notification = %v, want one after %v", last, ahead)
		}
	})
}

func TestClusterMergeSilences(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first, second := &silence.Store{}, &silence.Store{}
		var seen uint64
		share := func(from, to *silence.Store, want int) {
			t.Helper()
			changed, _ := from.Since(0)
			if merged := to.Merge(changed); len(merged) != want {
				t.Errorf("%d silences merged, want %d", len(merged), want)
			}
			if changed, now := to.Since(seen); to == second && len(changed) != want {
				t.Errorf("%d silences changed, want %d", len(changed), want)
			} else if to == second {
				seen = now
			}
		}
		one := setSilence(t, first, silenceFor(t, 0, time.Hour, "team=db"))
		share(first, second, 1)
		share(first, second, 0)
		share(second, first, 0)

		time.Sleep(time.Minute)
		if _, err := second.Expire(one.ID); err != nil {
			t.Fatal(err)
		}
		_, seen = second.Since(0)
		share(first, second, 0) // Older.
		share(second, first, 1)
		if got, err := first.Get(one.ID); err != nil || got.State(time.Now()) != silence.Expired {
			t.Errorf("silence = %v, %v, want an expired one", got, err)
		}

		// A change wins over one made by a clock in advance.
		two := *setSilence(t, first, silenceFor(t, 0, time.Hour, "team=web"))
		two.UpdatedAt = two.UpdatedAt.Add(time.Minute)
		if merged := first.Merge([]*silence.Silence{&two}); len(merged) != 1 {
			t.Errorf("merged = %v", merged)
		}
		share(first, second, 1)
		if _, err := first.Expire(two.ID); err != nil {
			t.Fatal(err)
		}
		share(first, second, 1)

		// A silence without matchers would mute everything.
		if merged := first.Merge([]*silence.Silence{nil, {}, {ID: "x", EndsAt: time.Now().Add(time.Hour)}}); len(merged) != 0 {
			t.Errorf("merged = %v", merged)
		}
		// The forgotten ones do not come back.
		old, _ := first.Since(0)
		time.Sleep(6 * 24 * time.Hour)
		if merged := (&silence.Store{}).Merge(old); len(merged) != 0 {
			t.Errorf("merged = %v", merged)
		}
	})
}

// memberTurn is how long each instance waits for the one before it. If it was the group
// interval, a turn would end when the timer of another instance does: both could notify.
const memberTurn = 1500 * time.Millisecond

// members are instances that have the same options, except their files.
type members struct {
	t      *testing.T
	server *chatServer
	peers  []*url.URL
	list   []*running
	// listeners keep the ports until the instances start.
	listeners []net.Listener
	changes   func(i int, o *service.Options)
}

func newMembers(t *testing.T, count int, changes func(i int, o *service.Options)) *members {
	t.Helper()
	m := &members{t: t, server: newChatServer(t), changes: changes}
	for range count {
		listener := listenLow(t)
		m.peers = append(m.peers, &url.URL{Scheme: "http", Host: listener.Addr().String()})
		m.list = append(m.list, storedRunning(t, m.server.URL))
		m.listeners = append(m.listeners, listener)
	}
	for i := range m.list {
		m.start(i)
	}
	return m
}

func (m *members) start(i int) {
	m.t.Helper()
	r := m.list[i]
	options := service.Options{
		Alertmanager: filepath.Join(r.dir, "am.yml"), Storage: filepath.Join(r.dir, "state"), Peers: m.peers, PeerTimeout: memberTurn,
	}
	if m.changes != nil {
		m.changes(i, &options)
	}
	s, err := service.New(options, slog.New(slog.NewTextHandler(r.logs, nil)))
	if err != nil {
		m.t.Fatal(err)
	}
	listener := m.listeners[i]
	if m.listeners[i] = nil; listener == nil { // It restarts.
		if listener, err = net.Listen("tcp", m.peers[i].Host); err != nil {
			m.t.Fatal(err)
		}
	}
	r.url = m.peers[i].String()
	r.stop = runInBackground(func(ctx context.Context) { s.Run(ctx, r.signals, listener) })
	m.t.Cleanup(r.stop)
}

func (m *members) post(body string) {
	m.t.Helper()
	for i, r := range m.list {
		if r == nil {
			continue
		}
		if status, text := r.post(body); status != 200 {
			m.t.Fatalf("instance %d: status %d: %s", i, status, text)
		}
	}
}

// want checks the notifications, once all the instances had their turn.
func (m *members) want(want string) {
	m.t.Helper()
	for range 200 {
		if m.server.notified() == want {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(time.Duration(len(m.list)) * memberTurn)
	if got := m.server.notified(); got != want {
		m.t.Errorf("notifications = %s, want %s", got, want)
		for i, r := range m.list {
			if r != nil {
				m.t.Logf("instance %d:\n%s", i, r.logs)
			}
		}
	}
}

type clusterStatus struct {
	Cluster struct {
		Name, Status string
		Peers        []struct{ Name, Address string }
	}
}

func (r *running) cluster() (s clusterStatus) {
	r.t.Helper()
	r.getJSON("/api/v2/status", &s)
	return s
}

// connected waits until all the instances know the same ones. After a restart, the others still count the old
// one for a while: they would not agree on their turns.
func (m *members) connected(count int) {
	m.t.Helper()
	waitForLong(m.t, fmt.Sprintf("%d members", count), func() bool {
		same := map[string]bool{}
		return !slices.ContainsFunc(m.list, func(r *running) bool {
			if r == nil {
				return false
			}
			s := r.cluster()
			names := []string{}
			for _, p := range s.Cluster.Peers {
				names = append(names, p.Name)
			}
			slices.Sort(names)
			same[strings.Join(names, " ")] = true
			return s.Cluster.Status != "ready" || len(names) != count || len(same) > 1
		})
	})
}

func TestCluster(t *testing.T) {
	t.Parallel()
	m := newMembers(t, 3, nil)
	m.connected(3)
	positions := map[string]int{}
	for i, r := range m.list {
		status := r.cluster()
		for position, p := range status.Cluster.Peers {
			if p.Name == status.Cluster.Name {
				positions[fmt.Sprint(position)] = i
				if p.Address != r.url {
					t.Errorf("address = %q, want %q", p.Address, r.url)
				}
				if !r.metric(fmt.Sprintf("bealerted_cluster_position %d", position)) {
					t.Errorf("no metric of the position %d", position)
				}
			}
		}
		for j, other := range m.peers {
			if r.metric(fmt.Sprintf(`bealerted_cluster_peer_up{peer="%s"} 1`, other)) != (i != j) {
				t.Errorf("instance %d: wrong metric of the instance %d", i, j)
			}
		}
	}
	if len(positions) != 3 {
		t.Fatalf("positions = %v, want 3", positions)
	}

	id := m.list[0].silence(silenceJSON("", 0, time.Hour, `{"name": "alertname", "value": "Quiet", "isRegex": false}`))
	for _, r := range m.list {
		waitFor(t, "silence", func() bool { status, _ := r.request("GET", "/api/v2/silence/"+id); return status == 200 })
	}
	m.post(`[{"labels": {"alertname": "A"}}, {"labels": {"alertname": "Quiet"}}]`)
	m.want("A:firing")
	if status, _ := m.list[1].request("DELETE", "/api/v2/silence/"+id); status != 200 {
		t.Errorf("status %d", status)
	}
	m.want("A:firing Quiet:firing")

	// The first one stops: the next one replaces it.
	first := positions["0"]
	stopped := m.list[first]
	stopped.stop()
	m.list[first] = nil
	m.post(`[{"labels": {"alertname": "A"}, "endsAt": "` + time.Now().Format(time.RFC3339Nano) + `"}, {"labels": {"alertname": "B"}}]`)
	m.want("A:firing A:resolved B:firing Quiet:firing")
	m.connected(2)

	// It comes back without its files, and learns everything from the others.
	if err := os.RemoveAll(filepath.Join(stopped.dir, "state")); err != nil {
		t.Fatal(err)
	}
	m.list[first] = stopped
	m.start(first)
	m.post(`[{"labels": {"alertname": "B"}}, {"labels": {"alertname": "Quiet"}}]`)
	m.connected(3)
	if status, _ := stopped.request("GET", "/api/v2/silence/"+id); status != 200 {
		t.Errorf("silence: status %d", status)
	}
	m.want("A:firing A:resolved B:firing Quiet:firing")
}

// An instance that stops does not see the end of an alert. When it comes back, its files say that the alert
// still fires, but the others notified its end: it must not announce it again. The alerts that nobody notified
// and those that still fire are not forgotten.
func TestClusterOldState(t *testing.T) {
	t.Parallel()
	m := newMembers(t, 2, nil)
	m.connected(2)
	m.post(`[{"labels": {"alertname": "A"}}, {"labels": {"alertname": "B"}}]`)
	m.want("A:firing B:firing")
	stopped := m.list[0]
	stopped.stop()
	m.list[0] = nil
	m.post(`[{"labels": {"alertname": "A"}, "endsAt": "` + time.Now().Format(time.RFC3339Nano) + `"}]`)
	m.want("A:firing A:resolved B:firing")
	m.list[0] = stopped
	m.start(0)
	m.connected(2)
	time.Sleep(2 * memberTurn)
	m.want("A:firing A:resolved B:firing")

	// The end of the other one, then a new start of the first one, are notified as usual.
	m.list[1].stop()
	m.list[1] = nil
	m.post(`[{"labels": {"alertname": "A"}}, {"labels": {"alertname": "B"}, "endsAt": "` + time.Now().Format(time.RFC3339Nano) + `"}]`)
	waitForLong(t, "a new start", func() bool { return strings.Count(m.server.notified(), "A:firing") == 2 })
	waitForLong(t, "the end of the other", func() bool { return strings.Contains(m.server.notified(), "B:resolved") })
}

// A change is given at once, long before the instances would ask again, and stored.
func TestClusterSpeed(t *testing.T) {
	t.Parallel()
	m := newMembers(t, 2, func(_ int, o *service.Options) { o.PeerTimeout = 15 * time.Second })
	m.connected(2)
	for i, r := range m.list {
		created := time.Now()
		id := r.silence(silenceJSON("", 0, time.Hour, `{"name": "alertname", "value": "Quiet", "isRegex": false}`))
		other := m.list[1-i]
		waitFor(t, "silence in the files of the other", func() bool {
			content, _ := os.ReadFile(filepath.Join(other.dir, "state", "silences.json"))
			return strings.Contains(string(content), id)
		})
		if took := time.Since(created); took > 2*time.Second {
			t.Errorf("the silence took %s", took)
		}
	}
}

// gate is an address that refuses the requests until it is open.
type gate struct {
	*httptest.Server
	open    atomic.Bool
	handler atomic.Pointer[http.Handler]
}

func newGate(t *testing.T) *gate {
	g := &gate{}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.open.Load() {
			http.Error(w, "closed", http.StatusBadGateway)
			return
		}
		(*g.handler.Load()).ServeHTTP(w, r)
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *gate) target(h http.Handler) { g.handler.Store(&h) }

// Instances that start apart notify twice, then agree.
func TestClusterApart(t *testing.T) {
	t.Parallel()
	server := newChatServer(t)
	var members []*running
	var apart []*gate
	for range 2 {
		g := newGate(t)
		apart = append(apart, g)
		members = append(members, storedRunning(t, server.URL))
	}
	for i, r := range members {
		other, err := url.Parse(apart[1-i].URL)
		if err != nil {
			t.Fatal(err)
		}
		s, err := service.New(service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), Peers: []*url.URL{other}, PeerTimeout: time.Second}, slog.New(slog.NewTextHandler(r.logs, nil)))
		if err != nil {
			t.Fatal(err)
		}
		r.serve(s)
		apart[i].target(s.Handler())
	}
	for _, r := range members {
		if status, _ := r.post(`[{"labels": {"alertname": "A"}}]`); status != 200 {
			t.Fatalf("status %d", status)
		}
		if state := r.cluster().Cluster.Status; state != "settling" {
			t.Errorf("cluster %s, want settling", state)
		}
	}
	waitForLong(t, "both notifications", func() bool { return server.notified() == "A:firing A:firing" })
	for _, r := range members {
		if logs := r.logs.String(); strings.Count(logs, "does not answer") != 1 || !strings.Contains(logs, "starting without them") {
			t.Errorf("logs = %s", logs)
		}
	}
	for _, g := range apart {
		g.open.Store(true)
	}
	for _, r := range members {
		waitForLong(t, "connection", func() bool { return len(r.cluster().Cluster.Peers) == 2 })
	}
	for _, r := range members {
		r.post(`[{"labels": {"alertname": "A"}, "endsAt": "` + time.Now().Format(time.RFC3339Nano) + `"}]`)
	}
	waitForLong(t, "end", func() bool { return server.notified() == "A:firing A:firing A:resolved" })
	time.Sleep(2500 * time.Millisecond)
	if got := server.notified(); got != "A:firing A:firing A:resolved" {
		t.Errorf("notifications = %s", got)
	}
}

func TestClusterToken(t *testing.T) {
	t.Parallel()
	m := newMembers(t, 2, func(i int, o *service.Options) { o.PeerToken = fmt.Sprintf("secret-%d", i) })
	for _, r := range m.list {
		waitFor(t, "refusal", func() bool { return strings.Contains(r.logs.String(), "the token is refused") })
		if logs := r.logs.String(); strings.Contains(logs, "secret-") {
			t.Errorf("the logs have the token: %s", logs)
		}
	}
	const path = "/api/cluster/v1/changes"
	r := m.list[0]
	for token, want := range map[string]int{"": 401, "Bearer secret-1": 401, "secret-0": 401, "Bearer secret-0": 200} {
		request, err := http.NewRequest("GET", r.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", token)
		if status, body := r.do(request); status != want {
			t.Errorf("%q: status %d: %s, want %d", token, status, body, want)
		}
	}
	m.list[1].stop()
	m.changes = func(_ int, o *service.Options) { o.PeerToken = "secret-0" }
	m.start(1)
	waitForLong(t, "connection", func() bool { return len(m.list[1].cluster().Cluster.Peers) == 2 })
}

// The mistakes in the options are told.
func TestClusterWarnings(t *testing.T) {
	t.Parallel()
	m := newMembers(t, 2, func(i int, o *service.Options) {
		if i == 1 { // It does not know the other one.
			o.Peers = o.Peers[1:]
		}
	})
	alone := startReceiver(t)
	other, err := url.Parse(alone.url)
	if err != nil {
		t.Fatal(err)
	}
	late := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "late", "time": time.Now().Add(-time.Minute)})
		time.Sleep(50 * time.Millisecond)
	}))
	defer late.Close()
	lateURL, err := url.Parse(late.URL)
	if err != nil {
		t.Fatal(err)
	}
	r := m.list[0]
	waitForLong(t, "warning", func() bool { return strings.Contains(r.logs.String(), "add this one to its peers") })
	r.stop()
	m.changes = func(_ int, o *service.Options) { o.Peers = []*url.URL{other, lateURL} }
	m.start(0)
	waitForLong(t, "warnings", func() bool {
		logs := r.logs.String()
		return strings.Contains(logs, "the server is not an instance of a cluster") && strings.Contains(logs, "difference=1m0s")
	})
	if status, _ := alone.request("GET", "/api/cluster/v1/changes"); status != 404 {
		t.Errorf("status %d without a cluster", status)
	}
	if s := alone.cluster(); s.Cluster.Status != "disabled" || len(s.Cluster.Peers) != 0 {
		t.Errorf("cluster = %v", s)
	}
}

func TestClusterCLI(t *testing.T) {
	dir := t.TempDir()
	am, rule := writeRules(t, dir, "am.yml", routingFile), writeRules(t, dir, "r.yml", ruleGroup("g", "alert: A, expr: up"))
	conf, empty := writeRules(t, dir, "b.conf", source("http://localhost:1")), writeRules(t, dir, "token", "\n")
	peer := []string{"--cluster-peer", "http://localhost:1"}
	for _, tt := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"--alertmanager-config", am, "--cluster-peer", "localhost:8880"}, 2, "want an address such as"},
		{[]string{"--alertmanager-config", am, "--cluster-peer", "http://me:secret@localhost"}, 2, "want an address such as"},
		{[]string{"--alertmanager-config", am, "--cluster-token-file", empty}, 2, "need --cluster-peer"},
		{[]string{"--alertmanager-config", am, "--cluster-peer-timeout", "3s"}, 2, "need --cluster-peer"},
		{append(peer, "--config", conf, rule), 2, "a cluster needs route and receivers"},
		{append(peer, "--alertmanager-config", am, "--log-notifications"), 2, "cannot be used with --log-notifications"},
		{append(peer, "--alertmanager-config", am, "--listen", ""), 2, "needs --listen"},
		{append(peer, "--alertmanager-config", am, "--cluster-peer-timeout", "10ms"), 2, "at least 1s"},
		{append(peer, "--alertmanager-config", am, "--cluster-token-file", empty), 1, "is empty"},
		{append(peer, "--alertmanager-config", am, "--cluster-token-file", filepath.Join(dir, "none")), 1, "no such file"},
	} {
		var stderr bytes.Buffer
		if code := runCLI(context.Background(), &stderr, append([]string{"run"}, tt.args...)...); code != tt.code || !strings.Contains(stderr.String(), tt.want) {
			t.Errorf("%v: exit code = %d: %s", tt.args, code, &stderr)
		}
		if strings.Contains(stderr.String(), "secret") {
			t.Errorf("the error has the password: %s", &stderr)
		}
	}
}

func BenchmarkDispatchExport(b *testing.B) {
	var d dispatch.Dispatcher
	now := time.Now()
	ids := make([]string, 10000)
	for i := range ids {
		ids[i] = fmt.Sprintf("%016x", i)
	}
	d.Restore([]dispatch.Sent{{Group: "a", At: now, ExpiresAt: now.Add(time.Hour), Firing: ids}})
	for b.Loop() {
		sent, _ := d.Since(0)
		if len(sent) != 1 || !slices.Equal(sent[0].Firing, ids) {
			b.Fatal("unexpected export")
		}
	}
}

func TestDispatchExportFingerprints(t *testing.T) {
	var d dispatch.Dispatcher
	now := time.Now()
	d.Restore([]dispatch.Sent{{
		Group: "a", At: now, ExpiresAt: now.Add(time.Hour),
		Firing:   []string{"FFFFFFFFFFFFFFFF", "1", "0", "00000000000000aB"},
		Resolved: []string{"ABCD", "2"}, Unstable: []string{"AB", "1"},
	}})
	sent, _ := d.Since(0)
	want := []string{"0000000000000000", "0000000000000001", "00000000000000ab", "ffffffffffffffff"}
	if len(sent) != 1 || !slices.Equal(sent[0].Firing, want) ||
		!slices.Equal(sent[0].Resolved, []string{"0000000000000002", "000000000000abcd"}) ||
		!slices.Equal(sent[0].Unstable, []string{"0000000000000001", "00000000000000ab"}) {
		t.Fatalf("export = %+v", sent)
	}
}
