package test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

const subscriptionsPath = "/ba-status/subscriptions"

// subscribed sends a subscription by email, and returns the status.
func (b *board) subscribed(product, email string) int {
	b.t.Helper()
	return b.status(nil, "POST", subscriptionsPath, `{"product":"`+product+`","email":"`+email+`"}`)
}

// waitKept waits until the storage has exactly the addresses.
func waitKept(t *testing.T, storage string, want ...string) {
	t.Helper()
	got := ""
	waitFor(t, "the subscriptions "+strings.Join(want, ", "), func() bool {
		data, _ := os.ReadFile(filepath.Join(storage, "subscriptions.json"))
		got = string(data)
		if strings.Count(got, `"product":`) != len(want) {
			return false
		}
		for _, address := range want {
			if !strings.Contains(got, `"`+address+`"`) {
				return false
			}
		}
		return true
	})
}

const twoProducts = `products:
  - {name: shop, title: Boutique été, delay: 1s, degraded: [{matchers: [alertname="Slow"]}]}
  - {name: blog, delay: 1s, degraded: [{matchers: [alertname="Late"]}]}
`

func emailSettings(mail *mailServer, more string) string {
	return `
  url: https://status.example.com/
  email: {smarthost: "` + mail.address + `", from: "Équipe <status@example.com>", tls: {ca_file: ` + mail.caFile + `}` + more + "}\n"
}

