package incident

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/accounts"
	"github.com/bealerted/bealerted/internal/approval"
	"github.com/bealerted/bealerted/internal/digest"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/program"
	"github.com/bealerted/bealerted/internal/watch"
	"github.com/bealerted/bealerted/internal/webconfig"
)

const (
	defaultListen = "localhost:8883"
	defaultPath   = "ba-incident.db"
	// maxDestination is the size of a column of the database.
	maxDestination = 100
)

// Config is the configuration of ba-incident.
type Config struct {
	watch.Config
	Database Database
	// Destinations are where the public messages can be sent. Their names are unique.
	Destinations []Destination
	// Statuses are the names of the statuses for the public. An empty one is not shown.
	Statuses map[string]string
	// AuditRetention is how long the audit log is kept. Zero records nothing.
	AuditRetention time.Duration
	// Reminders are about the tasks that are late.
	Reminders Reminders
	// ExternalURL is the address of the page for the people, or nil.
	ExternalURL *url.URL
	// Backups is nil without backups.
	Backups *Backups
	// Actions are the ba-action whose runs can be approved in the incidents. There may be none.
	Actions []approval.Server
	// Trackers are where issues can be created. There may be none.
	Trackers []Tracker
	// Users can log in. It is nil without accounts.
	Users *accounts.Config
	// MCP is for the AI assistants.
	MCP program.Assistants
	Web webconfig.Section
}

// Destination is a receiver of a bealerted.
type Destination struct {
	Name, Server, Receiver string
}

// Database is where the incidents are kept.
type Database struct {
	// Type is sqlite, mysql or postgresql.
	Type string
	// Path is the file of SQLite. The other fields are for the servers.
	Path string
	// Address is host:port.
	Address, Name, Username string
	Password, PasswordFile  string
	// Secure tells to use TLS.
	Secure bool
	TLS    httpclient.TLS
}

// page returns the address of an incident for the people, or nothing.
func (c *Config) page(incident int64) string {
	if c.ExternalURL == nil {
		return ""
	}
	return strings.TrimSuffix(c.ExternalURL.String(), "/") + Path + "#/incidents/" + strconv.FormatInt(incident, 10)
}

// Section implements program.Config.
func (c *Config) Section() webconfig.Section { return c.Web }

// Assistants implements program.Assisted.
func (c *Config) Assistants() program.Assistants { return c.MCP }

// Accounts implements program.Config.
func (c *Config) Accounts() *accounts.Config { return c.Users }

// Check implements program.Config.
func (c *Config) Check() error {
	_, _, err := c.Database.secrets()
	if err != nil {
		err = fmt.Errorf("database: %w", err)
	}
	if c.Backups != nil && c.Backups.S3 != nil {
		_, problem := c.Backups.S3.secret()
		if _, bad := c.Backups.S3.TLS.Load(); problem != nil || bad != nil {
			err = errors.Join(err, fmt.Errorf("backups: %w", errors.Join(problem, bad)))
		}
	}
	return errors.Join(c.Config.Check(), approval.Check(c.Actions), checkTrackers(c.Trackers), err)
}

// NeedsUsers implements program.Guarded: otherwise, anyone who can open the page could approve.
func (c *Config) NeedsUsers() error {
	if len(c.Actions) > 0 {
		return errors.New("actions needs accounts, or basic_auth_users in web: otherwise anyone could approve")
	}
	return nil
}

// Summary implements program.Config.
func (c *Config) Summary() string {
	backups := "none"
	if c.Backups != nil {
		backups = strings.Join(slices.Sorted(maps.Keys(c.Backups.places())), " and ")
	}
	return fmt.Sprintf("servers: %d, database: %s, backups: %s", len(c.Servers), c.Database.Type, backups)
}

// Load reads a configuration file.
func Load(path string) (*Config, error) {
	c := &Config{}
	return c, program.ReadFile(path, func(p *document.Parser, directory string, root *yaml.Node) {
		var database, tasks, backups, actions, destinations, statuses, trackers, users, section, assistants *yaml.Node
		var retention *document.Duration
		external := ""
		watched := watch.NewSettings()
		fields := map[string]any{"database": &database, "tasks": &tasks, "external_url": &external, "backups": &backups, "audit_retention": &retention, "actions": &actions, "public_receivers": &destinations, "public_statuses": &statuses, "issue_trackers": &trackers, "accounts": &users, "web": &section, "mcp": &assistants}
		maps.Copy(fields, watched.Fields())
		before := p.Count()
		found := p.Fields(root, "configuration", fields)
		c.Web = program.WebSection(p, directory, section, defaultListen)
		c.Users = accounts.Parse(p, directory, "ba-incident", users)
		c.MCP = program.ParseAssistants(p, assistants, createIncident, addMessage)
		c.Database = parseDatabase(p, directory, database)
		c.AuditRetention = program.AuditRetention(p, root, retention)
		c.Backups = parseBackups(p, directory, backups)
		c.Reminders = parseReminders(p, tasks)
		if external != "" {
			c.ExternalURL = httpclient.ParseAddress(p, root, found, "external_url", external)
		}
		c.Config = watched.Read(p, directory, root, found, before)
		c.Actions = approval.Parse(p, directory, actions)
		c.Destinations = parseDestinations(p, destinations, c.Servers)
		c.Statuses = parseStatuses(p, statuses)
		c.Trackers = parseTrackers(p, directory, trackers)
	})
}

