// Package migrate writes the configuration of bealerted from the options and the files of vmalert
// and of Alertmanager.
package migrate

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Result is a configuration, and what the person has to know about it. Only Content may have
// secrets.
type Result struct {
	// Content is the configuration, in YAML.
	Content []byte
	// Missing has what bealerted does not do in the same way.
	Missing []Item
	// Unneeded has the options that only tune the other program.
	Unneeded []string
	// Notes are about what is written.
	Notes []string
	// Secrets tells that the configuration has a password, a token, or a file that may have some.
	Secrets bool
}

// Item is an option, or a setting of a file, with what to do instead.
type Item struct{ Name, Advice string }

// Options are the choices of the person.
type Options struct {
	// Output is where the configuration will be: relative paths start from its directory.
	Output string
	// DatasourceType is victoriametrics or prometheus, as vmalert does not tell it.
	DatasourceType string
}

// migration is the work in progress.
type migration struct {
	Options
	Result
	// from is the directory where the commands start, and to the one of the configuration.
	from, to string
	root     mapping
	// receives tells that an Alertmanager is replaced too.
	receives bool
}

// Migrate reads the commands of a vmalert, of an Alertmanager, or both.
func Migrate(commands []Command, options Options) (*Result, error) {
	m := &migration{Options: options, root: newMapping()}
	var err error
	if m.from, err = filepath.Abs("."); err != nil {
		return nil, err
	}
	if m.to, err = filepath.Abs(filepath.Dir(options.Output)); err != nil {
		return nil, err
	}
	found := map[string]Command{}
	for _, c := range commands {
		if _, twice := found[c.Program]; twice {
			return nil, fmt.Errorf("%s is given twice: bealerted replaces one at a time", c.Program)
		}
		found[c.Program] = c
	}
	alerting, evaluates := found[VMAlert]
	routing, receives := found[Alertmanager]
	if !evaluates && !receives {
		return nil, fmt.Errorf("want the command of %s, of %s, or both", VMAlert, Alertmanager)
	}
	m.receives = receives
	if evaluates {
		if err := m.vmalert(alerting); err != nil {
			return nil, err
		}
	}
	if receives {
		if err := m.alertmanager(routing); err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	if err := errors.Join(encoder.Encode(m.root.node), encoder.Close()); err != nil {
		return nil, err
	}
	m.Content = out.Bytes()
	slices.Sort(m.Unneeded)
	m.Unneeded = slices.Compact(m.Unneeded)
	return &m.Result, nil
}

func (m *migration) missing(name, advice string) {
	if item := (Item{name, advice}); !slices.Contains(m.Missing, item) {
		m.Missing = append(m.Missing, item)
	}
}

func (m *migration) note(format string, args ...any) {
	m.Notes = append(m.Notes, fmt.Sprintf(format, args...))
}

// path makes a path that starts from a directory start from the one of the configuration.
func (m *migration) path(from, text string) string {
	if text == "" || from == m.to || filepath.IsAbs(text) || strings.HasPrefix(text, "%{") {
		return text
	}
	return filepath.Join(from, text)
}

// file makes a path absolute, for the files that bealerted reads from the directory where it starts, and
// not from the one of the configuration: a service does not start where the commands did.
func (m *migration) file(from, text string) string {
	if text == "" || filepath.IsAbs(text) || strings.HasPrefix(text, "%{") {
		return text
	}
	return filepath.Join(from, text)
}

// mapping is a YAML mapping that keeps the order of its fields.
type mapping struct{ node *yaml.Node }

func newMapping() mapping { return mapping{&yaml.Node{Kind: yaml.MappingNode}} }

func (m mapping) empty() bool { return len(m.node.Content) == 0 }

// set adds a field, unless it is empty.
func (m mapping) set(name string, value any) {
	n := &yaml.Node{}
	switch value := value.(type) {
	case string:
		if value == "" {
			return
		}
		n.SetString(value)
	case []string:
		if len(value) == 0 {
			return
		}
		_ = n.Encode(value) // It cannot fail with texts.
	case mapping:
		if value.empty() {
			return
		}
		n = value.node
	case []mapping:
		if len(value) == 0 {
			return
		}
		n.Kind = yaml.SequenceNode
		for _, one := range value {
			n.Content = append(n.Content, one.node)
		}
	case *yaml.Node:
		n = value
	default:
		_ = n.Encode(value) // A number or a boolean.
	}
	m.node.Content = append(m.node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: name}, n)
}

