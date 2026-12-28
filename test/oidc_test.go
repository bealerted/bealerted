package test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/status"
)

// identityProvider is a fake provider of OpenID Connect, which can also lie.
type identityProvider struct {
	*httptest.Server
	t   *testing.T
	key *rsa.PrivateKey

	mu sync.Mutex
	// claims are added to the token, and info is the answer of userinfo.
	claims, info map[string]any
	// asked has the parameters of each login, by code.
	asked map[string]url.Values
	// signer signs instead of the key, and secret is the one of the client.
	signer jose.SigningKey
	secret string
	down   bool
	tokens int
}

func newProvider(t *testing.T) *identityProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &identityProvider{t: t, key: key, asked: map[string]url.Values{}, secret: "s3cret"}
	p.signer = p.good()
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, body any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys",
			"userinfo_endpoint": p.URL + "/userinfo", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.info == nil {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		answer(w, p.info)
	})
	mux.HandleFunc("/token", p.token)
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		down := p.down
		p.mu.Unlock()
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(p.Close)
	p.are("alex", "ops")
	return p
}

func (p *identityProvider) good() jose.SigningKey {
	return jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: p.key, KeyID: "k"}}
}

// set changes the provider with its lock.
func (p *identityProvider) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

// are makes someone log in from now on.
func (p *identityProvider) are(name string, groups ...string) {
	p.set(func() { p.claims = map[string]any{"preferred_username": name, "groups": groups} })
}

