package test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

// statusCluster has instances of ba-status that share a token.
type statusCluster struct {
	t         *testing.T
	addresses []string
	storages  []string
	boards    []*board
	// config is that of an instance, without its storage and its cluster.
	config func(i int) string
}

func newStatusCluster(t *testing.T, count int, config func(i int) string) *statusCluster {
	t.Helper()
	c := &statusCluster{t: t, config: config, boards: make([]*board, count)}
	for range count {
		c.addresses = append(c.addresses, freeAddress(t))
		c.storages = append(c.storages, filepath.Join(t.TempDir(), "kept"))
	}
	for i := range count {
		c.start(i)
	}
	return c
}

func (c *statusCluster) settings(i int) string {
	token := filepath.Join(filepath.Dir(c.storages[i]), "token")
	if err := os.WriteFile(token, []byte("cluster-secret\n"), 0o600); err != nil {
		c.t.Fatal(err)
	}
	return c.config(i) + "storage_path: " + c.storages[i] + "\ncluster: {peers: ['http://" + strings.Join(c.addresses, "', 'http://") + "'], token_file: " + token + ", peer_timeout: 1s}\n"
}

func (c *statusCluster) start(i int) {
	c.t.Helper()
	c.boards[i] = startProgramAt(c.t, status.Run, c.addresses[i], c.settings(i))
}

// connected waits until each instance reads all the others.
func (c *statusCluster) connected() {
	c.t.Helper()
	for _, b := range c.boards {
		waitForLong(c.t, "the cluster", func() bool {
			return len(regexp.MustCompile(`ba_status_cluster_peer_up\{[^}]*\} 1`).FindAllString(b.metrics(), -1)) == len(c.boards)-1
		})
	}
}

