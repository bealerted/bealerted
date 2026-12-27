package config

import (
	"maps"
	"net/url"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/bealerted/bealerted/internal/discovery"
	"github.com/bealerted/bealerted/internal/document"
	"github.com/bealerted/bealerted/internal/httpclient"
	"github.com/bealerted/bealerted/internal/relabel"
)

// discoveryFields are those that replace the url of a server, with the names and the
// formats of Prometheus.
type discoveryFields struct {
	scheme, prefix                               string
	static, files, http, dns, consul, relabeling *yaml.Node
	kubernetes                                   *yaml.Node
}

func (f *discoveryFields) fields() map[string]any {
	return map[string]any{
		"scheme": &f.scheme, "path_prefix": &f.prefix, "relabel_configs": &f.relabeling,
		"static_configs": &f.static, "file_sd_configs": &f.files, "http_sd_configs": &f.http,
		"dns_sd_configs": &f.dns, "consul_sd_configs": &f.consul, "kubernetes_sd_configs": &f.kubernetes,
	}
}

var mechanisms = []string{"static_configs", "file_sd_configs", "http_sd_configs", "dns_sd_configs", "consul_sd_configs", "kubernetes_sd_configs"}

// discovery returns nil if the server has no discovery.
func (p *parser) discovery(n *yaml.Node, found map[string]*yaml.Node, f *discoveryFields) *discovery.Config {
	used := false
	for _, name := range mechanisms {
		if !document.IsNull(found[name]) {
			p.Exclusive(found, "url", name)
			used = true
		}
	}
	if !used {
		for _, name := range []string{"scheme", "path_prefix", "relabel_configs"} {
			if !document.IsNull(found[name]) {
				p.Errorf(found[name], "%s is only for the servers of a discovery, such as dns_sd_configs", name)
			}
		}
		return nil
	}
	c := &discovery.Config{Scheme: "http", Prefix: f.prefix, PathLabel: discovery.PathPrefix}
	p.scheme(found["scheme"], f.scheme, &c.Scheme)
	if f.prefix != "" {
		c.Prefix = "/" + strings.Trim(f.prefix, "/")
	}
	c.Relabel = relabel.Parse(p.Parser, f.relabeling, "relabel_configs")
	for _, item := range p.Items(f.static, "static_configs") {
		c.Static = append(c.Static, p.staticGroup(item))
	}
	for _, item := range p.Items(f.files, "file_sd_configs") {
		c.Files = append(c.Files, p.fileDiscovery(item))
	}
	for _, item := range p.Items(f.http, "http_sd_configs") {
		c.HTTP = append(c.HTTP, p.httpDiscovery(item))
	}
	for _, item := range p.Items(f.dns, "dns_sd_configs") {
		c.DNS = append(c.DNS, p.dnsDiscovery(item))
	}
	for _, item := range p.Items(f.consul, "consul_sd_configs") {
		c.Consul = append(c.Consul, p.consulDiscovery(item))
	}
	for _, item := range p.Items(f.kubernetes, "kubernetes_sd_configs") {
		c.Kubernetes = append(c.Kubernetes, p.kubernetesDiscovery(item))
	}
	if len(c.Static)+len(c.Files)+len(c.HTTP)+len(c.DNS)+len(c.Consul)+len(c.Kubernetes) == 0 {
		p.Errorf(document.Resolve(n), "the discovery is empty, no server can be found")
	}
	return c
}

func (p *parser) scheme(n *yaml.Node, value string, target *string) {
	switch value {
	case "":
	case "http", "https":
		*target = value
	default:
		p.Errorf(n, "unknown scheme %q, want http or https", value)
	}
}

func (p *parser) refresh(found map[string]*yaml.Node, refresh document.Duration) time.Duration {
	if time.Duration(refresh) < discovery.MinRefresh {
		p.Errorf(found["refresh_interval"], "refresh_interval must be at least %s", discovery.MinRefresh)
	}
	return time.Duration(refresh)
}

func (p *parser) staticGroup(n *yaml.Node) discovery.Group {
	var (
		g      discovery.Group
		labels *yaml.Node
	)
	found := p.Fields(n, "static_configs", map[string]any{"targets": &g.Targets, "labels": &labels})
	g.Labels = p.Names(labels, "label", nil)
	p.notEmpty(n, found, "targets", g.Targets)
	return g
}

// notEmpty reports a required list that is missing or empty, or that has an empty text.
func (p *parser) notEmpty(n *yaml.Node, found map[string]*yaml.Node, name string, list []string) {
	if document.IsNull(found[name]) || len(document.Resolve(found[name]).Content) == 0 {
		p.Errorf(document.Resolve(n), "%s is required", name)
		return
	}
	p.noEmptyText(found, name, list)
}

