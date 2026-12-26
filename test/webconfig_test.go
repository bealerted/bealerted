package test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/service"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// authority signs certificates.
type authority struct {
	t    *testing.T
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newAuthority(t *testing.T) *authority {
	t.Helper()
	a := &authority{t: t}
	a.pem, _ = a.issue("authority")
	return a
}

// issue returns a certificate for a name and 127.0.0.1, and its key. The first one is the
// authority itself.
func (a *authority) issue(name string) (cert, key string) {
	a.t.Helper()
	return a.issueFor(name, time.Hour, time.Hour)
}

// issueFor is the same, with the time since the start of the certificate and the time before its end.
func (a *authority) issueFor(name string, since, left time.Duration) (cert, key string) {
	a.t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		a.t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		a.t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-since), NotAfter: time.Now().Add(left),
		DNSNames: []string{name}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, BasicConstraintsValid: true,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	parent, signer := a.cert, a.key
	if parent == nil {
		template.IsCA, template.KeyUsage = true, x509.KeyUsageCertSign
		parent, signer = template, private
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, private.Public(), signer)
	if err != nil {
		a.t.Fatal(err)
	}
	if a.cert == nil {
		if a.cert, err = x509.ParseCertificate(der); err != nil {
			a.t.Fatal(err)
		}
		a.key = private
	}
	encoded, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		a.t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: encoded}))
}

// client trusts the authority, and may have a certificate. It opens a connection for each
// request.
func (a *authority) client(name string) *http.Client {
	a.t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(a.cert)
	config := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, ClientSessionCache: tls.NewLRUClientSessionCache(0)}
	if name != "" {
		cert, err := tls.X509KeyPair(pair(a.issue(name)))
		if err != nil {
			a.t.Fatal(err)
		}
		// Sent even if the server does not know its authority.
		config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil }
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: config, DisableKeepAlives: true, ForceAttemptHTTP2: true}}
}

func pair(cert, key string) ([]byte, []byte) { return []byte(cert), []byte(key) }

func hashed(t *testing.T, password string) string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(hash)
}

func users(t *testing.T, list ...string) string {
	t.Helper()
	text := "basic_auth_users:\n"
	for _, one := range list {
		name, password, _ := strings.Cut(one, ":")
		text += fmt.Sprintf("  %s: %s\n", name, hashed(t, password))
	}
	return text
}

const useTLS = "tls_server_config: {cert_file: cert.pem, key_file: key.pem}\n"

// startWeb runs a service that receives alerts, with a web configuration.
func startWeb(t *testing.T, conf string, files map[string]string) *running {
	t.Helper()
	r := storedRunning(t, "http://127.0.0.1:1")
	r.signals = make(chan os.Signal)
	for name, content := range files {
		r.write(name, content)
	}
	r.write("web.yml", conf)
	log := slog.New(slog.NewTextHandler(r.logs, nil))
	web, err := webconfig.Load(filepath.Join(r.dir, "web.yml"), log)
	if err != nil {
		t.Fatal(err)
	}
	s, err := service.New(service.Options{Alertmanager: filepath.Join(r.dir, "am.yml"), Web: web}, log)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.url = "http://" + listener.Addr().String()
	if web.TLS() {
		r.url = "https://" + listener.Addr().String()
	}
	r.stop = runInBackground(func(ctx context.Context) { s.Run(ctx, r.signals, listener) })
	t.Cleanup(r.stop)
	return r
}

// ask sends a request with "user:password", or without if it is empty. The status is 0 if
// the connection fails.
func (r *running) ask(client *http.Client, method, path, login string) (int, http.Header) {
	r.t.Helper()
	request, err := http.NewRequest(method, r.url+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	if user, password, ok := strings.Cut(login, ":"); ok {
		request.SetBasicAuth(user, password)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil
	}
	defer func() { _ = response.Body.Close() }()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		r.t.Fatal(err)
	}
	return response.StatusCode, response.Header
}

