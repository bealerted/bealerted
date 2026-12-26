package test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/status"
)

func TestStatusDependencies(t *testing.T) {
	const old, older = "2026-01-02T10:00:00Z", "2026-01-01T10:00:00Z"
	down, slow := fakeAlert(`{"alertname":"DiskDown"}`, old, free), fakeAlert(`{"alertname":"DiskSlow"}`, old, free)
	server, other := newFakeServer(t, "[]"), newFakeServer(t, "[]")
	storage := filepath.Join(t.TempDir(), "kept")
	// They are declared before those that they need.
	config := `servers: [{name: main, url: "` + server.URL + `/prefix"}, {name: other, url: "` + other.URL + `/prefix"}]
storage_path: ` + storage + `
accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}]}
products:
  - {name: site, depends_on: [{product: pay}, {product: base}]}
  - {name: pay, title: Payments, depends_on: [{product: base}], degraded: [{matchers: [alertname="PaySlow"]}], servers: [main]}
  - {name: blog, depends_on: [{product: base, if_unavailable: degraded, if_degraded: operational}]}
  - {name: base, title: Secret base, internal: true, servers: [main], delay: 1s, unavailable: [{matchers: [alertname="DiskDown"]}], degraded: [{matchers: [alertname="DiskSlow"]}]}
  - {name: alone, delay: 0, servers: [main], degraded: [{matchers: [alertname="Alone"]}]}
`
	b := startProgram(t, status.Run, config)
	alice := b.statusLogin("alice", "one")
	const fine = "operational: site=operational pay=operational blog=operational alone=operational"
	b.waitStates(fine)
	for _, c := range []struct {
		want   string
		alerts []string
		causes map[string]string
	}{
		{"unavailable: site=unavailable pay=unavailable blog=degraded alone=operational", []string{down, slow}, map[string]string{
			"base": "alert DiskDown", "pay": "product base: alert DiskDown", "blog": "product base: alert DiskDown", "site": "product pay: product base: alert DiskDown", "alone": "",
		}},
		{"degraded: site=degraded pay=degraded blog=operational alone=operational", []string{slow}, map[string]string{"base": "alert DiskSlow", "blog": ""}},
		// The oldest cause of the same state is told, and the worst state wins.
		{"degraded: site=degraded pay=degraded blog=operational alone=operational", []string{slow, fakeAlert(`{"alertname":"PaySlow"}`, older, free)}, map[string]string{"pay": "alert PaySlow", "site": "product pay: alert PaySlow"}},
		{"unavailable: site=unavailable pay=unavailable blog=degraded alone=operational", []string{down, fakeAlert(`{"alertname":"PaySlow"}`, older, free)}, map[string]string{"pay": "product base: alert DiskDown"}},
		// Nothing goes from a product to those that it needs.
		{"degraded: site=degraded pay=degraded blog=operational alone=operational", []string{fakeAlert(`{"alertname":"PaySlow"}`, old, free)}, map[string]string{"base": ""}},
		{fine, nil, map[string]string{"site": ""}},
		// Only the state of the internal product changes for a while: the delay is its own, not the five
		// minutes of the others.
		{"unavailable: site=unavailable pay=unavailable blog=degraded alone=operational", []string{fakeAlert(`{"alertname":"DiskDown"}`, before(0), free)}, nil},
	} {
		server.fire(c.alerts...)
		b.waitStates(c.want)
		for name, want := range c.causes {
			waitFor(t, c.want+": "+name+" because of "+want, func() bool {
				got := b.team(alice)[name]
				return got.Cause == want && got.Internal == (name == "base")
			})
		}
	}

	// The customers never know that there is a base.
	server.fire(down)
	waitFor(t, "the old alert", func() bool {
		v := b.products()
		return v.Products[1].Since.Format(time.RFC3339) == old && v.Products[2].Since.Format(time.RFC3339) == old
	})
	for _, path := range []string{"/ba-status/", statusAPI + "status"} {
		if _, body := b.ask("GET", path); strings.Contains(strings.ToLower(body), "base") || !strings.Contains(body, "Payments") {
			t.Errorf("%s = %s", path, body)
		}
	}
	if !strings.Contains(b.logs.String(), `product=blog before=operational after=degraded cause="product base: alert DiskDown"`) {
		t.Errorf("logs = %s", b.logs)
	}

	// The correction of a product is followed too, and the one of a product that follows it wins.
	correct := func(product, body string) {
		t.Helper()
		if got := b.status(alice, "PUT", statusAPI+"corrections/"+product, body); got != 200 {
			t.Fatalf("status %d", got)
		}
	}
	correct("base", `{"state":"degraded"}`)
	if got := b.productStates(); got != "degraded: site=degraded pay=degraded blog=operational alone=operational" {
		t.Error(got)
	}
	if got := b.team(alice)["pay"]; got.Cause != "product base: correction by alice" || got.Correction != nil {
		t.Errorf("pay = %+v", got)
	}
	correct("pay", `{"state":"operational","until":"`+in(time.Hour)+`"}`)
	if got := b.productStates(); got != "degraded: site=degraded pay=operational blog=operational alone=operational" {
		t.Error(got)
	}
	correct("base", `{"state":"operational","until":"`+in(time.Hour)+`"}`)
	if got := b.productStates(); got != fine {
		t.Error(got)
	}
	for _, product := range []string{"base", "pay"} {
		if got := b.status(alice, "DELETE", statusAPI+"corrections/"+product, ""); got != 200 {
			t.Errorf("status %d", got)
		}
	}
	b.waitStates("unavailable: site=unavailable pay=unavailable blog=degraded alone=operational")

	// The outage of a server that a product and those that it needs do not use changes nothing. For
	// the others, what is unknown stays so, even behind a problem that does not count.
	server.fire()
	b.waitStates(fine)
	other.status.Store(500)
	time.Sleep(1500 * time.Millisecond)
	if got := b.productStates(); got != fine {
		t.Error(got)
	}
	server.fire(slow)
	b.waitStates("degraded: site=degraded pay=degraded blog=operational alone=operational")
	server.status.Store(500)
	b.waitStates("degraded: site=degraded pay=degraded blog=unknown alone=unknown")
	if got := b.team(alice)["blog"]; got.Cause != "product base: server main" {
		t.Errorf("blog = %+v", got)
	}
}

