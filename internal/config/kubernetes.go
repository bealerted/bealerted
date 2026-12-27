package config

import (
	"maps"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/kubernetes"
	"github.com/bealerted/bealerted/internal/kuberules"
)

// kubernetes reads how to reach an API of Kubernetes and which namespaces to read, with the names of
// Prometheus, and other fields.
func (p *parser) kubernetes(n *yaml.Node, what string, c *kubernetes.Config, others map[string]any) map[string]*yaml.Node {
	var (
		address, file string
		namespaces    *yaml.Node
	)
	settings := httpclient.NewSettings(&c.Config, defaultNotifyTimeout)
	targets := map[string]any{"api_server": &address, "kubeconfig_file": &file, "namespaces": &namespaces}
	connection := settings.Fields()
	maps.Copy(targets, connection)
	maps.Copy(targets, others)
	found := p.Fields(n, what, targets)
	if found["kubeconfig_file"] != nil {
		p.Errorf(found["kubeconfig_file"], "kubeconfig_file is not supported, use api_server with bearer_token_file or tls")
	}
	if !document.IsNull(found["api_server"]) {
		c.URL = httpclient.ParseAddress(p.Parser, n, found, "api_server", address)
	} else {
		for _, name := range slices.Sorted(maps.Keys(connection)) {
			if name != "timeout" && !document.IsNull(found[name]) {
				p.Errorf(found[name], "%s requires api_server: without it, the address and the token are those that Kubernetes gives", name)
			}
		}
	}
	settings.Check(p.Parser, found, false)
	if !document.IsNull(document.Resolve(namespaces)) {
		in := p.Fields(namespaces, "namespaces", map[string]any{"own_namespace": &c.OwnNamespace, "names": &c.Namespaces})
		p.noEmptyText(in, "names", c.Namespaces)
		if c.OwnNamespace && c.URL != nil {
			p.Errorf(in["own_namespace"], "own_namespace cannot be used with api_server, name the namespace")
		}
	}
	return found
}

func (p *parser) kubernetesDiscovery(n *yaml.Node) discovery.Kubernetes {
	var (
		k         discovery.Kubernetes
		role      string
		selectors *yaml.Node
	)
	found := p.kubernetes(n, "kubernetes_sd_configs", &k.Config, map[string]any{"role": &role, "selectors": &selectors})
	k.Role = discovery.Role(role)
	reads := k.Role.Reads()
	switch {
	case !p.Required(n, found, "role", role):
		return k
	case role == "node" || role == "ingress":
		p.Errorf(found["role"], "the role %s is not supported, as it never gives a data source nor an Alertmanager: use endpointslice, endpoints, service or pod", role)
	case reads == nil:
		p.Errorf(found["role"], "unknown role %q, want endpointslice, endpoints, service or pod", role)
	}
	for _, item := range p.Items(selectors, "selectors") {
		var (
			about string
			s     discovery.Selector
		)
		in := p.Fields(item, "selectors", map[string]any{"role": &about, "label": &s.Labels, "field": &s.Fields})
		if !p.Required(item, in, "role", about) || reads == nil {
			continue
		}
		if !slices.Contains(reads, discovery.Role(about)) {
			names := make([]string, len(reads))
			for i, one := range reads {
				names[i] = string(one)
			}
			p.Errorf(in["role"], "with the role %s, a selector can only be about: %s", role, strings.Join(names, ", "))
			continue
		}
		if _, ok := k.Selectors[discovery.Role(about)]; ok {
			p.Errorf(in["role"], "two selectors are about the role %s", about)
			continue
		}
		if k.Selectors == nil {
			k.Selectors = map[discovery.Role]discovery.Selector{}
		}
		k.Selectors[discovery.Role(about)] = s
	}
	return k
}

// kubernetesRules must be called once the data sources are known.
func (p *parser) kubernetesRules(n *yaml.Node) {
	names := map[string]bool{}
	for _, item := range p.Items(n, "kubernetes_rules") {
		c := kuberules.Config{Name: "kubernetes"}
		found := p.kubernetes(item, "kubernetes_rules", &c.Config, map[string]any{"name": &c.Name, "datasource": &c.Datasource, "selector": &c.Selector})
		if c.Name == "" {
			p.Errorf(found["name"], "name must not be empty")
		}
		if names[c.Name] {
			p.Errorf(item, "kubernetes_rules %q is defined twice, give each one its own name", c.Name)
		}
		names[c.Name] = true
		if len(p.result.Datasources) > 0 {
			// The objects cannot name a data source: without this check, all of them would be invalid.
			if _, _, err := p.result.Resolve(c.Datasource, ""); err != nil {
				at := found["datasource"]
				if at == nil {
					at = document.Resolve(item)
				}
				p.Errorf(at, "%w", err)
			}
		}
		p.result.KubernetesRules = append(p.result.KubernetesRules, c)
	}
}
