package accounts

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/crewjam/saml"
	"github.com/crewjam/saml/samlsp"
	dsig "github.com/russellhaering/goxmldsig"
)

const (
	// arrivalTime is how long a browser has to follow a redirection, and maxArrivals how many can do
	// it at the same time: each one has something that the provider signed.
	arrivalTime = time.Minute
	maxArrivals = 1000
	// rereadAge is the age of the metadata from which an unknown signature makes them read again, as
	// the provider may have a new key.
	rereadAge = time.Minute
)

type samlProvider struct {
	config *SAML
	client *http.Client
	key    crypto.Signer
	cert   *x509.Certificate
	busy   chan struct{}
	used   usedOnce

	mu     sync.Mutex
	known  *saml.EntityDescriptor
	err    error
	readAt time.Time
	// arrivals are the people that the provider sent, until their browser proves that it asked for it.
	arrivals map[string]arrival
}

type arrival struct {
	state string
	who   *person
	until time.Time
}

func newSAML(c *SAML) (*samlProvider, error) {
	client, err := newClient(c.TLS)
	if err != nil {
		return nil, err
	}
	key, cert, err := c.key()
	return &samlProvider{config: c, client: client, key: key, cert: cert, busy: make(chan struct{}, logins), arrivals: map[string]arrival{}}, err
}

func (p *samlProvider) access() *Access { return &p.config.Access }

func (p *samlProvider) callback() *url.URL { return p.config.ACS }

func (p *samlProvider) same(other provider) bool {
	o, ok := other.(*samlProvider)
	if !ok || (p.config.MetadataURL == nil) != (o.config.MetadataURL == nil) || p.config.MetadataURL != nil && *p.config.MetadataURL != *o.config.MetadataURL {
		return false
	}
	return p.config.MetadataFile == o.config.MetadataFile && p.config.EntityID == o.config.EntityID &&
		p.config.NameAttribute == o.config.NameAttribute && p.config.GroupsAttribute == o.config.GroupsAttribute
}

// signatureOf returns how a key signs, or nothing if it cannot.
func signatureOf(key crypto.Signer) string {
	switch key.Public().(type) {
	case *rsa.PublicKey:
		return dsig.RSASHA256SignatureMethod
	case *ecdsa.PublicKey:
		return dsig.ECDSASHA256SignatureMethod
	}
	return ""
}

func parseMetadata(data []byte) (*saml.EntityDescriptor, error) {
	entity, err := samlsp.ParseMetadata(data)
	if err != nil {
		return nil, fmt.Errorf("invalid metadata: %w", err)
	}
	if len(entity.IDPSSODescriptors) == 0 {
		return nil, errors.New("invalid metadata: they do not describe an identity provider")
	}
	return entity, nil
}

// readMetadata reads the file of the configuration.
func (c *SAML) readMetadata() (*saml.EntityDescriptor, error) {
	data, err := os.ReadFile(c.MetadataFile)
	if err != nil {
		return nil, err
	}
	entity, err := parseMetadata(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.MetadataFile, err)
	}
	return entity, nil
}

func (p *samlProvider) fetch() (*saml.EntityDescriptor, error) {
	if p.config.MetadataURL == nil {
		return p.config.readMetadata()
	}
	// Not with the context of a request: the others wait for the same answer.
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, p.config.MetadataURL.String(), nil)
	if err != nil {
		return nil, err
	}
	response, err := p.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the address of the metadata answers %s", response.Status)
	}
	data, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	return parseMetadata(data)
}

// service returns what the library needs. The metadata are read at the first login, and not at the
// start: a program must not need the provider to start. Those older than an age are read again.
func (p *samlProvider) service(age time.Duration) (*saml.ServiceProvider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if since := time.Since(p.readAt); p.readAt.IsZero() || p.err == nil && since >= age || p.err != nil && since >= failureAge {
		if p.known, p.err = p.fetch(); p.err != nil {
			p.err = fmt.Errorf("the provider cannot be used: %w", p.err)
		}
		p.readAt = time.Now()
	}
	if p.err != nil {
		return nil, p.err
	}
	sp := p.describeSelf()
	sp.IDPMetadata = p.known
	return sp, nil
}

func (p *samlProvider) describeSelf() *saml.ServiceProvider {
	sp := &saml.ServiceProvider{
		EntityID: p.config.EntityID, AcsURL: *p.config.ACS, Key: p.key, Certificate: p.cert, HTTPClient: p.client,
		AssertionConsumerServiceBindings: []string{saml.HTTPPostBinding}, MetadataOmitValidUntil: true,
		// The default one is a new name at each login.
		AuthnNameIDFormat: saml.UnspecifiedNameIDFormat,
		// A proxy hides the address of the browser.
		ClientAddress: func(*http.Request) string { return "" },
		ReplayCache:   &p.used,
		// Weaker choices only exist for old providers.
		RejectSHA1Signatures: true, RejectExpiredIDPMetadata: true, RejectUnknownConditions: true, RequireSignedResponseForCBC: true,
	}
	if p.key != nil {
		sp.SignatureMethod = signatureOf(p.key)
	}
	return sp
}

// requestID comes from the state, so that nothing has to be remembered for those who never come back.
func requestID(state string) string {
	hash := sha256.Sum256([]byte(state))
	return "id-" + hex.EncodeToString(hash[:20])
}