func TestWebPasswords(t *testing.T) {
	t.Parallel()
	r := startWeb(t, users(t, "alice:wonder", "bob:builder", "empty:"), nil)
	for _, tt := range []struct {
		login string
		want  int
	}{
		{"", 401},
		{"alice:wonder", 200},
		{"alice:wonder", 200}, // Known, so without its hash.
		{"alice:wonders", 401},
		{"alice:", 401},
		{"alice:builder", 401},
		{"bob:builder", 200},
		{"Bob:builder", 401},
		{"carol:wonder", 401},
		{"carol:builder", 401},
		{":", 401},
		{"empty:", 200},
		{"empty:x", 401},
	} {
		for _, path := range []string{"/api/v2/alerts", "/metrics", "/ba-ui/", "/ba-ui/lib.js", "/api/ui/v1/status", "/api/v1/rules"} {
			status, header := r.ask(http.DefaultClient, "GET", path, tt.login)
			if status != tt.want {
				t.Errorf("%q %s: status %d, want %d", tt.login, path, status, tt.want)
			}
			if asked := header.Get("WWW-Authenticate") != ""; asked != (tt.want == 401) {
				t.Errorf("%q %s: WWW-Authenticate = %t", tt.login, path, asked)
			}
		}
	}
	for path, want := range map[string]int{
		"/-/healthy": 200, "/-/ready": 200, "/health": 200, // They say nothing.
		"/": 401, "/nothing": 401, "/-/healthy/": 401, "//-/healthy": 401, "/-/healthy/../../metrics": 401, "/api/cluster/v1/changes": 401,
	} {
		if status, _ := r.ask(http.DefaultClient, "GET", path, ""); status != want {
			t.Errorf("%s: status %d, want %d", path, status, want)
		}
	}
	for login, want := range map[string]int{"": 401, "alice:wonder": 200} {
		if status, _ := r.ask(http.DefaultClient, "POST", "/-/reload", login); status != want {
			t.Errorf("reload as %q: status %d, want %d", login, status, want)
		}
	}
	request, err := http.NewRequest("GET", r.url+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"Bearer ", "Bearer x", "Basic", "Basic !", "Basic YWxpY2U="} {
		request.Header.Set("Authorization", value)
		if status, _ := r.do(request); status != 401 {
			t.Errorf("%q: status %d", value, status)
		}
	}
	if logs := r.logs.String(); strings.Contains(logs, "wonder") || strings.Contains(logs, "$2") {
		t.Errorf("the logs have a password: %s", logs)
	}
}

func TestWebPasswordChange(t *testing.T) {
	t.Parallel()
	r := startWeb(t, users(t, "alice:first", "bob:bob"), nil)
	want := func(login string, want int) {
		t.Helper()
		waitFor(t, fmt.Sprintf("status %d for %s", want, login), func() bool {
			status, _ := r.ask(http.DefaultClient, "GET", "/metrics", login)
			return status == want
		})
	}
	want("alice:first", 200)
	want("bob:bob", 200)
	r.write("web.yml", users(t, "alice:second"))
	want("alice:second", 200)
	want("alice:first", 401)
	want("bob:bob", 401)

	for name, tt := range map[string]struct{ content, want string }{
		"invalid":     {"basic_auth_users: {alice: my-secret}\n", "must be a bcrypt hash"},
		"half":        {"basic_auth", "must be a mapping"},
		"empty":       {"", "a restart is needed"},
		"no password": {"http_server_config: {http2: true}\n", "a restart is needed"},
	} {
		r.logs.Reset()
		r.write("web.yml", tt.content)
		waitFor(t, name, func() bool {
			if status, _ := r.ask(http.DefaultClient, "GET", "/metrics", ""); status != 401 {
				t.Fatalf("%s: status %d without a password", name, status)
			}
			return strings.Contains(r.logs.String(), tt.want)
		})
		want("alice:second", 200)
		if status, _ := r.ask(http.DefaultClient, "POST", "/-/reload", "alice:second"); status != 500 {
			t.Errorf("%s: reload: status %d", name, status)
		}
		if logs := r.logs.String(); strings.Contains(logs, "my-secret") || strings.Count(logs, "invalid web configuration") != 1 {
			t.Errorf("%s: logs = %s", name, logs)
		}
	}
	r.logs.Reset()
	r.remove("web.yml")
	waitFor(t, "error", func() bool {
		status, _ := r.ask(http.DefaultClient, "GET", "/metrics", "")
		return status == 401 && strings.Contains(r.logs.String(), "no such file")
	})
	time.Sleep(1100 * time.Millisecond) // The files are read again.
	if status, _ := r.ask(http.DefaultClient, "GET", "/metrics", "alice:second"); status != 200 || strings.Count(r.logs.String(), "invalid web configuration") != 1 {
		t.Errorf("status %d, the error must be logged once: %s", status, r.logs)
	}
	r.write("web.yml", users(t, "alice:third"))
	// A reload does not wait.
	select {
	case r.signals <- os.Interrupt:
	case <-time.After(10 * time.Second):
		t.Fatal("no reload")
	}
	want("alice:third", 200)
}

