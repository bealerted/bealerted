package webconfig

import (
	"io/fs"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
)

// Section is the section web of the configuration of a program: where it listens, and how it
// is protected. A nil pointer means that the default value is used.
type Section struct {
	// Listen is the address of the API. It is empty to disable it.
	Listen *string
	// Socket is the path of a Unix socket for the API, in addition to Listen.
	Socket string
	// SocketMode has the permissions of the socket. It is zero to use the default value.
	SocketMode fs.FileMode
	// AllowedHosts are the names, in lower case, that a request may use to reach the API. Without
	// any, all of them are accepted.
	AllowedHosts []string
	// Navigation has the links to the other programs, in their order. The page shows none without them.
	Navigation []Link
	// WebFile is the file that protects the API. WebInline tells that the configuration itself
	// has these settings.
	WebFile   string
	WebInline bool
}

// protectionFields are the settings that protect the API, in the format of the
// --web.config.file of Prometheus. addressFields are the others.
var (
	protectionFields = []string{"tls_server_config", "http_server_config", "rate_limit", "basic_auth_users"}
	addressFields    = []string{"allowed_hosts", "listen", "socket", "socket_mode", "config_file", "navigation"}
)

// Values returns the settings that need a restart, by name.
func (s Section) Values() map[string]any {
	return map[string]any{
		"web.listen": s.Listen, "web.socket": s.Socket, "web.socket_mode": s.SocketMode, "web.config_file": s.WebFile, "web": s.WebInline,
	}
}

var hostName = regexp.MustCompile(`^[0-9A-Za-z_-]+(\.[0-9A-Za-z_-]+)*\.?$`)

// ParseSection reads the section, except what protects the API: see LoadFor. The paths start
// from the directory.
func ParseSection(p *document.Parser, directory string, n *yaml.Node) Section {
	var s Section
	if document.IsNull(document.Resolve(n)) {
		return s
	}
	path := func(text string) string {
		if text == "" || filepath.IsAbs(text) {
			return text
		}
		return filepath.Join(directory, text)
	}
	var mode string
	var hosts, navigation *yaml.Node
	targets := map[string]any{"allowed_hosts": &hosts, "listen": &s.Listen, "socket": &s.Socket, "socket_mode": &mode, "config_file": &s.WebFile, "navigation": &navigation}
	for _, name := range protectionFields {
		targets[name] = new(*yaml.Node) // LoadFor reads them.
	}
	found := p.Fields(n, "web", targets)
	for _, name := range protectionFields {
		if document.IsNull(document.Resolve(found[name])) {
			continue
		}
		s.WebInline = true
		p.Exclusive(found, "config_file", name)
	}
	for _, item := range p.Items(hosts, "allowed_hosts") {
		var host string
		if err := item.Decode(&host); err != nil {
			p.FieldError(item, "allowed_hosts", err)
			continue
		}
		if !hostName.MatchString(host) {
			p.Errorf(item, "invalid host %q in allowed_hosts, want a name such as alerts.example.com, without scheme or port", host)
			continue
		}
		s.AllowedHosts = append(s.AllowedHosts, strings.ToLower(strings.TrimSuffix(host, ".")))
	}
	s.Navigation = parseNavigation(p, navigation)
	s.WebFile, s.Socket = path(s.WebFile), path(s.Socket)
	if found["socket_mode"] != nil {
		value, err := strconv.ParseUint(mode, 8, 32)
		if err != nil || value == 0 || value > 0o777 {
			p.Errorf(found["socket_mode"], "invalid socket_mode, want permissions such as \"0660\"")
		}
		if s.SocketMode = fs.FileMode(value); s.Socket == "" {
			p.Errorf(found["socket_mode"], "socket_mode needs socket")
		}
	}
	if s.Listen != nil && *s.Listen == "" && s.Socket == "" && (s.WebInline || s.WebFile != "") {
		p.Errorf(found["listen"], "an empty listen disables the API: there is nothing to protect")
	}
	return s
}