func (p *samlProvider) start(page string, other bool) (attempt, string, error) {
	sp, err := p.service(providerAge)
	if err != nil {
		return attempt{}, "", err
	}
	if other {
		sp.ForceAuthn = &other
	}
	address := sp.GetSSOBindingLocation(saml.HTTPRedirectBinding)
	if address == "" {
		return attempt{}, "", errors.New("the provider cannot be used: its metadata have no address for the HTTP-Redirect binding")
	}
	request, err := sp.MakeAuthenticationRequest(address, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
	if err != nil {
		return attempt{}, "", err
	}
	t := attempt{rand.Text(), "-", "-", page}
	request.ID = requestID(t.state)
	to, err := request.Redirect(t.state, sp)
	if err != nil {
		return attempt{}, "", err
	}
	return t, to.String(), nil
}

// receive checks what the provider signed. The form comes from its page, so the browser does not send
// the cookie of the attempt with it: a redirection to the program does, and only then the login ends.
func (p *samlProvider) receive(w http.ResponseWriter, r *http.Request) (string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxAnswer)
	if err := r.ParseForm(); err != nil {
		return "", errors.New("the form of the provider cannot be read")
	}
	state := r.PostForm.Get("RelayState")
	if state == "" || r.PostForm.Get("SAMLResponse") == "" || r.Form.Has("SAMLart") {
		return "", errors.New("the provider sends no SAMLResponse with the RelayState of this login")
	}
	select {
	case p.busy <- struct{}{}:
		defer func() { <-p.busy }()
	case <-r.Context().Done():
		return "", r.Context().Err()
	}
	assertion, err := p.parse(r, state, providerAge)
	if errors.Is(err, saml.ErrUntrustedCertificate) || errors.Is(err, saml.ErrExpired) {
		assertion, err = p.parse(r, state, rereadAge)
	}
	if err != nil {
		return "", err
	}
	who, err := p.who(assertion)
	if err != nil {
		return "", err
	}
	key := rand.Text()
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for old, one := range p.arrivals {
		if now.After(one.until) {
			delete(p.arrivals, old)
		}
	}
	if len(p.arrivals) >= maxArrivals {
		return "", errors.New("too many people log in at the same time")
	}
	p.arrivals[key] = arrival{state, who, now.Add(arrivalTime)}
	return p.config.ACS.String() + "?key=" + key, nil
}

func (p *samlProvider) parse(r *http.Request, state string, age time.Duration) (*saml.Assertion, error) {
	sp, err := p.service(age)
	if err != nil {
		return nil, err
	}
	// The provider signed the address that it knows, and a proxy may have removed a prefix.
	asked := *r
	asked.URL = p.config.ACS
	assertion, err := sp.ParseResponse(&asked, []string{requestID(state)})
	if invalid := (*saml.InvalidResponseError)(nil); errors.As(err, &invalid) && invalid.PrivateErr != nil {
		return nil, &refusedAnswer{invalid.PrivateErr}
	}
	return assertion, err
}

// refusedAnswer tells why, which the library hides by default. The text may come from the provider.
type refusedAnswer struct{ error }

func (e *refusedAnswer) Error() string { return fmt.Sprintf("invalid answer: %.300s", e.error) }

func (e *refusedAnswer) Unwrap() error { return e.error }

func (p *samlProvider) who(assertion *saml.Assertion) (*person, error) {
	one, nameField := &person{}, "the NameID"
	if p.config.NameAttribute != "" {
		nameField = p.config.NameAttribute
	} else if subject := assertion.Subject; subject != nil && subject.NameID != nil {
		if subject.NameID.Format == string(saml.TransientNameIDFormat) {
			return nil, errors.New("the provider gives a new NameID at each login: set name_attribute")
		}
		one.name = subject.NameID.Value
	}
	for _, statement := range assertion.AttributeStatements {
		for _, attribute := range statement.Attributes {
			for _, value := range attribute.Values {
				if attribute.Name == p.config.NameAttribute && one.name == "" {
					one.name = value.Value
				}
				if attribute.Name == p.config.GroupsAttribute {
					one.groups = append(one.groups, value.Value)
				}
			}
		}
	}
	for _, statement := range assertion.AuthnStatements {
		if end := statement.SessionNotOnOrAfter; end != nil && (one.until.IsZero() || end.Before(one.until)) {
			one.until = *end
		}
	}
	return one, one.check(&p.config.Access, nameField, p.config.GroupsAttribute)
}

func (p *samlProvider) finish(_ context.Context, t attempt, answer url.Values) (*person, error) {
	key := answer.Get("key")
	p.mu.Lock()
	defer p.mu.Unlock()
	one, exists := p.arrivals[key]
	delete(p.arrivals, key)
	if !exists || time.Now().After(one.until) || subtle.ConstantTimeCompare([]byte(one.state), []byte(t.state)) != 1 {
		return nil, errors.New("the answer is not for this login")
	}
	return one.who, nil
}

func (p *samlProvider) describe(w http.ResponseWriter) {
	data, err := xml.MarshalIndent(p.describeSelf().Metadata(), "", "  ")
	if err != nil {
		reply(w, http.StatusInternalServerError, map[string]any{"error": "the metadata cannot be written"})
		return
	}
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(append([]byte(xml.Header), data...)) // The client may be gone.
}

// usedOnce refuses an assertion that already logged someone in.
type usedOnce struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// Consume implements saml.AssertionReplayCache.
func (u *usedOnce) Consume(id string, until time.Time) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now()
	for old, end := range u.seen {
		if now.After(end) {
			delete(u.seen, old)
		}
	}
	if _, exists := u.seen[id]; exists {
		return saml.ErrAssertionReplayed
	}
	if u.seen == nil {
		u.seen = map[string]time.Time{}
	}
	u.seen[id] = until
	return nil
}
