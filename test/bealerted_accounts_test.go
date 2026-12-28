package test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/command"
)

// ownAPI is where people log in to bealerted: the cookie must reach all its APIs.
const ownAPI = "/api/"

const ownRoutes = "route: {receiver: ops}\nreceivers: [{name: ops}]\n"

// bealertedProgram makes bealerted look like the other programs for the helpers.
func bealertedProgram(ctx context.Context, args []string, version string, stdout, stderr io.Writer) int {
	return runProgram(ctx, append(args, "--storage-path", ""), version, stdout, stderr)
}

var _ command.Runner = bealertedProgram

func startBealerted(t *testing.T, address, section string) *board {
	t.Helper()
	return startProgramAt(t, bealertedProgram, address, ownRoutes+section)
}

func localAccounts(t *testing.T) string {
	t.Helper()
	return `accounts: {users: [{name: alice, password_hash: "` + hashed(t, "one") + `", role: editor}, {name: bob, password_hash: "` + hashed(t, "two") + `"}]}` + "\n"
}

func (b *board) loginAt(api, user, password string) *http.Cookie {
	b.t.Helper()
	response, body := b.logged(nil, "POST", api+"login", `{"user":"`+user+`","password":"`+password+`"}`)
	if response.StatusCode != 200 || len(response.Cookies()) != 1 {
		b.t.Fatalf("login of %s: status %d: %s", user, response.StatusCode, body)
	}
	return response.Cookies()[0]
}

const silenceBody = `{"matchers":[{"name":"a","value":"b","isRegex":false}],"startsAt":"2020-01-01T00:00:00Z","endsAt":"2100-01-01T00:00:00Z","createdBy":"someone","comment":"c"}`
const recurringBody = `{"matchers":[{"name":"a","value":"b","isRegex":false}],"schedule":"0 2 * * *","timeZone":"UTC","duration":"1h","createdBy":"someone","comment":"c"}`

