package config

import (
	"errors"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// Users returns the accounts of a configuration, which may be nil.
func (c *Config) Users() *accounts.Config {
	if c == nil {
		return nil
	}
	return c.Accounts
}

// CheckAccounts reports what cannot be used with the accounts, and reads their files.
func (c *Config) CheckAccounts(path string, protection *webconfig.Web) error {
	return errors.Join(c.Users().CheckProtection(path, protection), c.Users().Check())
}
