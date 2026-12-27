package test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/status"
)

const pagesAPI = statusAPI + "pages/"

// severalPages has a page at the root for the blog, one for acme and one for globex, which share the shop.
func severalPages(server *fakeServer, root, more string) string {
	return `servers: [{name: a, url: "` + server.URL + `/prefix"}]
products:
  - {name: shop, title: The shop, delay: 0s, degraded: [{matchers: [alertname="Slow"]}]}
  - {name: blog, title: The blog, delay: 0s, degraded: [{matchers: [alertname="Late"]}]}
  - {name: vault, title: The vault, delay: 0s, unavailable: [{matchers: [alertname="Locked"]}]}
  - {name: base, internal: true, degraded: [{matchers: [alertname="Never"]}]}
` + root + `pages:
  - {name: acme, title: Acme status, products: [vault, shop], url: "https://status.acme.example/", texts: {some_degraded: Acme is slow}` + more + `}
  - {name: globex, title: Globex status, products: [shop], url: "https://status.globex.example/", language: fr, time_zone: Asia/Tokyo}
`
}

func (b *board) pageView(address string) status.View {
	b.t.Helper()
	response, body := b.ask("GET", address)
	var v status.View
	if err := json.Unmarshal([]byte(body), &v); err != nil || response.StatusCode != 200 {
		b.t.Fatalf("%s: status %d, %v: %s", address, response.StatusCode, err, body)
	}
	return v
}

// same writes an answer without what changes at each request.
func same(response *http.Response, body string) string {
	headers := response.Header.Clone()
	headers.Del("Date")
	return fmt.Sprint(response.StatusCode, headers, body)
}