func parseDestinations(p *document.Parser, n *yaml.Node, servers []watch.Server) []Destination {
	var list []Destination
	for _, item := range p.Items(n, "public_receivers") {
		var d Destination
		found := p.Fields(item, "public_receivers", map[string]any{"name": &d.Name, "server": &d.Server, "receiver": &d.Receiver})
		if !p.Required(item, found, "receiver", d.Receiver) {
			continue
		}
		d.Name = watch.OneLine(cmp.Or(d.Name, d.Receiver))
		if utf8.RuneCountInString(d.Name) > maxDestination {
			p.Errorf(item, "the name of a public receiver must have %d characters at most", maxDestination)
		}
		if slices.ContainsFunc(list, func(one Destination) bool { return one.Name == d.Name }) {
			p.Errorf(item, "the public receiver %q is defined twice: give it another name", d.Name)
		}
		switch {
		case d.Server == "" && len(servers) == 1:
			d.Server = servers[0].Name
		case d.Server == "" && len(servers) > 1:
			p.Errorf(item, "server is required, as there are several servers")
		case d.Server != "" && !slices.ContainsFunc(servers, func(s watch.Server) bool { return s.Name == d.Server }):
			p.Errorf(found["server"], "unknown server %q", d.Server)
		}
		list = append(list, d)
	}
	return list
}

func parseStatuses(p *document.Parser, n *yaml.Node) map[string]string {
	names, fields := map[string]string{}, map[string]any{}
	values := make([]string, len(statuses))
	for i, status := range statuses {
		values[i] = strings.ToUpper(status[:1]) + status[1:]
		fields[status] = &values[i]
	}
	if !document.IsNull(document.Resolve(n)) {
		p.Fields(n, "public_statuses", fields)
	}
	for i, status := range statuses {
		names[status] = strings.TrimSpace(watch.OneLine(values[i]))
	}
	return names
}

// from makes a path start from the directory of the configuration.
func from(directory, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(directory, path)
}

func parseTLS(p *document.Parser, directory string, n *yaml.Node) httpclient.TLS {
	var t httpclient.TLS
	found := p.Fields(n, "tls", map[string]any{
		"ca_file": &t.CAFile, "cert_file": &t.CertFile, "key_file": &t.KeyFile,
		"server_name": &t.ServerName, "insecure_skip_verify": &t.InsecureSkipVerify,
	})
	if (found["cert_file"] == nil) != (found["key_file"] == nil) {
		p.Errorf(n, "cert_file and key_file must be set together")
	}
	t.CAFile, t.CertFile, t.KeyFile = from(directory, t.CAFile), from(directory, t.CertFile), from(directory, t.KeyFile)
	return t
}

const (
	defaultSchedule  = "0 3 * * *"
	defaultRetention = 30 * 24 * time.Hour
)

func parseBackups(p *document.Parser, base string, n *yaml.Node) *Backups {
	if document.IsNull(document.Resolve(n)) {
		return nil
	}
	b := &Backups{}
	schedule, timezone, retention := defaultSchedule, "", document.Duration(defaultRetention)
	var s3, labels *yaml.Node
	found := p.Fields(n, "backups", map[string]any{
		"schedule": &schedule, "timezone": &timezone, "retention": &retention, "directory": &b.Directory, "s3": &s3, "alert_labels": &labels,
	})
	location := time.Local
	var err error
	if timezone != "" {
		if location, err = time.LoadLocation(timezone); err != nil {
			p.Errorf(found["timezone"], "unknown timezone %q, want a name such as Europe/Paris", timezone)
			location = time.UTC
		}
	}
	if b.Schedule, err = digest.ParseSchedule(schedule, location); err != nil {
		p.Errorf(found["schedule"], "invalid schedule: %w", err)
	}
	if b.Retention = time.Duration(retention); b.Retention != 0 && b.Retention < time.Hour {
		p.Errorf(found["retention"], "retention must be at least 1h, or 0 to keep all the backups")
	}
	b.Directory = from(base, b.Directory)
	b.Labels = p.Names(labels, "label", nil)
	if document.IsNull(document.Resolve(s3)) {
		if b.Directory == "" {
			p.Errorf(n, "backups needs directory, s3, or both")
		}
		return b
	}
	b.S3 = parseS3(p, base, s3)
	return b
}