func TestBealertedAccounts(t *testing.T) {
	b := startBealerted(t, freeAddress(t), localAccounts(t))
	for path, want := range map[string]int{
		"/-/healthy": 200, "/-/ready": 200, "/health": 200, "/": 200, "/ba-ui/": 200, "/ba-ui/login.js": 200, "/api/login": 200,
		"/metrics": 401, "/api/v1/rules": 401, "/api/v2/alerts": 401, "/api/v2/status": 401, "/api/ui/v1/status": 401, "/api/bealerted/v1/status": 401,
		"/api/cluster/v1/changes": 401, "/other": 401, "/api/other": 401, "/api/saml-metadata": 404, "/ba-ui/../metrics": 401, "/ba-uix": 401,
	} {
		if response, _ := b.logged(nil, "GET", path, ""); response.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, response.StatusCode, want)
		}
	}
	alice, bob := b.loginAt(ownAPI, "alice", "one"), b.loginAt(ownAPI, "bob", "two")
	// Without a path, the browser takes the directory of the login, so all the APIs.
	if alice.Name != "bealerted-session" || alice.Path != "" || !alice.HttpOnly {
		t.Errorf("cookie = %+v", alice)
	}

	// Who can only read changes nothing, wherever it is.
	changes := map[string]string{
		"/api/v2/silences": silenceBody, "/api/v2/alerts": `[{"labels":{"alertname":"A"}}]`, "/api/bealerted/v1/recurring-silences": recurringBody,
		"/api/bealerted/v1/messages": `{"receiver":"ops","title":"t","text":"t"}`, "/api/ui/v1/receivers/test": `{"receiver":"ops"}`, "/api/bealerted/v1/rule-trial": `{"expr":"up"}`,
		"/api/ui/v1/digests/send": `{}`, "/api/ui/v1/digests/test": `{}`, "/api/ui/v1/reload": "", "/-/reload": "",
	}
	for path, body := range changes {
		if response, text := b.logged(bob, "POST", path, body); response.StatusCode != 403 || !strings.Contains(text, "can only read") {
			t.Errorf("viewer: %s: status %d: %s", path, response.StatusCode, text)
		}
		if response, _ := b.logged(nil, "POST", path, body); response.StatusCode != 401 {
			t.Errorf("nobody: %s: status %d", path, response.StatusCode)
		}
		if response, text := b.logged(alice, "POST", path, body); response.StatusCode == 401 || response.StatusCode == 403 {
			t.Errorf("editor: %s: status %d: %s", path, response.StatusCode, text)
		}
	}
	for path, want := range map[string]string{
		"/api/v2/silence/x": "DELETE", "/api/bealerted/v1/recurring-silences/x": "DELETE", "/api/v2/silences": "PUT",
	} {
		if status := b.status(bob, want, path, ""); status != 403 {
			t.Errorf("viewer: %s %s: status %d", want, path, status)
		}
	}
	for _, path := range []string{"/api/ui/v1/status", "/api/v2/silences", "/api/v1/rules", "/metrics", "/api/bealerted/v1/route?label=a%3Db"} {
		if status := b.status(bob, "GET", path, ""); status != 200 {
			t.Errorf("viewer: %s: status %d", path, status)
		}
	}
	if _, body := b.logged(bob, "GET", "/api/ui/v1/status", ""); !strings.Contains(body, `"session":{"accounts":true,"canEdit":false,"user":"bob"}`) {
		t.Errorf("status = %s", body)
	}

	// The page cannot choose the author, and a program tells for whom it acts.
	for _, path := range []string{"/api/v2/silences", "/api/bealerted/v1/recurring-silences"} {
		if _, body := b.logged(alice, "GET", path, ""); !strings.Contains(body, `"createdBy":"alice"`) || strings.Contains(body, "someone") {
			t.Errorf("%s = %s", path, body)
		}
	}
	b.user, b.passwd = "alice", "one"
	if response, body := b.logged(nil, "POST", "/api/v2/silences", silenceBody); response.StatusCode != 200 {
		t.Errorf("program: status %d: %s", response.StatusCode, body)
	}
	if _, body := b.logged(nil, "GET", "/api/v2/silences", ""); !strings.Contains(body, `"createdBy":"someone"`) {
		t.Errorf("silences = %s", body)
	}
	if logs := b.logs.String(); !strings.Contains(logs, "by=someone") || !strings.Contains(logs, "account=alice") {
		t.Errorf("logs = %s", logs)
	}
	b.user = ""

	if status := b.status(alice, "POST", ownAPI+"logout", ""); status != 200 {
		t.Errorf("logout: status %d", status)
	}
	if status := b.status(alice, "GET", "/api/v2/alerts", ""); status != 401 {
		t.Errorf("after the logout: status %d", status)
	}
}

// Without accounts, nothing changes: everyone who can connect can do everything.
func TestBealertedWithoutAccounts(t *testing.T) {
	b := startBealerted(t, freeAddress(t), "")
	if response, body := b.logged(nil, "POST", "/api/v2/silences", silenceBody); response.StatusCode != 200 {
		t.Errorf("status %d: %s", response.StatusCode, body)
	}
	if _, body := b.logged(nil, "GET", "/api/v2/silences", ""); !strings.Contains(body, `"createdBy":"someone"`) {
		t.Errorf("silences = %s", body)
	}
	if _, body := b.logged(nil, "GET", "/api/ui/v1/status", ""); !strings.Contains(body, `"session":{"accounts":false,"canEdit":true,"user":""}`) {
		t.Errorf("status = %s", body)
	}
	for _, path := range []string{"login", "provider-login", "saml-metadata"} {
		if status := b.status(nil, "GET", ownAPI+path, ""); status != 404 {
			t.Errorf("%s: status %d", path, status)
		}
	}
	if status := b.status(nil, "POST", "/api/ui/v1/reload", ""); status != 200 {
		t.Errorf("reload: status %d", status)
	}
	// A page of another site cannot use the address of a provider that does not exist.
	if status, _ := b.visitor().post(ownAPI+"saml-callback", url.Values{}); status != 403 {
		t.Errorf("form: status %d", status)
	}
}