func TestStatusSubscriptionsByEmail(t *testing.T) {
	const old = "2026-01-01T10:00:00Z"
	slow, late := fakeAlert(`{"alertname":"Slow"}`, old, free), fakeAlert(`{"alertname":"Late"}`, old, free)
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false, "STARTTLS")
	server.fire(slow, late)
	storage := filepath.Join(t.TempDir(), "kept")
	config := `servers: [{name: main, url: "` + server.URL + `/prefix"}]
storage_path: ` + storage + "\n" + twoProducts + "subscriptions:" + emailSettings(mail, `, username: bot, password: secret`) + "  max: 3\n"
	b := startProgram(t, status.Run, config)
	b.waitStates("degraded: shop=degraded blog=degraded")
	if _, page := b.ask("GET", "/ba-status/"); strings.Count(page, `class="subscribe"`) != 2 || !strings.Contains(page, `type="email"`) || strings.Contains(page, "subscribe-browser") {
		t.Errorf("page: %s", page)
	}

	for body, want := range map[string]int{
		`{`:                                400,
		`{"product":"shop"}`:               400,
		`{"product":"shop","email":"a"}`:   400,
		`{"product":"shop","email":"a@b"}`: 400,
		`{"product":"shop","email":"a@b.c, d@e.f"}`:                                                         400,
		`{"product":"shop","email":"A <a@b.c>"}`:                                                            400,
		`{"product":"shop","email":"a@b.c\r\nBcc: d@e.f"}`:                                                  400,
		`{"product":"shop","email":"` + strings.Repeat("a", 60) + "@" + strings.Repeat("b.", 100) + `com"}`: 400,
		`{"product":"shop","push":{"endpoint":"https://fcm.googleapis.com/x"}}`:                             400, // Not offered.
		`{"product":"gone","email":"a@example.com"}`:                                                        404,
	} {
		if got := b.status(nil, "POST", subscriptionsPath, body); got != want {
			t.Errorf("%.80s: status %d, want %d", body, got, want)
		}
	}
	// Twice the same person, then too many.
	for _, email := range []string{"alice@example.com", "ALICE@example.com", "bob@example.com", "carol@example.com"} {
		if got := b.subscribed("shop", email); got != 202 {
			t.Errorf("%s: status %d", email, got)
		}
	}
	if got := b.subscribed("shop", "dave@example.com"); got != 503 {
		t.Errorf("too many: status %d", got)
	}
	// Another answer would tell that this address is there.
	if got := b.subscribed("shop", "bob@example.com"); got != 503 {
		t.Errorf("too many, for someone who waits: status %d", got)
	}
	if got := b.subscribed("blog", "alice@example.com"); got != 202 {
		t.Errorf("another product: status %d", got)
	}
	waitKept(t, storage, "ALICE@example.com", "bob@example.com", "carol@example.com", "alice@example.com")
	if info, err := os.Stat(filepath.Join(storage, "subscriptions.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("file: %v %v", info, err)
	}
	if _, metrics := b.ask("GET", "/metrics"); !strings.Contains(metrics, `ba_status_subscriptions{product="shop"} 3`) {
		t.Errorf("metrics: %s", metrics)
	}

	// Only those of the product that works again are told, one by one. One address is wrong.
	mail.mu.Lock()
	mail.answers["RCPT"] = "550 5.1.1 <x@example.com>: unknown once"
	mail.mu.Unlock()
	server.fire(late)
	b.waitStates("degraded: shop=operational blog=degraded")
	if got := b.subscribed("shop", "dave@example.com"); got != 409 {
		t.Errorf("it works: status %d", got)
	}
	waitKept(t, storage, "alice@example.com")
	commands, messages := mail.all()
	if len(messages) != 2 || !strings.Contains(commands, "STARTTLS") || !strings.Contains(commands, "= secret") && !strings.Contains(commands, "AUTH PLAIN") {
		t.Fatalf("%d messages: %s", len(messages), commands)
	}
	for _, text := range messages {
		if strings.Count(text, "@example.com") != 3 { // The sender, the message id and one customer.
			t.Errorf("addresses: %s", text)
		}
		for _, want := range []string{
			"Subject: =?utf-8?q?Boutique_=C3=A9t=C3=A9_works_again?=\r\n", "From: =?utf-8?q?=C3=89quipe?= <status@example.com>\r\n", "Auto-Submitted: auto-generated\r\n",
			"\r\n\r\nBoutique =C3=A9t=C3=A9 works again\r\nhttps://status.example.com/\r\n\r\nYou asked",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("the message has no %q: %s", want, text)
			}
		}
	}
	waitFor(t, "the log", func() bool { return strings.Contains(b.logs.String(), `product=shop count=2`) })

	// The next problem is another one: they must ask again.
	server.fire(slow, late)
	b.waitStates("degraded: shop=degraded blog=degraded")
	server.fire()
	waitKept(t, storage)
	if _, messages := mail.all(); len(messages) != 3 || !strings.Contains(messages[2], "To: <alice@example.com>\r\n") || !strings.Contains(messages[2], "Subject: blog works again\r\n") {
		t.Errorf("messages: %s", messages)
	}
	if _, metrics := b.ask("GET", "/metrics"); !strings.Contains(metrics, `ba_status_subscription_messages_total{result="sent"} 3`) || !strings.Contains(metrics, `ba_status_subscription_messages_total{result="failed"} 1`) {
		t.Errorf("metrics: %s", metrics)
	}
	for _, secret := range []string{"alice@", "x@example.com", "secret"} {
		if strings.Contains(b.logs.String(), secret) {
			t.Errorf("the log has %s: %s", secret, b.logs)
		}
	}
}