func (p *identityProvider) token(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tokens++
	asked := p.asked[r.FormValue("code")]
	delete(p.asked, r.FormValue("code")) // A code is only valid once.
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.FormValue("client_id"), r.FormValue("client_secret")
	}
	hash := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	if asked == nil || id != "board" || secret != p.secret || asked.Get("code_challenge_method") != "S256" ||
		asked.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(hash[:]) || asked.Get("redirect_uri") != r.FormValue("redirect_uri") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"private detail"}`))
		return
	}
	claims := map[string]any{"iss": p.URL, "aud": "board", "sub": "1", "nonce": asked.Get("nonce"), "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
	maps.Copy(claims, p.claims)
	signer, err := jose.NewSigner(p.signer, nil)
	if err != nil {
		p.t.Error(err)
		return
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		p.t.Error(err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "private-access", "token_type": "Bearer", "id_token": raw})
}

// visitor is a browser, which keeps the cookies and does not follow the redirections.
type visitor struct {
	b       *board
	cookies map[string]*http.Cookie
}

func (b *board) visitor() *visitor { return &visitor{b, map[string]*http.Cookie{}} }

func (v *visitor) get(path string) (int, string, string) {
	v.b.t.Helper()
	if !strings.HasPrefix(path, "http") {
		path = v.b.url + path
	}
	request, err := http.NewRequestWithContext(v.b.t.Context(), http.MethodGet, path, nil)
	if err != nil {
		v.b.t.Fatal(err)
	}
	for _, cookie := range v.cookies {
		request.AddCookie(cookie)
	}
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		v.b.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	for _, cookie := range response.Cookies() {
		if v.cookies[cookie.Name] = cookie; cookie.MaxAge < 0 {
			delete(v.cookies, cookie.Name)
		}
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		v.b.t.Fatal(err)
	}
	return response.StatusCode, response.Header.Get("Location"), strings.TrimSpace(string(body))
}

// leave goes to the provider, and returns what the program asked and the address to come back.
func (v *visitor) leave(p *identityProvider, api, query string) (url.Values, string) {
	v.b.t.Helper()
	status, to, body := v.get(api + "provider-login?" + query)
	u, err := url.Parse(to)
	if status != http.StatusSeeOther || err != nil || !strings.HasPrefix(to, p.URL+"/authorize?") {
		v.b.t.Fatalf("login: status %d to %s: %s", status, to, body)
	}
	asked := u.Query()
	code := rand.Text()
	p.set(func() { p.asked[code] = asked })
	return asked, asked.Get("redirect_uri") + "?" + url.Values{"code": {code}, "state": {asked.Get("state")}}.Encode()
}

// login returns the page where the person arrives.
func (v *visitor) login(p *identityProvider, api, page string) string {
	v.b.t.Helper()
	_, back := v.leave(p, api, "page="+url.QueryEscape(page))
	status, to, body := v.get(back)
	if status != http.StatusSeeOther {
		v.b.t.Fatalf("back: status %d: %s", status, body)
	}
	return strings.TrimPrefix(to, v.b.url)
}

func (v *visitor) session(api string) string {
	v.b.t.Helper()
	_, _, body := v.get(api + "session")
	return body
}

// lastPort is the last one that listenLow tried, counted from its first one.
var lastPort atomic.Uint32

// freeAddress returns an address for a program that starts later, and listens by itself.
func freeAddress(t *testing.T) string {
	t.Helper()
	l := listenLow(t)
	_ = l.Close()
	return l.Addr().String()
}

// listenLow listens to a port that remains free once it is closed. The system gives the ports from 32768 to the
// connections and to the other servers of the tests, which could take it: this one is lower, and the processes that
// run the tests together do not start from the same one.
func listenLow(t *testing.T) net.Listener {
	t.Helper()
	for range 1000 {
		port := 10000 + (uint32(os.Getpid())*1009+lastPort.Add(1))%20000 //nolint:gosec // Any number will do.
		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			return l
		}
	}
	t.Fatal("no free port")
	return nil
}

// startOIDC starts a ba-dashboard with a provider. The section may use BOARD for its own address.
func startOIDC(t *testing.T, p *identityProvider, section string) (*board, func(section string)) {
	t.Helper()
	address := freeAddress(t)
	config := func(section string) string {
		return `servers: [{name: a, url: "http://127.0.0.1:1"}]` + "\naccounts:\n" +
			strings.NewReplacer("ISSUER", p.URL, "BACK", "http://"+address+accountsAPI+"oidc-callback").Replace(section)
	}
	b := startProgramAt(t, dashboard.Run, address, config(section))
	return b, func(section string) { b.configure(config(section)) }
}

const oidcSection = "  oidc: {name: Example, issuer: ISSUER, client_id: board, client_secret: s3cret, redirect_url: BACK, editors: [ops], viewers: [dev]"

func TestOIDC(t *testing.T) {
	p := newProvider(t)
	b, _ := startOIDC(t, p, oidcSection+"}\n  users: [{name: local, password_hash: \""+hashed(t, "one")+"\"}]\n")
	v := b.visitor()
	if _, _, body := v.get(accountsAPI + "login"); body != `{"password":true,"provider":"Example","user":""}` {
		t.Errorf("ways = %s", body)
	}
	asked, back := v.leave(p, accountsAPI, "page=ba-dashboard/")
	for name, want := range map[string]string{"client_id": "board", "response_type": "code", "scope": "openid profile email", "redirect_uri": b.url + accountsAPI + "oidc-callback", "code_challenge_method": "S256", "prompt": ""} {
		if got := asked.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	cookie := v.cookies["ba-dashboard-login"]
	if cookie == nil || !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.MaxAge != 600 || strings.Contains(asked.Encode(), strings.Split(cookie.Value, ".")[2]) {
		t.Errorf("cookie = %+v", cookie)
	}
	if status, to, _ := v.get(back); status != 303 || to != b.url+"/ba-dashboard/" {
		t.Errorf("back: %d to %s", status, to)
	}
	if got := v.session(accountsAPI); got != `{"accounts":true,"canEdit":true,"user":"alex","audit":true}` {
		t.Errorf("session = %s", got)
	}
	if one := v.cookies["ba-dashboard-session"]; one == nil || one.MaxAge != 12*3600 || !one.HttpOnly || one.Path != "" || v.cookies["ba-dashboard-login"] != nil {
		t.Errorf("cookies = %v", v.cookies)
	}
	if _, _, body := v.get(accountsAPI + "login"); body != `{"password":true,"provider":"Example","user":"alex"}` {
		t.Errorf("ways = %s", body)
	}
	// The address works once: the browser no longer has the cookie, nor the provider the code.
	if _, to, _ := v.get(back); to != b.url+"/ba-dashboard/?login=failed" {
		t.Errorf("again: to %s", to)
	}
	v.cookies["ba-dashboard-login"] = cookie
	if _, to, _ := v.get(back); to != b.url+"/ba-dashboard/?login=failed" {
		t.Errorf("same code: to %s", to)
	}
	b.login("local", "one") // Still there for when the provider is down.

	p.are("sam", "dev", "other")
	if v = b.visitor(); v.login(p, accountsAPI, "ba-dashboard/") != "/ba-dashboard/" || v.session(accountsAPI) != `{"accounts":true,"canEdit":false,"user":"sam","audit":true}` {
		t.Errorf("viewer: %s", v.session(accountsAPI))
	}
	p.are("eve", "other")
	if v = b.visitor(); v.login(p, accountsAPI, "ba-dashboard/") != "/ba-dashboard/?login=refused" || v.cookies["ba-dashboard-session"] != nil {
		t.Errorf("without group: %v", v.cookies)
	}
	if asked, _ := v.leave(p, accountsAPI, "page=ba-dashboard/&other=1"); asked.Get("prompt") != "login" {
		t.Error("the provider would choose the same person again")
	}
	if logs := b.logs.String(); strings.Contains(logs, "private") || strings.Contains(logs, "s3cret") || !strings.Contains(logs, "none of the groups") || !strings.Contains(logs, "user=alex") {
		t.Errorf("logs = %s", logs)
	}
}

// Each lie must be refused, and leave no session.
func TestOIDCRefused(t *testing.T) {
	p := newProvider(t)
	b, _ := startOIDC(t, p, oidcSection+"}\n")
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	claim := func(name string, value any) func() { return func() { p.claims[name] = value } }
	for name, change := range map[string]func(){
		"other issuer":   claim("iss", "https://other.example.com"),
		"other client":   claim("aud", "other"),
		"expired":        claim("exp", time.Now().Add(-time.Minute).Unix()),
		"other login":    claim("nonce", "x"),
		"no name":        claim("preferred_username", ""),
		"invalid name":   claim("preferred_username", "a\nb"),
		"name is a list": claim("preferred_username", []string{"a"}),
		"long name":      claim("preferred_username", strings.Repeat("a", 300)),
		"other key":      func() { p.signer.Key = jose.JSONWebKey{Key: other, KeyID: "k"} },
		"client secret":  func() { p.signer = jose.SigningKey{Algorithm: jose.HS256, Key: []byte(strings.Repeat("s3cret", 6))} },
		"wrong secret":   func() { p.secret = "x" },
		"email not verified": func() {
			p.claims = map[string]any{"email": "a@example.com", "email_verified": false, "groups": []string{"ops"}}
			p.info = map[string]any{"sub": "1"}
		},
		"info of another": func() { delete(p.claims, "groups"); p.info = map[string]any{"sub": "2", "groups": []string{"ops"}} },
		"no info":         func() { delete(p.claims, "groups") },
	} {
		p.are("alex", "ops")
		p.set(func() { p.signer, p.secret, p.info = p.good(), "s3cret", nil; change() })
		v := b.visitor()
		if to := v.login(p, accountsAPI, "ba-dashboard/"); to != "/ba-dashboard/?login=failed" || v.cookies["ba-dashboard-session"] != nil {
			t.Errorf("%s: to %s, %v", name, to, v.cookies)
		}
	}
	p.are("alex", "ops")
	p.set(func() { p.signer, p.secret, p.info = p.good(), "s3cret", nil })

	// Someone sends their own address to another person, who must not log in as them.
	attacker, victim := b.visitor(), b.visitor()
	_, back := attacker.leave(p, accountsAPI, "page=ba-dashboard/")
	before := p.tokens
	if _, to, _ := victim.get(back); to != b.url+"/ba-dashboard/?login=failed" || victim.cookies["ba-dashboard-session"] != nil {
		t.Errorf("without cookie: to %s", to)
	}
	victim.leave(p, accountsAPI, "page=ba-dashboard/")
	if _, to, _ := victim.get(back); to != b.url+"/ba-dashboard/?login=failed" || victim.cookies["ba-dashboard-session"] != nil || p.tokens != before {
		t.Errorf("with the cookie of another login: to %s", to)
	}
	v := b.visitor()
	asked, _ := v.leave(p, accountsAPI, "page=ba-dashboard/")
	if _, to, _ := v.get(accountsAPI + "oidc-callback?error=access_denied&state=" + asked.Get("state")); to != b.url+"/ba-dashboard/?login=failed" {
		t.Errorf("refused by the provider: to %s", to)
	}
	for _, page := range []string{"//evil.example.com", "https://evil.example.com", "/x", "a?b", "../x", `\evil`, "a\r\nb"} {
		if status, to, _ := v.get(accountsAPI + "provider-login?page=" + url.QueryEscape(page)); status != 404 || to != "" {
			t.Errorf("page %q: status %d to %s", page, status, to)
		}
	}
	v.cookies["ba-dashboard-login"] = &http.Cookie{Name: "ba-dashboard-login", Value: "a.b.c.//evil"}
	if _, to, _ := v.get(accountsAPI + "oidc-callback?state=a&code=x"); to != b.url+"/ba-dashboard/?login=failed" {
		t.Errorf("forged cookie: to %s", to)
	}
}

func TestOIDCClaims(t *testing.T) {
	p := newProvider(t)
	b, configure := startOIDC(t, p, oidcSection+"}\n")
	login := func() string {
		v := b.visitor()
		if to := v.login(p, accountsAPI, "ba-dashboard/"); strings.Contains(to, "?") {
			return to
		}
		return v.session(accountsAPI)
	}
	p.set(func() {
		p.claims = map[string]any{"email": "a@example.com", "email_verified": true, "groups": "dev"}
		p.info = map[string]any{"sub": "1"}
	})
	if got := login(); !strings.Contains(got, `"canEdit":false,"user":"a@example.com"`) {
		t.Errorf("email, single group: %s", got)
	}
	p.set(func() {
		p.claims = map[string]any{}
		p.info = map[string]any{"sub": "1", "preferred_username": "alex", "groups": []string{"ops"}}
	})
	if got := login(); !strings.Contains(got, `"canEdit":true,"user":"alex"`) {
		t.Errorf("userinfo: %s", got)
	}
	configure(oidcSection + ", name_claim: name, groups_claim: realm_access.roles}\n")
	b.reload()
	p.set(func() {
		p.claims = map[string]any{"name": "Alex Doe", "realm_access": map[string]any{"roles": []string{"ops"}}}
	})
	if got := login(); !strings.Contains(got, `"canEdit":true,"user":"Alex Doe"`) {
		t.Errorf("other claims: %s", got)
	}
	configure(strings.Replace(oidcSection, "viewers: [dev]", `viewers: ["*"]`, 1) + "}\n")
	b.reload()
	p.are("eve")
	if got := login(); !strings.Contains(got, `"canEdit":false,"user":"eve"`) {
		t.Errorf("everyone: %s", got)
	}
}

func TestOIDCReload(t *testing.T) {
	p := newProvider(t)
	b, configure := startOIDC(t, p, oidcSection+"}\n")
	v := b.visitor()
	v.login(p, accountsAPI, "ba-dashboard/")
	for _, step := range []struct{ name, section, want string }{
		{"same", oidcSection + "}\n", `"canEdit":true`},
		{"no longer editor", strings.Replace(oidcSection, "editors: [ops], viewers: [dev]", "editors: [x], viewers: [ops]", 1) + "}\n", `"canEdit":false`},
		{"no longer allowed", strings.Replace(oidcSection, "editors: [ops], viewers: [dev]", "editors: [x]", 1) + "}\n", `"login":true`},
	} {
		configure(step.section)
		b.reload()
		if got := v.session(accountsAPI); !strings.Contains(got, step.want) {
			t.Errorf("%s: %s", step.name, got)
		}
	}
	configure(oidcSection + "}\n")
	b.reload()
	v.login(p, accountsAPI, "ba-dashboard/")
	configure("  users: [{name: alex, role: editor, password_hash: \"" + hashed(t, "one") + "\"}]\n")
	b.reload()
	if got := v.session(accountsAPI); !strings.Contains(got, `"login":true`) {
		t.Errorf("without provider: %s", got) // Even with the same name.
	}
	if status, _, _ := v.get(accountsAPI + "provider-login?page="); status != 404 {
		t.Errorf("without provider: status %d", status)
	}
	if _, _, body := v.get(accountsAPI + "login"); body != `{"password":true,"user":""}` {
		t.Errorf("ways = %s", body)
	}
}

// A program starts without its provider, and uses it once it is back.
func TestOIDCDown(t *testing.T) {
	p := newProvider(t)
	p.down = true
	b, _ := startOIDC(t, p, oidcSection+"}\n")
	v := b.visitor()
	if _, to, _ := v.get(accountsAPI + "provider-login?page=ba-dashboard/"); to != b.url+"/ba-dashboard/?login=unavailable" {
		t.Errorf("to %s", to)
	}
	p.set(func() { p.down = false })
	waitForLong(t, "the provider", func() bool {
		_, to, _ := v.get(accountsAPI + "provider-login?page=ba-dashboard/")
		return strings.HasPrefix(to, p.URL)
	})
	// The login goes through the only name that the provider knows, once.
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, b.url+accountsAPI+"provider-login?page=ba-dashboard/", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = "other.example.com"
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if got, want := response.Header.Get("Location"), b.url+accountsAPI+"provider-login?moved=1&page=ba-dashboard%2F"; got != want {
		t.Errorf("moved to %s, want %s", got, want)
	}
}

// The page of the team of ba-status is not at the root, and needs a member.
func TestOIDCStatus(t *testing.T) {
	p := newProvider(t)
	const api = "/api/ba-status/v1/"
	address := freeAddress(t)
	b := startProgramAt(t, status.Run, address, `servers: [{name: a, url: "http://127.0.0.1:1"}]