func TestWebHeadersAndRate(t *testing.T) {
	t.Parallel()
	r := startWeb(t, `
http_server_config:
  headers: {X-Frame-Options: deny, X-Content-Type-Options: nosniff, Strict-Transport-Security: max-age=60, Content-Security-Policy: "default-src *"}
rate_limit: {interval: 1h, burst: 2}
`, nil)
	for i, want := range []int{200, 200, 429, 429} {
		status, header := r.ask(http.DefaultClient, "GET", "/ba-ui/", "")
		if status != want || header.Get("X-Frame-Options") != "deny" || header.Get("Strict-Transport-Security") != "max-age=60" {
			t.Errorf("request %d: status %d, want %d: %v", i, status, want, header)
		}
		// The policy of ba-ui remains, as it is stricter.
		if policy := header.Get("Content-Security-Policy"); (policy == "default-src *") != (want == 429) {
			t.Errorf("policy = %q", policy)
		}
	}
	if status, _ := r.ask(http.DefaultClient, "GET", "/-/healthy", ""); status != 200 {
		t.Errorf("health: status %d", status)
	}
	r.write("web.yml", "rate_limit: {interval: 1h, burst: 2}\n") // Not a new allowance.
	time.Sleep(1100 * time.Millisecond)
	if status, header := r.ask(http.DefaultClient, "GET", "/metrics", ""); status != 429 || header.Get("X-Frame-Options") != "" {
		t.Errorf("status %d, headers %v", status, header)
	}
	r.write("web.yml", "")
	waitFor(t, "no limit", func() bool { status, _ := r.ask(http.DefaultClient, "GET", "/metrics", ""); return status == 200 })
}

