package accounts

import (
	"maps"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
)

// everyone, in the place of a group, means each person that the provider accepts.
const everyone = "*"

const (
	defaultAccessDuration = 12 * time.Hour
	defaultAccessName     = "single sign-on"
)

// Access is who can log in with a provider, whatever its protocol.
type Access struct {
	// Name is what the page calls the provider.
	Name string
	// Editors and Viewers are the groups that have each role. The others cannot log in.
	Editors, Viewers []string
	// SessionDuration is how long a person stays logged in, even if the provider forgets them.
	SessionDuration time.Duration
}

// role tells what someone in these groups may do, if they can log in at all.
func (c *Access) role(groups []string) (editor, allowed bool) {
	in := func(some []string) bool {
		return slices.ContainsFunc(some, func(one string) bool { return one == everyone || slices.Contains(groups, one) })
	}
	editor = in(c.Editors)
	return editor, editor || in(c.Viewers)
}

// accessFields reads an Access among the fields of a provider.
type accessFields struct {
	access   *Access
	duration document.Duration
}

func newAccessFields(c *Access) *accessFields {
	c.Name = defaultAccessName
	return &accessFields{c, document.Duration(defaultAccessDuration)}
}

func (f *accessFields) with(others map[string]any) map[string]any {
	maps.Copy(others, map[string]any{"name": &f.access.Name, "editors": &f.access.Editors, "viewers": &f.access.Viewers, "session_duration": &f.duration})
	return others
}

func (f *accessFields) check(p *document.Parser, what string, n *yaml.Node, found map[string]*yaml.Node) {
	c := f.access
	if strings.TrimSpace(c.Name) == "" {
		c.Name = defaultAccessName
	}
	if len(c.Editors)+len(c.Viewers) == 0 {
		p.Errorf(n, `%s needs editors or viewers: the groups that can log in, or "*" for everyone that the provider accepts`, what)
	}
	for field, groups := range map[string][]string{"editors": c.Editors, "viewers": c.Viewers} {
		if slices.Contains(groups, "") {
			p.Errorf(found[field], "%s has an empty group", field)
		}
	}
	if c.SessionDuration = time.Duration(f.duration); c.SessionDuration < minDuration {
		p.Errorf(found["session_duration"], "session_duration must be at least 1m")
	}
}

// secureAddress reads an address that nobody on the network must be able to replace.
func secureAddress(p *document.Parser, n *yaml.Node, found map[string]*yaml.Node, field, address string) *url.URL {
	u := httpclient.ParseAddress(p, n, found, field, address)
	if u != nil && u.Scheme != "https" && !loopback(u.Hostname()) {
		p.Errorf(found[field], "%s must use https, except on localhost: anyone on the network could log in as someone else", field)
	}
	return u
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// callbackAddress reads where the provider sends the browser back.
func callbackAddress(p *document.Parser, n *yaml.Node, found map[string]*yaml.Node, field, address, program, callback string) *url.URL {
	end := siteOf(program).api + callback
	u := secureAddress(p, n, found, field, address)
	if u != nil && (!strings.HasSuffix(u.Path, end) || u.RawQuery != "") {
		p.Errorf(found[field], "%s must be the address of this program that people open, then %s", field, end)
	}
	return u
}

func parseCertificates(p *document.Parser, directory string, n *yaml.Node) httpclient.TLS {
	files := httpclient.Config{TLS: httpclient.ParseTLS(p, n)}
	files.From(directory)
	return files.TLS
}

// rootOf is the address of the program that people open, from the one of a callback.
func rootOf(callback *url.URL) string {
	address := callback.String()
	return address[:strings.LastIndex(address, "/api/")+1]
}

// rootPath is the path of rootOf.
func rootPath(callback *url.URL) string {
	path := callback.EscapedPath()
	return path[:strings.LastIndex(path, "/api/")+1]
}
