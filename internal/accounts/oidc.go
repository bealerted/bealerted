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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/bealerted/bealerted/internal/httpclient"
)

const (
	providerTimeout = 10 * time.Second
	// providerAge is how long what the provider says of itself is used, and failureAge how long a
	// failure is, so that a crowd of logins does not wait for a provider that is down.
	providerAge, failureAge = time.Hour, 5 * time.Second
	maxAnswer               = 1 << 20
	// logins limits those checked at the same time, as each one sends requests.
	logins = 16
)

type oidcProvider struct {
	config *OIDC
	client *http.Client
	busy   chan struct{}

	mu     sync.Mutex
	known  *oidc.Provider
	err    error
	readAt time.Time
}

func newOIDC(c *OIDC) (*oidcProvider, error) {
	client, err := newClient(c.TLS)
	return &oidcProvider{config: c, busy: make(chan struct{}, logins), client: client}, err
}

func (p *oidcProvider) access() *Access { return &p.config.Access }

func (p *oidcProvider) callback() *url.URL { return p.config.RedirectURL }

func (p *oidcProvider) same(other provider) bool {
	o, ok := other.(*oidcProvider)
	return ok && p.config.Issuer == o.config.Issuer && p.config.ClientID == o.config.ClientID &&
		p.config.GroupsClaim == o.config.GroupsClaim && slices.Equal(p.config.NameClaims, o.config.NameClaims)
}

// newClient connects to a provider.
func newClient(certificates httpclient.TLS) (*http.Client, error) {
	tls, err := certificates.Load()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = tls
	return &http.Client{
		Transport: limited{transport}, Timeout: providerTimeout,
		// It could send the secret elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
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
func (p *oidcProvider) discover() (*oidc.Provider, error) {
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

func (p *oidcProvider) oauth(known *oidc.Provider) (*oauth2.Config, error) {
	secret, err := p.config.secret()
	return &oauth2.Config{ClientID: p.config.ClientID, ClientSecret: secret, Endpoint: known.Endpoint(), RedirectURL: p.config.RedirectURL.String(), Scopes: p.config.Scopes}, err
}

// start returns the address where the person logs in. Other asks the provider for another user than
// the one it remembers.
func (p *oidcProvider) start(page string, other bool) (attempt, string, error) {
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

func (p *oidcProvider) finish(ctx context.Context, t attempt, answer url.Values) (*person, error) {
	if subtle.ConstantTimeCompare([]byte(answer.Get("state")), []byte(t.state)) != 1 {
		return nil, errors.New("the answer is not for this login")
	}
	if problem := answer.Get("error"); problem != "" {
		return nil, fmt.Errorf("the provider answers %.100q: %.300q", problem, answer.Get("error_description"))
	}
	select {
	case p.busy <- struct{}{}:
		defer func() { <-p.busy }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	known, err := p.discover()
	if err != nil {
		return nil, err
	}
	config, err := p.oauth(known)
	if err != nil {
		return nil, err
	}
	ctx = oidc.ClientContext(ctx, p.client)
	token, err := config.Exchange(ctx, answer.Get("code"), oauth2.VerifierOption(t.verifier))
	if refused := (*oauth2.RetrieveError)(nil); errors.As(err, &refused) { // Its text has the whole answer.
		return nil, fmt.Errorf("the provider refuses the code: %s %.100q", refused.Response.Status, refused.ErrorCode)
	} else if err != nil {
		return nil, fmt.Errorf("the code cannot be checked: %w", err)
	}
	raw, _ := token.Extra("id_token").(string)
	if raw == "" {
		return nil, errors.New("the provider gives no id_token")
	}
	id, err := known.Verifier(&oidc.Config{ClientID: p.config.ClientID}).Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("invalid id_token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(id.Nonce), []byte(t.nonce)) != 1 {
		return nil, errors.New("invalid id_token: it is not for this login")
	}
	claims := map[string]any{}
	if err := id.Claims(&claims); err != nil {
		return nil, errors.New("invalid id_token: its content cannot be read")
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
			return nil, fmt.Errorf("the provider does not tell who it is: %w", err)
		}
		for key, value := range more {
			if _, exists := claims[key]; !exists {
				claims[key] = value
			}
		}
	}
	return p.who(claims)
}

func (p *oidcProvider) incomplete(claims map[string]any) bool {
	return claim(claims, p.config.GroupsClaim) == nil || claim(claims, p.config.NameClaims[0]) == nil
}

func (p *oidcProvider) who(claims map[string]any) (*person, error) {
	one := &person{}
	for _, field := range p.config.NameClaims {
		if one.name, _ = claim(claims, field).(string); one.name == "" {
			continue
		}
		if verified, exists := claims["email_verified"]; field == "email" && exists && verified != true && verified != "true" {
			return nil, errors.New("the provider did not verify the email of this person")
		}
		break
	}
	switch value := claim(claims, p.config.GroupsClaim).(type) {
	case string:
		one.groups = []string{value}
	case []any:
		for _, item := range value {
			if group, ok := item.(string); ok {
				one.groups = append(one.groups, group)
			}
		}
	}
	return one, one.check(&p.config.Access, strings.Join(p.config.NameClaims, " nor "), p.config.GroupsClaim)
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