func TestStatusPages(t *testing.T) {
	const old = "2026-01-01T10:00:00Z"
	server := newFakeServer(t, "[]")
	incidents, _ := newPublished(t, `{"incidents":[{"id":1,"title":"Outage of the south","status":"monitoring","messages":[{"at":"2026-01-01T10:00:00Z","status":"monitoring","text":"We look"}]}],"maintenances":[]}`)
	const root = "page: {title: Everyone, products: [blog], texts: {some_degraded: A bit slow, operational: Fine}}\n"
	b := startProgram(t, status.Run, strings.Replace(severalPages(server, root, ""), "language: fr", "language: fr, incidents: true", 1)+"incidents: {url: '"+incidents+"'}\n")
	server.fire(fakeAlert(`{"alertname":"Slow"}`, old, free))
	waitFor(t, "the alert", func() bool { return b.pageView(pagesAPI+"acme/status").State == "degraded" })
	waitFor(t, "the incident", func() bool { return len(b.pageView(pagesAPI+"globex/status").Incidents) == 1 })

	// The state is the one of the products of the page, in its order.
	line := func(v status.View) string {
		text := v.Title + " " + v.State
		for _, p := range v.Products {
			text += " " + p.Name + "=" + p.State
		}
		return fmt.Sprint(text, " ", len(v.Incidents), " ", v.IncidentsUnknown)
	}
	for address, want := range map[string]string{
		viewOf(""):       "Everyone operational blog=operational 1 false",
		viewOf("acme"):   "Acme status degraded vault=operational shop=degraded 0 false",
		viewOf("globex"): "Globex status degraded shop=degraded 1 false",
	} {
		if got := line(b.pageView(address)); got != want {
			t.Errorf("%s: %s, want %s", address, got, want)
		}
	}

	// Nothing of a page is about the others. Each one has what the word says.
	forbidden := map[string][]string{
		"":       {"acme", "globex", "shop", "vault"},
		"acme":   {"Everyone", "globex", "blog", "A bit slow", "Outage", "feed.xml", "The base"},
		"globex": {"Everyone", "acme", "blog", "vault", "A bit slow", "Fine"},
	}
	wanted := map[string][]string{
		"":       {"Everyone", "The blog", "Fine", "Outage of the south", `lang="en"`, "feed.xml"},
		"acme":   {"Acme status", "Acme is slow", "Fine", "The vault", `lang="en"`},
		"globex": {"Globex status", "Some products are degraded", "Outage of the south", `lang="fr"`, "feed.xml"},
	}
	for name, words := range forbidden {
		directory, api := "/ba-status/", statusAPI
		if name != "" {
			directory, api = directory+name+"/", pagesAPI+name+"/"
		}
		var all string
		for _, address := range []string{directory, api + "status", api + "history", directory + "feed.xml", directory + "maintenances.ics", directory + "status.js", directory + "gone"} {
			response, body := b.ask("GET", address)
			want := 200
			if strings.HasSuffix(address, "gone") || name == "acme" && (strings.HasSuffix(address, ".xml") || strings.HasSuffix(address, ".ics")) {
				want = 404 // Acme did not ask for the incidents.
			}
			if response.StatusCode != want {
				t.Errorf("%s: status %d, want %d", address, response.StatusCode, want)
			}
			all += fmt.Sprint(response.Header, body)
		}
		for _, word := range words {
			if strings.Contains(strings.ToLower(all), strings.ToLower(word)) {
				t.Errorf("the page %q tells %q", name, word)
			}
		}
		_, page := b.ask("GET", directory)
		for _, word := range wanted[name] {
			if !strings.Contains(page, word) {
				t.Errorf("the page %q has no %q", name, word)
			}
		}
	}
	for name, want := range map[string]string{"": "<link>http://", "globex": "<link>https://status.globex.example/</link>"} {
		if _, body := b.ask("GET", "/ba-status/"+strings.TrimPrefix(name+"/", "/")+"feed.xml"); !strings.Contains(body, want) {
			t.Errorf("feed of %q: %s", name, body)
		}
	}
	if _, body := b.ask("GET", pagesAPI+"globex/history"); !strings.Contains(body, `"timeZone":"Asia/Tokyo"`) {
		t.Errorf("history: %s", body)
	}

	// The relative addresses of the page need the slash.
	if response, _ := b.ask("GET", "/ba-status/acme"); response.Request.URL.Path != "/ba-status/acme/" || response.StatusCode != 200 {
		t.Errorf("without the slash: %s, status %d", response.Request.URL, response.StatusCode)
	}
	for _, address := range []string{"/ba-status/other", "/ba-status/other/", "/ba-status/other/feed.xml", "/ba-status/Acme/", "/ba-status/acme/team", "/ba-status/acme/acme/", pagesAPI + "other/status", pagesAPI + "acme", pagesAPI + "acme/team", pagesAPI} {
		if response, _ := b.ask("GET", address); response.StatusCode != 404 {
			t.Errorf("%s: status %d", address, response.StatusCode)
		}
	}
	if got := b.status(nil, "POST", "/ba-status/acme/subscriptions", `{}`); got != 404 {
		t.Errorf("no subscriptions: status %d", got)
	}

	// A reload adds and removes pages at once. A page that is gone never existed.
	b.configure(strings.Replace(severalPages(server, "page: {products: []}\n", ""), "name: globex", "name: initech", 1))
	b.reload()
	for address, want := range map[string]int{"/": 404, "/ba-status/": 404, statusAPI + "status": 404, statusAPI + "history": 404, "/ba-status/globex/": 404, pagesAPI + "globex/status": 404, "/ba-status/initech/": 200, "/ba-status/acme/": 200} {
		if response, body := b.ask("GET", address); response.StatusCode != want || want == 404 && strings.Contains(body, "status") {
			t.Errorf("%s: status %d, want %d: %s", address, response.StatusCode, want, body)
		}
	}
	if metrics := b.metrics(); !strings.Contains(metrics, `ba_status_availability_ratio{product="blog"}`) {
		t.Errorf("the metrics have all the products: %s", metrics)
	}
}

func viewOf(page string) string {
	if page == "" {
		return statusAPI + "status"
	}
	return pagesAPI + page + "/status"
}