// send sends a body with the password of the board.
func (b *board) send(method, path, body string) (int, string) {
	b.t.Helper()
	request, err := http.NewRequestWithContext(b.t.Context(), method, b.url+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	request.SetBasicAuth(b.user, b.passwd)
	response, err := b.client.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	text, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(text)
}

func (b *board) metrics() string {
	b.t.Helper()
	_, body := b.ask("GET", "/metrics")
	return body
}

func (b *board) waitMetric(want string) {
	b.t.Helper()
	waitForLong(b.t, want, func() bool { return strings.Contains(b.metrics(), want+"\n") })
}

func TestStatusCluster(t *testing.T) {
	const old = "2026-01-01T10:00:00Z"
	slow := fakeAlert(`{"alertname":"Slow"}`, old, free)
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	server.fire(slow)
	users := `accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}]}` + "\n"
	c := newStatusCluster(t, 2, func(int) string {
		return `servers: [{name: main, url: "` + server.URL + `/prefix"}]` + "\n" + users + twoProducts + "subscriptions:" + emailSettings(mail, ", require_tls: false") + "  browser: true\n"
	})
	a, b := c.boards[0], c.boards[1]
	for _, one := range c.boards {
		one.user, one.passwd = "alice", "one"
	}
	c.connected()
	for _, one := range c.boards {
		one.waitStates("degraded: shop=degraded blog=operational")
	}

	// A correction, then its end, from the other instance.
	const shop = statusAPI + "corrections/shop"
	change := func(on *board, method, body string) {
		t.Helper()
		if code, text := on.send(method, shop, body); code != 200 {
			t.Fatalf("%s: status %d: %s", method, code, text)
		}
	}
	change(a, "PUT", `{"state":"unavailable","comment":"x"}`)
	b.waitStates("unavailable: shop=unavailable blog=operational")
	change(b, "PUT", `{"state":"operational","until":"`+in(time.Hour)+`"}`)
	a.waitStates("operational: shop=operational blog=operational")
	change(a, "DELETE", "")
	b.waitStates("degraded: shop=degraded blog=operational")
	if logs := b.logs.String(); !strings.Contains(logs, `msg="correction received from the cluster" product=shop state=unavailable by=alice`) {
		t.Errorf("logs: %s", logs)
	}

	// The browsers can use any instance: the key is the same.
	key := func(on *board) string {
		_, page := on.ask("GET", "/ba-status/")
		return strings.Join(regexp.MustCompile(`data-key="([^"]+)"`).FindStringSubmatch(page), " ")
	}
	waitForLong(t, "the same key", func() bool { return key(a) != "" && key(a) == key(b) })

	// The same person on both instances is told once.
	for on, email := range map[*board]string{a: "zoe@example.com", b: "ZOE@example.com"} {
		if got := on.subscribed("shop", email); got != 202 {
			t.Fatalf("status %d", got)
		}
	}
	b.subscribed("shop", "bob@example.com")
	a.waitMetric(`ba_status_subscriptions{product="shop"} 2`)
	b.waitMetric(`ba_status_subscriptions{product="shop"} 2`)
	server.fire()
	a.waitMetric(`ba_status_subscriptions{product="shop"} 0`)
	b.waitMetric(`ba_status_subscriptions{product="shop"} 0`)
	told := func(want ...string) {
		t.Helper()
		_, messages := mail.all()
		var got []string
		for _, text := range messages {
			got = append(got, strings.ToLower(regexp.MustCompile(`To: <(\S+)>`).FindStringSubmatch(text)[1]))
		}
		slices.Sort(got)
		if strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("told: %s, want %s", got, want)
		}
	}
	told("bob@example.com", "zoe@example.com")
	// Nothing is left about them on any disk.
	for _, storage := range c.storages {
		waitKept(t, storage)
		if data, _ := os.ReadFile(filepath.Join(storage, "subscriptions.json")); strings.Contains(strings.ToLower(string(data)), "example.com") {
			t.Errorf("kept: %s", data)
		}
	}

	// An instance that stops: the other one tells, and the first one does not do it again.
	server.fire(slow)
	for _, one := range c.boards {
		one.waitStates("degraded: shop=degraded blog=operational")
	}
	b.subscribed("shop", "carol@example.com")
	a.waitMetric(`ba_status_subscriptions{product="shop"} 1`)
	waitKept(t, c.storages[0], "carol@example.com")
	a.stop()
	change(b, "PUT", `{"state":"unavailable"}`)
	change(b, "DELETE", "")
	server.fire()
	b.waitMetric(`ba_status_subscriptions{product="shop"} 0`)
	change(b, "PUT", `{"state":"unavailable"}`)
	c.start(0)
	a = c.boards[0]
	a.user, a.passwd = "alice", "one"
	c.connected()
	a.waitMetric(`ba_status_subscriptions{product="shop"} 0`)
	a.waitStates("unavailable: shop=unavailable blog=operational")
	change(a, "DELETE", "")
	time.Sleep(3 * time.Second) // More than the delay of the product.
	told("bob@example.com", "carol@example.com", "zoe@example.com")
	for _, one := range c.boards {
		if logs := one.logs.String(); strings.Contains(logs, "example.com") || strings.Contains(logs, "cluster-secret") {
			t.Errorf("logs: %s", logs)
		}
	}
}

// An instance that no longer offers the emails does not take the addresses back from the others.
func TestStatusClusterForgets(t *testing.T) {
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	server.fire(fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free))
	offered := emailSettings(mail, ", require_tls: false")
	c := newStatusCluster(t, 2, func(int) string {
		return `servers: [{name: main, url: "` + server.URL + `/prefix"}]` + "\n" + twoProducts + "subscriptions:" + offered + "  browser: true\n"
	})
	c.connected()
	c.boards[0].waitStates("degraded: shop=degraded blog=operational")
	if got := c.boards[0].subscribed("shop", "alice@example.com"); got != 202 {
		t.Fatalf("status %d", got)
	}
	for i := range c.boards {
		c.boards[i].waitMetric(`ba_status_subscriptions{product="shop"} 1`)
		waitKept(t, c.storages[i], "alice@example.com")
	}
	offered = "\n  url: https://status.example.com/\n"
	for i := range c.boards {
		c.boards[i].stop()
		c.start(i)
		c.connected()
		time.Sleep(1500 * time.Millisecond) // More than the time to save what the others give.
		waitKept(t, c.storages[i])
		c.boards[i].waitMetric(`ba_status_subscriptions{product="shop"} 0`)
	}
	server.fire()
	for _, b := range c.boards {
		b.waitStates("operational: shop=operational blog=operational")
	}
	time.Sleep(2500 * time.Millisecond) // More than the delay of the product.
	if _, messages := mail.all(); len(messages) != 0 {
		t.Errorf("messages: %s", messages)
	}
}