func TestWebTLS(t *testing.T) {
	t.Parallel()
	a, other := newAuthority(t), newAuthority(t)
	cert, key := a.issue("one")
	r := startWeb(t, useTLS+users(t, "alice:wonder"), map[string]string{"cert.pem": cert, "key.pem": key})
	client := a.client("")
	served := func() (string, string) {
		t.Helper()
		// A new client: a resumed session has the certificate of the first one.
		response, err := a.client("").Get(r.url + "/-/healthy")
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.TLS.PeerCertificates[0].Subject.CommonName, response.Proto
	}
	if name, proto := served(); name != "one" || proto != "HTTP/2.0" {
		t.Errorf("certificate %s, %s", name, proto)
	}
	if status, _ := r.ask(client, "GET", "/metrics", ""); status != 401 {
		t.Errorf("status %d without a password", status)
	}
	if status, _ := r.ask(client, "GET", "/metrics", "alice:wonder"); status != 200 {
		t.Errorf("status %d with a password", status)
	}
	if status, _ := r.ask(other.client(""), "GET", "/-/healthy", ""); status != 0 {
		t.Errorf("status %d with another authority", status)
	}
	response, err := http.Get(strings.Replace(r.url, "https", "http", 1) + "/-/healthy")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 400 {
		t.Errorf("status %d without HTTPS", response.StatusCode)
	}

	// The certificate is renewed, one file after the other.
	cert, key = a.issue("two")
	r.write("cert.pem", cert)
	waitFor(t, "error", func() bool {
		name, _ := served()
		return name == "one" && strings.Contains(r.logs.String(), "invalid certificate or key")
	})
	r.write("key.pem", key)
	waitFor(t, "new certificate", func() bool { name, _ := served(); return name == "two" })

	r.write("web.yml", users(t, "alice:wonder"))
	waitFor(t, "refusal", func() bool {
		name, _ := served()
		return name == "two" && strings.Contains(r.logs.String(), "a restart is needed")
	})
	r.write("web.yml", useTLS+users(t, "alice:wonder")+"http_server_config: {http2: false}\n")
	waitFor(t, "HTTP/1.1", func() bool { _, proto := served(); return proto == "HTTP/1.1" })
	r.write("web.yml", "tls_server_config: {cert_file: cert.pem, key_file: key.pem, min_version: TLS13}\n"+users(t, "alice:wonder"))
	old := a.client("")
	old.Transport.(*http.Transport).TLSClientConfig.MaxVersion = tls.VersionTLS12
	waitFor(t, "TLS 1.3 only", func() bool { status, _ := r.ask(old, "GET", "/-/healthy", ""); return status == 0 })
}

func TestWebClientCertificates(t *testing.T) {
	t.Parallel()
	a, other := newAuthority(t), newAuthority(t)
	cert, key := a.issue("server")
	conf := func(more string) string {
		return "tls_server_config: {cert_file: cert.pem, key_file: key.pem, " + more + "}\n"
	}
	stranger := other.client("alice")
	stranger.Transport.(*http.Transport).TLSClientConfig.RootCAs = a.client("").Transport.(*http.Transport).TLSClientConfig.RootCAs
	for name, tt := range map[string]struct {
		conf                         string
		none, alice, bob, unverified int
	}{
		"verified":    {"client_ca_file: ca.pem, client_auth_type: RequireAndVerifyClientCert", 0, 200, 200, 0},
		"names":       {"client_ca_file: ca.pem, client_auth_type: RequireAndVerifyClientCert, client_allowed_sans: [alice, x]", 0, 200, 0, 0},
		"no name":     {"client_ca_file: ca.pem, client_auth_type: RequireAndVerifyClientCert, client_allowed_sans: []", 0, 0, 0, 0},
		"any":         {"client_auth_type: RequireAnyClientCert", 0, 200, 200, 200},
		"old name":    {"client_auth_type: RequireClientCert", 0, 200, 200, 200},
		"if given":    {"client_ca_file: ca.pem, client_auth_type: VerifyClientCertIfGiven", 200, 200, 200, 0},
		"given, name": {"client_ca_file: ca.pem, client_auth_type: VerifyClientCertIfGiven, client_allowed_sans: [alice]", 200, 200, 0, 0},
		"none":        {"client_auth_type: NoClientCert", 200, 200, 200, 200},
	} {
		t.Run(name, func(t *testing.T) {
			r := startWeb(t, conf(tt.conf), map[string]string{"cert.pem": cert, "key.pem": key, "ca.pem": a.pem})
			for who, one := range map[string]struct {
				client *http.Client
				want   int
			}{"none": {a.client(""), tt.none}, "alice": {a.client("alice"), tt.alice}, "bob": {a.client("bob"), tt.bob}, "stranger": {stranger, tt.unverified}} {
				for range 2 { // The second one could resume a session.
					if status, _ := r.ask(one.client, "GET", "/metrics", ""); status != one.want {
						t.Errorf("%s: status %d, want %d", who, status, one.want)
					}
				}
			}
		})
	}

	r := startWeb(t, conf("client_ca_file: ca.pem, client_auth_type: RequireAndVerifyClientCert"), map[string]string{"cert.pem": cert, "key.pem": key, "ca.pem": a.pem})
	alice := a.client("alice")
	if status, _ := r.ask(alice, "GET", "/metrics", ""); status != 200 {
		t.Errorf("status %d", status)
	}
	r.write("web.yml", conf("client_auth_type: NoClientCert"))
	time.Sleep(1100 * time.Millisecond)
	if status, _ := r.ask(a.client(""), "GET", "/metrics", ""); status != 0 {
		t.Errorf("status %d: a certificate is no longer needed", status)
	}
	r.write("web.yml", conf("client_ca_file: ca.pem, client_auth_type: RequireAndVerifyClientCert"))
	r.write("ca.pem", other.pem)
	waitFor(t, "another authority", func() bool { status, _ := r.ask(alice, "GET", "/metrics", ""); return status == 0 })
	if status, _ := r.ask(stranger, "GET", "/metrics", ""); status != 200 {
		t.Errorf("status %d with the new authority", status)
	}
}