func (p *parser) noEmptyText(found map[string]*yaml.Node, name string, list []string) {
	for _, text := range list {
		if text == "" {
			p.Errorf(found[name], "%s must not have an empty text", name)
			return
		}
	}
}

func (p *parser) fileDiscovery(n *yaml.Node) discovery.Files {
	var f discovery.Files
	refresh := document.Duration(discovery.DefaultRefresh)
	found := p.Fields(n, "file_sd_configs", map[string]any{"files": &f.Patterns, "refresh_interval": &refresh})
	p.notEmpty(n, found, "files", f.Patterns)
	f.Refresh = p.refresh(found, refresh)
	return f
}

func (p *parser) httpDiscovery(n *yaml.Node) discovery.HTTP {
	var (
		h       discovery.HTTP
		address string
	)
	settings := httpclient.NewSettings(&h.Config, defaultNotifyTimeout)
	refresh := document.Duration(discovery.DefaultRefresh)
	targets := map[string]any{"url": &address, "refresh_interval": &refresh}
	maps.Copy(targets, settings.Fields())
	found := p.Fields(n, "http_sd_configs", targets)
	h.URL = httpclient.ParseAddress(p.Parser, n, found, "url", address)
	settings.Check(p.Parser, found, false)
	h.Refresh = p.refresh(found, refresh)
	return h
}

func (p *parser) dnsDiscovery(n *yaml.Node) discovery.DNS {
	d := discovery.DNS{Type: "SRV"}
	refresh := document.Duration(discovery.DefaultRefresh)
	found := p.Fields(n, "dns_sd_configs", map[string]any{"names": &d.Names, "type": &d.Type, "port": &d.Port, "refresh_interval": &refresh})
	p.notEmpty(n, found, "names", d.Names)
	d.Refresh = p.refresh(found, refresh)
	switch d.Type = strings.ToUpper(d.Type); d.Type {
	case "SRV":
		if d.Port != 0 {
			p.Errorf(found["port"], "port is not allowed with the type SRV: the records have it")
		}
	case "A", "AAAA":
		if d.Port < 1 || d.Port > 65535 {
			at := found["port"]
			if at == nil {
				at = document.Resolve(n)
			}
			p.Errorf(at, "a port between 1 and 65535 is required with the type %s", d.Type)
		}
	default:
		p.Errorf(found["type"], "unknown type %q, want SRV, A or AAAA", d.Type)
	}
	return d
}

func (p *parser) consulDiscovery(n *yaml.Node) discovery.Consul {
	var (
		c                                         discovery.Consul
		scheme, prefix, token, username, password string
		nodeMeta                                  *yaml.Node
	)
	server := "localhost:8500"
	c.AllowStale, c.TagSeparator = true, ","
	settings := httpclient.NewSettings(&c.Config, defaultNotifyTimeout)
	refresh := document.Duration(discovery.DefaultRefresh)
	targets := map[string]any{
		"server": &server, "scheme": &scheme, "path_prefix": &prefix, "token": &token, "username": &username, "password": &password,
		"datacenter": &c.Datacenter, "namespace": &c.Namespace, "partition": &c.Partition,
		"services": &c.Services, "tags": &c.Tags, "node_meta": &nodeMeta, "filter": &c.Filter, "health_filter": &c.HealthFilter,
		"tag_separator": &c.TagSeparator, "allow_stale": &c.AllowStale, "refresh_interval": &refresh,
	}
	maps.Copy(targets, settings.Fields())
	found := p.Fields(n, "consul_sd_configs", targets)
	address := url.URL{Scheme: "http"}
	p.scheme(found["scheme"], scheme, &address.Scheme)
	// Do not show the address: it may hold a password.
	u, err := url.Parse("http://" + server)
	if err != nil || u.Host == "" || u.Host != server {
		p.Errorf(found["server"], "invalid server, want host:port")
	}
	address.Host = server
	if prefix = strings.Trim(prefix, "/"); prefix != "" {
		address.Path = "/" + prefix
	}
	c.URL = &address
	settings.Check(p.Parser, found, false)
	if username != "" || password != "" {
		p.Exclusive(found, "basic_auth", "username")
		c.Username, c.Password = username, password
		p.Required(n, found, "username", username)
	}
	if token != "" {
		p.Exclusive(found, "bearer_token", "token")
		p.Exclusive(found, "bearer_token_file", "token")
		c.Headers = append(c.Headers, document.Header{Name: "X-Consul-Token", Value: token})
	}
	for name, list := range map[string][]string{"services": c.Services, "tags": c.Tags} {
		p.noEmptyText(found, name, list)
	}
	c.NodeMeta = p.Names(nodeMeta, "node_meta name", nil)
	c.Refresh = p.refresh(found, refresh)
	return c
}