var (
	bucketName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{1,62}$`)
	regionName = regexp.MustCompile(`^[a-zA-Z0-9-]*$`)
	keyPrefix  = regexp.MustCompile(`^([a-zA-Z0-9_.-]*[a-zA-Z0-9_-][a-zA-Z0-9_.-]*/)*$`)
)

func parseS3(p *document.Parser, base string, n *yaml.Node) *S3 {
	c := &S3{}
	endpoint := ""
	var tls *yaml.Node
	found := p.Fields(n, "s3", map[string]any{
		"bucket": &c.Bucket, "region": &c.Region, "prefix": &c.Prefix, "endpoint": &endpoint,
		"access_key": &c.AccessKey, "secret_key": &c.SecretKey, "secret_key_file": &c.SecretKeyFile, "tls": &tls,
	})
	if p.Required(n, found, "bucket", c.Bucket) && !bucketName.MatchString(c.Bucket) {
		p.Errorf(found["bucket"], "invalid bucket, want its name only")
	}
	if !regionName.MatchString(c.Region) {
		p.Errorf(found["region"], "invalid region, want a name such as eu-west-3")
	}
	if c.Prefix = strings.Trim(c.Prefix, "/"); c.Prefix != "" {
		c.Prefix += "/"
	}
	if !keyPrefix.MatchString(c.Prefix) {
		p.Errorf(found["prefix"], "invalid prefix, want letters, digits, -, _, . and /")
	}
	if endpoint != "" {
		c.Endpoint = httpclient.ParseAddress(p, n, found, "endpoint", endpoint)
	} else {
		p.Required(n, found, "region", c.Region)
	}
	p.Exclusive(found, "secret_key", "secret_key_file")
	if hasSecret := c.SecretKey != "" || c.SecretKeyFile != ""; hasSecret != (c.AccessKey != "") {
		p.Errorf(n, "access_key needs secret_key or secret_key_file, and the other way round")
	}
	c.SecretKeyFile = from(base, c.SecretKeyFile)
	if !document.IsNull(document.Resolve(tls)) {
		c.TLS = parseTLS(p, base, tls)
	}
	return c
}

var defaultPorts = map[string]string{"mysql": "3306", "postgresql": "5432"}

// defaultDatabase is next to the configuration, except for the one of the service.
func defaultDatabase(directory string) string {
	directory, _ = program.StateDirectory("ba-incident", directory)
	return filepath.Join(directory, defaultPath)
}

func parseDatabase(p *document.Parser, directory string, n *yaml.Node) Database {
	d := Database{Type: "sqlite"}
	path := func(file *string) { *file = from(directory, *file) }
	if document.IsNull(document.Resolve(n)) {
		d.Path = defaultDatabase(directory)
		return d
	}
	var tls *yaml.Node
	found := p.Fields(n, "database", map[string]any{
		"type": &d.Type, "path": &d.Path, "address": &d.Address, "name": &d.Name, "username": &d.Username,
		"password": &d.Password, "password_file": &d.PasswordFile, "tls": &tls,
	})
	switch d.Type {
	case "sqlite":
		for _, name := range []string{"address", "name", "username", "password", "password_file", "tls"} {
			if found[name] != nil {
				p.Errorf(found[name], "%s is not for sqlite, which only has a path", name)
			}
		}
		if d.Path == "" {
			d.Path = defaultDatabase(directory)
		}
	case "mysql", "postgresql":
		if found["path"] != nil {
			p.Errorf(found["path"], "path is only for sqlite")
		}
		if p.Required(n, found, "address", d.Address) {
			if _, _, err := net.SplitHostPort(d.Address); err != nil {
				d.Address = net.JoinHostPort(d.Address, defaultPorts[d.Type])
			}
			host, port, err := net.SplitHostPort(d.Address)
			if n, bad := strconv.ParseUint(port, 10, 16); err != nil || host == "" || bad != nil || n == 0 {
				p.Errorf(found["address"], "invalid address, want host or host:port")
			}
		}
		p.Required(n, found, "name", d.Name)
		p.Required(n, found, "username", d.Username)
		p.Exclusive(found, "password", "password_file")
		if d.Secure = !document.IsNull(document.Resolve(tls)); d.Secure {
			d.TLS = parseTLS(p, directory, tls)
		}
	default:
		p.Errorf(found["type"], "invalid type, want sqlite, mysql or postgresql")
	}
	path(&d.Path)
	path(&d.PasswordFile)
	return d
}
