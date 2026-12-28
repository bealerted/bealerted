package test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/watch"
)

const accountsAPI = "/api/ba-dashboard/v1/"

// logged sends a request with the cookie of a session, or without any.
func (b *board) logged(cookie *http.Cookie, method, path, body string) (*http.Response, string) {
	b.t.Helper()
	request, err := http.NewRequestWithContext(b.t.Context(), method, b.url+path, strings.NewReader(body))
	if err != nil {
		b.t.Fatal(err)
	}
	if cookie != nil {
		request.AddCookie(cookie)
	} else if b.user != "" {
		request.SetBasicAuth(b.user, b.passwd)
	}
	response, err := b.client.Do(request)
	if err != nil {
		b.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return response, strings.TrimSpace(string(answer))
}

func (b *board) login(user, password string) *http.Cookie {
	b.t.Helper()
	response, body := b.logged(nil, "POST", accountsAPI+"login", `{"user":"`+user+`","password":"`+password+`"}`)
	if response.StatusCode != 200 || len(response.Cookies()) != 1 || body != `{"user":"`+user+`"}` {
		b.t.Fatalf("login of %s: status %d, %v: %s", user, response.StatusCode, response.Header, body)
	}
	return response.Cookies()[0]
}

func (b *board) status(cookie *http.Cookie, method, path, body string) int {
	b.t.Helper()
	response, _ := b.logged(cookie, method, path, body)
	return response.StatusCode
}

func TestAccounts(t *testing.T) {
	r := startReceiver(t)
	servers := `servers: [{name: a, url: "` + r.url + `"}]` + "\n"
	alice, bob := hashed(t, "one"), hashed(t, "two")
	section := func(users ...string) string {
		return servers + "accounts: {users: [" + strings.Join(users, ", ") + "]}\n"
	}
	user := func(name, hash, more string) string {
		return `{name: ` + name + `, password_hash: "` + hash + `"` + more + `}`
	}
	editor := user("alice", alice, ", role: editor")
	b := startBoard(t, section(editor, user("bob", bob, "")))

	for path, want := range map[string]int{
		"/-/healthy": 200, "/": 200, "/ba-dashboard/": 200, "/ba-dashboard/login.js": 200, "/ba-dashboard/other": 404,
		"/metrics": 401, accountsAPI + "alerts": 401, accountsAPI + "session": 401, accountsAPI + "other": 401, "/other": 401,
	} {
		response, body := b.logged(nil, "GET", path, "")
		if response.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, response.StatusCode, want)
		}
		// A window of the browser would hide the form of the page.
		if asks := response.Header.Get("WWW-Authenticate") != ""; strings.HasPrefix(path, "/api/") && (asks || !strings.Contains(body, `"login":true`)) || path == "/metrics" && !asks {
			t.Errorf("%s: %v %s", path, response.Header, body)
		}
	}
	for body, want := range map[string]int{
		`{"user":"alice","password":"two"}`: 401, `{"user":"nobody","password":"one"}`: 401, `{"user":"alice"}`: 401, `{}`: 401,
		`{`: 400, `[]`: 400, `{"user":"` + strings.Repeat("a", 20<<10) + `"}`: 400,
	} {
		response, _ := b.logged(nil, "POST", accountsAPI+"login", body)
		if response.StatusCode != want || len(response.Cookies()) != 0 {
			t.Errorf("%.40s: status %d, want %d", body, response.StatusCode, want)
		}
	}
	if logs := b.logs.String(); !strings.Contains(logs, "login refused") || strings.Contains(logs, "nobody") || strings.Contains(logs, alice) {
		t.Errorf("logs = %s", logs)
	}

	one, two := b.login("alice", "one"), b.login("bob", "two")
	if one.Name != "ba-dashboard-session" || !one.HttpOnly || one.SameSite != http.SameSiteLaxMode || one.Secure || one.Path != "" || one.MaxAge != 7*24*3600 || len(one.Value) != 43 {
		t.Errorf("cookie = %+v", one)
	}
	session := func(cookie *http.Cookie) string {
		_, body := b.logged(cookie, "GET", accountsAPI+"session", "")
		return body
	}
	// A proxy may send its own name and password: the person who logged in stays so.
	for _, tt := range []struct {
		cookie *http.Cookie
		want   string
	}{{one, `"user":"alice"`}, {&http.Cookie{Name: one.Name, Value: "x"}, `"login":true`}, {nil, `"login":true`}} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, b.url+accountsAPI+"session", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.SetBasicAuth("proxy", "other")
		if tt.cookie != nil {
			request.AddCookie(tt.cookie)
		}
		response, err := b.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil || !strings.Contains(string(body), tt.want) {
			t.Errorf("behind a proxy: %s, want %s", body, tt.want)
		}
	}
	if got := session(one); got != `{"accounts":true,"canEdit":true,"user":"alice","audit":true}` {
		t.Errorf("session = %s", got)
	}
	if got := session(two); got != `{"accounts":true,"canEdit":false,"user":"bob","audit":true}` {
		t.Errorf("session = %s", got)
	}
	if got := b.status(&http.Cookie{Name: one.Name, Value: one.Value + "a"}, "GET", accountsAPI+"alerts", ""); got != 401 {
		t.Errorf("unknown session: status %d", got)
	}
	waitFor(t, "the first answer", func() bool {
		_, body := b.logged(one, "GET", accountsAPI+"alerts", "")
		return strings.Contains(body, `"state":"up"`)
	})

	// Only an editor changes something, and always with their own name.
	const silence = `{"targets":[{"server":"a"}],"createdBy":"robin","comment":"x","matchers":[{"name":"a","value":"b"}],"startsAt":"2030-01-01T00:00:00Z","endsAt":"2030-01-02T00:00:00Z"}`
	for _, path := range []string{"silences", "silences/end"} {
		if response, body := b.logged(two, "POST", accountsAPI+path, silence); response.StatusCode != 403 || !strings.Contains(body, "can only read") {
			t.Errorf("viewer: status %d: %s", response.StatusCode, body)
		}
		if got := b.status(nil, "POST", accountsAPI+path, silence); got != 401 {
			t.Errorf("nobody: status %d", got)
		}
	}
	if response, body := b.logged(one, "POST", accountsAPI+"silences", silence); response.StatusCode != 200 || !strings.Contains(body, `"error":""`) {
		t.Errorf("editor: status %d: %s", response.StatusCode, body)
	}
	if _, body := b.logged(two, "GET", accountsAPI+"alerts", ""); !strings.Contains(body, `"createdBy":"alice"`) || strings.Contains(body, "robin") {
		t.Errorf("silences = %s", body)
	}

	// Programs send the name and the password each time.
	b.user, b.passwd = "bob", "two"
	if response, _ := b.ask("GET", "/metrics"); response.StatusCode != 200 {
		t.Errorf("metrics: status %d", response.StatusCode)
	}
	if results, body := b.post("silences", silence); results != 403 {
		t.Errorf("viewer: status %d: %s", results, body)
	}
	b.user, b.passwd = "alice", "one"
	if results := b.silence("y", watch.Target{Server: "a"}); results[0].Error != "" {
		t.Errorf("results = %+v", results)
	}
	b.passwd = "two"
	if response, _ := b.ask("GET", "/metrics"); response.StatusCode != 401 {
		t.Errorf("wrong password: status %d", response.StatusCode)
	}
	b.user = ""

	for name, headers := range map[string][]string{"origin": {"Origin", "https://evil.example.com"}, "fetch": {"Sec-Fetch-Site", "cross-site"}} {
		for _, path := range []string{"login", "logout"} {
			if status, _ := b.post(path, `{"user":"alice","password":"one"}`, headers...); status != 403 {
				t.Errorf("%s from another site, %s: status %d", path, name, status)
			}
		}
	}

	// A reload.
	reload := func(servers, want string) {
		t.Helper()
		n := strings.Count(b.logs.String(), want)
		b.configure(servers)
		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the reload", func() bool { return strings.Count(b.logs.String(), want) > n })
	}
	reload(servers, "a restart is needed to change accounts")
	if got := b.status(nil, "GET", accountsAPI+"alerts", ""); got != 401 {
		t.Errorf("without accounts: status %d", got)
	}
	reload(section(user("alice", alice, ""), user("bob", bob, ", role: editor")), "configuration reloaded")
	if got := session(one) + session(two); got != `{"accounts":true,"canEdit":false,"user":"alice","audit":true}{"accounts":true,"canEdit":true,"user":"bob","audit":true}` {
		t.Errorf("other roles = %s", got)
	}
	reload(section(user("alice", hashed(t, "new"), "")), "configuration reloaded")
	for name, cookie := range map[string]*http.Cookie{"new password": one, "removed user": two} {
		if got := b.status(cookie, "GET", accountsAPI+"alerts", ""); got != 401 {
			t.Errorf("%s: status %d", name, got)
		}
	}

	one = b.login("alice", "new")
	other := b.login("alice", "new")
	response, _ := b.logged(one, "POST", accountsAPI+"logout", "")
	if c := response.Cookies(); response.StatusCode != 200 || len(c) != 1 || c[0].MaxAge != -1 || c[0].Value != "" {
		t.Errorf("logout: status %d, %v", response.StatusCode, c)
	}
	if a, c := b.status(one, "GET", accountsAPI+"alerts", ""), b.status(other, "GET", accountsAPI+"alerts", ""); a != 401 || c != 200 {
		t.Errorf("after the logout: status %d, and %d for the other session", a, c)
	}
}

