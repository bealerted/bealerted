package accounts

import (
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
)

// everyone, in the place of a group, means each person that the provider accepts.
const everyone = "*"

// callback ends the address where the provider sends the browser back.
const callback = "oidc-callback"

// OIDC is a provider of OpenID Connect, which knows other users.
type OIDC struct {
	// Name is what the page calls it.
	Name string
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
	// Editors and Viewers are the groups that have each role. The others cannot log in.
	Editors, Viewers []string
	// SessionDuration is how long a person stays logged in, even if the provider forgets them.
	SessionDuration time.Duration
	TLS             httpclient.TLS
}

const (
	defaultOIDCDuration = 12 * time.Hour
	defaultOIDCName     = "single sign-on"
)

func parseOIDC(p *document.Parser, directory, program string, n *yaml.Node) *OIDC {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &OIDC{Name: defaultOIDCName, GroupsClaim: "groups", Scopes: []string{"openid", "profile", "email"}, NameClaims: []string{"preferred_username", "email"}}
	var redirect, nameClaim string
	var tls *yaml.Node
	duration := document.Duration(defaultOIDCDuration)
	found := p.Fields(n, "oidc", map[string]any{
		"name": &c.Name, "issuer": &c.Issuer, "client_id": &c.ClientID, "client_secret": &c.ClientSecret, "client_secret_file": &c.ClientSecretFile,
		"redirect_url": &redirect, "scopes": &c.Scopes, "name_claim": &nameClaim, "groups_claim": &c.GroupsClaim,
		"editors": &c.Editors, "viewers": &c.Viewers, "session_duration": &duration, "tls": &tls,
	})
	if len(found) == 0 {
		return c // Reported, or empty.
	}
	secure := func(field, address string) *url.URL {
		u := httpclient.ParseAddress(p, n, found, field, address)
		if u != nil && u.Scheme != "https" && !loopback(u.Hostname()) {
			p.Errorf(found[field], "%s must use https, except on localhost: anyone on the network could log in as someone else", field)
		}
		return u
	}
	if u := secure("issuer", c.Issuer); u != nil && u.RawQuery != "" {
		p.Errorf(found["issuer"], "the issuer must not have parameters")
	}
	p.Required(n, found, "client_id", c.ClientID)
	p.Exclusive(found, "client_secret", "client_secret_file")
	if c.ClientSecretFile != "" && !filepath.IsAbs(c.ClientSecretFile) {
		c.ClientSecretFile = filepath.Join(directory, c.ClientSecretFile)
	}
	end := "/api/" + program + "/v1/" + callback
	if c.RedirectURL = secure("redirect_url", redirect); c.RedirectURL != nil && (!strings.HasSuffix(c.RedirectURL.Path, end) || c.RedirectURL.RawQuery != "") {
		p.Errorf(found["redirect_url"], "redirect_url must be the address of this program that people open, then %s", end)
	}
	if strings.TrimSpace(c.Name) == "" {
		c.Name = defaultOIDCName
	}
	if !slices.Contains(c.Scopes, "openid") {
		c.Scopes = append([]string{"openid"}, c.Scopes...)
	}
	if nameClaim != "" {
		c.NameClaims = []string{nameClaim}
	}
	if c.GroupsClaim == "" {
		p.Errorf(found["groups_claim"], "groups_claim must not be empty")
	}
	if len(c.Editors)+len(c.Viewers) == 0 {
		p.Errorf(n, `oidc needs editors or viewers: the groups that can log in, or "*" for everyone that the provider accepts`)
	}
	for field, groups := range map[string][]string{"editors": c.Editors, "viewers": c.Viewers} {
		if slices.Contains(groups, "") {
			p.Errorf(found[field], "%s has an empty group", field)
		}
	}
	if c.SessionDuration = time.Duration(duration); c.SessionDuration < minDuration {
		p.Errorf(found["session_duration"], "session_duration must be at least 1m")
	}
	files := httpclient.Config{TLS: httpclient.ParseTLS(p, tls)}
	files.From(directory)
	c.TLS = files.TLS
	return c
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// Check reads the files that a login needs.
func (c *Config) Check() error {
	if c == nil || c.OIDC == nil {
		return nil
	}
	_, err := c.OIDC.secret()
	_, tlsErr := c.OIDC.TLS.Load()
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

// same tells whether the sessions of another configuration remain valid with this one.
func (c *OIDC) same(o *OIDC) bool {
	return c != nil && o != nil && c.Issuer == o.Issuer && c.ClientID == o.ClientID && c.GroupsClaim == o.GroupsClaim && slices.Equal(c.NameClaims, o.NameClaims)
}

// role tells what someone in these groups may do, if they can log in at all.
func (c *OIDC) role(groups []string) (editor, allowed bool) {
	in := func(some []string) bool {
		return slices.ContainsFunc(some, func(one string) bool { return one == everyone || slices.Contains(groups, one) })
	}
	editor = in(c.Editors)
	return editor, editor || in(c.Viewers)
}
