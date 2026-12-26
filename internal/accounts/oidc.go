package accounts

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const (
	oidcTimeout = 10 * time.Second
	// providerAge is how long what the provider says of itself is used, and failureAge how long a
	// failure is, so that a crowd of logins does not wait for a provider that is down.
	providerAge, failureAge = time.Hour, 5 * time.Second
	maxAnswer               = 1 << 20
	maxName                 = 200
	// loginTime is how long a person has to log in on the page of the provider.
	loginTime = 10 * time.Minute
	// logins limits those checked at the same time, as each one sends requests.
	logins = 16
)

// errRefused means that the provider knows the person, but that no group lets them in.
var errRefused = errors.New("none of the groups of this person can log in")

// provider sends the browsers to log in elsewhere, and checks who comes back.
type provider struct {
	config *OIDC
	client *http.Client
	busy   chan struct{}

	mu     sync.Mutex
	known  *oidc.Provider
	err    error
	readAt time.Time
}

func newProvider(c *OIDC) (*provider, error) {
	tls, err := c.TLS.Load()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tls
	return &provider{config: c, busy: make(chan struct{}, logins), client: &http.Client{
		Transport: limited{transport}, Timeout: oidcTimeout,
		// It could send the secret elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// limited cuts the answers that are too long, which are then invalid.
type limited struct{ http.RoundTripper }

func (l limited) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := l.RoundTripper.RoundTrip(r)
	if err == nil {
		response.Body = struct {
			io.Reader
			io.Closer
		}{io.LimitReader(response.Body, maxAnswer), response.Body}
	}
	return response, err
}

// discover reads the addresses of the provider at the first login, and not at the start: a program
// must not need it to start.
func (p *provider) discover() (*oidc.Provider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if age := time.Since(p.readAt); !p.readAt.IsZero() && (p.err == nil && age < providerAge || p.err != nil && age < failureAge) {
		return p.known, p.err
	}
	// Its keys are read later, so not with the context of a request.
	known, err := oidc.NewProvider(oidc.ClientContext(context.Background(), p.client), p.config.Issuer)
	if err != nil {
		err = fmt.Errorf("the provider cannot be used: %w", err)
	}
	p.known, p.err, p.readAt = known, err, time.Now()
	return known, err
}

func (p *provider) oauth(known *oidc.Provider) (*oauth2.Config, error) {
	secret, err := p.config.secret()
	return &oauth2.Config{ClientID: p.config.ClientID, ClientSecret: secret, Endpoint: known.Endpoint(), RedirectURL: p.config.RedirectURL.String(), Scopes: p.config.Scopes}, err
}

// attempt is what a browser keeps while its user logs in on the page of the provider. It is only a
// secret for the others: they cannot make this browser log in as someone else.
type attempt struct{ state, nonce, verifier, page string }

// pages are the addresses of a program where a login can come from, from its root.
var pages = regexp.MustCompile(`^([a-z0-9-]+/?)*$`)

func (t attempt) String() string {
	return strings.Join([]string{t.state, t.nonce, t.verifier, t.page}, ".")
}

func parseAttempt(text string) (attempt, bool) {
	parts := strings.Split(text, ".")
	if len(parts) != 4 || parts[0] == "" || parts[1] == "" || parts[2] == "" || !pages.MatchString(parts[3]) {
		return attempt{}, false
	}
	return attempt{parts[0], parts[1], parts[2], parts[3]}, true
}

// start returns the address where the person logs in. Other asks the provider for another user than
// the one it remembers.
func (p *provider) start(page string, other bool) (attempt, string, error) {
	known, err := p.discover()
	if err != nil {
		return attempt{}, "", err
	}
	config, err := p.oauth(known)
	if err != nil {
		return attempt{}, "", err
	}
	t := attempt{rand.Text(), rand.Text(), oauth2.GenerateVerifier(), page}
	options := []oauth2.AuthCodeOption{oidc.Nonce(t.nonce), oauth2.S256ChallengeOption(t.verifier)}
	if other {
		options = append(options, oauth2.SetAuthURLParam("prompt", "login"))
	}
	return t, config.AuthCodeURL(t.state, options...), nil
}

// finish returns who logged in, and their groups. Its errors are for the log: they have neither the
// secret nor a token.
func (p *provider) finish(ctx context.Context, t attempt, answer url.Values) (name string, groups []string, err error) {
	if subtle.ConstantTimeCompare([]byte(answer.Get("state")), []byte(t.state)) != 1 {
		return "", nil, errors.New("the answer is not for this login")
	}
	if problem := answer.Get("error"); problem != "" {
		return "", nil, fmt.Errorf("the provider answers %.100q: %.300q", problem, answer.Get("error_description"))
	}
	select {
	case p.busy <- struct{}{}:
		defer func() { <-p.busy }()
	case <-ctx.Done():
		return "", nil, ctx.Err()
	}
	known, err := p.discover()
	if err != nil {
		return "", nil, err
	}
	config, err := p.oauth(known)
	if err != nil {
		return "", nil, err
	}
	ctx = oidc.ClientContext(ctx, p.client)
	token, err := config.Exchange(ctx, answer.Get("code"), oauth2.VerifierOption(t.verifier))
	if refused := (*oauth2.RetrieveError)(nil); errors.As(err, &refused) { // Its text has the whole answer.
		return "", nil, fmt.Errorf("the provider refuses the code: %s %.100q", refused.Response.Status, refused.ErrorCode)
	} else if err != nil {
		return "", nil, fmt.Errorf("the code cannot be checked: %w", err)
	}
	raw, _ := token.Extra("id_token").(string)
	if raw == "" {
		return "", nil, errors.New("the provider gives no id_token")
	}
	id, err := known.Verifier(&oidc.Config{ClientID: p.config.ClientID}).Verify(ctx, raw)
	if err != nil {
		return "", nil, fmt.Errorf("invalid id_token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(t.nonce)) != 1 {
		return "", nil, errors.New("invalid id_token: it is not for this login")
	}
	claims := map[string]any{}
	if err := id.Claims(&claims); err != nil {
		return "", nil, errors.New("invalid id_token: its content cannot be read")
	}
	if p.incomplete(claims) && known.UserInfoEndpoint() != "" {
		more := map[string]any{}
		info, err := known.UserInfo(ctx, config.TokenSource(ctx, token))
		if err == nil && info.Subject != id.Subject {
			err = errors.New("it is about someone else")
		}
		if err == nil {
			err = info.Claims(&more)
		}
		if err != nil {
			return "", nil, fmt.Errorf("the provider does not tell who it is: %w", err)
		}
		for key, value := range more {
			if _, exists := claims[key]; !exists {
				claims[key] = value
			}
		}
	}
	return p.person(claims)
}

func (p *provider) incomplete(claims map[string]any) bool {
	return claim(claims, p.config.GroupsClaim) == nil || claim(claims, p.config.NameClaims[0]) == nil
}

func (p *provider) person(claims map[string]any) (string, []string, error) {
	name := ""
	for _, field := range p.config.NameClaims {
		if name, _ = claim(claims, field).(string); name == "" {
			continue
		}
		if verified, exists := claims["email_verified"]; field == "email" && exists && verified != true && verified != "true" {
			return "", nil, errors.New("the provider did not verify the email of this person")
		}
		break
	}
	if name = strings.TrimSpace(name); name == "" {
		return "", nil, fmt.Errorf("the provider gives no name in %s", strings.Join(p.config.NameClaims, " nor "))
	}
	if len(name) > maxName || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", nil, errors.New("the provider gives an invalid name")
	}
	var groups []string
	switch value := claim(claims, p.config.GroupsClaim).(type) {
	case string:
		groups = []string{value}
	case []any:
		for _, one := range value {
			if group, ok := one.(string); ok {
				groups = append(groups, group)
			}
		}
	}
	if _, allowed := p.config.role(groups); !allowed {
		if len(groups) == 0 {
			return "", nil, fmt.Errorf("%w: the provider gives none in %s", errRefused, p.config.GroupsClaim)
		}
		return "", nil, errRefused
	}
	return name, groups, nil
}

// claim finds a field, or one inside others, such as realm_access.roles.
func claim(claims map[string]any, path string) any {
	if value, exists := claims[path]; exists {
		return value
	}
	first, rest, inside := strings.Cut(path, ".")
	next, ok := claims[first].(map[string]any)
	if !inside || !ok {
		return nil
	}
	return claim(next, rest)
}

// root is the address of the program that people open.
func (p *provider) root() string {
	address := p.config.RedirectURL.String()
	return address[:strings.LastIndex(address, "/api/")+1]
}