func TestWebErrors(t *testing.T) {
	dir := t.TempDir()
	a := newAuthority(t)
	cert, key := a.issue("server")
	_, wrong := a.issue("wrong")
	for name, content := range map[string]string{"cert.pem": cert, "key.pem": key, "wrong.pem": wrong, "ca.pem": a.pem, "empty.pem": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const files = "tls_server_config: {cert_file: cert.pem, key_file: key.pem, "
	for _, tt := range []struct{ conf, want string }{
		{"", ""},
		{"# nothing\n", ""},
		{"tls_server_config:\nhttp_server_config:\nbasic_auth_users:\nrate_limit:\n", ""},
		{useTLS, ""},
		{"tls_server_config: {cert_file: " + dir + "/cert.pem, key_file: " + dir + "/key.pem}", ""},
		{fmt.Sprintf("tls_server_config: {cert: %q, key: %q}", cert, key), ""},
		{files + "min_version: TLS10, max_version: TLS12, cipher_suites: [TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256], curve_preferences: [X25519, CurveP256], prefer_server_cipher_suites: false}", ""},
		{"rate_limit: {interval: 0s}", ""},
		{"[]", "web.yml:1:1: the web configuration must be a mapping"},
		{"a: 1", `web.yml:1:1: unknown field "a"`},
		{"{}\n---\n{}", "single YAML document"},
		{"rate_limit: {interval: 1s}", "burst must be at least 1"},
		{"rate_limit: {interval: -1s, burst: 1}", "must not be negative"},
		{"http_server_config: {headers: {X-Other: a}}", `the header "X-Other" cannot be set`},
		{"http_server_config: {headers: {X-Frame-Options: secret}}", "want deny or sameorigin"},
		{"basic_auth_users: {alice: secret}", `web.yml:1:19: the password of the user "alice" must be a bcrypt hash`},
		{"basic_auth_users: {alice: }", "must be a bcrypt hash"},
		{"basic_auth_users: {alice: [secret]}", `invalid value for "basic_auth_users"`},
		{`basic_auth_users: {"a:b": secret}`, "nor contain a colon"},
		{"tls_server_config: {}", "needs cert_file"},
		{"tls_server_config: {cert_file: cert.pem}", "needs key_file"},
		{"tls_server_config: {key_file: key.pem}", "needs cert_file"},
		{"tls_server_config: {cert_file: none.pem, key_file: key.pem}", "no such file"},
		{"tls_server_config: {cert_file: cert.pem, key_file: wrong.pem}", "invalid certificate or key"},
		{"tls_server_config: {cert_file: empty.pem, key_file: key.pem}", "invalid certificate or key"},
		{"tls_server_config: {cert: secret, key: secret}", "invalid certificate or key"},
		{files + "min_version: SSL3}", "unknown min_version"},
		{files + "max_version: secret}", "unknown max_version"},
		{files + "min_version: TLS13, max_version: TLS12}", "higher than max_version"},
		{files + "cipher_suites: [TLS_RSA_WITH_RC4_128_SHA]}", "unknown or insecure cipher"},
		{files + "curve_preferences: [P1]}", "unknown curve"},
		{files + "client_auth_type: Maybe}", "unknown client_auth_type"},
		{files + "client_ca_file: ca.pem}", "needs client_auth_type"},
		{files + "client_allowed_sans: [a]}", "needs client_auth_type"},
		{files + "client_ca_file: empty.pem, client_auth_type: RequireAndVerifyClientCert}", "no certificate found"},
		{files + "client_auth_type: RequireAndVerifyClientCert}", "needs client_ca_file"},
		{files + "client_auth_type: VerifyClientCertIfGiven}", ""},
		{files + "cipher_suites: [TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384]}", "for HTTP/2"},
		{files + "cipher_suites: [TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384], min_version: TLS13}", ""},
		{files + "cipher_suites: [TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384]}\nhttp_server_config: {http2: false}", ""},
	} {
		path := writeRules(t, dir, "web.yml", tt.conf)
		_, err := webconfig.Load(path, slog.New(slog.DiscardHandler))
		if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want %q", tt.conf, err, tt.want)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("the error has a secret: %v", err)
		}
	}
}

