package test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"encoding/xml"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/bealerted/bealerted/internal/dashboard"
	"github.com/bealerted/bealerted/internal/status"
)

// samlIDP is a provider of SAML, which can also lie.
type samlIDP struct {
	*httptest.Server
	t   *testing.T
	idp *saml.IdentityProvider

	mu   sync.Mutex
	down bool
	// session is who logs in.
	session saml.Session
	// change alters what the provider signs, and forge the XML once it is signed.
	change func(*saml.Assertion)
	forge  func(string) string
	// request is the last one.
	request *saml.IdpAuthnRequest
}

func selfSigned(t *testing.T) (*rsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "idp"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return key, cert
}

func newSAMLIDP(t *testing.T) *samlIDP {
	t.Helper()
	p := &samlIDP{t: t}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(p.metadata())
	}))
	t.Cleanup(p.Close)
	address := func(path string) url.URL {
		u, err := url.Parse(p.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		return *u
	}
	p.idp = &saml.IdentityProvider{MetadataURL: address("/metadata"), SSOURL: address("/sso"), SignatureMethod: dsig.RSASHA256SignatureMethod}
	p.newKey()
	p.are("alex", "ops")
	return p
}

func (p *samlIDP) newKey() {
	p.t.Helper()
	key, cert := selfSigned(p.t)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.idp.Key, p.idp.Certificate = key, cert
}

func (p *samlIDP) metadata() []byte {
	data, err := xml.Marshal(p.idp.Metadata())
	if err != nil {
		p.t.Error(err)
	}
	return data
}

func (p *samlIDP) are(name string, groups ...string) {
	var values []saml.AttributeValue
	for _, group := range groups {
		values = append(values, saml.AttributeValue{Type: "xs:string", Value: group})
	}
	p.session = saml.Session{ID: "1", Index: "1", CreateTime: time.Now(), ExpireTime: time.Now().Add(100 * time.Hour), NameID: name, NameIDFormat: string(saml.PersistentNameIDFormat), CustomAttributes: []saml.Attribute{{Name: "groups", Values: values}}}
}

// GetServiceProvider implements saml.ServiceProviderProvider with what the program says of itself.
func (p *samlIDP) GetServiceProvider(_ *http.Request, id string) (*saml.EntityDescriptor, error) {
	response, err := http.Get(id) //nolint:gosec,noctx // It is the program of the test.
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	return samlsp.ParseMetadata(data)
}

// answer logs in at the address that the program gave, and returns the form to send.
func (p *samlIDP) answer(to string) url.Values {
	p.t.Helper()
	return p.answerWith(to, p)
}

func (p *samlIDP) answerWith(to string, programs saml.ServiceProviderProvider) url.Values {
	p.t.Helper()
	p.idp.ServiceProviderProvider = programs
	request, err := saml.NewIdpAuthnRequest(p.idp, httptest.NewRequestWithContext(p.t.Context(), http.MethodGet, to, nil))
	if err != nil {
		p.t.Fatal(err)
	}
	if err := request.Validate(); err != nil {
		p.t.Fatal(err)
	}
	if err := (saml.DefaultAssertionMaker{}).MakeAssertion(request, &p.session); err != nil {
		p.t.Fatal(err)
	}
	if p.request = request; p.change != nil {
		p.change(request.Assertion)
	}
	form, err := request.PostBinding()
	if err != nil {
		p.t.Fatal(err)
	}
	if p.forge != nil {
		text, err := base64.StdEncoding.DecodeString(form.SAMLResponse)
		if err != nil {
			p.t.Fatal(err)
		}
		forged := p.forge(string(text))
		if forged == string(text) {
			p.t.Fatal("nothing is forged in " + forged)
		}
		form.SAMLResponse = base64.StdEncoding.EncodeToString([]byte(forged))
	}
	return url.Values{"SAMLResponse": {form.SAMLResponse}, "RelayState": {form.RelayState}}
}

