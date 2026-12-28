package test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"

	"github.com/bealerted/bealerted/internal/status"
)

// browse is a browser that keeps the cookies as real ones do, by path. It returns the status, and where a
// redirection leads.
func browse(t *testing.T, jar http.CookieJar, method, address, body string) (int, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, address, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Accept", "text/html,*/*;q=0.8")
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, response.Body)
	if to, err := response.Location(); err == nil {
		return response.StatusCode, to.String()
	}
	return response.StatusCode, response.Header.Get("WWW-Authenticate")
}

func newJar(t *testing.T) *cookiejar.Jar {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return jar
}

// Someone who logged in on the page of the team can open the private pages, also behind a proxy with a prefix.
func TestStatusPrivateLogin(t *testing.T) {
	users := `accounts: {users: [{name: bob, password_hash: "` + hashed(t, "two") + `"}]}` + "\n"
	b := startProgram(t, status.Run, severalPages(newFakeServer(t, "[]"), "page: {title: Everyone, products: [blog]}\n", ", public: false")+users)
	target, err := url.Parse(b.url)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(http.StripPrefix("/a-b", httputil.NewSingleHostReverseProxy(target)))
	t.Cleanup(proxy.Close)
	for _, root := range []string{b.url, proxy.URL + "/a-b"} {
		page := strings.TrimPrefix(root, proxy.URL) + "/ba-status/"
		if root == b.url {
			page = "/ba-status/"
		}
		jar := newJar(t)
		private := root + "/ba-status/acme/"
		if code, basic := browse(t, jar, "GET", private, ""); code != 401 || !strings.HasPrefix(basic, "Basic") {
			t.Errorf("before: %d %s", code, basic)
		}
		if code, _ := browse(t, jar, "POST", root+statusAPI+"login", fmt.Sprintf(`{"user":"bob","password":"two","page":%q}`, page)); code != 200 {
			t.Fatalf("login: %d", code)
		}
		for address, want := range map[string]int{private: 200, root + "/ba-status/other/": 404, root + statusAPI + "team": 200} {
			if code, _ := browse(t, jar, "GET", address, ""); code != want {
				t.Errorf("%s: %d, want %d", address, code, want)
			}
		}
		// Nothing else on this host gets the session.
		for _, other := range []string{"/", "/api/", "/ba-status-other/"} {
			u, _ := url.Parse(root + other)
			if cookies := jar.Cookies(u); len(cookies) != 0 {
				t.Errorf("%s gets %v", other, cookies)
			}
		}
		if code, _ := browse(t, jar, "POST", root+statusAPI+"logout", ""); code != 200 {
			t.Errorf("logout: %d", code)
		}
		if code, _ := browse(t, jar, "GET", private, ""); code != 401 {
			t.Errorf("after the logout: %d", code)
		}
	}
	// A page that is not one of this program gets no cookie.
	for _, page := range []string{"/", "/other/", "/ba-status", "x/ba-status/", "/a;b/ba-status/", "/a\\r\\nb/ba-status/", "/" + strings.Repeat("a", 2000) + "/ba-status/"} {
		response, err := http.Post(b.url+statusAPI+"login", "application/json", strings.NewReader(`{"user":"bob","password":"two","page":"`+page+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if cookies := response.Cookies(); response.StatusCode != 200 || len(cookies) != 1 || cookies[0].Path != "" {
			t.Errorf("%.40s: status %d, %v", page, response.StatusCode, cookies)
		}
	}
}

// With a provider, many people have no password: the browser goes to the form, whether the page exists or not.
func TestStatusPrivateProvider(t *testing.T) {
	p := newProvider(t)
	address := freeAddress(t)
	b := startProgramAt(t, status.Run, address, severalPages(newFakeServer(t, "[]"), "page: {title: Everyone, products: [blog]}\n", ", public: false")+"accounts:\n"+
		strings.NewReplacer("ISSUER", p.URL, "BACK", "http://"+address+statusAPI+"oidc-callback").Replace(oidcSection)+"}\n")
	jar := newJar(t)
	for _, page := range []string{"acme/", "other/", "acme", "acme/feed.xml"} {
		if code, to := browse(t, jar, "GET", b.url+"/ba-status/"+page, ""); code != 303 || to != b.url+"/ba-status/team" {
			t.Errorf("%s: %d to %s", page, code, to)
		}
	}
	if code, _ := b.ask("GET", "/ba-status/acme/"); code.StatusCode != 401 { // A program.
		t.Errorf("without a browser: %d", code.StatusCode)
	}
	v := b.visitor()
	_, back := v.leave(p, statusAPI, "page=ba-status/team")
	u, _ := url.Parse(b.url + statusAPI)
	jar.SetCookies(u, []*http.Cookie{{Name: "ba-status-login", Value: v.cookies["ba-status-login"].Value}})
	if code, to := browse(t, jar, "GET", back, ""); code != 303 || to != b.url+"/ba-status/team" {
		t.Fatalf("back: %d to %s", code, to)
	}
	if code, _ := browse(t, jar, "GET", b.url+"/ba-status/acme/", ""); code != 200 {
		t.Errorf("after the login: %d", code)
	}
}