// The instances use the token instead of a password, and may need a certificate.
func TestWebCluster(t *testing.T) {
	t.Parallel()
	a := newAuthority(t)
	cert, key := a.issue("server")
	m := &members{t: t, server: newChatServer(t)}
	for range 2 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		m.peers = append(m.peers, &url.URL{Scheme: "https", Host: listener.Addr().String()})
		m.listeners = append(m.listeners, listener)
		r := storedRunning(t, m.server.URL)
		for name, content := range map[string]string{
			"cert.pem": cert, "key.pem": key, "ca.pem": a.pem,
			"web.yml": "tls_server_config: {cert_file: cert.pem, key_file: key.pem, client_ca_file: ca.pem, client_auth_type: RequireAndVerifyClientCert}\nrate_limit: {interval: 1h, burst: 5}\n" + users(t, "alice:wonder"),
		} {
			r.write(name, content)
		}
		m.list = append(m.list, r)
	}
	m.changes = func(i int, o *service.Options) {
		dir := m.list[i].dir
		var err error
		if o.Web, err = webconfig.Load(filepath.Join(dir, "web.yml"), slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		if _, err := service.New(*o, slog.New(slog.DiscardHandler)); err == nil || !strings.Contains(err.Error(), "needs a token") {
			t.Errorf("without a token: error = %v", err)
		}
		o.PeerToken = "shared"
		if o.PeerTLS, err = (httpclient.TLS{CAFile: filepath.Join(dir, "ca.pem"), CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem")}).Load(); err != nil {
			t.Fatal(err)
		}
	}
	m.start(0)
	m.start(1)
	for _, r := range m.list {
		waitForLong(t, "connection", func() bool { return strings.Contains(r.logs.String(), "connected to an instance of the cluster") })
		client := a.client("client")
		for login, want := range map[string]int{"": 401, "alice:wonder": 401} { // The password is not for the cluster.
			if status, _ := r.ask(client, "GET", "/api/cluster/v1/changes", login); status != want {
				t.Errorf("%q: status %d, want %d", login, status, want)
			}
		}
		request, err := http.NewRequest("GET", r.url+"/api/v2/silences", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer shared")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != 401 {
			t.Errorf("status %d: the token of the cluster opens the rest of the API", response.StatusCode)
		}
	}
}

func TestWebCLI(t *testing.T) {
	dir := t.TempDir()
	a := newAuthority(t)
	cert, key := a.issue("server")
	for name, content := range map[string]string{"cert.pem": cert, "key.pem": key} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	am := writeRules(t, dir, "am.yml", routingFile)
	good, bad := writeRules(t, dir, "web.yml", useTLS+users(t, "alice:wonder")), writeRules(t, dir, "bad.yml", "a: 1")
	plain, nothing := writeRules(t, dir, "plain.yml", users(t, "alice:wonder")), writeRules(t, dir, "nothing.yml", "")
	peer := []string{"run", "--listen", "127.0.0.1:0", "--alertmanager-config", am, "--storage-path", "", "--cluster-peer", "http://127.0.0.1:1"}
	for _, tt := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"check", "--web-config-file", good}, 0, "valid, HTTPS: true, users: 1"},
		{[]string{"check", "--web-config-file", nothing, "--alertmanager-config", am}, 0, "valid, HTTPS: false, users: 0"},
		{[]string{"check", "--web-config-file", bad, "--alertmanager-config", am}, 1, "unknown field"},
		{[]string{"run", "--web-config-file", good, "--alertmanager-config", am, "--listen", ""}, 2, "needs --listen"},
		{[]string{"run", "--web-config-file", bad, "--alertmanager-config", am}, 1, "unknown field"},
		{append(peer, "--web-config-file", good), 1, "needs a token"},
		{append(peer, "--cluster-cert-file", dir+"/cert.pem"), 2, "need each other"},
		{append(peer, "--cluster-ca-file", dir+"/none.pem"), 1, "no such file"},
		{[]string{"run", "--alertmanager-config", am, "--cluster-ca-file", dir + "/cert.pem"}, 2, "need --cluster-peer"},
	} {
		var output bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if code := runProgram(ctx, tt.args, "", &output, &output); code != tt.code || !strings.Contains(output.String(), tt.want) {
			t.Errorf("%v: exit code = %d: %s", tt.args, code, &output)
		}
		cancel()
	}

	const open, clear = "anyone who can connect", "the passwords are sent in clear"
	for _, tt := range []struct{ listen, web, warning string }{
		{"0.0.0.0:0", "", open},
		{"0.0.0.0:0", nothing, open},
		{"0.0.0.0:0", plain, clear},
		{"0.0.0.0:0", good, ""},
		{"127.0.0.1:0", "", ""},
		{"127.0.0.1:0", plain, ""},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		var logs safeBuffer
		done := make(chan int)
		args := []string{"run", "--listen", tt.listen, "--alertmanager-config", am, "--storage-path", ""}
		if tt.web != "" {
			args = append(args, "--web-config-file", tt.web)
		}
		go func() { done <- runCLI(ctx, &logs, args...) }()
		waitFor(t, "start", func() bool { return strings.Contains(logs.String(), "started") })
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("%v: exit code = %d", args, code)
		}
		for _, warning := range []string{open, clear} {
			if got := strings.Contains(logs.String(), warning); got != (warning == tt.warning) {
				t.Errorf("%s with %q: warning %q = %t", tt.listen, filepath.Base(tt.web), warning, got)
			}
		}
	}
}