// post sends a form from the page of the provider, so without the cookies of the program.
func (v *visitor) post(path string, form url.Values) (int, string) {
	v.b.t.Helper()
	request, err := http.NewRequestWithContext(v.b.t.Context(), http.MethodPost, v.b.url+path, strings.NewReader(form.Encode()))
	if err != nil {
		v.b.t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Origin", "https://id.example.com")
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		v.b.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if len(response.Cookies()) > 0 {
		v.b.t.Errorf("cookies before the browser proves anything: %v", response.Cookies())
	}
	return response.StatusCode, response.Header.Get("Location")
}

// samlLogin returns the page where the person arrives.
func (v *visitor) samlLogin(p *samlIDP, api, page string) string {
	v.b.t.Helper()
	_, to, body := v.get(api + "provider-login?page=" + url.QueryEscape(page))
	if !strings.HasPrefix(to, p.URL+"/sso?") {
		v.b.t.Fatalf("login: to %s: %s", to, body)
	}
	status, next := v.post(api+"saml-callback", p.answer(to))
	if status != http.StatusSeeOther {
		v.b.t.Fatalf("form: status %d", status)
	}
	_, to, _ = v.get(next)
	return strings.TrimPrefix(to, v.b.url)
}

const samlSection = "  saml: {name: Example, metadata_url: METADATA, acs_url: ACS, editors: [ops], viewers: [dev]"

func startSAML(t *testing.T, p *samlIDP, section string) (*board, func(section string)) {
	t.Helper()
	address := freeAddress(t)
	config := func(section string) string {
		return `servers: [{name: a, url: "http://127.0.0.1:1"}]` + "\naccounts:\n" +
			strings.NewReplacer("METADATA", p.URL+"/metadata", "ACS", "http://"+address+accountsAPI+"saml-callback").Replace(section)
	}
	b := startProgramAt(t, dashboard.Run, address, config(section))
	return b, func(section string) { b.configure(config(section)) }
}

func TestSAML(t *testing.T) {
	p := newSAMLIDP(t)
	b, _ := startSAML(t, p, samlSection+"}\n")
	v := b.visitor()
	if _, _, body := v.get(accountsAPI + "login"); body != `{"password":false,"provider":"Example","user":""}` {
		t.Errorf("ways = %s", body)
	}
	if to := v.samlLogin(p, accountsAPI, "ba-dashboard/"); to != "/ba-dashboard/" {
		t.Errorf("to %s: %s", to, b.logs)
	}
	if got := v.session(accountsAPI); got != `{"accounts":true,"canEdit":true,"user":"alex","audit":true}` {
		t.Errorf("session = %s", got)
	}
	if one := v.cookies["ba-dashboard-session"]; one == nil || one.MaxAge != 12*3600 || v.cookies["ba-dashboard-login"] != nil {
		t.Errorf("cookies = %v", v.cookies)
	}
	if id := p.request.Request.Issuer.Value; id != b.url+accountsAPI+"saml-metadata" {
		t.Errorf("entity = %s", id)
	}
	p.are("sam", "other", "dev")
	p.session.ExpireTime = time.Now().Add(time.Hour)
	p.change = func(a *saml.Assertion) {
		end := time.Now().Add(time.Hour)
		a.AuthnStatements[0].SessionNotOnOrAfter = &end
	}
	v = b.visitor()
	v.samlLogin(p, accountsAPI, "ba-dashboard/")
	if one := v.cookies["ba-dashboard-session"]; one == nil || one.MaxAge < 3500 || one.MaxAge > 3600 || v.session(accountsAPI) != `{"accounts":true,"canEdit":false,"user":"sam","audit":true}` {
		t.Errorf("viewer with the end of the provider: %v %s", one, v.session(accountsAPI))
	}
	p.change = nil
	p.are("eve", "other")
	v = b.visitor()
	if to := v.samlLogin(p, accountsAPI, "ba-dashboard/"); to != "/ba-dashboard/?login=refused" || len(v.cookies) != 0 {
		t.Errorf("without group: to %s, %v", to, v.cookies)
	}
	v.get(accountsAPI + "provider-login?page=ba-dashboard/&other=1")
	_, to, _ := v.get(accountsAPI + "provider-login?page=ba-dashboard/&other=1")
	if p.answer(to); p.request.Request.ForceAuthn == nil || !*p.request.Request.ForceAuthn {
		t.Error("the provider would choose the same person again")
	}
	if logs := b.logs.String(); !strings.Contains(logs, "none of the groups") || strings.Contains(logs, "SAMLResponse") {
		t.Errorf("logs = %s", logs)
	}
}

// Each lie must be refused, and leave no session.
func TestSAMLRefused(t *testing.T) {
	p := newSAMLIDP(t)
	b, _ := startSAML(t, p, samlSection+"}\n")
	key, cert := selfSigned(t)
	goodKey, goodCert, method := p.idp.Key, p.idp.Certificate, p.idp.SignatureMethod
	past := time.Now().Add(-time.Hour)
	replace := func(old, next string) func() {
		return func() { p.forge = func(text string) string { return strings.ReplaceAll(text, old, next) } }
	}
	change := func(f func(a *saml.Assertion)) func() { return func() { p.change = f } }
	reasons := map[string]string{
		"changed name": "Signature could not be verified", "changed groups": "Signature could not be verified", "comment": "Signature could not be verified",
		"no signature": "signature element not present", "other key": "trusted certs", "SHA-1": "SHA-1", "other audience": "AudienceRestriction", "no audience": "AudienceRestriction",
		"other issuer": "issuer is not", "expired": "is expired", "old": "expired on", "other login": "request IDs", "other program": "Recipient is not",
		"no name": "gives no name", "transient name": "set name_attribute", "invalid name": "gives an invalid name",
	}
	for name, lie := range map[string]func(){
		"changed name":   replace(">alex<", ">root<"),
		"changed groups": replace(">none<", ">ops<"),
		"comment":        func() { p.are("alex<!---->.evil", "ops"); replace("alex&lt;!----&gt;.evil", "alex<!---->.evil")() },
		"no signature": func() {
			p.forge = func(text string) string {
				for {
					i, j := strings.Index(text, "<ds:Signature"), strings.Index(text, "</ds:Signature>")
					if i < 0 {
						return text
					}
					text = text[:i] + text[j+len("</ds:Signature>"):]
				}
			}
		},
		"other key":      func() { p.idp.Key, p.idp.Certificate = key, cert },
		"SHA-1":          func() { p.idp.SignatureMethod = dsig.RSASHA1SignatureMethod },
		"other audience": change(func(a *saml.Assertion) { a.Conditions.AudienceRestrictions[0].Audience.Value = "https://other" }),
		"no audience":    change(func(a *saml.Assertion) { a.Conditions.AudienceRestrictions = nil }),
		"other issuer":   change(func(a *saml.Assertion) { a.Issuer.Value = "https://other" }),
		"expired":        change(func(a *saml.Assertion) { a.Conditions.NotOnOrAfter = past }),
		"old":            change(func(a *saml.Assertion) { a.IssueInstant = past }),
		"other login": change(func(a *saml.Assertion) {
			a.Subject.SubjectConfirmations[0].SubjectConfirmationData.InResponseTo = "id-other"
		}),
		"other program": change(func(a *saml.Assertion) {
			a.Subject.SubjectConfirmations[0].SubjectConfirmationData.Recipient = "https://other"
		}),
		"no name":        change(func(a *saml.Assertion) { a.Subject.NameID = nil }),
		"transient name": change(func(a *saml.Assertion) { a.Subject.NameID.Format = string(saml.TransientNameIDFormat) }),
		"invalid name":   change(func(a *saml.Assertion) { a.Subject.NameID.Value = "a\tb" }),
	} {
		p.are("alex", "ops")
		if name == "changed groups" {
			p.are("alex", "none")
		}
		p.change, p.forge = nil, nil
		p.set(func() { p.idp.Key, p.idp.Certificate, p.idp.SignatureMethod = goodKey, goodCert, method })
		b.visitor().get(accountsAPI + "provider-login?page=") // It keeps the good metadata.
		p.set(lie)
		v := b.visitor()
		if to := v.samlLogin(p, accountsAPI, "ba-dashboard/"); to != "/ba-dashboard/?login=failed" || len(v.cookies) != 0 {
			t.Errorf("%s: to %s, %v", name, to, v.cookies)
		}
		logs := strings.TrimSpace(b.logs.String())
		if last := logs[strings.LastIndex(logs, "\n")+1:]; reasons[name] == "" || !strings.Contains(last, reasons[name]) {
			t.Errorf("%s: refused for another reason: %s", name, last)
		}
	}
	p.are("alex", "ops")
	p.change, p.forge = nil, nil
	p.set(func() { p.idp.Key, p.idp.Certificate, p.idp.SignatureMethod = goodKey, goodCert, method })

	attacker, victim := b.visitor(), b.visitor()
	_, to, _ := attacker.get(accountsAPI + "provider-login?page=ba-dashboard/")
	form := p.answer(to)
	_, next := attacker.post(accountsAPI+"saml-callback", form)
	if !strings.Contains(next, "?key=") {
		t.Fatalf("next = %s", next)
	}
	// The same answer, once more.
	if _, again := attacker.post(accountsAPI+"saml-callback", form); !strings.HasSuffix(again, "?problem=failed") {
		t.Errorf("used twice: %s", again)
	}
	// Someone sends their own login to another person.
	victim.get(accountsAPI + "provider-login?page=ba-dashboard/")
	if _, to, _ := victim.get(next); to != b.url+"/ba-dashboard/?login=failed" || victim.cookies["ba-dashboard-session"] != nil {
		t.Errorf("login of another: to %s, %v", to, victim.cookies)
	}
	if _, to, _ := attacker.get(next); to != b.url+"/ba-dashboard/?login=failed" { // The key was only valid once.
		t.Errorf("second use of the key: to %s", to)
	}
	// Forms that nobody asked for.
	for name, form := range map[string]url.Values{
		"empty": {}, "not XML": {"RelayState": {"a"}, "SAMLResponse": {"!"}}, "artifact": {"RelayState": {"a"}, "SAMLResponse": {"YQ=="}, "SAMLart": {"a"}},
		"other state": {"RelayState": {"a"}, "SAMLResponse": form["SAMLResponse"]}, "without state": {"SAMLResponse": form["SAMLResponse"]},
		"too long": {"RelayState": {"a"}, "SAMLResponse": {strings.Repeat("a", 2<<20)}},
	} {
		if status, to := b.visitor().post(accountsAPI+"saml-callback", form); status != 303 || !strings.HasSuffix(to, "?problem=failed") {
			t.Errorf("%s: status %d to %s", name, status, to)
		}
	}
	// Only this address accepts a form of another site.
	if status, _ := b.visitor().post(accountsAPI+"login", nil); status != 403 {
		t.Errorf("login from another site: status %d", status)
	}
}

// set changes the provider with its lock.
func (p *samlIDP) set(change func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	change()
}

func TestSAMLOptions(t *testing.T) {
	p := newSAMLIDP(t)
	dir := t.TempDir()
	write := func(name, kind string, data []byte) string {
		if kind != "" {
			data = pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data})
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	key, cert := selfSigned(t)
	section := "  saml: {metadata_file: " + write("idp.xml", "", p.metadata()) + ", acs_url: ACS, entity_id: board, name_attribute: mail, groups_attribute: roles, viewers: ['*'], certificate_file: " +
		write("cert.pem", "CERTIFICATE", cert.Raw) + ", key_file: " + write("key.pem", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key)) + "}\n"
	b, _ := startSAML(t, p, section)
	p.down = true // The file is enough.
	attribute := func(name string, values ...string) saml.Attribute {
		one := saml.Attribute{Name: name}
		for _, value := range values {
			one.Values = append(one.Values, saml.AttributeValue{Type: "xs:string", Value: value})
		}
		return one
	}
	p.change = func(a *saml.Assertion) {
		a.AttributeStatements = []saml.AttributeStatement{{Attributes: []saml.Attribute{attribute("mail", "alex@example.com"), attribute("roles", "x")}}}
	}
	provider := &describedBy{p, b.url + accountsAPI + "saml-metadata"}
	v := b.visitor()
	_, to, _ := v.get(accountsAPI + "provider-login?page=ba-dashboard/")
	form := p.answerWith(to, provider)
	if !p.request.RequestSigned || p.request.Request.Issuer.Value != "board" {
		t.Errorf("signed %t, issuer %s", p.request.RequestSigned, p.request.Request.Issuer.Value)
	}
	if text, err := base64.StdEncoding.DecodeString(form.Get("SAMLResponse")); err != nil || !strings.Contains(string(text), "EncryptedAssertion") || strings.Contains(string(text), "alex") {
		t.Errorf("the answer is not encrypted: %s", text)
	}
	_, next := v.post(accountsAPI+"saml-callback", form)
	v.get(next)
	if got := v.session(accountsAPI); got != `{"accounts":true,"canEdit":false,"user":"alex@example.com","audit":true}` {
		t.Errorf("session = %s: %s", got, b.logs)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	write("other.pem", "EC PRIVATE KEY", der)
	write("bad.xml", "", []byte("<a/>"))
	check := func(fields string) (int, string) {
		path := write("board.yml", "", []byte("servers: [{name: a, url: http://a}]\naccounts:\n  saml:\n    "+strings.ReplaceAll(fields, "; ", "\n    ")+"\n"))
		var out, errs safeBuffer
		code := dashboard.Run(t.Context(), []string{"check", "--config", path}, "", &out, &errs)
		return code, out.String() + errs.String()
	}
	const file, acs, viewers = "metadata_file: idp.xml; ", "acs_url: https://a.example.com/x/api/ba-dashboard/v1/saml-callback; ", "viewers: ['*']"
	if code, out := check(file + acs + viewers); code != 0 || !strings.Contains(out, "users: 0, login with SAML") {
		t.Errorf("code %d: %s", code, out)
	}
	for fields, want := range map[string]string{
		acs + viewers:          "saml needs metadata_url or metadata_file",
		file + viewers:         "acs_url is required",
		file + acs + "name: x": "saml needs editors or viewers",
		file + "metadata_url: https://a; " + acs + viewers:                                    "metadata_url",
		"metadata_url: http://id.example.com; " + acs + viewers:                               "metadata_url must use https",
		"metadata_file: missing; " + acs + viewers:                                            "missing: no such file",
		"metadata_file: bad.xml; " + acs + viewers:                                            "bad.xml: invalid metadata",
		file + acs + "certificate_file: cert.pem; " + viewers:                                 "must be set together",
		file + acs + "certificate_file: cert.pem; key_file: other.pem; " + viewers:            "does not match",
		file + acs + "groups_attribute: ''; " + viewers:                                       "groups_attribute must not be empty",
		file + "acs_url: https://a.example.com/api/ba-dashboard/v1/oidc-callback; " + viewers: "then /api/ba-dashboard/v1/saml-callback",
	} {
		if code, out := check(fields); code != 1 || !strings.Contains(out, want) {
			t.Errorf("%s: code %d, want %q: %s", fields, code, want, out)
		}
	}
	if code, out := check(file + acs + viewers + "\n  oidc: {}"); code != 1 || !strings.Contains(out, "oidc") {
		t.Errorf("both: code %d: %s", code, out)
	}
}

// describedBy finds the program at its address, when its name is not one.
type describedBy struct {
	*samlIDP
	address string
}

func (d *describedBy) GetServiceProvider(r *http.Request, _ string) (*saml.EntityDescriptor, error) {
	return d.samlIDP.GetServiceProvider(r, d.address)
}

func TestSAMLReload(t *testing.T) {
	p := newSAMLIDP(t)
	p.down = true
	b, configure := startSAML(t, p, samlSection+"}\n")
	v := b.visitor()
	if _, to, _ := v.get(accountsAPI + "provider-login?page=ba-dashboard/"); to != b.url+"/ba-dashboard/?login=unavailable" {
		t.Errorf("provider down: to %s", to)
	}
	p.set(func() { p.down = false })
	waitForLong(t, "the provider", func() bool {
		_, to, _ := v.get(accountsAPI + "provider-login?page=ba-dashboard/")
		return strings.HasPrefix(to, p.URL)
	})
	v.samlLogin(p, accountsAPI, "ba-dashboard/")
	configure(strings.Replace(samlSection, "editors: [ops], viewers: [dev]", "viewers: [ops]", 1) + "}\n")
	b.reload()
	if got := v.session(accountsAPI); !strings.Contains(got, `"canEdit":false`) {
		t.Errorf("no longer editor: %s", got)
	}
	configure(samlSection + ", entity_id: other}\n")
	b.reload()
	if got := v.session(accountsAPI); !strings.Contains(got, `"login":true`) {
		t.Errorf("another provider: %s", got)
	}
	if status, _, _ := v.get(accountsAPI + "oidc-callback?state=a"); status != 404 {
		t.Errorf("address of the other protocol: status %d", status)
	}
}

func TestSAMLStatus(t *testing.T) {
	p := newSAMLIDP(t)
	const api = "/api/ba-status/v1/"
	address := freeAddress(t)
	b := startProgramAt(t, status.Run, address, `servers: [{name: a, url: "http://127.0.0.1:1"}]
storage_path: `+t.TempDir()+`
products: [{name: site, title: Site, unavailable: [{matchers: [alertname=Down]}]}]
accounts:
`+strings.NewReplacer("METADATA", p.URL+"/metadata", "ACS", "http://"+address+api+"saml-callback").Replace(samlSection)+"}\n")
	v := b.visitor()
	p.are("eve", "none")
	if to := v.samlLogin(p, api, "ba-status/team"); to != "/ba-status/team?login=refused" { // Not the page of the customers.
		t.Errorf("refused: to %s", to)
	}
	p.are("alex", "ops")
	if to := v.samlLogin(p, api, "ba-status/team"); to != "/ba-status/team" || !strings.Contains(v.session(api), `"user":"alex"`) {
		t.Errorf("to %s: %s", to, v.session(api))
	}
}