func TestAccountsSessions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hash, err := bcrypt.GenerateFromPassword([]byte("one"), bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		users := []accounts.User{{Name: "alice", PasswordHash: string(hash)}, {Name: "bob", PasswordHash: string(hash)}}
		a, err := accounts.New("ba-test", &accounts.Config{Users: users, SessionDuration: time.Hour}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		handler := a.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, accounts.From(r).Name)
		}), func(*http.Request) bool { return false }, func(*http.Request) bool { return false })
		send := func(method, path, body string, cookie *http.Cookie, headers ...string) *httptest.ResponseRecorder {
			request := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
			if cookie != nil {
				request.AddCookie(cookie)
			}
			for i := 0; i < len(headers); i += 2 {
				request.Header.Set(headers[i], headers[i+1])
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, request)
			return w
		}
		login := func(user string, headers ...string) *http.Cookie {
			t.Helper()
			response := send("POST", "/api/ba-test/v1/login", `{"user":"`+user+`","password":"one"}`, nil, headers...).Result()
			cookies := response.Cookies()
			if response.StatusCode != http.StatusOK || len(cookies) != 1 {
				t.Fatalf("login of %s: status %d, %d cookies", user, response.StatusCode, len(cookies))
			}
			return cookies[0]
		}
		check := func(cookie *http.Cookie, want int, user string) {
			t.Helper()
			response := send("GET", "/api/x", "", cookie)
			if response.Code != want || want == http.StatusOK && response.Body.String() != user {
				t.Errorf("session: status %d, body %q, want status %d for %q", response.Code, response.Body.String(), want, user)
			}
		}

		first := login("alice")
		time.Sleep(59 * time.Minute)
		check(first, http.StatusOK, "alice")
		time.Sleep(time.Minute)
		check(first, http.StatusUnauthorized, "")

		// The limit is per user. Bob's session predates all of Alice's.
		bob := login("bob")
		time.Sleep(time.Second)
		var all []*http.Cookie
		for range 50 {
			all = append(all, login("alice"))
			time.Sleep(time.Second)
		}
		check(all[0], http.StatusOK, "alice")
		all = append(all, login("alice"))
		check(all[0], http.StatusUnauthorized, "")
		for _, cookie := range all[1:] {
			check(cookie, http.StatusOK, "alice")
		}
		check(bob, http.StatusOK, "bob")
		if !login("alice", "X-Forwarded-Proto", "https").Secure || login("alice").Secure {
			t.Error("the cookie must be secure behind a proxy with HTTPS, and only there")
		}
	})
}

func TestAccountsCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "board.yml")
	hash := hashed(t, "one")
	user := `{name: a, password_hash: "` + hash + `"}`
	for content, want := range map[string]string{
		"accounts:":                         "",
		"accounts: {users: [" + user + "]}": "",
		"accounts: {session_duration: 12h, users: [{name: a, role: Editor, password_hash: '" + hash + "'}]}": "",
		"accounts: {}":                                         "accounts must have at least one user",
		"accounts: {users: []}":                                "at least one user",
		"accounts: {users: a}":                                 "users must be a list",
		"accounts: {users: [a]}":                               "user must be a mapping",
		"accounts: {users: [{name: a}]}":                       "password_hash is required",
		"accounts: {users: [{password_hash: '" + hash + "'}]}": "name is required",
		"accounts: {users: [{name: 'a:b', password_hash: '" + hash + "'}]}":               "must not be empty nor contain a colon",
		"accounts: {users: [{name: a, password_hash: my-password}]}":                      `the password of the user "a" must be a bcrypt hash`,
		"accounts: {users: [{name: a, password: x}]}":                                     `unknown field "password" in user`,
		"accounts: {users: [{name: a, role: admin, password_hash: '" + hash + "'}]}":      "invalid role, want viewer or editor",
		"accounts: {users: [" + user + ", " + user + "]}":                                 `user "a" is defined twice`,
		"accounts: {session_duration: 10s, users: [" + user + "]}":                        "session_duration must be at least 1m",
		"accounts: {users: [" + user + "]}\nweb: {basic_auth_users: {b: '" + hash + "'}}": "accounts cannot be used with basic_auth_users",
	} {
		if err := os.WriteFile(path, []byte("servers: [{name: a, url: 'http://a'}]\n"+content+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &safeBuffer{}
		code, stdout := baDashboard(t.Context(), logs, "check", "--config", path)
		if want == "" && code != 0 || want != "" && (code != 1 || !strings.Contains(logs.String(), want)) || strings.Contains(logs.String(), hash) || strings.Contains(logs.String(), "my-password") {
			t.Errorf("%s: code %d, %s%s", content, code, stdout, logs)
		}
		if strings.Contains(content, "12h") && !strings.Contains(stdout, "users: 1") {
			t.Errorf("stdout = %s", stdout)
		}
	}
}
