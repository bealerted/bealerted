package dashboard

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const defaultListen = "localhost:8881"

// Config is the configuration of ba-dashboard.
type Config struct {
	watch.Config
	// GroupBy has the labels that make a card, unless someone chooses others on the page.
	GroupBy []string
	// Views are choices of alerts with their own address. There may be none.
	Views []View
	// ReadOnly refuses to change the silences, to create incidents and to approve anything.
	ReadOnly bool
	// Actions are the ba-action whose runs can be approved on the page. There may be none.
	Actions []approval.Server
	// Incidents is the ba-incident where the page creates incidents. It is nil without one.
	Incidents *Incidents
	// StoragePath is the directory of the audit log. It may be empty: the log is then in memory only.
	StoragePath string
	// serviceStorage tells that the path is the default one of the service, which may not exist.
	serviceStorage bool
	// AuditRetention is how long what people change is kept. Zero records nothing.
	AuditRetention time.Duration
	// Users can log in. It is nil without accounts.
	Users *accounts.Config
	// MCP is for the AI assistants.
	MCP program.Assistants
	Web webconfig.Section
}

// Section implements program.Config.
func (c *Config) Section() webconfig.Section { return c.Web }

// Assistants implements program.Assisted.
func (c *Config) Assistants() program.Assistants { return c.MCP }

// Accounts implements program.Config.
func (c *Config) Accounts() *accounts.Config { return c.Users }

// Summary implements program.Config.
func (c *Config) Summary() string {
	if len(c.Views) > 0 {
		return fmt.Sprintf("servers: %d, views: %d", len(c.Servers), len(c.Views))
	}
	return fmt.Sprintf("servers: %d", len(c.Servers))
}

// NeedsUsers implements program.Guarded: otherwise, anyone who can open the page could approve.
func (c *Config) NeedsUsers() error {
	if len(c.Actions) > 0 && !c.ReadOnly {
		return errors.New("actions needs accounts, or basic_auth_users in web: otherwise anyone could approve. With read_only, they are only shown")
	}
	return nil
}

// Check implements program.Config.
func (c *Config) Check() error {
	_, err := c.Incidents.client()
	return errors.Join(c.Config.Check(), approval.Check(c.Actions), err)
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	c := &Config{}
	return c, program.ReadFile(path, func(p *document.Parser, directory string, root *yaml.Node) {
		var groupBy, views, actions, incidents, users, section, assistants *yaml.Node
		var retention *document.Duration
		watched := watch.NewSettings()
		fields := map[string]any{"group_by": &groupBy, "views": &views, "read_only": &c.ReadOnly, "actions": &actions, "incidents": &incidents, "storage_path": &c.StoragePath, "audit_retention": &retention, "accounts": &users, "web": &section, "mcp": &assistants}
		maps.Copy(fields, watched.Fields())
		before := p.Count()
		found := p.Fields(root, "configuration", fields)
		c.Web = program.WebSection(p, directory, section, defaultListen)
		c.Users = accounts.Parse(p, directory, "ba-dashboard", users)
		c.MCP = program.ParseAssistants(p, assistants, createSilence, endSilence)
		c.Actions = approval.Parse(p, directory, actions)
		c.Incidents = parseIncidents(p, directory, incidents)
		c.AuditRetention = program.AuditRetention(p, root, retention)
		if c.StoragePath == "" {
			if state, service := program.StateDirectory("ba-dashboard", directory); service {
				c.StoragePath, c.serviceStorage = state, true
			}
		} else if !filepath.IsAbs(c.StoragePath) {
			c.StoragePath = filepath.Join(directory, c.StoragePath)
		}
		c.GroupBy = watch.GroupBy(p, groupBy)
		c.Config = watched.Read(p, directory, root, found, before)
		c.Views = parseViews(p, views, c)
	})
}