// The next instance tells the subscribers if the first one cannot.
func TestStatusClusterFailingInstance(t *testing.T) {
	t.Parallel()
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	server.fire(fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free))
	c := newStatusCluster(t, 2, func(int) string {
		return `servers: [{name: main, url: "` + server.URL + `/prefix"}]` + "\n" + twoProducts + "subscriptions:" + emailSettings(mail, ", require_tls: false")
	})
	c.connected()
	first := 0
	if strings.Contains(c.boards[1].metrics(), "ba_status_cluster_position 0\n") {
		first = 1
	}
	mail.mu.Lock()
	mail.answers["MAIL"] = "554 no once" // The first instance is the first to try.
	mail.mu.Unlock()
	c.boards[first].waitStates("degraded: shop=degraded blog=operational")
	if got := c.boards[first].subscribed("shop", "alice@example.com"); got != 202 {
		t.Fatalf("status %d", got)
	}
	c.boards[1-first].waitMetric(`ba_status_subscriptions{product="shop"} 1`)
	server.fire()
	c.boards[first].waitMetric(`ba_status_subscription_messages_total{result="failed"} 1`)
	start := time.Now()
	for time.Since(start) < 40*time.Second && len(second(mail.all())) == 0 {
		time.Sleep(200 * time.Millisecond)
	}
	if messages := second(mail.all()); len(messages) != 1 {
		t.Errorf("messages: %s", messages)
	}
	c.boards[first].waitMetric(`ba_status_subscriptions{product="shop"} 0`)
	c.boards[1-first].waitMetric(`ba_status_subscription_messages_total{result="sent"} 1`)
}

func second[A, B any](_ A, b B) B { return b }

func TestStatusClusterAccess(t *testing.T) {
	server := newFakeServer(t, "[]")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"id":"bealerted"}`) }))
	defer other.Close()
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("cluster-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := func(peers string) string {
		return `servers: [{name: main, url: "` + server.URL + `/prefix"}]
cluster: {peers: [` + peers + `], token_file: ` + token + ", peer_timeout: 1s}\n" + twoProducts
	}
	b := startProgram(t, status.Run, config("'"+other.URL+"'"), `, allowed_hosts: [status.example.com], basic_auth_users: {bob: "`+hashed(t, "two")+`"}`)
	const path = "/api/cluster/v1/changes"
	for authorization, want := range map[string]int{"": 401, "Bearer x": 401, "Bearer cluster-secret": 200} {
		// The other instances use the name that they know.
		response, body := b.ask("GET", path, "Authorization", authorization, "Host", "ba-status-1.internal")
		if response.StatusCode != want {
			t.Errorf("%q: status %d: %s", authorization, response.StatusCode, body)
		}
	}
	if response, _ := b.ask("GET", path+"?known=x&seq=a", "Authorization", "Bearer cluster-secret"); response.StatusCode != 200 {
		t.Errorf("another state: status %d", response.StatusCode)
	}
	waitForLong(t, "the refusal", func() bool { return strings.Contains(b.logs.String(), "the server is an instance of another program") })
	b.configure(config("'http://localhost:1'"), `, allowed_hosts: [status.example.com], basic_auth_users: {bob: "`+hashed(t, "two")+`"}`)
	b.reloadFails("a restart is needed to change cluster")

	alone := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]`+"\n"+twoProducts)
	if response, _ := alone.ask("GET", path); response.StatusCode != 404 {
		t.Errorf("no cluster: status %d", response.StatusCode)
	}

	file := filepath.Join(t.TempDir(), "c.yml")
	for cluster, want := range map[string]string{
		"{peers: ['http://b:1']}":                                     "token_file is required in cluster",
		"{peers: ['http://b:1'], token_file: gone}":                   "gone",
		"{token_file: " + token + "}":                                 "peers is required in cluster",
		"{peers: ['b:1'], token_file: " + token + "}":                 "want an address such as http://ba-status-2:8884",
		"{peers: ['http://b:1'], token_file: " + token + ", port: 1}": `unknown field "port" in cluster`,
		"{peers: ['http://b:1'], token_file: " + token + "}":          "",
	} {
		content := "servers: [{name: a, url: 'http://a'}]\n" + twoProducts + "cluster: " + cluster + "\n"
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, _ := baStatus(t.Context(), logs, "check", "--config", file)
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) {
			t.Errorf("%s: code %d, want %q: %s", cluster, code, want, logs)
		}
	}
}