// A problem that comes back at once, or a server that stops, is not the end.
func TestStatusSubscriptionsTooEarly(t *testing.T) {
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	slow := func(since time.Duration) { server.fire(fakeAlert(`{"alertname":"Slow"}`, before(since), free)) }
	slow(time.Hour)
	storage := filepath.Join(t.TempDir(), "kept")
	b := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
storage_path: `+storage+`
products: [{name: shop, delay: 3s, degraded: [{matchers: [alertname="Slow"]}]}]
subscriptions:`+emailSettings(mail, ", require_tls: false"))
	b.waitStates("degraded: shop=degraded")
	if got := b.subscribed("shop", "alice@example.com"); got != 202 {
		t.Fatalf("status %d", got)
	}
	none := func(what string) {
		t.Helper()
		if _, messages := mail.all(); len(messages) != 0 {
			t.Fatalf("%s: %s", what, messages)
		}
	}
	server.fire()
	b.waitStates("operational: shop=operational")
	time.Sleep(1500 * time.Millisecond)
	slow(0) // The page waits for the delay before it shows this one.
	time.Sleep(2500 * time.Millisecond)
	none("the problem is back")
	end := time.Now()
	server.fire()
	// Leave the full polling budget for the refresh, sender tick and storage write.
	// Check the actual delivery time so the wait cannot hide an early message.
	const delay = 3 * time.Second
	time.Sleep(delay)
	waitKept(t, storage)
	mail.mu.Lock()
	first, count := mail.firstReceived, len(mail.messages)
	mail.mu.Unlock()
	if count != 1 {
		t.Fatalf("got %d recovery messages, want one", count)
	}
	if after := first.Sub(end); after < delay {
		t.Errorf("told after %s", after)
	}
}

func TestStatusSubscriptionsFailures(t *testing.T) {
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	slow := fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free)
	server.fire(slow)
	storage := filepath.Join(t.TempDir(), "kept")
	config := `servers: [{name: main, url: "` + server.URL + `/prefix"}]
storage_path: ` + storage + "\n" + twoProducts
	offered := config + "subscriptions:" + emailSettings(mail, ", require_tls: false")
	mail.answers["MAIL"] = "554 5.7.1 <status@example.com> not allowed once" // Not the fault of the customers.

	t.Run("a server that refuses all", func(t *testing.T) {
		b := startProgram(t, status.Run, offered)
		b.waitStates("degraded: shop=degraded blog=operational")
		for _, email := range []string{"alice@example.com", "bob@example.com"} {
			if got := b.subscribed("shop", email); got != 202 {
				t.Fatalf("status %d", got)
			}
		}
		server.fire()
		waitFor(t, "the failure", func() bool { return strings.Contains(b.logs.String(), "messages to the subscribers failed") })
		if logs := b.logs.String(); !strings.Contains(logs, "sender refused: 554") || strings.Contains(logs, "@example.com") {
			t.Errorf("logs: %s", logs)
		}
		waitFor(t, "the first message", func() bool {
			data, _ := os.ReadFile(filepath.Join(storage, "subscriptions.json"))
			return strings.Contains(string(data), `"failures":1`)
		})
	})
	t.Run("told after a restart", func(t *testing.T) {
		b := startProgram(t, status.Run, offered)
		waitKept(t, storage)
		_, messages := mail.all()
		seen := map[string]bool{}
		for _, text := range messages {
			seen[regexp.MustCompile(`To: \S+`).FindString(text)] = true
		}
		if len(messages) != 2 || len(seen) != 2 {
			t.Errorf("messages: %s", messages)
		}

		// Without the product or the channel, the address has no use any more.
		server.fire(slow)
		b.waitStates("degraded: shop=degraded blog=operational")
		b.subscribed("shop", "carol@example.com")
		waitKept(t, storage, "carol@example.com")
		b.configure(config)
		b.reload()
		waitKept(t, storage)
		if got := b.subscribed("shop", "carol@example.com"); got != 404 {
			t.Errorf("not offered: status %d", got)
		}
		if _, page := b.ask("GET", "/ba-status/"); strings.Contains(page, "subscribe") {
			t.Error("the page still offers it")
		}
		b.configure(offered)
		b.reload()
		b.waitStates("degraded: shop=degraded blog=operational")

		// Nothing is kept if the disk refuses.
		if err := os.Mkdir(filepath.Join(storage, "subscriptions.json.tmp"), 0o700); err != nil {
			t.Fatal(err)
		}
		if got := b.subscribed("shop", "dave@example.com"); got != 503 {
			t.Errorf("not saved: status %d", got)
		}
		if _, metrics := b.ask("GET", "/metrics"); !strings.Contains(metrics, `ba_status_subscriptions{product="shop"} 0`) {
			t.Errorf("metrics: %s", metrics)
		}
	})
}

// An email that may have arrived is not sent again.
func TestStatusSubscriptionsUnknown(t *testing.T) {
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	mail.cut = true
	server.fire(fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free))
	storage := filepath.Join(t.TempDir(), "kept")
	b := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
storage_path: `+storage+"\n"+twoProducts+"subscriptions:"+emailSettings(mail, ", require_tls: false"))
	b.waitStates("degraded: shop=degraded blog=operational")
	if got := b.subscribed("shop", "alice@example.com"); got != 202 {
		t.Fatalf("status %d", got)
	}
	server.fire()
	waitKept(t, storage)
	b.waitMetric(`ba_status_subscription_messages_total{result="unknown"} 1`)
	if _, messages := mail.all(); len(messages) != 1 {
		t.Errorf("messages: %s", messages)
	}
	waitFor(t, "the log", func() bool { return strings.Contains(b.logs.String(), "maybe_received=1") })
}