// get returns the value of a field, or nil.
func (m mapping) get(name string) *yaml.Node {
	for i := 0; i+1 < len(m.node.Content); i += 2 {
		if m.node.Content[i].Value == name {
			return m.node.Content[i+1]
		}
	}
	return nil
}

// connection is how to connect to a server.
type connection struct {
	username, password, passwordFile string
	token, tokenFile                 string
	headers                          []string
	tls                              mapping
}

// address writes where a server is. In bealerted, the credentials are not in the address, and an
// address of vmalert in srv+ is a discovery. It returns false if this is not possible.
func (m *migration) address(server mapping, option, text, path string, discovers bool, c *connection) bool {
	u, err := url.Parse(text)
	if err != nil || u.Host == "" { // It may have a variable of the environment, or the check will tell.
		server.set("url", strings.TrimSuffix(text, "/")+path)
		return true
	}
	if u.User != nil && c.username == "" && c.token == "" && c.tokenFile == "" {
		c.username = u.User.Username()
		c.password, _ = u.User.Password()
	}
	u.User = nil
	if u.RawQuery != "" {
		m.Secrets = true // It may be a key.
	}
	if path != "" {
		u.Path = strings.TrimSuffix(u.Path, "/") + path
	}
	host, discovered := strings.CutPrefix(u.Hostname(), "srv+")
	if !discovered {
		server.set("url", u.String())
		if u.Scheme != "https" && !c.tls.empty() {
			c.tls = newMapping()
			m.note("The TLS options of %s are not used: its address is in http.", option)
		}
		return true
	}
	if !discovers || u.RawQuery != "" {
		m.missing(option, "an address in srv+ is not possible here: write the url yourself")
		return false
	}
	if u.Scheme == "https" {
		server.set("scheme", u.Scheme)
	}
	server.set("path_prefix", strings.TrimSuffix(u.Path, "/"))
	names := newMapping()
	names.set("names", []string{host})
	server.set("dns_sd_configs", []mapping{names})
	return true
}

// connect writes how to connect to a server.
func (m *migration) connect(server mapping, c connection) {
	auth := newMapping()
	auth.set("username", c.username)
	if c.username != "" {
		auth.set("password", c.password)
		auth.set("password_file", c.passwordFile)
	}
	server.set("basic_auth", auth)
	server.set("bearer_token", c.token)
	server.set("bearer_token_file", c.tokenFile)
	server.set("headers", c.headers)
	server.set("tls", c.tls)
	m.Secrets = m.Secrets || c.username != "" && c.password != "" || c.token != "" || len(c.headers) > 0
}

// read returns the root of a YAML file, which must be a mapping.
func read(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var doc, other yaml.Node
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, hide(err))
	}
	if decoder.Decode(&other) == nil {
		return nil, fmt.Errorf("%s: it must be a single YAML document", path)
	}
	var content any // It refuses the aliases that are recursive or expand too much.
	if err := doc.Decode(&content); err != nil {
		return nil, fmt.Errorf("%s: %w", path, hide(err))
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s: it must be a mapping", path)
	}
	return root, nil
}

// hide keeps an error of the syntax, but not those that show a value.
func hide(err error) error {
	if strings.HasPrefix(err.Error(), "yaml: line ") && !strings.ContainsAny(err.Error(), "`\"") {
		return err
	}
	return errors.New("invalid YAML")
}