func TestStatusDependencySubscriptions(t *testing.T) {
	alert := func(name string, ago time.Duration) string {
		return fakeAlert(`{"alertname":"`+name+`"}`, before(ago), free)
	}
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	server.fire(alert("Down", time.Hour))
	storage := filepath.Join(t.TempDir(), "kept")
	config := func(internal string) string {
		return `servers: [{name: main, url: "` + server.URL + `/prefix"}]
storage_path: ` + storage + `
products:
  - {name: shop, delay: 1s, depends_on: [{product: base, if_degraded: operational}]}
  - {name: base, delay: 1h, internal: ` + internal + `, unavailable: [{matchers: [alertname="Down"]}], degraded: [{matchers: [alertname="Slow"]}]}
subscriptions:` + emailSettings(mail, ", require_tls: false")
	}
	b := startProgram(t, status.Run, config("true"))
	b.waitStates("unavailable: shop=unavailable")
	// The answer is the one for a product that does not exist.
	if got, gone := b.subscribed("base", "alice@example.com"), b.subscribed("gone", "alice@example.com"); got != 404 || gone != 404 {
		t.Errorf("status %d and %d", got, gone)
	}
	if got := b.subscribed("shop", "alice@example.com"); got != 202 {
		t.Fatalf("status %d", got)
	}
	if metrics := b.metrics(); strings.Contains(metrics, `product="base"`) || !strings.Contains(metrics, `ba_status_subscriptions{product="shop"} 1`) {
		t.Errorf("metrics = %s", metrics)
	}
	// The base may be broken again: nobody is told yet, although the page says that the shop works.
	server.fire(alert("Down", time.Minute))
	b.waitStates("operational: shop=operational")
	time.Sleep(2500 * time.Millisecond)
	if _, messages := mail.all(); len(messages) != 0 {
		t.Fatalf("told too early: %s", messages)
	}
	// This problem of the base does not count for the shop.
	server.fire(alert("Slow", time.Minute))
	waitKept(t, storage)
	if _, messages := mail.all(); len(messages) != 1 || !strings.Contains(messages[0], "shop") || strings.Contains(messages[0], "base") {
		t.Errorf("messages = %s", messages)
	}

	// Those who wait for a product that becomes internal are forgotten.
	b.configure(config("false"))
	b.reload()
	server.fire(alert("Down", 2*time.Hour))
	b.waitStates("unavailable: shop=unavailable base=unavailable")
	if got := b.subscribed("base", "bob@example.com"); got != 202 {
		t.Fatalf("status %d", got)
	}
	waitKept(t, storage, "bob@example.com")
	b.configure(config("true"))
	b.reload()
	waitKept(t, storage)
}

func TestStatusDependencyCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.yml")
	const when = ", degraded: [{matchers: [c=d]}]"
	for products, want := range map[string]string{
		"{name: a, depends_on: [{product: b}]}, {name: b" + when + "}":                                                                     "",
		"{name: a, depends_on: [{product: b, if_unavailable: degraded, if_degraded: operational}]}, {name: b, internal: true" + when + "}": "",
		// Several ways to the same product are not a loop.
		"{name: a, depends_on: [{product: b}, {product: c}]}, {name: b, depends_on: [{product: c}]}, {name: c" + when + "}": "",
		"{name: a, depends_on: [{product: a}]}": "in a loop: a → a",
		"{name: z, depends_on: [{product: a}]}, {name: a, depends_on: [{product: b}]}, {name: b, depends_on: [{product: c}]}, {name: c, depends_on: [{product: a}]" + when + "}": "in a loop: a → b → c → a",
		"{name: a, depends_on: [{product: b}]}": `product "a" depends on "b", which is not in products`,
		"{name: a, depends_on: [{}]}":           "product is required",
		"{name: a, depends_on: [b]}":            "depends_on must be a mapping",
		"{name: a, depends_on: b}":              "depends_on must be a list",
		"{name: a, depends_on: []}":             "depends_on is required",
		"{name: a, depends_on: [{product: b}, {product: b}]}, {name: b" + when + "}":                                       `product "b" is in depends_on twice`,
		"{name: a, depends_on: [{product: b, if_unavailable: operational}]}, {name: b" + when + "}":                        "invalid if_unavailable",
		"{name: a, depends_on: [{product: b, if_degraded: unknown}]}, {name: b" + when + "}":                               "invalid if_degraded",
		"{name: a, depends_on: [{product: b, if_unavailable: degraded, if_degraded: unavailable}]}, {name: b" + when + "}": "must not be worse",
		"{name: a, internal: true" + when + "}":                                                                            "all the products are internal",
	} {
		if err := os.WriteFile(path, []byte("servers: [{name: a, url: 'http://a'}]\nproducts: ["+products+"]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		if code, stdout := baStatus(t.Context(), logs, "check", "--config", path); (code == 0) != (want == "") || !strings.Contains(logs.String(), want) {
			t.Errorf("%s: code %d, %s%s", products, code, stdout, logs)
		}
	}
}