// The links of the notifications use HTTPS if bealerted does.
func TestWebExternalURL(t *testing.T) {
	dir := t.TempDir()
	a := newAuthority(t)
	cert, key := a.issue("server")
	for name, content := range map[string]string{"cert.pem": cert, "key.pem": key} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	web := writeRules(t, dir, "web.yml", useTLS)
	for external, want := range map[string]string{"": "https://", "http://alerts.example.com": "http://alerts.example.com"} {
		bodies := make(chan string, 10)
		server := http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			bodies <- string(body)
		})}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = server.Serve(listener) }()
		am := writeRules(t, dir, "am.yml", "route: {receiver: a, group_wait: 0s}\nreceivers: [{name: a, webhook_configs: [{url: 'http://"+listener.Addr().String()+"'}]}]\n")
		free, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := free.Addr().String()
		_ = free.Close()
		ctx, cancel := context.WithCancel(context.Background())
		var logs safeBuffer
		done := make(chan int)
		go func() {
			done <- runCLI(ctx, &logs, "run", "--listen", address, "--alertmanager-config", am, "--storage-path", "", "--web-config-file", web, "--external-url", external)
		}()
		waitFor(t, "start", func() bool { return strings.Contains(logs.String(), "started") })
		response, err := a.client("").Post("https://"+address+"/api/v2/alerts", "application/json", strings.NewReader(`[{"labels": {"alertname": "A"}}]`))
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		select {
		case body := <-bodies:
			if !strings.Contains(body, `"externalURL":"`+want) {
				t.Errorf("%q: body = %s", external, body)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("no notification: %s", logs.String())
		}
		cancel()
		<-done
		_ = server.Close()
	}
}

