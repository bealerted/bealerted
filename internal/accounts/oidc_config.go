package accounts

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
)

// oidcCallback ends the address where the provider sends the browser back.
const oidcCallback = "oidc-callback"

// OIDC is a provider of OpenID Connect, which knows other users.
type OIDC struct {
	Access
	// Issuer is the address of the provider, exactly as it writes it.
	Issuer   string
	ClientID string
	// The secret comes from ClientSecret or ClientSecretFile. A public client has none.
	ClientSecret, ClientSecretFile string
	// RedirectURL is the address of the program that the provider knows.
	RedirectURL *url.URL
	Scopes      []string
	// NameClaims are where the name of the person is, the first one that exists.
	NameClaims  []string
	GroupsClaim string
	TLS         httpclient.TLS
}

func parseOIDC(p *document.Parser, directory, program string, n *yaml.Node) *OIDC {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &OIDC{GroupsClaim: "groups", Scopes: []string{"openid", "profile", "email"}, NameClaims: []string{"preferred_username", "email"}}
	var redirect, nameClaim string
	var tls *yaml.Node
	access := newAccessFields(&c.Access)
	found := p.Fields(n, "oidc", access.with(map[string]any{
		"issuer": &c.Issuer, "client_id": &c.ClientID, "client_secret": &c.ClientSecret, "client_secret_file": &c.ClientSecretFile,
		"redirect_url": &redirect, "scopes": &c.Scopes, "name_claim": &nameClaim, "groups_claim": &c.GroupsClaim, "tls": &tls,
	}))
	if len(found) == 0 {
		return c // Reported, or empty.
	}
	access.check(p, "oidc", n, found)
	if u := secureAddress(p, n, found, "issuer", c.Issuer); u != nil && u.RawQuery != "" {
		p.Errorf(found["issuer"], "the issuer must not have parameters")
	}
	p.Required(n, found, "client_id", c.ClientID)
	p.Exclusive(found, "client_secret", "client_secret_file")
	if c.ClientSecretFile != "" && !filepath.IsAbs(c.ClientSecretFile) {
		c.ClientSecretFile = filepath.Join(directory, c.ClientSecretFile)
	}
	c.RedirectURL = callbackAddress(p, n, found, "redirect_url", redirect, program, oidcCallback)
	if !slices.Contains(c.Scopes, "openid") {
		c.Scopes = append([]string{"openid"}, c.Scopes...)
	}
	if nameClaim != "" {
		c.NameClaims = []string{nameClaim}
	}
	if c.GroupsClaim == "" {
		p.Errorf(found["groups_claim"], "groups_claim must not be empty")
	}
	c.TLS = parseCertificates(p, directory, tls)
	return c
}

func (c *OIDC) check() error {
	_, err := c.secret()
	_, tlsErr := c.TLS.Load()
	return errors.Join(err, tlsErr)
}

// secret is read again at each login, so that it can be renewed.
func (c *OIDC) secret() (string, error) {
	if c.ClientSecretFile == "" {
		return c.ClientSecret, nil
	}
	data, err := os.ReadFile(c.ClientSecretFile)
	if err != nil {
		return "", err
	}
	if text := strings.TrimSpace(string(data)); text != "" {
		return text, nil
	}
	return "", errors.New(c.ClientSecretFile + ": the file is empty")
}