// If a page needs a password, the answers do not tell which ones exist.
func TestStatusPagesPrivate(t *testing.T) {
	server := newFakeServer(t, "[]")
	users := `accounts: {users: [{name: bob, password_hash: "` + hashed(t, "two") + `"}]}` + "\n"
	const root = "page: {title: Everyone, products: [blog]}\n"
	accounts := startProgram(t, status.Run, severalPages(server, root, ", public: false")+users)
	password := startProgram(t, status.Run, severalPages(server, root, ", public: false"), `, basic_auth_users: {bob: "`+hashed(t, "two")+`"}`)
	for name, b := range map[string]*board{"accounts": accounts, "password": password} {
		for address, want := range map[string]int{
			"/ba-status/": 200, statusAPI + "status": 200, "/ba-status/globex/": 200, "/ba-status/globex": 200, "/ba-status/globex/status.css": 200, pagesAPI + "globex/status": 200, pagesAPI + "globex/history": 200,
			"/ba-status/acme/": 401, "/ba-status/acme": 401, "/ba-status/acme/feed.xml": 401, pagesAPI + "acme/status": 401, pagesAPI + "acme/history": 401, statusAPI + "team": 401,
		} {
			response, body := b.ask("GET", address)
			if response.StatusCode != want {
				t.Errorf("%s, %s: status %d, want %d", name, address, response.StatusCode, want)
			}
			if want != 401 || !strings.Contains(address, "acme") {
				continue
			}
			other, otherBody := b.ask("GET", strings.Replace(address, "acme", "other", 1))
			if got := same(other, otherBody); got != same(response, body) {
				t.Errorf("%s, %s: a page that exists answers %s, another one %s", name, address, same(response, body), got)
			}
		}
		for _, file := range []string{"status.css", "gone.css"} {
			response, body := b.ask("GET", "/ba-status/acme/"+file)
			if other, otherBody := b.ask("GET", "/ba-status/other/"+file); same(response, body) != same(other, otherBody) {
				t.Errorf("%s, %s: status %d and %d", name, file, response.StatusCode, other.StatusCode)
			}
		}
		if a, b := b.status(nil, "POST", "/ba-status/acme/subscriptions", "{}"), b.status(nil, "POST", "/ba-status/other/subscriptions", "{}"); a != 401 || b != 401 {
			t.Errorf("%s: subscriptions: status %d and %d", name, a, b)
		}
	}
	for _, b := range []*board{accounts, password} {
		b.user, b.passwd = "bob", "two"
		if got := b.pageView(pagesAPI + "acme/status").Title; got != "Acme status" {
			t.Errorf("title %q", got)
		}
		if response, _ := b.ask("GET", "/ba-status/other/"); response.StatusCode != 404 {
			t.Errorf("another page: status %d", response.StatusCode)
		}
	}

	// The team knows all the pages.
	_, body := accounts.ask("GET", statusAPI+"team")
	var team status.TeamView
	if err := json.Unmarshal([]byte(body), &team); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(team.Pages), "[{ Everyone  true operational} {acme Acme status acme/ false operational} {globex Globex status globex/ true operational}]"; got != want {
		t.Errorf("pages %s, want %s", got, want)
	}
	got := ""
	for _, p := range team.Products {
		got += fmt.Sprintf("%s%q ", p.Name, p.Pages)
	}
	if want := `shop["acme" "globex"] blog[""] vault["acme"] base[] `; got != want {
		t.Errorf("products %s, want %s", got, want)
	}
	assistant := newAssistant(t, accounts.url, "bob", "two")
	if got := assistant.call("get_public_page", map[string]any{"page": "acme"}); !strings.Contains(got, "Acme status") || strings.Contains(got, "blog") {
		t.Errorf("assistant: %s", got)
	}
	if got := assistant.call("get_availability", map[string]any{"page": "globex"}); !strings.Contains(got, "Asia/Tokyo") {
		t.Errorf("assistant: %s", got)
	}

	// Without the password, the page would be open.
	accounts.configure(severalPages(server, root, ", public: false"))
	accounts.reloadFails("nothing asks for a password")
}

// waiting returns who waits, as page/product email.
func waiting(t *testing.T, storage string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(storage, "subscriptions.json"))
	if err != nil {
		return nil
	}
	var file struct {
		Data struct {
			Waiting map[string]struct{ Product, Email string }
		}
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil
	}
	var all []string
	for _, one := range file.Data.Waiting {
		all = append(all, one.Product+" "+one.Email)
	}
	slices.Sort(all)
	return all
}