func TestBealertedProviders(t *testing.T) {
	t.Run("oidc", func(t *testing.T) {
		p, address := newProvider(t), freeAddress(t)
		b := startBealerted(t, address, "accounts:\n"+strings.NewReplacer("ISSUER", p.URL, "BACK", "http://"+address+ownAPI+"oidc-callback").Replace(oidcSection)+"}\n")
		v := b.visitor()
		if to := v.login(p, ownAPI, "ba-ui/"); to != "/ba-ui/" {
			t.Fatalf("to %s: %s", to, b.logs)
		}
		if _, _, body := v.get("/api/ui/v1/status"); !strings.Contains(body, `"session":{"accounts":true,"canEdit":true,"user":"alex"}`) {
			t.Errorf("status = %s", body)
		}
		p.are("eve", "none")
		if to := b.visitor().login(p, ownAPI, "ba-ui/"); to != "/ba-ui/?login=refused" {
			t.Errorf("refused: to %s", to)
		}
	})
	t.Run("saml", func(t *testing.T) {
		p, address := newSAMLIDP(t), freeAddress(t)
		b := startBealerted(t, address, "accounts:\n"+strings.NewReplacer("METADATA", p.URL+"/metadata", "ACS", "http://"+address+ownAPI+"saml-callback").Replace(samlSection)+"}\n")
		v := b.visitor()
		if status, _, body := v.get(ownAPI + "saml-metadata"); status != 200 || !strings.Contains(body, `entityID="`+b.url+ownAPI+`saml-metadata"`) {
			t.Errorf("metadata: status %d: %s", status, body)
		}
		if to := v.samlLogin(p, ownAPI, "ba-ui/"); to != "/ba-ui/" {
			t.Fatalf("to %s: %s", to, b.logs)
		}
		if _, _, body := v.get("/api/ui/v1/status"); !strings.Contains(body, `"session":{"accounts":true,"canEdit":true,"user":"alex"}`) {
			t.Errorf("status = %s", body)
		}
		// Only this form may come from another site.
		if status, _ := v.post("/api/v2/silences", url.Values{}); status != 403 {
			t.Errorf("silence from another site: status %d", status)
		}
	})
}

func TestDigestRolesAfterReload(t *testing.T) {
	server := newChatServer(t)
	config := "route: {receiver: ops}\nreceivers: [{name: ops, webhook_configs: [{url: '" + server.URL + "'}]}]\n" +
		"digests: [{name: daily, schedule: '@daily', receiver: ops, period: 1h, send_empty: false}]\n"
	accounts := localAccounts(t)
	b := startProgram(t, bealertedProgram, config+accounts)
	alice := b.loginAt(ownAPI, "alice", "one")
	bob := b.loginAt(ownAPI, "bob", "two")
	const path = "/api/ui/v1/digests/"
	check := func(session *http.Cookie, want, deliveries int) {
		t.Helper()
		for _, action := range []string{"send", "test"} {
			before := len(server.all())
			if status := b.status(session, "POST", path+action, `{"name":"daily"}`); status != want {
				t.Errorf("%s: status %d, want %d", action, status, want)
			}
			if got := len(server.all()) - before; got != deliveries {
				t.Errorf("%s: got %d webhook requests, want %d", action, got, deliveries)
			}
		}
	}
	check(nil, http.StatusUnauthorized, 0)
	check(bob, http.StatusForbidden, 0)
	check(alice, http.StatusOK, 1)

	// Keep the same session while removing the editor role.
	b.configure(config + strings.Replace(accounts, "role: editor", "role: viewer", 1))
	if response, body := b.logged(alice, "POST", "/api/ui/v1/reload", ""); response.StatusCode != http.StatusOK {
		t.Fatalf("reload: status %d: %s", response.StatusCode, body)
	}
	if status := b.status(alice, "GET", path+"preview?name=daily", ""); status != http.StatusOK {
		t.Errorf("preview after reload: status %d", status)
	}
	check(alice, http.StatusForbidden, 0)
}