// Who asks again while the message of the previous problem is sent waits for the end of the new one.
func TestStatusSubscriptionsAgain(t *testing.T) {
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	mail.slow = make(chan struct{})
	answer := sync.OnceFunc(func() { close(mail.slow) })
	t.Cleanup(answer)
	slow := fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free)
	server.fire(slow)
	storage := filepath.Join(t.TempDir(), "kept")
	b := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
storage_path: `+storage+"\n"+twoProducts+"subscriptions:"+emailSettings(mail, ", require_tls: false"))
	for i := range 2 {
		b.waitStates("degraded: shop=degraded blog=operational")
		if got := b.subscribed("shop", "alice@example.com"); got != 202 {
			t.Fatalf("status %d", got)
		}
		if i == 1 {
			answer()
			b.waitMetric(`ba_status_subscription_messages_total{result="sent"} 1`)
			b.waitMetric(`ba_status_subscriptions{product="shop"} 1`)
		}
		server.fire()
		waitForLong(t, "the message", func() bool { return len(second(mail.all())) == i+1 })
		if i == 0 {
			server.fire(slow)
		}
	}
	waitKept(t, storage)
}

func TestStatusSubscriptionsInBrowser(t *testing.T) {
	service := newPushService(t)
	server := newFakeServer(t, "[]")
	server.fire(fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free))
	storage := filepath.Join(t.TempDir(), "kept")
	b := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
storage_path: `+storage+`
page: {title: Example, texts: {works_again: "{product} remarche"}}
`+twoProducts+`subscriptions: {url: "https://status.example.com/", browser: true}
`)
	b.waitStates("degraded: shop=degraded blog=operational")
	_, page := b.ask("GET", "/ba-status/")
	key := regexp.MustCompile(`data-key="([^"]+)"`).FindStringSubmatch(page)
	if key == nil || strings.Contains(page, `type="email"`) {
		t.Fatalf("page: %s", page)
	}
	response, _ := b.ask("GET", "/ba-status/push.js")
	if response.StatusCode != 200 || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/javascript") {
		t.Errorf("push.js: %v", response)
	}
	browser := newPushBrowser(t)
	subscribe := func(endpoint string) int {
		body, err := json.Marshal(map[string]any{"product": "shop", "push": browser.subscription(endpoint)})
		if err != nil {
			t.Fatal(err)
		}
		return b.status(nil, "POST", subscriptionsPath, string(body))
	}
	service.answer("/gone", http.StatusGone)
	for endpoint, want := range map[string]int{
		"https://updates.push.services.mozilla.com/one": 202, "https://fcm.googleapis.com/gone": 202, "https://127.0.0.1/x": 400,
	} {
		if got := subscribe(endpoint); got != want {
			t.Errorf("%s: status %d, want %d", endpoint, got, want)
		}
	}
	if got := b.subscribed("shop", "alice@example.com"); got != 400 {
		t.Errorf("no email: status %d", got)
	}
	server.fire()
	waitKept(t, storage)
	requests, bodies := service.all()
	if len(requests) != 2 {
		t.Fatalf("%d requests", len(requests))
	}
	for i, r := range requests {
		checkVAPID(t, r, key[1], "https://status.example.com/")
		got, err := browser.decrypt(bodies[i])
		if want := `{"body":"Example","title":"Boutique été remarche","url":"https://status.example.com/"}`; err != nil || got != want {
			t.Errorf("received: %s, %v", got, err)
		}
	}
	if logs := b.logs.String(); strings.Contains(logs, "failed") || strings.Contains(logs, "/gone") {
		t.Errorf("logs: %s", logs)
	}
	// The browsers know the key: a restart keeps it.
	again, err := os.ReadFile(filepath.Join(storage, "subscriptions.json"))
	if err != nil || !strings.Contains(string(again), `"key":"`) {
		t.Errorf("no key: %s, %v", again, err)
	}
}

