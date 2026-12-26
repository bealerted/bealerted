package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	maxName = 200
	// loginTime is how long a person has to log in on the page of the provider.
	loginTime = 10 * time.Minute
)

// errRefused means that the provider knows the person, but that no group lets them in.
var errRefused = errors.New("none of the groups of this person can log in")

// provider sends the browsers to log in elsewhere, and checks who comes back.
type provider interface {
	access() *Access
	// callback is where the provider sends the browser back.
	callback() *url.URL
	// same tells whether the sessions of another provider remain valid with this one.
	same(other provider) bool
	// start returns the address where the person logs in. Other asks for another user than the one
	// that the provider remembers.
	start(page string, other bool) (attempt, string, error)
	// finish returns who logged in. Its errors are for the log: they have neither a secret nor what
	// proves an identity.
	finish(ctx context.Context, t attempt, answer url.Values) (*person, error)
}

// receiver is a provider that makes the browser send a form, and has its own addresses.
type receiver interface {
	// receive checks a form, and returns the address where the browser finishes the login.
	receive(w http.ResponseWriter, r *http.Request) (string, error)
	// describe answers with what the provider needs to know of the program.
	describe(w http.ResponseWriter)
}

// newProvider returns nil if the configuration has none.
func newProvider(c *Config) (provider, error) {
	switch {
	case c.OIDC != nil:
		return newOIDC(c.OIDC)
	case c.SAML != nil:
		return newSAML(c.SAML)
	}
	return nil, nil
}

// person is who the provider knows.
type person struct {
	name   string
	groups []string
	// until is when the provider ends its own session. It is zero if it does not tell.
	until time.Time
}

// check refuses who cannot log in. The names are those of the fields, for the log.
func (one *person) check(c *Access, nameField, groupsField string) error {
	if one.name = strings.TrimSpace(one.name); one.name == "" {
		return fmt.Errorf("the provider gives no name in %s", nameField)
	}
	if len(one.name) > maxName || strings.ContainsFunc(one.name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return errors.New("the provider gives an invalid name")
	}
	if _, allowed := c.role(one.groups); !allowed {
		if len(one.groups) == 0 {
			return fmt.Errorf("%w: the provider gives none in %s", errRefused, groupsField)
		}
		return errRefused
	}
	return nil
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
	if len(parts) != 4 || slices.Contains(parts[:3], "") || !pages.MatchString(parts[3]) {
		return attempt{}, false
	}
	return attempt{parts[0], parts[1], parts[2], parts[3]}, true
}