storage_path: `+t.TempDir()+`
products: [{name: site, title: Site, unavailable: [{matchers: [alertname=Down]}]}]
accounts:
`+strings.NewReplacer("ISSUER", p.URL, "BACK", "http://"+address+api+"oidc-callback").Replace(oidcSection)+"}\n")
	v := b.visitor()
	if got := v.session(api); !strings.Contains(got, `"login":true`) {
		t.Errorf("before: %s", got)
	}
	if to := v.login(p, api, "ba-status/team"); to != "/ba-status/team" {
		t.Errorf("to %s", to)
	}
	if got := v.session(api); !strings.Contains(got, `"user":"alex"`) {
		t.Errorf("after: %s", got)
	}
}

func TestOIDCConfig(t *testing.T) {
	dir := t.TempDir()
	path, empty := filepath.Join(dir, "board.yml"), filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(fields string) (int, string) {
		if err := os.WriteFile(path, []byte("servers: [{name: a, url: http://a}]\naccounts:\n  oidc:\n    "+strings.ReplaceAll(fields, "; ", "\n    ")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errs safeBuffer
		code := dashboard.Run(t.Context(), []string{"check", "--config", path}, "", &out, &errs)
		return code, out.String() + errs.String()
	}
	const issuer, client, back, viewers = "issuer: https://id.example.com; ", "client_id: a; ", "redirect_url: https://a.example.com/x/api/ba-dashboard/v1/oidc-callback; ", "viewers: ['*']"
	if code, out := check(issuer + client + back + viewers); code != 0 || !strings.Contains(out, "users: 0, login with OpenID Connect") {
		t.Errorf("code %d: %s", code, out)
	}
	for fields, want := range map[string]string{
		client + back + viewers:                                                                              "issuer is required",
		issuer + back + viewers:                                                                              "client_id is required",
		issuer + client + viewers:                                                                            "redirect_url is required",
		issuer + client + back + "name: x":                                                                   "oidc needs editors or viewers",
		issuer + client + back + "viewers: ['']":                                                             "viewers has an empty group",
		issuer + client + back + "session_duration: 1s; " + viewers:                                          "session_duration must be at least 1m",
		issuer + client + back + "groups_claim: ''; " + viewers:                                              "groups_claim must not be empty",
		issuer + client + back + "client_secret: s3cret; client_secret_file: b; " + viewers:                  "client_secret",
		issuer + client + back + "client_secret_file: missing; " + viewers:                                   "missing: no such file",
		issuer + client + back + "client_secret_file: empty; " + viewers:                                     "the file is empty",
		issuer + client + back + "tls: {ca_file: missing}; " + viewers:                                       "missing: no such file",
		issuer + client + back + "other: 1; " + viewers:                                                      `unknown field "other"`,
		"issuer: http://id.example.com; " + client + back + viewers:                                          "issuer must use https",
		"issuer: https://a:s3cret@id.example.com; " + client + back + viewers:                                "must not hold credentials",
		issuer + client + "redirect_url: http://a.example.com/api/ba-dashboard/v1/oidc-callback; " + viewers: "redirect_url must use https",
		issuer + client + "redirect_url: https://a.example.com/api/ba-incident/v1/oidc-callback; " + viewers: "then /api/ba-dashboard/v1/oidc-callback",
	} {
		if code, out := check(fields); code != 1 || !strings.Contains(out, want) || strings.Contains(out, "s3cret") {
			t.Errorf("%s: code %d, want %q: %s", fields, code, want, out)
		}
	}
}