// What protects the page protects the subscriptions.
func TestStatusSubscriptionsPrivate(t *testing.T) {
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	server.fire(fakeAlert(`{"alertname":"Slow"}`, "2026-01-01T10:00:00Z", free))
	b := startProgram(t, status.Run, `servers: [{name: main, url: "`+server.URL+`/prefix"}]
page: {public: false}
accounts: {users: [{name: bob, password_hash: "`+hashed(t, "two")+`"}]}
`+twoProducts+"subscriptions:"+emailSettings(mail, ""))
	const body = `{"product":"shop","email":"alice@example.com"}`
	if got := b.status(nil, "POST", subscriptionsPath, body); got != 401 {
		t.Errorf("status %d", got)
	}
	bob := b.statusLogin("bob", "two")
	waitFor(t, "the state", func() bool { return b.status(bob, "POST", subscriptionsPath, body) == 202 })
	request, err := http.NewRequestWithContext(t.Context(), "POST", b.url+subscriptionsPath, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.AddCookie(bob)
	request.Header.Set("Origin", "https://evil.example")
	response, err := b.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	if _ = response.Body.Close(); response.StatusCode != 403 {
		t.Errorf("another site: status %d", response.StatusCode)
	}
}

func TestStatusSubscriptionsConfiguration(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "c.yml")
	if err := os.WriteFile(filepath.Join(directory, "password.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const url, email = "url: 'https://s.example/', ", "smarthost: 'mail:25', from: a@b.c"
	for settings, want := range map[string]string{
		url + "browser: true":                                                    "",
		"url: 'http://localhost:1/', browser: true":                              "",
		url + "email: {" + email + ", username: u, password_file: password.txt}": "",
		"browser: true":                                                  "url is required",
		url + "max: 3":                                                   "email or browser is required",
		url + "browser: true, max: 0":                                    "max must be from 1 to 10000",
		"url: 'http://s.example/', browser: true":                        "browser needs a page with https",
		"url: s.example, browser: true":                                  "invalid url",
		url + "email: {smarthost: mail, from: a@b.c}":                    "invalid smarthost, want host:port",
		url + "email: {smarthost: 'mail:25'}":                            "from is required",
		url + "email: {smarthost: 'mail:25', from: a}":                   "invalid from",
		url + "email: {" + email + ", username: u}":                      "username needs password",
		url + "email: {" + email + ", password: p}":                      "username needs password",
		url + "email: {" + email + ", username: u, password_file: gone}": "gone",
		url + "email: {" + email + ", tls: {ca_file: gone}}":             "gone",
		url + "email: {" + email + ", tls: {cert_file: c}}":              "cert_file and key_file must be set together",
		url + "email: {" + email + ", port: 1}":                          `unknown field "port" in email`,
	} {
		content := "servers: [{name: a, url: 'http://a'}]\n" + twoProducts + "subscriptions: {" + settings + "}\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, _ := baStatus(t.Context(), logs, "check", "--config", path)
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) {
			t.Errorf("%s: code %d, want %q: %s", settings, code, want, logs)
		}
	}
	for text, want := range map[string]string{
		"subscribed: ok": "subscribed must have {product} once", "works_again: '{product} {product}'": "works_again must have {product} once", "message: '{product}'": "message has no product",
	} {
		content := "servers: [{name: a, url: 'http://a'}]\n" + twoProducts + "page: {texts: {" + text + "}}\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		if code, _ := baStatus(t.Context(), logs, "check", "--config", path); code != 1 || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: %s", text, logs)
		}
	}
}
