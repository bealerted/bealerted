package test

import (
	"crypto/tls"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bealerted/bealerted/internal/inventory"
)

// secureServer has a certificate that can be replaced, and counts the requests.
type secureServer struct {
	*httptest.Server
	t         *testing.T
	authority *authority
	current   atomic.Pointer[tls.Certificate]
	requests  atomic.Int64
	address   string
}

func newSecureServer(t *testing.T, a *authority, name string, since, left time.Duration) *secureServer {
	t.Helper()
	s := &secureServer{t: t, authority: a}
	s.use(name, since, left)
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		s.requests.Add(1)
		_, _ = io.WriteString(w, "1.0")
	}))
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	// httptest adds its own certificate to the configuration, which would be used without a name.
	s.TLS = &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*s.current.Load()}}, nil
	}}
	s.StartTLS()
	t.Cleanup(s.Close)
	s.address = s.Listener.Addr().String()
	return s
}

func (s *secureServer) use(name string, since, left time.Duration) {
	s.t.Helper()
	one, err := tls.X509KeyPair(pair(s.authority.issueFor(name, since, left)))
	if err != nil {
		s.t.Fatal(err)
	}
	s.current.Store(&one)
}

// waitCertificate waits for the states of the certificates of a service, in their order.
func (b *board) waitCertificate(service, want string) []inventory.Certificate {
	b.t.Helper()
	var all []inventory.Certificate
	var got string
	b.t.Cleanup(func() {
		if b.t.Failed() {
			b.t.Logf("%s: wanted %q, last %q", service, want, got)
		}
	})
	waitFor(b.t, service+": "+want, func() bool {
		all = b.inventory()[service].Certificates
		states := make([]string, len(all))
		for i, one := range all {
			states[i] = one.State
		}
		got = strings.Join(states, " ")
		return got == want
	})
	return all
}

func TestInventoryCertificates(t *testing.T) {
	a := newAuthority(t)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, []byte(a.pem), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := newSecureServer(t, a, "valid", 30*day, 60*day)
	soon := newSecureServer(t, a, "soon", 80*day, 10*day)
	expired := newSecureServer(t, a, "expired", 90*day, -day)
	short := newSecureServer(t, a, "short", 3*day, 3*day) // Short lives are common, and renewed late.
	plain := newProjects(t, map[string]string{"/": "1.0"})
	secure := func(s *secureServer) string {
		return `version: {url: "` + s.URL + `/secret-path", tls: {ca_file: "` + ca + `"}}`
	}
	version := `version: {url: "` + plain.URL + `/"}`
	b := startProgram(t, inventory.Run, `services:
  - {name: valid, `+secure(valid)+`, link: "`+valid.URL+`/login"}
  - {name: soon, `+secure(soon)+`}
  - {name: expired, `+secure(expired)+`}
  - {name: short, `+secure(short)+`}
  - {name: link, `+version+`, link: "`+valid.URL+`"}
  - {name: chosen, `+version+`, link: "https://127.0.0.1:1", certificates: {addresses: ["`+soon.address+`", "`+valid.URL+`"], warn_before: 5d}}
  - {name: early, `+secure(valid)+`, certificates: {warn_before: 70d}}
  - {name: plain, `+version+`, link: "http://a"}
  - {name: "off", `+secure(valid)+`, certificates: {enabled: false}}
  - {name: notls, `+version+`, certificates: {addresses: ["`+strings.TrimPrefix(plain.URL, "http://")+`"]}}
`)
	one := b.waitCertificate("valid", "valid")[0] // Once, even if two addresses use it.
	if one.Address != valid.address || one.Issuer != "authority" || one.Problem != "" || one.Check.ReadAt.IsZero() {
		t.Errorf("valid: %+v", one)
	}
	if left := time.Until(one.ExpiresAt); left < 59*day || left > 60*day {
		t.Errorf("it expires in %s", left)
	}
	b.waitCertificate("soon", "expiring")
	b.waitCertificate("short", "valid")
	b.waitCertificate("chosen", "valid valid")
	b.waitCertificate("early", "expiring")
	b.waitCertificate("plain", "")
	b.waitCertificate("off", "")
	// The service refuses to be read because of its certificate, which is still known.
	if one = b.waitCertificate("expired", "expired")[0]; one.Check.Error != "" || one.Problem != "" {
		t.Errorf("expired: %+v", one)
	}
	waitFor(t, "the error of the version", func() bool { return strings.Contains(b.inventory()["expired"].RunningCheck.Error, "expired") })
	// Nobody told ba-inventory to trust this authority: the end is known, but the page tells it.
	if one = b.waitCertificate("link", "valid")[0]; !strings.Contains(one.Problem, "unknown authority") {
		t.Errorf("link: %+v", one)
	}
	waitFor(t, "the server without TLS", func() bool { return b.inventory()["notls"].Certificates[0].Check.Error != "" })
	if one = b.waitCertificate("notls", "unknown")[0]; !one.ExpiresAt.IsZero() {
		t.Errorf("notls: %+v", one)
	}
	b.waitMetric(`ba_inventory_certificate_up{address="` + valid.address + `",service="valid"} 1`)
	b.waitMetric(`ba_inventory_certificate_up{address="` + strings.TrimPrefix(plain.URL, "http://") + `",service="notls"} 0`)
	if metrics := b.metrics(); !strings.Contains(metrics, `ba_inventory_certificate_expiry_timestamp_seconds{address="`+valid.address+`",service="valid"} `) ||
		strings.Contains(metrics, `expiry_timestamp_seconds{address="`+strings.TrimPrefix(plain.URL, "http://")) {
		t.Errorf("metrics: %s", metrics)
	}
	if expired.requests.Load() != 0 {
		t.Error("a request was sent to a server whose certificate is not valid")
	}

	// The next certificate of the same address.
	valid.use("valid", 0, 90*day)
	waitFor(t, "the next certificate", func() bool { return time.Until(b.inventory()["valid"].Certificates[0].ExpiresAt) > 89*day })
	_, body := b.ask("GET", inventoryAPI+"services")
	if strings.Contains(body, "secret-path") || strings.Contains(b.logs.String(), "secret-path") {
		t.Errorf("the path is shown: %s", body)
	}
}

