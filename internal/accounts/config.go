// Package accounts lets people log in to the services around bealerted, with a page and a
// session, and tells what each one may do.
package accounts

import (
	"fmt"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// Config is the section accounts of the configuration of a program.
type Config struct {
	Users []User
	// SessionDuration is how long a person stays logged in.
	SessionDuration time.Duration
	// OIDC or SAML knows other users. Both are nil if there is none.
	OIDC *OIDC
	SAML *SAML
}

// External tells whether people can log in with a provider.
func (c *Config) External() bool { return c != nil && (c.OIDC != nil || c.SAML != nil) }

// Count is how many users have a password.
func (c *Config) Count() int {
	if c == nil {
		return 0
	}
	return len(c.Users)
}

// Summary tells how people log in, after the number of users.
func (c *Config) Summary() string {
	switch {
	case c != nil && c.OIDC != nil:
		return ", login with OpenID Connect"
	case c.External():
		return ", login with SAML"
	}
	return ""
}

// CheckProtection refuses a second list of users, in the section web of a configuration.
func (c *Config) CheckProtection(path string, protection *webconfig.Web) error {
	if c != nil && protection.Users() > 0 {
		return fmt.Errorf("%s: accounts cannot be used with basic_auth_users: move these users to accounts", path)
	}
	return nil
}

// Check reads the files that a login needs.
func (c *Config) Check() error {
	switch {
	case c == nil:
	case c.OIDC != nil:
		return c.OIDC.check()
	case c.SAML != nil:
		return c.SAML.check()
	}
	return nil
}

// User is a person, or a program, with a password.
type User struct {
	Name string
	// PasswordHash is a bcrypt hash.
	PasswordHash string
	// Editor tells that the user may change something, and not only read.
	Editor bool
}

const (
	defaultDuration = 7 * 24 * time.Hour
	minDuration     = time.Minute
)

// Parse reads the section of a program, such as ba-dashboard. Relative paths start from the
// directory. It returns nil if there is none.
func Parse(p *document.Parser, directory, program string, n *yaml.Node) *Config {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	c := &Config{}
	var users, oidc, saml *yaml.Node
	duration := document.Duration(defaultDuration)
	found := p.Fields(n, "accounts", map[string]any{"users": &users, "session_duration": &duration, "oidc": &oidc, "saml": &saml})
	p.Exclusive(found, "oidc", "saml")
	c.OIDC, c.SAML = parseOIDC(p, directory, program, oidc), parseSAML(p, directory, program, saml)
	if c.SessionDuration = time.Duration(duration); c.SessionDuration < minDuration {
		p.Errorf(found["session_duration"], "session_duration must be at least 1m")
	}
	names := map[string]bool{}
	items := p.Items(users, "users")
	for _, item := range items {
		var user User
		role := "viewer"
		fields := p.Fields(item, "user", map[string]any{"name": &user.Name, "password_hash": &user.PasswordHash, "role": &role})
		if len(fields) == 0 {
			continue // Reported, or empty.
		}
		name := p.Required(item, fields, "name", user.Name)
		if p.Required(item, fields, "password_hash", user.PasswordHash) && name {
			if err := webconfig.CheckUser(user.Name, user.PasswordHash); err != nil {
				p.Errorf(item, "%w", err)
			}
		}
		if name && names[user.Name] {
			p.Errorf(item, "user %q is defined twice", user.Name)
		}
		names[user.Name] = true
		switch strings.ToLower(role) {
		case "viewer":
		case "editor":
			user.Editor = true
		default:
			p.Errorf(fields["role"], "invalid role, want viewer or editor")
		}
		c.Users = append(c.Users, user)
	}
	if len(items) == 0 && !c.External() {
		p.Errorf(n, "accounts must have at least one user, or oidc, or saml")
	}
	return c
}