func TestBealertedAccountsReload(t *testing.T) {
	section := localAccounts(t)
	b := startBealerted(t, freeAddress(t), section)
	alice, bob := b.loginAt(ownAPI, "alice", "one"), b.loginAt(ownAPI, "bob", "two")
	reload := func(content string, want int, text string) {
		t.Helper()
		b.configure(content)
		if response, body := b.logged(alice, "POST", "/api/ui/v1/reload", ""); response.StatusCode != want || !strings.Contains(body, text) {
			t.Errorf("reload: status %d: %s", response.StatusCode, body)
		}
	}
	// Nothing changes with an invalid file, not even the accounts that come before the problem.
	invalid := strings.Replace(section, `role: editor`, `role: viewer`, 1)
	missing := "route: {receiver: ops}\nreceivers: [{name: ops, webhook_configs: [{url: \"http://127.0.0.1:1\", http_config: {tls_config: {ca_file: missing.pem}}}]}]\n"
	reload(missing+invalid, 500, "missing.pem")
	if status := b.status(alice, "POST", "/api/v2/silences", silenceBody); status != 200 {
		t.Errorf("after an invalid file: status %d", status)
	}
	reload(ownRoutes, 500, "a restart is needed to change accounts")
	reload(ownRoutes+strings.Replace(section, `"}]}`, `", role: editor}]}`, 1), 200, "OK")
	if status := b.status(bob, "POST", "/api/v2/silences", silenceBody); status != 200 {
		t.Errorf("new editor: status %d", status)
	}
	reload(ownRoutes+section[:strings.Index(section, ", {name: bob")]+"]}\n", 200, "OK")
	if status := b.status(bob, "GET", "/api/v2/alerts", ""); status != 401 {
		t.Errorf("removed user: status %d", status)
	}
	if status := b.status(alice, "GET", "/api/v2/alerts", ""); status != 200 {
		t.Errorf("the other one: status %d", status)
	}

	without := startBealerted(t, freeAddress(t), "")
	without.configure(ownRoutes + section)
	if response, body := without.logged(nil, "POST", "/-/reload", ""); response.StatusCode != 500 || !strings.Contains(body, "a restart is needed to change accounts") {
		t.Errorf("new accounts: status %d: %s", response.StatusCode, body)
	}
}

func TestBealertedAccountsConfig(t *testing.T) {
	directory := t.TempDir()
	file := func(content string) string {
		path := filepath.Join(directory, "bealerted.yml")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	section, hash := localAccounts(t), hashed(t, "three")
	provider := func(back string) string {
		return "accounts: {oidc: {issuer: https://id.example.com, client_id: a, editors: [ops], redirect_url: \"" + back + "\"}}\n"
	}
	cluster := "cluster: {peers: [\"http://127.0.0.1:1\"]}\n"
	for _, tt := range []struct {
		command, content string
		more             []string
		code             int
		want             string
	}{
		{"check", section, nil, 0, "users: 2\n"},
		{"check", provider("https://alerts.example.com/prefix/api/oidc-callback"), nil, 0, "users: 0, login with OpenID Connect"},
		{"check", provider("https://alerts.example.com/api/ba-dashboard/v1/oidc-callback"), nil, 1, "then /api/oidc-callback"},
		{"check", "accounts: {}\n", nil, 1, "accounts must have at least one user"},
		{"check", section + `web: {basic_auth_users: {carol: "` + hash + "\"}}\n", nil, 1, "accounts cannot be used with basic_auth_users"},
		{"run", section + `web: {basic_auth_users: {carol: "` + hash + "\"}}\n", nil, 1, "accounts cannot be used with basic_auth_users"},
		{"check", "accounts: {saml: {metadata_file: missing.xml, acs_url: \"https://a.example.com/api/saml-callback\", editors: [a]}}\n", nil, 1, "missing.xml"},
		{"run", "accounts: {saml: {metadata_file: missing.xml, acs_url: \"https://a.example.com/api/saml-callback\", editors: [a]}}\n", nil, 1, "missing.xml"},
		{"run", section, []string{"--listen", ""}, 2, "accounts need --listen"},
		{"run", section + cluster, []string{"--listen", "127.0.0.1:0"}, 1, "needs a token"},
	} {
		var output bytes.Buffer
		args := append([]string{tt.command, "--config", file(ownRoutes + tt.content)}, tt.more...)
		var code int
		if tt.command == "check" {
			code = runProgram(t.Context(), args, "", &output, &output)
		} else {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			code = runCLI(ctx, &output, append(args, "--storage-path", "")...)
			stop()
		}
		if code != tt.code || !strings.Contains(output.String(), tt.want) {
			t.Errorf("%s %v: code %d, want %d with %q: %s", tt.command, tt.more, code, tt.code, tt.want, output.String())
		}
	}
}