// Reading a certificate alone sends no request at all.
func TestInventoryCertificateWithoutRequest(t *testing.T) {
	s := newSecureServer(t, newAuthority(t), "a", 0, 60*day)
	plain := newProjects(t, map[string]string{"/": "1.0"})
	b := startProgram(t, inventory.Run, `services: [{name: a, version: {url: "`+plain.URL+`/"}, link: "`+s.URL+`/"}]`)
	b.waitCertificate("a", "valid")
	b.waitMetric(`ba_inventory_certificate_up{address="` + s.address + `",service="a"} 1`)
	if n := s.requests.Load(); n != 0 {
		t.Errorf("%d requests", n)
	}
}

func TestInventoryCertificateAlerts(t *testing.T) {
	a := newAuthority(t)
	first, second := newSecureServer(t, a, "a", 80*day, 10*day), newSecureServer(t, a, "a", 80*day, 5*day)
	plain := newProjects(t, map[string]string{"/": "1.0"})
	alerts := newAlertServer(t)
	head := `servers: [{name: main, url: "` + alerts.URL + `"}]` + "\n"
	service := func(more string) string {
		return head + `services: [{name: app, title: My app, link: "https://app.example.com", version: {url: "` + plain.URL + `/"}, certificates: {addresses: ["` + first.address + `", "` + second.address + `"]}` + more + "}]\n"
	}
	b := startProgram(t, inventory.Run, service(""))
	waitFor(t, "the alert", func() bool { return alerts.firing() == "app high" })
	waitFor(t, "both certificates", func() bool { return strings.Contains(alerts.get("app high").Annotations["description"], " Also ") })
	got := alerts.get("app high")
	ends := func(s *secureServer) string { return s.current.Load().Leaf.NotAfter.UTC().Format(time.DateOnly) }
	if want := "My app: the certificate of " + second.address + " expires on " + ends(second); got.Annotations["summary"] != want || got.Labels["alertname"] != "ServiceCertificateExpiring" || got.GeneratorURL != "https://app.example.com" {
		t.Errorf("%+v, want %s", got, want)
	}
	if text := got.Annotations["description"]; !strings.Contains(text, "Issued by authority. Also "+first.address+".") {
		t.Errorf("description: %s", text)
	}
	if level := b.inventory()["app"].Level; level != "high" {
		t.Errorf("level: %q", level)
	}

	// It is still the same alert once the certificate is expired, and with only one of them.
	second.use("a", 90*day, -time.Hour)
	waitFor(t, "the end of the certificate", func() bool { return strings.Contains(alerts.get("app high").Annotations["summary"], " expired on ") })
	second.use("a", 0, 90*day)
	waitFor(t, "the other certificate", func() bool { return strings.Contains(alerts.get("app high").Annotations["summary"], first.address) })
	if again := alerts.get("app high"); !again.StartsAt.Equal(got.StartsAt) {
		t.Errorf("another alert: %+v", again)
	}

	// A server that does not answer does not end the alert, even after a reload.
	_ = first.Listener.Close()
	first.CloseClientConnections()
	waitFor(t, "the failure", func() bool { return b.inventory()["app"].Certificates[0].Check.Error != "" })
	b.reload()
	time.Sleep(1500 * time.Millisecond)
	if got := alerts.firing(); got != "app high" || b.inventory()["app"].Certificates[0].State != "expiring" {
		t.Errorf("firing: %q", got)
	}
	// The next certificate ends it. Then an outage makes it unknown, and never valid.
	listener, err := net.Listen("tcp", first.address)
	if err != nil {
		t.Fatal(err)
	}
	first.use("a", 0, 90*day)
	back := &http.Server{Handler: http.NotFoundHandler(), TLSConfig: first.TLS, ReadHeaderTimeout: time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	go func() { _ = back.ServeTLS(listener, "", "") }()
	waitFor(t, "the end of the alert", func() bool { return alerts.firing() == "" })
	_ = back.Close()
	b.waitCertificate("app", "unknown valid")
	if one := b.inventory()["app"].Certificates[0]; one.ExpiresAt.IsZero() {
		t.Errorf("the last end is forgotten: %+v", one)
	}

	b.configure(service(", alerts: {certificate: none}"))
	second.use("a", 90*day, -time.Hour)
	b.reload()
	b.waitCertificate("app", "unknown expired")
	time.Sleep(1500 * time.Millisecond)
	if got := alerts.firing(); got != "" || b.inventory()["app"].Level != "" {
		t.Errorf("firing: %q", got)
	}
}

// A server that never answers does not block the others.
func TestInventoryCertificateTimeout(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0") // It accepts, and never answers.
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	b := startProgram(t, inventory.Run, `services: [{name: a, version: {url: "https://`+silent.Addr().String()+`", timeout: 200ms}}]`)
	waitFor(t, "the timeout", func() bool { return b.inventory()["a"].Certificates[0].Check.Error == "no response within 200ms" })
	b.waitCertificate("a", "unknown")
}
