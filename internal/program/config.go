package program

import (
	"os"
	"path/filepath"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/audit"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/webconfig"
)

// ReadFile reads a configuration file, which has a single YAML document. Relative paths start
// from the directory of the file. It returns all the problems at once, without the secrets.
func ReadFile(path string, read func(p *document.Parser, directory string, root *yaml.Node)) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	p := document.NewParser(path)
	documents := 0
	p.Read(data, func(root *yaml.Node) {
		if documents++; documents > 1 {
			p.Errorf(root, "the configuration must be a single YAML document")
			return
		}
		read(p, filepath.Dir(path), root)
	})
	if documents == 0 && p.Count() == 0 {
		p.Errorf(nil, "the configuration is empty")
	}
	return p.Err()
}

// WebSection reads the section web of a program whose only purpose is to be opened. Listen is
// its default address.
func WebSection(p *document.Parser, directory string, n *yaml.Node, listen string) webconfig.Section {
	s := webconfig.ParseSection(p, directory, n)
	if s.Listen == nil {
		s.Listen = &listen
	} else if *s.Listen == "" && s.Socket == "" {
		p.Errorf(n, "web needs listen or socket: without them, nobody can open the page")
	}
	return s
}

// StateDirectory returns where a program keeps its data by default. The service of the package
// cannot write next to its configuration, so it has its own directory: service is then true.
func StateDirectory(name, configuration string) (directory string, service bool) {
	if full, err := filepath.Abs(configuration); err == nil && full == "/etc/"+name {
		return "/var/lib/" + name, true
	}
	return configuration, false
}

// Assistants are the settings of the section mcp, which every program with tools for the AI
// assistants has.
type Assistants struct {
	// Disabled refuses them.
	Disabled bool
	// Allow has the names of the changes that they can do.
	Allow []string
}

// ParseAssistants reads them. The changes are those that the program has, if any.
func ParseAssistants(p *document.Parser, n *yaml.Node, changes ...string) Assistants {
	enabled := true
	if document.IsNull(document.Resolve(n)) {
		return Assistants{}
	}
	var allow *yaml.Node
	fields := map[string]any{"enabled": &enabled}
	if len(changes) > 0 {
		fields["allow"] = &allow
	}
	p.Fields(n, "mcp", fields)
	return Assistants{!enabled, p.Choices(allow, "allow", changes...)}
}

// AuditRetention reads how long a program keeps what people change. A nil duration is the default.
func AuditRetention(p *document.Parser, n *yaml.Node, value *document.Duration) time.Duration {
	if value == nil {
		return audit.DefaultRetention
	}
	p.NotNegative(n, "audit_retention", *value < 0)
	return time.Duration(*value)
}