func TestStatusPagesSubscriptions(t *testing.T) {
	const old = "2026-01-01T10:00:00Z"
	slow, late := fakeAlert(`{"alertname":"Slow"}`, old, free), fakeAlert(`{"alertname":"Late"}`, old, free)
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	server.fire(slow, late)
	storage := filepath.Join(t.TempDir(), "kept")
	const root = "page: {title: Everyone, products: [blog, shop], texts: {message: From everyone}}\n"
	rest := "storage_path: " + storage + "\nsubscriptions:" + emailSettings(mail, ", require_tls: false") + "  max: 2\n"
	b := startProgram(t, status.Run, severalPages(server, root, "")+rest)
	b.waitStates("degraded: blog=degraded shop=degraded")

	subscribe := func(page, product, email string) int {
		t.Helper()
		if page != "" {
			page += "/"
		}
		return b.status(nil, "POST", "/ba-status/"+page+"subscriptions", `{"product":"`+product+`","email":"`+email+`"}`)
	}
	for _, c := range []struct {
		page, product, email string
		want                 int
	}{
		{"", "shop", "alice@example.com", 202},
		{"acme", "shop", "alice@example.com", 202}, // The same person on two pages.
		{"acme", "shop", "bob@example.com", 202},
		{"acme", "shop", "carol@example.com", 503}, // The limit is the one of the page.
		{"globex", "shop", "carol@example.com", 202},
		{"acme", "vault", "bob@example.com", 409},
		// What another page shows does not exist here.
		{"acme", "blog", "bob@example.com", 404},
		{"acme", "gone", "bob@example.com", 404},
		{"globex", "vault", "bob@example.com", 404},
		{"", "acme/shop", "dave@example.com", 404},
		{"globex", "acme/shop", "dave@example.com", 404},
		{"other", "shop", "bob@example.com", 404},
	} {
		if got := subscribe(c.page, c.product, c.email); got != c.want {
			t.Errorf("%+v: status %d", c, got)
		}
	}
	if got, want := fmt.Sprint(waiting(t, storage)), "[acme/shop alice@example.com acme/shop bob@example.com globex/shop carol@example.com shop alice@example.com]"; got != want {
		t.Errorf("waiting %s, want %s", got, want)
	}
	if metrics := b.metrics(); !strings.Contains(metrics, `ba_status_subscriptions{product="shop"} 4`) {
		t.Errorf("metrics: %s", metrics)
	}

	// They survive a restart. Those of a page that is gone are forgotten.
	b.stop()
	b = startProgram(t, status.Run, strings.Replace(severalPages(server, root, ""), "name: globex", "name: initech", 1)+rest)
	waitFor(t, "the removal", func() bool { return len(waiting(t, storage)) == 3 })
	b.waitStates("degraded: blog=degraded shop=degraded")

	server.fire(late)
	waitFor(t, "the messages", func() bool { return len(waiting(t, storage)) == 0 })
	_, messages := mail.all()
	if len(messages) != 3 {
		t.Fatalf("%d messages: %q", len(messages), messages)
	}
	acme := 0
	for _, m := range messages {
		m = strings.ReplaceAll(m, "=\r\n", "")
		if strings.Contains(m, "https://status.acme.example/") {
			acme++
		} else if !strings.Contains(m, "https://status.example.com/") || !strings.Contains(m, "To: <alice@example.com>") {
			t.Errorf("message: %s", m)
		}
		if strings.Contains(m, "globex") || strings.Contains(m, "acme") && strings.Contains(m, "status.example.com/\r\n") {
			t.Errorf("the message tells about another page: %s", m)
		}
	}
	if acme != 2 {
		t.Errorf("%d messages for acme: %q", acme, messages)
	}
}

func TestStatusPagesCluster(t *testing.T) {
	const old = "2026-01-01T10:00:00Z"
	server, mail := newFakeServer(t, "[]"), newMailServer(t, false)
	server.fire(fakeAlert(`{"alertname":"Slow"}`, old, free))
	const root = "page: {products: []}\n"
	rest := "subscriptions:" + emailSettings(mail, ", require_tls: false")
	c := newStatusCluster(t, 2, func(i int) string {
		if i == 1 { // Not up to date yet: it has no page.
			return severalPages(server, "", "")[:strings.Index(severalPages(server, "", ""), "pages:")] + rest
		}
		return severalPages(server, root, "") + rest
	})
	c.connected()
	a, b := c.boards[0], c.boards[1]
	waitFor(t, "the state", func() bool { return a.pageView(pagesAPI+"acme/status").State == "degraded" })
	if got := a.status(nil, "POST", "/ba-status/acme/subscriptions", `{"product":"shop","email":"alice@example.com"}`); got != 202 {
		t.Fatalf("status %d", got)
	}
	// The other instance never tells a customer about the wrong page.
	a.stop()
	server.fire()
	b.waitStates("operational: shop=operational blog=operational vault=operational")
	waitForLong(t, "the end of the first instance", func() bool { return strings.Contains(b.metrics(), "ba_status_cluster_position 0\n") })
	if _, messages := mail.all(); len(messages) != 0 || len(waiting(t, c.storages[1])) != 0 {
		t.Errorf("messages %q, waiting %q", messages, waiting(t, c.storages[1]))
	}
	b.stop() // Otherwise the first instance waits for its turn.
	c.start(0)
	waitForLong(t, "the message", func() bool { _, messages := mail.all(); return len(messages) == 1 })
	if _, messages := mail.all(); !strings.Contains(messages[0], "status.acme.example") {
		t.Errorf("message: %s", messages[0])
	}
}

func TestStatusPagesCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.yml")
	const base = "servers: [{name: a, url: 'http://a'}]\nproducts: [{name: b, degraded: [{matchers: [c=d]}]}, {name: e, degraded: [{matchers: [c=d]}]}, {name: hidden, internal: true, degraded: [{matchers: [c=d]}]}]\n"
	const root = "page: {products: [b]}\n"
	page := func(fields string) string { return base + root + "pages: [{" + fields + "}]\n" }
	const subscriptions = "subscriptions: {browser: true, url: 'https://s.example'}\n"
	for content, want := range map[string]string{
		base + root: "products: 3",
		page("name: x, title: X, products: [b, e]"):                                "products: 3, pages: 2",
		base + "page: {products: []}\npages: [{name: x, title: X, products: [b]}]": "products: 3, pages: 1",
		base + "page: {products: [b], language: fr, history_days: 0}\npages: [{name: x, title: X, products: [b]}, {name: y, title: Y, products: [b], language: de}]": "pages: 3, texts still in English: 20",
		page("name: x, title: X, products: [b], url: 'https://x.example'") + subscriptions:                                                                           "pages: 2",
		base + "page: {products: []}\npages: [{name: x, title: X, products: [b], url: 'https://x.example'}]\nsubscriptions: {browser: true}\n":                       "pages: 1",
		page("name: x, title: X, products: [b], public: false") + "accounts: {users: [{name: a, password_hash: '" + hashed(t, "x") + "'}]}":                          "pages: 2",
		base + "pages: [{name: x, title: X, products: [b]}]":                                                                                                         "!products is required in page",
		base + "page: {title: T}\npages: [{name: x, title: X, products: [b]}]":                                                                                       "!products is required in page",
		base + "page: {products: []}":                                                                           "!products must have at least one product",
		base + "page: {products: [z]}":                                                                          `!unknown product "z"`,
		base + "page: {products: [b, b]}":                                                                       "!twice",
		base + "page: {products: [b], name: x}":                                                                 `!unknown field "name"`,
		base + "page: {products: [b], incidents: true}":                                                         "!incidents needs the section incidents",
		page("title: X, products: [b]"):                                                                         "!name is required",
		page("name: x, products: [b]"):                                                                          `!page "x": title is required`,
		page("name: x, title: X"):                                                                               `!page "x": products must have`,
		page("name: x, title: X, products: []"):                                                                 `!page "x": products must have`,
		page("name: x, title: X, products: [hidden]"):                                                           `!product "hidden" is internal`,
		page("name: x, title: X, products: [b], history_days: 3"):                                               `!unknown field "history_days"`,
		page("name: x, title: X, products: [b], incidents: true"):                                               "!incidents needs the section incidents",
		page("name: x.y, title: X, products: [b]"):                                                              "!invalid name",
		page("name: X, title: X, products: [b]"):                                                                "!invalid name",
		page("name: x/y, title: X, products: [b]"):                                                              "!invalid name",
		page("name: team, title: X, products: [b]"):                                                             "!reserved",
		page("name: subscriptions, title: X, products: [b]"):                                                    "!reserved",
		page("name: x, title: X, products: [b]}, {name: x, title: Y, products: [b]"):                            "!defined twice",
		page("name: x, title: X, products: [b], public: false"):                                                 "!nothing asks for a password",
		page("name: x, title: X, products: [b]") + subscriptions:                                                `!url is required in the page "x"`,
		page("name: x, title: X, products: [b], url: 'http://x.example'") + subscriptions:                       "!browser needs a page with https",
		page("name: x, title: X, products: [b], url: 'https://x.example'") + "subscriptions: {browser: true}\n": "!url is required",
		base + root + "pages: x\n":                                                                              "!pages must be a list",
		base + root + "pages: [x]\n":                                                                            "!pages must be a mapping",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, stdout := baStatus(t.Context(), logs, "check", "--config", path)
		if text, refused := strings.CutPrefix(want, "!"); refused {
			if code != 1 || !strings.Contains(logs.String(), text) {
				t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
			}
		} else if code != 0 || !strings.Contains(stdout, want+", HTTPS") {
			t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
		}
	}
}