// A page of another site can make a browser use its name for the address of bealerted.
func TestAllowedHosts(t *testing.T) {
	m := newMetrics(t, map[string][]string{"up": {"a"}})
	base := source(m.URL) + "external_url: https://public.example.com/alerts\n"
	r := startService(t, base, map[string]string{"r.yml": ruleGroup("g", "alert: A, expr: up")})
	status := func(method, path, host string) int {
		t.Helper()
		request, err := http.NewRequest(method, r.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Host = host
		code, body := r.do(request)
		if code == 403 && !strings.Contains(body, "allowed_hosts") {
			t.Errorf("%s: %s", host, body)
		}
		return code
	}
	if code := status("GET", "/api/v1/rules", "any.example.org"); code != 200 {
		t.Errorf("without the setting: status %d", code)
	}
	// A reload is enough.
	r.write("bealerted.conf", base+"web: {allowed_hosts: [Alerts.example.com, bealerted]}\n")
	r.reload()
	for host, want := range map[string]int{
		"alerts.example.com": 200, "ALERTS.example.com.:8880": 200, "bealerted:8880": 200, "public.example.com": 200,
		"localhost:8880": 200, "127.0.0.1": 200, "192.0.2.1:8880": 200, "[::1]:8880": 200, "[::1]": 200,
		"evil.example.org": 403, "evil.example.org:8880": 403, "alerts.example.com.evil.org": 403, "x.alerts.example.com": 403, "localhost.evil.org": 403,
	} {
		for _, path := range []string{"/api/v1/rules", "/metrics", "/ba-ui/", "/api/v2/status"} {
			if code := status("GET", path, host); (code == 403) != (want == 403) {
				t.Errorf("%s%s: status %d, want %d", host, path, code, want)
			}
		}
	}
	if code := status("POST", "/-/reload", "evil.example.org"); code != 403 {
		t.Errorf("reload: status %d", code)
	}
	if code := status("GET", "/-/ready", "evil.example.org"); code != 200 { // It tells nothing else.
		t.Errorf("health: status %d", code)
	}
	r.write("bealerted.conf", base)
	r.reload()
	if code := status("GET", "/api/v1/rules", "evil.example.org"); code != 200 {
		t.Errorf("once removed: status %d", code)
	}
}

// The other instances of a cluster use the names that they are given, with the token or not.
func TestAllowedHostsPeers(t *testing.T) {
	r := &running{t: t, dir: t.TempDir()}
	r.write("bealerted.conf", "web: {allowed_hosts: [alerts.example.com]}\nroute: {receiver: r}\nreceivers: [{name: r}]\n")
	s, err := service.New(service.Options{
		Config: filepath.Join(r.dir, "bealerted.conf"), PeerTimeout: time.Second,
		Peers:       []*url.URL{{Scheme: "http", Host: "peer.example.com:8880"}},
		ExternalURL: &url.URL{Scheme: "https", Host: "option.example.com"},
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]int{"peer.example.com:8880": 200, "option.example.com": 200, "alerts.example.com": 200, "other.example.com": 403} {
		request := httptest.NewRequest("GET", "/api/v2/status", nil)
		request.Host = host
		answer := httptest.NewRecorder()
		if s.Handler().ServeHTTP(answer, request); answer.Code != want {
			t.Errorf("%s: status %d, want %d", host, answer.Code, want)
		}
	}
}
